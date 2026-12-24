package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
)

// 静的サイトは、日本語のすべてのカテゴリのページを書き出し、記事が0件でも公開サーバーと同じ空の一覧を開ける。英語は英語の記事の
// あるカテゴリだけ。自動のナビゲーション・サイトマップ・headless の site.json は、記事のあるカテゴリだけのまま。
func TestExportWritesEmptyCategories(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL}, func(db *sqlx.DB) {
		news := seedCategory(t, db, "お知らせ", "news", "")
		seedCategory(t, db, "準備中", "soon", "")
		enOnly := seedCategory(t, db, "英語だけ", "en-only", "")
		for _, a := range []article.Article{
			{Title: "日本語の記事", Slug: "ja-post", Lang: "ja", CategoryID: news},
			{Title: "English only", Slug: "en-only-post", Lang: "en", CategoryID: enOnly},
		} {
			a.Status, a.PublishedAt = article.StatusPublished, ago(time.Hour)
			seedArticle(t, db, a)
		}
		enableMultilingual(t, db)
	})
	if err := env.server.saveSiteStructure(context.Background(), SiteStructure{
		FooterMenu: []MenuItem{{Type: MenuItemCategory, Target: "soon"}, {Type: MenuItemCategory, Target: "en-only"}},
	}); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(t.TempDir(), "dist")
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: outDir}); err != nil {
		t.Fatalf("Export: %v", err)
	}
	checkExportedLinks(t, outDir, testBaseURL)
	exported := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(exportedFile(outDir, path))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	c := env.newClient()
	const empty = "このカテゴリにはまだ記事がありません。"
	for _, slug := range []string{"soon", "en-only"} {
		expectContains(t, c.get("/categories/"+slug).Body, empty)
		expectContains(t, exported("/categories/"+slug), empty)
	}
	if _, err := os.Stat(exportedFile(outDir, "/en/categories/soon")); !os.IsNotExist(err) {
		t.Errorf("the English page of an empty category must not be exported: %v", err)
	}
	// 英語の記事があるカテゴリは、英語のメニューから英語のページへ、無いカテゴリは元のリンクのまま。
	expectContains(t, c.get("/en/").Body, `href="/en/categories/en-only"`, `href="/categories/soon"`)

	expectNotContainsAny(t, "sitemap", exported("/sitemap.xml"), "/categories/soon", testBaseURL+"/categories/en-only<")
	nav := between(t, exported("/"), `<nav class="category-nav"`, "</nav>")
	expectContains(t, nav, "/categories/news")
	expectNotContains(t, nav, "/categories/soon", "/categories/en-only")

	var site struct {
		Categories []headlessCategory `json:"categories"`
	}
	res := apiGet(t, env, "/api-data/site.json")
	decodeAPI(t, res, &site)
	var got []string
	for _, cat := range site.Categories {
		got = append(got, cat.Lang+":"+cat.Slug)
	}
	if want := []string{"ja:news", "en:en-only"}; !slices.Equal(got, want) {
		t.Errorf("categories = %v, want %v", got, want)
	}
	if exported("/api-data/site.json") != res.Body {
		t.Error("exported site.json differs from the server")
	}
}
