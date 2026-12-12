package server

import (
	"net/http"
	"testing"

	"sorus/internal/i18n"
	"sorus/internal/theme"
)

// 「はじめに」のスターターが直接 INSERT する固定ページも、lang を ja にし、translation_group_id を記事 id にする。
func TestDesktopSetupStarterPagesSetLangAndTranslationGroup(t *testing.T) {
	t.Parallel()
	for _, starter := range []string{"docs", "site"} {
		t.Run(starter, func(t *testing.T) {
			env, _ := newDesktopEnv(t)
			c := env.newClient()
			c.setupCSRF()
			form := setupForm()
			form.Set("site_starter", starter)
			expectRedirect(t, c.postForm(SetupPath, form), "/admin")
			var rows []struct {
				ID    string `db:"id"`
				Lang  string `db:"lang"`
				Group string `db:"translation_group_id"`
			}
			if err := env.db.Select(&rows, `SELECT id, lang, translation_group_id FROM articles WHERE kind = 'page'`); err != nil {
				t.Fatal(err)
			}
			if len(rows) == 0 {
				t.Fatal("no starter pages")
			}
			for _, r := range rows {
				if r.Lang != "ja" || r.Group != r.ID {
					t.Errorf("page %s: lang = %q, translation_group_id = %q; want ja and its own id", r.ID, r.Lang, r.Group)
				}
			}
		})
	}
}

// 「はじめに」のたたき台「ウェブサイト」（site）は、同じ ID の標準テーマ site と同じ名前で出し、そのテーマで始める。
// ほかのたたき台のテーマは、ドキュメントが docs、ブログと空のサイトが既定のテーマ（theme.Default）。
func TestSetupStarterThemesMatchTheirLabels(t *testing.T) {
	t.Parallel()
	env, _ := newDesktopEnv(t)
	site, ok := env.server.themeCatalog().Get("site")
	if !ok {
		t.Fatal("standard theme site is missing")
	}
	for _, lang := range []string{"ja", "en"} {
		if got, want := i18n.Translate(lang, "setup_starter_portfolio"), site.Label(lang); got != want {
			t.Errorf("%s: starter label = %q, want the site theme's name %q", lang, got, want)
		}
	}
	page := env.newClient().get(SetupPath)
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page.Body, `value="site"`, "<span>"+site.Label("ja")+"</span>")
	expectNotContainsAny(t, "setup", page.Body, "ポートフォリオ")

	// たたき台ごとの公開サイトのテーマ。blog・empty はテーマを書かないので、未設定なら既定のテーマ、はじめにの前から
	// 設定してあったテーマ（取り込んだ設定など）はそのまま。docs・site は同じ名前の標準テーマにする。
	for starter, want := range map[string]struct{ fresh, kept string }{
		"blog": {theme.Default, "magazine"}, "docs": {"docs", "docs"}, "site": {"site", "site"}, "empty": {theme.Default, "magazine"},
	} {
		t.Run(starter, func(t *testing.T) {
			t.Parallel()
			for _, before := range []string{"", "magazine"} {
				env, _ := newDesktopEnv(t)
				if before != "" {
					env.setTheme(before)
				}
				c := env.newClient()
				c.setupCSRF()
				form := setupForm()
				form.Set("site_starter", starter)
				expectRedirect(t, c.postForm(SetupPath, form), "/admin")
				wantTheme := want.fresh
				if before != "" {
					wantTheme = want.kept
				}
				if got := env.server.getSetting("theme", theme.Default); got != wantTheme {
					t.Errorf("theme before setup %q: theme = %q, want %q", before, got, wantTheme)
				}
				if _, ok := env.server.themeCatalog().Get(wantTheme); !ok {
					t.Errorf("theme %q is not in the catalog", wantTheme)
				}
			}
		})
	}
}
