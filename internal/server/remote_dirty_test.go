package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/labstack/echo/v4"

	"sorus/internal/auth"
	"sorus/internal/theme"
)

// pageRecorder は描画したページのデータ（page）を記録してから、元の Renderer で描く。テンプレートの見た目に頼らずに、
// ハンドラが layout.html やページに渡す値を確かめる。
type pageRecorder struct {
	echo.Renderer
	mu    sync.Mutex
	pages map[string]page
}

func (r *pageRecorder) Render(w io.Writer, name string, data any, c echo.Context) error {
	if p, ok := data.(page); ok {
		r.mu.Lock()
		r.pages[name] = p
		r.mu.Unlock()
	}
	return r.Renderer.Render(w, name, data, c)
}

// recordPages は env のサーバーが描くページのデータを記録する。
func recordPages(env *testEnv) *pageRecorder {
	r := &pageRecorder{Renderer: env.server.echo.Renderer, pages: map[string]page{}}
	env.server.echo.Renderer = r
	return r
}

// last は最後に描いたページ name のデータ。
func (r *pageRecorder) last(t *testing.T, name string) page {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.pages[name]
	if !ok {
		t.Fatalf("page %q was not rendered", name)
	}
	return p
}

// renderedPage は c で path を開き、描いたページ name のデータを返す。
func (r *pageRecorder) renderedPage(t *testing.T, c *client, path, name string) page {
	t.Helper()
	expectStatus(t, c.get(path), http.StatusOK)
	return r.last(t, name)
}

func (e *testEnv) remoteDirtyList() string {
	return strings.Join(e.server.remoteDirty(e.t.Context()), ",")
}

// changeSetting は PC の設定 key を value にする（画面の操作を通さない）。公開サーバーと最後にそろった値と違えば未反映になる。
func changeSetting(t *testing.T, s *Server, key, value string) {
	t.Helper()
	if err := writeSiteSetting(t.Context(), s.db, key, value); err != nil {
		t.Fatal(err)
	}
	s.reloadSiteInfo()
}

// changeEveryKind は基本設定・外観・サイト構成を画面から1つずつ変える。公開サーバーへ反映できる管理者には、管理画面の共通バナー
// （「公開サーバーへ反映する」のボタン）が出る。
func changeEveryKind(t *testing.T, adm *client) {
	t.Helper()
	saveStructure(t, adm, "ニュース")
	expectRedirect(t, adm.postForm("/admin/settings/theme/card-images", url.Values{settingShowFrontCardImages: {"1"}}),
		"/admin/settings/theme?flash=card_images_saved#card-images")
	saveGeneral(t, adm, url.Values{"site_name": {"反映前のサイト名"}})
}

// saveStructure はサイト構成をメニュー1行で保存する。
func saveStructure(t *testing.T, adm *client, label string) {
	t.Helper()
	expectRedirect(t, adm.postForm("/admin/settings/structure", structureForm([][3]string{{"url", "https://www.example.ac.jp/", label}}, "")),
		"/admin/settings/structure?flash=structure_saved")
}

// 公開サーバーと最後にそろった値と違う設定が未反映になり、共通のバナーのデータ（page.RemoteDirty・RemoteCanPushSettings）に出る。
// 「公開サーバーへ反映する」が成功するか、元の値に戻すと消える。
func TestRemoteDirtyComparesAndClearsByPush(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	local := env.local
	adm := local.loggedIn(admin)
	pages := recordPages(local)

	// 接続していないあいだは、未反映は無い。
	expectRedirect(t, adm.postForm("/admin/settings/general", generalSettingsForm()), "/admin/settings/general?flash=settings_saved")
	expectRedirect(t, adm.postForm("/admin/settings/theme", url.Values{"theme": {"magazine"}}), "/admin/settings/theme?flash=theme_saved")
	saveStructure(t, adm, "研究室")
	if p := pages.renderedPage(t, adm, "/admin", "dashboard"); local.remoteDirtyList() != "" || len(p.RemoteDirty) != 0 || p.RemoteCanPushSettings {
		t.Errorf("not connected: page = %v %v", p.RemoteDirty, p.RemoteCanPushSettings)
	}

	// つなぐ前に設定したものは、公開サーバーへまだ届いていない。
	env.configure("root", auth.RoleAdmin)
	expectDirty(t, env, "general,theme,structure")
	pushToServer(t, adm)
	if p := pages.renderedPage(t, adm, "/admin", "dashboard"); len(p.RemoteDirty) != 0 || !p.RemoteCanPushSettings {
		t.Errorf("connected and clean: page = %v %v", p.RemoteDirty, p.RemoteCanPushSettings)
	}

	// 変えた順ではなく、基本設定・外観・サイト構成の順に並べる。
	changeEveryKind(t, adm)
	p := pages.renderedPage(t, adm, "/admin/settings/general", "settings_general")
	if strings.Join(p.RemoteDirty, ",") != "general,theme,structure" || !p.RemoteCanPushSettings {
		t.Errorf("admin page = %v %v", p.RemoteDirty, p.RemoteCanPushSettings)
	}
	// 編集長にも未反映は見えるが、反映はできない（管理者だけ）。
	p = pages.renderedPage(t, local.loggedIn(chief), "/admin", "dashboard")
	if strings.Join(p.RemoteDirty, ",") != "general,theme,structure" || p.RemoteCanPushSettings {
		t.Errorf("editor page = %v %v", p.RemoteDirty, p.RemoteCanPushSettings)
	}

	// 元の値に戻した項目は、変えていないのと同じになる。
	saveStructure(t, adm, "研究室")
	expectDirty(t, env, "general,theme")

	pushToServer(t, adm)
	expectDirty(t, env, "")
	if got := env.remote.setting("site_name"); got != "反映前のサイト名" {
		t.Errorf("remote site_name = %q", got)
	}

	// 失敗した反映（設定を反映できない招待）では、公開サーバーは変わらない。その招待では届かないため、未反映とも言わない。
	saveStructure(t, adm, "お知らせ")
	env.configure("sato", auth.RoleEditor)
	expectStatus(t, adm.postJSON(testPushPath, nil, nil), http.StatusForbidden)
	if got := env.remote.setting(settingSiteMenu); strings.Contains(got, "お知らせ") {
		t.Errorf("remote menu after a rejected push = %s", got)
	}
	if p := pages.renderedPage(t, adm, "/admin", "dashboard"); len(p.RemoteDirty) != 0 || p.RemoteCanPushSettings {
		t.Errorf("editor token: page = %v %v", p.RemoteDirty, p.RemoteCanPushSettings)
	}
}

// サイト基本設定の保存は、公開サーバーへ送る項目（サイト名・説明・公開サイトの URL・著作権表示・アクセス解析タグ）が
// 変わったときだけ未反映にする。この sorus 自身の閲覧制限（basic_auth_*）だけの変更は未反映にしない。
func TestRemoteDirtyGeneralIgnoresBasicAuthOnly(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	local := env.local
	adm := local.loggedIn(admin)
	expectRedirect(t, adm.postForm("/admin/settings/general", generalSettingsForm()), "/admin/settings/general?flash=settings_saved")
	env.configure("root", auth.RoleAdmin)
	pushToServer(t, adm)

	enableBasicAuth(t, adm, testBasicAuthUser, testBasicAuthPass)
	if got := local.remoteDirtyList(); got != "" {
		t.Fatalf("basic auth only change made general dirty: %q", got)
	}
	// 同じ内容でもう一度保存しても、送る値は変わらない。
	form := generalSettingsForm()
	form.Set("basic_auth_revision", siteSettingsRevision(t, adm))
	form.Set("basic_auth_enabled", "1")
	form.Set("basic_auth_user", testBasicAuthUser)
	expectRedirect(t, adm.postForm("/admin/settings/general", form), "/admin/settings/general?flash=settings_saved")
	if got := local.remoteDirtyList(); got != "" {
		t.Fatalf("unchanged save made general dirty: %q", got)
	}

	form.Set("basic_auth_revision", siteSettingsRevision(t, adm))
	form.Set("site_description", "説明を変えた")
	expectRedirect(t, adm.postForm("/admin/settings/general", form), "/admin/settings/general?flash=settings_saved")
	if got := local.remoteDirtyList(); got != "general" {
		t.Fatalf("description change: dirty = %q", got)
	}
}

// 使っているテーマのファイルを取り込み直すと未反映になる。使っていないテーマの取り込み・削除は、公開サイトを変えないため未反映にしない。
func TestRemoteDirtyThemeInstallAndUninstall(t *testing.T) {
	t.Parallel()
	env, _, _ := newRemoteThemeEnv(t, false)
	adm := env.local.loggedIn(admin)
	install := func(files map[string]string) {
		t.Helper()
		expectStatus(t, adm.postThemeZip("lab.zip", testThemeZip(t, "lab-theme", files)), http.StatusSeeOther)
	}
	files := testThemeFiles("lab-theme", "研究室テーマ")
	install(files)
	expectDirty(t, env, "")
	expectRedirect(t, adm.postForm("/admin/settings/theme", url.Values{"theme": {"lab-theme"}}), "/admin/settings/theme")
	expectDirty(t, env, "theme")
	pushToServer(t, adm)
	expectDirty(t, env, "")

	install(files) // 同じ中身なら変わらない。
	expectDirty(t, env, "")
	files["theme.css"] = "body { color: #abcdef; }"
	install(files)
	expectDirty(t, env, "theme")

	expectRedirect(t, adm.postForm("/admin/settings/theme", url.Values{"theme": {theme.Default}}), "/admin/settings/theme")
	pushToServer(t, adm)
	expectStatus(t, adm.postForm("/admin/settings/theme/uninstall", url.Values{"theme_id": {"lab-theme"}}), http.StatusSeeOther)
	expectDirty(t, env, "")
}

// 公開サーバーの状態の無い応答で反映が止まったときは、未反映のまま残す（基本設定・サイト構成の両方）。
func TestRemoteDirtyFailureKeepsUnreflected(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	adm := env.local.loggedIn(admin)
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"action":"sync_settings"}`))
	}))
	defer broken.Close()
	if err := env.local.server.saveRemoteConfig(remoteConfig{URL: broken.URL, SyncPath: "/api/sync", Token: env.remote.token("root", auth.RoleAdmin)}); err != nil {
		t.Fatal(err)
	}
	form := generalSettingsForm()
	form.Set("site_name", "失敗する反映")
	expectRedirect(t, adm.postForm("/admin/settings/general", form), "/admin/settings/general?flash=settings_saved")
	saveStructure(t, adm, "研究室")
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, nil), http.StatusBadGateway)
	if got := env.local.remoteDirtyList(); got != "general,structure" {
		t.Errorf("dirty after a failed push = %q", got)
	}
}

// 画像の反映の途中で別の画像が変わったら、その反映の完了では記録を消さない（送っていない変更を反映済みと見せない）。
func TestRemoteMediaDirtyKeepsChangesMadeDuringPush(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	s := env.server
	if err := s.saveRemoteConfig(remoteConfig{URL: "https://pub.example.jp", Token: "configured-token"}); err != nil {
		t.Fatal(err)
	}
	c := echo.New().NewContext(httptest.NewRequest(http.MethodPost, "/", nil), httptest.NewRecorder())
	s.markRemoteMediaDirty(s.echo.Logger)
	rev := s.remoteMediaRevision()
	s.markRemoteMediaDirty(s.echo.Logger)
	s.clearRemoteMediaDirty(c, rev)
	if got := env.remoteDirtyList(); got != "media" {
		t.Fatalf("dirty after a push that raced with a save = %q", got)
	}
	s.clearRemoteMediaDirty(c, s.remoteMediaRevision())
	if got := env.remoteDirtyList(); got != "" {
		t.Fatalf("dirty after a clean push = %q", got)
	}

	// 接続先を変えたとき（接続をやめたときを含む）は、前の接続先に対する記録を消す。トークンだけの更新では残す。
	s.markRemoteMediaDirty(s.echo.Logger)
	if err := s.saveRemoteConfig(remoteConfig{URL: "https://pub.example.jp", Token: "renewed-token"}); err != nil {
		t.Fatal(err)
	}
	if got := env.remoteDirtyList(); got != "media" {
		t.Fatalf("token renewal must keep the record: %q", got)
	}
	if err := s.saveRemoteConfig(remoteConfig{URL: "https://other.example.jp", Token: "other-token"}); err != nil {
		t.Fatal(err)
	}
	if got := env.remoteDirtyList(); got != "" {
		t.Fatalf("another server must not inherit the record: %q", got)
	}
}
