package server

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
)

// 「記事の一覧」のセクションに入れた見出し（title・title_en）は、固定ページをトップにしたトップ（front.html）にも、
// 記事の一覧のトップ（index.html。一覧だけのときと複数セクションのとき、2ページ目以降も）にも出る。
// 英語表示は title_en → title → 既定、日本語表示は title → 既定。静的書き出しも同じ結果になる。
// 2ページ目以降のブラウザのタブ名（<title>）は、最初の記事の一覧の見出しと同じ言葉になる。
func TestArticleListSectionHeading(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL, SiteName: "見出しのサイト"}, func(db *sqlx.DB) {
		seedCategory(t, db, "未分類", "uncategorized", "")
		seedPage(t, db, article.Article{Title: "ようこそ", Slug: "welcome", Lang: "ja", TranslationGroupID: "g-front",
			ContentMarkdown: "ようこそ。", Status: article.StatusPublished, PublishedAt: ago(48 * time.Hour)})
		seedPage(t, db, article.Article{Title: "Welcome", Slug: "welcome-en", Lang: "en", TranslationGroupID: "g-front",
			ContentMarkdown: "Welcome.", Status: article.StatusPublished, PublishedAt: ago(48 * time.Hour)})
		for i := 1; i <= publicPerPage+1; i++ {
			for _, lang := range []string{"ja", "en"} {
				seedArticle(t, db, article.Article{Title: fmt.Sprintf("%s %02d", lang, i), Slug: fmt.Sprintf("%s-%02d", lang, i), Lang: lang,
					ContentMarkdown: "Body.", Status: article.StatusPublished, PublishedAt: ago(time.Duration(i) * time.Hour)})
			}
		}
	})
	const (
		frontHeading = `<h2 id="front-news-title" class="page-title">%s</h2>`
		indexHeading = `<h1 class="page-title">%s</h1>`
		jaTabTitle   = `<title>%s（2ページ目） | 見出しのサイト</title>`
		enTabTitle   = `<title>%s (Page 2) | 見出しのサイト</title>`
	)
	layouts := []struct {
		name      string
		frontPage string
		others    []FrontSection // 記事の一覧の前に置くセクション
		after     []FrontSection // 後に置くセクション
		heading   string
		defaultEn string
		pages     []string // 日本語の URL。英語は /en を前に付ける
	}{
		{"固定ページのトップ", "welcome", nil, nil, frontHeading, "Latest News", []string{"/"}},
		{"記事の一覧だけのトップ", "", nil, nil, indexHeading, "Latest Articles", []string{"/", "/page/2"}},
		{"複数セクションのトップ", "", []FrontSection{{Type: FrontSectionGallery}}, nil, indexHeading, "Latest Articles", []string{"/", "/page/2"}},
		{"記事の一覧が2つのトップ", "", nil, []FrontSection{{Type: FrontSectionArticleList, Title: "後の一覧", TitleEn: "Second list"}},
			indexHeading, "Latest Articles", []string{"/", "/page/2"}},
	}
	titles := []struct {
		name, title, titleEn string
		wantJa, wantEn       string // 空は既定の見出し
	}{
		{name: "入力なし"},
		{name: "日本語だけ", title: "お知らせ", wantJa: "お知らせ", wantEn: "お知らせ"},
		{name: "英語だけ", titleEn: "Lab News", wantEn: "Lab News"},
		{name: "日英とも", title: "お知らせ", titleEn: "Lab News", wantJa: "お知らせ", wantEn: "Lab News"},
		{name: "記号", title: "研究<&>記録", wantJa: "研究&lt;&amp;&gt;記録", wantEn: "研究&lt;&amp;&gt;記録"},
	}
	or := func(value, fallback string) string {
		if value != "" {
			return value
		}
		return fallback
	}
	c := env.newClient()
	for _, layout := range layouts {
		for _, title := range titles {
			t.Run(layout.name+"/"+title.name, func(t *testing.T) {
				sections := append(append([]FrontSection{}, layout.others...),
					FrontSection{Type: FrontSectionArticleList, Title: title.title, TitleEn: title.titleEn})
				sections = append(sections, layout.after...)
				if err := env.server.saveSiteStructure(context.Background(), SiteStructure{FrontPage: layout.frontPage, FrontSections: sections}); err != nil {
					t.Fatal(err)
				}
				outDir := filepath.Join(t.TempDir(), "dist")
				if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: outDir}); err != nil {
					t.Fatalf("Export: %v", err)
				}
				wantJa, wantEn := or(title.wantJa, "新着記事"), or(title.wantEn, layout.defaultEn)
				want := map[string]struct{ heading, tabTitle string }{
					"":    {fmt.Sprintf(layout.heading, wantJa), fmt.Sprintf(jaTabTitle, wantJa)},
					"/en": {fmt.Sprintf(layout.heading, wantEn), fmt.Sprintf(enTabTitle, wantEn)},
				}
				for prefix, w := range want {
					for _, page := range layout.pages {
						wants := []string{w.heading}
						if page == "/page/2" {
							wants = append(wants, w.tabTitle)
						}
						path := prefix + page
						res := c.get(path)
						expectStatus(t, res, http.StatusOK)
						expectContains(t, res.Body, wants...)
						exported, err := os.ReadFile(exportedFile(outDir, path))
						if err != nil {
							t.Fatalf("read exported %s: %v", path, err)
						}
						expectContains(t, string(exported), wants...)
					}
				}
			})
		}
	}
	// 記事の一覧が無いトップの2ページ目のタブ名は、既定の言葉。
	if err := env.server.saveSiteStructure(context.Background(), SiteStructure{FrontSections: []FrontSection{{Type: FrontSectionGallery}}}); err != nil {
		t.Fatal(err)
	}
	expectContains(t, c.get("/page/2").Body, fmt.Sprintf(jaTabTitle, "新着記事"))
	expectContains(t, c.get("/en/page/2").Body, fmt.Sprintf(enTabTitle, "Latest Articles"))
}

// 設定画面の見出し欄は、日本語の欄にも英語の欄と同じように、空のときに出る既定の言葉を placeholder で示す。
// 管理画面の表示言語によらず、日本語の欄は日本語の既定の言葉、英語の欄は英語の既定の言葉。
func TestStructureSectionTitlePlaceholders(t *testing.T) {
	t.Parallel()
	env := newPagesEnv(t, Config{})
	if err := env.server.putSetting(settingMultilingualEnabled, "1"); err != nil {
		t.Fatal(err)
	}
	if err := env.server.saveSiteStructure(context.Background(), SiteStructure{
		FrontSections: []FrontSection{{Type: FrontSectionGallery}, {Type: FrontSectionArticleList}},
	}); err != nil {
		t.Fatal(err)
	}
	adm := env.loggedIn(admin)
	check := func() {
		t.Helper()
		res := adm.get("/admin/settings/structure")
		expectStatus(t, res, http.StatusOK)
		expectContains(t, res.Body,
			`name="section_title" value="" placeholder="フォトギャラリー" data-article-placeholder="新着記事" data-gallery-placeholder="フォトギャラリー"`,
			`name="section_title" value="" placeholder="新着記事" data-article-placeholder="新着記事" data-gallery-placeholder="フォトギャラリー"`,
			`name="section_title_en" value="" placeholder="Photo Gallery" data-article-placeholder="Latest Articles" data-gallery-placeholder="Photo Gallery"`,
			`name="section_title_en" value="" placeholder="Latest Articles" data-article-placeholder="Latest Articles" data-gallery-placeholder="Photo Gallery"`,
		)
	}
	check()
	adm.useEnglish()
	check()
}
