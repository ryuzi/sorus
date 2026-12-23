package server

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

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
		"基本設定で公開サイトURLを設定する", `id="headless-preview-url"`)
	expectNotContains(t, res.Body, `id="publish-form"`, `id="publish-method-tabs"`)
	nav := between(t, res.Body, `id="nav-publish"`, "</a>")
	expectContains(t, nav, `aria-current="page"`)
	settingsNav := between(t, res.Body, `<nav class="admin-settings-sidebar`, "</nav>")
	publishLink := between(t, settingsNav, `href="/admin/publish"`, "</a>")
	expectContains(t, publishLink, `aria-current="page"`)

	expectContains(t, c.get("/admin/settings").Body, `href="`+entry+`"`, "ほかのサイトやアプリで使う")
	for _, user := range []testUser{chief, studentA} {
		member := env.loggedIn(user)
		expectNotContains(t, member.get("/admin/settings").Body, entry)
		expectStatus(t, member.get(entry), http.StatusForbidden)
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
		expectContains(t, markup, `href="`+entry+`"`, "オン・公開サーバーへの反映待ち")
		expectNotContains(t, res.Body, `id="headless-form"`)
		if card != "" && card != markup {
			t.Errorf("headless entry markup differs on %s", path)
		}
		card = markup
	}
}

func TestDashboardAndPublishDeliverySummary(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{Desktop: true}, nil)
	c := env.loggedIn(admin)
	assertSummary := func(state string, want ...string) {
		t.Helper()
		for _, path := range []string{"/admin", "/admin/publish"} {
			res := c.get(path)
			expectStatus(t, res, http.StatusOK)
			summary := between(t, res.Body, `id="publish-summary"`, "</section>")
			expectContains(t, summary, append([]string{`data-publish-state="` + state + `"`}, want...)...)
		}
	}
	assertSummary("local", "このPCのみ", "読者には届いていません", "仕上がりを見る")
	step := between(t, c.get("/admin").Body, `data-onboarding-step="2"`, "</li>")
	expectContains(t, step, "あとで", `id="onboarding-destination"`)

	form := url.Values{"kind": {"folder"}, "folder_path": {t.TempDir()}, "folder_site_url": {testBaseURL}, "auto_reflect_on_publish": {"0"}}
	expectRedirect(t, c.postForm("/admin/publish", form), "/admin/publish")
	assertSummary("pending", "反映待ち", "自動反映オフ", "サイトに反映")

	if out := c.reflectAndWait(); !out.OK {
		t.Fatalf("initial reflect failed: %s", out.Error)
	}
	setReaderSite(t, env.server, testReaderSite)
	assertSummary("pending", "反映待ち")
	if err := env.server.saveLastOutcome(publishOutcome{OK: false, Message: "接続先に書き込めませんでした", FinishedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	st := env.server.publishState()
	st.mu.Lock()
	st.last = nil
	st.mu.Unlock()
	assertSummary("failed", "接続先に書き込めませんでした", "最後に成功した反映", "再送する")

	if out := c.reflectAndWait(); !out.OK {
		t.Fatalf("headless reflect failed: %s", out.Error)
	}
	assertSummary("external", "データ配信中", `href="`+testReaderSite+`"`, "読者のサイトを開く")
}

// TestPublishSummaryAllStates は publishSummary が返す全ての状態（live・local・external・remote・remote_pending・
// running・failed・pending・folder・published・unknown）を、状態ごとに独立したサーバーで確かめる。
// 公開サーバーへの未反映は基本設定（general）だけでなくテーマ・サイト構成・メディアのどれでも remote_pending になる。
func TestPublishSummaryAllStates(t *testing.T) {
	t.Parallel()
	// connect は、管理者の招待で公開サーバーにつないだ状態にする。
	adminToken := newSyncEnv(t).token("root", auth.RoleAdmin)
	connect := func(t *testing.T, s *Server) {
		t.Helper()
		if err := s.saveRemoteConfig(remoteConfig{URL: "https://pub.example.jp", Token: adminToken}); err != nil {
			t.Fatal(err)
		}
	}
	// reflected は、いま反映が済んで未反映の変更が無い状態にする（最後の反映の開始を未来にし、マニフェストを置く）。
	reflected := func(t *testing.T, s *Server, cfg publishConfig) {
		t.Helper()
		if err := s.savePublishConfig(cfg); err != nil {
			t.Fatal(err)
		}
		if err := upsertSetting(s.db, publishSettingManifestPrefix+cfg.destinationID(), `{"index.html":"x"}`); err != nil {
			t.Fatal(err)
		}
		if err := s.saveReflectSucceeded(time.Now().Add(time.Hour), ""); err != nil {
			t.Fatal(err)
		}
	}
	ok := &publishOutcome{OK: true, FinishedAt: time.Now()}
	netlify := publishConfig{Kind: publishKindNetlify, Netlify: publishNetlifyConfig{SiteID: "site-1"}}
	folder := publishConfig{Kind: publishKindFolder, Folder: publishFolderConfig{Path: t.TempDir()}}

	cases := []struct {
		name    string
		desktop bool
		method  string
		status  publishStatus
		ctx     func() context.Context
		setup   func(t *testing.T, s *Server)
		want    string
	}{
		{name: "live", method: "", want: "live"},
		{name: "local", desktop: true, method: "", want: "local"},
		{name: "external", method: "", setup: func(t *testing.T, s *Server) { setReaderSite(t, s, testReaderSite) }, want: "external"},
		{name: "remote", method: publishMethodRemote, want: "remote"},
		{name: "remote with reader site", method: publishMethodRemote, setup: func(t *testing.T, s *Server) { setReaderSite(t, s, testReaderSite) }, want: "external"},
		{name: "remote_pending general", method: publishMethodRemote, setup: func(t *testing.T, s *Server) { connect(t, s); changeSetting(t, s, "copyright", "(c) 新しい表示") }, want: "remote_pending"},
		{name: "remote_pending theme", method: publishMethodRemote, setup: func(t *testing.T, s *Server) { connect(t, s); changeSetting(t, s, settingTheme, "magazine") }, want: "remote_pending"},
		{name: "remote_pending structure", method: publishMethodRemote, setup: func(t *testing.T, s *Server) { connect(t, s); changeSetting(t, s, settingFrontPage, "research") }, want: "remote_pending"},
		{name: "remote_pending media", method: publishMethodRemote, setup: func(t *testing.T, s *Server) {
			connect(t, s)
			if _, err := s.db.Exec(`INSERT INTO media (id, filename, mime_type, path_original, alt) VALUES ('m', 'm.webp', 'image/webp', 'm.webp', '新しい説明');
				INSERT INTO remote_media (media_id, alt, caption, ai_tags) VALUES ('m', '前の説明', '', '')`); err != nil {
				t.Fatal(err)
			}
		}, want: "remote_pending"},
		{name: "remote_pending beats reader site", method: publishMethodRemote, setup: func(t *testing.T, s *Server) {
			connect(t, s)
			setReaderSite(t, s, testReaderSite)
			changeSetting(t, s, settingTheme, "magazine")
		}, want: "remote_pending"},
		{name: "running", method: publishMethodStatic, status: publishStatus{Running: true}, want: "running"},
		{name: "failed", method: publishMethodStatic, status: publishStatus{Last: &publishOutcome{OK: false, Message: "失敗"}}, want: "failed"},
		{name: "pending never reflected", method: publishMethodStatic, want: "pending"},
		{name: "folder", method: publishMethodStatic, status: publishStatus{Last: ok}, setup: func(t *testing.T, s *Server) { reflected(t, s, folder) }, want: "folder"},
		{name: "published", method: publishMethodStatic, status: publishStatus{Last: ok}, setup: func(t *testing.T, s *Server) { reflected(t, s, netlify) }, want: "published"},
		{name: "external after reflect", method: publishMethodStatic, status: publishStatus{Last: ok}, setup: func(t *testing.T, s *Server) {
			reflected(t, s, netlify)
			setReaderSite(t, s, testReaderSite)
			// データ配信（読者のサイトが別）の反映は index.html を持たない。
			if err := upsertSetting(s.db, publishSettingManifestPrefix+netlify.destinationID(), `{"data.json":"x"}`); err != nil {
				t.Fatal(err)
			}
		}, want: "external"},
		{name: "unknown", method: publishMethodStatic, status: publishStatus{Last: ok}, ctx: func() context.Context {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx
		}, want: "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newTestEnvWith(t, Config{Desktop: tc.desktop}, nil)
			if tc.setup != nil {
				tc.setup(t, env.server)
			}
			ctx := context.Background()
			if tc.ctx != nil {
				ctx = tc.ctx()
			}
			got := env.server.publishSummary(ctx, tc.method, tc.status)
			if got.State != tc.want {
				t.Fatalf("publishSummary state = %q, want %q", got.State, tc.want)
			}
		})
	}
}

// 「読者が見るサイト」に SORUS 自身が読者に見せる URL を入れると、読者向けのページが消える。PC の保存でも公開サーバーの
// sync_settings でも、理由を添えて断り、何も保存しない。
func TestHeadlessExternalSiteRejectsOwnPublicURL(t *testing.T) {
	t.Parallel()
	const reason = "読者向けのページが見られなくなる"
	reject := func(t *testing.T, s *Server, c *client, site string) {
		t.Helper()
		res := c.postForm(headlessSettingsURL, url.Values{"external_site_url": {site}})
		expectStatus(t, res, http.StatusUnprocessableEntity)
		expectContains(t, res.Body, `id="headless-errors"`, reason)
		if got := s.externalSiteURL(); got != "" {
			t.Errorf("saved the site's own URL %q", got)
		}
	}

	t.Run("public site URL", func(t *testing.T) {
		t.Parallel()
		env := newTestEnvWith(t, Config{BaseURL: testBaseURL}, nil)
		c := env.loggedIn(admin)
		for _, site := range []string{testBaseURL, testBaseURL + "/", "HTTPS://Media.Example.ac.jp", env.srv.URL} {
			reject(t, env.server, c, site)
		}
		// 別の URL は、下の階層でも今までどおり保存できる。
		expectRedirect(t, c.postForm(headlessSettingsURL, url.Values{"external_site_url": {testBaseURL + "/magazine"}}),
			headlessSettingsURL+"?flash=headless_saved")
	})

	t.Run("connected server", func(t *testing.T) {
		t.Parallel()
		env := newRemoteEnv(t)
		env.configure("root", auth.RoleAdmin)
		reject(t, env.local.server, env.local.loggedIn(admin), env.remote.srv.URL)
	})

	t.Run("sync_settings", func(t *testing.T) {
		t.Parallel()
		env := newRemoteEnv(t)
		root := env.remote.token("root", auth.RoleAdmin)
		if err := env.remote.server.saveBaseURL(testBaseURL); err != nil {
			t.Fatal(err)
		}
		for _, changes := range [][]string{
			{settingExternalSiteURL, testBaseURL},
			{settingExternalSiteURL, "http://example.com"}, // この要求を受けた場所（call の Host）。
			{"base_url", "https://data.example.jp", settingExternalSiteURL, "https://data.example.jp/"},
		} {
			res := env.remote.call(root, SyncRequest{Action: SyncActionSyncSettings, Settings: changeSettings(t, env.remote.server, changes...)})
			expectSyncStatus(t, res, http.StatusUnprocessableEntity)
		}
		if got := env.remote.server.externalSiteURL(); got != "" {
			t.Errorf("sync_settings saved the site's own URL %q", got)
		}
		// 公開サイトURLを同じ要求で移すなら、元の URL は読者が見るサイトにできる。
		expectSyncStatus(t, env.remote.call(root, SyncRequest{Action: SyncActionSyncSettings,
			Settings: changeSettings(t, env.remote.server, "base_url", "https://data.example.jp", settingExternalSiteURL, testBaseURL)}), http.StatusOK)
	})
}

// 「ほかのサイトやアプリで使う」は、反映するまで外部表示が効いたとは言わず、公開先の画面と同じ状態の行を出す。公開先の
// 記事データは反映済みのときだけ「開く」を出し、まだなら反映する場所へ案内する。
func TestHeadlessPageShowsReflectState(t *testing.T) {
	t.Parallel()
	const (
		dataURL = testBaseURL + "/api-data/site.json"
		open    = `href="` + dataURL + `"`
	)
	page := func(t *testing.T, c *client, state string) (badge, data, body string) {
		t.Helper()
		res := c.get(headlessSettingsURL)
		expectStatus(t, res, http.StatusOK)
		expectContains(t, between(t, res.Body, `id="publish-summary"`, "</section>"), `data-publish-state="`+state+`"`)
		return between(t, res.Body, `id="headless-external-status"`, "</span>"),
			between(t, res.Body, `id="headless-data"`, `id="headless-hook"`), res.Body
	}

	t.Run("static", func(t *testing.T) {
		t.Parallel()
		env := newTestEnvWith(t, Config{Desktop: true}, nil)
		c := env.loggedIn(admin)
		form := url.Values{"kind": {"folder"}, "folder_path": {t.TempDir()}, "folder_site_url": {testBaseURL}, "auto_reflect_on_publish": {"0"}}
		expectRedirect(t, c.postForm("/admin/publish", form), "/admin/publish")
		setReaderSite(t, env.server, testReaderSite)

		badge, data, _ := page(t, c, "pending")
		expectContains(t, badge, "オン・サイトへの反映待ち")
		expectNotContains(t, badge, "停止中")
		expectContains(t, data, `value="`+dataURL+`"`, `href="/admin/publish#publish-reflect-button"`, "サイトに反映")
		expectNotContains(t, data, open)

		if out := c.reflectAndWait(); !out.OK {
			t.Fatalf("reflect failed: %s", out.Error)
		}
		badge, data, _ = page(t, c, "external")
		expectContains(t, badge, "オン（SORUS のページを停止中）")
		expectContains(t, data, open)

		// オフに戻しても、反映するまで SORUS で表示中とは言わない。
		setReaderSite(t, env.server, "")
		badge, _, _ = page(t, c, "pending")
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
		badge, data, _ := page(t, c, "remote_pending")
		expectContains(t, badge, "オン・公開サーバーへの反映待ち")
		expectContains(t, data, `href="/admin/settings/remote#remote-dirty-banner"`)
		expectNotContains(t, data, open)
	})
}
