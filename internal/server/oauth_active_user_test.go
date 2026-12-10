package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"sorus/internal/auth"
)

// 無効化された（is_active = 0 の）ユーザーは、公開サーバーの MCP・OAuth 2.1 の入口（同意画面の確認コードとチケット、
// MCP の Bearer トークン、同期 API の mcp_issue_token）をどれも通れない。無効化の操作（auth.SetUserActive）が
// 認証情報を消す前の状態や、別の経路で無効化された状態を、is_active だけを直接書き換えて作り、入口の確認そのものを
// 確かめる。

// setUserActive はユーザーの is_active だけを書き換える（トークン・セッションは消さない）。
func setUserActive(t *testing.T, env *testEnv, userID string, active bool) {
	t.Helper()
	if _, err := env.db.Exec(`UPDATE users SET is_active = ? WHERE id = ?`, active, userID); err != nil {
		t.Fatal(err)
	}
}

// 確認コードを発行した後や、確認コードで本人を確かめた後にユーザーが無効化されたら、同意画面を先へ進めない。
func TestPublicOnlyOAuthRequiresActiveUser(t *testing.T) {
	t.Parallel()
	env := newPublicMCPEnv(t)
	writerTok := env.token("無効化される人", auth.RoleWriter)
	userID := syncUserIDPrefix + "tok-" + env.claimsOf(writerTok).ID
	clientID := env.registerOAuthClient("Claude", oauthTestRedirect)
	browser := env.newClient()
	form := consentForm(t, browser.get(authorizeQuery(clientID, nil)).Body)

	// 確認コードの入力: コードを発行した後に無効化されたら、そのコードでは本人を確かめられない。
	lc := decodeSync[SyncMCPLoginCodeResponse](t, env.call(writerTok, SyncRequest{Action: SyncActionMCPIssueLoginCode}))
	setUserActive(t, env.testEnv, userID, false)
	login := cloneValues(form)
	login.Set("login_code", lc.Code)
	res := browser.postRaw(OAuthAuthorizePath, login)
	expectStatus(t, res, http.StatusUnprocessableEntity)
	expectContains(t, res.Body, `id="oauth-login-error"`)
	expectNotContains(t, res.Body, `id="oauth-consent"`)

	// 「許可する」: 本人を確かめた（チケットを受け取った）後に無効化されたら、認可コードを発行しない。
	setUserActive(t, env.testEnv, userID, true)
	lc = decodeSync[SyncMCPLoginCodeResponse](t, env.call(writerTok, SyncRequest{Action: SyncActionMCPIssueLoginCode}))
	login.Set("login_code", lc.Code)
	res = browser.postRaw(OAuthAuthorizePath, login)
	expectStatus(t, res, http.StatusOK)
	allow := consentForm(t, res.Body)
	allow.Set("decision", "allow")
	setUserActive(t, env.testEnv, userID, false)
	expectStatus(t, browser.postRaw(OAuthAuthorizePath, allow), http.StatusUnprocessableEntity)
	if n := env.countRows(`SELECT COUNT(*) FROM oauth_codes WHERE user_id = ?`, userID); n != 0 {
		t.Errorf("authorization codes issued for a deactivated user: %d", n)
	}
}

// 有効なうちに発行した API トークン・OAuth 2.1 のアクセストークンも、ユーザーが無効化されたら MCP サーバーで使えない。
func TestPublicOnlyMCPTokensRequireActiveUser(t *testing.T) {
	t.Parallel()
	env := newPublicMCPEnv(t)
	secret := env.server.cfg.MCPAPIPath
	writerTok := env.token("無効化される人", auth.RoleWriter)
	userID := syncUserIDPrefix + "tok-" + env.claimsOf(writerTok).ID
	rec := env.call(writerTok, SyncRequest{Action: SyncActionMCPIssueToken, MCP: &SyncMCPRequest{Name: "Claude Code"}})
	expectSyncStatus(t, rec, http.StatusOK)
	apiToken := decodeSync[SyncMCPIssueTokenResponse](t, rec).Token
	access, _ := issueOAuthAccessToken(t, env.server.oauth, userID)
	for name, tok := range map[string]string{"API token": apiToken, "OAuth access token": access} {
		if r, out := env.mcpCallAt(secret, tok, "ping", map[string]any{}); r.StatusCode != http.StatusOK || out["error"] != nil {
			t.Fatalf("%s before deactivation: status %d, %v", name, r.StatusCode, out)
		}
	}
	setUserActive(t, env.testEnv, userID, false)
	for name, tok := range map[string]string{"API token": apiToken, "OAuth access token": access} {
		if r, _ := env.mcpCallAt(secret, tok, "ping", map[string]any{}); r.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s of a deactivated user: status %d, want 401", name, r.StatusCode)
		}
	}
}

// 同期 API の mcp_issue_token は、無効化されたユーザーの API トークンを発行しない。
func TestSyncMCPIssueTokenRequiresActiveUser(t *testing.T) {
	t.Parallel()
	env := newPublicMCPEnv(t)
	writerTok := env.token("無効化される人", auth.RoleWriter)
	userID := syncUserIDPrefix + "tok-" + env.claimsOf(writerTok).ID
	expectSyncStatus(t, env.call(writerTok, SyncRequest{Action: SyncActionMCPInfo}), http.StatusOK) // 招待のユーザーを作る
	setUserActive(t, env.testEnv, userID, false)

	rec := env.call(writerTok, SyncRequest{Action: SyncActionMCPIssueToken, MCP: &SyncMCPRequest{Name: "Claude Code"}})
	// 断り方（無効化されたユーザーを同期 API の入口で断るか、発行のときに断るか）によらず、403 か 401 で断る。
	if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
		t.Errorf("mcp_issue_token for a deactivated user: status %d, want 403 or 401\nbody: %s", rec.Code, rec.Body.String())
	}
	if n := env.countRows(`SELECT COUNT(*) FROM mcp_tokens WHERE user_id = ?`, userID); n != 0 {
		t.Errorf("MCP tokens issued for a deactivated user: %d", n)
	}

	// 有効に戻せば発行できる。
	setUserActive(t, env.testEnv, userID, true)
	expectSyncStatus(t, env.call(writerTok, SyncRequest{Action: SyncActionMCPIssueToken, MCP: &SyncMCPRequest{Name: "Claude Code"}}), http.StatusOK)
}

// syncUserUsableQ は、管理画面のユーザーでも同期 API の招待のユーザーでも、無効化された・存在しないユーザーを
// 使えないとする。
func TestSyncUserUsableRequiresActiveUser(t *testing.T) {
	t.Parallel()
	env := newPublicMCPEnv(t)
	ctx := context.Background()
	writerTok := env.token("招待の人", auth.RoleWriter)
	invited := syncUserIDPrefix + "tok-" + env.claimsOf(writerTok).ID
	expectSyncStatus(t, env.call(writerTok, SyncRequest{Action: SyncActionMCPInfo}), http.StatusOK) // 招待のユーザーと記録を作る
	usable := func(userID string) bool { return syncUserUsableQ(ctx, env.db, userID, time.Now()) }

	for _, id := range []string{admin.ID, invited} {
		if !usable(id) {
			t.Errorf("active user %s is not usable", id)
		}
		setUserActive(t, env.testEnv, id, false)
		if usable(id) {
			t.Errorf("deactivated user %s is usable", id)
		}
		setUserActive(t, env.testEnv, id, true)
	}
	if usable("no-such-user") {
		t.Error("unknown user is usable")
	}
	// 招待のユーザーは、有効でも招待が取り消されたら使えない（従来どおり）。
	if _, err := env.db.Exec(`UPDATE sync_tokens SET revoked_at = ? WHERE jti = ?`, time.Now().UTC(), env.claimsOf(writerTok).ID); err != nil {
		t.Fatal(err)
	}
	if usable(invited) {
		t.Error("active user of a revoked invite is usable")
	}
}
