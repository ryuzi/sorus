package server

import (
	"errors"
	"html"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/theme"
)

// newThemePreviewEnv は公開記事を2件（新しいほうが「最新の記事」）用意したサーバーを起動する。
func newThemePreviewEnv(t *testing.T) *testEnv {
	t.Helper()
	return newTestEnvWith(t, Config{BaseURL: testBaseURL}, seedThemePreviewArticles(t))
}

func seedThemePreviewArticles(t *testing.T) func(*sqlx.DB) {
	return func(db *sqlx.DB) {
		seedCategory(t, db, "未分類", "uncategorized", "")
		seedArticle(t, db, article.Article{Title: "先週の記事", Slug: "older", ContentMarkdown: "古い本文",
			Status: article.StatusPublished, PublishedAt: ago(7 * 24 * time.Hour)})
		seedArticle(t, db, article.Article{Title: "最新の記事", Slug: "newest", ContentMarkdown: "新しい本文",
			Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	}
}

// useEnglish は管理画面の表示言語を英語にする。
func (c *client) useEnglish() {
	c.t.Helper()
	expectStatus(c.t, c.get("/admin/set-lang?lang=en&return=/admin"), http.StatusSeeOther)
}

func TestThemeSettingsPageListsCatalog(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	if _, err := env.db.Exec(`UPDATE settings SET value = 'docs' WHERE key = 'theme'`); err != nil {
		t.Fatal(err)
	}
	for _, lang := range []string{"ja", "en"} {
		t.Run(lang, func(t *testing.T) {
			adm := env.loggedIn(admin)
			if lang == "en" {
				adm.useEnglish()
			}
			res := adm.get("/admin/settings/theme")
			expectStatus(t, res, http.StatusOK)
			for _, th := range theme.Builtin.All() {
				// 名前・説明は管理画面の言語で、カタログ（theme.json）から出す。カードには縮小した実物と、プレビューへのリンクを出す。
				expectContains(t, res.Body, html.EscapeString(th.Label(lang)), html.EscapeString(th.Summary(lang)),
					`value="`+th.ID+`" required`,
					`<iframe src="/admin/settings/theme/preview?frame=1&amp;theme=`+th.ID+`" loading="lazy" tabindex="-1" aria-hidden="true" title=""`,
					`href="/admin/settings/theme/preview?theme=`+th.ID+`" target="_blank" rel="noopener" data-theme-preview="`+th.ID+`"`)
			}
			// 適用中のバッジは保存済みのテーマにだけ出す。
			expectContains(t, res.Body, `value="docs" required checked`, `id="theme-applied-docs"`)
			if n := strings.Count(res.Body, `class="theme-applied-badge`); n != 1 {
				t.Errorf("applied badges = %d, want 1", n)
			}
			expectContains(t, res.Body,
				`class="theme-applied-badge shrink-0 whitespace-nowrap`,
				`class="flex flex-wrap items-center justify-between gap-2"`,
				`class="min-w-0 break-words text-base text-neutral-900"`)
			wantText := map[string][]string{
				"ja": {"テーマ設定", "適用中", "このテーマを適用", "プレビュー"},
				"en": {"Theme settings", "Applied", "Apply this theme", "Preview"},
			}[lang]
			expectContains(t, res.Body, wantText...)
			// 連携を設定していなければ、公開サーバーへの反映は出さない。
			for _, unwanted := range []string{`id="remote-push-settings"`, "js/remote_sync.js", `id="theme-missing-warning"`} {
				if strings.Contains(res.Body, unwanted) {
					t.Errorf("theme settings page contains %s", unwanted)
				}
			}
		})
	}
}

func TestThemeSettingsSavedFlash(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	loc := expectRedirect(t, adm.postForm("/admin/settings/theme", url.Values{"theme": {"magazine"}}), "/admin/settings/theme")
	expectContains(t, adm.get(loc).Body,
		"テーマを適用しました。CDN を使っている場合、公開サイトへの反映には最大1時間かかります", `value="magazine" required checked`)
	adm.useEnglish()
	expectContains(t, adm.get(loc).Body, "Theme applied. If you use a CDN, it can take up to an hour to reach the public site")
}

// 保存値がカタログに無ければ、Default で表示していることを警告し、どのカードにも「適用中」を出さない。
func TestThemeSettingsWarnsAboutMissingTheme(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	if _, err := env.db.Exec(`UPDATE settings SET value = 'retired-theme' WHERE key = 'theme'`); err != nil {
		t.Fatal(err)
	}
	def := theme.Builtin.Resolve(theme.Default)
	adm := env.loggedIn(admin)
	res := adm.get("/admin/settings/theme")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `id="theme-missing-warning"`,
		"保存済みのテーマ「retired-theme」が見つからないため、"+def.Label("ja")+" で表示しています",
		`value="`+def.ID+`" required checked`)
	if strings.Contains(res.Body, `class="theme-applied-badge`) {
		t.Error("a card is marked as applied although the stored theme is missing")
	}
	adm.useEnglish()
	expectContains(t, adm.get("/admin/settings/theme").Body,
		html.EscapeString(`The saved theme "retired-theme" was not found, so the site is shown with `+def.Label("en")))
}

// テーマを保存すると、公開サーバーへ未反映として共通バナーに「公開サーバーへ反映する」を出す。設定を反映できない
// トークンでは出さない。ボタンが呼ぶ既存の反映 API で、テーマが公開サーバーへ届き、バナーは消える。
func TestThemeSettingsOffersRemotePush(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	adm := env.local.loggedIn(admin)

	env.configure("sato", auth.RoleEditor)
	expectRedirect(t, adm.postForm("/admin/settings/theme", url.Values{"theme": {"docs"}}), "/admin/settings/theme")
	if res := adm.get("/admin/settings/theme"); strings.Contains(res.Body, `id="remote-push-settings"`) {
		t.Error("theme settings offers push with a token that cannot sync settings")
	}

	env.configure("root", auth.RoleAdmin)
	res := adm.get("/admin/settings/theme")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `id="remote-dirty-banner"`, `data-remote-dirty-item="theme"`, `id="remote-push-settings"`,
		`data-confirm="公開サーバーの基本設定を、この PC の設定で上書きします。よろしいですか？"`,
		"公開サーバーへ反映する", "/static/js/remote_sync.js?v=")

	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, nil), http.StatusOK)
	if got := env.remote.setting("theme"); got != "docs" {
		t.Errorf("remote theme = %q, want docs", got)
	}
	expectNotContains(t, adm.get("/admin/settings/theme").Body, `id="remote-dirty-banner"`, `id="remote-push-settings"`)
}

func TestThemePreview(t *testing.T) {
	t.Parallel()
	env := newThemePreviewEnv(t)
	if _, err := env.db.Exec(`INSERT INTO settings (key, value) VALUES ('analytics_tag', '<script id="site-analytics"></script>')
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`); err != nil {
		t.Fatal(err)
	}
	adm := env.loggedIn(admin)

	res := adm.get("/admin/settings/theme/preview?theme=docs")
	expectStatus(t, res, http.StatusOK)
	for header, want := range map[string]string{
		"Cache-Control":   "no-store",
		"X-Robots-Tag":    "noindex",
		"X-Frame-Options": "SAMEORIGIN",
	} {
		if got := res.Header.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q", ct)
	}
	// 本物の公開トップページを、保存済みの blog ではなく docs で描画する。
	expectContains(t, res.Body, `data-theme="docs"`, `/static/themes/docs/theme.css?v=`, `<meta name="robots" content="noindex">`,
		"最新の記事", "先週の記事",
		`class="theme-preview-bar"`, "プレビュー中: ドキュメント", `/static/css/theme_preview.css?v=`,
		`href="/admin/settings/theme/preview?theme=docs" aria-current="page"`,
		`href="/admin/settings/theme/preview?page=article&amp;theme=docs"`,
		`<button type="button" data-preview-close>閉じる</button>`)
	expectNotContains(t, res.Body, `/static/themes/modern/`, `id="site-analytics"`,
		`action="/admin/settings/theme"`, `name="_csrf"`, `href="/admin/settings/theme"`)

	t.Run("article page shows the newest article", func(t *testing.T) {
		res := adm.get("/admin/settings/theme/preview?theme=magazine&page=article")
		expectStatus(t, res, http.StatusOK)
		expectContains(t, res.Body, `data-theme="magazine"`, "<title>最新の記事 |", "新しい本文",
			`href="/admin/settings/theme/preview?page=article&amp;theme=magazine" aria-current="page"`)
	})

	t.Run("frame has no bar", func(t *testing.T) {
		res := adm.get("/admin/settings/theme/preview?theme=docs&frame=1")
		expectStatus(t, res, http.StatusOK)
		expectContains(t, res.Body, `data-theme="docs"`, `data-theme-preview="frame"`, `<meta name="robots" content="noindex">`)
		for _, unwanted := range []string{"theme-preview-bar", `action="/admin/settings/theme"`, "_csrf"} {
			if strings.Contains(res.Body, unwanted) {
				t.Errorf("framed preview contains %s", unwanted)
			}
		}
		if got := res.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("framed Cache-Control = %q", got)
		}
	})

	t.Run("applied theme has a badge", func(t *testing.T) {
		res := adm.get("/admin/settings/theme/preview?theme=blog")
		expectStatus(t, res, http.StatusOK)
		expectContains(t, res.Body, "プレビュー中: ブログ", `class="theme-preview-badge">適用中`)
	})

	t.Run("bar follows the admin language", func(t *testing.T) {
		en := env.loggedIn(admin)
		en.useEnglish()
		res := en.get("/admin/settings/theme/preview?theme=docs")
		expectStatus(t, res, http.StatusOK)
		expectContains(t, res.Body, "Previewing: Docs", `data-preview-close>Close</button>`)
	})

	// プレビューは保存しない。訪問者は ?theme= でテーマを変えられず、プレビューバーも見えない。
	if got := env.server.getSetting("theme", ""); got != "blog" {
		t.Errorf("stored theme after preview = %q, want blog", got)
	}
	pub := env.newClient().get("/?theme=docs")
	expectStatus(t, pub, http.StatusOK)
	expectContains(t, pub.Body, `data-theme="blog"`, `id="site-analytics"`)
	for _, unwanted := range []string{`data-theme="docs"`, "theme-preview", `name="robots"`} {
		if strings.Contains(pub.Body, unwanted) {
			t.Errorf("public page contains %s", unwanted)
		}
	}
}

func TestThemePreviewDesktopOpensDefaultBrowser(t *testing.T) {
	opened := stubDesktopOpenBrowser(t, nil)
	env := newTestEnvWith(t, Config{Desktop: true}, seedThemePreviewArticles(t))
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	env.setClockFunc(func() time.Time { return time.Unix(0, now.Load()) })
	adm := env.loggedIn(admin)
	browser := env.newClient()
	openPath := themePreviewPath + "/open"
	form := url.Values{"theme": {"docs"}}

	expectStatus(t, adm.postAPI(openPath, "application/x-www-form-urlencoded", strings.NewReader(form.Encode())), http.StatusNoContent)
	if len(*opened) != 1 {
		t.Fatalf("opened %q, want one URL", *opened)
	}
	token, ok := strings.CutPrefix((*opened)[0], env.srv.URL+PreviewTokenPath+"/")
	if !ok || !designPreviewTokenPattern.MatchString(token) {
		t.Fatalf("opened %q, want a loopback preview URL with a 32-digit hex token", *opened)
	}
	tokenPath := PreviewTokenPath + "/" + token

	for range 2 {
		home := browser.getAs(tokenPath, browserUA, nil)
		expectStatus(t, home, http.StatusOK)
		for header, want := range map[string]string{
			"Cache-Control": "no-store", "X-Robots-Tag": "noindex", "X-Frame-Options": "SAMEORIGIN", "ETag": "",
		} {
			if got := home.Header.Get(header); got != want {
				t.Errorf("%s = %q, want %q", header, got, want)
			}
		}
		expectContains(t, home.Body, `data-theme="docs"`, `href="`+tokenPath+`" aria-current="page"`,
			`href="`+tokenPath+`?page=article"`, `data-preview-close`)
		expectNotContains(t, home.Body, windowScriptMarker, `action="/admin/settings/theme"`, `href="/admin/settings/theme"`)
		detail := browser.getAs(tokenPath+"?page=article", browserUA, nil)
		expectStatus(t, detail, http.StatusOK)
		expectContains(t, detail.Body, `data-theme="docs"`, "新しい本文", `href="`+tokenPath+`?page=article" aria-current="page"`)
		expectNotContains(t, detail.Body, windowScriptMarker)
	}
	expectStatus(t, adm.get(designPreviewPath+"/"+token), http.StatusNotFound)
	expectStatus(t, browser.get(PreviewTokenPath+"/bogus"), http.StatusNotFound)
	expectStatus(t, browser.get(PreviewTokenPath+"/"+strings.Repeat("0", 32)), http.StatusNotFound)

	env.flushAnalytics()
	if n := env.countRows(`SELECT COALESCE(SUM(views), 0) FROM article_views_daily`); n != 0 {
		t.Errorf("token previews counted %d views, want 0", n)
	}
	if got := env.server.getSetting("theme", ""); got != "blog" {
		t.Errorf("stored theme after token preview = %q, want blog", got)
	}
	now.Add(int64(30*time.Minute - time.Second))
	expectStatus(t, browser.get(tokenPath), http.StatusOK)
	now.Add(int64(time.Second))
	expectStatus(t, browser.get(tokenPath+"?page=article"), http.StatusNotFound)

	expectStatus(t, adm.postAPI(openPath, "application/json", strings.NewReader(`{"theme":"unknown"}`)), http.StatusUnprocessableEntity)
	expectStatus(t, adm.postRaw(openPath, form), http.StatusForbidden)
	expectStatus(t, env.loggedIn(chief).postForm(openPath, form), http.StatusForbidden)
	expectStatus(t, browser.get("/admin/login"), http.StatusOK)
	expectStatus(t, browser.postForm(openPath, form), http.StatusUnauthorized)
	badHost, err := http.NewRequest(http.MethodPost, env.srv.URL+openPath, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	badHost.Host = "example.invalid"
	badHost.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badHost.Header.Set(CSRFHeaderName, adm.csrfToken())
	expectStatus(t, adm.do(badHost), http.StatusBadRequest)
	if len(*opened) != 1 {
		t.Errorf("invalid requests opened a browser: %q", *opened)
	}

	t.Run("browser failure revokes the token", func(t *testing.T) {
		failed := stubDesktopOpenBrowser(t, errors.New("no browser"))
		expectStatus(t, adm.postAPI(openPath, "application/json", strings.NewReader(`{"theme":"docs"}`)), http.StatusInternalServerError)
		if len(*failed) != 1 {
			t.Fatalf("tried to open %q, want one URL", *failed)
		}
		path, ok := strings.CutPrefix((*failed)[0], env.srv.URL)
		if !ok || !strings.HasPrefix(path, PreviewTokenPath+"/") {
			t.Fatalf("tried to open %q, want a preview URL", *failed)
		}
		expectStatus(t, browser.get(path), http.StatusNotFound)
	})
}

func TestThemePreviewDesktopKeepsTokensAcrossThemes(t *testing.T) {
	opened := stubDesktopOpenBrowser(t, nil)
	env := newTestEnvWith(t, Config{Desktop: true}, seedThemePreviewArticles(t))
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	env.setClockFunc(func() time.Time { return time.Unix(0, now.Load()) })
	adm := env.loggedIn(admin)
	browser := env.newClient()
	articleForm := articleFormValues("", "未保存の記事", "未保存の本文")
	articlePath := expectRedirect(t, adm.postForm(designPreviewPath, articleForm), designPreviewPath+"/")

	openTheme := func(id string) string {
		t.Helper()
		form := url.Values{"theme": {id}}
		before := len(*opened)
		expectStatus(t, adm.postAPI(themePreviewPath+"/open", "application/x-www-form-urlencoded", strings.NewReader(form.Encode())), http.StatusNoContent)
		if len(*opened) != before+1 {
			t.Fatalf("opening theme %q added %d browser URLs, want 1", id, len(*opened)-before)
		}
		path, ok := strings.CutPrefix((*opened)[before], env.srv.URL)
		if !ok || !strings.HasPrefix(path, PreviewTokenPath+"/") {
			t.Fatalf("opened %q, want a loopback preview URL", (*opened)[before])
		}
		return path
	}

	firstPath := openTheme("docs")
	for _, id := range []string{"blog", "magazine", "portfolio", "shop", "site"} {
		openTheme(id)
	}
	home := browser.get(firstPath)
	expectStatus(t, home, http.StatusOK)
	expectContains(t, home.Body, `data-theme="docs"`)
	detail := browser.get(firstPath + "?page=article")
	expectStatus(t, detail, http.StatusOK)
	expectContains(t, detail.Body, `data-theme="docs"`, "新しい本文")
	expectStatus(t, adm.get(articlePath), http.StatusOK)

	for range designPreviewPerUser {
		expectRedirect(t, adm.postForm(designPreviewPath, articleForm), designPreviewPath+"/")
	}
	expectStatus(t, adm.get(articlePath), http.StatusNotFound)
	expectStatus(t, browser.get(firstPath), http.StatusOK)

	now.Add(int64(designPreviewTTL - time.Second))
	if got := openTheme("docs"); got != firstPath {
		t.Errorf("reopened theme URL = %q, want %q", got, firstPath)
	}
	t.Run("reopening failure keeps the existing token", func(t *testing.T) {
		stubDesktopOpenBrowser(t, errors.New("no browser"))
		form := url.Values{"theme": {"docs"}}
		expectStatus(t, adm.postAPI(themePreviewPath+"/open", "application/x-www-form-urlencoded", strings.NewReader(form.Encode())), http.StatusInternalServerError)
		expectStatus(t, browser.get(firstPath), http.StatusOK)
	})
	now.Add(int64(time.Second))
	expectStatus(t, browser.get(firstPath), http.StatusNotFound)
	newPath := openTheme("docs")
	if newPath == firstPath {
		t.Fatal("an expired theme preview token was reused")
	}
	expectStatus(t, browser.get(newPath), http.StatusOK)
}

func TestThemePreviewOpenUnavailableInServerMode(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	expectStatus(t, env.loggedIn(admin).postForm(themePreviewPath+"/open", url.Values{"theme": {"docs"}}), http.StatusNotFound)
	expectStatus(t, env.newClient().get(PreviewTokenPath+"/"+strings.Repeat("a", 32)), http.StatusNotFound)
}

func TestThemePreviewWithoutArticles(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	res := env.loggedIn(admin).get("/admin/settings/theme/preview?theme=docs&page=article")
	expectStatus(t, res, http.StatusOK)
	// 公開記事が無ければトップを表示し、「記事」への切り替えは出さない。
	expectContains(t, res.Body, `data-theme="docs"`, `href="/admin/settings/theme/preview?theme=docs" aria-current="page"`)
	if strings.Contains(res.Body, "page=article") {
		t.Error("preview offers the article page without published articles")
	}
}

func TestThemePreviewDoesNotCountViews(t *testing.T) {
	t.Parallel()
	env := newThemePreviewEnv(t)
	adm := env.loggedIn(admin)
	reader := env.newClient()
	expectStatus(t, reader.getAs("/articles/newest", browserUA, nil), http.StatusOK)
	for _, q := range []string{"theme=docs&page=article", "theme=magazine&page=article&frame=1"} {
		expectStatus(t, adm.getAs("/admin/settings/theme/preview?"+q, browserUA, nil), http.StatusOK)
	}
	env.flushAnalytics()
	var id string
	if err := env.db.Get(&id, `SELECT id FROM articles WHERE slug = 'newest'`); err != nil {
		t.Fatal(err)
	}
	if n := env.countRows(`SELECT COALESCE(SUM(views), 0) FROM article_views_daily WHERE article_id = ?`, id); n != 1 {
		t.Errorf("article views = %d, want 1 (the reader only)", n)
	}
}

func TestThemePreviewRequiresAdmin(t *testing.T) {
	t.Parallel()
	env := newThemePreviewEnv(t)
	for _, u := range []testUser{studentA, chief} {
		if res := env.loggedIn(u).get("/admin/settings/theme/preview?theme=docs"); res.StatusCode != http.StatusForbidden {
			t.Errorf("preview as %s = %d, want 403", u.Role, res.StatusCode)
		}
	}
	res := env.newClient().get("/admin/settings/theme/preview?theme=docs")
	expectRedirect(t, res, "/admin/login")
}

func TestThemePreviewRejectsUnknownTheme(t *testing.T) {
	t.Parallel()
	env := newThemePreviewEnv(t)
	adm := env.loggedIn(admin)
	for _, bad := range []string{"unknown-theme", "mono", "../news", "News", ""} {
		res := adm.get("/admin/settings/theme/preview?theme=" + url.QueryEscape(bad))
		if res.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("preview theme %q = %d, want 422", bad, res.StatusCode)
		}
	}
}

// 公開専用モードでは /admin を登録しないため、プレビューも存在しないページになる。
func TestThemePreviewHiddenInPublicOnlyMode(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{PublicOnly: true}, nil)
	pub := env.newClient()
	for _, p := range []string{"/admin/settings/theme/preview?theme=docs", "/admin/settings/theme/preview?theme=docs&frame=1"} {
		res := pub.get(p)
		expectStatus(t, res, http.StatusNotFound)
		if strings.Contains(res.Body, `data-theme="docs"`) {
			t.Errorf("%s rendered the preview in public-only mode", p)
		}
	}
}

// TestThemeDeclarativeLayoutPublicRendering は、カスタムテーマの theme.json の layout 設定が
// 公開 HTML の修飾クラスに反映され、既定テーマ時は従来と変わらない HTML が出力されることを確かめる。
func TestThemeDeclarativeLayoutPublicRendering(t *testing.T) {
	t.Parallel()
	env, themesDir := newCustomThemeEnv(t, func(dir string) {
		writeTestTheme(t, dir, "editorial", "エディトリアル")
		manifest := `{"name":{"ja":"エディトリアル","en":"Editorial"},"description":{"ja":"説明","en":"Desc"},"color_scheme":"light","order":100,"layout":{"header_style":"centered","hero_layout":"split","article_list":"magazine"}}`
		if err := os.WriteFile(filepath.Join(dir, "editorial", "theme.json"), []byte(manifest), 0o644); err != nil {
			t.Fatal(err)
		}
		writeTestTheme(t, dir, "compact", "コンパクト")
		manifestCompact := `{"name":{"ja":"コンパクト","en":"Compact"},"description":{"ja":"説明","en":"Desc"},"color_scheme":"light","order":101,"layout":{"header_style":"minimal","hero_layout":"centered","article_list":"list"}}`
		if err := os.WriteFile(filepath.Join(dir, "compact", "theme.json"), []byte(manifestCompact), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	_ = themesDir

	catID := seedCategory(t, env.db, "お知らせ", "news", "")
	seedArticle(t, env.db, article.Article{
		Title: "トップ固定ページ", Slug: "welcome", Kind: article.KindPage,
		ContentMarkdown: "ようこそ", Status: article.StatusPublished, PublishedAt: ago(2 * time.Hour),
	})
	seedArticle(t, env.db, article.Article{
		Title: "最初の記事", Slug: "first-post", CategoryID: catID,
		ContentMarkdown: "本文1", Status: article.StatusPublished, PublishedAt: ago(time.Hour),
	})

	pub := env.newClient()

	// 1. 既定テーマ（blog: inline / stacked / list）では、既定値の header と hero に修飾クラスは
	// 付かず、記事一覧だけが list の修飾クラスを伴って出力される。
	resDefaultIndex := pub.get("/")
	expectStatus(t, resDefaultIndex, http.StatusOK)
	expectContains(t, resDefaultIndex.Body, `<header class="site-header">`, `<div class="card-grid card-grid--list">`)
	expectNotContains(t, resDefaultIndex.Body, "site-header--", "card-grid--grid", "card-grid--magazine")

	// トップを固定ページ（front.html）に切り替える。
	if _, err := env.db.Exec(`INSERT INTO settings (key, value) VALUES ('front_page', 'welcome') ON CONFLICT(key) DO UPDATE SET value = excluded.value`); err != nil {
		t.Fatal(err)
	}
	resDefaultFront := pub.get("/")
	expectStatus(t, resDefaultFront, http.StatusOK)
	expectContains(t, resDefaultFront.Body, `<header class="site-header">`, `<section class="front-hero" aria-labelledby="front-hero-title">`, `<div class="card-grid card-grid--list">`)
	expectNotContains(t, resDefaultFront.Body, "site-header--", "front-hero--", "card-grid--grid", "card-grid--magazine")

	// 2. editorial（centered / split / magazine）を適用すると各修飾クラスが出力される。
	env.setTheme("editorial")
	resEditorialFront := pub.get("/")
	expectStatus(t, resEditorialFront, http.StatusOK)
	expectContains(t, resEditorialFront.Body,
		`<header class="site-header site-header--centered">`,
		`<section class="front-hero front-hero--split" aria-labelledby="front-hero-title">`,
		`<div class="card-grid card-grid--magazine">`,
	)
	resEditorialArticles := pub.get("/articles")
	expectStatus(t, resEditorialArticles, http.StatusOK)
	expectContains(t, resEditorialArticles.Body,
		`<header class="site-header site-header--centered">`,
		`<div class="card-grid card-grid--magazine">`,
	)
	resEditorialCategory := pub.get("/categories/news")
	expectStatus(t, resEditorialCategory, http.StatusOK)
	expectContains(t, resEditorialCategory.Body, `<div class="card-grid card-grid--magazine">`)

	// 3. compact（minimal / centered / list）を適用すると各修飾クラスが出力される。
	env.setTheme("compact")
	resCompactFront := pub.get("/")
	expectStatus(t, resCompactFront, http.StatusOK)
	expectContains(t, resCompactFront.Body,
		`<header class="site-header site-header--minimal">`,
		`<section class="front-hero front-hero--centered" aria-labelledby="front-hero-title">`,
		`<div class="card-grid card-grid--list">`,
	)
}

// TestDocsStarterShowsDocSidebar は、「はじめに」でドキュメントの雛形を選んだサイト（docs テーマ）で、章に入った固定ページに
// 左のサイドバーと前後のページ送りが出ることを確かめる（docs テーマは theme.json で layout.doc_nav を宣言する）。
// 一般のテーマ（既定の blog）では、同じページでも出さない。
func TestDocsStarterShowsDocSidebar(t *testing.T) {
	t.Parallel()
	env, _ := newDesktopEnv(t)
	c := env.newClient()
	c.setupCSRF()
	form := setupForm()
	form.Set("site_starter", "docs")
	expectRedirect(t, c.postForm(SetupPath, form), "/admin")
	pub := env.newClient()

	res := pub.get("/installation")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `data-theme="docs"`, `<div class="doc-layout">`, `<aside class="doc-sidebar">`, `<div class="doc-main">`,
		`<a class="doc-pager-link doc-pager-prev" href="/" rel="prev"><span class="doc-pager-label">前のページ</span><span class="doc-pager-title">はじめに</span></a>`)
	expectContains(t, docSidebar(res.Body), `<p class="doc-sidebar-title"><a href="/">はじめに</a></p>`,
		`<li><a href="/installation" aria-current="page">インストール</a></li>`)

	env.setTheme("blog")
	res = pub.get("/installation")
	expectStatus(t, res, http.StatusOK)
	expectNotContainsAny(t, "blog /installation", res.Body, `class="doc-layout"`, `class="doc-sidebar"`, `class="doc-pager"`)
}
