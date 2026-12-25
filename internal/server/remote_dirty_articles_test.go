package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// 共有の編集者招待で、書き手がオフラインで移した下書きを編集者が完全に削除しても、
// 送り直すのは書き手が見た版・操作できた範囲だけ。別の PC の印も引き継がない。
func TestRemoteDirtyWriterDeleteKeepsOriginalAuthority(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "共有の編集者", auth.RoleEditor)
	s := e.local.server
	writer, ed := e.local.loggedIn(studentA), e.local.loggedIn(chief)
	var offline atomic.Bool
	sent := make(chan SyncRequest, 8)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var req SyncRequest
		if json.Unmarshal(data, &req) == nil && req.Action == SyncActionDeleteArticle {
			sent <- req
			if offline.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		e.remote.server.Handler().ServeHTTP(w, r)
	}))
	onCleanup(t, proxy.Close)
	cfg := s.loadRemoteConfig()
	cfg.URL = proxy.URL
	if err := s.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"published", "checked-out"} {
		id := syncedDraft(t, e, writer, "書き手の下書き", scenario, article.KindPost)
		original := e.local.mustGetArticle(id)
		offline.Store(true)
		expectRedirect(t, writer.postForm("/admin/articles/"+id+"/delete", url.Values{"force": {"1"}}), "/admin/articles?status=deleted")
		if scenario == "published" {
			if _, err := e.remote.db.Exec("UPDATE articles SET status = 'published', published_at = ? WHERE id = ?", ago(time.Hour), id); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := e.remote.server.articles.SetCheckout(t.Context(), id, "他の編集者", "other-pc", time.Now()); err != nil {
				t.Fatal(err)
			}
			expectRedirect(t, ed.postForm("/admin/articles/"+id+"/purge", nil), "/admin/articles?status=deleted")
		}
		offline.Store(false)
		s.RetryRemoteDraftSyncs(t.Context())
		if len(sent) < 2 {
			t.Fatalf("%s: only %d delete requests", scenario, len(sent))
		}
		for len(sent) > 0 {
			req := <-sent
			if !req.UnpublishedOnly || req.Force || !equalSyncDate(req.BaseUpdatedAt, original.RemoteUpdatedAt) || req.BaseFingerprint != original.RemoteFingerprint {
				t.Errorf("%s: unsafe delete: unpublishedOnly=%t force=%t base=%v fp=%q", scenario, req.UnpublishedOnly, req.Force, req.BaseUpdatedAt, req.BaseFingerprint)
			}
		}
		// 公開されていれば利用者に選んでもらう。ほかの PC で編集中なら、閉じるまで届かない（閉じれば届く）。
		if item := s.remoteDirtyArticles()[id]; item.Conflict() != (scenario == "published") || !item.Conflict() && item.ErrorCode != SyncCheckedOutCode {
			t.Errorf("%s: record after retry: %+v", scenario, item)
		}
		got, err := e.remote.server.articles.GetByID(id)
		if err != nil || scenario == "published" && got.Status != article.StatusPublished || scenario == "checked-out" && got.CheckedOutClient != "other-pc" {
			t.Errorf("%s: server copy = %+v, %v", scenario, got, err)
		}
		if scenario == "checked-out" {
			if err := e.remote.server.articles.ClearCheckout(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			s.RetryRemoteDraftSyncs(t.Context())
			if _, err := e.remote.server.articles.GetByID(id); !errors.Is(err, article.ErrNotFound) || s.remoteDirtyArticles()[id].ID != "" {
				t.Errorf("after the other PC closed it: %v, %+v", err, s.remoteDirtyArticles()[id])
			}
		}
	}
}

func TestRemoteDirtyPurgeDoesNotRepeatDeliveredTrash(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	s := e.local.server
	ed := e.local.loggedIn(chief)
	proxy := newSyncProxy(t, e.remote)
	proxy.configureVia(e, "佐藤", auth.RoleEditor)
	proxy.mu.Lock()
	proxy.block = func(action string, n int) (string, bool) {
		return "", n == 1 && (action == SyncActionDeleteArticle || action == SyncActionPurgeArticle)
	}
	proxy.mu.Unlock()
	id := syncedDraft(t, e, ed, "二段階の削除", "retry-purge", article.KindPost)
	expectRedirect(t, ed.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted")
	expectRedirect(t, ed.postForm("/admin/articles/"+id+"/purge", nil), "/admin/articles?status=deleted")
	if got := e.remote.getArticle(id).Status; got != article.StatusDeleted {
		t.Fatalf("trash did not arrive before purge: %v", got)
	}
	if err := e.remote.server.articles.RestoreFromTrash(id); err != nil {
		t.Fatal(err)
	}
	s.RetryRemoteDraftSyncs(t.Context())
	if proxy.count(SyncActionDeleteArticle, id) != 2 || proxy.count(SyncActionPurgeArticle, id) != 2 {
		t.Error("retry after a delivered trash should only send purge_article")
	}
	if got, err := e.remote.server.articles.GetByID(id); err != nil || got.Status != article.StatusDraft {
		t.Errorf("restored article after purge retry: %+v, %v", got, err)
	}
}

func TestRemoteDirtyFailedLocalPurgeRestoresQueue(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	s := e.local.server
	ed := e.local.loggedIn(chief)
	fail, _ := remoteArticleFailureProxy(t, e, SyncActionDeleteArticle, http.StatusServiceUnavailable, "")
	moved := syncedDraft(t, e, ed, "移動済み", "moved", article.KindPost)
	pending := syncedDraft(t, e, ed, "移動待ち", "pending", article.KindPost)
	expectRedirect(t, ed.postForm("/admin/articles/"+moved+"/delete", nil), "/admin/articles?status=deleted")
	fail.Store(true)
	expectRedirect(t, ed.postForm("/admin/articles/"+pending+"/delete", nil), "/admin/articles?status=deleted")
	before := s.getSetting(remoteSettingDirtyArticles, "")
	if _, err := e.local.db.Exec(`CREATE TRIGGER reject_purge BEFORE DELETE ON articles BEGIN SELECT RAISE(ABORT, 'purge failed'); END`); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, ed.postForm("/admin/articles/trash/empty", nil), http.StatusInternalServerError)
	if after := s.getSetting(remoteSettingDirtyArticles, ""); before == "" || before != after {
		t.Fatalf("queue after failed local purge = %s, want %s", after, before)
	}
	if e.remote.getArticle(moved).Status != article.StatusDeleted || e.remote.getArticle(pending).Status != article.StatusDraft {
		t.Error("failed purge changed a server article")
	}
}

func remoteArticleFailureProxy(t *testing.T, env *remoteEnv, action string, status int, code string) (*atomic.Bool, *atomic.Int32) {
	t.Helper()
	fail, calls := new(atomic.Bool), new(atomic.Int32)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if bytes.Contains(body, []byte(`"action":"`+action+`"`)) {
			calls.Add(1)
			if fail.Load() {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"code":"`+code+`","message":"raw proxy error"}`)
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		env.remote.server.Handler().ServeHTTP(w, r)
	}))
	onCleanup(t, proxy.Close)
	cfg := env.local.server.loadRemoteConfig()
	cfg.URL = proxy.URL
	if err := env.local.server.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	return fail, calls
}

// articleWarning は、編集画面 body の、公開サーバーに届いていない記事の知らせを返す。同じことを伝える別の枠が無いことも確かめる。
func articleWarning(t *testing.T, body string) string {
	t.Helper()
	expectNotContains(t, body, `id="remote-open-conflict"`, `id="remote-update-banner"`)
	return between(t, body, `id="remote-article-warning"`, `</section>`)
}

// choicesIn は、知らせ warning に見えている、選ぶボタンの名前を返す。
func choicesIn(t *testing.T, warning string) []string {
	t.Helper()
	var names []string
	for _, group := range strings.Split(warning, "data-remote-choice=")[1:] {
		if strings.HasPrefix(group[strings.IndexByte(group[1:], '"')+2:], " hidden") {
			continue
		}
		for _, button := range strings.Split(group, "<button ")[1:] {
			names = append(names, strings.TrimSpace(between(t, button, ">", "</button>")))
		}
	}
	return names
}

func TestRemoteDirtyArticleVersionMismatchAndRetry(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	fail, _ := remoteArticleFailureProxy(t, env, SyncActionPublishArticle, http.StatusPreconditionFailed, "version_mismatch")
	fail.Store(true)
	adm := env.local.loggedIn(admin)
	saveStructure(t, adm, "記事と一緒に反映するメニュー")
	form := articleFormFor("サーバーに届かなかった記事", "dirty-article", "publish")
	loc := expectRedirect(t, adm.postForm("/admin/articles/new", form), "/admin/articles/")
	expectFlash(t, loc, "remote_publish_failed")
	id := editPathPattern.FindStringSubmatch(loc)[1]

	if stored := env.local.server.getSetting(remoteSettingDirtyArticles, ""); !strings.Contains(stored, id) || !strings.Contains(stored, "version_mismatch") {
		t.Fatalf("article failure was not persisted: %s", stored)
	}
	adm = env.local.loggedIn(admin)
	dashboard := adm.get("/admin")
	expectStatus(t, dashboard, http.StatusOK)
	expectContains(t, dashboard.Body, `id="remote-dirty-banner"`, `id="remote-push-settings"`, "サーバーに届かなかった記事")
	expectNotContains(t, dashboard.Body, "raw proxy error")
	expectContains(t, adm.get("/admin/articles?status=published").Body, "サーバー未反映")
	expectContains(t, adm.get("/admin/articles/"+id+"/edit").Body, `id="remote-article-warning"`, "両方を最新版")
	editorPage := env.local.loggedIn(chief).get("/admin")
	expectContains(t, editorPage.Body, `id="remote-dirty-banner"`, `id="remote-push-settings"`, "サーバーに届かなかった記事")
	expectNotContains(t, editorPage.Body, `data-remote-dirty-item=`) // 編集者が送れない設定は並べない。

	fail.Store(false)
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, nil), http.StatusOK)
	if got := env.remote.mustGetArticle(id); got.Status != article.StatusPublished {
		t.Fatalf("remote status = %s", got.Status)
	}
	if stored := env.local.server.getSetting(remoteSettingDirtyArticles, ""); stored != "" {
		t.Fatalf("failure remained after retry: %s", stored)
	}
	if dirty := env.local.remoteDirtyList(); dirty != "" {
		t.Fatalf("settings remained after retry: %s", dirty)
	}
	expectNotContains(t, adm.get("/admin").Body, `id="remote-dirty-banner"`)
	expectNotContains(t, adm.get("/admin/articles/"+id+"/edit").Body, `id="remote-article-warning"`)
	expectNotContains(t, adm.get("/admin/articles?status=published").Body, "サーバー未反映")
}

func TestRemoteDirtyArticleConflictSkippedUntilManualResend(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	_, calls := remoteArticleFailureProxy(t, env, SyncActionPublishArticle, http.StatusConflict, SyncConflictCode)
	adm := env.local.loggedIn(admin)
	id := publishForTakeDown(t, env, adm, "dirty-conflict")
	at := bumpRemote(t, env, id, "公開サーバーで直した題名", "公開サーバーで直した本文")
	form := articleFormFor("変更した記事", "dirty-conflict", "publish")
	loc := expectRedirect(t, adm.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit")
	expectFlash(t, loc, "remote_publish_conflict")
	page := adm.get("/admin/articles/" + id + "/edit")
	if warning := articleWarning(t, page.Body); !strings.Contains(warning, "公開サーバー側で変更されています。") || !slices.Equal(choicesIn(t, warning), []string{"公開サーバーとの違いを確認する"}) {
		t.Errorf("warning in the editor = %s", warning)
	}
	before := calls.Load()
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, nil), http.StatusOK)
	if got := calls.Load(); got != before {
		t.Fatalf("bulk push retried a conflict: calls = %d, want %d", got, before)
	}
	if got := env.remote.mustGetArticle(id).Title; got != "公開サーバーで直した題名" {
		t.Fatalf("bulk push overwrote the remote article: %q", got)
	}
	expectContains(t, adm.get("/admin").Body, `id="remote-dirty-banner"`, "変更した記事")
	expectStatus(t, adm.postJSON("/admin/remote/articles/"+id+"/publish", url.Values{"base_updated_at": {at.Format(time.RFC3339Nano)}}, nil), http.StatusOK)
	expectNotContains(t, adm.get("/admin").Body, `id="remote-dirty-banner"`)
}

func TestRemoteDirtyArticleStandbyWithStaticPublishing(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	adm := env.local.loggedIn(admin)
	saveFolderDestination(t, adm, t.TempDir())
	env.configure("root", auth.RoleAdmin)
	fail, calls := remoteArticleFailureProxy(t, env, SyncActionPublishArticle, http.StatusPreconditionFailed, "version_mismatch")
	pushToServer(t, adm)
	fail.Store(true)
	loc := expectRedirect(t, adm.postForm("/admin/articles/new",
		articleFormFor("未反映を保持する記事", "dirty-standby", "publish")), "/admin/articles/")
	expectFlash(t, loc, "remote_publish_failed")
	id := editPathPattern.FindStringSubmatch(loc)[1]
	expectContains(t, adm.get("/admin").Body, `id="remote-dirty-banner"`, "未反映を保持する記事")
	expectRedirect(t, adm.postForm("/admin/publish/method", url.Values{"method": {"static"}}), "/admin/publish")
	expectNotContains(t, adm.get("/admin").Body, `id="remote-dirty-banner"`)
	expectNotContains(t, adm.get("/admin/articles?status=published").Body, `data-remote-article-badge="`+id+`"`)
	expectNotContains(t, adm.get("/admin/articles/"+id+"/edit").Body, `id="remote-article-warning"`)

	saveStructure(t, adm, "反映できるサイト構成")
	before := calls.Load()
	fail.Store(false)
	var pushed settingsPushResult
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, &pushed), http.StatusOK)
	if got := calls.Load(); got != before || pushed.DirtyArticles.Count != 0 {
		t.Errorf("standby article push calls = %d, want %d; pending displayed = %d", got, before, pushed.DirtyArticles.Count)
	}
	if got := env.local.remoteDirtyList(); got != "" {
		t.Errorf("settings were not synced: %s", got)
	}
	if _, ok := env.local.server.remoteDirtyArticles()[id]; !ok {
		t.Fatal("switching to static publishing lost the pending article")
	}
	expectRedirect(t, adm.postForm("/admin/publish/method", url.Values{"method": {"remote"}, "return": {"remote"}}), "/admin/settings/remote")
	expectContains(t, adm.get("/admin").Body, `id="remote-dirty-banner"`, "未反映を保持する記事")
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, nil), http.StatusOK)
	if got := env.remote.mustGetArticle(id).Status; got != article.StatusPublished {
		t.Fatalf("article after selecting remote publishing = %s, want published", got)
	}
}

func TestRemoteDirtyArticleChangedLocallyRequiresReview(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	fail, calls := remoteArticleFailureProxy(t, env, SyncActionUnpublishArticle, http.StatusPreconditionFailed, "version_mismatch")
	adm := env.local.loggedIn(admin)
	const slug = "dirty-takedown-local-change"
	id := publishForTakeDown(t, env, adm, slug)
	fail.Store(true)
	expectStatus(t, takeDownVia(adm, "draft", id, slug), http.StatusBadGateway)
	changed := env.local.mustGetArticle(id)
	changed.Title = "取り下げの依頼後に修正した記事"
	if err := env.local.server.articles.Save(changed); err != nil {
		t.Fatal(err)
	}

	fail.Store(false)
	before := calls.Load()
	var pushed settingsPushResult
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, &pushed), http.StatusOK)
	shown := pushed.DirtyArticles.Articles[id]
	if shown.Choice != remoteChoicePublish || pushed.DirtyArticles.Retryable || !strings.Contains(shown.Reason, "PC 側の記事の状態が変わりました") {
		t.Errorf("display after detecting local change = %+v", shown)
	}
	if warning := articleWarning(t, adm.get("/admin/articles/"+id+"/edit").Body); !strings.Contains(warning, "PC 側の記事の状態が変わりました") ||
		!slices.Equal(choicesIn(t, warning), []string{"もう一度公開する", "公開をやめる"}) {
		t.Errorf("warning in the editor = %s", warning)
	}
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, nil), http.StatusOK)
	if got := calls.Load(); got != before {
		t.Errorf("bulk push retried a changed take-down: calls = %d, want %d", got, before)
	}
}

func TestRemoteDirtyArticleRetryTakeDown(t *testing.T) {
	t.Parallel()
	// 公開をやめるときは公開サーバーでも下書きに戻し、ゴミ箱へ移すときは公開サーバーでもゴミ箱へ移す。
	for action, tc := range map[string]struct {
		syncAction string
		want       article.Status
	}{
		"draft":  {SyncActionUnpublishArticle, article.StatusDraft},
		"delete": {SyncActionDeleteArticle, article.StatusDeleted},
	} {
		want := tc.want
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			env := newRemoteEnv(t)
			env.configure("root", auth.RoleAdmin)
			fail, _ := remoteArticleFailureProxy(t, env, tc.syncAction, http.StatusPreconditionFailed, "version_mismatch")
			adm := env.local.loggedIn(admin)
			slug := "dirty-takedown-" + action
			id := publishForTakeDown(t, env, adm, slug)
			fail.Store(true)
			expectStatus(t, takeDownVia(adm, action, id, slug), http.StatusBadGateway)
			if a := env.local.mustGetArticle(id); a.Status != article.StatusPublished {
				t.Fatalf("local status after failed take-down = %s", a.Status)
			}
			expectContains(t, adm.get("/admin").Body, `id="remote-dirty-banner"`, "取り下げの確認")
			fail.Store(false)
			expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, nil), http.StatusOK)
			if a := env.local.mustGetArticle(id); a.Status != want {
				t.Errorf("local status after retry = %s, want %s", a.Status, want)
			}
			if a := env.remote.mustGetArticle(id); a.Status != want {
				t.Errorf("remote status after retry = %s, want %s", a.Status, want)
			}
			expectNotContains(t, adm.get("/admin").Body, `id="remote-dirty-banner"`)
		})
	}
}

func TestRemoteDirtyArticleTakeDownConflictReview(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	adm := env.local.loggedIn(admin)
	const slug = "dirty-takedown-conflict"
	id := publishForTakeDown(t, env, adm, slug)
	remote := env.remote.mustGetArticle(id)
	remote.Title = "公開サーバーで修正した題"
	if err := env.remote.server.articles.Save(remote); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, takeDownVia(adm, "draft", id, slug), http.StatusBadGateway)
	expectContains(t, adm.get("/admin/articles/"+id+"/edit").Body, "公開サーバー側で変更", "公開サーバーとの違いを確認する")
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, nil), http.StatusOK)
	if got := env.remote.mustGetArticle(id); got.Status != article.StatusPublished || got.Title != remote.Title {
		t.Fatalf("bulk push changed the remote version: status=%s title=%s", got.Status, got.Title)
	}
	var diff remoteConflictView
	path := "/admin/remote/pending/" + id + "/pull-latest"
	expectStatus(t, adm.postJSON(path, nil, &diff), http.StatusConflict)
	if diff.ServerTitle != remote.Title {
		t.Fatalf("server title in comparison = %q, want %q", diff.ServerTitle, remote.Title)
	}
	expectStatus(t, adm.postJSON(path, url.Values{
		"base_updated_at": {diff.ServerUpdatedAt.Format(time.RFC3339Nano)}, "base_fingerprint": {diff.ServerFingerprint},
	}, nil), http.StatusOK)
	expectFlash(t, expectRedirect(t, adm.postForm("/admin/articles/"+id,
		articleFormFor(remote.Title, slug, "draft")), "/admin/articles/"), "remote_unpublished")
	expectNotContains(t, adm.get("/admin").Body, `id="remote-dirty-banner"`)
}

func TestRemoteDirtyArticleConnectionChange(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	fail, _ := remoteArticleFailureProxy(t, env, SyncActionPublishArticle, http.StatusPreconditionFailed, "version_mismatch")
	fail.Store(true)
	s := env.local.server
	adm := env.local.loggedIn(admin)
	cfg := s.loadRemoteConfig()
	form := articleFormFor("失敗した固定ページ", "dirty-destination", "publish")
	form.Set("kind", "page")
	expectFlash(t, expectRedirect(t, adm.postForm("/admin/articles/new", form), "/admin/articles/"), "remote_publish_failed")
	expectContains(t, adm.get("/admin/articles?kind=page&status=published").Body, "サーバー未反映")
	before := env.local.server.getSetting(remoteSettingDirtyArticles, "")
	if before == "" {
		t.Fatal("no persisted failure")
	}
	cfg.Token = env.remote.token("second-admin", auth.RoleAdmin)
	if err := s.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if got := env.local.server.getSetting(remoteSettingDirtyArticles, ""); got != before {
		t.Fatalf("token change cleared failures: %s", got)
	}
	oldDestination, _ := s.remoteDestination(cfg)
	items := s.remoteDirtyArticles()
	cfg.URL = env.remote.srv.URL
	if err := s.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		s.recordRemoteArticleResult(oldDestination, item, context.DeadlineExceeded)
	}
	if got := env.local.server.getSetting(remoteSettingDirtyArticles, ""); got != "" {
		t.Fatalf("destination change kept failures: %s", got)
	}
	if err := upsertSetting(env.local.db, "remote_dirty_articles", before); err != nil {
		t.Fatal(err)
	}
	if err := s.saveRemoteConfig(remoteConfig{}); err != nil {
		t.Fatal(err)
	}
	if got := env.local.server.getSetting(remoteSettingDirtyArticles, ""); got != "" {
		t.Fatalf("disconnect kept failures: %s", got)
	}
}

func TestRemoteDirtyArticlePendingApprovalRetry(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	fail, _ := remoteArticleFailureProxy(t, env, SyncActionPublishArticle, http.StatusPreconditionFailed, "version_mismatch")
	fail.Store(true)
	id := seedArticle(t, env.remote.db, article.Article{Title: "サーバーの校閲待ち", Status: article.StatusReview})
	before := env.remote.mustGetArticle(id)
	adm := env.local.loggedIn(admin)
	expectStatus(t, adm.postJSON("/admin/remote/pending/"+id+"/publish", url.Values{
		"base_updated_at": {before.UpdatedAt.Format(time.RFC3339Nano)}, "title": {before.Title},
	}, nil), http.StatusBadGateway)
	expectContains(t, adm.get("/admin").Body, `id="remote-dirty-banner"`, before.Title)
	fail.Store(false)
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, nil), http.StatusOK)
	if got := env.remote.mustGetArticle(id).Status; got != article.StatusPublished {
		t.Fatalf("remote status after approval retry = %s, want published", got)
	}
	expectNotContains(t, adm.get("/admin").Body, `id="remote-dirty-banner"`)
}

func TestRemoteDirtyArticleLocalApprovalPublish(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	fail, calls := remoteArticleFailureProxy(t, env, SyncActionPublishArticle, http.StatusPreconditionFailed, "version_mismatch")
	adm := env.local.loggedIn(admin)

	id := seedArticle(t, env.local.db, article.Article{Title: "PC で承認した記事", Status: article.StatusReview})
	loc := expectRedirect(t, adm.postForm("/admin/articles/"+id+"/approve-publish", nil), "/admin/articles/"+id+"/edit")
	expectFlash(t, loc, "remote_published")
	if got := env.remote.mustGetArticle(id); got.Status != article.StatusPublished || got.Title != "PC で承認した記事" {
		t.Fatalf("remote article after approval = %s (%q)", got.Status, got.Title)
	}
	expectNotContains(t, adm.get("/admin").Body, `id="remote-dirty-banner"`)

	fail.Store(true)
	id = seedArticle(t, env.local.db, article.Article{Title: "承認後に送信できなかった記事", Status: article.StatusReview})
	loc = expectRedirect(t, adm.postForm("/admin/articles/"+id+"/approve-publish", nil), "/admin/articles/"+id+"/edit")
	expectFlash(t, loc, "remote_publish_failed")
	if got := env.local.mustGetArticle(id).Status; got != article.StatusPublished {
		t.Fatalf("local status after approval = %s, want published", got)
	}
	if got := env.local.server.remoteDirtyArticles()[id]; got.Op != remoteArticlePublish || got.ErrorCode != "version_mismatch" {
		t.Fatalf("approval failure not recorded: %+v", got)
	}
	expectContains(t, adm.get("/admin").Body, `id="remote-dirty-banner"`, "承認後に送信できなかった記事")

	fail.Store(false)
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, nil), http.StatusOK)
	if got := env.remote.mustGetArticle(id).Status; got != article.StatusPublished || calls.Load() != 3 {
		t.Fatalf("retry left remote status %s after %d sends", got, calls.Load())
	}
	expectNotContains(t, adm.get("/admin").Body, `id="remote-dirty-banner"`)
}

func TestRemoteDirtyArticleLocalizedReasons(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		code string
		en   string
	}{
		{context.DeadlineExceeded, "timeout", "did not respond in time"},
		{&remoteError{Code: remoteCodeUnreachable, Message: "raw error"}, remoteCodeUnreachable, "Could not connect"},
		{&remoteError{Status: http.StatusPreconditionFailed, Code: "version_mismatch"}, "version_mismatch", "different versions"},
		{&remoteError{Status: http.StatusConflict, Code: SyncConflictCode}, SyncConflictCode, "newer version"},
	} {
		code, status := remoteArticleResultCode(tc.err)
		item := remoteDirtyArticle{ErrorCode: code, RemoteStatus: status, Op: remoteArticlePublish}
		if got := item.Reason("en"); code != tc.code || !strings.Contains(got, tc.en) || strings.Contains(got, "raw error") {
			t.Errorf("localized reason for %v = (%q, %q), want (%q, %q)", tc.err, code, got, tc.code, tc.en)
		}
	}
}
