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
	// 下書き・ゴミ箱の操作は送れなければ自動で送り直す（RetryRemoteDraftSyncs）。
	remoteArticleSaveDraft = "save_draft"
	remoteArticleDelete    = "delete"
	remoteArticlePurge     = "purge"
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
	// Restore は、この PC でゴミ箱から戻した記事・もう一度公開すると選んだ記事の公開サーバーの写しを、まだゴミ箱から戻せていないこと。
	// 内容を送る前に restore_article で戻す（settleRemoteRestore）。
	Restore bool `json:"restore,omitempty"`
	// Trash は完全削除の前に、未送信のゴミ箱移動を届ける必要があるときだけ立てる。
	Trash bool `json:"trash,omitempty"`
	// UnpublishedOnly は操作した人が書き手だったこと。再送する人・招待の権限で広げない。
	UnpublishedOnly bool `json:"unpublished_only,omitempty"`
}

func (a remoteDirtyArticle) pendingRemoval() bool {
	return a.Op == remoteArticleDelete || a.Op == remoteArticlePurge ||
		a.Op == remoteArticleUnpublish && a.TargetStatus == article.StatusDeleted
}

func (a remoteDirtyArticle) automatic() bool {
	return a.Op == remoteArticleSaveDraft || a.Op == remoteArticleDelete || a.Op == remoteArticlePurge
}

// Conflict は、公開サーバーの記事が、この PC の知っている版から変わっていて送れなかったこと。
func (a remoteDirtyArticle) Conflict() bool { return a.ErrorCode == SyncConflictCode }

// Deleted は、公開する記事が公開サーバーで削除されていて（ゴミ箱に入った・完全に削除された）、送っていないこと。もう一度公開するか、
// 公開をやめるかは、利用者が記事の編集画面で選ぶ（黙って戻さない・作り直さない）。もう一度公開するのに、ゴミ箱から戻せなかったときも同じ。
func (a remoteDirtyArticle) Deleted() bool {
	return a.Op == remoteArticlePublish && a.RemoteAction == "" &&
		(a.ErrorCode == SyncArticleNotFoundCode || a.ErrorCode == SyncRestoreConflictCode || a.ErrorCode == SyncLockedCode && a.Restore)
}

// remoteChoice は、利用者が選ばないと送れない記事について、編集画面で選んでもらうこと。
type remoteChoice string

const (
	// remoteChoiceVersion は、公開サーバーでも変わった記事の、どちらの内容にするか。
	remoteChoiceVersion remoteChoice = "version"
	// remoteChoicePublish は、公開サーバーで削除された記事・送る間に変わった記事を、もう一度公開するか、公開をやめるか。
	remoteChoicePublish remoteChoice = "publish"
)

// Choice は、利用者が選ぶこと（無ければ空）。
func (a remoteDirtyArticle) Choice() remoteChoice {
	switch {
	case a.Conflict():
		return remoteChoiceVersion
	case a.Deleted(), a.ErrorCode == "local_changed":
		return remoteChoicePublish
	}
	return ""
}

// Retryable は「公開サーバーへ反映する」で送れるか。
func (a remoteDirtyArticle) Retryable() bool { return a.Choice() == "" }

// Queued は、つながれば自動で届くので、利用者に知らせない記録か（下書き・ゴミ箱の操作）。公開サーバーが断った（409）なら、つながるだけでは
// 届かないので、その理由を知らせる。
func (a remoteDirtyArticle) Queued() bool {
	return a.automatic() && a.Retryable() && a.RemoteStatus != http.StatusConflict
}

// failed は、送るのに失敗した記録か。まだ送っていない記事（unsentArticles）には、失敗の理由が無い。
func (a remoteDirtyArticle) failed() bool { return a.ErrorCode != "" }

func (a remoteDirtyArticle) Reason(lang string) string {
	switch {
	case !a.failed():
		return ""
	case a.Deleted() && a.ErrorCode == SyncArticleNotFoundCode:
		return i18n.Translate(lang, "remote_dirty_article_deleted")
	case a.ErrorCode == "local_changed":
		return i18n.Translate(lang, "remote_dirty_article_changed")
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

func (s *Server) remoteArticleLockIndex(id string) uint32 {
	return crc32.ChecksumIEEE([]byte(id)) % uint32(len(s.remoteArticleLocks))
}

// lockRemoteArticle serializes sends and receipt recording for the same article.
// A fixed number of locks keeps memory use independent of the article count.
func (s *Server) lockRemoteArticle(id string) func() {
	mu := &s.remoteArticleLocks[s.remoteArticleLockIndex(id)]
	mu.Lock()
	return mu.Unlock
}

func (s *Server) remoteDestination(cfg remoteConfig) (uint64, bool) {
	s.remoteDirtyMu.Lock()
	defer s.remoteDirtyMu.Unlock()
	return s.remoteDestinationRev, cfg.URL != "" && s.getSetting(remoteSettingURL, "") == cfg.URL
}

// remoteArticleMissing は、記事が公開サーバーに無い（またはゴミ箱にある）ために断られたことか。同期 API の応答の code
// （SyncArticleNotFoundCode）でだけ確かめ、同期 API のパスの違いなどの 404 は含めない。
func remoteArticleMissing(err error) bool {
	var re *remoteError
	return errors.As(err, &re) && re.Status == http.StatusNotFound && re.Code == SyncArticleNotFoundCode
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
	if sendErr == nil || item.Op == remoteArticleSaveDraft && remoteArticleMissing(sendErr) {
		// 公開サーバーのゴミ箱にある記事の下書きは、この PC にだけ残す。送り直しても届かないため、送れなかったものにしない。
		if _, exists := items[item.ID]; !exists {
			return
		}
		delete(items, item.ID)
	} else {
		item.UpdatedAt = time.Now().UTC()
		item.ErrorCode, item.RemoteStatus = remoteArticleResultCode(sendErr)
		// ゴミ箱から戻せていない写しは、ほかの送信が失敗しても、送れるまで戻すことを覚えておく。
		if !item.pendingRemoval() {
			item.Restore = item.Restore || items[item.ID].Restore
		}
		items[item.ID] = item
	}
	if err := s.saveRemoteDirtyArticlesLocked(items); err != nil {
		s.echo.Logger.Warnf("record remote result for article %s: %v", item.ID, err)
	}
}

func (s *Server) saveRemoteDirtyArticlesLocked(items map[string]remoteDirtyArticle) error {
	if len(items) == 0 {
		_, err := s.db.Exec("DELETE FROM settings WHERE key = ?", remoteSettingDirtyArticles)
		return err
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return err
	}
	return upsertSetting(s.db, remoteSettingDirtyArticles, string(raw))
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
	case errors.Is(err, errRemoteChanged):
		return "server_changed", 0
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

// remoteDirtyArticleSummary は、公開サーバーへ未反映の記事の要約。共通バナー（layout.html）と、バナーを書き換える JSON（remote_sync.js）で
// 同じものを使う。
//
// Articles（記事一覧の印と編集画面の知らせに使う）のほかは、利用者がすることのある記事だけを数える。自動で送り直す下書き・ゴミ箱の操作は、
// 知らせなくてよい間（Queued）は数えない。
type remoteDirtyArticleSummary struct {
	Count int `json:"count"`
	// Failed は Count のうち、送るのに失敗した記事の数。
	Failed int `json:"failed"`
	// Retryable は「公開サーバーへ反映する」で送れる記事があるか（食い違いなどは、記事ごとに利用者が選んでから送る）。
	Retryable bool `json:"retryable"`
	// Text は件数と1件の題名、Href はその記事を開く画面。
	Text     string                               `json:"text"`
	Href     string                               `json:"href"`
	Articles map[string]remoteDirtyArticleDisplay `json:"articles"`
}

// urgency は、要約で先に見せる順（大きいほど先）。
func (a remoteDirtyArticle) urgency() int {
	switch {
	case !a.Retryable():
		return 2
	case a.failed():
		return 1
	}
	return 0
}

// remoteDirtyArticleDisplay は、編集画面の知らせ（article_edit.html の #remote-article-warning）に出す、届いていない理由と、選んでもらうこと。
type remoteDirtyArticleDisplay struct {
	Reason string       `json:"reason"`
	Choice remoteChoice `json:"choice"`
}

func summarizeRemoteDirtyArticles(lang string, items map[string]remoteDirtyArticle) remoteDirtyArticleSummary {
	summary := remoteDirtyArticleSummary{Articles: make(map[string]remoteDirtyArticleDisplay, len(items))}
	var first remoteDirtyArticle
	for id, item := range items {
		summary.Articles[id] = remoteDirtyArticleDisplay{Reason: item.Reason(lang), Choice: item.Choice()}
		if item.Queued() {
			continue
		}
		summary.Count++
		summary.Retryable = summary.Retryable || item.Retryable()
		if item.failed() {
			summary.Failed++
		}
		// 利用者が選ばないと進まない記事、送るのに失敗した記事、まだ送っていない記事の順に、1件の題名を見せる。
		if urgency := item.urgency() - first.urgency(); first.ID == "" || urgency > 0 ||
			urgency == 0 && (item.UpdatedAt.After(first.UpdatedAt) || item.UpdatedAt.Equal(first.UpdatedAt) && id < first.ID) {
			first = item
		}
	}
	if first.ID != "" {
		title := first.Title
		if title == "" {
			title = i18n.Translate(lang, "js_untitled")
		}
		summary.Text = i18n.Translate(lang, "remote_dirty_articles_summary", summary.Count, title)
		if first.RemoteAction == "" && first.Op != remoteArticlePurge {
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
	item := remoteDirtyArticle{ID: a.ID, Title: a.Title, Op: remoteArticlePublish}
	if opts.Recreate && s.remoteDirtyArticles()[a.ID].Deleted() {
		if err := s.restoreDeletedRemote(ctx, cfg, a); err != nil {
			// ほかの人が編集中で戻せなければ、もう一度公開するかを選ぶところのままにする（Deleted）。
			var re *remoteError
			item.Restore = errors.As(err, &re) && re.Code == SyncLockedCode
			s.recordRemoteArticleResult(destination, item, err)
			return remotePublishOutcome{}, err
		}
		opts.Base, opts.BaseFingerprint = nil, ""
	}
	out, err := s.sendRemoteArticle(ctx, cfg, a, opts, warnf)
	if errors.Is(err, errRemoteSendHalted) && out.Requests == 0 {
		return out, err // 送る前にやめた。送るのに失敗したのではないため、記録しない。
	}
	s.recordRemoteArticleResult(destination, item, errors.Join(err, out.AttachmentsErr))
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
		case item.automatic():
			err = s.retryRemoteDraft(ctx, cfg, &item, a)
		case item.RemoteAction != "":
			err = s.retryRemoteArticleAction(ctx, c, cfg, a, item)
		case item.Op == remoteArticleUnpublish:
			err = s.retryRemoteTakeDown(ctx, c, cfg, a, item)
		case a != nil && a.Status == article.StatusPublished:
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
		err = s.sendRemoteDelete(ctx, cfg, item, false)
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
	// Pending は、送れなかったため remote_dirty_articles に記録したか（あとで送り直す。公開サーバーに断られたものは、編集中のほかは自動では送り直さない）。
	// 公開サーバーのゴミ箱にある記事の下書きは、送れなくても記録しない。
	Pending bool
}

// SyncLocalDraftToRemote は、この PC で下書き保存した記事 articleID を、公開サーバーへ下書きとして同期する（save_draft）。
// 公開サーバーとの自動同期をする設定（remoteSyncConfig）で、記事が下書きのときだけ送る。別の PC や公開サーバーの AI アプリでも、
// 同じ人が続きを書けるようにする。
//
// 送れたら、公開サーバーの版をこの PC の記事の照合の基準にし（acceptDraftSync）、送れていない記録（remote_dirty_articles）を消す。
// 送れなければ（オフライン・通信の失敗・食い違い・ほかの PC の編集中など）「下書きの同期」として記録してエラーを返す。記録は、
// 次の下書き保存・RetryRemoteDraftSyncs・設定の反映（retryRemoteDirtyArticles）で送り直す。公開サーバーのゴミ箱にある記事なら、
// エラーを返すが記録しない（下書きはこの PC にだけ残る。公開するときに、もう一度公開するかを選ぶ）。記事に、公開・取り下げなどほかの操作の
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
	res.Pending = err != nil && !remoteArticleMissing(err)
	return res, err
}

// RetryRemoteDraftSyncs は、送れなかった下書き・ゴミ箱の同期のうち、送り直せるものを送り直し、
// 送れた数を返す。書き手は「公開サーバーへ反映する」（retryRemoteDirtyArticles）を使えないため、画面の操作（記事一覧を開くなど）から呼ぶ。
// 公開サーバーに断られたものは送り直さない。ほかの人が編集中で断られたものだけは、閉じれば届くので送り直す。
func (s *Server) RetryRemoteDraftSyncs(ctx context.Context) int {
	if _, _, ok := s.remoteSyncConfig(auth.CanSubmitDraft); !ok {
		return 0
	}
	items := s.remoteDirtyArticles()
	ids := make([]string, 0, len(items))
	for id, item := range items {
		if item.Queued() || item.automatic() && remoteEditing(item.ErrorCode) {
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
	if current, exists := s.remoteDirtyArticles()[item.ID]; !exists || current.Op != item.Op || !current.UpdatedAt.Equal(item.UpdatedAt) {
		return false
	}
	a, err := s.localArticle(item.ID)
	if err == nil {
		err = s.retryRemoteDraft(ctx, cfg, &item, a)
	}
	if err != nil {
		s.echo.Logger.Warnf("remote retry draft %s: %v", item.ID, err)
	}
	s.recordRemoteArticleResult(destination, item, err)
	return err == nil
}

// retryRemoteDraft は下書き・ゴミ箱の操作を送り直す。削除は操作時の基準と権限で送り、復元された記事には適用しない。
func (s *Server) retryRemoteDraft(ctx context.Context, cfg remoteConfig, item *remoteDirtyArticle, a *article.Article) error {
	switch {
	case a == nil:
		// 自動削除でこの PC から消えた記事も、明示的な移動待ちがある場合だけ先にゴミ箱へ移す。
		item.Trash = item.Op == remoteArticleDelete || item.Op == remoteArticlePurge && item.Trash
		item.Op = remoteArticlePurge
		return s.discardRemoteCopy(ctx, cfg, item)
	case item.Op == remoteArticlePurge:
		return errRemoteTakeDownChanged
	case item.Op == remoteArticleDelete && a.Status == article.StatusDeleted:
		return s.sendRemoteDelete(ctx, cfg, *item, false)
	case item.Op == remoteArticleDelete || a.Status == article.StatusDeleted:
		return nil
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
	wire, category, err := s.remoteArticlePayload(ctx, a)
	if err != nil {
		return res, err
	}
	images, err := s.collectRemoteImages(a)
	if err != nil {
		return res, err
	}
	req := SyncRequest{Action: SyncActionSaveDraft, Article: &wire, Category: category, Images: images, ClientID: s.remoteClientID(ctx)}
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
	if err := s.settleSentCategory(ctx, cfg, a, &wire, out); err != nil {
		return res, err
	}
	res.SlugAdopted, err = s.acceptDraftSync(ctx, cfg, a, wire, out)
	return res, err
}

// --- ゴミ箱の同期 ---

// remoteSyncContext は、画面の操作の中で公開サーバーへ送る同期の ctx を返す。要求が終わっても送り終えられるよう取り消しを外し、
// d で打ち切る。待たせないよう、失敗した要求は送り直さない（送れなかった記録に任せる）。
func remoteSyncContext(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d)
	return context.WithValue(ctx, remoteRetryKey{}, remoteRetryPolicy{Retries: 0}), cancel
}

func remoteTrashItem(a *article.Article, unpublishedOnly bool) remoteDirtyArticle {
	return remoteDirtyArticle{ID: a.ID, Title: a.Title, Op: remoteArticleDelete, Base: a.RemoteUpdatedAt,
		Fingerprint: a.RemoteFingerprint, UnpublishedOnly: unpublishedOnly}
}

// sendRemoteDelete は記事を公開サーバーのゴミ箱へ移す（delete_article）。記事が公開サーバーに無い・すでにゴミ箱にあるときも
// 成功とする。force はほかの PC の編集中の印を引き継ぐか（公開サーバーは、公開の権限の無い招待の force を無視する）。200 の応答でも、
// この記事がゴミ箱にある（または無い）と書かれていなければ、読み取れない応答（remoteCodeUnreadable）として失敗にする。移せたら、
// 公開サーバーで外れたこの PC の編集中の印の記録も消す（ゴミ箱の記事は「届いた原稿」に並ばない）。
func (s *Server) sendRemoteDelete(ctx context.Context, cfg remoteConfig, item remoteDirtyArticle, force bool) error {
	id := item.ID
	var out SyncTrashResponse
	err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionDeleteArticle, ArticleID: id, Force: force, ClientID: s.remoteClientID(ctx),
		BaseUpdatedAt: item.Base, BaseFingerprint: item.Fingerprint, UnpublishedOnly: item.UnpublishedOnly}, &out)
	if err != nil {
		return err
	}
	if out.Action != SyncActionDeleteArticle || out.ArticleID != id || (out.Status != article.StatusDeleted && out.Status != "") {
		return &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable,
			Message: fmt.Sprintf("公開サーバーのゴミ箱への移動の応答が記事 %s のものではありません（action=%q article=%q status=%q）",
				id, out.Action, out.ArticleID, out.Status)}
	}
	s.noteRemoteCheckout(ctx, cfg, id, "", false, time.Time{})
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

// discardRemoteCopy は公開サーバーのゴミ箱に残っている写しだけを消す。未送信の移動があるときだけ、
// 操作時の版・権限で移動を先に送る。ほかの PC の印は引き継がず、移動・完全削除の競合は記録に残す。
func (s *Server) discardRemoteCopy(ctx context.Context, cfg remoteConfig, item *remoteDirtyArticle) error {
	info, err := parseRemoteToken(cfg.Token, s.now())
	if err != nil {
		return err
	}
	if item.Trash {
		if err := s.sendRemoteDelete(ctx, cfg, *item, false); err != nil {
			return err
		}
		item.Trash = false // 完全削除だけが失敗したときに、移動を繰り返さない。
	}
	if !auth.CanPublish(info.Role) {
		return nil // 書き手の招待では公開サーバーのゴミ箱の自動削除に任せる。
	}
	return sendRemotePurge(ctx, cfg, item.ID)
}

// callRemoteRestore は公開サーバーの記事 id をゴミ箱から下書きに戻す（restore_article）。200 の応答でも、この記事がゴミ箱の外にあり、
// 照合の基準にする版が書かれていなければ、読み取れない応答（remoteCodeUnreadable）として失敗にする。
func callRemoteRestore(ctx context.Context, cfg remoteConfig, id string) (SyncTrashResponse, error) {
	var out SyncTrashResponse
	if err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionRestoreArticle, ArticleID: id}, &out); err != nil {
		return out, err
	}
	if out.Action != SyncActionRestoreArticle || out.ArticleID != id || out.UpdatedAt == nil || out.Fingerprint == "" ||
		out.Status == article.StatusDeleted {
		return out, &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable}
	}
	return out, nil
}

// restoreDeletedRemote は、公開サーバーで削除された記事 a を、利用者がもう一度公開すると選んだときに、送れるようにする。ゴミ箱にあれば
// 下書きに戻し、戻した版を照合の基準にする。完全に削除されていれば基準を消す（新しい記事として送る）。ほかの人がすでに戻していれば
// 基準は変えない（その後に変えた内容を上書きせず、送ったときに食い違いとして見せる）。呼び出し側は lockRemoteArticle で同じ記事の
// 送信を排他しておく。
func (s *Server) restoreDeletedRemote(ctx context.Context, cfg remoteConfig, a *article.Article) error {
	out, err := callRemoteRestore(ctx, cfg, a.ID)
	switch {
	case remoteArticleMissing(err):
		return s.replaceSentBaseline(ctx, cfg, a, nil, "")
	case err != nil || !out.Changed:
		return err
	}
	return s.replaceSentBaseline(ctx, cfg, a, out.UpdatedAt, out.Fingerprint)
}

// restoreRemoteArticle は、この PC でゴミ箱から戻した記事 a の公開サーバーの写しを、ゴミ箱から下書きに戻す（restore_article）。
// 写しが公開サーバーに無ければ、照合の基準を消して成功とする（次の下書きの同期で作り直す）。公開サーバーが扱わせない写し（403）は
// 戻さずに成功とする。戻した写しが、この PC の記事か最後に
// 同期したときの写しと同じ内容なら、応答の更新日時と印を照合の基準にする（自分のゴミ箱への移動と復元を食い違いと見なさない）。
// ほかの人がその後に変えていれば基準は進めず、次に送るときに食い違いとして見せる。呼び出し側は lockRemoteArticle で同じ記事の
// 送信を排他しておく。
func (s *Server) restoreRemoteArticle(ctx context.Context, cfg remoteConfig, a *article.Article) error {
	out, err := callRemoteRestore(ctx, cfg, a.ID)
	var re *remoteError
	switch {
	case remoteArticleMissing(err):
		return s.replaceSentBaseline(ctx, cfg, a, nil, "")
	case errors.As(err, &re) && re.Status == http.StatusForbidden:
		// 公開サーバーが扱わせない写し（ほかの人の記事）は戻さない。内容を送れば、公開サーバーが同じく断る。
		return nil
	case err != nil:
		return err
	}
	wire, err := s.remoteSyncArticle(ctx, a)
	if err != nil {
		return err
	}
	if out.Fingerprint != wire.fingerprint() && out.Fingerprint != a.RemoteFingerprint {
		return nil
	}
	return s.replaceSentBaseline(ctx, cfg, a, out.UpdatedAt, out.Fingerprint)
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
func (s *Server) trashRemoteDraft(ctx context.Context, a *article.Article, force, unpublishedOnly bool, commit func() error) (string, error) {
	cfg, _, ok := s.remoteSyncConfig(auth.CanSubmitDraft)
	if !ok {
		return "deleted", commit()
	}
	defer s.lockRemoteArticle(a.ID)()
	destination, track := s.remoteDestination(cfg)
	if !track {
		return "deleted", commit()
	}
	// 同じ記事の送信を待っている間に、版を変えずに照合の基準だけが記録された可能性がある。
	current, err := s.articles.GetByID(a.ID)
	if err != nil {
		return "", err
	}
	if current.Version != a.Version || current.Status != a.Status {
		return "", article.ErrChanged
	}
	if !s.hasRemoteCopy(current) {
		return "deleted", commit()
	}
	item := remoteTrashItem(current, unpublishedOnly)
	sendCtx, cancel := remoteSyncContext(ctx, remoteQuickSyncTimeout)
	sendErr := s.sendRemoteDelete(sendCtx, cfg, item, force)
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
	s.recordRemoteArticleResult(destination, item, sendErr)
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

// hasRemoteCopy は同期済みの写しか、送信が完了したかどうかまだ分からない記事かを返す。
func (s *Server) hasRemoteCopy(a *article.Article) bool {
	if a.RemoteUpdatedAt != nil || a.RemoteFingerprint != "" {
		return true
	}
	_, pending := s.remoteDirtyArticles()[a.ID]
	return pending
}

// purgeLocalTrash はこの PC の記事が消える前に、対象全件の完全削除待ちを記録する。
// 操作中に送り直しが割り込まないよう、同じロックを重ねて取らず、常に番号順に取る。
func (s *Server) purgeLocalTrash(ctx context.Context, ids []string, purge func() (article.PurgeResult, error)) (article.PurgeResult, error) {
	cfg := s.loadRemoteConfig()
	if len(ids) == 0 || !cfg.connected() {
		return purge()
	}
	var needed [len(s.remoteArticleLocks)]bool
	for _, id := range ids {
		needed[s.remoteArticleLockIndex(id)] = true
	}
	for i, need := range needed {
		if need {
			s.remoteArticleLocks[i].Lock()
			defer s.remoteArticleLocks[i].Unlock()
		}
	}
	s.remoteDirtyMu.Lock()
	defer s.remoteDirtyMu.Unlock()
	if s.loadRemoteConfig().URL != cfg.URL {
		return purge()
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return article.PurgeResult{}, err
	}
	var rows []article.Article
	if err := s.db.SelectContext(ctx, &rows, `SELECT id, title, remote_updated_at, remote_fingerprint FROM articles
		WHERE status = ? AND id IN (SELECT value FROM json_each(?))`, article.StatusDeleted, string(raw)); err != nil {
		return article.PurgeResult{}, fmt.Errorf("server: read trash for purge: %w", err)
	}
	items := s.remoteDirtyArticles()
	previous := make(map[string]remoteDirtyArticle)
	for _, a := range rows {
		old := items[a.ID]
		// 保存待ちだけでは移動を依頼されたと見なさない。
		move := old.Op == remoteArticleDelete
		if !move && a.RemoteUpdatedAt == nil && a.RemoteFingerprint == "" {
			continue
		}
		previous[a.ID] = old
		item := remoteTrashItem(&a, false)
		if move {
			item = old
		}
		item.Op, item.Trash, item.UpdatedAt = remoteArticlePurge, move, time.Now().UTC()
		items[a.ID] = item
	}
	if len(previous) == 0 {
		return purge()
	}
	if err := s.saveRemoteDirtyArticlesLocked(items); err != nil {
		return article.PurgeResult{}, fmt.Errorf("server: queue remote purges: %w", err)
	}
	res, err := purge()
	// ゴミ箱から戻されていたなど、実際には消さなかった記事には元の記録を戻す。
	for _, id := range res.IDs {
		delete(previous, id)
	}
	if len(previous) > 0 {
		for id, old := range previous {
			if old.ID == "" {
				delete(items, id)
			} else {
				items[id] = old
			}
		}
		err = errors.Join(err, s.saveRemoteDirtyArticlesLocked(items))
	}
	return res, err
}

// discardRemoteCopies は完全に削除できた記事の印を消し、記録済みの操作だけを送る。
// 送れなければ RetryRemoteDraftSyncs に任せる。
func (s *Server) discardRemoteCopies(ctx context.Context, ids []string) {
	if len(ids) == 0 {
		return
	}
	sendCtx, cancel := remoteSyncContext(ctx, remoteQuickSyncTimeout+time.Duration(len(ids))*time.Second)
	defer cancel()
	items := s.remoteDirtyArticles()
	for _, id := range ids {
		s.noteRemoteCheckout(ctx, s.loadRemoteConfig(), id, "", false, time.Time{})
		if item := items[id]; item.Op == remoteArticlePurge && item.Retryable() && sendCtx.Err() == nil {
			s.retryTrackedDraft(sendCtx, item)
		}
	}
}
