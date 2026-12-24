package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"sorus/internal/auth"
	"sorus/internal/i18n"
)

// operationsData は「サイト運用」の画面に渡したデータ。
func operationsData(t *testing.T, pages *pageRecorder, c *client) (page, remoteSettingsData) {
	t.Helper()
	p := pages.renderedPage(t, c, operationsPagePath, "settings_operations")
	d, ok := p.Data.(remoteSettingsData)
	if !ok {
		t.Fatalf("settings_operations data = %T, want remoteSettingsData", p.Data)
	}
	return p, d
}

// 「サイト運用」（/admin/settings/operations）は管理者だけが開け、公開サーバーの閲覧制限・メンテナンス表示を扱えるかを
// 「公開サーバー」画面と同じ条件（remoteSettingsData）で渡す。確認・切り替えの API はそのまま残す。
func TestOperationsPage(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	local := env.local
	pages := recordPages(local)
	adm := local.loggedIn(admin)

	// 接続していなければ、閲覧制限・メンテナンス表示は扱えない（画面は接続の案内を出す）。
	p, d := operationsData(t, pages, adm)
	if d.Connected || d.CanManageSiteAccess || d.CanManageMaintenance || d.MaintenancePage != nil {
		t.Errorf("not connected: data = %+v", d)
	}
	if p.Title != translateOr("ja", "operations_title") || p.Title == "operations_title" {
		t.Errorf("title = %q", p.Title)
	}
	if !d.LocalBasicAuth {
		t.Error("server mode has the local Basic authentication setting")
	}

	// 管理者のトークンで接続していれば扱える。
	env.configure("root", auth.RoleAdmin)
	_, d = operationsData(t, pages, adm)
	if !d.Connected || !d.CanManageSiteAccess || !d.CanManageMaintenance || d.MaintenancePage == nil {
		t.Errorf("admin token: data = %+v", d)
	}

	// 管理者以外は開けない。
	for _, u := range []testUser{chief, studentA} {
		expectStatus(t, local.loggedIn(u).get(operationsPagePath), http.StatusForbidden)
	}

	// 既存の API はそのまま使える（管理者だけ）。
	env.configure("root", auth.RoleAdmin)
	for _, path := range []string{"/admin/remote/site-access", "/admin/remote/maintenance", "/admin/remote/ai"} {
		if res := adm.getJSON(path, nil); res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusMethodNotAllowed {
			t.Errorf("GET %s: status %d", path, res.StatusCode)
		}
		expectStatus(t, local.loggedIn(chief).getJSON(path, nil), http.StatusForbidden)
	}
}

// 招待でできない運用（閲覧制限・メンテナンス表示）は、入口・左のメニュー・画面・直接の要求のどれでも、同じ判定で出さず、同じ理由で断る。
// 公開方法を静的サイトに切り替えていても、接続した公開サーバーの運用ができるかは招待で決まる。
func TestOperationsFollowTheInvitation(t *testing.T) {
	t.Parallel()
	for _, method := range []string{publishMethodRemote, publishMethodStatic} {
		for role, can := range map[auth.Role]bool{auth.RoleAdmin: true, auth.RoleEditor: false, auth.RoleWriter: false} {
			t.Run(method+"/"+string(role), func(t *testing.T) {
				t.Parallel()
				env := newRemoteEnv(t)
				env.configure("person", role)
				if method == publishMethodStatic {
					if err := env.local.server.savePublishConfig(publishConfig{Kind: publishKindFolder, Folder: publishFolderConfig{Path: t.TempDir()}}); err != nil {
						t.Fatal(err)
					}
					changeSetting(t, env.local.server, settingPublishActiveMethod, method)
				}
				adm := env.local.loggedIn(admin)
				reason := i18n.Translate("ja", "site_settings_read_only")
				check := func(what string, res *response, refused bool) {
					t.Helper()
					if refused != (res.StatusCode == http.StatusForbidden && strings.Contains(res.Body, reason)) {
						t.Errorf("%s: status %d, refused with the reason = %t, want %t", what, res.StatusCode, !refused, refused)
					}
				}
				for _, path := range []string{"/admin/settings", "/admin/settings/general"} {
					page := adm.get(path)
					expectStatus(t, page, http.StatusOK)
					if got := strings.Contains(page.Body, `href="`+operationsPagePath+`"`); got != can {
						t.Errorf("%s: link to the operations = %t, want %t", path, got, can)
					}
				}
				check("the screen", adm.get(operationsPagePath), !can)
				for _, path := range []string{"/admin/remote/site-access", "/admin/remote/maintenance", "/admin/remote/maintenance/page/download", "/admin/remote/ai"} {
					check("GET "+path, adm.getJSON(path, nil), !can)
				}
				for _, path := range []string{"/admin/remote/site-access", "/admin/remote/maintenance", "/admin/remote/maintenance/page", "/admin/remote/maintenance/apply", "/admin/remote/ai"} {
					check("POST "+path, adm.postJSON(path, url.Values{}, nil), !can)
				}
			})
		}
	}
}

// デスクトップモードでも「サイト運用」を開ける（デスクトップの sorus は公開サーバーへ接続する母艦）。デスクトップには
// この sorus 自身の閲覧制限が無いことを渡す。
func TestOperationsPageDesktop(t *testing.T) {
	t.Parallel()
	env, _ := newDesktopEnv(t)
	pages := recordPages(env)
	c := env.completeSetup()
	_, d := operationsData(t, pages, c)
	if d.Connected || d.LocalBasicAuth {
		t.Errorf("desktop data = %+v", d)
	}
}

// 「スマートフォンで書く」（/admin/settings/mobile）は削除した。
func TestMobileConnectRemoved(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	for _, u := range []testUser{admin, studentA} {
		expectStatus(t, env.loggedIn(u).get("/admin/settings/mobile"), http.StatusNotFound)
	}
	for _, name := range pageNames {
		if name == "settings_mobile" {
			t.Error("settings_mobile must not be registered as a page")
		}
	}
}
