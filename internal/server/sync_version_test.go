package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/auth"
)

// 同期 API の版の確かめ（checkSyncVersion）の試験。PC と公開サーバーは同じ版の SORUS で動かすため、版が違えば
// 公開サーバーは何もせずに 412（version_mismatch）で断り、PC はその code から両方の更新を案内する。

// 版は前後の空白を除いた文字列が完全に一致するときだけ同じとみなす。開発中のビルド（dev）同士は同じ、
// 開発中のビルドとリリースのビルドは違う版、版の無い要求はどの版とも違う。
func TestSyncVersionsMatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		pc, server string
		want       bool
	}{
		{"dev", "dev", true},
		{"v1.2.3", "v1.2.3", true},
		{" v1.2.3\t", "v1.2.3", true},
		{"v1.2.3", "v1.2.4", false},
		{"v1.2.4", "v1.2.3", false},
		{"v1.2.3", "1.2.3", false},
		{"V1.2.3", "v1.2.3", false},
		{"v1.2.3", "v1.2.3-rc1", false},
		{"dev", "v1.2.3", false},
		{"v1.2.3", "dev", false},
		{"", "dev", false},
		{"", "v1.2.3", false},
		{"", "", false},
		{"   ", "", false},
	} {
		if got := syncVersionsMatch(tc.pc, tc.server); got != tc.want {
			t.Errorf("syncVersionsMatch(%q, %q) = %v, want %v", tc.pc, tc.server, got, tc.want)
		}
	}
}

// syncRequestWithVersion は、PC の SORUS の版として version を付けた（nil なら付けない）同期 API の要求を作る。
func (e *syncEnv) syncRequestWithVersion(token string, version *string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		e.t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, e.server.cfg.SyncAPIPath, bytes.NewReader(b))
	req.Header.Set(echo.HeaderAuthorization, "Bearer "+token)
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	if version != nil {
		req.Header.Set(SyncAppVersionHeader, *version)
	}
	return e.serve(req)
}

// 公開サーバーは、PC の SORUS の版が自分と違う（版が無い古い PC を含む）要求を、どの操作でも何もせずに 412 と
// version_mismatch で断り、応答に自分の版を付ける。同じ版なら受け付ける。版はトークンを確かめた後に比べるため、
// 認証できない要求には版を知らせず、ふつうの 401 を返す。
func TestSyncAPIRefusesOtherVersions(t *testing.T) {
	env := newSyncEnv(t)
	withRunningVersion(t, "v1.4.0")
	writer := env.token("山田", auth.RoleWriter)
	editor := env.token("佐藤", auth.RoleEditor)
	str := func(s string) *string { return &s }
	submit := submitRequest(SyncArticle{Title: "版の違う PC からの提出", ContentMarkdown: "本文"})

	for name, version := range map[string]*string{
		"no version (an old PC)": nil,
		"empty version":          str(""),
		"older release":          str("v1.3.9"),
		"newer release":          str("v1.4.1"),
		"development build":      str("dev"),
	} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				token string
				body  any
			}{
				{writer, submit},
				{editor, SyncRequest{Action: SyncActionFetchPending}},
				{editor, SyncRequest{Action: "no_such_action"}},
			} {
				rec := env.syncRequestWithVersion(tc.token, version, tc.body)
				expectSyncStatus(t, rec, http.StatusPreconditionFailed)
				body := decodeSync[struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				}](t, rec)
				if body.Code != SyncVersionMismatchCode || !strings.Contains(body.Message, "v1.4.0") {
					t.Errorf("body = %+v, want code %q naming the server version", body, SyncVersionMismatchCode)
				}
				if got := rec.Header().Get(SyncAppVersionHeader); got != "v1.4.0" {
					t.Errorf("response %s = %q, want v1.4.0", SyncAppVersionHeader, got)
				}
			}
			if n := env.countRows(`SELECT COUNT(*) FROM articles WHERE title = '版の違う PC からの提出'`); n != 0 {
				t.Errorf("articles saved from a PC of another version = %d, want 0", n)
			}
		})
	}

	// 同じ版（前後の空白は除く）なら受け付け、応答に版を付ける。
	rec := env.syncRequestWithVersion(writer, str(" v1.4.0 "), submit)
	expectSyncStatus(t, rec, http.StatusOK)
	if got := rec.Header().Get(SyncAppVersionHeader); got != "v1.4.0" {
		t.Errorf("response %s = %q, want v1.4.0", SyncAppVersionHeader, got)
	}

	// 認証できない要求には、版が違っても 401 を返し、公開サーバーの版を知らせない。
	for _, version := range []*string{nil, str("v1.3.9"), str("v1.4.0")} {
		rec := env.syncRequestWithVersion("not-a-token", version, SyncRequest{Action: SyncActionFetchPending})
		expectSyncStatus(t, rec, http.StatusUnauthorized)
		if got := rec.Header().Get(SyncAppVersionHeader); got != "" {
			t.Errorf("unauthenticated response disclosed %s = %q", SyncAppVersionHeader, got)
		}
	}
}

// 機能ごとに対応を問い合わせる server_info は無い（版の確かめに一本化した）。同じ版の PC が送っても未対応の action として断る。
func TestSyncAPIHasNoServerInfo(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	rec := env.call(env.token("佐藤", auth.RoleEditor), SyncRequest{Action: "server_info"})
	expectSyncStatus(t, rec, http.StatusBadRequest)
	if _, ok := syncPermissions["server_info"]; ok {
		t.Error("syncPermissions still has server_info")
	}
}

// PC は同期 API へのすべての要求に自分の版を付ける。公開サーバーが version_mismatch で断ったら、どの画面でも
// 「両方を最新版に更新して」と、この PC の表示言語で案内する（接続できない・要求が正しくない、とは言わない）。
func TestRemoteVersionMismatchIsExplained(t *testing.T) {
	withRunningVersion(t, "v2.0.0")
	var (
		mu       sync.Mutex
		versions []string
	)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		versions = append(versions, r.Header.Get(SyncAppVersionHeader))
		mu.Unlock()
		w.Header().Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		w.Header().Set(SyncAppVersionHeader, "v1.9.0")
		w.WriteHeader(http.StatusPreconditionFailed)
		_, _ = w.Write([]byte(`{"code":"version_mismatch","message":"PC の SORUS（\"v2.0.0\"）と公開サーバーの SORUS（\"v1.9.0\"）の版が違います"}`))
	}))
	onCleanup(t, other.Close)
	local := newTestEnv(t)
	_, priv, err := auth.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	tok, err := auth.IssueToken(priv, "owner", string(auth.RoleAdmin), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := local.server.saveRemoteConfig(remoteConfig{URL: other.URL, SyncPath: "/api/sync-other", Token: tok}); err != nil {
		t.Fatal(err)
	}
	const ja = "この PC と公開サーバーの SORUS の版が違います。両方を最新版に更新してから、もう一度お試しください"
	const en = "SORUS on this PC and on the publish server are different versions. Update both to the latest version, then try again."

	c := local.loggedIn(admin)
	var test remoteTestResult
	expectStatus(t, c.postJSON("/admin/remote/test", nil, &test), http.StatusOK)
	if test.OK || test.RemoteCode != SyncVersionMismatchCode || test.RemoteStatus != http.StatusPreconditionFailed || test.Message != ja {
		t.Errorf("connection test = %+v, want the version mismatch", test)
	}
	res := c.getJSON("/admin/remote/pending", nil)
	expectStatus(t, res, http.StatusBadGateway)
	expectContains(t, res.Body, `"code":"version_mismatch"`, ja)
	expectNotContains(t, res.Body, "接続できませんでした", "要求が正しくありません", "v1.9.0")

	c.useEnglish()
	test = remoteTestResult{}
	expectStatus(t, c.postJSON("/admin/remote/test", nil, &test), http.StatusOK)
	if test.Message != en {
		t.Errorf("English connection test message = %q, want %q", test.Message, en)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(versions) < 3 {
		t.Fatalf("requests = %d, want at least 3", len(versions))
	}
	for i, v := range versions {
		if v != "v2.0.0" {
			t.Errorf("request %d sent %s = %q, want this PC's v2.0.0", i, SyncAppVersionHeader, v)
		}
	}
}

// 版が違うと分かったら、一括同期は残りの記事を送らずにやめる（招待が認められないときと同じ。どれも同じく断られる）。
func TestRemoteBulkStopsOnVersionMismatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&remoteError{Status: http.StatusPreconditionFailed, Code: SyncVersionMismatchCode}, true},
		{&remoteError{Status: http.StatusUnauthorized, Code: remoteCodeUnauthorized}, true},
		{&remoteError{Status: http.StatusForbidden, Code: remoteCodeForbidden}, true},
		{&remoteError{Status: http.StatusBadRequest, Code: remoteCodeInvalidRequest}, false},
		{&remoteError{Status: http.StatusConflict, Code: SyncConflictCode}, false},
		{&remoteError{Code: remoteCodeUnreachable}, false},
	} {
		if got := remoteRefusesAll(tc.err); got != tc.want {
			t.Errorf("remoteRefusesAll(%+v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
