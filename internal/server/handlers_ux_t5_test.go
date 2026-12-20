package server

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
)

// TestT5UserReassignAndToggleActiveRoutes は、ユーザーの引き継ぎ・有効化のルートが
// 管理者だけに開かれ、引き継ぎで記事の作成者が移り、無効化で一覧に「無効」と出ることを確かめる。
func TestT5UserReassignAndToggleActiveRoutes(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	env := newTestEnv(t)
	id := seedArticle(t, env.db, article.Article{Title: "別PCで編集中", ContentMarkdown: "本文",
		Status: article.StatusDraft, AuthorID: studentA.ID})
	if err := env.server.articles.SetCheckout(t.Context(), id, "鈴木", "pc-other", time.Now()); err != nil {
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
	if err := env.server.articles.SetCheckout(t.Context(), mine, "鈴木", "pc-other", time.Now()); err != nil {
		t.Fatal(err)
	}
	wbody := env.loggedIn(studentA).get("/admin/articles/" + mine + "/edit").Body
	expectContains(t, wbody, `id="checkout-banner"`, "鈴木さんが別PCで編集中です")
	expectNotContains(t, wbody, `id="checkout-takeover-button"`)
}

// TestT5ManuscriptsPublishedTabAndReleaseButton は、「届いた原稿」に公開済みタブと
// 編集中の印を返すボタン、一覧の更新日時が出ることを確かめる。
func TestT5ManuscriptsPublishedTabAndReleaseButton(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	review := seedArticle(t, e.remote.db, article.Article{Title: "校閲してほしい記事", Slug: "please-review",
		ContentMarkdown: "本文", Status: article.StatusReview, AuthorID: studentA.ID})
	if err := e.remote.server.articles.SetCheckout(t.Context(), review, "鈴木", "pc-other", time.Now()); err != nil {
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
	t.Parallel()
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

func TestT5EditorPublishAutosaveUsesArticleFormAction(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	id := ed.createArticle("公開前の固定ページ", "本文")
	path := "/admin/articles/" + id
	editPath := path + "/edit"
	form := articleFormFor("公開前の固定ページ", "autosave-page", "draft")
	form.Set("kind", "page")
	form.Set("draft_token", "previous-draft-token")
	saved := expectRedirect(t, ed.postForm(path, form), editPath)
	page := ed.get(saved)
	expectStatus(t, page, http.StatusOK)
	expectContains(t, tagWithID(t, page.Body, "save-button"), `name="action" value="draft"`)
	expectContains(t, tagWithID(t, page.Body, "publish-button"), `name="action" value="publish"`)
	action := extractHTMLTagAttr(t, page.Body, `id="article-form"`, "action")
	if action != path {
		t.Fatalf("article form action = %q, want %q", action, path)
	}

	editor := ed.get("/static/js/editor.js")
	expectStatus(t, editor, http.StatusOK)
	_, after, ok := strings.Cut(editor.Body, "function quietSave(extra) {")
	if !ok {
		t.Fatal("quietSave is missing")
	}
	quietSave, _, _ := strings.Cut(after, "\n  }")
	if !strings.Contains(quietSave, "fetch(form.getAttribute('action'),") {
		t.Error("quietSave must use the action attribute because the two action buttons shadow the DOM property")
	}

	form.Set("action", "save")
	form.Set("content_markdown", "公開直前に編集した本文")
	saved = expectRedirect(t, ed.postForm(action, form), editPath)
	page = ed.get(saved)
	form.Set("base_version", extractHTMLTagAttr(t, page.Body, `name="base_version"`, "value"))
	form.Set("action", "publish")
	expectRedirect(t, ed.postForm(action, form), editPath)
	if got := env.mustGetArticle(id); got.Status != article.StatusPublished || got.ContentMarkdown != "公開直前に編集した本文" {
		t.Fatalf("published article = status %q, body %q", got.Status, got.ContentMarkdown)
	}
}

func TestT5EditorDirtyStateIgnoresBrowserDraftToken(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	editor := ed.get("/static/js/editor.js")
	expectStatus(t, editor, http.StatusOK)
	_, after, ok := strings.Cut(editor.Body, "function formState() {")
	if !ok {
		t.Fatal("formState is missing")
	}
	formState, _, _ := strings.Cut(after, "\n  }")
	if !strings.Contains(formState, "new FormData(form)") || !strings.Contains(formState, ".delete('draft_token')") {
		t.Error("dirty-state snapshots must compare the form fields while ignoring the browser-generated draft_token")
	}
}

// TestWriterCannotOverwritePublishedArticle は、公開の権限の無いライターが、公開サーバーへ提出できる環境でも、作成者本人でも、
// この PC の公開中の記事の行を直接書き換えられない（保存・下書き・申請・公開・削除がすべて 403 で、未校閲の内容が公開記事に
// 入らない）ことを確かめる。編集画面は変更案の画面（入力は直せるが、この PC に保存するボタンは無く「変更案を提出」だけ）になり、
// 直した入力（タイトル・抜粋・本文）は、この PC の記事も公開中の記事も変えずに、変更案として公開サーバーに届く。
func TestWriterCannotOverwritePublishedArticle(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "花子", auth.RoleWriter)
	pubID := seedArticle(t, e.remote.db, article.Article{
		Title: "公開元記事", Slug: "writer-revise-pub", ContentMarkdown: "公開本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: studentA.ID,
	})

	w := e.local.loggedIn(studentA)
	expectStatus(t, w.postJSON("/admin/remote/published/"+pubID+"/import", nil, nil), http.StatusOK)
	before := e.local.mustGetArticle(pubID)
	if before.Status != article.StatusPublished || before.AuthorID != studentA.ID {
		t.Fatalf("imported article = status %q author %q, want published by the writer", before.Status, before.AuthorID)
	}

	edit := w.get("/admin/articles/" + pubID + "/edit")
	expectStatus(t, edit, http.StatusOK)
	expectContains(t, edit.Body, `id="publisher-only-banner"`, `data-revision-banner`, "変更案を提出",
		`data-read-only="false"`, `data-revision="true"`)
	submitTag := tagWithID(t, edit.Body, "remote-submit-button")
	expectContains(t, submitTag, `data-remote-revision`, `data-remote-submit="`+pubID+`"`)
	// 変更案の画面では、この PC に保存・公開するボタンも、削除も出さない。タイトル・本文は直せ、URL の末尾は直せない。
	expectNotContains(t, edit.Body, `id="save-button"`, `id="publish-button"`, `id="unpublish-button"`,
		"ここでの保存はこの PC の中だけ", `action="/admin/articles/`+pubID+`/delete"`)
	expectNotContains(t, tagWithID(t, edit.Body, "title"), "readonly")
	expectNotContains(t, tagWithID(t, edit.Body, "content_markdown"), "readonly")
	expectContains(t, tagWithID(t, edit.Body, "slug"), "readonly")

	// 作成者本人でも保存は 403、校閲申請は 409 で、公開中の記事の行は変わらない。
	for _, action := range []string{"save", "", "publish", "draft"} {
		expectStatus(t, w.postForm("/admin/articles/"+pubID, url.Values{
			"title": {"未校閲のタイトル"}, "category_id": {"1"}, "content_markdown": {"未校閲の本文"}, "action": {action},
		}), http.StatusForbidden)
	}
	expectStatus(t, w.postForm("/admin/articles/"+pubID, url.Values{
		"title": {"未校閲のタイトル"}, "category_id": {"1"}, "content_markdown": {"未校閲の本文"}, "action": {"review"},
	}), http.StatusConflict)
	expectStatus(t, w.postForm("/admin/articles/"+pubID+"/delete", nil), http.StatusForbidden)

	after := e.local.mustGetArticle(pubID)
	if after.Status != article.StatusPublished || after.Title != "公開元記事" || after.ContentMarkdown != "公開本文" ||
		after.Version != before.Version || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("writer changed the published article: before %+v, after %+v", before, after)
	}

	// 公開サーバーへの提出は、公開中の記事を変えずに変更案として届く。
	var submitOut struct {
		Code     string `json:"code"`
		Proposed bool   `json:"proposed"`
	}
	expectStatus(t, w.postJSON("/admin/remote/articles/"+pubID+"/submit", nil, &submitOut), http.StatusOK)
	if !submitOut.Proposed || submitOut.Code != "remote_proposal_submitted" {
		t.Fatalf("submit response = %+v, want remote_proposal_submitted", submitOut)
	}
	if rem := e.remote.getArticle(pubID); rem.Title != "公開元記事" || rem.ContentMarkdown != "公開本文" {
		t.Fatalf("remote live article mutated by proposal submit: %+v", rem)
	}
	if prop, err := mcp.LoadProposal(t.Context(), e.remote.db, pubID); err != nil || prop == nil {
		t.Fatalf("remote proposal = (%+v, %v), want a staged proposal", prop, err)
	}

	// 変更案（revision=1）は、保存せずに編集画面の入力をそのまま変更案として送る。この PC の記事も公開中の記事も変わらない。
	revision := url.Values{"revision": {"1"}, "title": {"改訂したタイトル"}, "excerpt": {"改訂した抜粋"},
		"content_markdown": {"改訂した本文"}, "featured_image_url": {before.FeaturedImage}}
	submitOut.Code, submitOut.Proposed = "", false
	expectStatus(t, w.postJSON("/admin/remote/articles/"+pubID+"/submit", revision, &submitOut), http.StatusOK)
	if !submitOut.Proposed || submitOut.Code != "remote_proposal_submitted" {
		t.Fatalf("revision submit response = %+v, want remote_proposal_submitted", submitOut)
	}
	prop, err := mcp.LoadProposal(t.Context(), e.remote.db, pubID)
	if err != nil || prop == nil {
		t.Fatalf("remote revision proposal = (%+v, %v)", prop, err)
	}
	if c := prop.Changes; c.Title == nil || *c.Title != "改訂したタイトル" || c.ContentMarkdown == nil || *c.ContentMarkdown != "改訂した本文" ||
		c.Excerpt == nil || *c.Excerpt != "改訂した抜粋" {
		t.Fatalf("revision proposal changes = %+v, want the edited title, excerpt and body", prop.Changes)
	}
	if rem := e.remote.getArticle(pubID); rem.Title != "公開元記事" || rem.ContentMarkdown != "公開本文" {
		t.Fatalf("remote live article mutated by revision submit: %+v", rem)
	}
	if got := e.local.mustGetArticle(pubID); got.Title != "公開元記事" || got.ContentMarkdown != "公開本文" ||
		got.Version != before.Version || !got.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("revision submit changed the local article: before %+v, after %+v", before, got)
	}
	// タイトルの無い変更案は 422、公開の権限のある人の変更案は 409 で断る（どちらも何も送らない）。
	expectStatus(t, w.postJSON("/admin/remote/articles/"+pubID+"/submit",
		url.Values{"revision": {"1"}, "title": {" "}, "content_markdown": {"本文"}}, nil), http.StatusUnprocessableEntity)
	expectStatus(t, e.local.loggedIn(chief).postJSON("/admin/remote/articles/"+pubID+"/submit",
		url.Values{"revision": {"1"}, "title": {"編集者の改訂"}, "content_markdown": {"本文"}}, nil), http.StatusConflict)

	// 予約公開の記事や、公開サーバー提出権のない環境では引き続き閲覧専用・保存不可。
	schedAt := time.Now().UTC().Add(24 * time.Hour)
	schedID := seedArticle(t, e.local.db, article.Article{
		Title: "予約記事", Slug: "writer-locked-sched", ContentMarkdown: "予約本文",
		Status: article.StatusPublished, PublishedAt: &schedAt, AuthorID: studentA.ID,
	})
	sched := w.get("/admin/articles/" + schedID + "/edit").Body
	expectContains(t, sched, `id="publisher-only-banner"`, `data-read-only="true"`, `data-revision="false"`)
	expectNotContains(t, sched, `data-revision-banner`, `data-remote-revision`)
	// 公開の権限の無い書き手には閲覧専用で、上のバーに押せない「保存」「下書きに戻す」も出さない（article-lifecycle-ux.md §3.5）。
	expectNotContains(t, sched, `id="save-button"`, `id="revert-button"`, `id="publish-button"`)
	expectContains(t, tagWithID(t, sched, "content_markdown"), "readonly")
	expectStatus(t, w.postForm("/admin/articles/"+schedID, url.Values{
		"title": {"予約変更"}, "category_id": {"1"}, "content_markdown": {"本文"}, "action": {"save"},
	}), http.StatusForbidden)

	plainEnv := newTestEnv(t)
	plainPubID := seedArticle(t, plainEnv.db, article.Article{
		Title: "通常環境公開", Slug: "plain-pub", ContentMarkdown: "本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: chief.ID,
	})
	plainWriter := plainEnv.loggedIn(studentA)
	plain := plainWriter.get("/admin/articles/" + plainPubID + "/edit").Body
	expectContains(t, plain, `id="publisher-only-banner"`, `data-read-only="true"`)
	expectNotContains(t, plain, `data-revision-banner`, `id="remote-submit-button"`, `id="save-button"`, `id="publish-button"`)
	expectStatus(t, plainWriter.postForm("/admin/articles/"+plainPubID, url.Values{
		"title": {"変更"}, "category_id": {"1"}, "content_markdown": {"本文"}, "action": {"save"},
	}), http.StatusForbidden)
}

func TestPublishedTabReimportOverwriteConfirm(t *testing.T) {
	t.Parallel()
	rawJS, err := os.ReadFile(filepath.Join("..", "..", "static", "js", "manuscript.js"))
	if err != nil {
		t.Fatalf("read manuscript.js: %v", err)
	}
	js := string(rawJS)
	for _, want := range []string{
		"importPublished", "need_confirm", "sorusConfirm", "overwrite",
		"server_updated_at", "server_fingerprint", "base_updated_at", "base_fingerprint",
		"res.data.preview", "js_ms_overwrite",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("manuscript.js missing %q for published re-import confirmation", want)
		}
	}

	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	pubID := seedArticle(t, e.remote.db, article.Article{
		Title: "再受取記事", Slug: "reimport-pub", ContentMarkdown: "初版本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: chief.ID,
	})
	ed := e.local.loggedIn(chief)
	expectStatus(t, ed.postJSON("/admin/remote/published/"+pubID+"/import", nil, nil), http.StatusOK)

	var listOut struct {
		Articles []struct {
			ID                string `json:"id"`
			ServerUpdatedAt   string `json:"server_updated_at"`
			ServerFingerprint string `json:"server_fingerprint"`
		} `json:"articles"`
	}
	expectStatus(t, ed.getJSON("/admin/remote/published?limit=50", &listOut), http.StatusOK)
	if len(listOut.Articles) != 1 || listOut.Articles[0].ID != pubID || listOut.Articles[0].ServerUpdatedAt == "" || listOut.Articles[0].ServerFingerprint == "" {
		t.Fatalf("unexpected published list = %+v", listOut)
	}
	staleAt := listOut.Articles[0].ServerUpdatedAt
	staleFP := listOut.Articles[0].ServerFingerprint

	// ローカル側を変更しておき、再受け取りで need_confirm=409 になることを確認。
	expectRedirect(t, ed.postForm("/admin/articles/"+pubID, url.Values{
		"title": {"ローカル変更"}, "category_id": {"1"}, "content_markdown": {"ローカル本文"}, "action": {"publish"},
	}), "/admin/articles/"+pubID+"/edit")

	var confirmErr struct {
		NeedConfirm bool   `json:"need_confirm"`
		Code        string `json:"code"`
	}
	expectStatus(t, ed.postJSON("/admin/remote/published/"+pubID+"/import", nil, &confirmErr), http.StatusConflict)
	if !confirmErr.NeedConfirm {
		t.Fatalf("expected need_confirm=true on 409, got %+v", confirmErr)
	}

	// 確認ダイアログ待ちの間に公開サーバーが更新された場合は stale 409 と新版情報が返る。
	bumpRemote(t, e, pubID, "公開サーバー更新後", "更新後本文")
	var staleErr struct {
		Code        string `json:"code"`
		NeedConfirm bool   `json:"need_confirm"`
		Preview     struct {
			ServerUpdatedAt   string `json:"server_updated_at"`
			ServerFingerprint string `json:"server_fingerprint"`
		} `json:"preview"`
	}
	expectStatus(t, ed.postJSON("/admin/remote/published/"+pubID+"/import", url.Values{
		"overwrite":        {"1"},
		"base_updated_at":  {staleAt},
		"base_fingerprint": {staleFP},
	}, &staleErr), http.StatusConflict)
	if staleErr.Code != "remote_import_stale" || !staleErr.NeedConfirm || staleErr.Preview.ServerUpdatedAt == "" || staleErr.Preview.ServerFingerprint == "" {
		t.Fatalf("stale error = %+v, want code=remote_import_stale with refreshed preview metadata", staleErr)
	}

	// 新しい版情報で overwrite=1 を再送すれば上書き受け取りが成功する。
	expectStatus(t, ed.postJSON("/admin/remote/published/"+pubID+"/import", url.Values{
		"overwrite":        {"1"},
		"base_updated_at":  {staleErr.Preview.ServerUpdatedAt},
		"base_fingerprint": {staleErr.Preview.ServerFingerprint},
	}, nil), http.StatusOK)
	if got := e.local.mustGetArticle(pubID); got.Title != "公開サーバー更新後" || got.ContentMarkdown != "更新後本文" {
		t.Fatalf("after overwrite import = %+v", got)
	}
}

func TestFlashUserReassignedDisplayed(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	adm := env.loggedIn(admin)

	resJA := adm.get("/admin/users?flash=user_reassigned")
	expectStatus(t, resJA, http.StatusOK)
	expectContains(t, resJA.Body, "記事・ページの作成者を引き継ぎました")

	adm.useEnglish()
	resEN := adm.get("/admin/users?flash=user_reassigned")
	expectStatus(t, resEN, http.StatusOK)
	expectContains(t, resEN.Body, "Handed over the authorship of posts and pages to the selected user")
}

func TestUserDisplayNameUpdatePreservesHTTPSession(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	writer := env.loggedIn(studentA)

	expectStatus(t, writer.get("/admin"), http.StatusOK)

	// 表示名だけの更新（role は元の writer のまま）ではセッションが維持される。
	expectRedirect(t, adm.postForm("/admin/users/"+studentA.ID+"/edit", url.Values{
		"display_name": {"新しい佐藤"},
		"role":         {string(auth.RoleWriter)},
	}), "/admin/users?flash=user_updated")
	expectStatus(t, writer.get("/admin"), http.StatusOK)

	// ロールを変更したときは即座にセッションが失効する。
	expectRedirect(t, adm.postForm("/admin/users/"+studentA.ID+"/edit", url.Values{
		"display_name": {"昇格した佐藤"},
		"role":         {string(auth.RoleEditor)},
	}), "/admin/users?flash=user_updated")
	expectRedirect(t, writer.get("/admin"), "/admin/login")
}

func TestRemoteUnpublishSendsBaseAndRejectsStaleOrMissingBaseline(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)

	// 1) 公開先が古い版からの取り下げを拒否したら、両方の記事が公開中のまま残る。
	staleID := seedArticle(t, e.remote.db, article.Article{
		Title: "公開中1", Slug: "unpub-stale", ContentMarkdown: "本文1",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: chief.ID,
	})
	expectStatus(t, ed.postJSON("/admin/remote/published/"+staleID+"/import", nil, nil), http.StatusOK)
	bumpRemote(t, e, staleID, "公開先更新", "更新本文")

	res := ed.postForm("/admin/articles/"+staleID, url.Values{
		"title": {"下書き戻し"}, "category_id": {"1"}, "content_markdown": {"本文1"}, "action": {"draft"},
	})
	expectStatus(t, res, http.StatusBadGateway)
	if local := e.local.mustGetArticle(staleID); local.Status != article.StatusPublished {
		t.Fatalf("local status with stale baseline = %s", local.Status)
	}
	if rem := e.remote.getArticle(staleID); rem.Status != article.StatusPublished {
		t.Fatalf("remote article unpublished despite stale baseline: %+v", rem)
	}

	// 2) ローカルに RemoteUpdatedAt が無い状態では BaseUpdatedAt が送られず、公開サーバー側が 409 で拒否する。
	fixedID := "no-base-unpub-1"
	if err := article.NewService(e.remote.db).Save(&article.Article{
		ID: fixedID, Title: "公開中2", Slug: "unpub-no-base", ContentMarkdown: "本文2",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: chief.ID, CategoryID: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := article.NewService(e.local.db).Save(&article.Article{
		ID: fixedID, Title: "公開中2", Slug: "unpub-no-base", ContentMarkdown: "本文2",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: chief.ID, CategoryID: 1,
	}); err != nil {
		t.Fatal(err)
	}
	res = ed.postForm("/admin/articles/"+fixedID, url.Values{
		"title": {"下書き戻し"}, "category_id": {"1"}, "content_markdown": {"本文2"}, "action": {"draft"},
	})
	expectStatus(t, res, http.StatusBadGateway)
	if local := e.local.mustGetArticle(fixedID); local.Status != article.StatusPublished {
		t.Fatalf("local status with missing baseline = %s", local.Status)
	}
	if rem := e.remote.getArticle(fixedID); rem.Status != article.StatusPublished {
		t.Fatalf("remote article unpublished without base_updated_at: %+v", rem)
	}
}

func TestManuscriptInboxHasMoreNoticeAndLockBannerTakeoverCopy(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	wr := e.local.loggedIn(studentA)

	svc := article.NewService(e.remote.db)
	for i := range maxPendingArticles {
		if err := svc.Save(&article.Article{
			Title: fmt.Sprintf("校閲待ち %03d", i), Slug: fmt.Sprintf("inbox-cap-%03d", i),
			ContentMarkdown: "本文", Status: article.StatusReview, AuthorID: studentA.ID, CategoryID: 1,
		}); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}
	resExact := ed.get("/admin/manuscripts")
	expectStatus(t, resExact, http.StatusOK)
	expectNotContains(t, resExact.Body, `id="manuscript-inbox-more"`)

	if err := svc.Save(&article.Article{
		Title: "校閲待ち 201件目", Slug: "inbox-cap-201",
		ContentMarkdown: "本文", Status: article.StatusReview, AuthorID: studentA.ID, CategoryID: 1,
	}); err != nil {
		t.Fatalf("seed 201st: %v", err)
	}
	resMoreJA := ed.get("/admin/manuscripts")
	expectStatus(t, resMoreJA, http.StatusOK)
	expectContains(t, resMoreJA.Body, `id="manuscript-inbox-more"`, "200件")

	ed.useEnglish()
	resMoreEN := ed.get("/admin/manuscripts")
	expectStatus(t, resMoreEN, http.StatusOK)
	expectContains(t, resMoreEN.Body, `id="manuscript-inbox-more"`, "more than 200 items")
	ed.useJapanese()

	// lock_banner.html: チェックアウト時の「引き継ぐと編集できるようになります」文言は編集者以上のみ表示する。
	coID := wr.createArticle("チェックアウトバナー確認", "本文")
	expectStatus(t, wr.postAPI("/admin/articles/"+coID+"/unlock", "", nil), http.StatusNoContent)
	if err := e.local.server.articles.SetCheckout(t.Context(), coID, "別のPC", "pc-other", e.local.server.now().UTC()); err != nil {
		t.Fatal(err)
	}

	wrEditJA := wr.get("/admin/articles/" + coID + "/edit")
	expectStatus(t, wrEditJA, http.StatusOK)
	expectContains(t, wrEditJA.Body, "別のPC")
	expectNotContains(t, wrEditJA.Body, "引き継ぐと編集できるようになります")

	wr.useEnglish()
	wrEditEN := wr.get("/admin/articles/" + coID + "/edit")
	expectStatus(t, wrEditEN, http.StatusOK)
	expectNotContains(t, wrEditEN.Body, "Take over to edit it.")
	wr.useJapanese()

	edEditJA := ed.get("/admin/articles/" + coID + "/edit")
	expectStatus(t, edEditJA, http.StatusOK)
	expectContains(t, edEditJA.Body, "引き継ぐと編集できるようになります")

	ed.useEnglish()
	edEditEN := ed.get("/admin/articles/" + coID + "/edit")
	expectStatus(t, edEditEN, http.StatusOK)
	expectContains(t, edEditEN.Body, "Take over to edit it.")
}

func extractHTMLTagAttr(t *testing.T, body, marker, attr string) string {
	t.Helper()
	tagRe := regexp.MustCompile(`<[a-z]+\b[^>]*` + regexp.QuoteMeta(marker) + `[^>]*>`)
	tag := tagRe.FindString(body)
	if tag == "" {
		t.Fatalf("element containing %q not found in HTML", marker)
	}
	attrRe := regexp.MustCompile(`\s` + regexp.QuoteMeta(attr) + `="([^"]*)"`)
	m := attrRe.FindStringSubmatch(tag)
	if m == nil {
		t.Fatalf("attribute %q not found in tag %s", attr, tag)
	}
	return m[1]
}

// TestManuscriptsHTMLRoundTripWithNanosecondTimestamps は、未取得の公開サーバー原稿に対して
// 「届いた原稿」HTML から抽出した data-server-updated-at（RFC3339Nano）をそのまま POST して
// 公開・予約・予約取り消しがすべて 200 で成功し、秒精度へ切り捨てると 409 になることを確かめる。
func TestManuscriptsHTMLRoundTripWithNanosecondTimestamps(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	now := time.Now().UTC().Add(time.Minute).Truncate(time.Second).Add(987654321 * time.Nanosecond)
	e.local.setClock(now)
	e.remote.setClock(now)
	ed := e.local.loggedIn(chief)

	pubID := seedArticle(t, e.remote.db, article.Article{
		Title: "ナノ秒公開原稿", Slug: "nano-publish", ContentMarkdown: "本文A",
		Status: article.StatusReview, AuthorID: studentA.ID,
	})
	schedID := seedArticle(t, e.remote.db, article.Article{
		Title: "ナノ秒予約原稿", Slug: "nano-schedule", ContentMarkdown: "本文B",
		Status: article.StatusReview, AuthorID: studentA.ID,
	})
	pubAt := now.Add(-30 * time.Minute).Truncate(time.Second).Add(123456789 * time.Nanosecond)
	schedAt := now.Add(-15 * time.Minute).Truncate(time.Second).Add(234567891 * time.Nanosecond)
	if _, err := e.remote.db.Exec(`UPDATE articles SET updated_at = ? WHERE id = ?`, pubAt, pubID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.remote.db.Exec(`UPDATE articles SET updated_at = ? WHERE id = ?`, schedAt, schedID); err != nil {
		t.Fatal(err)
	}
	if got := e.remote.mustGetArticle(pubID).UpdatedAt; got.Nanosecond() != 123456789 {
		t.Fatalf("remote pub UpdatedAt = %v, want 123456789ns", got)
	}
	if got := e.remote.mustGetArticle(schedID).UpdatedAt; got.Nanosecond() != 234567891 {
		t.Fatalf("remote sched UpdatedAt = %v, want 234567891ns", got)
	}
	if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id IN (?, ?)`, pubID, schedID); n != 0 {
		t.Fatalf("expected unimported articles locally, got count=%d", n)
	}

	// 秒精度に切り捨てた base_updated_at では 409 になる（RFC3339Nano が必須であることの前提確認）。
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+pubID+"/publish", url.Values{
		"base_updated_at": {pubAt.UTC().Format(time.RFC3339)},
	}, nil), http.StatusConflict)

	// 「届いた原稿」HTML から各ボタン・フォームの data-server-updated-at をそのまま抽出して POST する。
	inbox := ed.get("/admin/manuscripts")
	expectStatus(t, inbox, http.StatusOK)

	pubBase := extractHTMLTagAttr(t, inbox.Body, `data-remote-inbox-publish="`+pubID+`"`, "data-server-updated-at")
	if !strings.Contains(pubBase, ".123456789Z") {
		t.Fatalf("publish data-server-updated-at = %q, want RFC3339Nano", pubBase)
	}
	schedBase := extractHTMLTagAttr(t, inbox.Body, `data-remote-schedule-form="`+schedID+`"`, "data-server-updated-at")
	if !strings.Contains(schedBase, ".234567891Z") {
		t.Fatalf("schedule data-server-updated-at = %q, want RFC3339Nano", schedBase)
	}

	// 1) 公開サーバーで公開する
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+pubID+"/publish", url.Values{
		"base_updated_at": {pubBase},
	}, nil), http.StatusOK)
	if got := e.remote.mustGetArticle(pubID); got.Status != article.StatusPublished {
		t.Fatalf("remote pub status = %s, want published", got.Status)
	}

	// 2) 日時を決めて予約
	future := now.In(jst).Add(48 * time.Hour).Format("2006-01-02T15:04")
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+schedID+"/schedule", url.Values{
		"publish_at":      {future},
		"base_updated_at": {schedBase},
	}, nil), http.StatusOK)
	afterSched := e.remote.mustGetArticle(schedID)
	if !article.IsScheduled(afterSched, now) || afterSched.UpdatedAt.Nanosecond() != 987654321 {
		t.Fatalf("remote scheduled = status:%s pub:%v updated:%v", afterSched.Status, afterSched.PublishedAt, afterSched.UpdatedAt)
	}

	// 3) 再描画された「届いた原稿」HTML の「予約を取り消す」ボタンから抽出した data-server-updated-at で取り消す
	inboxAfter := ed.get("/admin/manuscripts")
	expectStatus(t, inboxAfter, http.StatusOK)
	unschedBase := extractHTMLTagAttr(t, inboxAfter.Body, `data-remote-unschedule="`+schedID+`"`, "data-server-updated-at")
	if !strings.Contains(unschedBase, ".987654321Z") {
		t.Fatalf("unschedule data-server-updated-at = %q, want RFC3339Nano", unschedBase)
	}
	expectStatus(t, ed.postJSON("/admin/remote/scheduled/"+schedID+"/unschedule", url.Values{
		"base_updated_at": {unschedBase},
	}, nil), http.StatusOK)
	if got := e.remote.mustGetArticle(schedID); got.Status != article.StatusReview || got.PublishedAt != nil {
		t.Fatalf("remote after unschedule = status:%s pub:%v", got.Status, got.PublishedAt)
	}

	// 4) ダッシュボード API（/admin/remote/pending）からも server_updated_at（RFC3339Nano）が返り、予約・取り消しできる。
	var pend remotePendingList
	expectStatus(t, ed.getJSON("/admin/remote/pending", &pend), http.StatusOK)
	if len(pend.Articles) != 1 || pend.Articles[0].ID != schedID || pend.Articles[0].ServerUpdatedAt == nil {
		t.Fatalf("pending articles = %+v", pend.Articles)
	}
	e.local.setClock(now.Add(time.Minute))
	e.remote.setClock(now.Add(time.Minute))
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+schedID+"/schedule", url.Values{
		"publish_at":      {future},
		"base_updated_at": {pend.Articles[0].ServerUpdatedAt.UTC().Format(time.RFC3339Nano)},
	}, nil), http.StatusOK)
	pend = remotePendingList{}
	expectStatus(t, ed.getJSON("/admin/remote/pending", &pend), http.StatusOK)
	if len(pend.Scheduled) != 1 || pend.Scheduled[0].ID != schedID || pend.Scheduled[0].ServerUpdatedAt == nil {
		t.Fatalf("pending scheduled = %+v", pend.Scheduled)
	}
	expectStatus(t, ed.postJSON("/admin/remote/scheduled/"+schedID+"/unschedule", url.Values{
		"base_updated_at": {pend.Scheduled[0].ServerUpdatedAt.UTC().Format(time.RFC3339Nano)},
	}, nil), http.StatusOK)

	// JS 側も data-server-updated-at / server_updated_at から base_updated_at を送る配線になっている。
	remoteJS := ed.get("/static/js/remote_sync.js").Body
	expectContains(t, remoteJS, "data-server-updated-at", "a.server_updated_at", "base_updated_at")
}
