package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
)

// サイト構成（メニュー・フッター・トップのボタン）がリンクするカテゴリは、記事が0件でも静的に書き出し、公開サーバーと同じ
// 空の一覧を開ける。headless の site.json の categories も同じ一覧にする。英語の0件のカテゴリページは増やさず、
// リンクの無い0件のカテゴリはページを作らない。自動のナビゲーションとサイトマップは記事のあるカテゴリだけのまま。
func TestExportWritesLinkedEmptyCategories(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL, SiteName: "0件のカテゴリ"}, func(db *sqlx.DB) {
		uncategorized := seedCategory(t, db, "未分類", "uncategorized", "")
		seedCategory(t, db, "メニュー", "in-menu", "")
		seedCategory(t, db, "子メニュー", "in-submenu", "")
		seedCategory(t, db, "フッター", "in-footer", "")
		seedCategory(t, db, "主ボタン", "in-button", "")
		seedCategory(t, db, "副ボタン", "in-secondary", "")
		seedCategory(t, db, "写真のリンク", "in-gallery", "")
		seedCategory(t, db, "リンクなし", "unlinked", "")
		// 日本語の記事が無く英語の記事だけのカテゴリ。
		enOnly := seedCategory(t, db, "英語だけ", "en-only", "")
		for _, a := range []article.Article{
			{Title: "English only", Slug: "en-only-post", Lang: "en", CategoryID: enOnly},
			{Title: "日本語の記事", Slug: "ja-post", Lang: "ja", CategoryID: uncategorized},
		} {
			a.Status, a.PublishedAt = article.StatusPublished, ago(time.Hour)
			seedArticle(t, db, a)
		}
		seedPage(t, db, article.Article{Title: "ようこそ", Slug: "welcome", Lang: "ja", TranslationGroupID: "g-front",
			ContentMarkdown: "ようこそ。", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
		enableMultilingual(t, db)
	})
	if err := env.server.saveSiteStructure(context.Background(), SiteStructure{
		FrontPage: "welcome",
		Menu: []MenuItem{
			{Type: MenuItemCategory, Target: "in-menu"},
			{Type: MenuItemGroup, Label: "案内", Children: []MenuItem{{Type: MenuItemCategory, Target: "in-submenu"}}},
			{Type: MenuItemCategory, Target: "en-only"},
		},
		FooterMenu: []MenuItem{{Type: MenuItemURL, Label: "フッター", Target: "/categories/in-footer"}},
		FrontSections: []FrontSection{
			{Type: FrontSectionHero, LinkURL: "/categories/in-button", SecondaryURL: "/categories/in-secondary"},
			{Type: FrontSectionGallery, LinkURL: "/categories/in-gallery"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(t.TempDir(), "dist")
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: outDir}); err != nil {
		t.Fatalf("Export: %v", err)
	}

	c := env.newClient()
	const empty = "このカテゴリにはまだ記事がありません。"
	linked := []string{"in-menu", "in-submenu", "in-footer", "in-button", "in-secondary", "in-gallery", "en-only"}
	for _, slug := range linked {
		res := c.get("/categories/" + slug)
		expectStatus(t, res, http.StatusOK)
		expectContains(t, res.Body, empty)
		data, err := os.ReadFile(exportedFile(outDir, "/categories/"+slug))
		if err != nil {
			t.Errorf("linked category %s was not exported: %v", slug, err)
			continue
		}
		expectContains(t, string(data), empty)
	}
	checkExportedLinks(t, outDir, testBaseURL)
	for _, path := range []string{"/categories/unlinked", "/en/categories/in-menu", "/en/categories/in-footer"} {
		if _, err := os.Stat(exportedFile(outDir, path)); !os.IsNotExist(err) {
			t.Errorf("%s must not be exported: %v", path, err)
		}
	}
	// 英語の記事があるカテゴリは、英語のメニューから英語のページへ、無いカテゴリは元のリンクのまま。
	expectContains(t, c.get("/en/").Body, `href="/en/categories/en-only"`, `href="/categories/in-menu"`)

	sitemap, err := os.ReadFile(filepath.Join(outDir, "sitemap.xml"))
	if err != nil {
		t.Fatal(err)
	}
	expectNotContainsAny(t, "sitemap", string(sitemap), "/categories/in-", "/categories/unlinked", testBaseURL+"/categories/en-only<")

	var site struct {
		Schema     int                `json:"schema"`
		Categories []headlessCategory `json:"categories"`
	}
	res := apiGet(t, env, "/api-data/site.json")
	decodeAPI(t, res, &site)
	var got []string
	for _, cat := range site.Categories {
		got = append(got, cat.Lang+":"+cat.Slug)
	}
	want := []string{"ja:uncategorized", "ja:in-menu", "ja:in-submenu", "ja:in-footer", "ja:in-button", "ja:in-secondary", "ja:in-gallery", "ja:en-only", "en:en-only"}
	if site.Schema != headlessSchema || !slices.Equal(got, want) {
		t.Errorf("schema = %d, categories = %v, want %v", site.Schema, got, want)
	}
	exported, err := os.ReadFile(exportedFile(outDir, "/api-data/site.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(exported) != res.Body {
		t.Errorf("exported site.json differs from the server:\n%s\n%s", exported, res.Body)
	}
}

// 自動で出るカテゴリのナビゲーション（メニューを作っていないサイト）は、フッターがリンクしていても記事のあるカテゴリだけを並べる。
func TestExportLinkedEmptyCategoryStaysOutOfAutoNavigation(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL}, func(db *sqlx.DB) {
		news := seedCategory(t, db, "お知らせ", "news", "")
		seedCategory(t, db, "準備中", "soon", "")
		seedArticle(t, db, article.Article{Title: "記事", Slug: "post", CategoryID: news, Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	})
	if err := env.server.saveSiteStructure(context.Background(), SiteStructure{
		FooterMenu: []MenuItem{{Type: MenuItemCategory, Target: "soon"}},
	}); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(t.TempDir(), "dist")
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: outDir}); err != nil {
		t.Fatalf("Export: %v", err)
	}
	checkExportedLinks(t, outDir, testBaseURL)
	top, err := os.ReadFile(exportedFile(outDir, "/"))
	if err != nil {
		t.Fatal(err)
	}
	_, nav, ok := strings.Cut(string(top), `<nav class="category-nav"`)
	if !ok {
		t.Fatal("category navigation not found")
	}
	nav, _, _ = strings.Cut(nav, "</nav>")
	expectContains(t, nav, `/categories/news`)
	expectNotContains(t, nav, `/categories/soon`)
}
