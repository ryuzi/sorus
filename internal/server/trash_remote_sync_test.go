package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/mcp"
)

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
