package server

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// headlessSite は Headless 向けの公開データ（/api-data/*）のテストに使うサイトと、記事・固定ページのスラッグ → ID。
type headlessTestSite struct {
	env *testEnv
	now time.Time
	ids map[string]string
}

// newHeadlessTestSite は公開中・非公開の記事と固定ページ、英語の翻訳、メディアライブラリの画像、メニュー・トップの構成を
// 持つサイトを起動する。multilingual は多言語対応の ON/OFF。時計は固定し、ライブの応答と書き出しを同じ時刻で比べる。
func newHeadlessTestSite(t *testing.T, cfg Config, multilingual bool) *headlessTestSite {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	cfg.Now = func() time.Time { return now }
	if cfg.SiteName == "" {
		cfg.SiteName, cfg.SiteDescription, cfg.SiteNameEn = "Headless テストサイト", "Headless JSON 出力の検証", "Headless Test Site"
	}
	env := newTestEnvWith(t, cfg, nil)
	if err := env.server.putSetting(settingMultilingualEnabled, map[bool]string{true: "true", false: "false"}[multilingual]); err != nil {
		t.Fatal(err)
	}
	if err := env.server.putSetting("copyright", "(c) Headless Lab"); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	seed := func(a article.Article) {
		ids[a.Slug] = seedArticle(t, env.db, a)
	}
	at := func(d time.Duration) *time.Time {
		v := now.Add(d)
		return &v
	}
	db := env.db
	news := seedCategory(t, db, "お知らせ", "news", "最新のお知らせ")
	papers := seedCategory(t, db, "論文", "papers", "")
	draftOnly := seedCategory(t, db, "下書き専用カテゴリ", "draft-only-cat", "")
	seedHeadlessMedia(t, env, "hero", 1600, 900)
	seedHeadlessMedia(t, env, "pg", 1000, 500)

	seed(article.Article{Title: "最初の公開記事", Slug: "first-post", Excerpt: "最初の記事の抜粋", CategoryID: news, Lang: "ja",
		TranslationGroupID: "g-first", ContentMarkdown: "## はじめに\n\n最初の公開記事の本文です。\n\n### 詳しく\n\n式 $E=mc^2$ を使う。",
		Status: article.StatusPublished, PublishedAt: at(-3 * time.Hour)})
	seed(article.Article{Title: "First public post", Slug: "first-post-en", CategoryID: news, Lang: "en",
		TranslationGroupID: "g-first", ContentMarkdown: "The English body.", Status: article.StatusPublished, PublishedAt: at(-150 * time.Minute)})
	seed(article.Article{Title: "新しい公開記事", Slug: "second-post", FeaturedImage: "/uploads/hero-1200.webp", CategoryID: news,
		ContentMarkdown: "新しい記事の本文です。\n\n```mermaid\ngraph TD\n  A --> B\n```", Status: article.StatusPublished, PublishedAt: at(-1 * time.Hour)})
	seed(article.Article{Title: "日本語スラッグの記事", Slug: "日本語の記事", CategoryID: news, FeaturedImage: "https://images.example.org/cover.jpg",
		ContentMarkdown: "日本語のスラッグ。", Status: article.StatusPublished, PublishedAt: at(-2 * time.Hour)})
	seed(article.Article{Title: "量子計算の論文", Slug: "paper-2025", CategoryID: papers, AuthorID: chief.ID,
		DOI: "10.1234/abcd", JournalName: "Journal of Tests", CoAuthors: "田中 一郎, 鈴木 花子",
		ContentMarkdown: "論文の要旨。", Status: article.StatusPublished, PublishedAt: at(-4 * time.Hour)})

	// 読者に見えない記事（下書き・校閲待ち・予約投稿・ゴミ箱）。
	seed(article.Article{Title: "SECRET_DRAFT_POST", Slug: "secret-draft-post", CategoryID: draftOnly, ContentMarkdown: "SECRET_DRAFT_BODY",
		Status: article.StatusDraft})
	seed(article.Article{Title: "SECRET_REVIEW_POST", Slug: "secret-review-post", CategoryID: news, ContentMarkdown: "SECRET_REVIEW_BODY",
		Status: article.StatusReview})
	seed(article.Article{Title: "SECRET_SCHEDULED_POST", Slug: "secret-scheduled-post", CategoryID: news,
		ContentMarkdown: "SECRET_SCHEDULED_BODY", Status: article.StatusPublished, PublishedAt: at(2 * time.Hour)})
	seed(article.Article{Title: "SECRET_TRASHED_POST", Slug: "secret-trashed-post", CategoryID: news, ContentMarkdown: "SECRET_TRASHED_BODY",
		Status: article.StatusPublished, PublishedAt: at(-5 * time.Hour)})
	if _, err := db.Exec(`UPDATE articles SET status = ? WHERE id = ?`, article.StatusDeleted, ids["secret-trashed-post"]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO article_comments (id, article_id, user_id, content) VALUES ('c1', ?, ?, 'SECRET_INTERNAL_COMMENT')`,
		ids["second-post"], studentA.ID); err != nil {
		t.Fatal(err)
	}

	// 固定ページ。研究紹介（research）の子ページ2つと、下書きの親を持つ公開中の子ページ。
	seed(article.Article{Kind: article.KindPage, Title: "研究室について", Slug: "about", Excerpt: "研究室の概要", Lang: "ja",
		TranslationGroupID: "g-about", ContentMarkdown: "研究室の紹介文です。", SortOrder: 1, Status: article.StatusPublished, PublishedAt: at(-6 * time.Hour)})
	seed(article.Article{Kind: article.KindPage, Title: "About the lab", Slug: "about-en", Lang: "en", TranslationGroupID: "g-about",
		ContentMarkdown: "About us.", SortOrder: 1, Status: article.StatusPublished, PublishedAt: at(-6 * time.Hour)})
	seed(article.Article{Kind: article.KindPage, Title: "研究紹介", Slug: "research", FeaturedImage: "/uploads/pg-1200.webp",
		ContentMarkdown: "## 研究テーマ\n\n![実験装置](/uploads/hero-800.webp)", SortOrder: 2, Status: article.StatusPublished, PublishedAt: at(-6 * time.Hour)})
	seed(article.Article{Kind: article.KindPage, Title: "テーマB", Slug: "theme-b", ParentID: ids["research"], SortOrder: 20,
		ContentMarkdown: "テーマBの本文", Status: article.StatusPublished, PublishedAt: at(-6 * time.Hour)})
	seed(article.Article{Kind: article.KindPage, Title: "テーマA", Slug: "theme-a", ParentID: ids["research"], SortOrder: 10,
		ContentMarkdown: "テーマAの本文", Status: article.StatusPublished, PublishedAt: at(-6 * time.Hour)})
	seed(article.Article{Kind: article.KindPage, Title: "お問い合わせ", Slug: "contact", ContentMarkdown: "お問い合わせフォームです。",
		SortOrder: 3, Status: article.StatusPublished, PublishedAt: at(-6 * time.Hour)})
	seed(article.Article{Kind: article.KindPage, Title: "SECRET_PARENT_PAGE", Slug: "secret-parent", ContentMarkdown: "SECRET_PARENT_BODY",
		SortOrder: 0, Status: article.StatusDraft})
	seed(article.Article{Kind: article.KindPage, Title: "親が下書きの子ページ", Slug: "visible-child", ParentID: ids["secret-parent"],
		SortOrder: 30, ContentMarkdown: "公開されている子ページ", Status: article.StatusPublished, PublishedAt: at(-6 * time.Hour)})
	seed(article.Article{Kind: article.KindPage, Title: "SECRET_DRAFT_PAGE", Slug: "secret-draft-page", ContentMarkdown: "SECRET_DRAFT_PAGE_BODY",
		Status: article.StatusDraft})
	seed(article.Article{Kind: article.KindPage, Title: "SECRET_SCHEDULED_PAGE", Slug: "secret-scheduled-page",
		ContentMarkdown: "SECRET_SCHEDULED_PAGE_BODY", Status: article.StatusPublished, PublishedAt: at(2 * time.Hour)})

	st := SiteStructure{
		FrontPage:     "about",
		FrontSections: []FrontSection{{Type: FrontSectionCards, Pages: []string{"contact", "secret-draft-page", "research", "contact"}}},
		Menu: []MenuItem{
			{Type: MenuItemPage, Target: "about", Label: "概要", LabelEn: "Overview"},
			{Type: MenuItemGroup, Label: "案内", LabelEn: "Guide", Children: []MenuItem{
				{Type: MenuItemPage, Target: "contact"},
				{Type: MenuItemPage, Target: "secret-draft-page", Label: "非公開ページ"},
				{Type: MenuItemCategory, Target: "news"},
			}},
			{Type: MenuItemArticles, Label: "ニュース", LabelEn: "News"},
			{Type: MenuItemURL, Target: "https://example.org/", Label: "外部リンク"},
		},
		FooterMenu: []MenuItem{
			{Type: MenuItemGroup, Label: "サイトマップ", Children: []MenuItem{{Type: MenuItemPage, Target: "contact", Label: "連絡先"}}},
		},
	}
	if err := env.server.saveSiteStructure(context.Background(), st); err != nil {
		t.Fatalf("saveSiteStructure: %v", err)
	}
	return &headlessTestSite{env: env, now: now, ids: ids}
}

// seedHeadlessMedia は stem の4つのサイズ（original・1200・800・400）のファイルと、メディアライブラリの行を入れる。
func seedHeadlessMedia(t *testing.T, env *testEnv, stem string, width, height int) {
	t.Helper()
	if _, err := env.db.Exec(`INSERT INTO media (id, filename, path_original, path_large, path_medium, path_small, width, height,
		mime_type, uploaded_by) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, "media-"+stem, stem+".jpg", "uploads/"+stem+"-original.webp",
		"uploads/"+stem+"-1200.webp", "uploads/"+stem+"-800.webp", "uploads/"+stem+"-400.webp", width, height, "image/webp", admin.ID); err != nil {
		t.Fatalf("insert media %s: %v", stem, err)
	}
	for _, size := range []string{"original", "1200", "800", "400"} {
		writeTestFile(t, filepath.Join(env.uploadDir, stem+"-"+size+".webp"), "RIFF"+stem+size+"WEBP")
	}
}

// apiGet は Headless 向けの公開データを、ほかのサイトのブラウザのように（Origin 付きで）GET する。
func apiGet(t *testing.T, env *testEnv, path string, headers ...string) *response {
	t.Helper()
	return apiDo(t, env, http.MethodGet, path, headers...)
}

func apiDo(t *testing.T, env *testEnv, method, path string, headers ...string) *response {
	t.Helper()
	req, err := http.NewRequest(method, env.srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "https://front.example.net")
	req.Header.Set("Accept", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		if headers[i] == "Host" {
			req.Host = headers[i+1]
			continue
		}
		req.Header.Set(headers[i], headers[i+1])
	}
	return env.newClient().do(req)
}

// decodeAPI は 200 の JSON の応答を v に読む。
func decodeAPI(t *testing.T, res *response, v any) {
	t.Helper()
	expectStatus(t, res, http.StatusOK)
	if err := json.Unmarshal([]byte(res.Body), v); err != nil {
		t.Fatalf("%s: unmarshal: %v\n%s", res.Request.URL.Path, err, res.Body)
	}
}

// exportedAPIData は書き出し先 outDir の api-data/ のファイルを、公開サーバーでの URL → 中身にして返す。
func exportedAPIData(t *testing.T, outDir string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	root := filepath.Join(outDir, "api-data")
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		parts[len(parts)-1] = url.PathEscape(strings.TrimSuffix(parts[len(parts)-1], ".json")) + ".json"
		b, err := os.ReadFile(p)
		files["/api-data/"+strings.Join(parts, "/")] = b
		return err
	})
	if err != nil {
		t.Fatalf("walk api-data: %v", err)
	}
	return files
}

// liveAPIData はライブの /api-data/* を、一覧と、一覧の項目の1件ずつのファイルをすべてたどって集める。
func liveAPIData(t *testing.T, env *testEnv) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	for _, p := range []string{"/api-data/site.json", "/api-data/articles.json", "/api-data/pages.json"} {
		res := apiGet(t, env, p)
		expectStatus(t, res, http.StatusOK)
		files[p] = []byte(res.Body)
	}
	for _, kind := range []string{"articles", "pages"} {
		var list struct {
			Items []struct{ Slug string } `json:"items"`
		}
		if err := json.Unmarshal(files["/api-data/"+kind+".json"], &list); err != nil {
			t.Fatal(err)
		}
		for _, it := range list.Items {
			p := headlessItemPath(kind, it.Slug)
			res := apiGet(t, env, p)
			expectStatus(t, res, http.StatusOK)
			files[p] = []byte(res.Body)
		}
	}
	return files
}

// 言語ごとのサイトの説明は site.json の languages に出し、英語のトップに固定ページが無くても取れる。空なら項目を出さない。
func TestHeadlessAPI_LanguageDescription(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{SiteName: "説明のテスト", SiteDescription: "日本語の説明"}, nil)
	if err := env.server.putSetting(settingMultilingualEnabled, "true"); err != nil {
		t.Fatal(err)
	}
	seedArticle(t, env.db, article.Article{Title: "English post", Slug: "english-post", Lang: "en", ContentMarkdown: "Body.",
		Status: article.StatusPublished})
	descriptions := func() map[string]any {
		t.Helper()
		var site struct {
			Languages []map[string]any `json:"languages"`
			Front     headlessFront    `json:"front"`
		}
		decodeAPI(t, apiGet(t, env, "/api-data/site.json"), &site)
		if len(site.Front.Pages) != 0 {
			t.Fatalf("front pages = %+v, want none", site.Front.Pages)
		}
		out := map[string]any{}
		for _, l := range site.Languages {
			out[l["lang"].(string)] = l["description"]
		}
		return out
	}

	if err := env.server.putSetting("site_description_en", "English description"); err != nil {
		t.Fatal(err)
	}
	if got, want := descriptions(), (map[string]any{"ja": "日本語の説明", "en": "English description"}); !maps.Equal(got, want) {
		t.Errorf("descriptions = %v, want %v", got, want)
	}

	env.server.setSiteInfo("説明のテスト", "")
	if got, want := descriptions(), (map[string]any{"ja": nil, "en": "English description"}); !maps.Equal(got, want) {
		t.Errorf("descriptions without Japanese one = %v, want %v", got, want)
	}
	if err := env.server.putSetting("site_description_en", ""); err != nil {
		t.Fatal(err)
	}
	if res := apiGet(t, env, "/api-data/site.json"); strings.Count(res.Body, `"description"`) != 1 {
		t.Errorf("empty language descriptions must be omitted (only site.description remains): %s", res.Body)
	}
}

// ライブの /api-data/* と静的な書き出しの api-data/* は、同じファイルの集まりで、中身がバイト単位で一致する（書き出しは
// ライブの応答をそのまま保存する。日本語のスラッグの記事も同じ URL で開ける）。
func TestHeadlessAPI_LiveMatchesExportByteForByte(t *testing.T) {
	t.Parallel()
	site := newHeadlessTestSite(t, Config{BaseURL: testBaseURL}, true)
	st := site.env.server.loadSiteStructure(t.Context())
	st.FrontSections = append(st.FrontSections, FrontSection{
		Type: FrontSectionHero, LinkURL: "/about#top", LinkLabelEn: "Overview", SecondaryURL: "/articles",
	})
	if err := site.env.server.saveSiteStructure(t.Context(), st); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(t.TempDir(), "dist")
	rep, err := site.env.server.Export(context.Background(), ExportOptions{OutDir: outDir})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if n := len(filesIn(t, outDir)); n != rep.FilesCount+rep.PagesCount {
		t.Errorf("exported file count = %d, report says %d files + %d pages", n, rep.FilesCount, rep.PagesCount)
	}
	exported := exportedAPIData(t, outDir)
	live := liveAPIData(t, site.env)
	if got, want := slices.Sorted(maps.Keys(exported)), slices.Sorted(maps.Keys(live)); !slices.Equal(got, want) {
		t.Fatalf("exported api-data files = %v\nlive api-data files = %v", got, want)
	}
	for p, want := range live {
		if got := exported[p]; string(got) != string(want) {
			t.Errorf("%s: exported file differs from live response\nexported: %s\nlive:     %s", p, got, want)
		}
	}
	for _, p := range []string{"/api-data/articles/" + url.PathEscape("日本語の記事") + ".json", "/api-data/articles/first-post-en.json",
		"/api-data/pages/about.json", "/api-data/pages/theme-a.json"} {
		if _, ok := live[p]; !ok {
			t.Errorf("api-data is missing %s", p)
		}
	}
	// 書き出し直しても同じ（時刻や乱数を含まない）。
	again := filepath.Join(t.TempDir(), "dist2")
	if _, err := site.env.server.Export(context.Background(), ExportOptions{OutDir: again}); err != nil {
		t.Fatalf("Export again: %v", err)
	}
	for p, b := range exportedAPIData(t, again) {
		if string(b) != string(exported[p]) {
			t.Errorf("%s changed between two exports", p)
		}
	}
}

// site.json・一覧・1件ずつのファイルの形。公開ページと同じ関数で作った値（メニューの解決・カテゴリ・画像の srcset・
// 説明・OGP 画像・翻訳・目次・数式と図の有無・論文の著者）を出し、theme・site.lang・tags・markdown・内部の ID は出さない。
func TestHeadlessAPI_Schema(t *testing.T) {
	t.Parallel()
	site := newHeadlessTestSite(t, Config{BaseURL: testBaseURL}, true)
	env := site.env

	// 1. site.json
	var s struct {
		Schema int                        `json:"schema"`
		Site   map[string]json.RawMessage `json:"site"`
		Langs  []struct {
			Lang, Name, Description, Path, URL string
		} `json:"languages"`
		Menu       []headlessMenuItem `json:"menu"`
		FooterMenu []headlessMenuItem `json:"footer_menu"`
		Front      headlessFront      `json:"front"`
		Categories []headlessCategory `json:"categories"`
		UpdatedAt  string             `json:"updated_at"`
	}
	res := apiGet(t, env, "/api-data/site.json")
	decodeAPI(t, res, &s)
	expectNotContainsAny(t, "site.json", res.Body, `"theme"`, `"lang":"ja","theme"`, `"site_menu"`, `"front_page"`)
	if s.Schema != 1 {
		t.Errorf("schema = %d", s.Schema)
	}
	var info headlessSiteInfo
	raw, _ := json.Marshal(s.Site)
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Site["lang"]; ok {
		t.Errorf("site.lang must not be output: %s", raw)
	}
	if info.Name != "Headless テストサイト" || info.Description != "Headless JSON 出力の検証" || info.BaseURL != testBaseURL ||
		info.Copyright != "(c) Headless Lab" || info.Image.Path != "/og-image/site.png" || info.Image.URL != testBaseURL+"/og-image/site.png" {
		t.Errorf("site = %+v", info)
	}
	if len(s.Langs) != 2 || s.Langs[0].Lang != "ja" || s.Langs[0].Name != "Headless テストサイト" || s.Langs[0].Path != "/" ||
		s.Langs[1].Lang != "en" || s.Langs[1].Name != "Headless Test Site" || s.Langs[1].Path != "/en/" || s.Langs[1].URL != testBaseURL+"/en/" {
		t.Errorf("languages = %+v", s.Langs)
	}
	// 英語の説明が未入力なら、公開ページと同じく日本語の説明を使う。
	if len(s.Langs) == 2 && (s.Langs[0].Description != "Headless JSON 出力の検証" || s.Langs[1].Description != "Headless JSON 出力の検証") {
		t.Errorf("language descriptions without English one = %+v", s.Langs)
	}
	menuOf := func(lang string) []headlessMenuItem {
		var out []headlessMenuItem
		for _, m := range s.Menu {
			if m.Lang == lang {
				out = append(out, m)
			}
		}
		return out
	}
	ja, en := menuOf("ja"), menuOf("en")
	if len(ja) != 4 || len(en) != 4 || len(s.Menu) != 8 {
		t.Fatalf("menu = %+v", s.Menu)
	}
	if ja[0].Label != "概要" || ja[0].Path != "/" || ja[0].URL != testBaseURL+"/" {
		t.Errorf("menu ja[0] (front page) = %+v", ja[0])
	}
	if ja[1].Label != "案内" || ja[1].Path != "" || len(ja[1].Children) != 2 ||
		ja[1].Children[0].Label != "お問い合わせ" || ja[1].Children[0].Path != "/contact" || ja[1].Children[0].Lang != "" ||
		ja[1].Children[1].Label != "お知らせ" || ja[1].Children[1].Path != "/categories/news" {
		t.Errorf("menu ja[1] (group, draft child omitted) = %+v", ja[1])
	}
	if ja[2].Label != "ニュース" || ja[2].Path != "/articles" || ja[3].Label != "外部リンク" || ja[3].Path != "" || ja[3].URL != "https://example.org/" {
		t.Errorf("menu ja[2:] = %+v", ja[2:])
	}
	if en[0].Label != "Overview" || en[0].Path != "/en/" || en[1].Label != "Guide" || en[1].Children[1].Path != "/en/categories/news" ||
		en[2].Label != "News" || en[2].Path != "/en/articles" {
		t.Errorf("menu en = %+v", en)
	}
	if len(s.FooterMenu) != 2 || s.FooterMenu[0].Lang != "ja" || s.FooterMenu[0].Children[0].Label != "連絡先" || s.FooterMenu[1].Lang != "en" {
		t.Errorf("footer_menu = %+v", s.FooterMenu)
	}
	if !slices.Equal(s.Front.Pages, []headlessFrontPage{{Lang: "ja", Slug: "about"}, {Lang: "en", Slug: "about-en"}}) {
		t.Errorf("front.pages = %+v", s.Front.Pages)
	}
	if len(s.Front.Sections) != 1 || !slices.Equal(s.Front.Sections[0].Pages, []string{"contact", "research"}) {
		t.Errorf("front.sections = %+v (draft and duplicate cards must be dropped)", s.Front.Sections)
	}
	var cats []string
	for _, c := range s.Categories {
		cats = append(cats, c.Lang+":"+c.Slug+":"+c.Name+":"+c.Path)
	}
	if want := []string{"ja:news:お知らせ:/categories/news", "ja:papers:論文:/categories/papers", "en:news:お知らせ:/en/categories/news"}; !slices.Equal(cats, want) {
		t.Errorf("categories = %v, want %v", cats, want)
	}
	if s.Categories[0].Description != "最新のお知らせ" || s.Categories[0].URL != testBaseURL+"/categories/news" {
		t.Errorf("categories[0] = %+v", s.Categories[0])
	}
	if _, err := time.Parse(time.RFC3339, s.UpdatedAt); err != nil || !strings.HasSuffix(s.UpdatedAt, "Z") {
		t.Errorf("updated_at = %q (want UTC RFC 3339): %v", s.UpdatedAt, err)
	}

	// 2. articles.json（新しい順・本文なし）
	var articles headlessList[headlessArticleItem]
	res = apiGet(t, env, "/api-data/articles.json")
	decodeAPI(t, res, &articles)
	expectNotContainsAny(t, "articles.json", res.Body, `"html"`, `"markdown"`, `"tags"`, `"id"`)
	var order []string
	for _, a := range articles.Items {
		order = append(order, a.Slug)
	}
	if want := []string{"second-post", "日本語の記事", "first-post-en", "first-post", "paper-2025"}; articles.Schema != 1 || !slices.Equal(order, want) {
		t.Fatalf("articles = schema %d %v, want %v", articles.Schema, order, want)
	}
	second := articles.Items[0]
	if second.Path != "/articles/second-post" || second.URL != testBaseURL+"/articles/second-post" || second.Lang != "ja" ||
		second.Category == nil || second.Category.Slug != "news" || second.Category.Path != "/categories/news" {
		t.Errorf("articles[0] = %+v", second)
	}
	if im := second.Image; im == nil || im.Src != "/uploads/hero-800.webp" || im.Width != 1200 || im.Height != 675 || im.Alt != "新しい公開記事" ||
		im.Srcset != "/uploads/hero-400.webp 400w, /uploads/hero-800.webp 800w, /uploads/hero-1200.webp 1200w" || im.Sizes != "(max-width: 1200px) 100vw, 1200px" {
		t.Errorf("articles[0].image = %+v", second.Image)
	}
	if im := articles.Items[1].Image; im == nil || im.Src != "https://images.example.org/cover.jpg" || im.Srcset != "" || im.Width != 0 {
		t.Errorf("external featured image = %+v", im)
	}
	if en := articles.Items[2]; en.Lang != "en" || en.Path != "/en/articles/first-post-en" || en.Category.Path != "/en/categories/news" {
		t.Errorf("english article = %+v", en)
	}
	if first := articles.Items[3]; first.Excerpt != "最初の記事の抜粋" || first.Image != nil {
		t.Errorf("first-post = %+v", first)
	}
	for _, a := range articles.Items {
		for _, ts := range []string{a.PublishedAt, a.UpdatedAt} {
			if _, err := time.Parse(time.RFC3339, ts); err != nil || !strings.HasSuffix(ts, "Z") {
				t.Errorf("%s: time %q is not UTC RFC 3339", a.Slug, ts)
			}
		}
	}

	// 3. 記事1件（一覧の項目と本文など）
	var first headlessArticle
	res = apiGet(t, env, "/api-data/articles/first-post.json")
	decodeAPI(t, res, &first)
	expectNotContainsAny(t, "first-post.json", res.Body, `"markdown"`, `"tags"`, `"author_id"`, "## はじめに", `\u003c`)
	if first.Schema != 1 || first.Slug != "first-post" || first.Excerpt != "最初の記事の抜粋" || first.Category.Name != "お知らせ" {
		t.Errorf("first-post item = %+v", first.headlessArticleItem)
	}
	if !strings.Contains(first.HTML, `<h2 id="`) || !strings.Contains(first.HTML, "最初の公開記事の本文です。") ||
		len(first.Headings) != 2 || first.Headings[0].Text != "はじめに" || first.Headings[1].Level != 3 ||
		!strings.Contains(first.HTML, `id="`+first.Headings[0].ID+`"`) {
		t.Errorf("first-post html/headings = %q %+v", first.HTML, first.Headings)
	}
	if !first.Needs.Math || first.Needs.Mermaid {
		t.Errorf("first-post needs = %+v", first.Needs)
	}
	if first.Author != nil || first.Scholarly != nil || first.Attachments == nil || len(first.Attachments) != 0 {
		t.Errorf("first-post author/scholarly/attachments = %+v %+v %+v (author hidden when show_author is off)", first.Author, first.Scholarly, first.Attachments)
	}
	if first.SEO.Description != "最初の記事の抜粋" || first.SEO.Image.Path != "/og-image/first-post.png" || first.SEO.Image.URL != testBaseURL+"/og-image/first-post.png" {
		t.Errorf("first-post seo = %+v", first.SEO)
	}
	if len(first.Translations) != 1 || first.Translations[0] != (headlessTranslation{Lang: "en", Slug: "first-post-en", Title: "First public post",
		headlessLink: headlessLink{Path: "/en/articles/first-post-en", URL: testBaseURL + "/en/articles/first-post-en"}}) {
		t.Errorf("first-post translations = %+v", first.Translations)
	}
	var second2 headlessArticle
	decodeAPI(t, apiGet(t, env, "/api-data/articles/second-post.json"), &second2)
	if !second2.Needs.Mermaid || second2.Needs.Math || second2.SEO.Description != "新しい記事の本文です。 graph TD A --> B" ||
		second2.SEO.Image.Path != "/uploads/hero-1200.webp" || second2.Translations == nil || len(second2.Translations) != 0 {
		t.Errorf("second-post = needs %+v seo %+v translations %+v", second2.Needs, second2.SEO, second2.Translations)
	}
	if !reflect.DeepEqual(second2.headlessArticleItem, articles.Items[0]) {
		t.Errorf("detail item differs from the list item:\n%+v\n%+v", second2.headlessArticleItem, articles.Items[0])
	}
	var paper headlessArticle
	decodeAPI(t, apiGet(t, env, "/api-data/articles/paper-2025.json"), &paper)
	if paper.Author == nil || paper.Author.Name != chief.DisplayName || paper.Scholarly == nil ||
		paper.Scholarly.DOI != "10.1234/abcd" || paper.Scholarly.DOIURL != "https://doi.org/10.1234/abcd" ||
		paper.Scholarly.JournalName != "Journal of Tests" || !slices.Equal(paper.Scholarly.CoAuthors, []string{"田中 一郎", "鈴木 花子"}) {
		t.Errorf("paper = author %+v scholarly %+v (scholarly authors are shown even when show_author is off)", paper.Author, paper.Scholarly)
	}

	// 4. pages.json（並び順・親子は parent_slug。下書きの親は漏らさない）
	var pages headlessList[headlessPageItem]
	res = apiGet(t, env, "/api-data/pages.json")
	decodeAPI(t, res, &pages)
	expectNotContainsAny(t, "pages.json", res.Body, `"html"`, `"parent_id"`, `"id"`, "secret-parent")
	var tree []string
	for _, p := range pages.Items {
		tree = append(tree, p.Slug+"<"+p.ParentSlug)
	}
	// 並びは sort_order、タイトルの順（article.PageOrder）。
	if want := []string{"about-en<", "about<", "research<", "contact<", "theme-a<research", "theme-b<research", "visible-child<"}; !slices.Equal(tree, want) {
		t.Fatalf("pages = %v, want %v", tree, want)
	}
	if p := pages.Items[1]; p.Path != "/" || p.SortOrder != 1 || p.Excerpt != "研究室の概要" {
		t.Errorf("front page item = %+v", p)
	}
	if p := pages.Items[0]; p.Lang != "en" || p.Path != "/en/" {
		t.Errorf("english front page item = %+v", p)
	}
	if p := pages.Items[4]; p.Path != "/theme-a" || p.SortOrder != 10 {
		t.Errorf("theme-a = %+v", p)
	}

	// 5. 固定ページ1件。トップに出しているページの説明と OGP 画像はトップと同じ（サイトの説明・サイト全体の画像）。
	var about headlessPage
	res = apiGet(t, env, "/api-data/pages/about.json")
	decodeAPI(t, res, &about)
	expectNotContainsAny(t, "about.json", res.Body, `"author"`, `"category"`, `"scholarly"`)
	if !reflect.DeepEqual(about.headlessPageItem, pages.Items[1]) || about.SEO.Description != "Headless JSON 出力の検証" || about.SEO.Image.Path != "/og-image/site.png" ||
		len(about.Translations) != 1 || about.Translations[0].Slug != "about-en" || about.Translations[0].Path != "/en/" {
		t.Errorf("about = %+v", about)
	}
	var child headlessPage
	decodeAPI(t, apiGet(t, env, "/api-data/pages/theme-a.json"), &child)
	if child.ParentSlug != "research" || child.SEO.Description != "テーマAの本文" || child.SEO.Image.Path != "/og-image/theme-a.png" {
		t.Errorf("theme-a = %+v", child)
	}

	// 記事のスラッグを固定ページの URL で開く（とその逆）のは 404。
	expectStatus(t, apiGet(t, env, "/api-data/pages/first-post.json"), http.StatusNotFound)
	expectStatus(t, apiGet(t, env, "/api-data/articles/about.json"), http.StatusNotFound)
	expectStatus(t, apiGet(t, env, "/api-data/articles/first-post"), http.StatusNotFound)
}

// /api-data/* は、下書き・校閲待ち・予約投稿・ゴミ箱の記事と固定ページ、内部コメント、ユーザー ID・ユーザー名、執筆者名
// （表示しない設定のとき）、多言語対応が OFF のときの英語のコンテンツを、ライブでも書き出しでも一切出さない。
func TestHeadlessAPI_PrivacyBoundary(t *testing.T) {
	t.Parallel()
	site := newHeadlessTestSite(t, Config{BaseURL: testBaseURL}, false)
	env := site.env
	outDir := filepath.Join(t.TempDir(), "dist")
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: outDir}); err != nil {
		t.Fatalf("Export: %v", err)
	}
	live := liveAPIData(t, env)
	exported := exportedAPIData(t, outDir)
	if len(exported) != len(live) {
		t.Errorf("exported %d api-data files, live %d", len(exported), len(live))
	}
	var all strings.Builder
	for _, m := range []map[string][]byte{live, exported} {
		for p, b := range m {
			all.WriteString(p + "\n" + string(b) + "\n")
		}
	}
	combined := all.String()
	forbidden := []string{
		"SECRET_", "secret-", "draft-only-cat", "下書き専用カテゴリ",
		studentA.ID, studentA.Username, studentA.DisplayName, chief.ID, chief.Username, admin.ID,
		"first-post-en", "about-en", "First public post", "About the lab", "/en/", "Headless Test Site",
		`"markdown"`, `"tags"`, `"theme"`, `"email"`, `"user_id"`, `"author_id"`, `"parent_id"`, `"lang":"en"`,
	}
	// 記事・固定ページの内部の ID は、公開中のものも出さない（スラッグで指す）。
	for _, id := range site.ids {
		forbidden = append(forbidden, id)
	}
	for _, f := range forbidden {
		if strings.Contains(combined, f) {
			t.Errorf("api-data leaked %q", f)
		}
	}
	if email := regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`).FindString(combined); email != "" {
		t.Errorf("api-data leaked an email address %q", email)
	}
	var langs struct {
		Languages []struct{ Lang string } `json:"languages"`
	}
	if err := json.Unmarshal(live["/api-data/site.json"], &langs); err != nil || len(langs.Languages) != 1 || langs.Languages[0].Lang != "ja" {
		t.Errorf("languages with multilingual off = %+v (%v)", langs.Languages, err)
	}
	// 読者に見えないもの・英語のもの（多言語対応 OFF）は 404（JSON で返し、公開サイトの HTML の 404 ページにしない）。
	for _, p := range []string{
		"/api-data/articles/secret-draft-post.json", "/api-data/articles/secret-review-post.json",
		"/api-data/articles/secret-scheduled-post.json", "/api-data/articles/secret-trashed-post.json",
		"/api-data/articles/first-post-en.json", "/api-data/pages/secret-draft-page.json", "/api-data/pages/secret-scheduled-page.json",
		"/api-data/pages/secret-parent.json", "/api-data/pages/about-en.json", "/api-data/unknown.json",
	} {
		res := apiGet(t, env, p)
		expectStatus(t, res, http.StatusNotFound)
		if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") || strings.Contains(res.Body, "<html") {
			t.Errorf("%s: 404 is %q: %s", p, ct, res.Body)
		}
		if res.Header.Get("Access-Control-Allow-Origin") != "*" || res.Header.Get("X-Robots-Tag") != "noindex" {
			t.Errorf("%s: 404 lacks CORS/noindex headers: %v", p, res.Header)
		}
	}
	// 予約投稿は、公開日時を迎えると載る（書き出しと同じ時計で判定する）。
	env.setClock(site.now.Add(3 * time.Hour))
	expectStatus(t, apiGet(t, env, "/api-data/articles/secret-scheduled-post.json"), http.StatusOK)
}

// 著者名は、公開ページ（記事の署名）と同じ規則で同じ名前を出す（公開データだけの特別な扱いをしない）。招待の名前は公開サーバーでの
// 表示名になる。どんな名前を公開するかは名前を決めるところで決まり、出し先ごとには変えない。
func TestHeadlessAPI_AuthorMatchesPublicPage(t *testing.T) {
	t.Parallel()
	for _, show := range []bool{true, false} {
		env := newSyncEnvWith(t, Config{ShowAuthor: show}, nil)
		for slug, name := range map[string]string{"named": "共同研究者", "email": "writer@example.org"} {
			_, userID := env.syncMember(name, auth.RoleWriter)
			seedArticle(t, env.db, article.Article{Title: "研究報告", Slug: slug, AuthorID: userID,
				Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
			html := env.newClient().get("/articles/" + slug)
			expectStatus(t, html, http.StatusOK)
			shown := strings.Contains(html.Body, `<span class="author">`+name+`</span>`)
			if shown != show {
				t.Fatalf("show_author=%v %s: public page shows the author = %v", show, slug, shown)
			}
			var post headlessArticle
			decodeAPI(t, apiGet(t, env.testEnv, "/api-data/articles/"+slug+".json"), &post)
			if got := post.Author != nil && post.Author.Name == name; got != shown {
				t.Errorf("show_author=%v %s: data author = %+v, want shown=%v like the public page", show, slug, post.Author, shown)
			}
		}
	}
}

// sort=random の写真も、同じ記事データを読み直したときは並び順と ETag が変わらない。
func TestHeadlessAPI_RandomGalleryStableHTMLAndETag(t *testing.T) {
	t.Parallel()
	env := galleryEnv(t, map[string]string{"shuffle": ":::gallery tag=\"album\" sort=\"random\"\n:::\n"}, "")
	insertGalleryMedia(env, "album", 30, 1200, 1200)
	const path = "/api-data/articles/shuffle.json"
	first := apiGet(t, env, path)
	var post headlessArticle
	decodeAPI(t, first, &post)
	etag := first.Header.Get("ETag")
	if n := len(galleryAlts(post.HTML)); n != 30 || etag == "" {
		t.Fatalf("gallery has %d photos, ETag = %q", n, etag)
	}
	for i := range 5 {
		res := apiGet(t, env, path)
		var again headlessArticle
		decodeAPI(t, res, &again)
		if again.HTML != post.HTML || res.Header.Get("ETag") != etag {
			t.Fatalf("read %d: gallery = %v, ETag = %q, want %v, %q", i+2, galleryAlts(again.HTML), res.Header.Get("ETag"), galleryAlts(post.HTML), etag)
		}
	}
	expectStatus(t, apiGet(t, env, path, "If-None-Match", etag), http.StatusNotModified)
}

// /api-data/* の応答は、ほかのサイトのブラウザから読め（Access-Control-Allow-Origin: *。資格情報は許さない）、検索結果に
// 出ず（X-Robots-Tag: noindex）、公開ページと同じく CDN にキャッシュさせて ETag で再検証させる。公開サイト URL が未設定でも
// Host から URL を組み立てないため Vary: Host を付けず、url の欄を出さない。CORS の事前確認（OPTIONS）には 204 で応える。
func TestHeadlessAPI_HeadersCORSCacheAndPreflight(t *testing.T) {
	t.Parallel()
	site := newHeadlessTestSite(t, Config{}, false)
	env := site.env

	res := apiGet(t, env, "/api-data/site.json")
	expectStatus(t, res, http.StatusOK)
	h := res.Header
	if h.Get("Content-Type") != headlessContentType || h.Get("Access-Control-Allow-Origin") != "*" || h.Get("X-Robots-Tag") != "noindex" ||
		h.Get("Access-Control-Allow-Credentials") != "" || h.Get("Cache-Control") != PublicHTMLCacheControl || h.Get("ETag") == "" ||
		h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("site.json headers = %v", h)
	}
	for _, v := range h.Values("Vary") {
		if strings.Contains(v, "Host") {
			t.Errorf("site.json must not vary by Host: %v", h.Values("Vary"))
		}
	}
	if top := env.newClient().get("/"); !slices.ContainsFunc(top.Header.Values("Vary"), func(v string) bool { return strings.Contains(v, "Host") }) {
		t.Errorf("HTML pages of a site without base URL must still vary by Host: %v", top.Header.Values("Vary"))
	}
	// サイト内のリンクは path だけ（外部のリンクだけが url を持つ）。
	expectNotContainsAny(t, "site.json without base URL", res.Body, `"base_url"`, "127.0.0.1", `"url":"/`)
	var noBase headlessSite
	decodeAPI(t, res, &noBase)
	for _, m := range noBase.Menu {
		if (m.Path != "" && m.URL != "") || (m.Path == "" && m.URL != "" && m.URL != "https://example.org/") {
			t.Errorf("menu item without base URL = %+v", m)
		}
	}
	if noBase.Site.Image != (headlessLink{Path: "/og-image/site.png"}) || noBase.Languages[0].headlessLink != (headlessLink{Path: "/"}) {
		t.Errorf("site without base URL = %+v %+v", noBase.Site, noBase.Languages)
	}

	// 同じ内容なら 304（CORS のヘッダー付き）。Host が違っても同じ本文。
	notModified := apiGet(t, env, "/api-data/site.json", "If-None-Match", h.Get("ETag"))
	expectStatus(t, notModified, http.StatusNotModified)
	if notModified.Header.Get("Access-Control-Allow-Origin") != "*" || notModified.Body != "" {
		t.Errorf("304 = %v %q", notModified.Header, notModified.Body)
	}
	if other := apiGet(t, env, "/api-data/site.json", "Host", "evil.example"); other.Body != res.Body {
		t.Errorf("site.json depends on the Host header:\n%s\n%s", other.Body, res.Body)
	}

	head := apiDo(t, env, http.MethodHead, "/api-data/articles/first-post.json")
	expectStatus(t, head, http.StatusOK)
	if head.Body != "" || head.Header.Get("Access-Control-Allow-Origin") != "*" || head.Header.Get("Content-Type") != headlessContentType {
		t.Errorf("HEAD = %v %q", head.Header, head.Body)
	}

	for _, p := range []string{"/api-data/site.json", "/api-data/articles.json", "/api-data/articles/first-post.json", "/api-data/pages.json", "/api-data/pages/contact.json"} {
		pre := apiDo(t, env, http.MethodOptions, p, "Access-Control-Request-Method", "GET", "Access-Control-Request-Headers", "if-none-match")
		expectStatus(t, pre, http.StatusNoContent)
		ph := pre.Header
		if ph.Get("Access-Control-Allow-Origin") != "*" || ph.Get("Access-Control-Allow-Methods") != "GET, HEAD, OPTIONS" ||
			ph.Get("Access-Control-Allow-Headers") != "*" || ph.Get("Access-Control-Max-Age") != "86400" ||
			ph.Get("X-Robots-Tag") != "noindex" || ph.Get("Access-Control-Allow-Credentials") != "" || pre.Body != "" {
			t.Errorf("OPTIONS %s = %v %q", p, ph, pre.Body)
		}
	}
	// 書き込みは受け付けない（ほかのパスと同じく 404）。
	if post := apiDo(t, env, http.MethodPost, "/api-data/site.json"); post.StatusCode != http.StatusNotFound {
		t.Errorf("POST /api-data/site.json = %d, want 404", post.StatusCode)
	}
	// 公開ページ・ほかのパスには CORS のヘッダーを付けない。
	if top := env.newClient().get("/"); top.Header.Get("Access-Control-Allow-Origin") != "" || top.Header.Get("X-Robots-Tag") != "" {
		t.Errorf("public page got headless headers: %v", top.Header)
	}
}

// 添付資料のリンクはライブ・静的で共通で、書き出した JSON はライブの応答とバイト単位で一致する。
// JSON だけが参照する画像（固定ページのアイキャッチの srcset）も書き出す。_headers は /api-data/* に
// 公開サーバーと同じ Content-Type・CORS・検索除外を付ける。
func TestHeadlessExport_AttachmentLinksUploadsAndHeaders(t *testing.T) {
	t.Parallel()
	site := newHeadlessTestSite(t, Config{BaseURL: testBaseURL}, false)
	env := site.env
	post := seedArticle(t, env.db, article.Article{Title: "資料付き記事", Slug: "post-with-att", ContentMarkdown: "資料: [配布PDF](/attachments/att-post/download) と [下書き資料](/attachments/att-draft/download)",
		Status: article.StatusPublished, PublishedAt: &site.now})
	seedAttachmentRow(t, env, post, "att-post", "handout.pdf", []byte("PUBLIC handout"))
	seedAttachmentRow(t, env, site.ids["secret-draft-post"], "att-draft", "secret.pdf", []byte("SECRET draft pdf"))

	outDir := filepath.Join(t.TempDir(), "dist")
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: outDir}); err != nil {
		t.Fatalf("Export: %v", err)
	}
	live := apiGet(t, env, "/api-data/articles/post-with-att.json")
	expectStatus(t, live, http.StatusOK)
	expectContains(t, live.Body, `href=\"/attachments/handout.pdf\"`, `"path":"/attachments/handout.pdf"`,
		`"url":"`+testBaseURL+`/attachments/handout.pdf"`, `"filename":"att-post.pdf"`, `"mime_type":"application/pdf"`, `"size":14`)
	expectNotContainsAny(t, "post-with-att.json", live.Body, "/attachments/att-post/download", "/attachments/secret.pdf")
	exported, err := os.ReadFile(filepath.Join(outDir, "api-data", "articles", "post-with-att.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(exported) != live.Body {
		t.Errorf("post-with-att.json differs from live response\nexported: %s\nlive:     %s", exported, live.Body)
	}
	c := env.newClient()
	download := c.get("/attachments/handout.pdf")
	expectStatus(t, download, http.StatusOK)
	data, err := os.ReadFile(filepath.Join(outDir, "attachments", "handout.pdf"))
	if err != nil || download.Body != "PUBLIC handout" || string(data) != download.Body {
		t.Errorf("handout.pdf: live = %q, exported = %q, err = %v", download.Body, data, err)
	}
	// 下書きの記事の資料はリンクを書き換えず、ライブ・静的のどちらでも公開しない。
	expectContains(t, string(exported), `href=\"/attachments/att-draft/download\"`)
	expectStatus(t, c.get("/attachments/secret.pdf"), http.StatusNotFound)
	if _, err := os.Stat(filepath.Join(outDir, "attachments", "secret.pdf")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("draft attachment was exported: %v", err)
	}
	// 研究紹介のアイキャッチは公開ページの本文に出ない（og:image の 1200px だけ）が、JSON の srcset が使う全サイズを書き出す。
	for _, size := range []string{"400", "800", "1200"} {
		if _, err := os.Stat(filepath.Join(outDir, "uploads", "pg-"+size+".webp")); err != nil {
			t.Errorf("uploads/pg-%s.webp referenced only by api-data was not exported: %v", size, err)
		}
	}
	headers, err := os.ReadFile(filepath.Join(outDir, "_headers"))
	if err != nil {
		t.Fatal(err)
	}
	expectContains(t, string(headers), "\n/api-data/*\n  Content-Type: application/json; charset=utf-8\n  Access-Control-Allow-Origin: *\n  X-Robots-Tag: noindex\n")
	expectNotContainsAny(t, "_headers", string(headers), "/api-data/*.json")
}

func TestHeadlessExport_ReservedSlugAPIData(t *testing.T) {
	t.Parallel()
	for _, slug := range []string{"api-data", "API-DATA", " api-data "} {
		if !article.IsReservedPageSlug(slug) {
			t.Errorf("IsReservedPageSlug(%q) = false, want true", slug)
		}
	}

	env := newTestEnv(t)
	for _, slug := range []string{"api-data", "API-DATA"} {
		page := &article.Article{
			Title:      "API データ",
			Slug:       slug,
			Kind:       article.KindPage,
			AuthorID:   studentA.ID,
			CategoryID: 1,
		}
		err := env.server.articles.Save(page)
		if !errors.Is(err, article.ErrReservedSlug) || !errors.Is(err, article.ErrInvalid) {
			t.Errorf("Save(page slug %q) = %v, want ErrReservedSlug and ErrInvalid", slug, err)
		}
	}

	// タイトルから自動生成されるスラッグが api-data になる固定ページも拒否する
	titled := &article.Article{
		Title:      "API Data",
		Kind:       article.KindPage,
		AuthorID:   studentA.ID,
		CategoryID: 1,
	}
	if err := env.server.articles.Save(titled); !errors.Is(err, article.ErrReservedSlug) {
		t.Errorf("Save(page titled 'API Data') = %v, want ErrReservedSlug", err)
	}

	// 通常記事（post）は /articles/api-data で配信されるため保存可能
	post := &article.Article{
		Title:      "API データの記事",
		Slug:       "api-data",
		Kind:       article.KindPost,
		AuthorID:   studentA.ID,
		CategoryID: 1,
	}
	if err := env.server.articles.Save(post); err != nil {
		t.Fatalf("Save(post slug 'api-data') failed: %v", err)
	}

	// DB に直接 api-data スラッグの固定ページが投入された場合でも Export が拒否すること
	past := time.Now().Add(-time.Hour).UTC()
	if _, err := env.db.Exec(`INSERT INTO articles (id, title, slug, content_markdown, status, kind, author_id, category_id, published_at)
		VALUES ('bad-page', '予約語ページ', 'api-data-temp', '本文', ?, ?, ?, 1, ?)`,
		article.StatusPublished, article.KindPage, studentA.ID, past); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.Exec(`DELETE FROM articles WHERE id = ?`, post.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.Exec(`UPDATE articles SET slug = 'api-data' WHERE id = 'bad-page'`); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(t.TempDir(), "dist")
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: outDir}); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Errorf("Export with reserved page slug 'api-data' = %v, want reserved slug error", err)
	}
}
