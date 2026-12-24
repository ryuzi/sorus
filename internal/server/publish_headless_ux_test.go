package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"sorus/internal/auth"
)

func TestPublishHeadlessSettingsSingleEntry(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{Desktop: true}, nil)
	c := env.loggedIn(admin)
	const entry = "/admin/publish/headless"
	res := c.get("/admin/publish")
	expectStatus(t, res, http.StatusOK)
	tabs := between(t, res.Body, `id="publish-method-tabs"`, "</nav>")
	expectNotContains(t, tabs, entry)
	expectContains(t, res.Body, `id="headless-entry" href="`+entry+`"`)
	if indexOf(t, res.Body, `id="headless-entry"`) < indexOf(t, res.Body, `id="publish-form"`) {
		t.Error("headless entry should come after choosing a destination")
	}
	expectNotContains(t, res.Body, `id="headless-form"`)

	res = c.get("/admin/publish?section=headless")
	if got := expectRedirect(t, res, entry); got != entry {
		t.Errorf("legacy link redirects to %q, want %q", got, entry)
	}
	res = c.get(entry)
	expectStatus(t, res, http.StatusOK)
	if n := strings.Count(res.Body, `id="headless-form"`); n != 1 {
		t.Fatalf("got %d headless forms, want one", n)
	}
	expectContains(t, res.Body, `id="headless-back" href="/admin/publish"`, `id="headless-data"`, `id="headless-external"`,
		"いつでも利用可能", "オフ（SORUS で表示中）", `href="/admin/settings/general#base_url"`,
		"基本設定で公開サイトの URL を設定する", `id="headless-preview-url"`)
	expectNotContains(t, res.Body, `id="publish-form"`, `id="publish-method-tabs"`)
	nav := between(t, res.Body, `id="nav-publish"`, "</a>")
	expectContains(t, nav, `aria-current="page"`)
	settingsNav := between(t, res.Body, `<nav class="admin-settings-sidebar`, "</nav>")
	publishLink := between(t, settingsNav, `href="/admin/publish"`, "</a>")
	expectContains(t, publishLink, `aria-current="page"`)

	expectNotContains(t, c.get("/admin/settings").Body, entry)
	for _, user := range []testUser{chief, studentA} {
		expectStatus(t, env.loggedIn(user).get(entry), http.StatusForbidden)
	}
}

func TestHeadlessRemoteTabLinksToCommonSettings(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	c := env.local.loggedIn(admin)
	const entry = "/admin/publish/headless"
	shared := c.get(entry)
	expectStatus(t, shared, http.StatusOK)
	expectContains(t, shared.Body, `id="headless-back" href="/admin/settings/remote"`, `id="headless-form"`,
		`id="headless-data"`, `id="headless-external"`)
	expectNotContains(t, shared.Body, `id="publish-form"`)

	const saved = entry + "?flash=headless_saved"
	res := c.postForm(entry, url.Values{"external_site_url": {testReaderSite}})
	if got := expectRedirect(t, res, saved); got != saved {
		t.Errorf("save redirects to %q, want %q", got, saved)
	}
	bad := c.postForm(entry, url.Values{"external_site_url": {"https://example.com/?query=1"}})
	expectStatus(t, bad, http.StatusUnprocessableEntity)
	expectContains(t, bad.Body, `id="headless-back" href="/admin/settings/remote"`, `id="headless-errors"`, `value="https://example.com/?query=1"`)
	expectNotContains(t, bad.Body, `id="publish-form"`)

	var card string
	for _, path := range []string{"/admin/settings/remote", "/admin/publish?view=static"} {
		res := c.get(path)
		expectStatus(t, res, http.StatusOK)
		markup := between(t, res.Body, `id="headless-entry"`, "</a>")
		expectContains(t, markup, `href="`+entry+`"`, "自分のサイトで表示中")
		expectNotContains(t, res.Body, `id="headless-form"`)
		if card != "" && card != markup {
			t.Errorf("headless entry markup differs on %s", path)
		}
		card = markup
	}
}

// 静的サイトへの未反映は、ダッシュボードでも公開先の画面でも「サイトに反映」の欄の1か所だけで知らせ、反映が済めば消える。
func TestStaticPendingShownOnceInReflectPanel(t *testing.T) {
	t.Parallel()
	const pending = "まだサイトに反映していない変更があります"
	env := newTestEnvWith(t, Config{Desktop: true}, nil)
	c := env.loggedIn(admin)
	saveFolderDestination(t, c, t.TempDir())
	if out := c.reflectAndWait(); !out.OK {
		t.Fatalf("reflect failed: %s", out.Error)
	}
	pages := func() (panel, publish string) {
		t.Helper()
		expectNotContains(t, c.get("/admin").Body, pending) // 欄は /admin/publish/panel を読み込んで差し込む。
		return c.get("/admin/publish/panel").Body, c.get("/admin/publish").Body
	}
	panel, publish := pages()
	expectNotContains(t, panel, pending)
	expectNotContains(t, publish, pending)
	expectContains(t, publish, `data-publish-result="ok"`)

	changeSetting(t, env.server, "copyright", "(c) 新しい表示")
	panel, publish = pages()
	for _, body := range []string{between(t, panel, "data-publish-status", "</section>"), between(t, publish, "data-publish-status", "</section>")} {
		expectContains(t, body, pending)
	}
	expectNotContains(t, publish, `data-publish-result="ok"`)
	if n := strings.Count(panel, pending) + strings.Count(publish, pending); n != 2 {
		t.Errorf("pending notice appears %d times on two screens, want once each", n)
	}
}

// 「読者が見るサイト」に SORUS の公開サイト自身の URL を入れたときは、オフと見なして読者向けのページを出し続ける。PC でも公開サーバーでも同じ。
func TestExternalSiteWithOwnURLIsOff(t *testing.T) {
	t.Parallel()
	expectOff := func(t *testing.T, s *Server, c *client, want bool, step string) {
		t.Helper()
		status := http.StatusNotFound
		if want {
			status = http.StatusOK
		}
		if s.externalSite() == want {
			t.Errorf("%s: external display = %t, want %t", step, !want, want)
		}
		expectStatus(t, c.get("/articles"), status)
	}

	t.Run("public site URL", func(t *testing.T) {
		t.Parallel()
		env := newTestEnvWith(t, Config{BaseURL: testBaseURL}, nil)
		c := env.loggedIn(admin)
		for _, site := range []string{testBaseURL, testBaseURL + "/", "HTTP://www.Media.Example.ac.jp"} {
			expectRedirect(t, c.postForm(headlessSettingsURL, url.Values{"external_site_url": {site}}), headlessSettingsURL+"?flash=headless_saved")
			expectOff(t, env.server, c, true, site)
			expectContains(t, between(t, c.get(headlessSettingsURL).Body, `id="headless-external-status"`, "</span>"), "オフ（SORUS で表示中）")
		}
		// 公開サイトの URL を移せば、元の URL は別のサイトになる。戻せば、またオフになる。
		for base, off := range map[string]bool{"https://data.example.jp": false, testBaseURL: true} {
			expectRedirect(t, c.postForm("/admin/settings/general", url.Values{"site_name": {"サイト"}, "base_url": {base}}), "/admin/settings/general")
			expectOff(t, env.server, c, off, base)
		}
		// 下の階層は別のサイト。
		setReaderSite(t, env.server, testBaseURL+"/magazine")
		expectOff(t, env.server, c, false, "/magazine")
	})

	t.Run("public server", func(t *testing.T) {
		t.Parallel()
		env := newRemoteEnv(t)
		root := env.remote.token("root", auth.RoleAdmin)
		for _, step := range []struct {
			base, site string
			off        bool
		}{{testBaseURL, testBaseURL + "/", true}, {"https://data.example.jp", testBaseURL, false}} {
			expectSyncStatus(t, env.remote.call(root, SyncRequest{Action: SyncActionSyncSettings,
				Settings: changeSettings(t, env.remote.server, "base_url", step.base, settingExternalSiteURL, step.site)}), http.StatusOK)
			expectOff(t, env.remote.server, env.remote.newClient(), step.off, step.base)
		}
	})

	// 公開サイトの URL を入れていない PC は、接続先の公開サーバーと比べる。
	t.Run("connected server", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		for key, value := range map[string]string{remoteSettingURL: "https://media.example.jp", remoteSettingToken: "token", settingExternalSiteURL: "https://media.example.jp"} {
			if err := env.server.putSetting(key, value); err != nil {
				t.Fatal(err)
			}
		}
		expectOff(t, env.server, env.newClient(), true, "connected server")
	})
}

// 「ほかのサイトやアプリで使う」は、反映するまで外部表示が効いたとは言わない。公開先の記事データは反映済みのときだけ「開く」を出す。
func TestHeadlessPageShowsReflectState(t *testing.T) {
	t.Parallel()
	const (
		dataURL = testBaseURL + "/api-data/site.json"
		open    = `href="` + dataURL + `"`
	)
	page := func(t *testing.T, c *client) (badge, data string) {
		t.Helper()
		res := c.get(headlessSettingsURL)
		expectStatus(t, res, http.StatusOK)
		return between(t, res.Body, `id="headless-external-status"`, "</span>"),
			between(t, res.Body, `id="headless-data"`, `id="headless-hook"`)
	}

	t.Run("static", func(t *testing.T) {
		t.Parallel()
		env := newTestEnvWith(t, Config{Desktop: true}, nil)
		c := env.loggedIn(admin)
		form := url.Values{"kind": {"folder"}, "folder_path": {t.TempDir()}, "folder_site_url": {testBaseURL}, "auto_reflect_on_publish": {"0"}}
		expectRedirect(t, c.postForm("/admin/publish", form), "/admin/publish")
		setReaderSite(t, env.server, testReaderSite)

		badge, data := page(t, c)
		expectContains(t, badge, "オン・サイトへの反映待ち")
		expectNotContains(t, badge, "停止中")
		expectContains(t, data, `value="`+dataURL+`"`, "サイトへの反映待ち")
		expectNotContains(t, data, open)

		if out := c.reflectAndWait(); !out.OK {
			t.Fatalf("reflect failed: %s", out.Error)
		}
		badge, data = page(t, c)
		expectContains(t, badge, "自分のサイトで表示中")
		expectContains(t, data, open)

		// オフに戻しても、反映するまで SORUS で表示中とは言わない。
		setReaderSite(t, env.server, "")
		badge, _ = page(t, c)
		expectContains(t, badge, "オフ・サイトへの反映待ち")
		expectNotContains(t, badge, "表示中")
	})

	t.Run("remote", func(t *testing.T) {
		t.Parallel()
		env := newRemoteEnv(t)
		env.configure("root", auth.RoleAdmin)
		if err := env.local.server.saveBaseURL(testBaseURL); err != nil {
			t.Fatal(err)
		}
		c := env.local.loggedIn(admin)
		expectRedirect(t, c.postForm(headlessSettingsURL, url.Values{"external_site_url": {testReaderSite}}),
			headlessSettingsURL+"?flash=headless_saved")
		badge, data := page(t, c)
		expectContains(t, badge, "オン・公開サーバーへの反映待ち")
		expectContains(t, data, "公開サーバーへの反映待ち")
		expectNotContains(t, data, open)
	})
}
