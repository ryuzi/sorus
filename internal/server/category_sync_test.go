package server

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/database"
)

// PC と公開サーバーをつないで、カテゴリの作成・変更・消去が公開サーバーへ届くことを確かめる。

const testPushPath = "/admin/remote/settings/push"

// categoryLine はカテゴリの内容を1行にする（DB の行と期待値を比べる）。
func categoryLine(slug, name, description, nameEn, descriptionEn string) string {
	return strings.Join([]string{slug, name, description, nameEn, descriptionEn}, " | ")
}

// categoryLines は db のカテゴリを、「未分類」の初めの内容を除いてスラッグの順に返す。
func categoryLines(t *testing.T, db *sqlx.DB) []string {
	t.Helper()
	var rows []managedCategory
	if err := db.Select(&rows, `SELECT id, name, slug, description, name_en, description_en FROM categories ORDER BY slug`); err != nil {
		t.Fatal(err)
	}
	lines := []string{}
	for _, c := range rows {
		if line := categoryLine(c.Slug, c.Name, c.Description, c.NameEn, c.DescriptionEn); line != "uncategorized | 未分類 |  | Uncategorized | " {
			lines = append(lines, line)
		}
	}
	return lines
}

func expectCategories(t *testing.T, db *sqlx.DB, want ...string) {
	t.Helper()
	if got := categoryLines(t, db); !slices.Equal(got, append([]string{}, want...)) {
		t.Fatalf("categories = %q, want %q", got, want)
	}
}

func categoryID(t *testing.T, db *sqlx.DB, slug string) int64 {
	t.Helper()
	var id int64
	if err := db.Get(&id, `SELECT id FROM categories WHERE slug = ?`, slug); err != nil {
		t.Fatalf("category %q: %v", slug, err)
	}
	return id
}

// categoryUID はスラッグ slug のカテゴリの、PC と公開サーバーで共通の ID を返す。
func categoryUID(t *testing.T, db *sqlx.DB, slug string) string {
	t.Helper()
	var uid string
	if err := db.Get(&uid, `SELECT uid FROM categories WHERE slug = ?`, slug); err != nil {
		t.Fatalf("uid of category %s: %v", slug, err)
	}
	return uid
}

// articleCategory は記事 id のカテゴリのスラッグ。
func articleCategory(t *testing.T, db *sqlx.DB, id string) string {
	t.Helper()
	var slug string
	if err := db.Get(&slug, `SELECT c.slug FROM articles a JOIN categories c ON c.id = a.category_id WHERE a.id = ?`, id); err != nil {
		t.Fatalf("category of article %q: %v", id, err)
	}
	return slug
}

func fullCategoryValues(name, slug, description, nameEn, descriptionEn string) url.Values {
	v := categoryValues(name, slug, description)
	v.Set("name_en", nameEn)
	v.Set("description_en", descriptionEn)
	return v
}

func createCategoryOnPC(t *testing.T, c *client, values url.Values) {
	t.Helper()
	expectRedirect(t, c.postForm(categorySettingsPath, values), categorySettingsPath+"?flash=category_created")
}

func editCategoryOnPC(t *testing.T, c *client, db *sqlx.DB, slug string, values url.Values) {
	t.Helper()
	expectRedirect(t, c.postForm(categorySettingsPath+"/"+strconv.FormatInt(categoryID(t, db, slug), 10)+"/edit", values),
		categorySettingsPath+"?flash=category_saved")
}

func deleteCategoryOnPC(t *testing.T, c *client, db *sqlx.DB, slug string) {
	t.Helper()
	expectRedirect(t, c.postForm(categorySettingsPath+"/"+strconv.FormatInt(categoryID(t, db, slug), 10)+"/delete", nil),
		categorySettingsPath+"?flash=category_deleted")
}

// savePCArticle は PC の編集画面から記事を保存する（id が空なら作る）。action が publish なら公開サーバーにも公開し、できたことを確かめる。
func savePCArticle(t *testing.T, e *remoteEnv, c *client, id, title, slug, category, action string) string {
	t.Helper()
	form := articleFormFor(title, slug, action)
	form.Set("category_id", strconv.FormatInt(categoryID(t, e.local.db, category), 10))
	path := "/admin/articles/new"
	if id != "" {
		path = "/admin/articles/" + id
	}
	res := c.postForm(path, form)
	loc := expectRedirect(t, res, "/admin/articles/")
	id = editPathPattern.FindStringSubmatch(loc)[1]
	if action == "publish" && !strings.Contains(loc, "flash=remote_published") {
		t.Fatalf("publish %s: location = %s", slug, loc)
	}
	return id
}

func pushToServer(t *testing.T, c *client) {
	t.Helper()
	res := c.postJSON(testPushPath, nil, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("settings push: status %d, body %.600s", res.StatusCode, res.Body)
	}
}

func expectDirty(t *testing.T, e *remoteEnv, want string) {
	t.Helper()
	if got := e.local.remoteDirtyList(); got != want {
		t.Fatalf("unreflected = %q, want %q", got, want)
	}
}

// expectInSync は記事 id が、この PC で送っていない変更が無く、公開サーバーの版と同じと分かっていることを確かめる。
func expectInSync(t *testing.T, e *remoteEnv, id string) {
	t.Helper()
	got := e.local.mustGetArticle(id)
	if err := e.local.server.checkSynced(t.Context(), got); err != nil {
		t.Errorf("article %s has unsent changes: %v", id, err)
	}
	if want := remoteFingerprint(t, e, id); got.RemoteFingerprint != want {
		t.Errorf("article %s: baseline %s, server %s", id, got.RemoteFingerprint, want)
	}
}

// newCategoryEnv は管理者の招待で公開サーバーにつないだ PC と、その管理者の画面を返す。
func newCategoryEnv(t *testing.T) (*remoteEnv, *client) {
	t.Helper()
	e := newRemoteEnv(t)
	e.configure("root", auth.RoleAdmin)
	return e, e.local.loggedIn(admin)
}

// 新しいカテゴリの記事を公開すると、カテゴリの内容（説明・英語名も）が記事と一緒に届き、同じカテゴリで出る。公開サーバーの内容が
// PC と同じになったカテゴリは、未反映に数えない。
func TestCategorySyncArrivesWithPublishedArticle(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	expectDirty(t, e, "")
	createCategoryOnPC(t, adm, fullCategoryValues("お知らせ", "news", "新着情報", "News", "What is new"))
	expectDirty(t, e, "category")

	id := savePCArticle(t, e, adm, "", "開設しました", "opened", "news", "publish")
	expectCategories(t, e.remote.db, categoryLine("news", "お知らせ", "新着情報", "News", "What is new"))
	if got := articleCategory(t, e.remote.db, id); got != "news" {
		t.Errorf("category of the published article = %q", got)
	}
	expectDirty(t, e, "")
	expectInSync(t, e, id)
	if body := e.remote.get("/categories/news").Body.String(); !strings.Contains(body, "開設しました") {
		t.Error("the category page of the public server does not list the article")
	}
}

// 書き手の提出と下書きでも新しいカテゴリが届く。公開サーバーにあるカテゴリの内容は、書き手の PC と違っても変えない。名前が
// 別のカテゴリに使われていれば「名前 (スラッグ)」で作る。反映できない書き手の PC では、公開サーバーにあるカテゴリと内容が違うものだけを
// 未反映に数える（この PC だけのカテゴリは記事と一緒に届く）。
func TestCategorySyncWriterSendKeepsServerCategories(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	seedCategory(t, e.remote.db, "ニュース", "news", "公開サーバーの説明")
	seedCategory(t, e.remote.db, "研究", "research", "")
	seedCategory(t, e.local.db, "お知らせ", "news", "PC の説明")
	seedCategory(t, e.local.db, "研究", "kenkyu", "PC だけのカテゴリ")
	seedCategory(t, e.local.db, "旅行", "travel", "旅の記録")
	w := e.local.loggedIn(studentA)

	ids := make(map[string]string)
	for _, category := range []string{"news", "kenkyu"} {
		id := savePCArticle(t, e, w, "", "提出 "+category, "submit-"+category, category, "draft")
		expectStatus(t, w.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil), http.StatusOK)
		ids[category] = id
	}
	id := seedArticle(t, e.local.db, article.Article{Title: "旅の下書き", Slug: "trip", ContentMarkdown: "本文",
		Status: article.StatusDraft, CategoryID: categoryID(t, e.local.db, "travel")})
	if res, err := e.local.server.SyncLocalDraftToRemote(t.Context(), id); err != nil || !res.Sent {
		t.Fatalf("draft sync = %+v, %v", res, err)
	}
	ids["travel"] = id
	expectCategories(t, e.remote.db, categoryLine("kenkyu", "研究 (kenkyu)", "PC だけのカテゴリ", "", ""),
		categoryLine("news", "ニュース", "公開サーバーの説明", "", ""), categoryLine("research", "研究", "", "", ""),
		categoryLine("travel", "旅行", "旅の記録", "", ""))
	for category, id := range ids {
		if got := articleCategory(t, e.remote.db, id); got != category {
			t.Errorf("category of %s = %q, want %q", id, got, category)
		}
		expectInSync(t, e, id)
	}
	// 名前の重なるカテゴリは、次の同期で PC でも同じ名前になる。
	syncPC(t, e)
	expectCategories(t, e.local.db, categoryLine("kenkyu", "研究 (kenkyu)", "PC だけのカテゴリ", "", ""),
		categoryLine("news", "お知らせ", "PC の説明", "", ""), categoryLine("research", "研究", "", "", ""), categoryLine("travel", "旅行", "旅の記録", "", ""))
	expectDirty(t, e, "category") // 公開サーバーと内容の違う news だけ。
	if _, err := e.local.db.Exec(`UPDATE categories SET name = 'ニュース', description = '公開サーバーの説明' WHERE slug = 'news'`); err != nil {
		t.Fatal(err)
	}
	expectDirty(t, e, "")
}

// 反映で、名前・説明・英語名・スラッグの変更が届き、記事が付いてくる。スラッグを変えても、反映の前後のどちらでも、記事は「変わった」に
// ならず、その後に記事を編集して送っても食い違いにならない。反映の前に送った編集途中の記事も同じ。
func TestCategorySyncChangesReachServer(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	createCategoryOnPC(t, adm, categoryValues("お知らせ", "news", "新着情報"))
	live := savePCArticle(t, e, adm, "", "公開中の記事", "live", "news", "publish")
	edited := savePCArticle(t, e, adm, "", "あとで直す記事", "edited", "news", "publish")
	seedCategory(t, e.remote.db, "ほかの PC のカテゴリ", "other-pc", "")
	before := e.remote.getArticle(live)

	editCategoryOnPC(t, adm, e.local.db, "news", fullCategoryValues("ニュース", "topics", "話題", "Topics", "Our topics"))
	expectDirty(t, e, "category")
	expectInSync(t, e, live)
	// 反映の前に公開した記事は、まだ前のスラッグのカテゴリに入り、同じ名前のカテゴリを増やさない。
	early := savePCArticle(t, e, adm, "", "反映の前に公開", "early", "topics", "publish")
	if got := articleCategory(t, e.remote.db, early); got != "news" {
		t.Errorf("article published before the push is in %q", got)
	}
	expectDirty(t, e, "category")
	if _, err := e.local.db.Exec(`UPDATE articles SET content_markdown = '送っていない編集', version = version + 1 WHERE id = ?`, edited); err != nil {
		t.Fatal(err)
	}

	pushToServer(t, adm)
	expectDirty(t, e, "")
	expectCategories(t, e.remote.db, categoryLine("other-pc", "ほかの PC のカテゴリ", "", "", ""),
		categoryLine("topics", "ニュース", "話題", "Topics", "Our topics"))
	for _, id := range []string{live, early} {
		if got := articleCategory(t, e.remote.db, id); got != "topics" {
			t.Errorf("article %s is in %q after the push", id, got)
		}
		expectInSync(t, e, id)
	}
	if after := e.remote.getArticle(live); !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("the category change moved updated_at from %v to %v", before.UpdatedAt, after.UpdatedAt)
	}
	savePCArticle(t, e, adm, live, "公開中の記事を直した", "live", "topics", "publish")
	savePCArticle(t, e, adm, edited, "あとで直した記事", "edited", "topics", "publish")
	expectDirty(t, e, "")
	pushToServer(t, adm) // もう一度押しても変わらない。
	expectCategories(t, e.remote.db, categoryLine("other-pc", "ほかの PC のカテゴリ", "", "", ""),
		categoryLine("topics", "ニュース", "話題", "Topics", "Our topics"))
}

// 消去は反映で届き、公開サーバーの記事を未分類へ移す。その後に記事を編集して送っても食い違いにならず、消したカテゴリも復活しない。
// ほかの PC のカテゴリは消えない。公開サーバーに一度も無かったカテゴリの消去は、未反映に数えない。
func TestCategorySyncDeleteReachesServer(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	createCategoryOnPC(t, adm, categoryValues("お知らせ", "news", ""))
	id := savePCArticle(t, e, adm, "", "お知らせの記事", "notice", "news", "publish")
	seedCategory(t, e.remote.db, "ほかの PC のカテゴリ", "other-pc", "")
	other := seedArticle(t, e.remote.db, article.Article{Title: "ほかの PC の記事", Slug: "other", Status: article.StatusPublished,
		CategoryID: categoryID(t, e.remote.db, "other-pc"), PublishedAt: ago(time.Hour)})

	createCategoryOnPC(t, adm, categoryValues("作ってすぐ消す", "unused", ""))
	deleteCategoryOnPC(t, adm, e.local.db, "unused")
	expectDirty(t, e, "")

	deleteCategoryOnPC(t, adm, e.local.db, "news")
	expectDirty(t, e, "category")
	pushToServer(t, adm)
	expectDirty(t, e, "")
	expectCategories(t, e.remote.db, categoryLine("other-pc", "ほかの PC のカテゴリ", "", "", ""))
	if got := articleCategory(t, e.remote.db, id); got != "uncategorized" {
		t.Errorf("article of the deleted category is in %q", got)
	}
	if got := articleCategory(t, e.remote.db, other); got != "other-pc" {
		t.Errorf("article of another PC is in %q", got)
	}
	expectInSync(t, e, id)
	savePCArticle(t, e, adm, id, "お知らせの記事を直した", "notice", "uncategorized", "publish")
	pushToServer(t, adm)
	expectCategories(t, e.remote.db, categoryLine("other-pc", "ほかの PC のカテゴリ", "", "", ""))

	// 消して同じスラッグで作り直したカテゴリは、記事が付いてこない新しいカテゴリとして届く。
	createCategoryOnPC(t, adm, categoryValues("催し", "events", ""))
	id = savePCArticle(t, e, adm, "", "催しの記事", "event", "events", "publish")
	deleteCategoryOnPC(t, adm, e.local.db, "events")
	createCategoryOnPC(t, adm, categoryValues("行事", "events", "作り直し"))
	pushToServer(t, adm)
	expectDirty(t, e, "")
	expectCategories(t, e.remote.db, categoryLine("events", "行事", "作り直し", "", ""),
		categoryLine("other-pc", "ほかの PC のカテゴリ", "", "", ""))
	if got := articleCategory(t, e.remote.db, id); got != "uncategorized" {
		t.Errorf("article of the re-created category is in %q", got)
	}
	expectInSync(t, e, id)
}

// 送れずに記録した操作（ゴミ箱への移動）は、カテゴリのスラッグを変えて反映した後も、ほかの人の変更との食い違いにならずに送り直せる。
func TestCategorySyncKeepsPendingArticleActions(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	createCategoryOnPC(t, adm, categoryValues("お知らせ", "news", ""))
	id := savePCArticle(t, e, adm, "", "ゴミ箱へ移す記事", "to-trash", "news", "publish")
	s := e.local.server
	destination, ok := s.remoteDestination(s.loadRemoteConfig())
	if !ok {
		t.Fatal("not connected")
	}
	item := remoteTrashItem(e.local.mustGetArticle(id), false)
	if _, err := e.local.db.Exec(`UPDATE articles SET status = ? WHERE id = ?`, article.StatusDeleted, id); err != nil {
		t.Fatal(err)
	}
	s.recordRemoteArticleResult(destination, item, &remoteError{Code: remoteCodeUnreachable})

	editCategoryOnPC(t, adm, e.local.db, "news", categoryValues("お知らせ", "info", ""))
	pushToServer(t, adm)
	if items := s.remoteDirtyArticles(); len(items) != 0 {
		t.Errorf("pending actions after the push = %+v", items)
	}
	if got := e.remote.getArticle(id).Status; got != article.StatusDeleted {
		t.Errorf("status on the public server = %q", got)
	}
}

// 名前だけ・スラッグだけを2つのカテゴリで入れ替えても、一意制約で失敗しない。記事はそれぞれのカテゴリに付いてくる。
func TestCategorySyncSwapsNamesAndSlugs(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	createCategoryOnPC(t, adm, categoryValues("赤", "red", "1つ目"))
	createCategoryOnPC(t, adm, categoryValues("青", "blue", "2つ目"))
	first := savePCArticle(t, e, adm, "", "1つ目の記事", "first", "red", "publish")
	second := savePCArticle(t, e, adm, "", "2つ目の記事", "second", "blue", "publish")
	expectDirty(t, e, "")

	editCategoryOnPC(t, adm, e.local.db, "red", categoryValues("途中", "red", "1つ目"))
	editCategoryOnPC(t, adm, e.local.db, "blue", categoryValues("赤", "blue", "2つ目"))
	editCategoryOnPC(t, adm, e.local.db, "red", categoryValues("青", "red", "1つ目"))
	pushToServer(t, adm)
	expectDirty(t, e, "")
	expectCategories(t, e.remote.db, categoryLine("blue", "赤", "2つ目", "", ""), categoryLine("red", "青", "1つ目", "", ""))

	swapSlugs := func() {
		editCategoryOnPC(t, adm, e.local.db, "red", categoryValues("青", "tmp", "1つ目"))
		editCategoryOnPC(t, adm, e.local.db, "blue", categoryValues("赤", "red", "2つ目"))
		editCategoryOnPC(t, adm, e.local.db, "tmp", categoryValues("青", "blue", "1つ目"))
	}
	swapSlugs()
	pushToServer(t, adm)
	expectDirty(t, e, "")
	expectCategories(t, e.remote.db, categoryLine("blue", "青", "1つ目", "", ""), categoryLine("red", "赤", "2つ目", "", ""))
	if a, b := articleCategory(t, e.remote.db, first), articleCategory(t, e.remote.db, second); a != "blue" || b != "red" {
		t.Errorf("articles are in %q and %q, want blue and red", a, b)
	}
	expectInSync(t, e, first)
	expectInSync(t, e, second)
}

// 反映の応答だけが届かなかったときは、もう一度押せば同じ結果になる（入れ替えが元に戻らず、記事も食い違いにならない）。
func TestCategorySyncRetryAfterLostResponse(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	hook := new(func())
	lost := false
	categorySyncProxy(t, e, func() {
		if *hook != nil {
			(*hook)()
		}
	}, &lost)
	for _, c := range [][2]string{{"赤", "red"}, {"青", "blue"}, {"緑", "green"}} {
		createCategoryOnPC(t, adm, categoryValues(c[0], c[1], ""))
	}
	ids := make(map[string]string)
	for _, slug := range []string{"red", "blue", "green"} {
		ids[slug] = savePCArticle(t, e, adm, "", "記事 "+slug, "article-"+slug, slug, "publish")
	}
	editCategoryOnPC(t, adm, e.local.db, "red", categoryValues("赤", "tmp", ""))
	editCategoryOnPC(t, adm, e.local.db, "blue", categoryValues("青", "red", ""))
	editCategoryOnPC(t, adm, e.local.db, "tmp", categoryValues("赤", "blue", ""))
	deleteCategoryOnPC(t, adm, e.local.db, "green")

	lost = true
	expectStatus(t, adm.postJSON(testPushPath, nil, nil), http.StatusBadGateway)
	expectDirty(t, e, "category")
	lost = false
	pushToServer(t, adm)
	expectDirty(t, e, "")
	expectCategories(t, e.remote.db, categoryLine("blue", "赤", "", "", ""), categoryLine("red", "青", "", "", ""))
	for slug, want := range map[string]string{"red": "blue", "blue": "red", "green": "uncategorized"} {
		if got := articleCategory(t, e.remote.db, ids[slug]); got != want {
			t.Errorf("article of %s is in %q, want %q", slug, got, want)
		}
		expectInSync(t, e, ids[slug])
	}
}

// categorySyncProxy は PC と公開サーバーの間に入り、設定の反映（sync_settings）の要求を公開サーバーに渡す前に during を呼ぶ。
// lost が true の間は、公開サーバーが処理した後の応答を 502 にする。
func categorySyncProxy(t *testing.T, e *remoteEnv, during func(), lost *bool) {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if !bytes.Contains(body, []byte(`"action":"`+SyncActionSyncSettings+`"`)) {
			e.remote.server.Handler().ServeHTTP(w, r)
			return
		}
		during()
		if *lost {
			e.remote.server.Handler().ServeHTTP(httptest.NewRecorder(), r)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		e.remote.server.Handler().ServeHTTP(w, r)
	}))
	onCleanup(t, proxy.Close)
	cfg := e.local.server.loadRemoteConfig()
	cfg.URL = proxy.URL
	if err := e.local.server.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
}

// 反映の途中で保存・追加・消去したカテゴリは、反映が終わっても未反映のまま残り、次の反映で届く。
func TestCategorySyncKeepsChangesMadeDuringPush(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	var during func()
	lost := false
	categorySyncProxy(t, e, func() {
		if during != nil {
			during()
		}
	}, &lost)
	for _, c := range [][2]string{{"変える", "edit-me"}, {"消す", "delete-me"}} {
		createCategoryOnPC(t, adm, categoryValues(c[0], c[1], ""))
	}
	during = func() {
		if _, err := e.local.db.Exec(`UPDATE categories SET name = '反映の途中で変えた' WHERE slug = 'edit-me'`); err != nil {
			t.Error(err)
		}
		if _, err := e.local.db.Exec(`DELETE FROM categories WHERE slug = 'delete-me'`); err != nil {
			t.Error(err)
		}
		if _, err := e.local.db.Exec(`INSERT INTO categories (name, slug) VALUES ('途中で足した', 'added')`); err != nil {
			t.Error(err)
		}
	}
	pushToServer(t, adm)
	during = nil
	expectDirty(t, e, "category")
	expectCategories(t, e.remote.db, categoryLine("delete-me", "消す", "", "", ""), categoryLine("edit-me", "変える", "", "", ""))
	pushToServer(t, adm)
	expectDirty(t, e, "")
	expectCategories(t, e.remote.db, categoryLine("added", "途中で足した", "", "", ""), categoryLine("edit-me", "反映の途中で変えた", "", "", ""))
}

// 既存の公開サーバーに参加した PC は、記事に使われていないカテゴリも英語名・説明とともに取り込み、同じスラッグは公開サーバーの値に
// 合わせる。取り込んだだけのカテゴリは未反映に数えない。
func TestCategorySyncJoinImportsCategories(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t)
	for _, q := range []string{
		`INSERT INTO categories (name, slug, description, name_en, description_en) VALUES ('お知らせ', 'news', '新着情報', 'News', 'What is new')`,
		`UPDATE categories SET name = 'その他', name_en = 'Other' WHERE slug = 'uncategorized'`,
	} {
		if _, err := e.remote.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	e.configure("root", auth.RoleAdmin)
	if err := e.local.server.FetchSettingsFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	expectCategories(t, e.local.db, categoryLine("news", "お知らせ", "新着情報", "News", "What is new"),
		categoryLine("uncategorized", "その他", "", "Other", ""))
	expectDirty(t, e, "")

	// 反映していない変更があるカテゴリは、取り込みで上書きしない。
	adm := e.local.loggedIn(admin)
	editCategoryOnPC(t, adm, e.local.db, "news", fullCategoryValues("ニュース", "news", "新着情報", "News", "What is new"))
	if err := e.local.server.FetchSettingsFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	expectCategories(t, e.local.db, categoryLine("news", "ニュース", "新着情報", "News", "What is new"),
		categoryLine("uncategorized", "その他", "", "Other", ""))
	expectDirty(t, e, "category")
}

// 公開済みの記事を写した PC にも、カテゴリの説明と英語名が届く。
func TestCategorySyncMirrorsCategoryContent(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	if _, err := e.remote.db.Exec(`INSERT INTO categories (name, slug, description, name_en, description_en)
		VALUES ('お知らせ', 'news', '新着情報', 'News', 'What is new')`); err != nil {
		t.Fatal(err)
	}
	id := seedArticle(t, e.remote.db, article.Article{Title: "公開中", Slug: "live", Status: article.StatusPublished,
		CategoryID: categoryID(t, e.remote.db, "news"), PublishedAt: ago(time.Hour)})
	if res, err := e.local.server.SyncPublishedFromRemote(t.Context(), authUser(studentA)); err != nil || !slices.Equal(res.Received, []string{id}) {
		t.Fatalf("published sync = %+v, %v", res, err)
	}
	expectCategories(t, e.local.db, categoryLine("news", "お知らせ", "新着情報", "News", "What is new"))
	if got := articleCategory(t, e.local.db, id); got != "news" {
		t.Errorf("category of the mirrored article = %q", got)
	}
	expectInSync(t, e, id)
	expectDirty(t, e, "")
}

// PC で消した・スラッグを変えたカテゴリの記事を反映の前に受け取っても、カテゴリは増えず、受け取りも失敗しない。
func TestCategorySyncReceiveKeepsPendingChanges(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	for _, c := range [][2]string{{"改名する", "rename-me"}, {"消す", "delete-me"}} {
		createCategoryOnPC(t, adm, categoryValues(c[0], c[1], ""))
	}
	pushToServer(t, adm)
	ids := make(map[string]string)
	for _, slug := range []string{"rename-me", "delete-me"} {
		ids[slug] = seedArticle(t, e.remote.db, article.Article{Title: "公開サーバーの記事 " + slug, Slug: "remote-" + slug,
			Status: article.StatusPublished, CategoryID: categoryID(t, e.remote.db, slug), PublishedAt: ago(time.Hour)})
	}
	editCategoryOnPC(t, adm, e.local.db, "rename-me", categoryValues("改名した", "renamed", ""))
	deleteCategoryOnPC(t, adm, e.local.db, "delete-me")

	res, err := e.local.server.SyncPublishedFromRemote(t.Context(), authUser(admin))
	if err != nil || len(res.Received) != 2 || len(res.Failed) != 0 {
		t.Fatalf("published sync = %+v, %v", res, err)
	}
	expectCategories(t, e.local.db, categoryLine("renamed", "改名した", "", "", ""))
	if a, b := articleCategory(t, e.local.db, ids["rename-me"]), articleCategory(t, e.local.db, ids["delete-me"]); a != "renamed" || b != "uncategorized" {
		t.Errorf("received articles are in %q and %q", a, b)
	}
	pushToServer(t, adm)
	expectCategories(t, e.remote.db, categoryLine("renamed", "改名した", "", "", ""))
	for _, id := range ids {
		expectInSync(t, e, id)
	}
}

// スラッグを変えたら、サイト構成のそのカテゴリへのリンク（メニュー・フッター・トップのボタン。英語ページの URL も）と記事一覧の
// 表示する記事を新しいスラッグに直し、サイト構成も未反映にする。反映すると公開サーバーでも同じになる。
func TestCategorySyncSlugChangeFixesSiteStructure(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	createCategoryOnPC(t, adm, categoryValues("お知らせ", "news", ""))
	createCategoryOnPC(t, adm, categoryValues("別のお知らせ", "news-2", ""))
	structure := func(slug string) SiteStructure {
		return SiteStructure{
			Menu: []MenuItem{{Type: MenuItemCategory, Target: slug}, {Type: MenuItemCategory, Target: "news-2"},
				{Type: MenuItemGroup, Label: "まとめ", Children: []MenuItem{{Type: MenuItemCategory, Target: slug}, {Type: MenuItemURL, Label: "英語", Target: "/en/categories/" + slug}}}},
			FooterMenu: []MenuItem{{Type: MenuItemURL, Label: "一覧", Target: "/categories/" + slug + "/page/2?from=footer#list"},
				{Type: MenuItemURL, Label: "ほか", Target: "https://www.example.com/categories/news"}},
			FrontSections: []FrontSection{{Type: FrontSectionHero, LinkURL: "/categories/" + slug, LinkLabel: "見る", SecondaryURL: "/categories/news-2", SecondaryLabel: "ほか"},
				{Type: FrontSectionArticleList, ArticleTag: slug}},
		}
	}
	if err := e.local.server.saveSiteStructure(t.Context(), structure("news")); err != nil {
		t.Fatal(err)
	}
	pushToServer(t, adm)
	expectDirty(t, e, "")

	editCategoryOnPC(t, adm, e.local.db, "news-2", categoryValues("別の話", "news-2", ""))
	expectDirty(t, e, "category") // 名前だけの変更ではサイト構成は変わらない。
	editCategoryOnPC(t, adm, e.local.db, "news", categoryValues("お知らせ", "topics", ""))
	expectDirty(t, e, "category,structure")
	want := structure("topics")
	expectStructure := func(where string, s *Server) {
		t.Helper()
		if got, want := mustJSON(t, s.loadSiteStructure(t.Context())), mustJSON(t, want); got != want {
			t.Errorf("%s: structure = %s\nwant %s", where, got, want)
		}
	}
	expectStructure("PC", e.local.server)
	pushToServer(t, adm)
	expectDirty(t, e, "")
	expectStructure("public server", e.remote.server)

	// サイト構成を送らない変更でも、公開サーバーは自分の構成を同じ決まりで直す。
	rec := e.remote.call(e.remote.token("root", auth.RoleAdmin), map[string]any{"action": SyncActionSyncSettings, "settings": map[string]any{
		"category_changes": []map[string]any{{"id": categoryUID(t, e.remote.db, "topics"), "slug": "headlines", "name": "お知らせ",
			"base": map[string]any{"slug": "topics", "name": "お知らせ"}}}}})
	expectSyncStatus(t, rec, http.StatusOK)
	want = structure("headlines")
	expectStructure("public server after a category-only change", e.remote.server)
}

// 初めからある未分類は、変えていなければ未反映に数えない。変えれば（スラッグも）反映で届く。未分類は公開サーバーでも消せない。
func TestCategorySyncDefaultCategory(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	id := savePCArticle(t, e, adm, "", "未分類の記事", "plain", "uncategorized", "publish")
	expectDirty(t, e, "")
	editCategoryOnPC(t, adm, e.local.db, "uncategorized", fullCategoryValues("その他", "misc", "", "Other", ""))
	expectDirty(t, e, "category")
	pushToServer(t, adm)
	expectDirty(t, e, "")
	expectCategories(t, e.remote.db, categoryLine("misc", "その他", "", "Other", ""))
	expectInSync(t, e, id)

	expectSyncStatus(t, e.remote.call(e.remote.token("root", auth.RoleAdmin), map[string]any{"action": SyncActionSyncSettings,
		"settings": map[string]any{"category_changes": []map[string]any{{"id": categoryUID(t, e.remote.db, "misc"), "deleted": true}}}}), http.StatusOK)
	expectCategories(t, e.remote.db, categoryLine("misc", "その他", "", "Other", ""))
	if got := articleCategory(t, e.remote.db, id); got != "misc" {
		t.Errorf("article of the default category is in %q", got)
	}
}

// 編集者の招待ではカテゴリを反映できない。公開サーバーも編集者のトークンの変更を断る。
func TestCategorySyncNeedsAdmin(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t)
	seedCategory(t, e.remote.db, "お知らせ", "news", "")
	e.configure("sato", auth.RoleEditor)
	expectStatus(t, e.local.loggedIn(admin).postJSON(testPushPath, nil, nil), http.StatusForbidden)
	for _, role := range []auth.Role{auth.RoleEditor, auth.RoleWriter} {
		expectSyncStatus(t, e.remote.call(e.remote.token("sato", role), map[string]any{"action": SyncActionSyncSettings,
			"settings": map[string]any{"category_changes": []map[string]any{{"id": categoryUID(t, e.remote.db, "news"), "deleted": true}}}}), http.StatusForbidden)
	}
	expectCategories(t, e.remote.db, categoryLine("news", "お知らせ", "", "", ""))
}

// 公開サーバーで使えない変更が1つでもあれば、設定もカテゴリも何も変えず、どのカテゴリの何が悪いかを利用者の言葉で伝える。
func TestCategorySyncInvalidChangeIsExplained(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	createCategoryOnPC(t, adm, categoryValues("お知らせ", "news", ""))
	seedCategory(t, e.local.db, "研究", "Kenkyu Dayori", "") // 管理画面では付けられないスラッグ。
	form := generalSettingsForm()
	form.Set("site_name", "届かないサイト名")
	expectRedirect(t, adm.postForm("/admin/settings/general", form), "/admin/settings/general?flash=settings_saved")
	res := adm.postJSON(testPushPath, nil, nil)
	expectStatus(t, res, http.StatusBadGateway)
	message := jsonMessage(t, res)
	for _, want := range []string{"研究", "スラッグ", "公開サーバー"} {
		if !strings.Contains(message, want) {
			t.Errorf("message %q does not explain the category (%q)", message, want)
		}
	}
	expectDirty(t, e, "general,category")
	expectCategories(t, e.remote.db)
	var siteName string
	if err := e.remote.db.Get(&siteName, `SELECT COALESCE((SELECT value FROM settings WHERE key = 'site_name'), '')`); err != nil || siteName == "届かないサイト名" {
		t.Errorf("site name of the public server = %q (%v) after a rejected push", siteName, err)
	}

	// 直せば届く。
	editCategoryOnPC(t, adm, e.local.db, "Kenkyu Dayori", categoryValues("研究だより", "kenkyu", ""))
	pushToServer(t, adm)
	expectDirty(t, e, "")
	expectCategories(t, e.remote.db, categoryLine("kenkyu", "研究だより", "", "", ""), categoryLine("news", "お知らせ", "", "", ""))
}

// 名前や新しいスラッグを、この PC がまだ知らない公開サーバーのカテゴリが使っていれば、そのカテゴリを変えずに届いた方を変え、この PC でも
// 同じ名前・スラッグにする。記事は混ざらない。
func TestCategorySyncPushYieldsToServerCategories(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	createCategoryOnPC(t, adm, categoryValues("お知らせ", "news", ""))
	id := savePCArticle(t, e, adm, "", "PC の記事", "from-pc", "news", "publish")
	seedCategory(t, e.remote.db, "話題", "topics", "")
	seedCategory(t, e.remote.db, "研究", "research", "")
	other := seedArticle(t, e.remote.db, article.Article{Title: "先に届いた記事", Slug: "arrived", Status: article.StatusPublished,
		CategoryID: categoryID(t, e.remote.db, "topics"), PublishedAt: ago(time.Hour)})
	editCategoryOnPC(t, adm, e.local.db, "news", categoryValues("お知らせ", "topics", ""))
	createCategoryOnPC(t, adm, categoryValues("研究", "kenkyu", ""))
	pushToServer(t, adm)
	expectDirty(t, e, "")
	for _, db := range []*sqlx.DB{e.remote.db, e.local.db} {
		expectCategories(t, db, categoryLine("kenkyu", "研究 (kenkyu)", "", "", ""), categoryLine("research", "研究", "", "", ""),
			categoryLine("topics", "話題", "", "", ""), categoryLine("topics-2", "お知らせ", "", "", ""))
	}
	if a, b := articleCategory(t, e.remote.db, id), articleCategory(t, e.remote.db, other); a != "topics-2" || b != "topics" {
		t.Errorf("articles are in %q and %q", a, b)
	}
	expectInSync(t, e, id)
}

// 前から使っているサイトでこの版に上げた PC は、公開サーバーに届いていないカテゴリを次の反映で届ける。接続先を変えたら記録を
// 初めに戻し、新しい公開サーバーへ届け直す。前の接続先で消したカテゴリの消去は、新しい接続先へ送らない。
func TestCategorySyncUpgradeAndNewDestination(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	seedCategory(t, e.local.db, "お知らせ", "news", "新着情報")
	seedCategory(t, e.remote.db, "お知らせ", "news", "")
	seedCategory(t, e.local.db, "届いていない", "not-sent", "")
	expectDirty(t, e, "category")
	pushToServer(t, adm)
	expectDirty(t, e, "")
	expectCategories(t, e.remote.db, categoryLine("news", "お知らせ", "新着情報", "", ""), categoryLine("not-sent", "届いていない", "", "", ""))
	deleteCategoryOnPC(t, adm, e.local.db, "not-sent")

	next := newSyncEnv(t)
	seedCategory(t, next.db, "残す", "not-sent", "")
	if err := e.local.server.saveRemoteConfig(remoteConfig{URL: next.srv.URL, SyncPath: next.server.cfg.SyncAPIPath, Token: next.token("root", auth.RoleAdmin)}); err != nil {
		t.Fatal(err)
	}
	expectDirty(t, e, "category")
	pushToServer(t, adm)
	expectDirty(t, e, "")
	expectCategories(t, next.db, categoryLine("news", "お知らせ", "新着情報", "", ""), categoryLine("not-sent", "残す", "", "", ""))

	// 接続をやめたら未反映は無い。
	if err := e.local.server.saveRemoteConfig(remoteConfig{}); err != nil {
		t.Fatal(err)
	}
	expectDirty(t, e, "")
}

// v24 に上げた PC の記録（移行の SQL）と、接続したときの記録（resetRemoteCategories）は同じ。
func TestCategorySyncMigrationMatchesReset(t *testing.T) {
	t.Parallel()
	e, _ := newCategoryEnv(t)
	dump := func(db *sqlx.DB) string {
		rows, err := loadRemoteCategories(t.Context(), db)
		if err != nil {
			t.Fatal(err)
		}
		return mustJSON(t, rows)
	}
	db, err := database.Connect(t.TempDir() + "/v23.db")
	if err != nil {
		t.Fatal(err)
	}
	onCleanup(t, func() { db.Close() })
	if err := database.MigrateTo(db, 23); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`INSERT INTO categories (name, slug, name_en) VALUES ('未分類', 'uncategorized', 'Uncategorized')`,
		`INSERT INTO settings (key, value) VALUES ('remote_server_url', 'https://pub.example.jp')`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := database.Migrate(db); err != nil {
		t.Fatal(err)
	}
	if got, want := dump(db), dump(e.local.db); got != want {
		t.Errorf("records after the migration = %s, after connecting = %s", got, want)
	}
}

// 使えない変更が1つでも混ざった反映では、一緒に届いた有効な消去・変更も行わない。カテゴリも、記事の所属も、消した ID の記録も
// 変わらない。
func TestCategorySyncInvalidChangeAppliesNothing(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	createCategoryOnPC(t, adm, categoryValues("お知らせ", "news", ""))
	createCategoryOnPC(t, adm, categoryValues("研究", "research", ""))
	id := savePCArticle(t, e, adm, "", "お知らせの記事", "in-news", "news", "publish")
	pushToServer(t, adm)
	before := categoryLines(t, e.remote.db)
	print := remoteFingerprint(t, e, id)

	deleteCategoryOnPC(t, adm, e.local.db, "news")
	editCategoryOnPC(t, adm, e.local.db, "research", categoryValues("研究だより", "lab", ""))
	seedCategory(t, e.local.db, "使えないカテゴリ", "Bad Slug", "") // 管理画面では付けられないスラッグ。
	if res := adm.postJSON(testPushPath, nil, nil); res.StatusCode == 200 {
		t.Fatalf("push with an invalid category succeeded: %.300s", res.Body)
	}
	expectCategories(t, e.remote.db, before...)
	expectArticleCategory(t, e.remote.testEnv, "public server", id, "news")
	if got := remoteFingerprint(t, e, id); got != print {
		t.Error("the article on the public server changed after a rejected push")
	}
	if n := e.remote.countRows(`SELECT COUNT(*) FROM deleted_categories`); n != 0 {
		t.Errorf("deleted_categories has %d rows after a rejected push", n)
	}
	expectDirty(t, e, "category")
	editCategoryOnPC(t, adm, e.local.db, "Bad Slug", categoryValues("使えるカテゴリ", "good", ""))
	pushToServer(t, adm)
	expectDirty(t, e, "")
	expectCategories(t, e.remote.db, categoryLine("good", "使えるカテゴリ", "", "", ""), categoryLine("lab", "研究だより", "", "", ""))
	expectInSync(t, e, id)
}
