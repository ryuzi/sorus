package server

import (
	"bufio"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sorus/internal/database"
)

// accessLogs は出力先に書かれたアクセスログ（type が access の JSON の行）を順に返す。
func accessLogs(t *testing.T, out string) []accessLogEntry {
	t.Helper()
	var entries []accessLogEntry
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if !strings.Contains(line, `"type":"access"`) {
			continue
		}
		var e accessLogEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("access log line is not JSON: %v\n%s", err, line)
		}
		entries = append(entries, e)
	}
	return entries
}

// waitAccessLog は method・path の要求のアクセスログが書かれるまで待って返す。ログは応答を書き終えた後に書くため、
// クライアントが応答を読み終えた時点ではまだ無いことがある。
func waitAccessLog(t *testing.T, logs *lockedBuffer, method, path string) accessLogEntry {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, e := range accessLogs(t, logs.String()) {
			if e.Method == method && e.Path == path {
				return e
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no access log for %s %s\nlogs:\n%s", method, path, logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// サーバーモードのアクセスログは、公開ページ・/admin・/oauth・/api への要求を1行の JSON で残す。パスにはクエリ文字列を
// 含めず、Authorization・Cookie も書かない。送り元は TRUSTED_PROXIES のプロキシが付けた X-Forwarded-For を使う。
func TestAccessLogRecordsRequestsWithoutSecrets(t *testing.T) {
	t.Setenv("THEMES_DIR", t.TempDir())
	logs := &lockedBuffer{}
	env := newTestEnvWith(t, Config{LogOutput: logs, TrustedProxies: []string{"127.0.0.1", "::1"}}, nil)
	c := env.newClient()

	// 監視とアセットは残さない（後の要求のログを待てば、これらのログが書かれる機会は過ぎている）。
	expectStatus(t, c.get("/healthz"), http.StatusOK)
	expectStatus(t, c.get("/static/css/public.css"), http.StatusOK)

	req, err := http.NewRequest(http.MethodGet, env.srv.URL+"/?t=secret-query-token&x=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer secret-bearer-token")
	req.Header.Set("Cookie", "sorus_session=secret-cookie-value")
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	top := c.do(req)
	expectStatus(t, top, http.StatusOK)

	expectStatus(t, c.get("/no-such-page?token=secret-404-token"), http.StatusNotFound)
	expectStatus(t, c.get("/admin/articles"), http.StatusSeeOther)
	// ログインのフォーム（パスワード）は本文で送るため、ログには出ない。
	writer := env.loggedIn(studentA)
	expectStatus(t, writer.get("/admin/articles"), http.StatusOK)
	tokenRes := c.postRaw(OAuthTokenPath, nil)
	if tokenRes.StatusCode < 400 {
		t.Fatalf("POST %s without parameters: status %d, want an error", OAuthTokenPath, tokenRes.StatusCode)
	}
	mcpReq, err := http.NewRequest(http.MethodPost, env.srv.URL+"/api/mcp?access_token=secret-mcp-token", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	mcpReq.Header.Set("Content-Type", "application/json")
	expectStatus(t, c.do(mcpReq), http.StatusUnauthorized)

	got := waitAccessLog(t, logs, http.MethodGet, "/")
	if got.Status != http.StatusOK || got.RemoteIP != "203.0.113.7" || got.BytesOut <= 0 || got.LatencyMS < 0 {
		t.Errorf("top page log = %+v, want status 200, remote_ip 203.0.113.7, bytes_out > 0", got)
	}
	if _, err := time.Parse(accessLogTimeFormat, got.Time); err != nil {
		t.Errorf("time %q: %v", got.Time, err)
	}
	if e := waitAccessLog(t, logs, http.MethodGet, "/no-such-page"); e.Status != http.StatusNotFound || e.BytesOut <= 0 {
		t.Errorf("404 page log = %+v, want status 404 with the not-found page", e)
	}
	waitAccessLog(t, logs, http.MethodPost, "/admin/login")
	if e := waitAccessLog(t, logs, http.MethodPost, OAuthTokenPath); e.Status != tokenRes.StatusCode {
		t.Errorf("oauth token log status = %d, want %d", e.Status, tokenRes.StatusCode)
	}
	if e := waitAccessLog(t, logs, http.MethodPost, "/api/mcp"); e.Status != http.StatusUnauthorized {
		t.Errorf("mcp log status = %d, want 401", e.Status)
	}

	var adminStatuses []int
	for _, e := range accessLogs(t, logs.String()) {
		if e.Path == "/admin/articles" {
			adminStatuses = append(adminStatuses, e.Status)
		}
		if e.Path == "/healthz" || strings.HasPrefix(e.Path, "/static/") {
			t.Errorf("noise was logged: %+v", e)
		}
		if e.Time == "" || e.Method == "" || e.RemoteIP == "" || e.Status == 0 {
			t.Errorf("log entry lacks a field: %+v", e)
		}
	}
	if len(adminStatuses) != 2 || adminStatuses[0] != http.StatusSeeOther || adminStatuses[1] != http.StatusOK {
		t.Errorf("/admin/articles statuses = %v, want [303 200]", adminStatuses)
	}
	out := logs.String()
	for _, secret := range []string{"secret-query-token", "secret-bearer-token", "secret-cookie-value", "secret-404-token",
		"secret-mcp-token", testPassword, "?t=", "Bearer", "access_token"} {
		if strings.Contains(out, secret) {
			t.Errorf("logs contain %q:\n%s", secret, out)
		}
	}
}

// 公開専用モードもサーバーモードと同じく記録する。管理画面を隠す 404（Pre のミドルウェアが返す）も残る。
func TestAccessLogInPublicOnlyMode(t *testing.T) {
	t.Setenv("THEMES_DIR", t.TempDir())
	logs := &lockedBuffer{}
	env := newTestEnvWith(t, Config{LogOutput: logs, PublicOnly: true}, nil)
	c := env.newClient()
	expectStatus(t, c.get("/admin/login?next=/admin"), http.StatusNotFound)
	if e := waitAccessLog(t, logs, http.MethodGet, "/admin/login"); e.Status != http.StatusNotFound {
		t.Errorf("hidden admin log status = %d, want 404", e.Status)
	}
	if strings.Contains(logs.String(), "next=") {
		t.Errorf("the query string was logged:\n%s", logs.String())
	}
}

// newDesktopEnvLogging は newDesktopEnv と同じデスクトップモードのサーバーを、Echo のログを logs に書かせて起動する。
func newDesktopEnvLogging(t *testing.T, logs *lockedBuffer) *testEnv {
	t.Helper()
	dir := t.TempDir()
	db, err := database.Connect(filepath.Join(dir, "desktop.db"))
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	onCleanup(t, func() { db.Close() })
	if err := database.Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return serveTestEnv(t, Config{DB: db, UploadDir: filepath.Join(dir, "uploads"), AttachmentDir: filepath.Join(dir, "attachments"),
		Desktop: true, LogOutput: logs}, envOptions{noScheduler: true})
}

// デスクトップモードは自分の PC の中だけで使うため、アクセスログを書かない。
func TestAccessLogIsOffInDesktopMode(t *testing.T) {
	t.Setenv("THEMES_DIR", t.TempDir())
	logs := &lockedBuffer{}
	env := newDesktopEnvLogging(t, logs)
	c := env.completeSetup()
	expectStatus(t, c.get("/"), http.StatusOK)
	expectStatus(t, c.get("/admin/articles"), http.StatusOK)
	expectStatus(t, c.get("/no-such-page"), http.StatusNotFound)
	if got := accessLogs(t, logs.String()); len(got) != 0 {
		t.Errorf("desktop mode wrote access logs: %+v", got)
	}
}

func TestDesktopPreviewOrigin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ scheme, host, want string }{
		{"http", "127.0.0.1:8780", "http://127.0.0.1:8780"},
		{"http", "localhost:8780", "http://localhost:8780"},
		{"http", "[::1]:8780", "http://[::1]:8780"},
		{"https", "127.0.0.1:8443", "https://127.0.0.1:8443"},
		{"", "127.0.0.1:8780", "http://127.0.0.1:8780"},
	} {
		got, err := desktopPreviewOrigin(tc.scheme, tc.host)
		if err != nil || got != tc.want {
			t.Errorf("desktopPreviewOrigin(%q, %q) = %q, %v; want %q", tc.scheme, tc.host, got, err, tc.want)
		}
	}
	for _, host := range []string{"", "example.com:8780", "192.168.1.10:8780", "127.0.0.1:8780/x", "user@127.0.0.1:8780",
		"127.0.0.1:8780?x=1", "127.0.0.1:8780#x", "localhost.example.com:8780"} {
		if got, err := desktopPreviewOrigin("http", host); err == nil {
			t.Errorf("desktopPreviewOrigin(http, %q) = %q, want an error", host, got)
		}
	}
}
