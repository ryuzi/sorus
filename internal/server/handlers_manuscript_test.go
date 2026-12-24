package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// postFile は fetch と同じく X-CSRF-Token 付きで、data を file として multipart で POST する。
func (c *client) postFile(path, filename string, data []byte) *response {
	c.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		c.t.Fatal(err)
	}
	fw.Write(data)
	mw.Close()
	req, err := http.NewRequest(http.MethodPost, c.env.srv.URL+path, &buf)
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	req.Header.Set(CSRFHeaderName, c.csrfToken())
	return c.do(req)
}

// manuscriptFileWords は、原稿ファイル（.sorus）のやり取りがあった頃の画面・スクリプトにあった言葉。
var manuscriptFileWords = []string{"原稿ファイル", "manuscript file", `accept=".sorus"`, "（.sorus）", "(.sorus)",
	"data-manuscript-drop", "data-manuscript-export", "/admin/manuscripts/export/", "/admin/manuscripts/button/"}

// 原稿ファイル（.sorus）のやり取りは無い。書き出し（記事の画面のボタン）も、ファイルの読み込み（「届いた原稿」の
// プレビュー・受け取り）も、どの役割でも 404 になり、何も保存しない。画面・スクリプトにも入口や案内を出さない。
func TestManuscriptFileExchangeRemoved(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{ThemesDir: t.TempDir()}, nil)
	id := seedArticle(t, env.db, article.Article{Title: "山田の記事", ContentMarkdown: "本文", Status: article.StatusDraft, AuthorID: studentA.ID})
	for _, u := range []testUser{studentA, chief, admin} {
		c := env.loggedIn(u)
		expectStatus(t, c.get("/admin/manuscripts/export/"+id), http.StatusNotFound)
		expectStatus(t, c.get("/admin/manuscripts/button/"+id), http.StatusNotFound)
		for _, path := range []string{"/admin/manuscripts/preview", "/admin/manuscripts/accept"} {
			expectStatus(t, c.postFile(path, "a.sorus", []byte("PK\x03\x04")), http.StatusNotFound)
		}
		edit := c.get("/admin/articles/" + id + "/edit")
		expectStatus(t, edit, http.StatusOK)
		expectNotContainsAny(t, u.Username+" editor", edit.Body, manuscriptFileWords...)
		c.postJSON("/admin/articles/"+id+"/unlock", nil, nil)
	}
	if n := env.countRows(`SELECT COUNT(*) FROM articles`); n != 1 {
		t.Errorf("articles = %d, want 1", n)
	}

	// 公開サーバーに参加していなければ、「届いた原稿」は公開サーバーへの参加の案内だけを出す（ファイルの受け取り口は無い）。
	// ダッシュボードには公開サーバーの校閲待ち・公開待ちのパネルを出さない。
	for _, u := range []testUser{chief, admin} {
		c := env.loggedIn(u)
		inbox := c.get("/admin/manuscripts")
		expectStatus(t, inbox, http.StatusOK)
		expectContains(t, inbox.Body, `id="manuscript-join-guide"`, "招待コード")
		expectNotContainsAny(t, u.Username+" inbox", inbox.Body, append(manuscriptFileWords, `type="file"`, `id="manuscript-inbox-list"`)...)
		expectNotContainsAny(t, u.Username+" dashboard", c.get("/admin").Body,
			append(manuscriptFileWords, "data-remote-pending", `id="manuscript-inbox-link"`)...)
	}
	// 公開サーバーの設定を開ける管理者には、設定への入口を出す。
	expectContains(t, env.loggedIn(admin).get("/admin/manuscripts").Body, `href="/admin/settings/remote"`)

	// スクリプトは公開サーバーの原稿を受け取る処理だけを持つ。
	js := env.loggedIn(chief).get("/static/js/manuscript.js")
	expectStatus(t, js, http.StatusOK)
	expectContains(t, js.Body, "previewRemote", "/admin/remote/pending/")
	expectNotContainsAny(t, "manuscript.js", js.Body, append(manuscriptFileWords,
		"/admin/manuscripts/preview", "/admin/manuscripts/accept", "data-manuscript-file")...)
}

// 「届いた原稿」の画面は編集者（と管理者）だけが開ける。ナビの入口は公開サーバーに接続しているときだけ出す。
func TestManuscriptPermissions(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{ThemesDir: t.TempDir()}, nil)
	writer := env.loggedIn(studentA)
	expectStatus(t, writer.get("/admin/manuscripts"), http.StatusForbidden)
	const nav = `id="nav-manuscripts"`
	editors := []*client{env.loggedIn(chief), env.loggedIn(admin)}
	for _, c := range editors {
		home := c.get("/admin")
		expectStatus(t, home, http.StatusOK)
		expectNotContainsAny(t, "editor home without a public server", home.Body, nav, `data-manuscript-panel=`, "js/manuscript.js")
		inbox := c.get("/admin/manuscripts")
		expectStatus(t, inbox, http.StatusOK)
		expectContains(t, inbox.Body, `id="manuscript-join-guide"`)
		expectNotContains(t, inbox.Body, nav)
		expectStatus(t, c.get("/admin/manuscripts/panel"), http.StatusNotFound)
		// スクリプトは static/js/manuscript.js から配信し、Go の手作りの配信口は無い。
		expectStatus(t, c.get("/admin/manuscripts/manuscript.js"), http.StatusNotFound)
	}
	expectNotContainsAny(t, "writer home without a public server", writer.get("/admin").Body, nav, `data-manuscript-panel=`)

	remote := &remoteEnv{local: env, remote: newSyncEnv(t)}
	remote.configure("Remote editor", auth.RoleEditor)
	for _, c := range editors {
		home := c.get("/admin/articles")
		expectStatus(t, home, http.StatusOK)
		expectContains(t, home.Body, nav)
	}
	expectNotContains(t, writer.get("/admin/articles").Body, nav)
}

// 公開サーバーに参加していれば、「届いた原稿」は公開サーバーの校閲待ちを並べ、「この PC に受け取る」で中身と差分を
// 確かめてから取り込める（今までどおり）。ダッシュボードは校閲待ち・公開待ちのパネル1つだけを出し、そこに
// 「届いた原稿」への入口を置く（以前の「届いた原稿」の部分と「公開サーバーの校閲待ち記事」の重複を解消）。
func TestManuscriptInboxListsServerPending(t *testing.T) {
	t.Parallel()
	e := &remoteEnv{local: newTestEnvWith(t, Config{ThemesDir: t.TempDir()}, nil),
		remote: newSyncEnvWith(t, Config{ThemesDir: t.TempDir()}, nil)}
	e.configure("sato", auth.RoleEditor)
	serverID := e.remote.seedReview("サーバーに届いた原稿", "server-one")
	ed := e.local.loggedIn(chief)

	res := ed.get("/admin/manuscripts")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `id="manuscript-inbox-list"`, "サーバーに届いた原稿", `data-id="`+serverID+`"`,
		`data-remote-inbox-import="`+serverID+`"`, "data-remote-inbox-publish=", "/static/js/manuscript.js?v=", "/static/js/sorus_common.js?v=")
	if i, j := strings.Index(res.Body, "/static/js/sorus_common.js"), strings.Index(res.Body, "/static/js/manuscript.js"); i < 0 || i > j {
		t.Errorf("sorus_common.js must be loaded before manuscript.js")
	}
	expectNotContainsAny(t, "inbox with a public server", res.Body, append(manuscriptFileWords, `id="manuscript-join-guide"`)...)
	// 受け取りは、まず中身と差分を見せる（いきなり取り込まない）。
	expectContains(t, ed.get("/static/js/manuscript.js").Body, "/preview", "/import", "previewRemote", "sorus.diffTable(")
	dash := ed.get("/admin")
	expectStatus(t, dash, http.StatusOK)
	expectContains(t, dash.Body, "校閲待ち・公開待ち（公開サーバー", `<a href="/admin/manuscripts" id="manuscript-inbox-link"`, "届いた原稿を開く")
	expectNotContainsAny(t, "dashboard", dash.Body, append(manuscriptFileWords, `data-manuscript-panel=`, `id="manuscript-inbox-summary"`)...)
	if n := strings.Count(dash.Body, "data-remote-pending "); n != 1 {
		t.Errorf("dashboard has %d publish server review panels, want 1", n)
	}

	// 「この PC に受け取る」: 取り込まずに中身を見せ、受け取ると同じ ID の校閲待ちの記事になる。
	var preview manuscriptPreview
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+serverID+"/preview", nil, &preview), http.StatusOK)
	if preview.Title != "サーバーに届いた原稿" || preview.Existing != nil || !strings.Contains(preview.HTML, "サーバーに届いた原稿の本文") {
		t.Errorf("preview = %+v", preview)
	}
	if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, serverID); n != 0 {
		t.Fatal("preview created a local article")
	}
	var imported struct {
		Created bool   `json:"created"`
		EditURL string `json:"edit_url"`
	}
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+serverID+"/import", nil, &imported), http.StatusOK)
	if !imported.Created || imported.EditURL != "/admin/articles/"+serverID+"/edit" {
		t.Errorf("import = %+v", imported)
	}
	if a := e.local.mustGetArticle(serverID); a.Status != article.StatusReview || a.Title != "サーバーに届いた原稿" {
		t.Errorf("imported article = %+v", a)
	}
	row := itemHTML(t, ed.get("/admin/manuscripts").Body, serverID)
	expectContains(t, row, "この PC に取り込み済み（校閲待ち）", "data-received", ">受け取る<")
	expectContains(t, row, `href="`+imported.EditURL+`"`)
	before := e.local.mustGetArticle(serverID)
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+serverID+"/import", nil, &imported), http.StatusOK)
	if imported.Created || imported.EditURL != "/admin/articles/"+serverID+"/edit" || e.local.mustGetArticle(serverID).Version != before.Version {
		t.Fatalf("receive of identical review: %+v", imported)
	}

	// この PC の記事を変えていれば、差分を確かめて「上書きして受け取る」で受け取り直せる。
	if _, err := e.local.db.Exec(`UPDATE articles SET status = 'draft', content_markdown = 'この PC で直した本文' WHERE id = ?`, serverID); err != nil {
		t.Fatal(err)
	}
	expectContains(t, ed.get("/admin/manuscripts").Body, `data-remote-inbox-import="`+serverID+`"`, "この PC に取り込み済み（下書き）")
	preview = manuscriptPreview{}
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+serverID+"/preview", nil, &preview), http.StatusOK)
	if ex := preview.Existing; ex == nil || !ex.NeedConfirm || !ex.Changed ||
		fmt.Sprint(ex.Rows) != fmt.Sprint([]diffRow{{"change", "この PC で直した本文", "サーバーに届いた原稿の本文"}}) {
		t.Fatalf("preview existing = %+v", preview.Existing)
	}
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+serverID+"/import", nil, nil), http.StatusConflict)
	// 版を付けない上書きは、画面を開き直してもらうため 400。
	if res := ed.postJSON("/admin/remote/pending/"+serverID+"/import", url.Values{"overwrite": {"1"}}, nil); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("versionless overwrite = %d, want 400", res.StatusCode)
	}
	base := url.Values{"overwrite": {"1"},
		"base_updated_at":  {preview.ServerUpdatedAt.Format(time.RFC3339Nano)},
		"base_fingerprint": {preview.ServerFingerprint}}
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+serverID+"/import", base, nil), http.StatusOK)
	if a := e.local.mustGetArticle(serverID); a.ContentMarkdown != "サーバーに届いた原稿の本文" || a.Status != article.StatusReview {
		t.Errorf("after overwrite = %+v", a)
	}

	// この PC で公開中なら受け取れない。
	if _, err := e.local.db.Exec(`UPDATE articles SET status = 'published', published_at = CURRENT_TIMESTAMP WHERE id = ?`, serverID); err != nil {
		t.Fatal(err)
	}
	expectNotContains(t, ed.get("/admin/manuscripts").Body, `data-remote-inbox-import="`+serverID+`"`)

	// 公開サーバーに届かないときは、届かなかったことを伝える。
	e.remote.srv.Close()
	res = ed.get("/admin/manuscripts")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `id="manuscript-remote-error"`)
}

func TestManuscriptInboxOpensAndChecksOutReviewInEditor(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "sato", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	id := e.remote.seedReview("開いて確認する原稿", "open-review")
	path := "/admin/articles/" + id + "/edit"
	res := ed.get("/admin/manuscripts")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, itemHTML(t, res.Body, id), `href="`+path+`"`, "開いて確認する原稿")
	if err := e.remote.server.articles.SetCheckout(t.Context(), id, "別の利用者", "other-pc", time.Now()); err != nil {
		t.Fatal(err)
	}
	res = ed.get(path)
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `id="checkout-banner"`, "別PCで編集中", "引き継いで編集する", `data-read-only="true"`)
	expectNotContains(t, res.Body, `id="approve-form"`)
	if got, err := e.local.server.localArticle(id); got != nil || err != nil {
		t.Fatalf("checkout opened a writable local copy: %v, %v", got, err)
	}
	var received struct {
		EditURL string `json:"edit_url"`
	}
	takeover := ed.postJSON("/admin/remote/pending/"+id+"/import", url.Values{"force": {"1"}}, &received)
	expectStatus(t, takeover, http.StatusOK)
	if received.EditURL != path {
		t.Fatalf("takeover edit URL = %q", received.EditURL)
	}
	res = ed.get(received.EditURL)
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, "開いて確認する原稿の本文", `data-read-only="false"`)
	expectNotContains(t, res.Body, `id="checkout-banner"`)
	if got := e.remote.getArticle(id).CheckedOutClient; got != e.local.server.remoteClientID(t.Context()) {
		t.Fatalf("review checked out by %q", got)
	}
}

func TestLineDiff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		old, new string
		want     []diffRow
	}{
		{"", "", []diffRow{}},
		{"a\nb\n", "a\nb", []diffRow{{"same", "a", "a"}, {"same", "b", "b"}}},
		{"a\nb\nc", "a\nc", []diffRow{{"same", "a", "a"}, {"del", "b", ""}, {"same", "c", "c"}}},
		{"a\r\nc", "a\nb\nc", []diffRow{{"same", "a", "a"}, {"add", "", "b"}, {"same", "c", "c"}}},
		{"x\ny", "p\nq\nr", []diffRow{{"change", "x", "p"}, {"change", "y", "q"}, {"add", "", "r"}}},
	} {
		got := lineDiff(tc.old, tc.new)
		if fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("lineDiff(%q, %q) = %v, want %v", tc.old, tc.new, got, tc.want)
		}
	}
	// 差分の行は JSON で op・left・right として届く（manuscript.js が読む形）。
	b, _ := json.Marshal(diffRow{Op: "add", Right: "x"})
	if string(b) != `{"op":"add","left":"","right":"x"}` {
		t.Errorf("diffRow json = %s", b)
	}
}

func TestAdminTabUnderlines(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	adm := e.local.loggedIn(admin)
	inbox := adm.get("/admin/manuscripts")
	expectStatus(t, inbox, http.StatusOK)
	expectContains(t, inbox.Body, `id="manuscript-tabs"`, `class="admin-tabs col-start-1 row-start-1`, "overflow-x-auto",
		`class="col-start-1 row-start-1 border-b border-neutral-200" aria-hidden="true"`, "whitespace-nowrap border-b-2")
	structure := newTestEnv(t).loggedIn(admin).get("/admin/settings/structure")
	expectStatus(t, structure, http.StatusOK)
	expectContains(t, structure.Body, `class="admin-tabs mb-6 flex`, `id="tab-theme"`)
	appearanceTab := between(t, structure.Body, `id="tab-structure"`, "</a>")
	expectContains(t, appearanceTab, "-mb-px whitespace-nowrap border-b-2", `aria-current="page"`)
	css := adm.get("/static/css/admin.css").Body
	expectContains(t, css, `.admin-tabs [role="tab"] { border-radius: 0 !important; }`)
	expectNotContains(t, css, "\n"+`[role="tab"] { border-radius: 0 !important; }`)

	id := adm.createArticle("タブの確認", "")
	res := adm.get("/admin/articles/" + id + "/edit")
	expectStatus(t, res, http.StatusOK)
	doc, err := html.Parse(strings.NewReader(res.Body))
	if err != nil {
		t.Fatal(err)
	}
	tabScope := func(id string) (tabClasses string, underline bool) {
		t.Helper()
		for node := range doc.Descendants() {
			for _, attr := range node.Attr {
				if attr.Key != "id" || attr.Val != id {
					continue
				}
				for current := node; current != nil; current = current.Parent {
					for _, a := range current.Attr {
						if a.Key == "class" {
							if current == node {
								tabClasses = a.Val
							} else if strings.Contains(" "+a.Val+" ", " admin-tabs ") {
								underline = true
							}
						}
					}
				}
				return
			}
		}
		t.Fatalf("missing tab %s", id)
		return "", false
	}
	for _, id := range []string{"editor-tab-edit", "editor-tab-preview"} {
		if classes, underline := tabScope(id); underline || !strings.Contains(classes, "rounded-md") {
			t.Errorf("%s classes = %q, underline scope = %v", id, classes, underline)
		}
	}
	for _, id := range []string{"gallery-tab-pick", "gallery-tab-tag"} {
		if classes, underline := tabScope(id); !underline || strings.Contains(classes, "rounded-t-md") {
			t.Errorf("%s classes = %q, underline scope = %v", id, classes, underline)
		}
	}
}

func TestPullPublishedRemoteCreatesNewAndSetsLastEditedBy(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	past := time.Now().UTC().Add(-time.Hour)
	id := seedArticle(t, e.remote.db, article.Article{
		Title: "新規公開取得", Slug: "new-published-pull", ContentMarkdown: "公開内容",
		Status: article.StatusPublished, PublishedAt: &past, AuthorID: studentA.ID,
	})

	// ローカルに同じIDが無くても、公開サーバーから公開済み記事を新規取り込みできる。
	expectStatus(t, ed.postJSON("/admin/remote/published/"+id+"/import", nil, nil), http.StatusOK)
	got := e.local.mustGetArticle(id)
	if got.Title != "新規公開取得" || got.Status != article.StatusPublished || got.LastEditedBy != chief.ID || got.RemoteFingerprint == "" {
		t.Fatalf("locally created published article = %+v", got)
	}
}

func TestManuscriptInboxItemsExposeServerBaseAndHasMore(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	for i := 0; i < maxPendingArticles+1; i++ {
		seedArticle(t, e.remote.db, article.Article{
			Title: fmt.Sprintf("原稿%03d", i), Slug: fmt.Sprintf("ms-%03d", i),
			Status: article.StatusReview, AuthorID: studentA.ID,
		})
	}
	var pend struct {
		HasMore bool `json:"has_more"`
		Count   int  `json:"count"`
	}
	expectStatus(t, ed.getJSON("/admin/remote/pending", &pend), http.StatusOK)
	if !pend.HasMore || pend.Count != maxPendingArticles {
		t.Fatalf("GET /admin/remote/pending = %+v", pend)
	}
	queue, err := e.local.server.remoteInboxItems(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !queue.hasMore || len(queue.items) != maxPendingArticles || queue.items[0].ServerUpdatedAt.IsZero() || queue.items[0].ServerFingerprint == "" {
		t.Fatalf("remoteInboxItems = hasMore:%v len:%d first:%+v", queue.hasMore, len(queue.items), queue.items[0])
	}
}
