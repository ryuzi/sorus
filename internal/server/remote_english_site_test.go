package server

import (
	"net/http"
	"strings"
	"testing"

	"sorus/internal/auth"
)

// 英語のサイト名と説明も反映で届き、公開サーバーの英語ページに出る。変えれば基本設定の未反映になる。
func TestRemoteSettingsPushEnglishSiteInfo(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t)
	e.configure("root", auth.RoleAdmin)
	adm := e.local.loggedIn(admin)
	form := generalSettingsForm()
	form.Set("multilingual_enabled", "1")
	expectRedirect(t, adm.postForm("/admin/settings/general", form), "/admin/settings/general?flash=settings_saved")
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, nil), http.StatusOK)
	if got := e.local.remoteDirtyList(); got != "" {
		t.Fatalf("unreflected = %q, want %q", got, "")
	}
	form.Set("site_name_en", "Lab Journal")
	form.Set("site_description_en", "Notes from our lab")
	expectRedirect(t, adm.postForm("/admin/settings/general", form), "/admin/settings/general?flash=settings_saved")
	if got := e.local.remoteDirtyList(); got != "general" {
		t.Fatalf("unreflected = %q, want %q", got, "general")
	}
	var out struct {
		Settings map[string]any `json:"settings"`
	}
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, &out), http.StatusOK)
	if got := e.local.remoteDirtyList(); got != "" {
		t.Fatalf("unreflected = %q, want %q", got, "")
	}
	for key, want := range map[string]string{"site_name_en": "Lab Journal", "site_description_en": "Notes from our lab"} {
		if got := e.remote.setting(key); got != want || out.Settings[key] != want {
			t.Errorf("%s: public server %q, response %v, want %q", key, got, out.Settings[key], want)
		}
	}
	if got := e.remote.server.getSiteNameEn(); got != "Lab Journal" {
		t.Errorf("in-memory English site name = %q", got)
	}
	long := strings.Repeat("a", maxSettingRunes+1)
	for _, key := range []string{"site_name_en", "site_description_en"} {
		expectSyncStatus(t, e.remote.call(e.remote.token("root", auth.RoleAdmin), map[string]any{"action": SyncActionSyncSettings,
			"settings": map[string]any{key: long}}), http.StatusUnprocessableEntity)
	}
	// 空にすると公開サーバーでも空になる（日本語の値を出す）。
	form.Set("site_name_en", "")
	expectRedirect(t, adm.postForm("/admin/settings/general", form), "/admin/settings/general?flash=settings_saved")
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, nil), http.StatusOK)
	if got := e.remote.setting("site_name_en"); got != "" || e.remote.server.getSiteNameEn() != "" {
		t.Errorf("cleared English site name = %q", got)
	}
}
