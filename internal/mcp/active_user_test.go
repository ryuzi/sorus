package mcp

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// 無効化された（is_active = 0 の）ユーザーは、MCP サーバーの入口（API トークン・OAuth 2.1 のアクセストークンの照合、
// 認可コードの引き換え、リフレッシュ、API トークンの発行）をどれも通れない。ここでは無効化の操作（auth.SetUserActive）が
// 認証情報を消す前の状態や、別の経路で無効化された状態を、is_active だけを直接書き換えて作り、入口の確認そのものを確かめる。

// setActive はユーザーの is_active だけを書き換える（トークンは消さない）。
func setActive(t *testing.T, env *testEnv, userID string, active bool) {
	t.Helper()
	mustExec(t, env.db, `UPDATE users SET is_active = ? WHERE id = ?`, active, userID)
}

func TestMCPAPITokenRequiresActiveUser(t *testing.T) {
	env := newTestEnv(t, Config{})
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	if r := env.post(writerA.ID, ping, nil); r.Status != http.StatusOK {
		t.Fatalf("active user: status %d: %s", r.Status, r.Body)
	}
	setActive(t, env, writerA.ID, false)
	if r := env.post(writerA.ID, ping, nil); r.Status != http.StatusUnauthorized {
		t.Errorf("deactivated user's API token: status %d, want 401", r.Status)
	}
	if _, err := NewDBTokenStore(env.db, nil).Authenticate(context.Background(), env.tokens[writerA.ID]); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("Authenticate(deactivated user's API token) err = %v, want ErrInvalidToken", err)
	}
	// ほかの有効なユーザーには影響しない。
	if r := env.post(writerB.ID, ping, nil); r.Status != http.StatusOK {
		t.Errorf("other active user: status %d", r.Status)
	}
	// 有効に戻せば、同じトークンをまた使える（トークンを消したのではなく、入口で止めている）。
	setActive(t, env, writerA.ID, true)
	u, err := NewDBTokenStore(env.db, nil).Authenticate(context.Background(), env.tokens[writerA.ID])
	if err != nil || u.ID != writerA.ID || !u.IsActive {
		t.Errorf("reactivated user: user %+v, err %v", u, err)
	}
}

func TestOAuthAccessTokenRequiresActiveUser(t *testing.T) {
	f := newOAuthFixture(t, Config{})
	ctx := context.Background()
	set, err := f.store.ExchangeCode(ctx, f.issueCode(t, writerA.ID), f.client.ClientID, testRedirect, testVerifier)
	if err != nil {
		t.Fatal(err)
	}
	tokens := NewDBTokenStore(f.env.db, nil)
	if u, err := tokens.Authenticate(ctx, set.AccessToken); err != nil || u.ID != writerA.ID {
		t.Fatalf("active user: user %v, err %v", u, err)
	}
	setActive(t, f.env, writerA.ID, false)
	if _, err := tokens.Authenticate(ctx, set.AccessToken); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("deactivated user's OAuth access token: err = %v, want ErrInvalidToken", err)
	}
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	if r := f.env.post("", ping, map[string]string{"Authorization": "Bearer " + set.AccessToken}); r.Status != http.StatusUnauthorized {
		t.Errorf("deactivated user's OAuth access token on /api/mcp: status %d, want 401", r.Status)
	}
}

func TestOAuthExchangeCodeRequiresActiveUser(t *testing.T) {
	f := newOAuthFixture(t, Config{})
	ctx := context.Background()
	code := f.issueCode(t, writerA.ID)
	setActive(t, f.env, writerA.ID, false)
	if _, err := f.store.ExchangeCode(ctx, code, f.client.ClientID, testRedirect, testVerifier); !errors.Is(err, ErrOAuthInvalidGrant) {
		t.Fatalf("ExchangeCode for a deactivated user: err = %v, want ErrOAuthInvalidGrant", err)
	}
	if n := countRows(t, f.env, `SELECT COUNT(*) FROM oauth_tokens WHERE user_id = ?`, writerA.ID); n != 0 {
		t.Errorf("tokens issued for a deactivated user: %d", n)
	}
}

func TestOAuthRefreshRequiresActiveUser(t *testing.T) {
	f := newOAuthFixture(t, Config{})
	ctx := context.Background()
	set, err := f.store.ExchangeCode(ctx, f.issueCode(t, writerA.ID), f.client.ClientID, testRedirect, testVerifier)
	if err != nil {
		t.Fatal(err)
	}
	setActive(t, f.env, writerA.ID, false)
	if _, err := f.store.Refresh(ctx, set.RefreshToken, f.client.ClientID); !errors.Is(err, ErrOAuthInvalidGrant) {
		t.Fatalf("Refresh for a deactivated user: err = %v, want ErrOAuthInvalidGrant", err)
	}
	if n := countRows(t, f.env, `SELECT COUNT(*) FROM oauth_tokens WHERE user_id = ?`, writerA.ID); n != 1 {
		t.Errorf("oauth_tokens rows for the deactivated user = %d, want 1 (no new token set)", n)
	}
}

func TestIssueTokenRequiresActiveUser(t *testing.T) {
	env := newTestEnv(t, Config{})
	ctx := context.Background()
	setActive(t, env, writerA.ID, false)
	before := countRows(t, env, `SELECT COUNT(*) FROM mcp_tokens WHERE user_id = ?`, writerA.ID)
	if raw, id, err := IssueToken(ctx, env.db, writerA.ID, "after deactivation", nil, time.Now()); !errors.Is(err, ErrUserNotActive) || raw != "" || id != "" {
		t.Errorf("IssueToken for a deactivated user = %q, %q, %v; want ErrUserNotActive", raw, id, err)
	}
	if n := countRows(t, env, `SELECT COUNT(*) FROM mcp_tokens WHERE user_id = ?`, writerA.ID); n != before {
		t.Errorf("mcp_tokens rows for the deactivated user = %d, want %d", n, before)
	}
	if _, _, err := IssueToken(ctx, env.db, "no-such-user", "x", nil, time.Now()); !errors.Is(err, ErrUserNotActive) {
		t.Errorf("IssueToken for an unknown user: err = %v, want ErrUserNotActive", err)
	}
	if raw, _, err := IssueToken(ctx, env.db, writerB.ID, "active", nil, time.Now()); err != nil || raw == "" {
		t.Errorf("IssueToken for an active user = %q, %v", raw, err)
	}
}
