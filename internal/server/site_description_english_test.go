package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
)

// 英語のサイトの説明は、サイト名（英語）と同じ欄の出し方で保存し、英語のトップ・フィード・headless の英語のトップの
// 本文で使う。空なら日本語の説明を使い、日本語の出力は変わらない。
func TestEnglishSiteDescription(t *testing.T) {
	t.Parallel()
	const ja, en = "研究室の日々を記録します。", "Notes from our laboratory."
	env := newTestEnv(t)
	enableMultilingual(t, env.db)
	seedPage(t, env.db, article.Article{Title: "ようこそ", Slug: "welcome", Lang: "ja", TranslationGroupID: "g-front",
		ContentMarkdown: "本文。", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	seedPage(t, env.db, article.Article{Title: "Welcome", Slug: "welcome-en", Lang: "en", TranslationGroupID: "g-front",
		ContentMarkdown: "Body.", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	adm := env.loggedIn(admin)
	save := func(t *testing.T, descriptionEn string) {
		t.Helper()
		form := generalSettingsForm()
		form.Set("multilingual_enabled", "1")
		form.Set("site_description", ja)
		form.Set("site_description_en", descriptionEn)
		expectRedirect(t, adm.postForm("/admin/settings/general", form), "/admin/settings/general?flash=")
	}
	c := env.newClient()
	meta := func(desc string) string { return `<meta name="description" content="` + desc + `">` }
	check := func(t *testing.T, wantEn string) {
		t.Helper()
		expectContains(t, c.get("/en/").Body, meta(wantEn), `<meta property="og:description" content="`+wantEn+`">`)
		expectContains(t, c.get("/").Body, meta(ja))
		expectContains(t, c.get("/en/feed.xml").Body, "<description>"+wantEn+"</description>")
		expectContains(t, c.get("/feed.xml").Body, "<description>"+ja+"</description>")
		for path, want := range map[string]string{"/api-data/pages/welcome.json": ja, "/api-data/pages/welcome-en.json": wantEn} {
			res := apiGet(t, env, path)
			var page headlessPage
			decodeAPI(t, res, &page)
			if page.SEO.Description != want {
				t.Errorf("%s: seo.description = %q, want %q", path, page.SEO.Description, want)
			}
		}
	}

	save(t, "")
	if err := env.server.saveSiteStructure(t.Context(), SiteStructure{FrontPage: "welcome"}); err != nil {
		t.Fatal(err)
	}
	t.Run("empty falls back to japanese", func(t *testing.T) { check(t, ja) })

	save(t, "  "+en+" ")
	if got := env.setting("site_description_en"); got != en {
		t.Errorf("site_description_en = %q", got)
	}
	t.Run("english", func(t *testing.T) { check(t, en) })

	// 欄は空なら日本語の値を placeholder に出し、多言語対応が OFF の画面では隠す。サイト名（英語）も同じ。
	page := adm.get("/admin/settings/general")
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page.Body, "サイト説明文（英語）", `<div id="site-description-en-field">`,
		`placeholder="`+ja+`" data-placeholder-from="site_description"`, `data-placeholder-from="site_name"`, en)

	// 欄を送らない保存では、入力済みの値を残す。
	form := generalSettingsForm()
	form.Set("site_description", ja)
	expectRedirect(t, adm.postForm("/admin/settings/general", form), "/admin/settings/general?flash=")
	if got := env.setting("site_description_en"); got != en {
		t.Errorf("site_description_en = %q, want it kept when the field is not sent", got)
	}
	page = adm.get("/admin/settings/general")
	expectContains(t, page.Body, `<div id="site-description-en-field" hidden>`)

	// 空にして保存すると消える。
	save(t, "")
	if got := env.setting("site_description_en"); got != "" {
		t.Errorf("site_description_en = %q, want empty", got)
	}
	if got := env.server.siteDescriptionFor("en"); !strings.Contains(got, ja) {
		t.Errorf("siteDescriptionFor(en) = %q", got)
	}
}
