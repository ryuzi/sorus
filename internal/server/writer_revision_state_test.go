package server

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
)

// 改訂案の提出（revision=1）は、編集画面が「改訂案として提出」を出すのと同じ基準（writerRevision）で受け付ける。ほかの人が
// この PC で編集中（ロック）のあいだは、編集画面は閲覧専用で改訂案を出さず、提出も 409 で断って何も送らない。
// ロックが外れたら、画面に出し、提出も受け付ける。
func TestWriterRevisionFollowsEditorState(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "花子", auth.RoleWriter)
	pubID := seedArticle(t, e.remote.db, article.Article{
		Title: "公開元記事", Slug: "revision-state-pub", ContentMarkdown: "公開本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: studentA.ID,
	})
	w := e.local.loggedIn(studentA)
	expectStatus(t, w.postJSON("/admin/remote/published/"+pubID+"/import", nil, nil), http.StatusOK)
	edit := "/admin/articles/" + pubID + "/edit"
	submit := "/admin/remote/articles/" + pubID + "/submit"
	revision := url.Values{"revision": {"1"}, "title": {"改訂したタイトル"}, "content_markdown": {"改訂した本文"}}
	ctx := context.Background()

	if _, err := e.local.server.locker.Acquire(ctx, pubID, chief.ID); err != nil {
		t.Fatal(err)
	}
	expectContains(t, w.get(edit).Body, `data-read-only="true" data-revision="false"`)
	expectStatus(t, w.postJSON(submit, revision, nil), http.StatusConflict)
	if prop, err := mcp.LoadProposal(t.Context(), e.remote.db, pubID); err != nil || prop != nil {
		t.Fatalf("revision was sent while another user held the lock: (%+v, %v)", prop, err)
	}

	if err := e.local.server.locker.Release(ctx, pubID, chief.ID); err != nil {
		t.Fatal(err)
	}
	expectContains(t, w.get(edit).Body, `data-read-only="false" data-revision="true"`)
	expectStatus(t, w.postJSON(submit, revision, nil), http.StatusOK)
	if prop, err := mcp.LoadProposal(t.Context(), e.remote.db, pubID); err != nil || prop == nil {
		t.Fatalf("revision proposal after the lock was released = (%+v, %v)", prop, err)
	}
}

// 公開記事が別の PC（PC アプリ）で編集中（IsCheckedOut）のあいだも、編集画面は閲覧専用で改訂案の導線を隠し、提出も 409 で
// 断って何も送らない。編集中の印が期限（CheckoutTTL）を過ぎれば、画面に出し、提出も受け付ける。
func TestWriterRevisionHiddenWhileCheckedOutElsewhere(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "花子", auth.RoleWriter)
	pubID := seedArticle(t, e.remote.db, article.Article{
		Title: "公開元記事", Slug: "revision-checkout-pub", ContentMarkdown: "公開本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: studentA.ID,
	})
	w := e.local.loggedIn(studentA)
	expectStatus(t, w.postJSON("/admin/remote/published/"+pubID+"/import", nil, nil), http.StatusOK)
	edit := "/admin/articles/" + pubID + "/edit"
	submit := "/admin/remote/articles/" + pubID + "/submit"
	revision := url.Values{"revision": {"1"}, "title": {"改訂したタイトル"}, "content_markdown": {"改訂した本文"}}

	setCheckout := func(at time.Time) {
		t.Helper()
		if _, err := e.local.db.Exec(`UPDATE articles SET checked_out_by = ?, checked_out_at = ? WHERE id = ?`,
			"佐藤", at.UTC(), pubID); err != nil {
			t.Fatal(err)
		}
	}
	setCheckout(e.local.server.now())
	if a := e.local.mustGetArticle(pubID); !a.IsCheckedOut(e.local.server.now()) {
		t.Fatalf("setup: article is not checked out: by %q at %v", a.CheckedOutBy, a.CheckedOutAt)
	}
	expectContains(t, w.get(edit).Body, `data-read-only="true" data-revision="false"`)
	expectStatus(t, w.postJSON(submit, revision, nil), http.StatusConflict)
	if prop, err := mcp.LoadProposal(t.Context(), e.remote.db, pubID); err != nil || prop != nil {
		t.Fatalf("revision was sent while the article was checked out elsewhere: (%+v, %v)", prop, err)
	}

	setCheckout(e.local.server.now().Add(-2 * article.CheckoutTTL))
	expectContains(t, w.get(edit).Body, `data-read-only="false" data-revision="true"`)
	expectStatus(t, w.postJSON(submit, revision, nil), http.StatusOK)
	if prop, err := mcp.LoadProposal(t.Context(), e.remote.db, pubID); err != nil || prop == nil {
		t.Fatalf("revision proposal after the checkout expired = (%+v, %v)", prop, err)
	}
}
