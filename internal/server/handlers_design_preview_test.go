package server

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
	"sorus/internal/rag"
)

// designPreviewTokenPattern は写しのトークン（128 ビットの 32 文字の16進数）。
var designPreviewTokenPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// postDesignPreview は c で「公開デザインで確認」を送る（CSRF トークンは postForm が付ける）。
func postDesignPreview(c *client, form url.Values) *response {
	return c.postForm(designPreviewPath, form)
}

// previewForm は form で写しを作り、303 の行き先（/admin/design-preview/<token>）を開いた応答を返す。
func previewForm(t *testing.T, c *client, form url.Values) *response {
	t.Helper()
	loc := expectRedirect(t, postDesignPreview(c, form), designPreviewPath+"/")
	if token := strings.TrimPrefix(loc, designPreviewPath+"/"); !designPreviewTokenPattern.MatchString(token) {
		t.Fatalf("Location = %q, want %s/<32 hex digits>", loc, designPreviewPath)
	}
	res := c.get(loc)
	expectStatus(t, res, http.StatusOK)
	return res
}

// articleFormValues は編集画面の #article-form が送る欄（「公開デザインで確認」に写す欄）。
func articleFormValues(id, title, body string) url.Values {
	return url.Values{"article_id": {id}, "title": {title}, "slug": {""}, "category_id": {"1"}, "excerpt": {""},
		"featured_image_url": {""}, "content_markdown": {body}, "lang": {"ja"}}
}

// articleSnapshot は記事の行のうち、プレビューで変わってはいけない値。
func articleSnapshot(t *testing.T, env *testEnv, id string) string {
	t.Helper()
	var row struct {
		Title   string `db:"title"`
		Body    string `db:"content_markdown"`
		Version int64  `db:"version"`
		Updated string `db:"updated_at"`
		Status  string `db:"status"`
		Lock    string `db:"lock"`
	}
	if err := env.db.Get(&row, `SELECT title, content_markdown, version, CAST(updated_at AS TEXT) AS updated_at, status,
		COALESCE(CAST(checked_out_by AS TEXT), '') AS lock FROM articles WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%+v revisions=%d", row, env.countRows(`SELECT COUNT(*) FROM article_revisions WHERE article_id = ?`, id))
}

// 新規の記事（article_id が空）: フォームのタイトル・本文・カテゴリ・アイキャッチが公開テーマで出て、記事の行は増えない。
// 応答は検索エンジン・キャッシュに残させず、公開ページの CSP と Referrer-Policy を付ける。
func TestDesignPreviewNewArticleRendersFormWithoutSaving(t *testing.T) {
	t.Setenv("THEMES_DIR", t.TempDir())
	env := newTestEnvWith(t, Config{CountStaffViews: true}, nil)
	if _, err := env.db.Exec(`INSERT INTO settings (key, value) VALUES ('theme', 'magazine'), ('analytics_tag', '<script id="site-analytics"></script>')
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.Exec(`INSERT INTO categories (name, slug) VALUES ('研究', 'research')`); err != nil {
		t.Fatal(err)
	}
	var catID int64
	if err := env.db.Get(&catID, `SELECT id FROM categories WHERE slug = 'research'`); err != nil {
		t.Fatal(err)
	}
	writer := env.loggedIn(studentA)
	before := env.countRows(`SELECT COUNT(*) FROM articles`)

	form := articleFormValues("", "まだ保存していない記事", "## はじめに\n\n未保存の段落です。\n\n$$E = mc^2$$")
	form.Set("category_id", fmt.Sprint(catID))
	form.Set("featured_image_url", "/uploads/2026/12/eyecatch.jpg")
	res := previewForm(t, writer, form)
	for header, want := range map[string]string{"Cache-Control": "no-store", "X-Robots-Tag": "noindex",
		"Referrer-Policy": "same-origin", "ETag": ""} {
		if got := res.Header.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	if csp := res.Header.Get("Content-Security-Policy"); csp != env.server.publicCSP() {
		t.Errorf("Content-Security-Policy = %q, want the public CSP %q", csp, env.server.publicCSP())
	}
	expectContains(t, res.Body, `data-theme="magazine"`, `<meta name="robots" content="noindex">`,
		"<title>まだ保存していない記事 | ", "未保存の段落です。", "はじめに", "研究", "/uploads/2026/12/eyecatch.jpg")
	expectNotContainsAny(t, "new article preview", res.Body, `id="site-analytics"`, windowScriptMarker)

	if after := env.countRows(`SELECT COUNT(*) FROM articles`); after != before {
		t.Errorf("articles: %d rows after the preview, want %d", after, before)
	}
	// 再読み込みしても同じ写しが出る（30 分のあいだ）。
	expectContains(t, writer.get(res.Request.URL.Path).Body, "未保存の段落です。")
	env.flushAnalytics()
	if n := env.countRows(`SELECT COALESCE(SUM(views), 0) FROM article_views_daily`); n != 0 {
		t.Errorf("previews counted %d views, want 0", n)
	}
}

// expectPreviewBand は「公開デザインで確認」の帯（1行の文言と「閉じる」）が、テーマ本体の header より前に1つだけ出て、
// 帯の見た目（theme_preview.css）を読み込んでいることを確かめる。
func expectPreviewBand(t *testing.T, body, notice, closeLabel string) {
	t.Helper()
	if n := strings.Count(body, `class="theme-preview-bar article-preview-bar"`); n != 1 {
		t.Fatalf("preview band appears %d times, want 1", n)
	}
	band := body[strings.Index(body, `class="theme-preview-bar article-preview-bar"`):]
	band = band[:strings.Index(band, `<header`)]
	expectContains(t, band, `role="region"`, `<p class="theme-preview-title">`+notice+`</p>`,
		`<button type="button" data-preview-close>`+closeLabel+`</button>`)
	// 帯は1行の文言と「閉じる」だけ（テーマのプレビューの切り替え・適用・戻るのリンクは出さない）。
	expectNotContains(t, band, `<a `, `<form`, `theme-preview-pages`)
	expectContains(t, body, `/static/css/theme_preview.css`, `/static/js/public.js`)
}

// 「公開デザインで確認」の帯は管理画面の言語で出し、ふつうの公開ページには出さない（live-theme-preview.md §3.5）。
func TestDesignPreviewBand(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := env.loggedIn(studentA)
	form := articleFormValues("", "帯を確かめる記事", "帯の下の本文。")
	expectPreviewBand(t, previewForm(t, writer, form).Body, "公開デザインでのプレビューです。公開ページは変わっていません。", "閉じる")

	expectStatus(t, writer.get("/admin/set-lang?lang=en&return=/admin"), http.StatusSeeOther)
	expectPreviewBand(t, previewForm(t, writer, form).Body, "This is a preview in the site design. The published page has not changed.", "Close")

	expectRedirect(t, env.loggedIn(chief).postForm("/admin/articles/new", articleFormFor("公開した記事", "band-published", "publish")), "/admin/articles/")
	pub := env.newClient().get(articlePath("band-published"))
	expectStatus(t, pub, http.StatusOK)
	expectNotContains(t, pub.Body, `article-preview-bar`, `data-preview-close`, `theme_preview.css`)
}

// 下書き・校閲待ち・予約中・公開中のどの記事でも、フォームの値が出て保存済みの値は出ない。記事の行（版・更新日時・本文）、
// 版の履歴、閲覧数、公開ページは変わらない。
func TestDesignPreviewSavedArticlesShowFormValuesAndChangeNothing(t *testing.T) {
	t.Setenv("THEMES_DIR", t.TempDir())
	env := newTestEnvWith(t, Config{CountStaffViews: true}, nil)
	writer := env.loggedIn(studentA)
	ed := env.loggedIn(chief)
	id := writer.createArticle("保存済みのタイトル", "保存済みの本文です。")
	env.publish(id, "saved-article")
	public := env.newClient().get("/articles/saved-article").Body
	expectContains(t, public, "保存済みの本文です。")

	for _, st := range []struct {
		name, status string
		publishedAt  any
	}{
		{"draft", "draft", nil},
		{"review", "review", nil},
		{"scheduled", "published", time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339)},
		{"published", "published", time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)},
	} {
		t.Run(st.name, func(t *testing.T) {
			if _, err := env.db.Exec(`UPDATE articles SET status = ?, published_at = ? WHERE id = ?`, st.status, st.publishedAt, id); err != nil {
				t.Fatal(err)
			}
			snap := articleSnapshot(t, env, id)
			form := articleFormValues(id, "入力中のタイトル", "入力中の本文です。")
			form.Set("slug", "saved-article")
			res := previewForm(t, ed, form)
			expectContains(t, res.Body, "<title>入力中のタイトル | ", "入力中の本文です。")
			expectNotContainsAny(t, st.name+" preview", res.Body, "保存済みの本文です。", "保存済みのタイトル")
			if got := articleSnapshot(t, env, id); got != snap {
				t.Errorf("article changed by the preview:\n got %s\nwant %s", got, snap)
			}
		})
	}
	if _, err := env.db.Exec(`UPDATE articles SET status = 'published', published_at = ? WHERE id = ?`,
		time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), id); err != nil {
		t.Fatal(err)
	}
	if got := env.newClient().get("/articles/saved-article").Body; !strings.Contains(got, "保存済みの本文です。") || strings.Contains(got, "入力中の本文です。") {
		t.Error("the public page shows the previewed content")
	}
	env.flushAnalytics()
	var views int
	if err := env.db.Get(&views, `SELECT COALESCE(SUM(views), 0) FROM article_views_daily`); err != nil {
		t.Fatal(err)
	}
	if views > 2 { // 公開ページを2回開いた分だけ
		t.Errorf("views = %d, want only the public page views", views)
	}
}

// 公開中の記事で無効（disabled）にした欄（種類・親）が送られなければ保存済みの値で描く。title の欄そのものが無い要求
// （メディア画面から保存済みの内容を見る）は保存済みの内容になる。
func TestDesignPreviewMissingFieldsUseSavedValues(t *testing.T) {
	t.Setenv("THEMES_DIR", t.TempDir())
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	res := ed.postForm("/admin/articles/new", url.Values{"title": {"会社案内"}, "kind": {"page"}, "category_id": {"1"},
		"content_markdown": {"保存済みのページ本文"}, "action": {"draft"}})
	m := editPathPattern.FindStringSubmatch(expectRedirect(t, res, "/admin/articles/"))
	if m == nil {
		t.Fatal("no page id")
	}
	id := m[1]
	expectStatus(t, ed.postAPI("/admin/articles/"+id+"/unlock", "", nil), http.StatusNoContent)

	// 種類の欄が無い: 保存済みの種類（ページ）で、ページのテンプレートで描く。
	form := articleFormValues(id, "入力中の会社案内", "入力中のページ本文")
	page := previewForm(t, ed, form)
	expectContains(t, page.Body, "入力中のページ本文")
	expectNotContainsAny(t, "page preview", page.Body, `class="article-meta"`)

	// title の無い要求は保存済みの内容。
	saved := previewForm(t, ed, url.Values{"article_id": {id}})
	expectContains(t, saved.Body, "<title>会社案内 | ", "保存済みのページ本文")
	expectNotContainsAny(t, "saved preview", saved.Body, "入力中のページ本文")

	// 新規で title が無い要求は保存と同じく断る。
	expectStatus(t, postDesignPreview(ed, url.Values{"content_markdown": {"本文だけ"}}), http.StatusUnprocessableEntity)
}

// 閲覧専用・編集ロック中の編集画面は、種類・カテゴリ・親・並び順の欄が無効（disabled）で FormData に入らない。その送信でも
// 422 にせず、保存済みの記事の値（カテゴリ・種類・親）で描く。記事・固定ページの両方で確かめる。
func TestDesignPreviewReadOnlyFormUsesSavedCategoryAndHierarchy(t *testing.T) {
	t.Parallel()
	env := newDocNavPagesEnv(t)
	h := seedHierarchy(t, env)
	if _, err := env.db.Exec(`INSERT INTO categories (name, slug) VALUES ('研究室だより', 'lab-news')`); err != nil {
		t.Fatal(err)
	}
	var catID int64
	if err := env.db.Get(&catID, `SELECT id FROM categories WHERE slug = 'lab-news'`); err != nil {
		t.Fatal(err)
	}
	ed := env.loggedIn(chief)
	form := articleFormFor("閲覧専用の記事", "readonly-post", "draft")
	form.Set("category_id", fmt.Sprint(catID))
	m := editPathPattern.FindStringSubmatch(expectRedirect(t, ed.postForm("/admin/articles/new", form), "/admin/articles/"))
	if m == nil {
		t.Fatal("no article id")
	}
	postID := m[1]
	expectStatus(t, ed.postAPI("/admin/articles/"+postID+"/unlock", "", nil), http.StatusNoContent)

	// 閲覧専用の編集画面が送る欄（disabled の kind・category_id・parent_id・sort_order が無い）。空のカテゴリも同じ。
	readOnly := func(id, title, body string) url.Values {
		v := articleFormValues(id, title, body)
		v.Del("category_id")
		return v
	}
	for _, cat := range []string{"absent", "empty"} {
		f := readOnly(postID, "閲覧専用の記事", "閲覧専用の本文。")
		if cat == "empty" {
			f.Set("category_id", "")
		}
		res := previewForm(t, ed, f)
		expectContains(t, res.Body, "閲覧専用の本文。", "研究室だより")
	}

	// 固定ページ: 保存済みの親（ガイド）のパンくずで、ページのテンプレートで描く。
	res := previewForm(t, ed, readOnly(h.quickstart, "クイックスタート", "閲覧専用のページ本文"))
	expectContains(t, res.Body, "閲覧専用のページ本文", "<li><a href=\"/guide\">ガイド</a></li>\n    <li aria-current=\"page\">クイックスタート</li>")
	expectNotContainsAny(t, "read-only page preview", res.Body, `class="article-meta"`)
}

// 固定ページ: 未保存のタイトル・並び順・親が、サイドバー・ページ送り・パンくずリストに反映される。
func TestDesignPreviewPageHierarchyUsesUnsavedValues(t *testing.T) {
	t.Parallel()
	env := newDocNavPagesEnv(t)
	h := seedHierarchy(t, env)
	ed := env.loggedIn(chief)
	form := url.Values{"article_id": {h.quickstart}, "title": {"はじめの一歩"}, "slug": {"guide-quickstart"}, "kind": {"page"},
		"category_id": {"1"}, "content_markdown": {"本文"}, "parent_id": {h.guide}, "sort_order": {"0"}}

	res := previewForm(t, ed, form)
	sidebar := docSidebar(res.Body)
	expectContains(t, sidebar, `<li><a href="/guide-quickstart" aria-current="page">はじめの一歩</a></li>`)
	expectNotContainsAny(t, "renamed sidebar", sidebar, "クイックスタート")
	// 並び順 0 にしたので、インストール（1）より前に並ぶ。
	if i, j := strings.Index(sidebar, "はじめの一歩"), strings.Index(sidebar, "インストール"); !(i >= 0 && i < j) {
		t.Errorf("sidebar order is not updated (はじめの一歩 %d, インストール %d):\n%s", i, j, sidebar)
	}
	expectContains(t, res.Body, `class="doc-pager-link doc-pager-prev" href="/guide"`, `class="doc-pager-link doc-pager-next" href="/guide-install"`,
		"<li><a href=\"/guide\">ガイド</a></li>\n    <li aria-current=\"page\">はじめの一歩</li>")

	// 親をインストールに変えると、パンくずリストに祖先が増える。
	form.Set("parent_id", h.install)
	res = previewForm(t, ed, form)
	expectContains(t, res.Body, "<li><a href=\"/guide\">ガイド</a></li>\n    <li><a href=\"/guide-install\">インストール</a></li>\n    <li aria-current=\"page\">はじめの一歩</li>")

	// 公開ページは変わらない。
	pub := env.newClient().get("/guide-quickstart")
	expectContains(t, docSidebar(pub.Body), `<li><a href="/guide-quickstart" aria-current="page">クイックスタート</a></li>`)
	expectNotContainsAny(t, "public page", pub.Body, "はじめの一歩")
}

// 保存できない入力（不正なアイキャッチ・存在しないカテゴリ・自分自身を親）は 422 で、保存と同じ文言を出す。
func TestDesignPreviewValidatesLikeSave(t *testing.T) {
	t.Setenv("THEMES_DIR", t.TempDir())
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	page := ed.postForm("/admin/articles/new", url.Values{"title": {"親にできないページ"}, "kind": {"page"}, "category_id": {"1"},
		"content_markdown": {"本文"}, "action": {"draft"}})
	m := editPathPattern.FindStringSubmatch(expectRedirect(t, page, "/admin/articles/"))
	if m == nil {
		t.Fatal("no page id")
	}
	pageID := m[1]
	for _, tc := range []struct {
		name string
		form url.Values
		want string
	}{
		{"featured image", url.Values{"featured_image_url": {"javascript:alert(1)"}}, "アイキャッチ画像の URL が正しくありません"},
		{"category", url.Values{"category_id": {"9999"}}, "カテゴリを選択してください"},
		{"self parent", url.Values{"article_id": {pageID}, "kind": {"page"}, "parent_id": {pageID}, "sort_order": {"0"}}, "自分自身"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			form := articleFormValues("", "入力の不備", "本文")
			for k, v := range tc.form {
				form[k] = v
			}
			res := postDesignPreview(ed, form)
			expectStatus(t, res, http.StatusUnprocessableEntity)
			expectContains(t, res.Body, "保存できない入力があります", tc.want)
		})
	}
}

// タイトル・抜粋・共著者の <script> はエスケープし、本文の <script>・onerror は取り除く。
func TestDesignPreviewEscapesAndSanitizes(t *testing.T) {
	t.Setenv("THEMES_DIR", t.TempDir())
	env := newTestEnv(t)
	writer := env.loggedIn(studentA)
	form := articleFormValues("", `<script>alert("title")</script>`, "本文の段落\n\n<script>alert('body')</script>\n\n<img src=x onerror=alert(1)>")
	form.Set("excerpt", `<script>alert("excerpt")</script>`)
	form.Set("co_authors", `<script>alert("coauthor")</script>`)
	res := previewForm(t, writer, form)
	expectContains(t, res.Body, "本文の段落", "&lt;script&gt;")
	expectNotContainsAny(t, "xss", res.Body, `<script>alert(`, "onerror=", `alert('body')`)
	if res.Header.Get("Content-Security-Policy") == "" {
		t.Error("no Content-Security-Policy")
	}
}

// 守り: CSRF トークンが無ければ 403、ほかのライターの下書きは 403、ゴミ箱・存在しない記事は 404、
// ほかの利用者のトークン・期限切れ・知らないトークンは 404、ログインしていなければログイン画面へ。
func TestDesignPreviewGuards(t *testing.T) {
	t.Setenv("THEMES_DIR", t.TempDir())
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	env := newTestEnv(t)
	env.setClockFunc(func() time.Time { return time.Unix(0, now.Load()) })
	writer := env.loggedIn(studentA)
	other := env.loggedIn(studentB)
	draft := writer.createArticle("山田さんの下書き", "本文")

	expectStatus(t, writer.postRaw(designPreviewPath, articleFormValues("", "CSRF なし", "本文")), http.StatusForbidden)
	expectStatus(t, postDesignPreview(other, articleFormValues(draft, "ほかの人の下書き", "本文")), http.StatusForbidden)
	expectStatus(t, postDesignPreview(writer, articleFormValues("no-such-id", "知らない記事", "本文")), http.StatusNotFound)
	if res := env.newClient().postForm(designPreviewPath, articleFormValues("", "ログインなし", "本文")); res.StatusCode < 300 ||
		res.StatusCode == http.StatusSeeOther && strings.HasPrefix(res.Header.Get("Location"), designPreviewPath) {
		t.Errorf("a visitor who is not logged in made a preview (status %d)", res.StatusCode)
	}

	loc := expectRedirect(t, postDesignPreview(writer, articleFormValues(draft, "自分の写し", "本文")), designPreviewPath+"/")
	expectStatus(t, writer.get(loc), http.StatusOK)
	expectStatus(t, other.get(loc), http.StatusNotFound)
	expectRedirect(t, env.newClient().get(loc), "/admin/login")
	expectStatus(t, writer.get(designPreviewPath+"/"+strings.Repeat("0", 32)), http.StatusNotFound)
	now.Add(int64(designPreviewTTL))
	expectStatus(t, writer.get(loc), http.StatusNotFound)

	expectStatus(t, writer.postForm("/admin/articles/"+draft+"/delete", nil), http.StatusSeeOther)
	expectStatus(t, postDesignPreview(writer, articleFormValues(draft, "ゴミ箱", "本文")), http.StatusNotFound)

	// 古いルートは消した（転送もしない）。
	expectStatus(t, writer.get("/admin/articles/"+draft+"/preview"), http.StatusNotFound)
	if res := writer.postAPI("/admin/articles/"+draft+"/preview-open", "", nil); res.StatusCode != http.StatusNotFound &&
		res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST preview-open: status %d, want 404 or 405", res.StatusCode)
	}
	// サーバーモードには既定のブラウザで開かせる操作も、使い捨てのプレビューも無い。
	opened := stubDesktopOpenBrowser(t, nil)
	expectStatus(t, writer.postAPI(designPreviewPath+"/open", "application/x-www-form-urlencoded",
		strings.NewReader(articleFormValues("", "サーバー", "本文").Encode())), http.StatusNotFound)
	expectStatus(t, env.newClient().get(PreviewTokenPath+"/"+strings.Repeat("a", 32)), http.StatusNotFound)
	if len(*opened) != 0 {
		t.Errorf("server mode opened %q", *opened)
	}
}

// openDesignPreview は c で写しを既定のブラウザに開かせ、開かせた URL のトークンを返す。
func openDesignPreview(t *testing.T, env *testEnv, c *client, opened *[]string, form url.Values) string {
	t.Helper()
	before := len(*opened)
	expectStatus(t, c.postAPI(designPreviewPath+"/open", "application/x-www-form-urlencoded", strings.NewReader(form.Encode())),
		http.StatusNoContent)
	if len(*opened) != before+1 {
		t.Fatalf("opened %q, want one more URL", *opened)
	}
	u := (*opened)[len(*opened)-1]
	prefix := env.srv.URL + PreviewTokenPath + "/"
	token, ok := strings.CutPrefix(u, prefix)
	if !ok || !designPreviewTokenPattern.MatchString(token) {
		t.Fatalf("opened %q, want %s<32 hex digits>", u, prefix)
	}
	return token
}

// デスクトップモード: /open は入力中の内容の写しを既定のブラウザ（ログインの Cookie が無い）に /_preview/<token> で
// 開かせて 204。1回だけ・60 秒だけ使え、閲覧数に数えず、開いている画面の接続のスクリプト・解析タグも入れない。
// ブラウザを起動できなければ 500 にして写しを消す。
func TestDesignPreviewDesktopOpensDefaultBrowser(t *testing.T) {
	t.Setenv("THEMES_DIR", t.TempDir())
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	opened := stubDesktopOpenBrowser(t, nil)
	env, _ := newDesktopEnv(t)
	env.setClockFunc(func() time.Time { return time.Unix(0, now.Load()) })
	if _, err := env.db.Exec(`INSERT INTO settings (key, value) VALUES ('theme', 'magazine'), ('analytics_tag', '<script id="site-analytics"></script>')
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`); err != nil {
		t.Fatal(err)
	}
	c := env.completeSetup()
	id := c.createArticle("既定のブラウザで確かめる下書き", "保存済みの本文")
	form := articleFormValues(id, "既定のブラウザで確かめる下書き", "## はじめに\n\n入力中の段落です。")

	token := openDesignPreview(t, env, c, opened, form)
	if again := openDesignPreview(t, env, c, opened, form); again == token {
		t.Fatalf("two previews got the same token %q", token)
	}
	browser := env.newClient()
	res := browser.get(PreviewTokenPath + "/" + token)
	expectStatus(t, res, http.StatusOK)
	for header, want := range map[string]string{"Cache-Control": "no-store", "X-Robots-Tag": "noindex", "Referrer-Policy": "same-origin", "ETag": ""} {
		if got := res.Header.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	expectContains(t, res.Body, `data-theme="magazine"`, `<meta name="robots" content="noindex">`, "入力中の段落です。")
	expectNotContainsAny(t, "token preview", res.Body, windowScriptMarker, `id="site-analytics"`, "保存済みの本文")
	expectPreviewBand(t, res.Body, "公開デザインでのプレビューです。公開ページは変わっていません。", "閉じる")
	// 1回だけ使える。管理画面の GET でも開けない。
	expectStatus(t, browser.get(PreviewTokenPath+"/"+token), http.StatusNotFound)
	expectStatus(t, c.get(designPreviewPath+"/"+token), http.StatusNotFound)

	t.Run("expires after 60 seconds", func(t *testing.T) {
		token := openDesignPreview(t, env, c, opened, form)
		now.Add(int64(designPreviewOneShotTTL))
		expectStatus(t, browser.get(PreviewTokenPath+"/"+token), http.StatusNotFound)
	})
	t.Run("admin tokens do not open in the default browser", func(t *testing.T) {
		loc := expectRedirect(t, postDesignPreview(c, form), designPreviewPath+"/")
		expectStatus(t, browser.get(PreviewTokenPath+"/"+strings.TrimPrefix(loc, designPreviewPath+"/")), http.StatusNotFound)
	})
	t.Run("requires CSRF", func(t *testing.T) {
		before := len(*opened)
		expectStatus(t, c.postRaw(designPreviewPath+"/open", form), http.StatusForbidden)
		if len(*opened) != before {
			t.Errorf("opened %q without a CSRF token", *opened)
		}
	})
	t.Run("browser failure revokes the token", func(t *testing.T) {
		fail := stubDesktopOpenBrowser(t, errors.New("no browser"))
		expectStatus(t, c.postAPI(designPreviewPath+"/open", "application/x-www-form-urlencoded", strings.NewReader(form.Encode())),
			http.StatusInternalServerError)
		if len(*fail) != 1 {
			t.Fatalf("tried to open %q, want one URL", *fail)
		}
		token := strings.TrimPrefix((*fail)[0], env.srv.URL+PreviewTokenPath+"/")
		expectStatus(t, env.newClient().get(PreviewTokenPath+"/"+token), http.StatusNotFound)
	})

	env.flushAnalytics()
	if n := env.countRows(`SELECT COALESCE(SUM(views), 0) FROM article_views_daily`); n != 0 {
		t.Errorf("token previews counted %d views, want 0", n)
	}
}

// 関連記事は保存済みの行から求め、未保存のタイトルで作った結果を関連記事のキャッシュに入れない。
func TestDesignPreviewDoesNotPolluteRelatedCache(t *testing.T) {
	t.Parallel()
	var targetID, semanticID, keywordID string
	env := newTestEnvWith(t, Config{}, func(db *sqlx.DB) {
		cat := seedCategory(t, db, "研究", "research", "")
		targetID = seedArticle(t, db, article.Article{Title: "サッカー部の練習", Slug: "rel-target", CategoryID: cat,
			ContentMarkdown: "練習しました。", Status: article.StatusPublished, PublishedAt: ago(3 * time.Hour)})
		semanticID = seedArticle(t, db, article.Article{Title: "サッカー部の試合結果", Slug: "rel-semantic", CategoryID: cat,
			ContentMarkdown: "試合に勝ちました。", Status: article.StatusPublished, PublishedAt: ago(2 * time.Hour)})
		keywordID = seedArticle(t, db, article.Article{Title: "量子コンピュータの基礎", Slug: "rel-keyword", CategoryID: cat,
			ContentMarkdown: "量子コンピュータの仕組み。", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	})
	env.server.setRAGService(rag.NewService(env.db, nil))
	setEmbedding(t, env.db, targetID, []float32{1, 0})
	setEmbedding(t, env.db, semanticID, []float32{0.8, 0.6})
	setEmbedding(t, env.db, keywordID, []float32{0, 1})

	form := articleFormValues(targetID, "量子コンピュータ研究会", "本文")
	form.Set("slug", "rel-target")
	res := previewForm(t, env.loggedIn(chief), form)
	if got := relatedTitles(t, res.Body); fmt.Sprint(got) != "[サッカー部の試合結果]" {
		t.Errorf("preview related = %q, want the related articles of the saved row", got)
	}
	if got := relatedTitles(t, env.newClient().get("/articles/rel-target").Body); fmt.Sprint(got) != "[サッカー部の試合結果]" {
		t.Errorf("public related after the preview = %q, want the saved row's", got)
	}
}

func TestDesignPreviewStore(t *testing.T) {
	t.Parallel()
	var st designPreviewStore
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	preview := func(user, title string, oneShot bool) designPreview {
		return designPreview{userID: user, article: article.Article{Title: title}, oneShot: oneShot}
	}
	a, err := st.issue(preview("u1", "a", false), now)
	if err != nil {
		t.Fatal(err)
	}
	b, err := st.issue(preview("u1", "b", true), now)
	if err != nil {
		t.Fatal(err)
	}
	themeToken, err := st.issue(designPreview{userID: "u1", themeID: "docs"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if a == b || !designPreviewTokenPattern.MatchString(a) || !designPreviewTokenPattern.MatchString(b) {
		t.Fatalf("tokens %q and %q must be distinct 32-digit hex strings", a, b)
	}
	// 管理画面の写しは本人だけ・期限内なら何度でも。
	for range 2 {
		if p, ok := st.get(a, "u1", now); !ok || p.article.Title != "a" {
			t.Errorf("get(a) = %+v, %v", p, ok)
		}
	}
	if _, ok := st.get(a, "u2", now); ok {
		t.Error("another user got the preview")
	}
	if _, ok := st.consume(a, now); ok {
		t.Error("an admin preview was consumed as a one-shot token")
	}
	if _, ok := st.get(b, "u1", now); ok {
		t.Error("a one-shot preview was served on the admin route")
	}
	for _, token := range []string{a, b} {
		if _, ok := st.getTheme(token, now); ok {
			t.Error("an article preview was served as a theme")
		}
	}
	if _, ok := st.get(themeToken, "u1", now); ok {
		t.Error("a theme preview was served as an article on the admin route")
	}
	if _, ok := st.consume(themeToken, now); ok {
		t.Error("a theme preview was consumed as a one-shot article token")
	}
	if id, ok := st.getTheme(themeToken, now); !ok || id != "docs" {
		t.Errorf("getTheme(themeToken) = %q, %v", id, ok)
	}
	// 既定のブラウザ用は1回だけ・60 秒。
	if p, ok := st.consume(b, now.Add(designPreviewOneShotTTL-time.Nanosecond)); !ok || p.article.Title != "b" {
		t.Errorf("consume(b) = %+v, %v", p, ok)
	}
	if _, ok := st.consume(b, now); ok {
		t.Error("a one-shot token was used twice")
	}
	c, _ := st.issue(preview("u1", "c", true), now)
	if _, ok := st.consume(c, now.Add(designPreviewOneShotTTL)); ok {
		t.Error("an expired one-shot token was accepted")
	}
	if _, ok := st.get(a, "u1", now.Add(designPreviewTTL-time.Second)); !ok {
		t.Error("an admin preview expired before 30 minutes")
	}
	if _, ok := st.get(a, "u1", now.Add(designPreviewTTL)); ok {
		t.Error("an expired admin preview was served")
	}
	later := now.Add(designPreviewTTL)
	d, _ := st.issue(preview("u1", "d", false), later)
	st.revoke(d)
	if _, ok := st.get(d, "u1", later); ok {
		t.Error("a revoked preview was served")
	}
}

// 1人 5 件を超えたらその人の古いものから、全体で 32 MiB を超えたら全体の古いものから消す。
func TestDesignPreviewStoreLimits(t *testing.T) {
	t.Parallel()
	var st designPreviewStore
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	issue := func(user string, body int) string {
		t.Helper()
		token, err := st.issue(designPreview{userID: user, article: article.Article{ContentMarkdown: strings.Repeat("x", body)}}, now)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	other := issue("u2", 10)
	var mine []string
	for range designPreviewPerUser + 2 {
		mine = append(mine, issue("u1", 10))
	}
	for i, token := range mine {
		_, ok := st.get(token, "u1", now)
		if want := i >= 2; ok != want {
			t.Errorf("preview %d kept = %v, want %v", i, ok, want)
		}
	}
	if _, ok := st.get(other, "u2", now); !ok {
		t.Error("another user's preview was evicted by the per-user limit")
	}

	big := designPreviewMaxBytes/2 - 1024
	first := issue("u3", big)
	second := issue("u4", big)
	third := issue("u5", big)
	if _, ok := st.get(first, "u3", now); ok {
		t.Error("the oldest preview was kept over the total size limit")
	}
	if _, ok := st.get(second, "u4", now); !ok {
		t.Error("a newer preview was evicted")
	}
	if _, ok := st.get(third, "u5", now); !ok {
		t.Error("the newest preview was evicted")
	}
	st.mu.Lock()
	total := st.total
	st.mu.Unlock()
	if total > designPreviewMaxBytes {
		t.Errorf("total = %d, want at most %d", total, designPreviewMaxBytes)
	}
}

// 写しには描くのに使う欄だけを置き（ContentHTML などは持たない）、大きさは置いた文字列の欄すべてで数える。1つで上限を超える
// 写しは置かず、ほかの写しも消さない。
func TestDesignPreviewStoreSizeAndOversize(t *testing.T) {
	t.Parallel()
	var st designPreviewStore
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	big := strings.Repeat("x", 1<<20)
	kept, err := st.issue(designPreview{userID: "u1", savedID: "saved-id", article: article.Article{
		Title: "t", ContentMarkdown: "md", ContentHTML: big, LastEditedBy: big, RemoteFingerprint: big, CheckedOutBy: big,
		AuthorID: "author", TranslationGroupID: "group", SourceArticleID: sql.NullString{String: big, Valid: true},
	}}, now)
	if err != nil {
		t.Fatal(err)
	}
	p, ok := st.get(kept, "u1", now)
	if !ok {
		t.Fatal("preview not kept")
	}
	if p.article.ContentHTML != "" || p.article.LastEditedBy != "" || p.article.RemoteFingerprint != "" ||
		p.article.CheckedOutBy != "" || p.article.SourceArticleID.Valid {
		t.Errorf("preview keeps fields it does not render: %+v", p.article)
	}
	if p.article.AuthorID != "author" || p.article.TranslationGroupID != "group" || p.savedID != "saved-id" {
		t.Errorf("preview lost rendered fields: %+v", p)
	}
	want := len("t") + len("md") + len("author") + len("group") + len("saved-id") + len("u1") + 256
	if p.size != want {
		t.Errorf("size = %d, want %d", p.size, want)
	}
	st.mu.Lock()
	total := st.total
	st.mu.Unlock()
	if total != want {
		t.Errorf("total = %d, want %d", total, want)
	}

	// 1つで上限を超える写しは断り、置いてある写しを消さない。
	huge := designPreview{userID: "u2", article: article.Article{ContentMarkdown: strings.Repeat("x", designPreviewMaxBytes)}}
	if token, err := st.issue(huge, now); !errors.Is(err, errDesignPreviewTooLarge) || token != "" {
		t.Errorf("issue(huge) = %q, %v; want errDesignPreviewTooLarge", token, err)
	}
	if _, ok := st.get(kept, "u1", now); !ok {
		t.Error("an oversized preview evicted another preview")
	}
	st.mu.Lock()
	n, total := len(st.items), st.total
	st.mu.Unlock()
	if n != 1 || total != want {
		t.Errorf("after the oversized preview: %d items, total %d; want 1, %d", n, total, want)
	}
}

// 1つで上限を超える写しを作る要求は、写しを置かずに 413 と利用者向けの文言を返す。
func TestDesignPreviewTooLargeIsRejected(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := env.loggedIn(studentA)
	id := writer.createArticle("大きな記事", "本文")
	if _, err := env.db.Exec(`UPDATE articles SET content_markdown = ? WHERE id = ?`, strings.Repeat("x", designPreviewMaxBytes), id); err != nil {
		t.Fatal(err)
	}
	res := postDesignPreview(writer, url.Values{"article_id": {id}})
	expectStatus(t, res, http.StatusRequestEntityTooLarge)
	expectContains(t, res.Body, "内容が大きすぎるため、プレビューを開けません。")
	env.server.designPreviews.mu.Lock()
	n := len(env.server.designPreviews.items)
	env.server.designPreviews.mu.Unlock()
	if n != 0 {
		t.Errorf("%d previews kept, want 0", n)
	}
}
