package server

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/mcp"
)

func TestTrashRemoteRestoreRequiresLocalAccessAndSyncHistory(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "共有の編集者", auth.RoleEditor)
	proxy := newSyncProxy(t, e.remote)
	proxy.configureVia(e, "共有の編集者", auth.RoleEditor)
	ed, writer := e.local.loggedIn(chief), e.local.loggedIn(studentA)
	other := syncedDraft(t, e, ed, "編集者の下書き", "editors-draft", article.KindPost)
	own := writer.createArticle("この PC 限りの下書き", "同期しない原稿")
	expectRedirect(t, ed.postForm("/admin/articles/"+other+"/delete", nil), "/admin/articles?status=deleted")
	expectRedirect(t, writer.postForm("/admin/articles/"+own+"/delete", nil), "/admin/articles?status=deleted")
	proxy.reset()
	if res := writer.postForm("/admin/articles/"+other+"/restore", nil); res.StatusCode != http.StatusForbidden {
		t.Errorf("restoring another user's draft returned HTTP %d", res.StatusCode)
	}
	if e.local.mustGetArticle(other).Status != article.StatusDeleted || e.remote.getArticle(other).Status != article.StatusDeleted {
		t.Error("writer restored another user's draft")
	}
	expectRedirect(t, writer.postForm("/admin/articles/"+own+"/restore", nil), "/admin/articles?status=deleted")
	if e.local.mustGetArticle(own).Status != article.StatusDraft {
		t.Error("local-only draft was not restored")
	}
	if _, err := e.remote.server.articles.GetByID(own); !errors.Is(err, article.ErrNotFound) {
		t.Fatalf("local-only draft on server after restore: %v", err)
	}
	if proxy.count(SyncActionRestoreArticle, "") != 0 || proxy.count(SyncActionSaveDraft, "") != 0 {
		t.Error("restore sent an unauthorized or local-only draft")
	}
}

func TestTrashRemoteEmptyProtectsRestoredCopies(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	proxy := newSyncProxy(t, e.remote)
	proxy.configureVia(e, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	live := syncedDraft(t, e, ed, "再公開した記事", "live-again", article.KindPost)
	editing := syncedDraft(t, e, ed, "編集中のページ", "editing-again", article.KindPage)
	local := ed.createArticle("この PC にしかない記事", "本文")
	for _, id := range []string{live, editing, local} {
		expectRedirect(t, ed.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted")
		if id != local {
			if err := e.remote.server.articles.RestoreFromTrash(id); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := e.remote.db.Exec("UPDATE articles SET status = 'published', published_at = ? WHERE id = ?", ago(time.Hour), live); err != nil {
		t.Fatal(err)
	}
	if err := e.remote.server.articles.SetCheckout(t.Context(), editing, "鈴木", "another-pc", time.Now()); err != nil {
		t.Fatal(err)
	}
	proxy.reset()
	expectRedirect(t, ed.postForm("/admin/articles/trash/empty", nil), "/admin/articles?status=deleted")
	if proxy.count(SyncActionDeleteArticle, "") != 0 || proxy.count(SyncActionPurgeArticle, "") != 2 || proxy.count(SyncActionPurgeArticle, local) != 0 {
		t.Error("emptying old trash must only send purge_article for previously synced copies")
	}
	for _, id := range []string{live, editing} {
		if item := e.local.server.remoteDirtyArticles()[id]; !item.Conflict() || item.Retryable() {
			t.Errorf("unrecorded purge conflict: %+v", item)
		}
		got, err := e.remote.server.articles.GetByID(id)
		if err != nil || id == live && got.Status != article.StatusPublished || id == editing && got.CheckedOutClient != "another-pc" {
			t.Errorf("server copy was not protected: %+v, %v", got, err)
		}
	}
}

// 下書きの送り直しだけが残り、ゴミ箱への移動を同期しなかった場合は、移動の許可を推測しない。
func TestTrashRemotePurgeDoesNotConvertDraftSaveToDelete(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	fail, _ := remoteArticleFailureProxy(t, e, SyncActionSaveDraft, http.StatusServiceUnavailable, "")
	id := syncedDraft(t, e, ed, "未送信の保存", "pending-save", article.KindPost)
	fail.Store(true)
	s := e.local.server
	if res, err := s.SyncLocalDraftToRemote(t.Context(), id); err == nil || !res.Pending {
		t.Fatalf("expected a pending draft save: %+v, %v", res, err)
	}
	if err := s.articles.SoftDelete(id); err != nil {
		t.Fatal(err)
	}
	expectRedirect(t, ed.postForm("/admin/articles/"+id+"/purge", nil), "/admin/articles?status=deleted")
	if got, err := e.remote.server.articles.GetByID(id); err != nil || got.Status != article.StatusDraft {
		t.Errorf("a queued save deleted the remote draft: %+v, %v", got, err)
	}
	if item := s.remoteDirtyArticles()[id]; !item.Conflict() || item.Op != "purge" {
		t.Errorf("missing purge conflict: %+v", item)
	}
}

func TestTrashRemoteOfflinePurgeHiddenUntilDelivered(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	e.local.setAIEnabled(true)
	s := e.local.server
	proxy := newSyncProxy(t, e.remote)
	proxy.configureVia(e, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	draft := syncedDraft(t, e, ed, "オフライン削除", "offline-purge", article.KindPost)
	page := syncedDraft(t, e, ed, "オフライン削除ページ", "offline-purge-page", article.KindPage)
	trashed := syncedDraft(t, e, ed, "移動は送れた", "purge-only", article.KindPost)
	expectRedirect(t, ed.postForm("/admin/articles/"+trashed+"/delete", nil), "/admin/articles?status=deleted")
	var offline atomic.Bool
	offline.Store(true)
	proxy.mu.Lock()
	proxy.block = func(action string, n int) (string, bool) {
		if action == SyncActionPurgeArticle && n == 1 {
			// 最初の送信を待っている間も、空にした全件を保護する。
			items := s.remoteDirtyArticles()
			for _, id := range []string{page, trashed} {
				if items[id].Op != "purge" {
					t.Errorf("purge for %s not queued before first send: %+v", id, items[id])
				}
			}
		}
		return "", offline.Load() && (action == SyncActionDeleteArticle || action == SyncActionPurgeArticle)
	}
	proxy.mu.Unlock()
	for _, id := range []string{draft, page} {
		expectRedirect(t, ed.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted")
	}
	expectRedirect(t, ed.postForm("/admin/articles/"+draft+"/purge", nil), "/admin/articles?status=deleted")
	expectRedirect(t, ed.postForm("/admin/articles/trash/empty", nil), "/admin/articles?status=deleted")
	for _, id := range []string{draft, page, trashed} {
		if item := s.remoteDirtyArticles()[id]; item.Op != "purge" || !item.Retryable() {
			t.Errorf("missing pending purge for %s: %+v", id, item)
		}
	}
	// 読み取りだけが先に復旧し、別の PC がページを公開した。
	if _, err := e.remote.db.Exec("UPDATE articles SET status = 'published', published_at = ? WHERE id = ?", ago(time.Hour), page); err != nil {
		t.Fatal(err)
	}
	seedRemoteLiveProposal(t, e, page, proposalA, mcp.ProposalChanges{Title: newTitle("変更案")})
	for _, id := range []string{draft, page} {
		expectNotListedRemotely(t, ed, id)
		if res, err := s.AutoReceiveForEdit(t.Context(), id, authUser(chief)); err != nil || res.Received || res.Server != nil || res.CheckedOut {
			t.Errorf("auto-received %s during purge: %+v, %v", id, res, err)
		}
	}
	if own, err := s.fetchOwnRemoteArticles(t.Context(), s.loadRemoteConfig()); err != nil || slices.Contains(pendingIDs(own), draft) {
		t.Errorf("own drafts during purge: %v, %v", pendingIDs(own), err)
	}
	if res, err := s.SyncPublishedFromRemote(t.Context(), authUser(chief)); err != nil || len(res.articles) != 0 || len(res.Received) != 0 {
		t.Errorf("published sync during purge: %+v, %v", res, err)
	}
	for _, path := range []string{"/admin/articles?status=draft", "/admin/articles?kind=page&scope=published"} {
		if d := renderedPage[listData](t, e.local, ed, path); len(d.Rows) != 0 {
			t.Errorf("purged rows reappeared at %s: %v", path, listRowIDs(d))
		}
	}
	offline.Store(false)
	s.RetryRemoteDraftSyncs(t.Context())
	for _, id := range []string{draft, page, trashed} {
		if _, err := s.articles.GetByID(id); !errors.Is(err, article.ErrNotFound) {
			t.Errorf("purged article %s reappeared on this PC: %v", id, err)
		}
		if id == page {
			if item := s.remoteDirtyArticles()[id]; !item.Conflict() || item.Retryable() {
				t.Errorf("republished page conflict = %+v", item)
			}
			if a, err := e.remote.server.articles.GetByID(id); err != nil || a.Status != article.StatusPublished {
				t.Errorf("republished page after retry = %+v, %v", a, err)
			}
			continue
		}
		if _, err := e.remote.server.articles.GetByID(id); !errors.Is(err, article.ErrNotFound) {
			t.Errorf("purge of %s not delivered: %v", id, err)
		}
		if _, pending := s.remoteDirtyArticles()[id]; pending {
			t.Errorf("purge of %s still pending after delivery", id)
		}
	}
}

// PC のゴミ箱と公開サーバーの同期（docs/architecture/sync.md「ゴミ箱の同期」）。PC で記事をゴミ箱へ移す・戻す・完全に削除すると
// 公開サーバーの写しも同じにし、この PC のゴミ箱の記事は「届いた原稿」・ダッシュボード・公開済みの一覧・変更案の一覧に戻さない。

// remoteListPaths は、公開サーバーの記事を並べる PC の画面（「届いた原稿」、ダッシュボードの校閲待ち・変更案、公開済みの一覧）。
var remoteListPaths = []string{"/admin/manuscripts", "/admin/remote/pending", "/admin/remote/published"}

// remoteListedIn は記事 id を並べている remoteListPaths を返す。
func remoteListedIn(t *testing.T, c *client, id string) []string {
	t.Helper()
	var listed []string
	for _, path := range remoteListPaths {
		res := c.getJSON(path, nil)
		expectStatus(t, res, http.StatusOK)
		if strings.Contains(res.Body, id) {
			listed = append(listed, path)
		}
	}
	return listed
}

func expectNotListedRemotely(t *testing.T, c *client, id string) {
	t.Helper()
	if listed := remoteListedIn(t, c, id); len(listed) > 0 {
		t.Errorf("article %s in this PC's trash is still listed in %v", id, listed)
	}
}

// syncedDraft はこの PC で下書きを作って保存し、公開サーバーへ下書きとして同期した記事の ID を返す。
func syncedDraft(t *testing.T, e *remoteEnv, c *client, title, slug string, kind article.Kind) string {
	t.Helper()
	form := articleFormFor(title, slug, actionDraft)
	form.Set("kind", string(kind))
	id := editPathPattern.FindStringSubmatch(expectRedirect(t, c.postForm("/admin/articles/new", form), "/admin/articles/"))[1]
	expectFlash(t, expectRedirect(t, c.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit"), "article_sync_draft_sent")
	if got := e.remote.getArticle(id); got.Status != article.StatusDraft || got.Kind != kind {
		t.Fatalf("draft on the publish server = %+v", got)
	}
	return id
}

// trashFixture は、PC と公開サーバーの両方にある状態 state（draft・review・published・scheduled）の記事を作り、ID を返す。
func trashFixture(t *testing.T, e *remoteEnv, c *client, state string, kind article.Kind) string {
	t.Helper()
	slug := "trash-" + state + "-" + string(kind)
	switch state {
	case "draft":
		return syncedDraft(t, e, c, "ゴミ箱へ移す下書き", slug, kind)
	case "review":
		// 公開サーバーに届いた校閲待ちを、この PC に受け取る。
		id := seedArticle(t, e.remote.db, article.Article{Title: "ゴミ箱へ移す校閲待ち", Slug: slug, ContentMarkdown: "本文",
			Kind: kind, Status: article.StatusReview, AuthorID: studentA.ID})
		expectStatus(t, c.postJSON("/admin/remote/pending/"+id+"/import", nil, nil), http.StatusOK)
		if got := e.local.mustGetArticle(id); got.Status != article.StatusReview {
			t.Fatalf("received review article = %+v", got)
		}
		return id
	}
	form := articleFormFor("ゴミ箱へ移す公開記事", slug, actionPublish)
	form.Set("kind", string(kind))
	loc := expectRedirect(t, c.postForm("/admin/articles/new", form), "/admin/articles/")
	expectFlash(t, loc, "remote_published")
	id := editPathPattern.FindStringSubmatch(loc)[1]
	if state == "scheduled" {
		future := e.local.server.now().UTC().Add(24 * time.Hour)
		if _, err := e.local.db.Exec(`UPDATE articles SET published_at = ? WHERE id = ?`, future, id); err != nil {
			t.Fatal(err)
		}
		if _, err := e.remote.db.Exec(`UPDATE articles SET published_at = ? WHERE id = ?`, future, id); err != nil {
			t.Fatal(err)
		}
		stored, err := storedSyncArticle(t.Context(), e.remote.db, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.local.db.Exec(`UPDATE articles SET remote_fingerprint = ? WHERE id = ?`, stored.fingerprint(), id); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

// 下書き・校閲待ち・公開中・予約中の記事と固定ページを PC でゴミ箱へ移すと、公開サーバーでもゴミ箱へ移り（下書きとして
// 残らない）、「届いた原稿」・ダッシュボード・公開済みの一覧から消える。この PC の編集中の印の記録も残さない。
func TestRemoteTrashMovesServerCopyToTrash(t *testing.T) {
	t.Parallel()
	for _, kind := range []article.Kind{article.KindPost, article.KindPage} {
		for _, state := range []string{"draft", "review", "published", "scheduled"} {
			t.Run(string(kind)+"/"+state, func(t *testing.T) {
				t.Parallel()
				e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
				ed := e.local.loggedIn(chief)
				id := trashFixture(t, e, ed, state, kind)
				if len(remoteListedIn(t, ed, id)) == 0 {
					t.Fatalf("%s %s is not listed before it is trashed", state, kind)
				}
				loc := expectRedirect(t, ed.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted")
				want := "deleted"
				if state == "published" || state == "scheduled" {
					want = "remote_unpublished"
				}
				expectFlash(t, loc, want)
				if got := e.local.mustGetArticle(id).Status; got != article.StatusDeleted {
					t.Fatalf("local status = %s, want deleted", got)
				}
				remote := e.remote.getArticle(id)
				if remote.Status != article.StatusDeleted || remote.CheckedOutBy != "" {
					t.Fatalf("publish server article after trash = %+v, want deleted without checkout", remote)
				}
				if state == "scheduled" && remote.PublishedAt != nil {
					t.Errorf("scheduled article kept its future published_at on the publish server: %v", remote.PublishedAt)
				}
				expectNotListedRemotely(t, ed, id)
				if items := e.local.server.remoteDirtyArticles(); len(items) != 0 {
					t.Errorf("pending records after a delivered trash = %+v", items)
				}
				if held := e.local.server.heldRemoteCheckouts(t.Context(), chief.ID); len(held) != 0 {
					t.Errorf("checkout records after trash = %v", held)
				}
			})
		}
	}
}

// ゴミ箱から戻すと、公開サーバーでも下書きに戻り、照合の基準がそろう（そのまま保存しても食い違いにならない）。ゴミ箱の記事を
// 保存して戻したときも同じ。公開サーバーで完全に削除されていた記事は、下書きとして作り直す。
func TestRemoteTrashRestoreKeepsServerInStep(t *testing.T) {
	t.Parallel()
	expectInStep := func(t *testing.T, e *remoteEnv, id string) {
		t.Helper()
		local, remote := e.local.mustGetArticle(id), e.remote.getArticle(id)
		stored, err := storedSyncArticle(t.Context(), e.remote.db, id)
		if err != nil {
			t.Fatal(err)
		}
		if local.Status != article.StatusDraft || remote.Status != article.StatusDraft ||
			!sameInstant(local.RemoteUpdatedAt, remote.UpdatedAt) || local.RemoteFingerprint != stored.fingerprint() {
			t.Fatalf("after restore: local %s (base %v %q), remote %s (%v %q)", local.Status, local.RemoteUpdatedAt, local.RemoteFingerprint,
				remote.Status, remote.UpdatedAt, stored.fingerprint())
		}
		if items := e.local.server.remoteDirtyArticles(); len(items) != 0 {
			t.Errorf("pending records after restore = %+v", items)
		}
	}
	for _, state := range []string{"draft", "published"} {
		t.Run("restore "+state, func(t *testing.T) {
			t.Parallel()
			e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
			ed := e.local.loggedIn(chief)
			id := trashFixture(t, e, ed, state, article.KindPost)
			expectRedirect(t, ed.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted")
			if got := e.remote.getArticle(id).Status; got != article.StatusDeleted {
				t.Fatalf("publish server status after trash = %s", got)
			}
			expectRedirect(t, ed.postForm("/admin/articles/"+id+"/restore", nil), "/admin/articles?status=deleted")
			expectInStep(t, e, id)
			// 戻した後の保存は、食い違いにならずに公開サーバーへ届く。
			form := articleFormFor("戻した後に直した記事", "trash-"+state+"-post", actionDraft)
			expectFlash(t, expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit"), "article_sync_draft_sent")
			if got := e.remote.getArticle(id); got.Title != "戻した後に直した記事" || got.Status != article.StatusDraft {
				t.Fatalf("publish server after saving the restored article = %+v", got)
			}
		})
	}
	t.Run("save from trash", func(t *testing.T) {
		t.Parallel()
		e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
		ed := e.local.loggedIn(chief)
		id := syncedDraft(t, e, ed, "ゴミ箱から保存する下書き", "trash-save", article.KindPost)
		expectRedirect(t, ed.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted")
		form := articleFormFor("ゴミ箱から保存し直した下書き", "trash-save", actionDraft)
		expectFlash(t, expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit"), "article_sync_draft_sent")
		if got := e.remote.getArticle(id); got.Status != article.StatusDraft || got.Title != "ゴミ箱から保存し直した下書き" {
			t.Fatalf("publish server after saving from trash = %+v", got)
		}
		expectInStep(t, e, id)
	})
	t.Run("purged on the publish server", func(t *testing.T) {
		t.Parallel()
		e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
		ed := e.local.loggedIn(chief)
		id := syncedDraft(t, e, ed, "公開サーバーで消えた下書き", "trash-gone", article.KindPost)
		expectRedirect(t, ed.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted")
		if _, err := e.remote.server.articles.HardDelete(id); err != nil {
			t.Fatal(err)
		}
		expectRedirect(t, ed.postForm("/admin/articles/"+id+"/restore", nil), "/admin/articles?status=deleted")
		expectInStep(t, e, id)
	})
}

// 完全に削除した記事・ゴミ箱を空にして消した記事は、公開サーバーからも消え、「届いた原稿」にも「自分の記事」にも戻らない。
// この PC の編集中の印・送れなかった記録も残さない。
func TestRemotePurgeAndEmptyTrashRemoveServerCopies(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	draft := syncedDraft(t, e, ed, "完全に削除する下書き", "purge-draft", article.KindPost)
	page := syncedDraft(t, e, ed, "ゴミ箱を空にして消すページ", "purge-page", article.KindPage)
	live := trashFixture(t, e, ed, "published", article.KindPost)
	for _, id := range []string{draft, page, live} {
		expectRedirect(t, ed.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted")
	}
	expectRedirect(t, ed.postForm("/admin/articles/"+draft+"/purge", nil), "/admin/articles?status=deleted")
	if _, err := e.remote.server.articles.GetByID(draft); err == nil {
		t.Fatalf("purged article %s is still on the publish server", draft)
	}
	expectRedirect(t, ed.postForm("/admin/articles/trash/empty", url.Values{"kind": {"post"}}), "/admin/articles?status=deleted")
	for _, id := range []string{draft, page, live} {
		if _, err := e.local.server.articles.GetByID(id); err == nil {
			t.Errorf("article %s is still on this PC", id)
		}
		if _, err := e.remote.server.articles.GetByID(id); err == nil {
			t.Errorf("article %s is still on the publish server", id)
		}
		expectNotListedRemotely(t, ed, id)
		for _, path := range []string{"/admin/articles?status=draft", "/admin/articles?status=published", "/admin/articles?status=deleted",
			"/admin/articles?kind=page&status=draft", "/admin/articles?kind=page&status=deleted"} {
			expectNotContains(t, ed.get(path).Body, id)
		}
	}
	if items := e.local.server.remoteDirtyArticles(); len(items) != 0 {
		t.Errorf("pending records after purge = %+v", items)
	}
	if items, err := remoteCheckoutsIn(t.Context(), e.local.db); err != nil || len(items) != 0 {
		t.Errorf("checkout records after purge = %v (%v)", items, err)
	}
}

// 公開サーバーにつながらないときにゴミ箱へ移した記事は、この PC のゴミ箱にある間、公開サーバーに残っていても「届いた原稿」・
// ダッシュボード・公開済みの一覧・変更案の一覧に出ない。つながったら送り直し、公開サーバーでもゴミ箱へ移す。
func TestRemoteTrashOfflineIsHiddenAndResent(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	e.local.setAIEnabled(true)
	ed := e.local.loggedIn(chief)
	draft := syncedDraft(t, e, ed, "つながらないときに捨てた下書き", "offline-draft", article.KindPost)
	review := trashFixture(t, e, ed, "review", article.KindPage)
	// 公開サーバーでは公開中で AI アプリの変更案が届いている記事を、この PC だけでゴミ箱へ移した（公開サーバーを使って
	// いなかったときに移した）。
	newLivePair(t, e, "offline-live", "この PC だけで捨てた公開記事", "本文")
	seedRemoteLiveProposal(t, e, "offline-live", proposalA, mcp.ProposalChanges{Title: newTitle("AI の題")})
	for _, id := range []string{draft, review, "offline-live"} {
		if len(remoteListedIn(t, ed, id)) == 0 {
			t.Fatalf("%s is not listed before it is trashed", id)
		}
	}
	if err := e.local.server.articles.SoftDelete("offline-live"); err != nil {
		t.Fatal(err)
	}

	fail, calls := remoteArticleFailureProxy(t, e, SyncActionDeleteArticle, http.StatusServiceUnavailable, "")
	fail.Store(true)
	for _, id := range []string{draft, review} {
		loc := expectRedirect(t, ed.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted")
		expectFlash(t, loc, flashDeletedSyncPending)
		// 移した先の一覧で、公開サーバーへはつながったときに反映することを知らせる。
		expectContains(t, ed.get(loc).Body, `data-flash="`+i18n.Translate(string(i18n.JA), flashDeletedSyncPending)+`"`)
		if got := e.local.mustGetArticle(id).Status; got != article.StatusDeleted {
			t.Fatalf("local status of %s = %s, want deleted", id, got)
		}
		if got := e.remote.getArticle(id).Status; got == article.StatusDeleted {
			t.Fatalf("publish server trashed %s while it was unreachable", id)
		}
		if item, ok := e.local.server.remoteDirtyArticles()[id]; !ok || !item.Retryable() {
			t.Fatalf("pending record of %s = %+v (%v)", id, item, ok)
		}
	}
	if calls.Load() == 0 {
		t.Fatal("the trash was not sent to the publish server")
	}
	for _, id := range []string{draft, review, "offline-live"} {
		expectNotListedRemotely(t, ed, id)
	}
	var pending struct {
		HTML string `json:"ai_proposals_html"`
	}
	expectStatus(t, ed.getJSON("/admin/remote/pending", &pending), http.StatusOK)
	expectNotContains(t, pending.HTML, "offline-live")
	// 送れていない間も、「公開サーバーへ反映」のバナー（利用者の操作を待つもの）には出さない（自動で送り直す）。
	expectNotContains(t, ed.get("/admin").Body, `id="remote-dirty-articles" class="[overflow-wrap:anywhere]">`)

	// つながったら、記事一覧を開いたときに送り直す。
	fail.Store(false)
	expectStatus(t, ed.get("/admin/articles"), http.StatusOK)
	for _, id := range []string{draft, review} {
		if got := e.remote.getArticle(id).Status; got != article.StatusDeleted {
			t.Errorf("publish server status of %s after reconnecting = %s, want deleted", id, got)
		}
	}
	if items := e.local.server.remoteDirtyArticles(); len(items) != 0 {
		t.Errorf("pending records after resending = %+v", items)
	}
}

// 公開サーバーにつながらないときにゴミ箱から戻した記事は、つながったら公開サーバーでもゴミ箱から戻してから、内容を送る。
func TestRemoteTrashOfflineRestoreIsResent(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	id := syncedDraft(t, e, ed, "つながらないときに戻した下書き", "offline-restore", article.KindPost)
	expectRedirect(t, ed.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted")
	fail, _ := remoteArticleFailureProxy(t, e, SyncActionRestoreArticle, http.StatusServiceUnavailable, "")
	fail.Store(true)
	expectRedirect(t, ed.postForm("/admin/articles/"+id+"/restore", nil), "/admin/articles?status=deleted")
	if got := e.local.mustGetArticle(id).Status; got != article.StatusDraft {
		t.Fatalf("local status after restore = %s", got)
	}
	if got := e.remote.getArticle(id).Status; got != article.StatusDeleted {
		t.Fatalf("publish server status while unreachable = %s, want deleted", got)
	}
	if item := e.local.server.remoteDirtyArticles()[id]; !item.Restore || item.Op != remoteArticleSaveDraft || !item.Retryable() {
		t.Fatalf("pending record = %+v", item)
	}
	// 戻せないまま保存しても、公開サーバーのゴミ箱の記事を下書きで上書きしようとはしない（戻すことを覚えたまま）。
	form := articleFormFor("つながらないときに直した下書き", "offline-restore", actionDraft)
	expectFlash(t, expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit"), "article_sync_draft_retry")
	if item := e.local.server.remoteDirtyArticles()[id]; !item.Restore {
		t.Fatalf("pending record lost the restore: %+v", item)
	}

	fail.Store(false)
	expectStatus(t, ed.get("/admin/articles"), http.StatusOK)
	if got := e.remote.getArticle(id); got.Status != article.StatusDraft || got.Title != "つながらないときに直した下書き" {
		t.Fatalf("publish server after reconnecting = %+v", got)
	}
	if items := e.local.server.remoteDirtyArticles(); len(items) != 0 {
		t.Errorf("pending records after resending = %+v", items)
	}
}

// ほかの PC が編集中の記事は、引き継がない限り公開サーバーでゴミ箱へ移せないため、この PC でもゴミ箱へ移さない（409）。
// 引き継げるのは編集者以上だけで、書き手の force は効かない。
func TestRemoteTrashRefusedWhileCheckedOutElsewhere(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		role     auth.Role
		user     testUser
		canForce bool
	}{
		{"editor", auth.RoleEditor, chief, true},
		{"writer", auth.RoleWriter, studentA, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newPCUXEnv(t, tc.user.DisplayName, tc.role)
			c := e.local.loggedIn(tc.user)
			id := syncedDraft(t, e, c, "ほかの PC で編集中の下書き", "trash-checked-out", article.KindPost)
			if err := e.remote.server.articles.SetCheckout(t.Context(), id, "田中", "pc-other", time.Now()); err != nil {
				t.Fatal(err)
			}
			res := c.postForm("/admin/articles/"+id+"/delete", nil)
			expectStatus(t, res, http.StatusConflict)
			expectContains(t, res.Body, "田中")
			if got := e.local.mustGetArticle(id).Status; got != article.StatusDraft {
				t.Fatalf("local status after refused trash = %s", got)
			}
			if got := e.remote.getArticle(id); got.Status != article.StatusDraft || got.CheckedOutClient != "pc-other" {
				t.Fatalf("publish server after refused trash = %+v", got)
			}
			res = c.postForm("/admin/articles/"+id+"/delete", url.Values{"force": {"1"}})
			if !tc.canForce {
				expectStatus(t, res, http.StatusConflict)
				if got := e.remote.getArticle(id).Status; got != article.StatusDraft {
					t.Fatalf("writer's force trashed the article on the publish server: %s", got)
				}
				return
			}
			expectRedirect(t, res, "/admin/articles?status=deleted")
			if got := e.remote.getArticle(id); got.Status != article.StatusDeleted || got.CheckedOutBy != "" {
				t.Fatalf("publish server after forced trash = %+v", got)
			}
		})
	}
}
