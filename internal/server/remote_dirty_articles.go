package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"net"
	"net/http"
	"sort"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/lock"
)

const (
	remoteSettingDirtyArticles = "remote_dirty_articles"
	remoteArticlePublish       = "publish"
	remoteArticleUnpublish     = "unpublish"
	// remoteArticleSaveDraft は、この PC の公開前の記事を公開サーバーへ自動で同期する操作。送り直すときは記事の今の状態で
	// 決める（retryRemoteDraft）。下書きは下書きとして送り（save_draft）、ゴミ箱の記事は公開サーバーでもゴミ箱へ移し
	// （delete_article）、完全に削除した記事は公開サーバーでも消す。
	remoteArticleSaveDraft = "save_draft"
)

// remoteQuickSyncTimeout は、画面の操作（下書きの保存・ゴミ箱へ移す・戻す・完全に削除する）の中で公開サーバーへ送る同期を待つ長さ。
// つながらなければ利用者を待たせず、送れなかった記録（remote_dirty_articles）に任せてあとで送り直す。
const remoteQuickSyncTimeout = 8 * time.Second

type remoteDirtyArticle struct {
	ID           string         `json:"article_id"`
	Title        string         `json:"title"`
	Op           string         `json:"op"`
	ErrorCode    string         `json:"error_code"`
	RemoteStatus int            `json:"remote_status,omitempty"`
	UpdatedAt    time.Time      `json:"updated_at"`
	TargetStatus article.Status `json:"target_status,omitempty"`
	LocalVersion int64          `json:"local_version,omitempty"`
	// RemoteAction is set when the change acts on an existing server copy.
	// Its original baseline protects the copy reviewed before the failure.
	RemoteAction string     `json:"remote_action,omitempty"`
	Base         *time.Time `json:"base_updated_at,omitempty"`
	Fingerprint  string     `json:"base_fingerprint,omitempty"`
	PublishAt    *time.Time `json:"publish_at,omitempty"`
	// Restore は、この PC でゴミ箱から戻した記事の公開サーバーの写しを、まだゴミ箱から戻せていないこと。内容を送る前に
	// restore_article で戻す（settleRemoteRestore）。
	Restore bool `json:"restore,omitempty"`
}

func (a remoteDirtyArticle) Conflict() bool {
	return a.RemoteStatus == http.StatusConflict || a.ErrorCode == SyncConflictCode
}

func (a remoteDirtyArticle) Retryable() bool {
	return !a.Conflict() && a.ErrorCode != "local_changed"
}

func (a remoteDirtyArticle) Reason(lang string) string {
	switch {
	case a.ErrorCode == "local_changed":
		return i18n.Translate(lang, "remote_dirty_article_changed")
	case a.ErrorCode == SyncCheckedOutCode:
		return remoteErrorText(lang, a.RemoteStatus, a.ErrorCode)
	case a.Conflict() && a.Op == remoteArticleUnpublish:
		return i18n.Translate(lang, "remote_dirty_takedown_conflict")
	case a.Conflict():
		return i18n.Translate(lang, "remote_dirty_article_conflict")
	case a.ErrorCode == "local_locked":
		return i18n.Translate(lang, "remote_dirty_local_locked")
	case a.ErrorCode == "local":
		return i18n.Translate(lang, "remote_error_local")
	case a.ErrorCode == "timeout":
		return i18n.Translate(lang, "remote_dirty_timeout")
	default:
		return remoteErrorText(lang, a.RemoteStatus, a.ErrorCode)
	}
}

func (s *Server) remoteDirtyArticles() map[string]remoteDirtyArticle {
	var items map[string]remoteDirtyArticle
	if raw := s.getSetting(remoteSettingDirtyArticles, ""); raw != "" {
		if err := json.Unmarshal([]byte(raw), &items); err != nil {
			s.echo.Logger.Warnf("read remote dirty articles: %v", err)
		}
	}
	if items == nil {
		items = make(map[string]remoteDirtyArticle)
	}
	return items
}

// Keep pending articles while the public server is on standby.
func (s *Server) activeRemoteDirtyArticles() map[string]remoteDirtyArticle {
	if !s.remotePublishActive() {
		return nil
	}
	return s.remoteDirtyArticles()
}

// lockRemoteArticle serializes sends and receipt recording for the same article.
// A fixed number of locks keeps memory use independent of the article count.
func (s *Server) lockRemoteArticle(id string) func() {
	mu := &s.remoteArticleLocks[crc32.ChecksumIEEE([]byte(id))%uint32(len(s.remoteArticleLocks))]
	mu.Lock()
	return mu.Unlock
}

func (s *Server) remoteDestination(cfg remoteConfig) (uint64, bool) {
	s.remoteDirtyMu.Lock()
	defer s.remoteDirtyMu.Unlock()
	return s.remoteDestinationRev, cfg.URL != "" && s.getSetting(remoteSettingURL, "") == cfg.URL
}

// recordRemoteArticleResult uses the database directly so a canceled browser
// request can still leave a record. A changed destination invalidates receipts.
func (s *Server) recordRemoteArticleResult(destination uint64, item remoteDirtyArticle, sendErr error) {
	s.remoteDirtyMu.Lock()
	defer s.remoteDirtyMu.Unlock()
	if destination != s.remoteDestinationRev {
		return
	}
	items := s.remoteDirtyArticles()
	if sendErr == nil {
		if _, exists := items[item.ID]; !exists {
			return
		}
		delete(items, item.ID)
	} else {
		item.UpdatedAt = time.Now().UTC()
		item.ErrorCode, item.RemoteStatus = remoteArticleResultCode(sendErr)
		// ゴミ箱から戻せていない写しは、ほかの送信が失敗しても、送れるまで戻すことを覚えておく。
		item.Restore = item.Restore || items[item.ID].Restore
		items[item.ID] = item
	}
	var err error
	if len(items) == 0 {
		_, err = s.db.Exec("DELETE FROM settings WHERE key = ?", remoteSettingDirtyArticles)
	} else {
		var raw []byte
		raw, err = json.Marshal(items)
		if err == nil {
			err = upsertSetting(s.db, remoteSettingDirtyArticles, string(raw))
		}
	}
	if err != nil {
		s.echo.Logger.Warnf("record remote result for article %s: %v", item.ID, err)
	}
}

var errRemoteTakeDownChanged = errors.New("local article changed after take-down was requested")

func remoteArticleResultCode(err error) (string, int) {
	var re *remoteError
	var timeout net.Error
	var he *echo.HTTPError
	var checkedOut *checkedOutError
	switch {
	case errors.Is(err, errRemoteTakeDownChanged), errors.Is(err, article.ErrChanged):
		return "local_changed", 0
	case errors.Is(err, lock.ErrAlreadyLocked), errors.Is(err, lock.ErrNotLockHolder), errors.As(err, &checkedOut):
		return "local_locked", 0
	case errors.As(err, &timeout) && timeout.Timeout(), errors.Is(err, context.DeadlineExceeded):
		return "timeout", 0
	case errors.As(err, &re):
		return syncResultCode(re.Status, re.Code), re.Status
	case errors.As(err, &he) && he.Code != http.StatusConflict:
		return syncResultCode(he.Code, ""), he.Code
	default:
		return "local", 0
	}
}

type remoteDirtyArticleSummary struct {
	Count    int                                  `json:"count"`
	Text     string                               `json:"text"`
	Href     string                               `json:"href"`
	Reason   string                               `json:"reason"`
	Articles map[string]remoteDirtyArticleDisplay `json:"articles"`
}

type remoteDirtyArticleDisplay struct {
	Reason    string `json:"reason"`
	Conflict  bool   `json:"conflict"`
	Retryable bool   `json:"retryable"`
}

func summarizeRemoteDirtyArticles(lang string, items map[string]remoteDirtyArticle) remoteDirtyArticleSummary {
	summary := remoteDirtyArticleSummary{Count: len(items), Articles: make(map[string]remoteDirtyArticleDisplay, len(items))}
	var first remoteDirtyArticle
	for id, item := range items {
		summary.Articles[id] = remoteDirtyArticleDisplay{Reason: item.Reason(lang), Conflict: item.Conflict(), Retryable: item.Retryable()}
		// Prioritize articles that require the reader to resolve a conflict.
		if first.ID == "" || (item.Conflict() && !first.Conflict()) ||
			(item.Conflict() == first.Conflict() && (item.UpdatedAt.After(first.UpdatedAt) ||
				(item.UpdatedAt.Equal(first.UpdatedAt) && id < first.ID))) {
			first = item
		}
	}
	if first.ID != "" {
		title := first.Title
		if title == "" {
			title = i18n.Translate(lang, "js_untitled")
		}
		summary.Text = i18n.Translate(lang, "remote_dirty_articles_summary", summary.Count, title)
		summary.Reason = summary.Articles[first.ID].Reason
		if first.RemoteAction == "" {
			summary.Href = "/admin/articles/" + first.ID + "/edit"
		} else {
			summary.Href = "/admin#remote-pending"
		}
	}
	return summary
}

func (s *Server) sendTrackedRemoteArticle(ctx context.Context, cfg remoteConfig, a *article.Article, opts remoteSendOptions, warnf func(string, ...any)) (remotePublishOutcome, error) {
	defer s.lockRemoteArticle(a.ID)()
	destination, ok := s.remoteDestination(cfg)
	if !ok {
		return remotePublishOutcome{}, &remoteError{Code: remoteCodeUnreachable}
	}
	current, err := s.articles.GetByID(a.ID)
	if err != nil {
		return remotePublishOutcome{}, err
	}
	if current.Version != a.Version {
		return remotePublishOutcome{}, article.ErrChanged
	}
	// A preceding transfer could have updated the baseline without changing the article's version.
	a.RemoteUpdatedAt, a.RemoteFingerprint = current.RemoteUpdatedAt, current.RemoteFingerprint
	out, err := s.sendRemoteArticle(ctx, cfg, a, opts, warnf)
	s.recordRemoteArticleResult(destination, remoteDirtyArticle{ID: a.ID, Title: a.Title, Op: remoteArticlePublish}, errors.Join(err, out.AttachmentsErr))
	return out, err
}

func (s *Server) retryRemoteDirtyArticles(c echo.Context, cfg remoteConfig, items map[string]remoteDirtyArticle) {
	if len(items) == 0 || !s.remotePublishActive() {
		return
	}
	if err := http.NewResponseController(c.Response()).SetWriteDeadline(time.Now().Add(remotePublishDeadline)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		c.Logger().Warnf("remote article retry: extend write deadline: %v", err)
	}
	ctx, cancel := context.WithTimeout(withRemotePatience(c.Request().Context(), nil), remotePublishDeadline)
	defer cancel()
	destination, ok := s.remoteDestination(cfg)
	if !ok {
		return
	}
	ids := make([]string, 0, len(items))
	for id := range items {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		item := items[id]
		if item.Retryable() {
			s.retryRemoteDirtyArticle(ctx, c, cfg, destination, item)
		}
	}
}

func (s *Server) retryRemoteDirtyArticle(ctx context.Context, c echo.Context, cfg remoteConfig, destination uint64, item remoteDirtyArticle) {
	defer s.lockRemoteArticle(item.ID)()
	if !s.remotePublishActive() {
		return
	}
	if rev, ok := s.remoteDestination(cfg); !ok || rev != destination {
		return
	}
	current := s.remoteDirtyArticles()[item.ID]
	if !current.UpdatedAt.Equal(item.UpdatedAt) {
		return
	}
	a, err := s.localArticle(item.ID)
	if err == nil {
		switch {
		case item.Op == remoteArticleSaveDraft:
			err = s.retryRemoteDraft(ctx, cfg, item.ID, a)
		case item.RemoteAction != "":
			err = s.retryRemoteArticleAction(ctx, c, cfg, a, item)
		case item.Op == remoteArticleUnpublish:
			err = s.retryRemoteTakeDown(ctx, c, cfg, a, item)
		case a != nil && article.ViewStatus(a, s.now()) == article.StatusPublished:
			var out remotePublishOutcome
			out, err = s.sendRemoteArticle(ctx, cfg, a, remoteSendOptions{}, c.Logger().Warnf)
			err = errors.Join(err, out.AttachmentsErr)
		default:
			err = errRemoteTakeDownChanged
		}
	}
	if err != nil {
		c.Logger().Warnf("remote retry article %s: %v", item.ID, err)
	}
	s.recordRemoteArticleResult(destination, item, err)
}

func (s *Server) retryRemoteTakeDown(ctx context.Context, c echo.Context, cfg remoteConfig, a *article.Article, item remoteDirtyArticle) error {
	if a == nil || a.Version != item.LocalVersion || a.Status != article.StatusPublished || !s.remoteTakeDownRequired() {
		return errRemoteTakeDownChanged
	}
	user := currentUser(c)
	held, err := s.locker.Check(ctx, a.ID, user.ID)
	if err != nil {
		return err
	}
	if _, err := s.locker.Acquire(ctx, a.ID, user.ID); err != nil {
		return err
	}
	if !held.IsOwnLock {
		defer s.locker.Release(context.WithoutCancel(ctx), a.ID, user.ID)
	}
	a, err = s.articles.GetByID(a.ID)
	if err != nil {
		return err
	}
	if a.Version != item.LocalVersion {
		return errRemoteTakeDownChanged
	}
	if checkedOut, by, _ := s.checkoutView(a); checkedOut {
		return &checkedOutError{by: by}
	}
	// ゴミ箱へ移すときは公開サーバーでもゴミ箱へ移し、公開をやめるときは下書きに戻す（takeDown と同じ）。
	if item.TargetStatus == article.StatusDeleted {
		err = s.sendRemoteDelete(ctx, cfg, a.ID, false)
	} else {
		err = s.sendRemoteUnpublish(ctx, cfg, a)
	}
	if err != nil {
		return err
	}
	guard := s.writeGuard(a.ID, user.ID, false, nil, nil)
	if item.TargetStatus == article.StatusDeleted {
		err = s.softDeleteIfUnchanged(context.WithoutCancel(ctx), a, guard)
	} else {
		next := *a
		next.Status, next.LastEditedBy = item.TargetStatus, user.ID
		err = s.articles.SaveIfUnchanged(&next, a, guard)
		if err == nil {
			s.snapshot(c, &next, revisionComment(&next, actionDraft, "保存", s.now()))
		}
	}
	if err == nil {
		s.reindexArticle(c, a.ID)
		s.trackScheduled(c, a.ID)
	}
	return err
}

func (s *Server) retryRemoteArticleAction(ctx context.Context, c echo.Context, cfg remoteConfig, local *article.Article, item remoteDirtyArticle) error {
	var out SyncPublishResponse
	req := SyncRequest{Action: item.RemoteAction, ArticleID: item.ID, BaseUpdatedAt: item.Base,
		BaseFingerprint: item.Fingerprint, PublishAt: item.PublishAt, ClientID: s.remoteClientID(ctx)}
	if err := sendRemoteArticleAction(ctx, cfg, req, &out); err != nil {
		return err
	}
	s.refreshAfterPartial(c, cfg, local, out.Article, nil)
	return nil
}

func (s *Server) sendTrackedRemoteArticleAction(c echo.Context, cfg remoteConfig, local *article.Article, req SyncRequest, out *SyncPublishResponse) error {
	req, err := s.remoteArticleRequest(c, local, req)
	if err != nil {
		return err
	}
	defer s.lockRemoteArticle(req.ArticleID)()
	destination, ok := s.remoteDestination(cfg)
	if !ok {
		return &remoteError{Code: remoteCodeUnreachable}
	}
	item := remoteDirtyArticle{ID: req.ArticleID, Title: remoteParams(c)["title"], Op: remoteArticlePublish,
		RemoteAction: req.Action, Base: req.BaseUpdatedAt, Fingerprint: req.BaseFingerprint, PublishAt: req.PublishAt}
	if local != nil {
		item.Title = local.Title
	}
	if req.Action == SyncActionUnscheduleArticle {
		item.Op = remoteArticleUnpublish
	}
	err = sendRemoteArticleAction(c.Request().Context(), cfg, req, out)
	s.recordRemoteArticleResult(destination, item, err)
	return err
}

func sendRemoteArticleAction(ctx context.Context, cfg remoteConfig, req SyncRequest, out *SyncPublishResponse) error {
	if err := callRemote(ctx, cfg, req, out); err != nil {
		return err
	}
	if out.Action != req.Action || out.Article.ID != req.ArticleID {
		return &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable}
	}
	return nil
}

// --- 下書きの自動同期 ---

// DraftSyncResult は SyncLocalDraftToRemote の結果。どれも false なら、同期する場面ではなかった（公開サーバーと同期していない・
// 記事が下書きでない・ほかの操作の送り直しを待っている）。
type DraftSyncResult struct {
	// Sent は公開サーバーに下書きを保存できたか。
	Sent bool
	// Proposed は、公開サーバーでは公開中の記事だったため、下書きではなく変更案として届けたか（書き手の招待）。
	Proposed bool
	// SlugAdopted は、公開サーバーが付け直したスラッグをこの PC の記事にも使ったか（記事の版が進むため、編集画面を開き直す）。
	SlugAdopted bool
	// Pending は、送れなかったため remote_dirty_articles に記録したか（あとで送り直す。食い違い・ほかの PC の編集中は、
	// 利用者が選ぶまで送り直さない）。
	Pending bool
}

// SyncLocalDraftToRemote は、この PC で下書き保存した記事 articleID を、公開サーバーへ下書きとして同期する（save_draft）。
// 公開サーバーとの自動同期をする設定（remoteSyncConfig）で、記事が下書きのときだけ送る。別の PC や公開サーバーの AI アプリでも、
// 同じ人が続きを書けるようにする。
//
// 送れたら、公開サーバーの版をこの PC の記事の照合の基準にし（acceptDraftSync）、送れていない記録（remote_dirty_articles）を消す。
// 送れなければ（オフライン・通信の失敗・食い違い・ほかの PC の編集中など）「下書きの同期」として記録してエラーを返す。記録は、
// 次の下書き保存・RetryRemoteDraftSyncs・設定の反映（retryRemoteDirtyArticles）で送り直す。記事に、公開・取り下げなどほかの操作の
// 送れていない記録があれば、そちらの送り直しを優先して何もしない。
//
// 公開サーバーがスラッグを付け直すと、この PC の記事の版が進む（SlugAdopted）。下書きを保存した要求の中で、編集画面を開き直す前に呼ぶ。
func (s *Server) SyncLocalDraftToRemote(ctx context.Context, articleID string) (DraftSyncResult, error) {
	var res DraftSyncResult
	cfg, _, ok := s.remoteSyncConfig(auth.CanSubmitDraft)
	if !ok {
		return res, nil
	}
	defer s.lockRemoteArticle(articleID)()
	destination, ok := s.remoteDestination(cfg)
	if !ok {
		return res, nil
	}
	a, err := s.localArticle(articleID)
	if err != nil || a == nil || a.Status != article.StatusDraft {
		return res, err
	}
	if item, exists := s.remoteDirtyArticles()[articleID]; exists && item.Op != remoteArticleSaveDraft {
		return res, nil
	}
	res, err = s.sendRemoteDraft(ctx, cfg, a)
	s.recordRemoteArticleResult(destination, remoteDirtyArticle{ID: a.ID, Title: a.Title, Op: remoteArticleSaveDraft}, err)
	res.Pending = err != nil
	return res, err
}

// RetryRemoteDraftSyncs は、送れなかった下書きの同期（remote_dirty_articles の save_draft）のうち、送り直せるものを送り直し、
// 送れた数を返す。書き手は設定の反映（retryRemoteDirtyArticles）を使えないため、画面の操作（記事一覧を開くなど）から呼ぶ。
// 食い違い・ほかの PC の編集中は、利用者が選ぶまで送り直さない。
func (s *Server) RetryRemoteDraftSyncs(ctx context.Context) int {
	if _, _, ok := s.remoteSyncConfig(auth.CanSubmitDraft); !ok {
		return 0
	}
	items := s.remoteDirtyArticles()
	ids := make([]string, 0, len(items))
	for id, item := range items {
		if item.Op == remoteArticleSaveDraft && item.Retryable() {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	sent := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		if s.retryTrackedDraft(ctx, items[id]) {
			sent++
		}
	}
	return sent
}

// retryTrackedDraft は送れなかった下書きの同期 item を1件送り直し、結果を記録する。記録が読んだ後に変わっていれば何もしない。
func (s *Server) retryTrackedDraft(ctx context.Context, item remoteDirtyArticle) bool {
	defer s.lockRemoteArticle(item.ID)()
	cfg, _, ok := s.remoteSyncConfig(auth.CanSubmitDraft)
	if !ok {
		return false
	}
	destination, ok := s.remoteDestination(cfg)
	if !ok {
		return false
	}
	if current, exists := s.remoteDirtyArticles()[item.ID]; !exists || current.Op != remoteArticleSaveDraft || !current.UpdatedAt.Equal(item.UpdatedAt) {
		return false
	}
	a, err := s.localArticle(item.ID)
	if err == nil {
		err = s.retryRemoteDraft(ctx, cfg, item.ID, a)
	}
	if err != nil {
		s.echo.Logger.Warnf("remote retry draft %s: %v", item.ID, err)
	}
	s.recordRemoteArticleResult(destination, item, err)
	return err == nil
}

// retryRemoteDraft は送れなかった公開前の記事 id の同期を、この PC の今の記事 a で送り直す。下書きは下書きとして送り、ゴミ箱の
// 記事は公開サーバーでもゴミ箱へ移す。この PC で完全に削除した記事（a が nil）は、公開サーバーでも消す（discardRemoteCopy）。
// それ以外（公開した・提出した）は下書きとして送るものは無いため、ゴミ箱から戻せていない写しを戻すだけにする（記録を消す）。
func (s *Server) retryRemoteDraft(ctx context.Context, cfg remoteConfig, id string, a *article.Article) error {
	switch {
	case a == nil:
		return s.discardRemoteCopy(ctx, cfg, id)
	case a.Status == article.StatusDeleted:
		return s.sendRemoteDelete(ctx, cfg, a.ID, false)
	case a.Status == article.StatusDraft:
		_, err := s.sendRemoteDraft(ctx, cfg, a)
		return err
	}
	return s.settleRemoteRestore(ctx, cfg, a)
}

// sendRemoteDraft は記事 a を、本文・アイキャッチが参照する画像とともに公開サーバーへ下書きとして送る（save_draft）。照合の基準
// （最後に送った・受け取った版）があれば付け、その後に公開サーバーで変わっていれば食い違い（409）として返る。送れたら応答の版を
// 照合の基準にする（acceptDraftSync）。呼び出し側は lockRemoteArticle で同じ記事の送信を排他しておく。
func (s *Server) sendRemoteDraft(ctx context.Context, cfg remoteConfig, a *article.Article) (DraftSyncResult, error) {
	var res DraftSyncResult
	if err := s.settleRemoteRestore(ctx, cfg, a); err != nil {
		return res, err
	}
	wire, err := s.remoteSyncArticle(ctx, a)
	if err != nil {
		return res, err
	}
	images, err := s.collectRemoteImages(a)
	if err != nil {
		return res, err
	}
	req := SyncRequest{Action: SyncActionSaveDraft, Article: &wire, Images: images, ClientID: s.remoteClientID(ctx)}
	if a.RemoteFingerprint != "" && a.RemoteUpdatedAt != nil && !a.RemoteUpdatedAt.IsZero() {
		base := a.RemoteUpdatedAt.UTC()
		req.BaseUpdatedAt, req.BaseFingerprint = &base, a.RemoteFingerprint
	}
	var out SyncSubmitResponse
	if err := callRemoteWith(ctx, remoteClientFor(images), cfg, req, &out); err != nil {
		return res, err
	}
	if out.Action != SyncActionSaveDraft || out.Article.ID != a.ID {
		return res, &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable}
	}
	res.Sent = true
	if out.Proposed {
		res.Proposed = true
		return res, nil
	}
	res.SlugAdopted, err = s.acceptDraftSync(ctx, a, wire, out)
	return res, err
}

// --- ゴミ箱の同期 ---

// remoteSyncContext は、画面の操作の中で公開サーバーへ送る同期の ctx を返す。要求が終わっても送り終えられるよう取り消しを外し、
// d で打ち切る。待たせないよう、失敗した要求は送り直さない（送れなかった記録に任せる）。
func remoteSyncContext(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d)
	return context.WithValue(ctx, remoteRetryKey{}, remoteRetryPolicy{Retries: 0}), cancel
}

// sendRemoteDelete は記事 id を公開サーバーのゴミ箱へ移す（delete_article）。記事が公開サーバーに無い・すでにゴミ箱にあるときも
// 成功とする。force はほかの PC の編集中の印を引き継ぐか（公開サーバーは、公開の権限の無い招待の force を無視する）。200 の応答でも、
// この記事がゴミ箱にある（または無い）と書かれていなければ、読み取れない応答（remoteCodeUnreadable）として失敗にする。移せたら、
// 公開サーバーで外れたこの PC の編集中の印の記録も消す（ゴミ箱の記事は「届いた原稿」に並ばない）。
func (s *Server) sendRemoteDelete(ctx context.Context, cfg remoteConfig, id string, force bool) error {
	var out SyncTrashResponse
	err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionDeleteArticle, ArticleID: id, Force: force, ClientID: s.remoteClientID(ctx)}, &out)
	if err != nil {
		return err
	}
	if out.Action != SyncActionDeleteArticle || out.ArticleID != id || (out.Status != article.StatusDeleted && out.Status != "") {
		return &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable,
			Message: fmt.Sprintf("公開サーバーのゴミ箱への移動の応答が記事 %s のものではありません（action=%q article=%q status=%q）",
				id, out.Action, out.ArticleID, out.Status)}
	}
	s.noteRemoteCheckout(ctx, id, "", false, time.Time{})
	return nil
}

// sendRemotePurge は公開サーバーのゴミ箱の記事 id を完全に削除する（purge_article）。記事が公開サーバーに無いときも成功とする。
func sendRemotePurge(ctx context.Context, cfg remoteConfig, id string) error {
	var out SyncTrashResponse
	if err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionPurgeArticle, ArticleID: id}, &out); err != nil {
		return err
	}
	if out.Action != SyncActionPurgeArticle || out.ArticleID != id {
		return &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable}
	}
	return nil
}

// discardRemoteCopy は、この PC で完全に削除した記事 id の公開サーバーの写しを、公開サーバーでもゴミ箱へ移し、公開の権限のある招待
// なら完全に削除する。完全に削除するのは編集者以上なので、ほかの PC の編集中の印は引き継ぐ。公開サーバーが扱わせない（403。
// ほかの人の記事）・ほかの人が公開サーバーで編集中（409）の写しは、そのまま残して成功とする（この PC には戻す記事が無い）。
func (s *Server) discardRemoteCopy(ctx context.Context, cfg remoteConfig, id string) error {
	info, err := parseRemoteToken(cfg.Token, s.now())
	if err != nil {
		return err
	}
	canPurge := auth.CanPublish(info.Role)
	err = s.sendRemoteDelete(ctx, cfg, id, canPurge)
	if err == nil && canPurge {
		err = sendRemotePurge(ctx, cfg, id)
	}
	var re *remoteError
	if errors.As(err, &re) && (re.Status == http.StatusForbidden || re.Status == http.StatusConflict) {
		s.echo.Logger.Warnf("remote discard article %s: kept on the publish server: %v", id, err)
		return nil
	}
	return err
}

// restoreRemoteArticle は、この PC でゴミ箱から戻した記事 a の公開サーバーの写しを、ゴミ箱から下書きに戻す（restore_article）。
// 写しが公開サーバーに無ければ、照合の基準を消して成功とする（次の下書きの同期で作り直す）。公開サーバーが扱わせない写し（403）は
// 戻さずに成功とする。戻した写しが、この PC の記事か最後に
// 同期したときの写しと同じ内容なら、応答の更新日時と印を照合の基準にする（自分のゴミ箱への移動と復元を食い違いと見なさない）。
// ほかの人がその後に変えていれば基準は進めず、次に送るときに食い違いとして見せる。呼び出し側は lockRemoteArticle で同じ記事の
// 送信を排他しておく。
func (s *Server) restoreRemoteArticle(ctx context.Context, cfg remoteConfig, a *article.Article) error {
	var out SyncTrashResponse
	err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionRestoreArticle, ArticleID: a.ID}, &out)
	var re *remoteError
	switch {
	case errors.As(err, &re) && re.Status == http.StatusNotFound && re.Code == SyncArticleNotFoundCode:
		return s.forgetRemoteBaseline(ctx, a)
	case errors.As(err, &re) && re.Status == http.StatusForbidden:
		// 公開サーバーが扱わせない写し（ほかの人の記事）は戻さない。内容を送れば、公開サーバーが同じく断る。
		return nil
	case err != nil:
		return err
	}
	if out.Action != SyncActionRestoreArticle || out.ArticleID != a.ID || out.UpdatedAt == nil || out.Fingerprint == "" ||
		out.Status == article.StatusDeleted {
		return &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable}
	}
	wire, err := s.remoteSyncArticle(ctx, a)
	if err != nil {
		return err
	}
	if out.Fingerprint != wire.fingerprint() && out.Fingerprint != a.RemoteFingerprint {
		return nil
	}
	// 取り下げの応答と同じく、照合の基準が読んだときのままなら書き換える（acceptUnpublish）。
	return s.acceptUnpublish(ctx, a, SyncPublishResponse{Article: SyncArticleRef{ID: a.ID, UpdatedAt: *out.UpdatedAt}, Fingerprint: out.Fingerprint})
}

// forgetRemoteBaseline は、公開サーバーに写しが無くなった記事 a の照合の基準を消す。基準が読んだときのままのときだけ消す。
func (s *Server) forgetRemoteBaseline(ctx context.Context, a *article.Article) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkReceipt(ctx, tx, a); err != nil {
		if errors.Is(err, article.ErrChanged) {
			return nil
		}
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE articles SET remote_updated_at=NULL, remote_fingerprint='' WHERE id=?", a.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	a.RemoteUpdatedAt, a.RemoteFingerprint = nil, ""
	return nil
}

// settleRemoteRestore は、この PC でゴミ箱から戻した記事 a の公開サーバーの写しを、まだ戻せていなければ（送れなかった記録の
// Restore）内容を送る前に戻す。呼び出し側は lockRemoteArticle で同じ記事の送信を排他しておく。
func (s *Server) settleRemoteRestore(ctx context.Context, cfg remoteConfig, a *article.Article) error {
	if !s.remoteDirtyArticles()[a.ID].Restore {
		return nil
	}
	return s.restoreRemoteArticle(ctx, cfg, a)
}

// trashRemoteDraft は、公開前の記事 a（下書き・校閲待ち）をゴミ箱へ移す（commit）。公開サーバーと同期している（remoteSyncConfig）
// なら、先に公開サーバーでもゴミ箱へ移す（force はほかの PC の編集中の印を引き継ぐか）。ほかの PC・ほかの人が公開サーバーで
// 編集中（409）なら、どちらの記事も変えずにそのエラー（trashRemoteRefusedError）を返す。公開サーバーが扱わせない記事（403。
// ほかの人の記事）は、この PC の記事だけを移す。つながらない・公開サーバーが一時的に受け付けないときは、この PC の記事だけを移し、
// 公開サーバーへは送れなかった記録に残してあとで送り直し（retryRemoteDraft）、知らせのキー deleted_sync_pending を返す。
func (s *Server) trashRemoteDraft(ctx context.Context, a *article.Article, force bool, commit func() error) (string, error) {
	cfg, _, ok := s.remoteSyncConfig(auth.CanSubmitDraft)
	if !ok {
		return "deleted", commit()
	}
	defer s.lockRemoteArticle(a.ID)()
	destination, track := s.remoteDestination(cfg)
	sendCtx, cancel := remoteSyncContext(ctx, remoteQuickSyncTimeout)
	sendErr := s.sendRemoteDelete(sendCtx, cfg, a.ID, force)
	cancel()
	var re *remoteError
	switch {
	case errors.As(sendErr, &re) && re.Status == http.StatusConflict:
		return "", &trashRemoteRefusedError{err: re}
	case errors.As(sendErr, &re) && re.Status == http.StatusForbidden:
		sendErr = nil
	}
	if err := commit(); err != nil {
		return "", err
	}
	if track {
		s.recordRemoteArticleResult(destination, remoteDirtyArticle{ID: a.ID, Title: a.Title, Op: remoteArticleSaveDraft}, sendErr)
	}
	if sendErr != nil {
		s.echo.Logger.Warnf("remote delete article %s: %v", a.ID, sendErr)
		return flashDeletedSyncPending, nil
	}
	return "deleted", nil
}

// flashDeletedSyncPending は、記事をゴミ箱へ移したが、公開サーバーへはまだ反映できていない（あとで自動で送り直す）ことの知らせ。
const flashDeletedSyncPending = "deleted_sync_pending"

func init() { registerFlash(flashDeletedSyncPending) }

// trashRemoteRefusedError は、ほかの PC・ほかの人が公開サーバーで編集中のため、公開サーバーで記事をゴミ箱へ移せなかったこと
// （どちらの記事も変えていない）。
type trashRemoteRefusedError struct{ err *remoteError }

func (e *trashRemoteRefusedError) Error() string { return e.err.Error() }

// message は、ゴミ箱へ移せなかった理由を lang の文で返す。ほかの PC の編集中なら編集中の人の名前を添える。
func (e *trashRemoteRefusedError) message(lang string) string {
	if e.err.Code == SyncCheckedOutCode {
		var co struct {
			CheckedOutBy string `json:"checked_out_by"`
		}
		_ = json.Unmarshal(e.err.body, &co)
		return checkedOutErrorMessage(co.CheckedOutBy, "削除").text(lang)
	}
	return remoteErrorText(lang, e.err.Status, syncResultCode(e.err.Status, e.err.Code))
}

// restoreRemoteFromTrash は、この PC でゴミ箱から戻した記事 id の公開サーバーの写しを、公開サーバーでもゴミ箱から戻す
// （restoreRemoteArticle）。公開サーバーと同期していなければ何もしない。送れなければ、写しを戻すことを送れなかった記録に残し
// （Restore）、次に内容を送るとき・送り直すときに戻す。
func (s *Server) restoreRemoteFromTrash(ctx context.Context, id string) {
	cfg, _, ok := s.remoteSyncConfig(auth.CanSubmitDraft)
	if !ok {
		return
	}
	defer s.lockRemoteArticle(id)()
	destination, ok := s.remoteDestination(cfg)
	if !ok {
		return
	}
	a, err := s.localArticle(id)
	if err != nil || a == nil || a.Status == article.StatusDeleted {
		return
	}
	sendCtx, cancel := remoteSyncContext(ctx, remoteQuickSyncTimeout)
	err = s.restoreRemoteArticle(sendCtx, cfg, a)
	cancel()
	if err != nil {
		s.echo.Logger.Warnf("remote restore article %s: %v", id, err)
	}
	s.recordRemoteArticleResult(destination, remoteDirtyArticle{ID: id, Title: a.Title, Op: remoteArticleSaveDraft, Restore: true}, err)
}

// discardRemoteCopies は、この PC で完全に削除した記事 ids（titles は送れなかった記録に残す題）の公開サーバーの写しを、公開サーバー
// でも消す（discardRemoteCopy）。この PC の記事はもう無いため、編集中の印の記録は送れたかどうかにかかわらず消す。公開サーバーと
// 同期していなければ送らない。送れなければ記録に残してあとで送り直す（retryRemoteDraft）。
func (s *Server) discardRemoteCopies(ctx context.Context, ids []string, titles map[string]string) {
	for _, id := range ids {
		s.noteRemoteCheckout(ctx, id, "", false, time.Time{})
	}
	cfg, _, ok := s.remoteSyncConfig(auth.CanSubmitDraft)
	if !ok || len(ids) == 0 {
		return
	}
	sendCtx, cancel := remoteSyncContext(ctx, remoteQuickSyncTimeout+time.Duration(len(ids))*time.Second)
	defer cancel()
	for _, id := range ids {
		s.discardTrackedRemoteCopy(sendCtx, cfg, id, titles[id])
	}
}

func (s *Server) discardTrackedRemoteCopy(ctx context.Context, cfg remoteConfig, id, title string) {
	defer s.lockRemoteArticle(id)()
	destination, ok := s.remoteDestination(cfg)
	if !ok {
		return
	}
	err := s.discardRemoteCopy(ctx, cfg, id)
	if err != nil {
		s.echo.Logger.Warnf("remote discard article %s: %v", id, err)
	}
	s.recordRemoteArticleResult(destination, remoteDirtyArticle{ID: id, Title: title, Op: remoteArticleSaveDraft}, err)
}
