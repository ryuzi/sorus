package server

import (
	"context"
	"encoding/json"
	"errors"
	"hash/crc32"
	"net"
	"net/http"
	"sort"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/i18n"
	"sorus/internal/lock"
)

const (
	remoteSettingDirtyArticles = "remote_dirty_articles"
	remoteArticlePublish       = "publish"
	remoteArticleUnpublish     = "unpublish"
)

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
	if err := s.sendRemoteUnpublish(ctx, cfg, a); err != nil {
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
