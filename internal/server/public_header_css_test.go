package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
)

// headerBlock は公開ページの <header class="site-header…"> から </header> までを切り出す。
func headerBlock(t *testing.T, body string) string {
	t.Helper()
	start := strings.Index(body, `<header class="site-header`)
	if start < 0 {
		t.Fatal("page has no site header")
	}
	end := strings.Index(body[start:], "</header>")
	if end < 0 {
		t.Fatal("site header is not closed")
	}
	return body[start : start+end]
}

// TestCenteredHeaderSearchFormInHeaderTools は、ヘッダーの検索窓が、言語の切り替えの有無にかかわらずいつも .header-tools の
// 中にある（ヘッダーの形が1通りである）ことを、縦に積む centered のテーマで確かめる（再現: 以前は英語のページが無いサイトでは
// 検索窓が .header-inner の直下に、あるサイトでは .header-tools の中に出る2通りの形で、CSS も2通りの手当てが要っていた）。
func TestCenteredHeaderSearchFormInHeaderTools(t *testing.T) {
	t.Parallel()
	env, _ := newCustomThemeEnv(t, func(dir string) {
		writeTestTheme(t, dir, "centered", "センター")
		manifest := `{"name":{"ja":"センター","en":"Centered"},"description":{"ja":"説明","en":"Desc"},"color_scheme":"light","layout":{"header_style":"centered"}}`
		if err := os.WriteFile(filepath.Join(dir, "centered", "theme.json"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	env.setTheme("centered")
	seedArticle(t, env.db, article.Article{Title: "日本語の記事", Slug: "ja-post", ContentMarkdown: "本文",
		Status: article.StatusPublished, PublishedAt: ago(2 * time.Hour)})
	c := env.newClient()

	check := func(stage string, wantSwitcher bool) {
		t.Helper()
		res := c.get("/")
		expectStatus(t, res, http.StatusOK)
		header := headerBlock(t, res.Body)
		// サイト名の次は .header-tools で、検索窓はその最初の子。
		expectContains(t, header, `<header class="site-header site-header--centered">`,
			"class=\"site-title\">", "<div class=\"header-tools\">\n        <form class=\"search-form\" action=\"/search\" method=\"get\" role=\"search\">")
		for _, cls := range []string{`class="header-tools"`, `class="search-form"`} {
			if n := strings.Count(header, cls); n != 1 {
				t.Errorf("%s: header has %d %s, want 1", stage, n, cls)
			}
		}
		toolsStart := strings.Index(header, `<div class="header-tools">`)
		if strings.Index(header, `class="search-form"`) < toolsStart {
			t.Errorf("%s: the search form is outside .header-tools", stage)
		}
		toolsEnd := toolsStart + strings.Index(header[toolsStart:], "</div>")
		tools := header[toolsStart:toolsEnd]
		if got := strings.Contains(tools, `<nav class="lang-switcher"`); got != wantSwitcher {
			t.Errorf("%s: language switcher inside .header-tools = %v, want %v:\n%s", stage, got, wantSwitcher, tools)
		}
		if strings.Contains(header[toolsEnd:], "lang-switcher") {
			t.Errorf("%s: the language switcher is outside .header-tools", stage)
		}
	}
	check("without translations", false)

	// 英語のページができると、同じ .header-tools の検索窓の後に言語の切り替えが並ぶ（検索窓の位置は変わらない）。
	seedArticle(t, env.db, article.Article{ID: "en-post", Title: "English post", Slug: "en-post", ContentMarkdown: "Body",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), Lang: "en", TranslationGroupID: "en-post"})
	check("with translations", true)
}

// TestCenteredHeaderSearchFormLayout は、ヘッダーの並べ方を基本 CSS がテーマに頼らず正しく決めることを確かめる。
// （再現: 縦に積む centered では、横並び前提の .search-form { flex: 1 1 200px } の 200px が高さに効いて検索窓が約200pxに
// 伸びたため、.site-header--centered .search-form { flex: none } の対症療法を入れていた。検索窓がいつも横並びの .header-tools の
// 中にあれば、200px は幅にだけ効き、その手当ては要らない。）
func TestCenteredHeaderSearchFormLayout(t *testing.T) {
	t.Parallel()
	css := publicCSS(t)
	rule := func(sel string) string {
		t.Helper()
		body, ok := cssRuleBody(css, sel)
		if !ok {
			t.Fatalf("public.css has no %s rule", sel)
		}
		return body
	}
	// 1. 検索窓が .header-inner の直下にある形を前提にした規則と、centered の対症療法を残さない。
	for _, old := range []string{"> .search-form", ".site-header--centered .search-form"} {
		if strings.Contains(css, old) {
			t.Errorf("public.css still has %q (the search form is always inside .header-tools)", old)
		}
	}
	// 2. centered は .header-inner を縦に積み、横並びの .header-tools を幅いっぱいにして中央に寄せる。
	if body := rule(".site-header--centered .header-inner"); !strings.Contains(body, "flex-direction: column") {
		t.Errorf(".site-header--centered .header-inner must stack the title and the tools: %s", body)
	}
	if body := rule(".site-header--centered .header-tools"); !strings.Contains(body, "justify-content: center") || !strings.Contains(body, "width: 100%") {
		t.Errorf(".site-header--centered .header-tools must span the header and center the search form: %s", body)
	}
	if body := rule(".header-tools"); !strings.Contains(body, "display: flex") || strings.Contains(body, "flex-direction") {
		t.Errorf(".header-tools must lay the search form out in a row: %s", body)
	}
	if body := rule(".search-form"); !strings.Contains(body, "flex: 1 1 200px") || !strings.Contains(body, "max-width: 420px") {
		t.Errorf(".search-form must take its width inside .header-tools: %s", body)
	}
	// 3. ヘッダーの中身は本文と同じ柱（.container の --content-width）に揃える。.header-inner で最大幅を上書きしない。
	if body := rule(".container"); !strings.Contains(body, "max-width: var(--content-width)") {
		t.Errorf(".container must cap the width at --content-width: %s", body)
	}
	if body := rule(".header-inner"); strings.Contains(body, "max-width") {
		t.Errorf(".header-inner must not override the .container width (the header then leaves the column of the body): %s", body)
	}
	// 4. 検索ボタンは文字を折り返さず、入力欄に押されて縮まない（テーマごとに書き足さなくてよい）。
	if body := rule(".search-form button"); !strings.Contains(body, "white-space: nowrap") || !strings.Contains(body, "flex: none") {
		t.Errorf(".search-form button must not wrap or shrink: %s", body)
	}
}
