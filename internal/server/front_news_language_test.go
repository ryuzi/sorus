package server

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
)

// newsTitlePattern は記事のカード1枚につき1回、題名（.card-title のリンクの文字）を取り出す。
var newsTitlePattern = regexp.MustCompile(`<h2 class="card-title"><a href="[^"]*">([^<]*)</a>`)

// frontNewsTitles はトップの新着記事の欄に並ぶ記事のタイトルを、並んでいる順に返す。欄が無ければ空。
func frontNewsTitles(body string) []string {
	_, news, ok := strings.Cut(body, `<section class="front-news"`)
	if !ok {
		return nil
	}
	news, _, _ = strings.Cut(news, "</section>")
	var titles []string
	for _, card := range newsTitlePattern.FindAllStringSubmatch(news, -1) {
		titles = append(titles, card[1])
	}
	return titles
}

// seedFrontNewsSite は固定ページをトップにした日英のサイトを作る。日本語と英語の記事は公開日時が交互に並び、
// 言語で絞らずに新しい順の6件を取ると両方の言語が混ざる。偶数番目の記事は「ニュース」カテゴリ。
func seedFrontNewsSite(t *testing.T, langs ...string) *testEnv {
	t.Helper()
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL}, nil)
	enableMultilingual(t, env.db)
	news := seedCategory(t, env.db, "ニュース", "news", "")
	seedPage(t, env.db, article.Article{Title: "home", Slug: "home", TranslationGroupID: "home", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	seedPage(t, env.db, article.Article{Title: "home-en", Slug: "home-en", Lang: "en", TranslationGroupID: "home", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	for i := 1; i <= 8; i++ {
		for j, lang := range langs {
			title := fmt.Sprintf("%s-news-%02d", lang, i)
			a := article.Article{Title: title, Slug: title, Lang: lang, Status: article.StatusPublished,
				PublishedAt: ago(time.Duration(i)*time.Hour + time.Duration(j)*time.Minute)}
			// "blank" は言語が空の記事にする記事。保存は ja か en だけのため、あとで直接空にする。
			if lang == "blank" {
				a.Lang = "ja"
			}
			if i%2 == 0 {
				a.CategoryID = news
			}
			seedArticle(t, env.db, a)
		}
	}
	setSettingForTest(t, env.db, settingFrontPage, "home")
	return env
}

func newsTitles(lang string, numbers ...int) []string {
	titles := make([]string, len(numbers))
	for i, n := range numbers {
		titles[i] = fmt.Sprintf("%s-news-%02d", lang, n)
	}
	return titles
}

func expectFrontNews(t *testing.T, label, body string, want []string) {
	t.Helper()
	if got := frontNewsTitles(body); !slices.Equal(got, want) {
		t.Errorf("%s news = %v, want %v", label, got, want)
	}
}

// どのトップの新着記事も、カテゴリの指定の有無によらず、表示中の言語の記事だけを新しい順に6件まで並べる。
// 静的な書き出しのトップも同じ。
func TestFrontNewsListsOnlyDisplayedLanguage(t *testing.T) {
	t.Parallel()
	env := seedFrontNewsSite(t, "ja", "en")
	c := env.newClient()
	for _, tc := range []struct {
		name, sections string
		numbers        []int
	}{
		{"全カテゴリ", `[{"type":"article_list"}]`, []int{1, 2, 3, 4, 5, 6}},
		{"カテゴリ指定", `[{"type":"article_list","article_tag":"news"}]`, []int{2, 4, 6, 8}},
	} {
		setSettingForTest(t, env.db, settingFrontSections, tc.sections)
		dist := t.TempDir()
		if _, err := env.server.Export(t.Context(), ExportOptions{OutDir: dist}); err != nil {
			t.Fatal(err)
		}
		for _, top := range []struct{ lang, path, file string }{
			{"ja", "/", "index.html"}, {"en", "/en/", "en/index.html"},
		} {
			res := c.get(top.path)
			expectStatus(t, res, http.StatusOK)
			expectFrontNews(t, tc.name+" "+top.path, res.Body, newsTitles(top.lang, tc.numbers...))
			exported, err := os.ReadFile(filepath.Join(dist, filepath.FromSlash(top.file)))
			if err != nil {
				t.Fatal(err)
			}
			expectFrontNews(t, tc.name+" export "+top.file, string(exported), newsTitles(top.lang, tc.numbers...))
		}
	}
}

// 多言語対応を OFF にしたサイトのトップは、記事の一覧ページと同じく英語の記事を並べない。
func TestFrontNewsWithoutMultilingualMatchesArticleList(t *testing.T) {
	t.Parallel()
	env := seedFrontNewsSite(t, "ja", "en")
	setSettingForTest(t, env.db, settingMultilingualEnabled, "0")
	c := env.newClient()
	res := c.get("/")
	expectStatus(t, res, http.StatusOK)
	expectFrontNews(t, "multilingual off", res.Body, newsTitles("ja", 1, 2, 3, 4, 5, 6))
	list := c.get("/articles")
	expectStatus(t, list, http.StatusOK)
	expectNotContainsAny(t, "article list", list.Body, "en-news-")
}

// 言語が空の記事は日本語の記事として並べ、英語の記事が無い英語のトップは0件の表示にする。
func TestFrontNewsBlankLanguageAndEmptyEnglish(t *testing.T) {
	t.Parallel()
	env := seedFrontNewsSite(t, "blank")
	// lang の列は NOT NULL のため、NULL の行は作れない。
	if _, err := env.db.Exec(`UPDATE articles SET lang = '' WHERE kind = 'post'`); err != nil {
		t.Fatal(err)
	}
	c := env.newClient()
	ja := c.get("/")
	expectStatus(t, ja, http.StatusOK)
	expectFrontNews(t, "blank lang", ja.Body, newsTitles("blank", 1, 2, 3, 4, 5, 6))

	en := c.get("/en/")
	expectStatus(t, en, http.StatusOK)
	expectNotContainsAny(t, "English top without a menu", en.Body, `<section class="front-news"`)

	setSettingForTest(t, env.db, settingSiteMenu, `[{"type":"articles"}]`)
	en = c.get("/en/")
	expectStatus(t, en, http.StatusOK)
	expectContains(t, en.Body, `<section class="front-news"`, `class="empty"`)
	expectFrontNews(t, "empty English", en.Body, nil)
}
