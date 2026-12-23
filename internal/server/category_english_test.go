package server

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
	"sorus/internal/social"
)

// setCategoryEnglish はカテゴリ slug の英語の名前と説明を入れる。
func setCategoryEnglish(t *testing.T, db *sqlx.DB, slug, name, desc string) {
	t.Helper()
	if _, err := db.Exec(`UPDATE categories SET name_en = ?, description_en = ? WHERE slug = ?`, name, desc, slug); err != nil {
		t.Fatalf("set english category: %v", err)
	}
}

// 英語の公開ページと英語の出力は、カテゴリの英語の名前と説明を出し、日本語の値を残さない。英語の値が空のカテゴリは
// 日本語の値のまま出す。日本語のページと出力は変わらない。
func TestEnglishOutputsUseEnglishCategory(t *testing.T) {
	t.Parallel()
	// 「研究室便り」「研究室の近況。」は英語の値があるので、英語の出力のどこにも出てはならない。
	const jaName, jaDesc, enName, enDesc = "研究室便り", "研究室の近況。", "Lab News", "News from the lab."
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL, SiteName: "テスト研究室", SiteDescription: "研究室のサイト"}, func(db *sqlx.DB) {
		seedCategory(t, db, "未分類", "uncategorized", "")
		lab := seedCategory(t, db, jaName, "news", jaDesc)
		setCategoryEnglish(t, db, "news", enName, enDesc)
		events := seedCategory(t, db, "行事", "events", "行事の案内。")
		for _, a := range []article.Article{
			{Title: "Spring report", Slug: "spring", Lang: "en", CategoryID: lab},
			{Title: "Summer report", Slug: "summer", Lang: "en", CategoryID: events},
			{Title: "春の報告", Slug: "haru", Lang: "ja", CategoryID: lab},
		} {
			a.ContentMarkdown, a.Status, a.PublishedAt = "report body", article.StatusPublished, ago(time.Hour)
			seedArticle(t, db, a)
		}
		enableMultilingual(t, db)
	})
	c := env.newClient()

	// check は英語の出力 body に want がすべてあり、英語の値があるカテゴリの日本語の値が無いことを確かめる。
	check := func(t *testing.T, label, body string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Errorf("%s: missing %q", label, w)
			}
		}
		for _, ng := range []string{jaName, jaDesc} {
			if strings.Contains(body, ng) {
				t.Errorf("%s: Japanese category value %q remains", label, ng)
			}
		}
	}
	page := func(t *testing.T, path string, want ...string) {
		t.Helper()
		res := c.get(path)
		expectStatus(t, res, http.StatusOK)
		check(t, path, res.Body, want...)
	}
	pages := func(t *testing.T) {
		t.Helper()
		// 自動のナビゲーション（またはメニュー）とカードには、英語の名前と、英語の値が無いカテゴリの日本語の名前が並ぶ。
		page(t, "/en/", enName, "行事")
		page(t, "/en/articles", enName, "行事")
		page(t, "/en/articles?category=news", enName)
		page(t, "/en/categories/news", "<title>"+enName, `name="description" content="`+enDesc+`"`, `<p class="lead">`+enDesc)
		page(t, "/en/categories/events", "<title>行事", "行事の案内。")
		page(t, "/en/articles/spring", enName, `"articleSection":"`+enName+`"`, `"name":"`+enName+`"`)
		page(t, "/en/feed.xml", "<category>"+enName+"</category>", "<category>行事</category>")
		page(t, "/en/search?q=report", enName, "行事")
	}

	t.Run("automatic navigation", pages)

	if err := env.server.saveSiteStructure(context.Background(), SiteStructure{
		Menu:       []MenuItem{{Type: MenuItemCategory, Target: "news"}, {Type: MenuItemCategory, Target: "events"}},
		FooterMenu: []MenuItem{{Type: MenuItemGroup, Label: "Links", Children: []MenuItem{{Type: MenuItemCategory, Target: "news"}}}},
	}); err != nil {
		t.Fatal(err)
	}
	t.Run("menu and footer", pages)

	// llms-full.txt は1つで両方の言語を載せる。英語の記事のカテゴリは英語の名前にする。
	llms := c.get("/llms-full.txt")
	expectStatus(t, llms, http.StatusOK)
	expectContains(t, llms.Body, "Category: "+enName, "Category: "+jaName, "Category: 行事")

	var site struct {
		Menu       []headlessMenuItem `json:"menu"`
		FooterMenu []headlessMenuItem `json:"footer_menu"`
		Categories []headlessCategory `json:"categories"`
	}
	decodeAPI(t, apiGet(t, env, "/api-data/site.json"), &site)
	got := map[string]string{}
	for _, cat := range site.Categories {
		got[cat.Lang+":"+cat.Slug] = cat.Name + "|" + cat.Description
	}
	for key, want := range map[string]string{
		"en:news": enName + "|" + enDesc, "en:events": "行事|行事の案内。", "ja:news": jaName + "|" + jaDesc,
	} {
		if got[key] != want {
			t.Errorf("site.json category %s = %q, want %q", key, got[key], want)
		}
	}
	for _, list := range [][]headlessMenuItem{site.Menu, site.FooterMenu} {
		for _, item := range list {
			if item.Lang != "en" {
				continue
			}
			data, err := json.Marshal(item)
			if err != nil {
				t.Fatal(err)
			}
			check(t, "site.json menu", string(data))
		}
	}
	var list headlessList[headlessArticleItem]
	decodeAPI(t, apiGet(t, env, "/api-data/articles.json"), &list)
	names := map[string]string{}
	for _, a := range list.Items {
		names[a.Slug] = a.Category.Name
	}
	if names["spring"] != enName || names["summer"] != "行事" || names["haru"] != jaName {
		t.Errorf("articles.json category names = %v", names)
	}
	detail := apiGet(t, env, "/api-data/articles/spring.json")
	expectStatus(t, detail, http.StatusOK)
	check(t, "articles/spring.json", detail.Body, `"`+enName+`"`)

	// OGP 画像は英語の名前を出し、色は日本語版と同じ（カテゴリが同じなら色も同じ）。
	var published time.Time
	if err := env.db.Get(&published, `SELECT published_at FROM articles WHERE slug = 'spring'`); err != nil {
		t.Fatal(err)
	}
	card := social.Card{Title: "Spring report", Category: enName, ColorKey: jaName, SiteName: "テスト研究室",
		Footer: published.In(jst).Format("2006.01.02")}
	og := c.get("/og-image/spring.png")
	expectStatus(t, og, http.StatusOK)
	if etag, want := og.Header.Get("ETag"), social.ETag(env.server.ogCard(card, env.server.ogImageDesign())); etag != want {
		t.Errorf("OG image ETag = %s, want %s (english category name)", etag, want)
	}

	// 静的な書き出し（英語のページと headless の英語の項目、検索インデックスの英語の項目）にも残らない。
	outDir := filepath.Join(t.TempDir(), "dist")
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: outDir}); err != nil {
		t.Fatalf("Export: %v", err)
	}
	files := 0
	err := filepath.WalkDir(filepath.Join(outDir, "en"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files++
		check(t, path, string(data))
		return nil
	})
	if err != nil || files == 0 {
		t.Fatalf("walk exported en/: %d files, %v", files, err)
	}
	data, err := os.ReadFile(filepath.Join(outDir, "search-index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index struct {
		Articles []searchIndexEntry `json:"articles"`
	}
	if err := json.Unmarshal(data, &index); err != nil {
		t.Fatal(err)
	}
	entries := map[string]searchIndexEntry{}
	for _, e := range index.Articles {
		entries[e.Title] = e
	}
	// 検索に使う語は日本語の名前のまま（公開サーバーの検索と同じ）。
	if e := entries["Spring report"]; e.Category != enName || e.CategoryKeyword != jaName {
		t.Errorf("search index english entry = %q (keyword %q)", e.Category, e.CategoryKeyword)
	}
	if e := entries["春の報告"]; e.Category != jaName || e.CategoryKeyword != "" {
		t.Errorf("search index japanese entry = %q (keyword %q)", e.Category, e.CategoryKeyword)
	}

	// 日本語のページは日本語の値のまま。
	expectContains(t, c.get("/categories/news").Body, jaName, jaDesc)
	expectNotContainsAny(t, "/categories/news", c.get("/categories/news").Body, enName, enDesc)
}

// カテゴリの英語の欄は多言語対応が ON のときだけ出し、空なら日本語の値を placeholder に出す。OFF の画面から保存しても
// 入力済みの英語の値は消えない。
func TestCategoryEnglishFields(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	row := func(t *testing.T, slug string) (nameEn, descEn string) {
		t.Helper()
		var v struct {
			Name string `db:"name_en"`
			Desc string `db:"description_en"`
		}
		if err := env.db.Get(&v, `SELECT name_en, description_en FROM categories WHERE slug = ?`, slug); err != nil {
			t.Fatal(err)
		}
		return v.Name, v.Desc
	}
	// 新しいサイトの「未分類」は英語名を持つ。
	if name, _ := row(t, "uncategorized"); name != "Uncategorized" {
		t.Errorf("default category name_en = %q", name)
	}
	list := ed.get(categorySettingsPath)
	expectNotContainsAny(t, "OFF", list.Body, `name="name_en"`, `name="description_en"`)

	enableMultilingual(t, env.db)
	list = ed.get(categorySettingsPath)
	expectContains(t, list.Body, `name="name_en"`, `name="description_en"`, "名前（英語）", "説明（英語）",
		`data-placeholder-from="category-name"`, `data-placeholder-from="category-description"`)

	form := categoryValues("お知らせ", "news", "新着情報")
	form.Set("name_en", "  News ")
	form.Set("description_en", "Latest updates")
	expectRedirect(t, ed.postForm(categorySettingsPath, form), categorySettingsPath+"?flash=category_created")
	if name, desc := row(t, "news"); name != "News" || desc != "Latest updates" {
		t.Errorf("created = %q, %q", name, desc)
	}
	// 英語の名前は重複してよく、空でもよい。
	form = categoryValues("速報", "flash", "")
	form.Set("name_en", "News")
	form.Set("description_en", "")
	expectRedirect(t, ed.postForm(categorySettingsPath, form), categorySettingsPath+"?flash=category_created")
	form = categoryValues("催し", "events", "催し物")
	form.Set("name_en", "")
	form.Set("description_en", "")
	expectRedirect(t, ed.postForm(categorySettingsPath, form), categorySettingsPath+"?flash=category_created")

	// 長さの上限は日本語の欄と同じ。
	for field, want := range map[string]string{
		"name_en": "カテゴリ名（英語）は100文字以内で入力してください。", "description_en": "説明（英語）は1000文字以内で入力してください。",
	} {
		form = categoryValues("長い", "long", "")
		form.Set(field, strings.Repeat("a", 1001))
		res := ed.postForm(categorySettingsPath, form)
		expectStatus(t, res, http.StatusBadRequest)
		expectContains(t, res.Body, want)
	}

	var id int64
	if err := env.db.Get(&id, `SELECT id FROM categories WHERE slug = 'events'`); err != nil {
		t.Fatal(err)
	}
	editPath := categorySettingsPath + "/" + strconv.FormatInt(id, 10) + "/edit"
	edit := ed.get(editPath)
	expectContains(t, edit.Body, `name="name_en" value="" placeholder="催し"`, `placeholder="催し物"`)
	form = categoryValues("催し", "events", "催し物")
	form.Set("name_en", "Events")
	form.Set("description_en", "What is on")
	expectRedirect(t, ed.postForm(editPath, form), categorySettingsPath+"?flash=category_saved")
	expectContains(t, ed.get(editPath).Body, `value="Events"`, "What is on")

	setSettingForTest(t, env.db, settingMultilingualEnabled, "0")
	expectNotContainsAny(t, "OFF edit", ed.get(editPath).Body, `name="name_en"`, `name="description_en"`)
	expectRedirect(t, ed.postForm(editPath, categoryValues("催し事", "events", "催し物")), categorySettingsPath+"?flash=category_saved")
	if name, desc := row(t, "events"); name != "Events" || desc != "What is on" {
		t.Errorf("saved while OFF = %q, %q, want kept", name, desc)
	}
}

// MCP のカテゴリの作成と一覧は、英語の名前と説明を任意の項目として扱う。
func TestMCPCategoryEnglishFields(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	editorToken := issueMCPToken(env.loggedIn(chief), "editor", "30")
	res := mcpOK(t, env, editorToken, "cms_create_category",
		map[string]any{"name": "お知らせ", "slug": "news", "name_en": " News ", "description_en": "Latest updates"})
	cat := res["category"].(map[string]any)
	if cat["name_en"] != "News" || cat["description_en"] != "Latest updates" {
		t.Errorf("created category = %v", cat)
	}
	plain := mcpOK(t, env, editorToken, "cms_create_category", map[string]any{"name": "催し", "slug": "events"})["category"].(map[string]any)
	if _, ok := plain["name_en"]; ok {
		t.Errorf("empty name_en must be omitted: %v", plain)
	}
	mcpErr(t, env, editorToken, "cms_create_category",
		map[string]any{"name": "長い", "slug": "long", "name_en": strings.Repeat("a", 101)}, "カテゴリ名（英語）は100文字以内")

	site := mcpOK(t, env, editorToken, "cms_get_site_context", map[string]any{})
	data, err := json.Marshal(site["categories"])
	if err != nil {
		t.Fatal(err)
	}
	expectContains(t, string(data), `"name_en":"News"`, `"name":"お知らせ"`)
	var saved int
	if err := env.db.Get(&saved, `SELECT COUNT(*) FROM categories WHERE slug = 'news' AND name_en = 'News' AND description_en = 'Latest updates'`); err != nil || saved != 1 {
		t.Errorf("saved english values = %d (%v)", saved, err)
	}
}
