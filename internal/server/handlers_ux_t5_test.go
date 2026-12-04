package server

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// TestT5UserReassignAndToggleActiveRoutes は、ユーザーの引き継ぎ・有効化のルートが
// 管理者だけに開かれ、引き継ぎで記事の作成者が移り、無効化で一覧に「無効」と出ることを確かめる。
func TestT5UserReassignAndToggleActiveRoutes(t *testing.T) {
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	writer := env.loggedIn(studentA)

	id := seedArticle(t, env.db, article.Article{Title: "引き継ぐ記事", ContentMarkdown: "本文",
		Status: article.StatusDraft, AuthorID: studentA.ID})

	// 管理者以外は 403。
	expectStatus(t, writer.postForm("/admin/users/"+studentA.ID+"/reassign",
		url.Values{"to_user_id": {studentB.ID}}), http.StatusForbidden)
	expectStatus(t, writer.postForm("/admin/users/"+studentA.ID+"/active",
		url.Values{"active": {"0"}}), http.StatusForbidden)

	// 引き継ぐと作成者が移る。
	expectRedirect(t, adm.postForm("/admin/users/"+studentA.ID+"/reassign",
		url.Values{"to_user_id": {studentB.ID}}), "/admin/users?flash=user_reassigned")
	var author string
	if err := env.db.Get(&author, `SELECT author_id FROM articles WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if author != studentB.ID {
		t.Errorf("author after reassign = %q, want %q", author, studentB.ID)
	}

	// 無効にすると一覧に「無効」と出て、有効に戻せる。
	expectRedirect(t, adm.postForm("/admin/users/"+studentA.ID+"/active",
		url.Values{"active": {"0"}}), "/admin/users?flash=user_updated")
	list := adm.get("/admin/users").Body
	expectContains(t, list, "無効")
	expectRedirect(t, adm.postForm("/admin/users/"+studentA.ID+"/active",
		url.Values{"active": {"1"}}), "/admin/users?flash=user_updated")

	// 自分自身は無効にできない。
	if res := adm.postForm("/admin/users/"+admin.ID+"/active",
		url.Values{"active": {"0"}}); res.StatusCode != http.StatusSeeOther {
		t.Errorf("self deactivate status = %d, want 303 with an error", res.StatusCode)
	}
}

// TestT5CheckoutBannerStatusBarAndBaseVersion は、チェックアウト中の編集画面に
// 引き継ぎバナー・統合ステータスバー・base_version・ロック喪失バナーが出て、
// ライターには引き継ぎ導線が出ないことを確かめる。
func TestT5CheckoutBannerStatusBarAndBaseVersion(t *testing.T) {
	env := newTestEnv(t)
	id := seedArticle(t, env.db, article.Article{Title: "別PCで編集中", ContentMarkdown: "本文",
		Status: article.StatusDraft, AuthorID: studentA.ID})
	if err := env.server.articles.SetCheckout(t.Context(), id, "鈴木", "", time.Now()); err != nil {
		t.Fatal(err)
	}

	ed := env.loggedIn(chief)
	body := ed.get("/admin/articles/" + id + "/edit").Body
	expectContains(t, body, `id="checkout-banner"`, "鈴木さんが別PCで編集中です",
		`id="checkout-takeover-button"`, "引き継いで編集する",
		`name="base_version"`, `id="edit-status-bar"`, `id="edit-status-draft-value"`,
		`id="lock-lost-banner"`)

	// 書き手（自分の記事）にはバナーは出るが、引き継ぎ導線は出ない。
	mine := seedArticle(t, env.db, article.Article{Title: "自分の記事", ContentMarkdown: "本文",
		Status: article.StatusDraft, AuthorID: studentA.ID})
	if err := env.server.articles.SetCheckout(t.Context(), mine, "鈴木", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	wbody := env.loggedIn(studentA).get("/admin/articles/" + mine + "/edit").Body
	expectContains(t, wbody, `id="checkout-banner"`, "鈴木さんが別PCで編集中です")
	expectNotContains(t, wbody, `id="checkout-takeover-button"`)
}

// TestT5ManuscriptsPublishedTabAndReleaseButton は、「届いた原稿」に公開済みタブと
// 編集中の印を返すボタン、一覧の更新日時が出ることを確かめる。
func TestT5ManuscriptsPublishedTabAndReleaseButton(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	review := seedArticle(t, e.remote.db, article.Article{Title: "校閲してほしい記事", Slug: "please-review",
		ContentMarkdown: "本文", Status: article.StatusReview, AuthorID: studentA.ID})
	if err := e.remote.server.articles.SetCheckout(t.Context(), review, "鈴木", "", time.Now()); err != nil {
		t.Fatal(err)
	}

	body := ed.get("/admin/manuscripts").Body
	expectContains(t, body, `id="manuscript-tab-published"`, `id="manuscript-published-search-form"`,
		`id="manuscript-published-list"`, `data-manuscript-published`,
		`data-remote-release-checkout="`+review+`"`, "編集を返す（ロック解除）")

	// 承認公開のボタンには、一覧に載っていた公開サーバーの更新日時が付く。
	item := itemHTML(t, body, review)
	if !strings.Contains(item, "data-server-updated-at=") {
		t.Error("publish button should carry data-server-updated-at for optimistic concurrency")
	}

	// 公開済み一覧の API を呼べる。
	var out struct {
		Articles []map[string]any `json:"articles"`
		Count    int              `json:"count"`
	}
	pub := seedArticle(t, e.remote.db, article.Article{Title: "公開済み", Slug: "is-live",
		ContentMarkdown: "本文", Status: article.StatusPublished, AuthorID: studentA.ID,
		PublishedAt: ago(time.Hour)})
	expectStatus(t, ed.getJSON("/admin/remote/published?limit=50", &out), http.StatusOK)
	if out.Count != 1 {
		t.Errorf("published count = %d, want 1", out.Count)
	}

	// 編集中の印を返せる（ほかの人の印なので force=1。画面のボタンも確認のうえ force で送る）。
	var rel struct {
		Code string `json:"code"`
	}
	expectStatus(t, ed.postJSON("/admin/remote/articles/"+review+"/release-checkout",
		url.Values{"force": {"1"}}, &rel), http.StatusOK)
	if rel.Code != "remote_checkout_released" {
		t.Errorf("release-checkout code = %q", rel.Code)
	}

	// 公開済み記事の受け取り口は、メタ情報付きで正しい向きに読める。
	if len(out.Articles) != 1 || out.Articles[0]["id"] != pub {
		t.Errorf("published articles = %+v, want id %s", out.Articles, pub)
	}
}

// TestT5EditorScriptsHaveTakeoverAutosaveAndPublishedFlow は、編集画面・届いた原稿の
// スクリプトに引き継ぎ・自動保存・公開済みタブの配線があることを確かめる。
func TestT5EditorScriptsHaveTakeoverAutosaveAndPublishedFlow(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "static", "js", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	editor := read("editor.js")
	for _, want := range []string{"checkout-takeover-button", "sorusEnsureSaved", "lock-lost-banner",
		"edit-status-draft-value", `name="base_version"`, "quietSave", "applyQuietSave"} {
		// base_version はテンプレート側の hidden input を写す正規表現として参照する。
		if want == `name="base_version"` {
			want = "base_version"
		}
		if !strings.Contains(editor, want) {
			t.Errorf("editor.js should contain %q", want)
		}
	}
	remote := read("remote_sync.js")
	for _, want := range []string{"sorusEnsureSaved", "js_takeover_overwrite_warn"} {
		if !strings.Contains(remote, want) {
			t.Errorf("remote_sync.js should contain %q", want)
		}
	}
	manuscript := read("manuscript.js")
	for _, want := range []string{"manuscript-published", "release-checkout", "base_updated_at",
		"manuscript_published_receive", "js_takeover_overwrite_warn", "manuscript-published-search-form",
		"manuscript_published_more", "manuscript_published_empty"} {
		if !strings.Contains(manuscript, want) {
			t.Errorf("manuscript.js should contain %q", want)
		}
	}
	offline := read("offline_draft.js")
	if !strings.Contains(offline, "edit-status-draft-value") {
		t.Error("offline_draft.js should update the status bar draft indicator")
	}
}
