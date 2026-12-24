package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"sorus/internal/auth"
)

// newPublicMCPRemoteEnv は、公開専用モードで MCP を受け付ける公開サーバー（本番と同じ形）と、それにつなぐ PC。
func newPublicMCPRemoteEnv(t *testing.T) *remoteEnv {
	t.Helper()
	return &remoteEnv{local: newTestEnv(t), remote: newPublicMCPEnv(t)}
}

func TestAISettingsEntrySelectsModels(t *testing.T) {
	t.Setenv(AIEnvVar, "")
	env := newTestEnv(t)
	env.setAIEnabled(true)
	adm := env.loggedIn(admin)
	loc := expectRedirect(t, adm.get(aiIntegrationsPath+"?flash=ai_integrations_saved_on"), aiSettingsPath+"?")
	expectFlash(t, loc, "ai_integrations_saved_on")

	for _, tc := range []struct{ lang, models, mcp string }{
		{"ja", "使用する AI", "外部ツール連携（MCP）"},
		{"en", "AI models", "External tools (MCP)"},
	} {
		if tc.lang == "en" {
			adm.useEnglish()
		}
		page := adm.get(aiSettingsPath)
		expectStatus(t, page, http.StatusOK)
		expectContains(t, page.Body, `id="ai-tab-ai" class="publish-tab is-current" aria-current="page">`+tc.models+`</a>`, tc.mcp, "Gemini (Google AI Studio)")
		expectNotContains(t, page.Body, "無料枠あり", "free tier available")
		expectContains(t, tagWithID(t, page.Body, "subnav-ai"), `href="/admin/settings/ai" aria-current="page"`)

		mcp := adm.get("/admin/settings/mcp")
		expectStatus(t, mcp, http.StatusOK)
		expectContains(t, mcp.Body, `<title>`+tc.mcp+` | `,
			`id="ai-tab-mcp" class="publish-tab is-current" aria-current="page">`+tc.mcp+`</a>`)
	}
}

// AI 機能の ON/OFF は、この PC と公開サーバーで別に持つ。この PC で OFF にし「許可済みの連携も解除する」を選んでも、公開サーバーの AI 連携は
// そのままで、未反映にもならない。公開サーバーの AI 連携は「サイト運用」で確かめて、その場で止め、また使えるようにする。
func TestAISwitchesOfPCAndPublicServerAreSeparate(t *testing.T) {
	t.Setenv(AIEnvVar, "")
	env := newPublicMCPRemoteEnv(t)
	env.configure("管理者", auth.RoleAdmin)
	adm := env.local.loggedIn(admin)
	issueMCPToken(adm, "AIアプリ", "30")
	writer := env.remote.token("ライターA", auth.RoleWriter)
	rec := env.remote.call(writer, SyncRequest{Action: SyncActionMCPIssueToken, MCP: &SyncMCPRequest{Name: "Claude Code", ExpiresDays: 30}})
	expectSyncStatus(t, rec, http.StatusOK)
	token := decodeSync[SyncMCPIssueTokenResponse](t, rec).Token
	expectPublic := func(step string, on bool) {
		t.Helper()
		want := http.StatusNotFound
		if on {
			want = http.StatusOK
		}
		mcp, _ := env.remote.mcpCallAt(env.remote.server.cfg.MCPAPIPath, token, "tools/list", map[string]any{})
		got := []int{mcp.StatusCode, env.remote.get(oauthAuthServerMetadataPath).Code, env.remote.call(writer, SyncRequest{Action: SyncActionMCPInfo}).Code}
		if !slices.Equal(got, []int{want, want, want}) {
			t.Errorf("%s: public MCP, OAuth, sync mcp_info = %v, want all %d", step, got, want)
		}
	}
	remoteAI := func(res *response) remoteAIView {
		t.Helper()
		expectStatus(t, res, http.StatusOK)
		var view remoteAIView
		if err := json.Unmarshal([]byte(res.Body), &view); err != nil {
			t.Fatal(err)
		}
		return view
	}
	const path = "/admin/remote/ai"

	page := adm.get(aiSettingsPath)
	expectContains(t, page.Body, "この PC: 連携中の AI アプリ 0 件・API トークン 1 件", "この PC だけに効きます。", `href="/admin/settings/operations#remote-ai"`)
	loc := expectRedirect(t, adm.postForm(aiIntegrationsPath, url.Values{"ai_enabled": {"0"}, "revoke_integrations": {"1"}}), aiSettingsPath+"?")
	expectFlash(t, loc, "ai_integrations_revoked")
	if env.local.server.aiEnabled() || env.local.countRows(`SELECT COUNT(*) FROM mcp_tokens`) != 0 {
		t.Error("AI is still on, or its tokens are kept, after turning it off on this PC")
	}
	expectPublic("after turning AI off on the PC", true)
	expectDirty(t, env, "")

	expectContains(t, adm.get(operationsPagePath).Body, `id="remote-ai"`, `js/remote_ai.js`)
	if view := remoteAI(adm.getJSON(path, nil)); !view.Enabled || view.Locked {
		t.Errorf("public server AI = %+v, want on", view)
	}
	if view := remoteAI(adm.postJSON(path, url.Values{"enabled": {"0"}}, nil)); view.Enabled {
		t.Errorf("after stopping = %+v", view)
	}
	expectPublic("after stopping it on the public server", false)
	if view := remoteAI(adm.postJSON(path, url.Values{"enabled": {"1"}}, nil)); !view.Enabled {
		t.Errorf("after starting = %+v", view)
	}
	expectPublic("after starting it again", true)
	if env.local.server.aiEnabled() {
		t.Error("the PC's own switch changed with the public server's")
	}

	// 環境変数で固定している公開サーバーは、その理由を伝えて何も変えない。
	t.Setenv(AIEnvVar, "off")
	if view := remoteAI(adm.postJSON(path, url.Values{"enabled": {"1"}}, nil)); view.Enabled || !view.Locked || !strings.Contains(view.Summary, "SORUS_AI=off") {
		t.Errorf("forced off = %+v", view)
	}

	// 読めないときは、前の状態を出さず、理由だけを返す。
	env.remote.srv.Close()
	res := adm.getJSON(path, nil)
	expectStatus(t, res, http.StatusBadGateway)
	expectNotContains(t, res.Body, `"enabled"`)
}

// 反映の応答に設定の状態（state）が無いときは、結果不明のエラーとして止め、未反映のまま残す。次に開いた画面が確かめ直す。
func TestRemoteSettingsPushFailsWithoutState(t *testing.T) {
	t.Setenv(AIEnvVar, "")
	env := newRemoteEnv(t)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 応答を書き換えるため、圧縮しない応答を受け取る。
		r.Header.Del("Accept-Encoding")
		rec := httptest.NewRecorder()
		env.remote.server.Handler().ServeHTTP(rec, r)
		body := rec.Body.Bytes()
		var m map[string]any
		if json.Unmarshal(body, &m) == nil && m["action"] == SyncActionSyncSettings {
			delete(m, "state")
			body, _ = json.Marshal(m)
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body)
	}))
	onCleanup(t, proxy.Close)
	cfg := remoteConfig{URL: proxy.URL, SyncPath: env.remote.server.cfg.SyncAPIPath, Token: env.remote.token("管理者", auth.RoleAdmin)}
	if err := env.local.server.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	adm := env.local.loggedIn(admin)
	changeSetting(t, env.local.server, "site_name", "新聞部")
	msg := pushRemoteSettings(t, adm, http.StatusBadGateway)
	for _, want := range []string{"公開サーバーの応答を読み取れませんでした", "反映できたか確かめられませんでした"} {
		if !strings.Contains(msg, want) {
			t.Errorf("push message = %q, want it to contain %q", msg, want)
		}
	}
	expectBanner(t, adm, false) // 次に開いた画面が確かめ直し、届いていたと分かる。
}

// 参加しても、公開サーバーの AI 連携の ON/OFF は変わらない。
func TestJoiningKeepsAISwitchOfPublicServer(t *testing.T) {
	t.Setenv(AIEnvVar, "")
	env := newRemoteEnv(t)
	env.local.setAIEnabled(false)
	code, _ := env.inviteFor("編集長", auth.RoleAdmin)
	res := env.local.loggedIn(admin).postForm("/admin/settings/remote/join", url.Values{"invite_code": {code}})
	expectRedirect(t, res, "/admin/settings/remote?flash=remote_joined")
	if got := env.remote.countRows(`SELECT COUNT(*) FROM settings WHERE key = ?`, settingAIEnabled); got != 0 {
		t.Errorf("remote ai_enabled rows = %d, want unchanged", got)
	}
}

// AI 機能が OFF でも管理者は AI 設定を開いてスイッチを操作できる。
func TestAIIntegrationsPageAccess(t *testing.T) {
	t.Setenv(AIEnvVar, "")
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	env.setAIEnabled(false)
	page := adm.get(aiSettingsPath)
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page.Body, `id="ai-int-enabled" type="checkbox" name="ai_enabled" value="1" aria-describedby`, "この PC だけに効きます。")
	expectNotContains(t, page.Body, `id="ai-int-remote-link"`) // 公開サーバーに接続していない。
	expectContains(t, page.Body, "許可済みの AI アプリの連携と API トークンも解除する")
	expectNotContains(t, page.Body, "連携と API トークンも解除する（おすすめ）", "Also revoke connected AI apps and API tokens (recommended)")
	expectNotContains(t, page.Body, `id="ai-int-links"`, " checked aria-describedby")
	// AI 機能が OFF の間はスイッチだけを操作できる。
	expectNotContains(t, page.Body, `id="ai-tabs"`, `id="ai-settings-form"`)
	expectRedirect(t, adm.get(aiIntegrationsPath), aiSettingsPath)
	expectStatus(t, env.loggedIn(chief).get(aiSettingsPath), http.StatusNotFound)
	expectStatus(t, adm.postForm(aiSettingsPath, url.Values{"provider": {"gemini"}}), http.StatusNotFound)
	hub := adm.get("/admin/settings")
	expectContains(t, hub.Body, `href="/admin/settings/ai" id="hub-ai"`)
	expectNotContains(t, hub.Body, `id="hub-ai-member"`, `id="hub-mcp"`)
	// 基本設定には AI の ON/OFF を重ねて出さず、左メニューの「AI」から開く。
	general := adm.get("/admin/settings/general")
	expectNoGeneralAIToggle(t, general.Body)
	expectContains(t, general.Body, `href="/admin/settings/ai"`)

	ed := env.loggedIn(chief)
	if res := ed.get(aiIntegrationsPath); res.StatusCode != http.StatusForbidden {
		t.Errorf("editor GET = %d, want 403", res.StatusCode)
	}
	if res := ed.postForm(aiIntegrationsPath, url.Values{"ai_enabled": {"1"}}); res.StatusCode != http.StatusForbidden {
		t.Errorf("editor POST = %d, want 403", res.StatusCode)
	}

	adm.useEnglish()
	page = adm.get(aiSettingsPath)
	expectContains(t, page.Body, `id="ai-section-title" class="text-xl font-bold text-neutral-900">AI</h1>`, "Also revoke connected AI apps and API tokens", "Applies to this PC only.")
	expectNotContains(t, page.Body, "Also revoke connected AI apps and API tokens (recommended)", "連携と API トークンも解除する（おすすめ）")
	expectNotContains(t, page.Body, "AI・外部連携", "公開サーバー")

	t.Setenv(AIEnvVar, "off")
	page = adm.get(aiSettingsPath)
	expectContains(t, page.Body, `id="ai-int-forced"`)
	expectNotContains(t, page.Body, `id="ai-int-save"`)
	loc := expectRedirect(t, adm.postForm(aiIntegrationsPath, url.Values{"ai_enabled": {"1"}}), aiSettingsPath+"?")
	expectFlash(t, loc, "ai_integrations_forced")
	if env.server.aiEnabledSetting() {
		t.Error("the saved AI switch changed while SORUS_AI=off")
	}
}
