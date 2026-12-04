package auth

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/database"
)

// insertMCPToken は userID の API トークン（MCP トークン）の行を直接入れる。
func insertMCPToken(t *testing.T, db *sqlx.DB, id, userID string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO mcp_tokens (id, user_id, name, token_hash) VALUES (?, ?, ?, ?)`,
		id, userID, "AIアプリ", "hash-"+id); err != nil {
		t.Fatalf("insert mcp token: %v", err)
	}
}

func countWhere(t *testing.T, db *sqlx.DB, table, userID string) int {
	t.Helper()
	var n int
	if err := db.Get(&n, `SELECT COUNT(*) FROM `+table+` WHERE user_id = ?`, userID); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// ユーザー情報を変えると、その人のログイン（セッション）と AI アプリの接続（API トークン・OAuth トークン・認可コード）はすべて解除される。
// ほかの人のものは残る。
func TestUserChangesRevokeSessionsAndTokens(t *testing.T) {
	cases := []struct {
		name   string
		change func(db *sqlx.DB) error
	}{
		{"password", func(db *sqlx.DB) error { return UpdateUserPassword(db, "target", "newpassword1") }},
		{"role", func(db *sqlx.DB) error { return UpdateUser(db, "other", "target", "メンバー", RoleEditor) }},
		{"deactivation", func(db *sqlx.DB) error { return SetUserActive(t.Context(), db.DB, "target", false) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTestDB(t)
			insertUser(t, db, "target", "member1", RoleWriter)
			insertUser(t, db, "other", "member2", RoleAdmin)
			seedUserCredentials(t, db, "target", "other")
			if err := tc.change(db); err != nil {
				t.Fatal(err)
			}
			assertLiveCredentials(t, db, "target", 0)
			assertLiveCredentials(t, db, "other", 1)
			if n := countWhere(t, db, "oauth_tokens", "target"); n != 1 {
				t.Errorf("OAuth revocation records for target = %d, want 1", n)
			}
		})
	}
}

func TestUserChangesRollBackWhenRevocationFails(t *testing.T) {
	cases := []struct {
		name   string
		change func(db *sqlx.DB) error
	}{
		{"role", func(db *sqlx.DB) error { return UpdateUser(db, "other", "target", "編集者", RoleEditor) }},
		{"deactivation", func(db *sqlx.DB) error { return SetUserActive(t.Context(), db.DB, "target", false) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTestDB(t)
			insertUser(t, db, "target", "member1", RoleWriter)
			seedUserCredentials(t, db, "target")
			if _, err := db.Exec(`CREATE TRIGGER fail_revoke BEFORE UPDATE OF revoked_at ON oauth_tokens
				BEGIN SELECT RAISE(ABORT, 'injected failure'); END`); err != nil {
				t.Fatal(err)
			}
			if err := tc.change(db); err == nil {
				t.Fatal("change succeeded despite OAuth revocation failure")
			}
			u, err := GetUserByID(db, "target")
			if err != nil {
				t.Fatal(err)
			}
			if !u.IsActive || u.Role != RoleWriter || u.DisplayName != "MEMBER1" {
				t.Errorf("updated user despite revocation failure: %+v", u)
			}
			assertLiveCredentials(t, db, "target", 1)
		})
	}
}

func TestLastActiveAdminIsProtected(t *testing.T) {
	db := openDB(t)
	insertUser(t, db, "a1", "admin1", RoleAdmin)
	insertUser(t, db, "a2", "admin2", RoleAdmin)
	seedUserCredentials(t, db, "a1")
	if err := SetUserActive(t.Context(), db.DB, "a2", false); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func() error
	}{
		{"deactivate", func() error { return SetUserActive(t.Context(), db.DB, "a1", false) }},
		{"demote", func() error { return UpdateUser(db, "a2", "a1", "", RoleEditor) }},
		{"delete", func() error { return DeleteUser(db, "a2", "a1") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.change(); !errors.Is(err, ErrCannotDeleteLastAdmin) {
				t.Fatalf("last active admin: got %v, want ErrCannotDeleteLastAdmin", err)
			}
			assertLiveCredentials(t, db, "a1", 1)
		})
	}
}

func seedUserCredentials(t *testing.T, db *sqlx.DB, userIDs ...string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO oauth_clients (client_id, client_name, redirect_uris) VALUES ('c1', 'Claude', '["https://claude.ai/api/mcp/auth_callback"]')`); err != nil {
		t.Fatal(err)
	}
	for _, id := range userIDs {
		mustCreateSession(t, db, id)
		insertMCPToken(t, db, "tok-"+id, id)
		if _, err := db.Exec(`INSERT INTO oauth_codes (code_hash, client_id, user_id, redirect_uri, code_challenge, expires_at) VALUES (?, 'c1', ?, 'https://claude.ai/api/mcp/auth_callback', 'ch', ?)`,
			"code-"+id, id, time.Now().UTC().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO oauth_tokens (id, token_hash, refresh_token_hash, client_id, user_id, expires_at) VALUES (?, ?, ?, 'c1', ?, ?)`,
			"ot-"+id, "oth-"+id, "rth-"+id, id, time.Now().UTC().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
}

func assertLiveCredentials(t *testing.T, db *sqlx.DB, id string, want int) {
	t.Helper()
	for _, table := range []string{"sessions", "mcp_tokens", "oauth_codes"} {
		if n := countWhere(t, db, table, id); n != want {
			t.Errorf("%s for %s = %d, want %d", table, id, n, want)
		}
	}
	var liveOAuth int
	if err := db.Get(&liveOAuth, `SELECT COUNT(*) FROM oauth_tokens WHERE user_id = ? AND revoked_at IS NULL`, id); err != nil || liveOAuth != want {
		t.Errorf("live oauth_tokens for %s = %d (err %v), want %d", id, liveOAuth, err, want)
	}
}

// パスワードの変更・セッションの削除・API トークンの削除のどれかが失敗したら、何も変えずにエラーを返す。
func TestUpdateUserPasswordIsAllOrNothing(t *testing.T) {
	for _, table := range []string{"sessions", "mcp_tokens"} {
		t.Run(table, func(t *testing.T) {
			db := setupTestDB(t)
			u, err := CreateUser(db, "member1", "メンバー", "oldpassword1", RoleWriter)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := CreateSession(db, u.ID, time.Hour); err != nil {
				t.Fatal(err)
			}
			insertMCPToken(t, db, "tok-1", u.ID)
			if _, err := db.Exec(fmt.Sprintf(`CREATE TRIGGER fail_delete BEFORE DELETE ON %s
				BEGIN SELECT RAISE(ABORT, 'injected failure'); END`, table)); err != nil {
				t.Fatal(err)
			}

			if err := UpdateUserPassword(db, u.ID, "newpassword1"); err == nil {
				t.Fatal("UpdateUserPassword succeeded although deleting from " + table + " failed")
			}
			got, err := GetUserByID(db, u.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !CheckPassword("oldpassword1", got.PasswordHash) {
				t.Error("password was changed although the update failed")
			}
			if countWhere(t, db, "sessions", u.ID) != 1 || countWhere(t, db, "mcp_tokens", u.ID) != 1 {
				t.Error("sessions or API tokens were removed although the update failed")
			}
		})
	}
}

// openFileDB は複数の接続から同時に使える、一時ディレクトリのファイルの DB を返す。
func openFileDB(t *testing.T) *sqlx.DB {
	t.Helper()
	db, err := database.Connect(filepath.Join(t.TempDir(), "users.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	migrateAuthTestDB(t, db)
	return db
}

// 管理者が2人のとき、2人を同時に降格・削除・無効化しても、有効な管理者が残る。
func TestLastAdminSurvivesConcurrentChanges(t *testing.T) {
	db := openFileDB(t)
	if _, err := db.Exec(`INSERT INTO users (id, username, display_name, password_hash, role) VALUES ('op', 'operator', '', 'x', 'editor')`); err != nil {
		t.Fatal(err)
	}
	demote := func(id string) error { return UpdateUser(db, "op", id, "", RoleEditor) }
	remove := func(id string) error { return DeleteUser(db, "op", id) }
	disable := func(id string) error { return SetUserActive(t.Context(), db.DB, id, false) }
	cases := []struct {
		name   string
		first  func(id string) error
		second func(id string) error
	}{
		{"demote both", demote, demote},
		{"delete both", remove, remove},
		{"demote and delete", demote, remove},
		{"deactivate both", disable, disable},
		{"deactivate and demote", disable, demote},
		{"deactivate and delete", disable, remove},
	}
	const rounds = 30
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for round := range rounds {
				if _, err := db.Exec(`DELETE FROM users WHERE id IN ('a1', 'a2')`); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(`INSERT INTO users (id, username, display_name, password_hash, role)
					VALUES ('a1', 'admin1', '', 'x', 'admin'), ('a2', 'admin2', '', 'x', 'admin')`); err != nil {
					t.Fatal(err)
				}
				start := make(chan struct{})
				var wg sync.WaitGroup
				errs := make([]error, 2)
				for i, op := range []func(string) error{tc.first, tc.second} {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						errs[i] = op(fmt.Sprintf("a%d", i+1))
					}()
				}
				close(start)
				wg.Wait()

				var admins int
				if err := db.Get(&admins, `SELECT COUNT(*) FROM users WHERE role = 'admin' AND is_active = 1`); err != nil {
					t.Fatal(err)
				}
				if admins != 1 {
					t.Fatalf("round %d: %d admin(s) left (errors %v), want exactly 1", round, admins, errs)
				}
				failed := 0
				for _, err := range errs {
					switch {
					case err == nil:
					case errors.Is(err, ErrCannotDeleteLastAdmin):
						failed++
					default:
						t.Fatalf("round %d: unexpected error %v", round, err)
					}
				}
				if failed != 1 {
					t.Fatalf("round %d: errors %v, want exactly one ErrCannotDeleteLastAdmin", round, errs)
				}
			}
		})
	}
}

func TestUpdateUserDisplayNameOnlyKeepsCredentials(t *testing.T) {
	db := setupTestDB(t)
	insertUser(t, db, "admin", "admin", RoleAdmin)
	insertUser(t, db, "writer", "writer", RoleWriter)
	seedUserCredentials(t, db, "writer")
	assertLiveCredentials(t, db, "writer", 1)

	if err := UpdateUser(db, "admin", "writer", "Renamed Writer", RoleWriter); err != nil {
		t.Fatalf("UpdateUser display name only: %v", err)
	}
	assertLiveCredentials(t, db, "writer", 1)

	var displayName string
	if err := db.Get(&displayName, `SELECT display_name FROM users WHERE id = ?`, "writer"); err != nil {
		t.Fatalf("select display_name: %v", err)
	}
	if displayName != "Renamed Writer" {
		t.Fatalf("display_name = %q, want %q", displayName, "Renamed Writer")
	}

	if err := UpdateUser(db, "admin", "writer", "Promoted Editor", RoleEditor); err != nil {
		t.Fatalf("UpdateUser role change: %v", err)
	}
	assertLiveCredentials(t, db, "writer", 0)

	if err := UpdateUser(db, "admin", "missing", "Missing", RoleWriter); !errors.Is(err, ErrUserNotFound) {
		t.Fatalf("UpdateUser missing user err = %v, want ErrUserNotFound", err)
	}
}
