package server

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// 公開サイトの基本設定の例。
var testSiteValues = map[string]string{
	"site_name": "公開サイト", "site_name_en": "Public site",
	"site_description": "公開サイトの説明", "site_description_en": "Public site description",
	"copyright": "Example Media", "analytics_tag": `<script src="https://example.com/analytics.js"></script>`,
	"base_url": "https://example.com", settingMultilingualEnabled: "1", settingShowAuthor: "1", settingOGImageDesign: "rich",
	settingExternalSiteURL: "https://www.example.com",
}

func saveSettings(t *testing.T, e *testEnv, values map[string]string) {
	t.Helper()
	for key, value := range values {
		changeSetting(t, e.server, key, value)
	}
}

// 「公開したら知らせる URL」は秘密の値のため、設定を反映できる管理者のトークンにだけ返す。ほかの設定はどの招待にも返す。
func TestSyncFetchSettingsRoles(t *testing.T) {
	t.Parallel()
	env := newSyncEnvWith(t, Config{PublicOnly: true}, nil)
	saveSettings(t, env.testEnv, testSiteValues)
	const hook = "https://hooks.example.com/build"
	saveSettings(t, env.testEnv, map[string]string{settingDeployHookURL: hook})
	for _, role := range []auth.Role{auth.RoleWriter, auth.RoleEditor, auth.RoleAdmin} {
		t.Run(string(role), func(t *testing.T) {
			want := maps.Clone(testSiteValues)
			if role == auth.RoleAdmin {
				want[settingDeployHookURL] = hook
			}
			rec := env.call(env.token(string(role), role), SyncRequest{Action: SyncActionFetchSettings})
			expectSyncStatus(t, rec, http.StatusOK)
			got := decodeSync[SyncFetchSettingsResponse](t, rec)
			if got.Action != SyncActionFetchSettings || got.State == nil || !maps.Equal(got.State.Settings, want) {
				t.Errorf("unexpected settings response: %s", rec.Body.String())
			}
		})
	}
}

// 一度も設定していない項目は返さない（空にした項目と見分ける）。
func TestSyncFetchSettingsTellsUnsetFromEmpty(t *testing.T) {
	t.Parallel()
	env := newSyncEnvWith(t, Config{PublicOnly: true}, nil)
	saveSettings(t, env.testEnv, map[string]string{"site_description": ""})
	rec := env.call(env.token("writer", auth.RoleWriter), SyncRequest{Action: SyncActionFetchSettings})
	expectSyncStatus(t, rec, http.StatusOK)
	if got := decodeSync[SyncFetchSettingsResponse](t, rec).State.Settings; !maps.Equal(got, map[string]string{"site_description": ""}) {
		t.Errorf("settings = %v, want only an empty site_description", got)
	}
}

func TestSyncSettingsFromRemote(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	s := env.local.server
	saveSettings(t, env.remote.testEnv, testSiteValues)
	if err := s.SyncSettingsFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	for key, value := range testSiteValues {
		if got := env.local.setting(key); got != value {
			t.Errorf("local %s = %q, want %q", key, got, value)
		}
	}
	// 起動し直さなくても、メモリに持つ値に出る。
	if s.getSiteName() != "公開サイト" || s.getSiteNameEn() != "Public site" ||
		s.getSiteDescription() != "公開サイトの説明" || s.getBaseURL() != "https://example.com" || !s.getShowAuthor() {
		t.Error("fetched settings were not applied in memory")
	}
	if got := s.siteDescriptionFor("en"); got != "Public site description" {
		t.Errorf("english description after fetch = %q", got)
	}
	expectDirty(t, env, "")

	// 項目ごとにそろえる。この PC で変えた項目は残し、ほかの項目は公開サーバーの値になる（空にした変更も）。
	changeSetting(t, s, "site_name", "未反映のサイト名")
	saveSettings(t, env.remote.testEnv, map[string]string{"copyright": "Changed copyright", "site_description": ""})
	if err := s.SyncSettingsFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"site_name": "未反映のサイト名", "copyright": "Changed copyright", "site_description": ""} {
		if got := env.local.setting(key); got != want {
			t.Errorf("local %s = %q, want %q", key, got, want)
		}
	}
	expectDirty(t, env, "general")
}

// 公開サーバーで一度も設定していない項目は、この PC の値を変えない。
func TestSyncSettingsFromRemoteKeepsWhatServerNeverSet(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	saveSettings(t, env.local, testSiteValues)
	if err := env.local.server.SyncSettingsFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	for key, value := range testSiteValues {
		if got := env.local.setting(key); got != value {
			t.Errorf("local %s = %q, want %q", key, got, value)
		}
	}
	expectDirty(t, env, "general")
}

// 応答を待つ間にこの PC で保存した変更は、取り込んだ値で上書きしない。
func TestSyncSettingsFromRemoteKeepsChangesDuringFetch(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	s := env.local.server
	saveSettings(t, env.remote.testEnv, map[string]string{"site_name": "公開サイト"})
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := upsertSetting(env.local.db, "site_name", "保存したばかりのサイト名"); err != nil {
			t.Error(err)
		}
		env.remote.server.Handler().ServeHTTP(w, r)
	}))
	onCleanup(t, remote.Close)
	cfg := s.loadRemoteConfig()
	cfg.URL = remote.URL
	if err := s.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncSettingsFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := env.local.setting("site_name"); got != "保存したばかりのサイト名" {
		t.Errorf("local change made during fetch was overwritten: %q", got)
	}
	expectDirty(t, env, "general")
}

// 参加した直後のバックグラウンド同期で、設定と公開済みの記事を取り込む。
func TestSyncFetchSettingsBackgroundSync(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("writer", auth.RoleWriter)
	saveSettings(t, env.remote.testEnv, map[string]string{"site_name": "公開サイト"})
	id := seedArticle(t, env.remote.db, article.Article{
		Title: "公開記事", Slug: "published", ContentMarkdown: "公開された本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour),
	})
	env.local.server.StartRemoteBackgroundSync(authUser(studentA))
	waitMedia(t, env)

	if got := env.local.setting("site_name"); got != "公開サイト" {
		t.Errorf("local site name after background sync = %q", got)
	}
	if got := env.local.mustGetArticle(id); got.Status != article.StatusPublished || got.ContentMarkdown != "公開された本文" {
		t.Errorf("unexpected article after background sync: %+v", got)
	}
}
