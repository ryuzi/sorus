package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

func setupInviteForm(code string) url.Values {
	return url.Values{
		"mode":             {"invite"},
		"invite_code":      {code},
		"username":         {"hanako"},
		"password":         {"password123"},
		"password_confirm": {"password123"},
	}
}

func setupInviteCode(t *testing.T, endpoint, token string) string {
	t.Helper()
	code, err := EncodeInviteCode(endpoint, token)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func TestSetupInviteJoinsAndSyncs(t *testing.T) {
	t.Parallel()
	remote := newInviteSyncEnvWith(t, Config{PublicOnly: true, SyncAPIPath: newSecretSyncAPIPath(t)})
	const siteName = "公開サイトの名前"
	if err := upsertSetting(remote.db, "site_name", siteName); err != nil {
		t.Fatal(err)
	}
	id := seedArticle(t, remote.db, article.Article{
		Title: "公開記事", Slug: "from-public", ContentMarkdown: "公開された本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour),
	})
	local, _ := newDesktopEnv(t)
	const name = "山田 花子"
	token, _ := remote.recordedToken(name, auth.RoleWriter)
	form := setupInviteForm(setupInviteCode(t, remote.srv.URL+remote.server.cfg.SyncAPIPath, token))
	form.Set("mode", " invite ")
	form.Set("display_name", "フォームの表示名")
	form.Set("site_name", "フォームのサイト名")
	form.Set("site_starter", "docs")

	c := local.newClient()
	c.setupCSRF()
	loc := expectRedirect(t, c.postForm(SetupPath, form), "/admin?flash=remote_joined")
	if c.cookie(auth.SessionCookieName) == "" {
		t.Fatal("setup did not issue a session")
	}
	var user auth.User
	if err := local.db.Get(&user, "SELECT * FROM users"); err != nil {
		t.Fatal(err)
	}
	if user.Username != "hanako" || user.DisplayName != name || user.Role != auth.RoleAdmin ||
		!auth.CheckPassword(form.Get("password"), user.PasswordHash) {
		t.Errorf("unexpected local user: %q %q (%s)", user.Username, user.DisplayName, user.Role)
	}
	wantConfig := remoteConfig{URL: remote.srv.URL, SyncPath: remote.server.cfg.SyncAPIPath, Token: token}
	if got := local.server.loadRemoteConfig(); got != wantConfig {
		t.Error("saved remote config does not match the invite")
	}
	waitMedia(t, &remoteEnv{local: local, remote: remote})
	if got := local.setting("site_name"); got != siteName || local.server.getSiteName() != siteName {
		t.Errorf("site name = %q in DB, %q in memory", got, local.server.getSiteName())
	}
	if got := local.mustGetArticle(id); got.Status != article.StatusPublished || got.ContentMarkdown != "公開された本文" {
		t.Errorf("unexpected synced article: %+v", got)
	}
	if count := local.countRows("SELECT COUNT(*) FROM articles"); count != 1 {
		t.Errorf("article count = %d, want only the synced article", count)
	}
	// 公開サイトの設定は公開サーバーから受け取るため、この PC の始めの内容は作らない。
	if n := local.countRows(`SELECT COUNT(*) FROM settings WHERE key = ?`, settingFrontSections); n != 0 {
		t.Error("the setup wrote a starter front page on an invited PC")
	}
	dashboard := c.get(loc)
	expectStatus(t, dashboard, http.StatusOK)
	expectContains(t, dashboard.Body, siteName, name)
}

func TestSetupInviteErrorsKeepForm(t *testing.T) {
	t.Parallel()
	var pings atomic.Int32
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pings.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	onCleanup(t, refusing.Close)
	unreachable := httptest.NewServer(http.NotFoundHandler())
	unreachable.Close()
	_, priv, err := auth.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	token, claims, err := auth.IssueTokenClaims(priv, "山田 花子", string(auth.RoleWriter), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	code := setupInviteCode(t, refusing.URL+DefaultSyncAPIPath, token)
	unreachableCode := setupInviteCode(t, unreachable.URL+DefaultSyncAPIPath, token)
	local, _ := newDesktopEnv(t)
	c := local.newClient()
	c.setupCSRF()
	for _, tc := range []struct {
		name, field, value, message string
		expired                     bool
		pings                       int32
	}{
		{name: "missing code", field: "invite_code", message: "招待コードを貼り付けてください"},
		{name: "invalid code", field: "invite_code", value: "sorus-invite:broken", message: "招待コードの形式が正しくありません"},
		{name: "expired code", expired: true, message: "有効期限が切れています"},
		{name: "invalid username", field: "username", value: "x", message: "ユーザー名は半角"},
		{name: "short password", field: "password", value: "short", message: "8文字以上"},
		{name: "long password", field: "password", value: strings.Repeat("あ", 25), message: "半角72文字以内"},
		{name: "password mismatch", field: "password_confirm", value: "password124", message: "一致しません"},
		{name: "unreachable server", field: "invite_code", value: unreachableCode, message: "接続できませんでした"},
		{name: "token refused", message: "まだ参加していません", pings: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.expired {
				local.server.setNow(func() time.Time { return time.Unix(claims.ExpiresAt, 0) })
				onCleanup(t, func() { local.server.setNow(nil) })
			}
			form := setupInviteForm(code)
			if tc.field != "" {
				form.Set(tc.field, tc.value)
			}
			res := c.postForm(SetupPath, form)
			expectStatus(t, res, http.StatusUnprocessableEntity)
			expectContains(t, res.Body, tc.message, `id="setup-errors"`, ">"+form.Get("invite_code")+"</textarea>")
			expectNotContains(t, tagWithID(t, res.Body, "setup-invite-form"), "hidden")
			expectContains(t, tagWithID(t, res.Body, "setup-form"), "hidden")
			expectContains(t, tagWithID(t, res.Body, "setup-invite-username"), `value="`+form.Get("username")+`"`)
			expectNotContains(t, res.Body, "password123", "password124")
			if got := pings.Swap(0); got != tc.pings {
				t.Errorf("connection checks = %d, want %d", got, tc.pings)
			}
			if n := local.countRows("SELECT COUNT(*) FROM users"); n != 0 {
				t.Errorf("users = %d after rejected setup", n)
			}
			if n := local.countRows("SELECT COUNT(*) FROM articles"); n != 0 {
				t.Errorf("articles = %d after rejected setup", n)
			}
			if n := local.countRows("SELECT COUNT(*) FROM settings WHERE key IN ('site_name', 'remote_url', 'remote_sync_path', 'remote_token')"); n != 0 {
				t.Errorf("setup settings count = %d after rejected setup, want 0", n)
			}
			if c.cookie(auth.SessionCookieName) != "" || local.server.loadRemoteConfig().connected() {
				t.Error("rejected setup logged in or saved a connection")
			}
		})
	}
}

func TestRemoteJoinFromSettingsStartsInitialSync(t *testing.T) {
	t.Parallel()
	env := newInviteRemoteEnv(t)
	// 設定を反映できない編集者の招待では、公開サイトの設定は公開サーバーのものになる（公開サーバーで設定していない項目も）。
	for key, value := range map[string]string{"site_name": "My Blog", "site_description": "ローカルサイトの説明", "copyright": "My Blog"} {
		changeSetting(t, env.local.server, key, value)
	}
	want := map[string]string{"site_name": "公開サイト", settingOGImageDesign: "editorial"}
	for key, value := range want {
		changeSetting(t, env.remote.server, key, value)
	}
	id := seedArticle(t, env.remote.db, article.Article{
		Title: "公開記事", Slug: "from-public", ContentMarkdown: "公開された本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour),
	})
	code, _ := env.inviteFor("花子", auth.RoleEditor)
	c := env.local.loggedIn(admin)
	expectRedirect(t, c.postForm("/admin/settings/remote/join", url.Values{"invite_code": {code}}),
		"/admin/settings/remote?flash=remote_joined")
	waitMedia(t, env)
	for key, value := range want {
		if got := env.local.setting(key); got != value {
			t.Errorf("local %s after joining from settings = %q, want %q", key, got, value)
		}
	}
	if n := env.local.countRows(`SELECT COUNT(*) FROM settings WHERE key IN ('site_description', 'copyright')`); n != 0 {
		t.Errorf("%d settings that never reach the public server remain", n)
	}
	if got := env.local.server.getSiteName(); got != want["site_name"] {
		t.Errorf("in-memory site name after joining from settings = %q, want %q", got, want["site_name"])
	}
	if got := env.local.mustGetArticle(id); got.Status != article.StatusPublished || got.ContentMarkdown != "公開された本文" {
		t.Errorf("unexpected synced article: %+v", got)
	}
}

func TestDashboardOnboardingAfterSetupInvite(t *testing.T) {
	t.Parallel()
	remote := newInviteSyncEnvWith(t, Config{PublicOnly: true})
	for _, role := range []auth.Role{auth.RoleWriter, auth.RoleEditor, auth.RoleAdmin} {
		t.Run(string(role), func(t *testing.T) {
			local, _ := newDesktopEnv(t)
			c := local.newClient()
			c.setupCSRF()
			token, _ := remote.recordedToken(strings.Repeat("名", maxSetupDisplayName+1), role)
			form := setupInviteForm(setupInviteCode(t, remote.srv.URL+remote.server.cfg.SyncAPIPath, token))
			loc := expectRedirect(t, c.postForm(SetupPath, form), "/admin?flash=remote_joined")
			waitMedia(t, &remoteEnv{local: local, remote: remote})
			page := c.get(loc)
			expectStatus(t, page, http.StatusOK)
			if role == auth.RoleWriter {
				expectNotContains(t, page.Body, `id="dashboard-onboarding"`)
			} else {
				expectContains(t, page.Body, `id="dashboard-onboarding"`, `data-onboarding-step="2" data-done="true"`)
			}
			var name string
			if err := local.db.Get(&name, "SELECT display_name FROM users"); err != nil {
				t.Fatal(err)
			}
			if name != strings.Repeat("名", maxSetupDisplayName) {
				t.Errorf("display name = %q, want the first %d characters of the invite name", name, maxSetupDisplayName)
			}
		})
	}
}

func TestSetupCreateModeCompatibility(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, mode string }{{"explicit create", "create"}, {"legacy form", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			local, _ := newDesktopEnv(t)
			c := local.newClient()
			c.setupCSRF()
			form := setupForm()
			if tc.mode != "" {
				form.Set("mode", tc.mode)
			}
			form.Set("site_name", "")
			res := c.postForm(SetupPath, form)
			expectStatus(t, res, http.StatusUnprocessableEntity)
			expectNotContains(t, tagWithID(t, res.Body, "setup-form"), "hidden")
			expectContains(t, tagWithID(t, res.Body, "setup-invite-form"), "hidden")
			form.Set("site_name", "学生新聞")
			form.Set("site_starter", "docs")
			form.Set("invite_code", "sorus-invite:broken")
			expectRedirect(t, c.postForm(SetupPath, form), "/admin")
			expectStatus(t, c.get("/admin"), http.StatusOK)
			if got := local.setting("site_name"); got != "学生新聞" {
				t.Errorf("site name = %q", got)
			}
			if n := local.countRows("SELECT COUNT(*) FROM articles WHERE kind = 'page'"); n != 2 {
				t.Errorf("starter pages = %d, want 2", n)
			}
		})
	}
}
