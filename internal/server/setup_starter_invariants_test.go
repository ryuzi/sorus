package server

import "testing"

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
