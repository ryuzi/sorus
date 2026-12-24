package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"sorus/internal/auth"
)

// 同じサイトとみなすのは、http と https、www の有無、末尾の /、ホストの大文字小文字、スキームの既定のポートだけが違う URL。
func TestPublicSameSiteURL(t *testing.T) {
	t.Parallel()
	const base = "https://example.jp/blog"
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{base, "https://example.jp/blog", true},
		{base, "http://example.jp/blog", true},
		{base, "https://www.example.jp/blog", true},
		{base, "http://WWW.Example.JP/blog/", true},
		{base, "https://example.jp:443/blog", true},
		{base, "http://example.jp:80/blog//", true},
		{"https://example.jp", "http://www.example.jp/", true},
		{"https://example.jp:8443/a", "http://www.example.jp:8443/a/", true},
		{base, "https://example.jp:8443/blog", false},
		{base, "http://example.jp:443/blog", false},
		{base, "https://example.jp:80/blog", false},
		{base, "https://example.jp", false},
		{base, "https://example.jp/Blog", false},
		{base, "https://example.jp/blog/magazine", false},
		{base, "https://data.example.jp/blog", false},
		{base, "https://www2.example.jp/blog", false},
		{base, "https://example.com/blog", false},
		{base, "", false},
		{"", "", false},
		{"not a url", "not a url", false},
	} {
		if got := sameSiteURL(tc.a, tc.b); got != tc.want {
			t.Errorf("sameSiteURL(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
		if got := sameSiteURL(tc.b, tc.a); got != tc.want {
			t.Errorf("sameSiteURL(%q, %q) = %v, want %v", tc.b, tc.a, got, tc.want)
		}
	}
}

const readerSiteReason = "読者向けのページが見られなくなる"

// 「読者が見るサイト」を入れたあとで、公開サイトURL・公開先を同じサイトにする操作は、どの保存の経路でも理由を添えて断り、
// 何も保存しない。
func TestPublicURLRejectsReaderSite(t *testing.T) {
	t.Parallel()
	const reader = "https://www.example.jp"

	t.Run("general settings", func(t *testing.T) {
		t.Parallel()
		env := newTestEnvWith(t, Config{BaseURL: testBaseURL}, nil)
		c := env.loggedIn(admin)
		setReaderSite(t, env.server, reader)
		before := env.server.getSiteName()
		res := c.postForm("/admin/settings/general", url.Values{"site_name": {"変更後"}, "base_url": {"http://example.jp/"}})
		expectStatus(t, res, http.StatusUnprocessableEntity)
		expectContains(t, res.Body, readerSiteReason, reader)
		if got := env.server.getBaseURL(); got != testBaseURL {
			t.Errorf("base URL = %q, want unchanged", got)
		}
		if got := env.server.getSiteName(); got != before {
			t.Errorf("site name = %q, want unchanged", got)
		}
		expectRedirect(t, c.postForm("/admin/settings/general", url.Values{"site_name": {"変更後"}, "base_url": {"https://data.example.jp"}}),
			"/admin/settings/general")
	})

	t.Run("publish destination", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name, reader string
			form         url.Values
		}{
			{"folder", reader, url.Values{"kind": {"folder"}, "folder_path": {t.TempDir()}, "folder_site_url": {"http://example.jp"}}},
			{"server", reader, url.Values{"kind": {"server"}, "protocol": {"sftp"}, "host": {"ftp.example.jp"}, "user": {"u"},
				"password": {"p"}, "root": {"/public_html"}, "server_site_url": {"https://example.jp/"}}},
			{"s3", reader, url.Values{"kind": {"s3"}, "s3_endpoint": {"https://s3.example.net"}, "s3_bucket": {"site"},
				"s3_access_key_id": {"id"}, "s3_secret_access_key": {"secret"}, "s3_site_url": {reader}}},
			{"github", "https://owner.github.io/blog", url.Values{"kind": {"github"}, "github_owner": {"Owner"},
				"github_repository": {"blog"}, "github_token": {"token"}}},
			{"cloudflare", "https://media.pages.dev", url.Values{"kind": {"cloudflare"},
				"cf_account_id": {"0123456789abcdef0123456789abcdef"}, "cf_project": {"media"}, "cf_api_token": {"token"}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				env := newTestEnvWith(t, Config{Desktop: true}, nil)
				c := env.loggedIn(admin)
				setReaderSite(t, env.server, tc.reader)
				before := env.server.getBaseURL()
				res := c.postForm("/admin/publish", tc.form)
				expectStatus(t, res, http.StatusUnprocessableEntity)
				expectContains(t, res.Body, `id="publish-errors"`, readerSiteReason)
				if env.server.loadPublishConfig().configured() {
					t.Error("destination was saved")
				}
				if got := env.server.getBaseURL(); got != before {
					t.Errorf("base URL = %q, want %q", got, before)
				}
			})
		}
	})

	t.Run("sync_settings base URL only", func(t *testing.T) {
		t.Parallel()
		env := newRemoteEnv(t)
		root := env.remote.token("root", auth.RoleAdmin)
		setReaderSite(t, env.remote.server, reader)
		if err := env.remote.server.saveBaseURL(testBaseURL); err != nil {
			t.Fatal(err)
		}
		res := env.remote.call(root, SyncRequest{Action: SyncActionSyncSettings,
			Settings: changeSettings(t, env.remote.server, "base_url", "http://example.jp")})
		expectSyncStatus(t, res, http.StatusUnprocessableEntity)
		if got := env.remote.server.getBaseURL(); got != testBaseURL {
			t.Errorf("base URL = %q, want unchanged", got)
		}
		// 「読者が見るサイト」を同じ要求で消すなら、そのサイトの URL を公開サイトURLにできる。
		expectSyncStatus(t, env.remote.call(root, SyncRequest{Action: SyncActionSyncSettings,
			Settings: changeSettings(t, env.remote.server, "base_url", reader, settingExternalSiteURL, "")}), http.StatusOK)
	})

	// 保存の操作を通らない形で同じサイトになった場合も、反映は読者のサイトを記事データだけで置き換える前に止まる。
	t.Run("reflect", func(t *testing.T) {
		t.Parallel()
		env := newTestEnvWith(t, Config{Desktop: true}, nil)
		c := env.loggedIn(admin)
		dir := t.TempDir()
		saveFolderDestination(t, c, dir)
		setReaderSite(t, env.server, "http://www.media.example.ac.jp")
		out := c.reflectAndWait()
		if out.OK {
			t.Fatal("reflect overwrote the reader site")
		}
		expectContains(t, out.Message, readerSiteReason)
		if files := filesIn(t, dir); len(files) != 0 {
			t.Errorf("reflect wrote %v", files)
		}
	})
}

// 公開先が教える URL（Netlify）を公開サイトURLにする反映でも、「読者が見るサイト」と同じなら何も送らない。
func TestPublicURLFromNetlifyRejectsReaderSite(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/sites/site-123" {
			t.Errorf("unexpected Netlify request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"id":"site-123","ssl_url":"https://example.netlify.app"}`))
	}))
	defer api.Close()
	oldAPI := publishNetlifyAPI
	publishNetlifyAPI = api.URL + "/api/v1"
	defer func() { publishNetlifyAPI = oldAPI }()

	for _, base := range []string{"", testBaseURL} {
		env := newTestEnv(t)
		if err := env.server.saveBaseURL(base); err != nil {
			t.Fatal(err)
		}
		if err := env.server.savePublishConfig(publishConfig{Kind: publishKindNetlify, Netlify: publishNetlifyConfig{SiteID: "site-123", Token: "token"}}); err != nil {
			t.Fatal(err)
		}
		setReaderSite(t, env.server, "https://example.netlify.app")
		out := env.server.runReflect(context.Background(), &publishState{}, publishTriggerManual)
		if out.OK {
			t.Fatal("reflect overwrote the reader site")
		}
		expectContains(t, out.Message, readerSiteReason)
		if got := env.server.getSetting("base_url", ""); got != base {
			t.Errorf("base_url = %q, want %q", got, base)
		}
	}
}

// 公開先の画面の入口は、反映するまで「外部サイトで表示中」と言わず、専用画面と同じ状態の言葉を出す。
func TestHeadlessEntryShowsReflectState(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{Desktop: true}, nil)
	c := env.loggedIn(admin)
	card := func() string {
		t.Helper()
		res := c.get("/admin/publish")
		expectStatus(t, res, http.StatusOK)
		return between(t, res.Body, `id="headless-entry"`, "</a>")
	}
	saveFolderDestination(t, c, t.TempDir())
	setReaderSite(t, env.server, testReaderSite)
	expectContains(t, card(), "オン・サイトへの反映待ち")
	expectNotContains(t, card(), "表示中")

	if out := c.reflectAndWait(); !out.OK {
		t.Fatalf("reflect failed: %s", out.Error)
	}
	expectContains(t, card(), "外部サイトで表示中")
}
