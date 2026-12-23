package server

import (
	"encoding/json"
	"io"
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

// 「AI・外部連携」で AI 機能を OFF にし「許可済みの連携も解除する」を選ぶと、この PC の MCP のトークンを取り消し、
// 「公開サーバーへ反映する」で公開サーバーの ai_enabled も OFF にして、公開サーバーの MCP・OAuth・同期 API の mcp_* を
// 404 にし、公開サーバーのトークンも取り消す。ON に戻せば公開サーバーでもまた使える。
func TestAIIntegrationsOffStopsPublicServerMCP(t *testing.T) {
	t.Setenv(AIEnvVar, "")
	env := newPublicMCPRemoteEnv(t)
	env.configure("管理者", auth.RoleAdmin)
	adm := env.local.loggedIn(admin)
	issueMCPToken(adm, "AIアプリ", "30")

	writer := env.remote.token("ライターA", auth.RoleWriter)
	rec := env.remote.call(writer, SyncRequest{Action: SyncActionMCPIssueToken, MCP: &SyncMCPRequest{Name: "Claude Code", ExpiresDays: 30}})
	expectSyncStatus(t, rec, http.StatusOK)
	issued := decodeSync[SyncMCPIssueTokenResponse](t, rec)
	mcpPath := env.remote.server.cfg.MCPAPIPath
	if res, _ := env.remote.mcpCallAt(mcpPath, issued.Token, "tools/list", map[string]any{}); res.StatusCode != http.StatusOK {
		t.Fatalf("AI on: public MCP = %d, want 200", res.StatusCode)
	}
	if got := env.remote.get(oauthAuthServerMetadataPath).Code; got != http.StatusOK {
		t.Fatalf("AI on: public OAuth metadata = %d, want 200", got)
	}

	page := adm.get(aiSettingsPath)
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page.Body, `id="ai-section-title" class="text-xl font-bold text-neutral-900">AI</h1>`, `name="ai_enabled" value="1" checked`, `id="ai-int-revoke-input"`,
		"この PC: 連携中の AI アプリ 0 件・API トークン 1 件", `data-remote-ai="unknown"`, `href="/admin/settings/mcp" id="ai-tab-mcp"`)
	expectNotContains(t, page.Body, `id="ai-int-links"`)
	nav := between(t, page.Body, `<nav class="admin-settings-sidebar`, `</nav>`)
	expectContains(t, nav, `href="/admin/settings/ai" aria-current="page"`)

	loc := expectRedirect(t, adm.postForm(aiIntegrationsPath, url.Values{"ai_enabled": {"0"}, "revoke_integrations": {"1"}}), aiSettingsPath+"?")
	expectFlash(t, loc, "ai_integrations_revoked")
	if env.local.server.aiEnabled() {
		t.Fatal("AI is still on after turning it off")
	}
	if got := env.local.countRows(`SELECT COUNT(*) FROM mcp_tokens`); got != 0 {
		t.Errorf("local mcp_tokens = %d, want 0 (revoked)", got)
	}
	if !env.local.server.remoteRevokeMCPPending() {
		t.Error("the revoke request for the publish server was not recorded")
	}
	expectContains(t, adm.get(aiSettingsPath).Body, `data-remote-ai="pending"`, "まだ公開サーバーに反映されていません")
	// 公開サーバーはまだ ON のまま（反映するまでは変えない）。
	if res, _ := env.remote.mcpCallAt(mcpPath, issued.Token, "tools/list", map[string]any{}); res.StatusCode != http.StatusOK {
		t.Fatalf("before push: public MCP = %d, want 200", res.StatusCode)
	}

	msg := pushRemoteSettings(t, adm, http.StatusOK)
	for _, want := range []string{"公開サーバーで許可済みの AI アプリの連携（0 件）と API トークン（1 件）を取り消しました", "公開サーバーの外部 AI 連携（MCP）も止めました"} {
		if !strings.Contains(msg, want) {
			t.Errorf("push message = %q, want it to contain %q", msg, want)
		}
	}
	if got := env.remote.setting(settingAIEnabled); got != "0" {
		t.Errorf("remote ai_enabled = %q, want 0", got)
	}
	if got := env.remote.countRows(`SELECT COUNT(*) FROM mcp_tokens`); got != 0 {
		t.Errorf("remote mcp_tokens = %d, want 0 (revoked)", got)
	}
	if res, _ := env.remote.mcpCallAt(mcpPath, issued.Token, "tools/list", map[string]any{}); res.StatusCode != http.StatusNotFound {
		t.Errorf("AI off: public MCP = %d, want 404", res.StatusCode)
	}
	if got := env.remote.get(oauthAuthServerMetadataPath).Code; got != http.StatusNotFound {
		t.Errorf("AI off: public OAuth metadata = %d, want 404", got)
	}
	if rec := env.remote.call(writer, SyncRequest{Action: SyncActionMCPInfo}); rec.Code != http.StatusNotFound {
		t.Errorf("AI off: sync mcp_info = %d, want 404", rec.Code)
	}
	if env.local.server.remoteRevokeMCPPending() {
		t.Error("the revoke request is still pending after the publish server accepted it")
	}
	expectContains(t, adm.get(aiSettingsPath).Body, `data-remote-ai="synced"`, "公開サーバーでも AI 機能と外部の AI アプリとの連携（MCP）は止まっています")

	// ON に戻すと、公開サーバーでもまた使える（取り消したトークンは戻らない）。
	loc = expectRedirect(t, adm.postForm(aiIntegrationsPath, url.Values{"ai_enabled": {"0", "1"}}), aiSettingsPath+"?")
	expectFlash(t, loc, "ai_integrations_saved_on")
	if msg := pushRemoteSettings(t, adm, http.StatusOK); strings.Contains(msg, "AI") {
		t.Errorf("push message after turning AI on = %q, want no AI note", msg)
	}
	if got := env.remote.setting(settingAIEnabled); got != "1" {
		t.Errorf("remote ai_enabled = %q, want 1", got)
	}
	rec = env.remote.call(writer, SyncRequest{Action: SyncActionMCPIssueToken, MCP: &SyncMCPRequest{Name: "Claude Code", ExpiresDays: 30}})
	expectSyncStatus(t, rec, http.StatusOK)
	again := decodeSync[SyncMCPIssueTokenResponse](t, rec)
	if res, _ := env.remote.mcpCallAt(mcpPath, again.Token, "tools/list", map[string]any{}); res.StatusCode != http.StatusOK {
		t.Errorf("AI back on: public MCP = %d, want 200", res.StatusCode)
	}
	if res, _ := env.remote.mcpCallAt(mcpPath, issued.Token, "tools/list", map[string]any{}); res.StatusCode == http.StatusOK {
		t.Error("a revoked token works again after turning AI back on")
	}
	expectContains(t, adm.get(aiSettingsPath).Body, `data-remote-ai="synced"`, "公開サーバーでも AI 機能と外部の AI アプリとの連携が使えます")
}

// 基本設定の AI 機能のスイッチを変えても、サイト基本設定が未反映になり、共通バナーの「公開サーバーへ反映」で公開サーバーへ届く。
func TestGeneralSettingsAIToggleMarksRemoteDirty(t *testing.T) {
	t.Setenv(AIEnvVar, "")
	env := newRemoteEnv(t)
	env.configure("管理者", auth.RoleAdmin)
	adm := env.local.loggedIn(admin)
	env.local.setAIEnabled(false)
	expectDirty(t, env, "general")
	pushRemoteSettings(t, adm, http.StatusOK)
	expectDirty(t, env, "")
	if got := env.remote.setting(settingAIEnabled); got != "0" {
		t.Errorf("remote ai_enabled = %q, want 0", got)
	}
}

// 反映の応答に設定の状態（state）が無いときは、結果不明のエラーとして止める。未反映のまま残し、AI の状態の記録も進めない。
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
	expectRedirect(t, adm.postForm(aiIntegrationsPath, url.Values{"ai_enabled": {"0"}}), aiSettingsPath+"?")
	msg := pushRemoteSettings(t, adm, http.StatusBadGateway)
	for _, want := range []string{"公開サーバーの応答を読み取れませんでした", "反映されたかどうか分かりません"} {
		if !strings.Contains(msg, want) {
			t.Errorf("push message = %q, want it to contain %q", msg, want)
		}
	}
	if st := env.local.server.remoteAIStateSaved(); st == nil || !st.Enabled {
		t.Errorf("remote AI state = %+v, want the state confirmed before the push", st)
	}
	// 次に開いた画面が確かめ直し、届いていたと分かる。
	expectContains(t, adm.get(aiSettingsPath).Body, `data-remote-ai="synced"`)
}

// 応答から足す文: 公開サーバーの環境変数での強制 OFF・取り消した件数。AI 機能の ON/OFF を送っていなければ何も足さない。
func TestRemoteAIResultNote(t *testing.T) {
	t.Parallel()
	on, off := &SyncSettingChange{Key: settingAIEnabled, Value: "1"}, &SyncSettingChange{Key: settingAIEnabled, Value: "0"}
	state := func(enabled string, forced bool) *SyncSiteState {
		return &SyncSiteState{Settings: map[string]string{settingAIEnabled: enabled}, AIForcedOff: forced}
	}

	if note := remoteAIResultNote(SyncSettingsResponse{State: state("0", true)}, nil, false); note != "" {
		t.Errorf("note without an AI change = %q, want empty", note)
	}
	if note := remoteAIResultNote(SyncSettingsResponse{State: state("1", true)}, on, false); !strings.Contains(note, "SORUS_AI=off") {
		t.Errorf("forced off note = %q", note)
	}
	if note := remoteAIResultNote(SyncSettingsResponse{State: state("1", false)}, on, false); note != "" {
		t.Errorf("synced on note = %q, want empty", note)
	}
	if note := remoteAIResultNote(SyncSettingsResponse{State: state("0", false)}, off, false); !strings.Contains(note, "外部 AI 連携（MCP）も止めました") {
		t.Errorf("synced off note = %q", note)
	}
	revoked := SyncSettingsResponse{State: state("0", false), RevokedMCPTokens: 3, RevokedOAuthApps: 2}
	if note := remoteAIResultNote(revoked, nil, true); !strings.Contains(note, "連携（2 件）と API トークン（3 件）を取り消しました") {
		t.Errorf("revoke note = %q", note)
	}
}

// 公開サーバーに参加した直後に、この PC の AI 機能の ON/OFF を公開サーバーへ送る（AI を OFF にした PC が参加しても、
// 公開サーバーの外部 AI 連携が動いたままにならない）。設定を変えられない招待では送らない。送れなかったときは
// 未反映として残す。
func TestRemoteJoinSyncsAISwitch(t *testing.T) {
	t.Setenv(AIEnvVar, "")
	t.Run("admin invite", func(t *testing.T) {
		env := newRemoteEnv(t)
		env.local.setAIEnabled(false)
		code, _ := env.inviteFor("編集長", auth.RoleAdmin)
		res := env.local.loggedIn(admin).postForm("/admin/settings/remote/join", url.Values{"invite_code": {code}})
		expectRedirect(t, res, "/admin/settings/remote?flash=remote_joined_ai_off")
		if got := env.remote.setting(settingAIEnabled); got != "0" {
			t.Errorf("remote ai_enabled = %q, want 0", got)
		}
		if st := env.local.server.remoteAIStateSaved(); st == nil || st.Enabled {
			t.Errorf("remote AI state = %+v, want off", st)
		}
	})
	t.Run("on but stopped by the environment", func(t *testing.T) {
		// 環境変数はその sorus だけのもの。送った ON を、公開サーバーの連携も止めたとは伝えない。
		env := newRemoteEnv(t)
		env.local.setAIEnabled(true)
		t.Setenv(AIEnvVar, "off")
		code, _ := env.inviteFor("編集長", auth.RoleAdmin)
		res := env.local.loggedIn(admin).postForm("/admin/settings/remote/join", url.Values{"invite_code": {code}})
		if loc := expectRedirect(t, res, "/admin/settings/remote?flash="); loc != "/admin/settings/remote?flash=remote_joined" {
			t.Errorf("Location = %q, want the plain joined message", loc)
		}
	})
	t.Run("writer invite", func(t *testing.T) {
		env := newRemoteEnv(t)
		env.local.setAIEnabled(false)
		code, _ := env.inviteFor("ライター", auth.RoleWriter)
		res := env.local.loggedIn(admin).postForm("/admin/settings/remote/join", url.Values{"invite_code": {code}})
		expectRedirect(t, res, "/admin/settings/remote?flash=remote_joined")
		if got := env.remote.countRows(`SELECT COUNT(*) FROM settings WHERE key = ?`, settingAIEnabled); got != 0 {
			t.Errorf("remote ai_enabled rows = %d, want unchanged (writer invites cannot sync settings)", got)
		}
	})
	t.Run("refused sync settings", func(t *testing.T) {
		env := newRemoteEnv(t)
		env.local.setAIEnabled(false)
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), `"action":"`+SyncActionSyncSettings+`"`) {
				// AI 機能の同期を断る公開サーバー。送れなかったものとして扱う。
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"message":"更新する設定を指定してください"}`))
				return
			}
			r.Body = io.NopCloser(strings.NewReader(string(body)))
			env.remote.server.Handler().ServeHTTP(w, r)
		}))
		onCleanup(t, proxy.Close)
		tok, _ := env.remote.recordedToken("編集長", auth.RoleAdmin)
		code, err := EncodeInviteCode(proxy.URL+env.remote.server.cfg.SyncAPIPath, tok)
		if err != nil {
			t.Fatal(err)
		}
		res := env.local.loggedIn(admin).postForm("/admin/settings/remote/join", url.Values{"invite_code": {code}})
		expectRedirect(t, res, "/admin/settings/remote?flash=remote_joined_ai_failed")
		if err := env.local.server.WaitForMediaSync(t.Context()); err != nil {
			t.Fatal(err)
		}
		if st := env.local.server.remoteAIStateSaved(); st == nil || !st.Enabled {
			t.Errorf("remote AI state = %+v, want on as on the server (nothing was reflected)", st)
		}
		if dirty := env.local.server.remoteDirty(t.Context()); !slices.Contains(dirty, remoteDirtyGeneral) {
			t.Errorf("remote dirty = %v, want general kept unreflected", dirty)
		}
		page := env.local.loggedIn(admin).get("/admin/settings/remote?flash=remote_joined_ai_failed")
		expectContains(t, page.Body, `data-flash="公開サーバーに参加しました。AI 機能の ON/OFF は送れなかったため`)
	})
}

// AI 機能が OFF でも管理者は AI 設定を開いてスイッチを操作できる。
func TestAIIntegrationsPageAccess(t *testing.T) {
	t.Setenv(AIEnvVar, "")
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	env.setAIEnabled(false)
	page := adm.get(aiSettingsPath)
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page.Body, `id="ai-int-enabled" type="checkbox" name="ai_enabled" value="1" aria-describedby`, `data-remote-ai="none"`)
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
	expectContains(t, page.Body, `id="ai-section-title" class="text-xl font-bold text-neutral-900">AI</h1>`, "Also revoke connected AI apps and API tokens", "Not connected to a publish server.")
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
