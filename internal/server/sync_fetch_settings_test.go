package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

func TestSyncFetchSettingsRoles(t *testing.T) {
	t.Parallel()
	env := newSyncEnvWith(t, Config{PublicOnly: true}, nil)
	for key, value := range map[string]string{
		"site_name": "公開サイト", "site_name_en": "Public site",
		"site_description": "公開サイトの説明", "site_description_en": "Public site description",
		"copyright": "Example Media", "analytics_tag": `<script src="https://example.com/analytics.js"></script>`,
		"base_url": "https://example.com", settingMultilingualEnabled: "1",
		settingShowAuthor: "1", settingOGImageDesign: "editorial",
		settingExternalSiteURL: "https://www.example.com", settingDeployHookURL: "https://hooks.example.com/build",
	} {
		if err := upsertSetting(env.db, key, value); err != nil {
			t.Fatal(err)
		}
	}
	env.server.setShowAuthor(true)
	for _, role := range []auth.Role{auth.RoleWriter, auth.RoleEditor, auth.RoleAdmin} {
		t.Run(string(role), func(t *testing.T) {
			want := &SyncSettings{
				SiteName: strPtr("公開サイト"), SiteNameEn: strPtr("Public site"),
				SiteDescription: strPtr("公開サイトの説明"), SiteDescriptionEn: strPtr("Public site description"),
				Copyright: strPtr("Example Media"), AnalyticsTag: strPtr(`<script src="https://example.com/analytics.js"></script>`),
				BaseURL: strPtr("https://example.com"), MultilingualEnabled: boolPtr(true),
				ShowAuthor: boolPtr(true), OGImageDesign: strPtr("editorial"), ExternalSiteURL: strPtr("https://www.example.com"),
			}
			// 「公開したら知らせる URL」は秘密の値のため、設定を反映できる管理者のトークンにだけ返す。
			if role == auth.RoleAdmin {
				want.DeployHookURL = strPtr("https://hooks.example.com/build")
			}
			rec := env.call(env.token(string(role), role), SyncRequest{Action: SyncActionFetchSettings})
			expectSyncStatus(t, rec, http.StatusOK)
			got := decodeSync[SyncFetchSettingsResponse](t, rec)
			if got.Action != SyncActionFetchSettings || !reflect.DeepEqual(got.Settings, want) {
				t.Errorf("unexpected settings response: %s", rec.Body.String())
			}
		})
	}
}

func TestSyncFetchSettingsWithoutSavedSiteName(t *testing.T) {
	t.Parallel()
	env := newSyncEnvWith(t, Config{PublicOnly: true}, nil)
	rec := env.call(env.token("writer", auth.RoleWriter), SyncRequest{Action: SyncActionFetchSettings})
	expectSyncStatus(t, rec, http.StatusOK)
	got := decodeSync[SyncFetchSettingsResponse](t, rec)
	if got.Settings == nil {
		t.Fatalf("missing settings: %s", rec.Body.String())
	}
	if name := got.Settings.SiteName; name != nil && *name != "" {
		t.Errorf("unsaved site name = %q, want empty or unset", *name)
	}
}

func TestSyncFetchSettingsFromRemote(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("writer", auth.RoleWriter)
	s := env.local.server
	want := map[string]string{
		"site_name": "公開サイト", "site_name_en": "Public site",
		"site_description": "公開サイトの説明", "site_description_en": "Public site description",
		"copyright": "Example Media", "analytics_tag": `<script src="https://example.com/analytics.js"></script>`,
		"base_url": "https://example.com", settingMultilingualEnabled: "1", settingOGImageDesign: "rich",
	}
	for key, value := range want {
		if err := upsertSetting(env.remote.db, key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.FetchSettingsFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	for key, value := range want {
		if got := env.local.setting(key); got != value {
			t.Errorf("local %s = %q, want %q", key, got, value)
		}
	}
	if s.getSiteName() != "公開サイト" || s.getSiteNameEn() != "Public site" ||
		s.getSiteDescription() != "公開サイトの説明" || s.getBaseURL() != "https://example.com" {
		t.Error("fetched settings were not applied in memory")
	}
	if got := s.siteDescriptionFor("en"); got != "Public site description" {
		t.Errorf("english description after fetch = %q", got)
	}

	if err := upsertSetting(env.local.db, "site_name", "未反映のサイト名"); err != nil {
		t.Fatal(err)
	}
	s.recordRemoteDirty(s.echo.Logger, remoteDirtyGeneral)
	if err := upsertSetting(env.remote.db, "copyright", "Changed copyright"); err != nil {
		t.Fatal(err)
	}
	if err := s.FetchSettingsFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := env.local.setting("site_name"); got != "未反映のサイト名" {
		t.Errorf("unreflected site name overwritten: %q", got)
	}
	if got := env.local.setting("copyright"); got != want["copyright"] {
		t.Errorf("dirty general settings should be preserved together: copyright = %q", got)
	}
}

func TestSyncFetchSettingsKeepsLocalTextWhenRemoteIsEmpty(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("writer", auth.RoleWriter)
	s := env.local.server
	want := map[string]string{
		"site_name": "My Blog", "site_name_en": "My English Blog",
		"site_description": "ローカルサイトの説明", "site_description_en": "Local site description",
		"copyright": "My Blog", "analytics_tag": `<script src="https://example.com/analytics.js"></script>`,
		"base_url": "https://example.com", settingOGImageDesign: "editorial",
	}
	for key, value := range want {
		if err := upsertSetting(env.local.db, key, value); err != nil {
			t.Fatal(err)
		}
	}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		empty := ""
		if err := json.NewEncoder(w).Encode(SyncFetchSettingsResponse{
			Action: SyncActionFetchSettings,
			Settings: &SyncSettings{
				SiteName: &empty, SiteNameEn: &empty, SiteDescription: &empty, SiteDescriptionEn: &empty,
				Copyright: &empty, AnalyticsTag: &empty, BaseURL: &empty, OGImageDesign: &empty,
			},
		}); err != nil {
			t.Error(err)
		}
	}))
	onCleanup(t, remote.Close)
	cfg := s.loadRemoteConfig()
	cfg.URL = remote.URL
	if err := s.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err := s.FetchSettingsFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	for key, value := range want {
		if got := env.local.setting(key); got != value {
			t.Errorf("local %s after fetching empty settings = %q, want %q", key, got, value)
		}
	}
}

func TestSyncFetchSettingsOlderServer(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("writer", auth.RoleWriter)
	s := env.local.server
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req SyncRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Action != SyncActionFetchSettings {
			t.Errorf("request action = %q, decode error = %v", req.Action, err)
		}
		http.Error(w, "unsupported action", http.StatusBadRequest)
	}))
	onCleanup(t, remote.Close)
	cfg := s.loadRemoteConfig()
	cfg.URL = remote.URL
	if err := s.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err := upsertSetting(env.local.db, "site_name", "ローカルサイト"); err != nil {
		t.Fatal(err)
	}
	if err := s.FetchSettingsFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := env.local.setting("site_name"); got != "ローカルサイト" {
		t.Errorf("local site name after unsupported action = %q", got)
	}
}

func TestSyncFetchSettingsKeepsChangesDuringFetch(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("writer", auth.RoleWriter)
	s := env.local.server
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 基本設定の保存直後、未反映の記録を付ける前に公開サーバーから応答が届く。
		if err := upsertSetting(env.local.db, "site_name", "保存したばかりのサイト名"); err != nil {
			t.Error(err)
			http.Error(w, "failed to save a concurrent local change", http.StatusInternalServerError)
			return
		}
		if err := json.NewEncoder(w).Encode(SyncFetchSettingsResponse{
			Action: SyncActionFetchSettings, Settings: &SyncSettings{SiteName: strPtr("公開サイト")},
		}); err != nil {
			t.Error(err)
		}
	}))
	onCleanup(t, remote.Close)
	cfg := s.loadRemoteConfig()
	cfg.URL = remote.URL
	if err := s.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if err := s.FetchSettingsFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := env.local.setting("site_name"); got != "保存したばかりのサイト名" {
		t.Errorf("local change made during fetch was overwritten: %q", got)
	}
}

func TestSyncFetchSettingsBackgroundSync(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("writer", auth.RoleWriter)
	if err := upsertSetting(env.remote.db, "site_name", "公開サイト"); err != nil {
		t.Fatal(err)
	}
	id := seedArticle(t, env.remote.db, article.Article{
		Title: "公開記事", Slug: "published", ContentMarkdown: "公開された本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour),
	})
	env.local.server.StartRemoteBackgroundSync(authUser(studentA), true)
	waitMedia(t, env)

	if got := env.local.setting("site_name"); got != "公開サイト" {
		t.Errorf("local site name after background sync = %q", got)
	}
	if got := env.local.mustGetArticle(id); got.Status != article.StatusPublished || got.ContentMarkdown != "公開された本文" {
		t.Errorf("unexpected article after background sync: %+v", got)
	}
}
