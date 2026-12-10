package server

import (
	"context"
	"fmt"
	"html"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
)

// exportLinkRe は書き出した HTML の中のリンク先（href と、年の絞り込みの <option value>）を取り出す。
var exportLinkRe = regexp.MustCompile(`(?:href|value)="([^"]*)"`)

// checkExportedLinks は outDir に書き出したすべての HTML の、サイト内へのリンク（base で始まる絶対 URL を含む）が、
// 静的ホスティングでそのまま開ける書き出し済みのファイルを指すことを確かめる。静的ホスティングはクエリを読まないため、
// 版を表すだけの静的アセット（/static/...?v=）のほかはクエリ付きのリンクも誤りとする。調べたリンクの数を返す。
func checkExportedLinks(t *testing.T, outDir, base string) int {
	t.Helper()
	links := 0
	err := filepath.WalkDir(outDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".html" {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(outDir, p)
		for _, m := range exportLinkRe.FindAllStringSubmatch(string(data), -1) {
			raw := html.UnescapeString(m[1])
			raw = strings.TrimPrefix(raw, base)
			if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
				continue
			}
			raw, _, _ = strings.Cut(raw, "#")
			urlPath, query, _ := strings.Cut(raw, "?")
			if query != "" && !strings.HasPrefix(urlPath, "/static/") {
				t.Errorf("%s links to %q, a query that static hosting ignores", rel, m[1])
				continue
			}
			decoded, err := url.PathUnescape(urlPath)
			if err != nil {
				t.Errorf("%s links to an undecodable path %q", rel, m[1])
				continue
			}
			links++
			if _, err := os.Stat(exportedFile(outDir, decoded)); err != nil {
				t.Errorf("%s links to %q, which was not exported", rel, m[1])
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return links
}

// newMultilingualExportEnv は、英語の記事があるカテゴリ（news）、日本語の記事だけのカテゴリ（jaonly）、英語の記事だけの
// カテゴリ（enonly）と、2つの年の記事、日英の固定ページを持つ多言語のサイトを起動する。
func newMultilingualExportEnv(t *testing.T) *testEnv {
	t.Helper()
	return newTestEnvWith(t, Config{BaseURL: testBaseURL, SiteName: "多言語の書き出し"}, func(db *sqlx.DB) {
		seedCategory(t, db, "未分類", "uncategorized", "")
		news := seedCategory(t, db, "お知らせ", "news", "")
		jaOnly := seedCategory(t, db, "日本語だけ", "jaonly", "")
		enOnly := seedCategory(t, db, "英語だけ", "enonly", "")
		at := func(year int, month time.Month) *time.Time {
			d := time.Date(year, month, 10, 3, 0, 0, 0, time.UTC)
			return &d
		}
		posts := []article.Article{
			{Title: "日本語のお知らせ2024", Slug: "ja-news-2024", CategoryID: news, Lang: "ja", PublishedAt: at(2024, 6)},
			{Title: "日本語のお知らせ2025", Slug: "ja-news-2025", CategoryID: news, Lang: "ja", PublishedAt: at(2025, 6)},
			{Title: "日本語だけの記事", Slug: "ja-only-post", CategoryID: jaOnly, Lang: "ja", PublishedAt: at(2025, 7)},
			{Title: "English news 2025", Slug: "en-news-2025", CategoryID: news, Lang: "en", PublishedAt: at(2025, 8)},
			{Title: "English only post", Slug: "en-only-post", CategoryID: enOnly, Lang: "en", PublishedAt: at(2024, 9)},
		}
		for _, a := range posts {
			a.ContentMarkdown, a.Status = a.Title+"の本文。", article.StatusPublished
			seedArticle(t, db, a)
		}
		seedPage(t, db, article.Article{Title: "このサイトについて", Slug: "about", Lang: "ja", TranslationGroupID: "g-about",
			ContentMarkdown: "紹介。", Status: article.StatusPublished, PublishedAt: at(2024, 1)})
		seedPage(t, db, article.Article{Title: "About", Slug: "about-en", Lang: "en", TranslationGroupID: "g-about",
			ContentMarkdown: "About us.", Status: article.StatusPublished, PublishedAt: at(2024, 1)})
	})
}

// 多言語のサイトを書き出したとき、どのページのリンク（ナビゲーションのカテゴリ・言語の切り替え・hreflang・記事の一覧の
// 絞り込み）も書き出したファイルを指し、カテゴリページはその言語の公開記事があるものだけを書き出す。
func TestServerExport_MultilingualLinksResolve(t *testing.T) {
	t.Parallel()
	env := newMultilingualExportEnv(t)
	outDir := filepath.Join(t.TempDir(), "dist")
	rep, err := env.server.Export(context.Background(), ExportOptions{OutDir: outDir})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	for _, u := range []string{"/categories/news", "/categories/jaonly", "/en/categories/news", "/en/categories/enonly", "/en/about-en"} {
		if _, err := os.Stat(exportedFile(outDir, u)); err != nil {
			t.Errorf("%s was not exported: %v", u, err)
		}
	}
	// その言語の公開記事が無いカテゴリのページは書き出さない（公開サーバーでも、そのページへのリンクを出さない）。
	for _, u := range []string{"/en/categories/jaonly", "/categories/enonly"} {
		if _, err := os.Stat(exportedFile(outDir, u)); !os.IsNotExist(err) {
			t.Errorf("%s was exported: %v", u, err)
		}
	}
	if n := checkExportedLinks(t, outDir, testBaseURL); n < 50 {
		t.Errorf("checked %d links, want at least 50", n)
	}
	if n := len(filesIn(t, outDir)); n != rep.FilesCount+rep.PagesCount {
		t.Errorf("exported %d files, report says %d files + %d pages", n, rep.FilesCount, rep.PagesCount)
	}

	// 静的な記事の一覧は、効かないクエリの絞り込みを出さず、カテゴリは書き出したカテゴリページへ案内する。
	list, err := os.ReadFile(exportedFile(outDir, "/articles"))
	if err != nil {
		t.Fatal(err)
	}
	expectContains(t, string(list), `href="/categories/news"`, `href="/categories/jaonly"`)
	expectNotContainsAny(t, "static articles list", string(list), `?year=`, `?category=`, `id="year-filter"`, `href="/categories/enonly"`)
	enList, err := os.ReadFile(exportedFile(outDir, "/en/articles"))
	if err != nil {
		t.Fatal(err)
	}
	expectContains(t, string(enList), `href="/en/categories/news"`, `href="/en/categories/enonly"`)
	expectNotContainsAny(t, "static English articles list", string(enList), `?year=`, `?category=`, `href="/en/categories/jaonly"`)

	// 公開サーバーの記事の一覧は、今までどおりクエリで年・カテゴリを組み合わせて絞り込める。
	res := env.newClient().get("/articles")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `id="year-filter"`, `value="/articles?year=2025"`, `href="/articles?category=news"`)
}

// カテゴリページの言語の切り替えと hreflang は、そのカテゴリにその言語の公開記事があるときだけ相手の言語のページを指す
// （静的エクスポートが書き出すカテゴリページと同じ条件）。ナビゲーションのカテゴリも表示言語の公開記事があるものだけ。
func TestPublicCategoryLanguageAlternatesFollowPosts(t *testing.T) {
	t.Parallel()
	env := newMultilingualExportEnv(t)
	c := env.newClient()

	both := c.get("/categories/news")
	expectStatus(t, both, http.StatusOK)
	expectContains(t, both.Body,
		`<link rel="alternate" hreflang="en" href="`+testBaseURL+`/en/categories/news">`,
		`<a href="/en/categories/news" class="lang-switcher-link" hreflang="en"`)

	jaOnly := c.get("/categories/jaonly")
	expectStatus(t, jaOnly, http.StatusOK)
	expectContains(t, jaOnly.Body, `<span class="lang-switcher-disabled" title="Not available in EN">EN</span>`)
	expectNotContainsAny(t, "Japanese-only category", jaOnly.Body, `/en/categories/jaonly`)

	enOnly := c.get("/en/categories/enonly")
	expectStatus(t, enOnly, http.StatusOK)
	expectContains(t, enOnly.Body, `<span class="lang-switcher-disabled" title="Not available in JA">JA</span>`)
	expectNotContainsAny(t, "English-only category", enOnly.Body, `"/categories/enonly"`, testBaseURL+`/categories/enonly"`)

	// 英語のナビゲーションに、英語の記事が無いカテゴリを出さない（日本語も同じ）。
	enTop := c.get("/en/")
	expectStatus(t, enTop, http.StatusOK)
	expectContains(t, enTop.Body, `href="/en/categories/news"`, `href="/en/categories/enonly"`)
	expectNotContainsAny(t, "English navigation", enTop.Body, `href="/en/categories/jaonly"`)
	jaTop := c.get("/")
	expectStatus(t, jaTop, http.StatusOK)
	expectNotContainsAny(t, "Japanese navigation", jaTop.Body, `href="/categories/enonly"`)
}

// トップの固定ページと同じ翻訳グループに英語の「記事」があっても、英語のトップは固定ページの英語版が無いものとして
// 新着記事を出し、静的エクスポートは英語のトップのページ送り（/en/page/N）を転送（302）なしに書き出せる。
func TestServerExport_EnglishFrontIgnoresPostInFrontGroup(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL, SiteName: "トップの書き出し"}, func(db *sqlx.DB) {
		seedCategory(t, db, "未分類", "uncategorized", "")
		seedPage(t, db, article.Article{Title: "ようこそ", Slug: "welcome", Lang: "ja", TranslationGroupID: "g-front",
			ContentMarkdown: "ようこそ。", Status: article.StatusPublished, PublishedAt: ago(48 * time.Hour)})
		seedArticle(t, db, article.Article{Title: "Welcome post", Slug: "welcome-post", Lang: "en", TranslationGroupID: "g-front",
			ContentMarkdown: "A post, not a page.", Status: article.StatusPublished, PublishedAt: ago(47 * time.Hour)})
		for i := 1; i <= publicPerPage+1; i++ {
			seedArticle(t, db, article.Article{Title: fmt.Sprintf("English %02d", i), Slug: fmt.Sprintf("english-%02d", i), Lang: "en",
				ContentMarkdown: "Body.", Status: article.StatusPublished, PublishedAt: ago(time.Duration(i) * time.Hour)})
		}
	})
	if err := env.server.saveSiteStructure(context.Background(), SiteStructure{FrontPage: "welcome"}); err != nil {
		t.Fatal(err)
	}
	c := env.newClient()
	enTop := c.get("/en/")
	expectStatus(t, enTop, http.StatusOK)
	expectContains(t, enTop.Body, `href="/en/page/2" rel="next"`)
	expectStatus(t, c.get("/en/page/2"), http.StatusOK)

	outDir := filepath.Join(t.TempDir(), "dist")
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: outDir}); err != nil {
		t.Fatalf("Export: %v", err)
	}
	if _, err := os.Stat(exportedFile(outDir, "/en/page/2")); err != nil {
		t.Errorf("/en/page/2 was not exported: %v", err)
	}
	if _, err := os.Stat(exportedFile(outDir, "/page/2")); !os.IsNotExist(err) {
		t.Errorf("/page/2 was exported for a site with a front page: %v", err)
	}
	checkExportedLinks(t, outDir, testBaseURL)
}

// 書き出しの途中で公開日時を迎えた予約投稿は、書き出しを始めた時刻で決めたとおり、どのページにも載せない
// （一覧だけに載って、書き出していない記事ページへのリンクにならない）。
func TestServerExport_UsesStartTimeForAllPages(t *testing.T) {
	t.Parallel()
	start := time.Now().UTC().Truncate(time.Second)
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL, SiteName: "時刻の書き出し"}, func(db *sqlx.DB) {
		seedCategory(t, db, "未分類", "uncategorized", "")
		news := seedCategory(t, db, "お知らせ", "news", "")
		seedArticle(t, db, article.Article{Title: "公開済みの記事", Slug: "published", CategoryID: news, ContentMarkdown: "公開済み。",
			Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
		scheduled := start.Add(30 * time.Minute)
		seedArticle(t, db, article.Article{Title: "途中で公開日時を迎える記事", Slug: "scheduled", CategoryID: news, ContentMarkdown: "予約。",
			Status: article.StatusPublished, PublishedAt: &scheduled})
	})
	// 書き出しを始めた時刻を start に決め、サーバーの時計は予約投稿の公開日時を過ぎた時刻にする（書き出しの途中で
	// 公開日時を迎えた状態）。書き出しを始めた時刻ではなく、その時々の時計で記事を選ぶページがあれば、予約投稿が載る。
	env.server.setNow(func() time.Time { return start.Add(time.Hour) })
	onCleanup(t, func() { env.server.setNow(nil) })

	outDir := filepath.Join(t.TempDir(), "dist")
	ctx := context.WithValue(context.Background(), exportNowKey{}, start)
	if _, err := env.server.Export(ctx, ExportOptions{OutDir: outDir}); err != nil {
		t.Fatalf("Export: %v", err)
	}
	if _, err := os.Stat(exportedFile(outDir, "/articles/scheduled")); !os.IsNotExist(err) {
		t.Fatalf("/articles/scheduled was exported: %v", err)
	}
	for _, u := range []string{"/", "/articles", "/categories/news"} {
		data, err := os.ReadFile(exportedFile(outDir, u))
		if err != nil {
			t.Fatal(err)
		}
		expectContains(t, string(data), "公開済みの記事")
		expectNotContainsAny(t, u, string(data), "途中で公開日時を迎える記事", "/articles/scheduled")
	}
	index, err := os.ReadFile(filepath.Join(outDir, "search-index.json"))
	if err != nil {
		t.Fatal(err)
	}
	expectNotContainsAny(t, "search index", string(index), "/articles/scheduled")
	// フィード・サイトマップ・llms も、エクスポートを始めた時刻で記事を選ぶ（途中で公開日時を迎えた予約記事を載せない）。
	for _, f := range []string{"feed.xml", "sitemap.xml", "llms.txt", "llms-full.txt"} {
		data, err := os.ReadFile(filepath.Join(outDir, f))
		if err != nil {
			t.Fatal(err)
		}
		expectContains(t, string(data), "published")
		expectNotContainsAny(t, f, string(data), "途中で公開日時を迎える記事", "/articles/scheduled")
	}
	checkExportedLinks(t, outDir, testBaseURL)
}

// 静的ホスティング向けの _headers は、公開サーバーと同じく、カスタムテーマのファイルとアップロードした画像を直接
// 開いたときに sandbox の CSP を付ける。
func TestServerExport_HeadersSandboxAssets(t *testing.T) {
	t.Parallel()
	env := newPagedExportEnv(t, testBaseURL)
	outDir := filepath.Join(t.TempDir(), "dist")
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: outDir}); err != nil {
		t.Fatalf("Export: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(outDir, "_headers"))
	if err != nil {
		t.Fatal(err)
	}
	expectContains(t, string(data),
		"\n"+CustomThemeURLPrefix+"*\n  Content-Security-Policy: "+customThemeAssetCSP+"\n",
		"\n"+UploadURLPrefix+"*\n  Content-Security-Policy: "+uploadCSP+"\n",
	)
}

// サイトマップは、その言語の公開記事があるカテゴリページだけを載せ（静的エクスポートが書き出すものと同じ
// publicCategoriesByLang）、言語の候補（hreflang）もある言語のカテゴリページだけを指す。書き出したサイトマップの
// URL は、どれも書き出したファイルで開ける。多言語対応が OFF なら英語のカテゴリページを載せない。
func TestSitemapCategoryPagesMatchExport(t *testing.T) {
	t.Parallel()
	env := newMultilingualExportEnv(t)
	outDir := filepath.Join(t.TempDir(), "dist")
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: outDir}); err != nil {
		t.Fatalf("Export: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(outDir, "sitemap.xml"))
	if err != nil {
		t.Fatal(err)
	}
	sitemap := string(b)
	expectContains(t, sitemap,
		"<loc>"+testBaseURL+"/categories/news</loc>", "<loc>"+testBaseURL+"/en/categories/news</loc>",
		"<loc>"+testBaseURL+"/categories/jaonly</loc>", "<loc>"+testBaseURL+"/en/categories/enonly</loc>",
		`<xhtml:link rel="alternate" hreflang="en" href="`+testBaseURL+`/en/categories/news"></xhtml:link>`)
	expectNotContainsAny(t, "sitemap", sitemap, testBaseURL+"/en/categories/jaonly<", testBaseURL+"/categories/enonly<",
		`href="`+testBaseURL+`/en/categories/jaonly"`, `href="`+testBaseURL+`/categories/enonly"`)
	urls := regexp.MustCompile(`(?:<loc>|href=")`+regexp.QuoteMeta(testBaseURL)+`([^<"]*)`).FindAllStringSubmatch(sitemap, -1)
	if len(urls) < 10 {
		t.Fatalf("sitemap lists %d URLs, want at least 10:\n%s", len(urls), sitemap)
	}
	for _, m := range urls {
		if _, err := os.Stat(exportedFile(outDir, m[1])); err != nil {
			t.Errorf("sitemap URL %s was not exported: %v", m[1], err)
		}
	}

	if err := env.server.putSetting(settingMultilingualEnabled, "false"); err != nil {
		t.Fatal(err)
	}
	res := env.newClient().get("/sitemap.xml")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, "<loc>"+testBaseURL+"/categories/news</loc>", "<loc>"+testBaseURL+"/categories/jaonly</loc>")
	expectNotContainsAny(t, "sitemap with multilingual off", res.Body, testBaseURL+"/en/", "/categories/enonly")
}
