package server

import (
	"context"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/i18n"
)

// 公開サーバーの設定（閲覧制限・メンテナンス表示）に共通の失敗の伝え方（remoteSetting.failure）。設定ごとの文の違いは
// remoteSetting の宣言だけで決まり、段階（確認・送る前・送った後）と公開サーバーの応答で、結果が分からないか・何も
// 変わっていないかを伝える。
func TestRemoteSettingFailure(t *testing.T) {
	tr := func(key string) string { return i18n.Translate(string(i18n.EN), key) }
	join := func(a, b string) string { return a + " " + tr(b) }
	unsupported := &remoteError{Status: http.StatusBadRequest, Message: `未対応の action です: "get_x"`}
	unreadable := &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable}
	badJSON := &remoteError{Status: http.StatusOK, Message: "raw unreadable"}
	// 公開サーバーとの通信の失敗は、公開サーバーの応答の文言ではなく結果コードで運ぶ
	// （sendRemoteOnce が Code を付ける）。文言は failure が表示言語で引く。
	gone := &remoteError{Status: 0, Code: remoteCodeUnreachable, Message: "offline"}
	broken := &remoteError{Status: http.StatusBadGateway, Code: remoteCodeServerError, Message: "bad gateway"}
	refused := &remoteError{Status: http.StatusUnprocessableEntity, Code: remoteCodeInvalidRequest, Message: "refused"}
	cases := []struct {
		name    string
		rs      remoteSetting
		re      *remoteError
		phase   remotePhase
		message string
		unknown bool
	}{
		{"old server on read", siteAccessRemote, unsupported, remotePhaseRead, tr("remote_access_unsupported"), false},
		{"old server after send", maintenanceRemote, unsupported, remotePhaseSent,
			join(tr("remote_maint_unsupported"), "remote_maint_not_changed"), false},
		{"other server on read", maintenanceRemote, unreadable, remotePhaseRead, tr("remote_access_unreadable"), false},
		{"unreadable after send", siteAccessRemote, unreadable, remotePhaseSent,
			join(tr("remote_access_unreadable"), "remote_access_outcome_unknown"), true},
		{"broken 200 on read (maintenance)", maintenanceRemote, badJSON, remotePhaseRead, tr("remote_access_unreadable"), false},
		{"broken 200 on read (site access)", siteAccessRemote, badJSON, remotePhaseRead, tr("remote_access_unreadable"), false},
		{"broken 200 before send", siteAccessRemote, badJSON, remotePhaseBeforeSend, join(tr("remote_access_unreadable"), "remote_access_not_sent"), false},
		{"offline on read", maintenanceRemote, gone, remotePhaseRead, tr("remote_error_unreachable"), false},
		{"offline before send", siteAccessRemote, gone, remotePhaseBeforeSend, join(tr("remote_error_unreachable"), "remote_access_not_sent"), false},
		{"offline after send", maintenancePageRemote, gone, remotePhaseSent, join(tr("remote_error_unreachable"), "remote_maint_page_outcome_unknown"), true},
		{"5xx after send", siteAccessRemote, broken, remotePhaseSent, join(i18n.Translate(string(i18n.EN), "remote_error_server", http.StatusBadGateway), "remote_access_outcome_unknown"), true},
		{"refused after send (maintenance)", maintenanceRemote, refused, remotePhaseSent, join(tr("remote_error_invalid_request"), "remote_maint_not_changed"), false},
		{"refused after send (page)", maintenancePageRemote, refused, remotePhaseSent, join(tr("remote_error_invalid_request"), "remote_maint_page_not_changed"), false},
		{"refused after send (site access adds nothing)", siteAccessRemote, refused, remotePhaseSent, tr("remote_error_invalid_request"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.rs.failure(i18n.EN, tc.re, tc.phase)
			if f.Message != tc.message || f.OutcomeUnknown != tc.unknown || f.Status != remoteStatusUnknown || f.RemoteStatus != tc.re.Status {
				t.Fatalf("failure = %+v, want message %q, outcome unknown %v", f, tc.message, tc.unknown)
			}
		})
	}
}

// 公開サーバーへの1回の要求: 送った action の応答でなければ（別のサーバーなど）読み取れない応答とし、未対応の action は
// 古い公開サーバーとして見分ける。
func TestCallRemoteSetting(t *testing.T) {
	f := newFakeRemote(t, func(req SyncRequest) (int, string) {
		switch req.Action {
		case SyncActionGetSiteAccess:
			return http.StatusOK, `{"action":"get_site_access"}`
		case SyncActionGetMaintenance:
			return http.StatusOK, `{"action":"something_else"}`
		}
		return http.StatusBadRequest, `{"message":"未対応の action です: \"` + req.Action + `\""}`
	})
	cfg := remoteConfig{URL: f.srv.URL, SyncPath: "/api/sync-fake", Token: "t"}
	ctx := context.Background()

	var ok SyncSiteAccessResponse
	if err := callRemoteSetting(ctx, cfg, SyncRequest{Action: SyncActionGetSiteAccess}, &ok,
		func() bool { return ok.Action == SyncActionGetSiteAccess }); err != nil {
		t.Fatalf("matching action: %v", err)
	}

	var other SyncMaintenanceResponse
	err := callRemoteSetting(ctx, cfg, SyncRequest{Action: SyncActionGetMaintenance}, &other,
		func() bool { return other.Action == SyncActionGetMaintenance })
	var re *remoteError
	if !errors.As(err, &re) || re.Code != remoteCodeUnreadable || re.Status != http.StatusOK {
		t.Fatalf("other action: err = %v, want an unreadable remoteError", err)
	}

	err = callRemoteSetting(ctx, cfg, SyncRequest{Action: "get_new_thing"}, &other, func() bool { return true })
	if !errors.As(err, &re) || !remoteActionUnsupported(re) {
		t.Fatalf("unknown action: err = %v, want an unsupported action", err)
	}
	if remoteActionUnsupported(&remoteError{Status: http.StatusBadRequest, Message: "入力が正しくありません"}) {
		t.Fatal("a plain 400 must not be taken as an old public server")
	}
}

// 公開サーバー側の設定の保存: 更新日時を指定して保存し、同じ値と日時を読み戻せる。無いキーは空の値と nil。
func TestSaveSettingAtRoundTrip(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	if v, at, err := loadSettingRow(ctx, env.server.db, "remote_setting_test"); err != nil || v != "" || at != nil {
		t.Fatalf("missing key = %q, %v, %v", v, at, err)
	}
	when := time.Date(2026, 11, 29, 12, 34, 56, 0, time.FixedZone("JST", 9*3600))
	for _, value := range []string{"1", "0"} {
		if err := saveSettingAt(ctx, env.server.db, "remote_setting_test", value, when); err != nil {
			t.Fatal(err)
		}
		v, at, err := loadSettingRow(ctx, env.server.db, "remote_setting_test")
		if err != nil || v != value || at == nil || !at.Equal(when) || at.Location() != time.UTC {
			t.Fatalf("saved %q at %v, read %q, %v, %v", value, when, v, at, err)
		}
		when = when.Add(time.Hour)
	}
}

// 訪問者に出す案内の画面（閲覧制限の 401・標準のメンテナンス画面）は同じ形で、タイトルだけが違う。
func TestSiteNoticeHTML(t *testing.T) {
	c := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/?lang=en", nil), httptest.NewRecorder())
	heading := html.EscapeString(i18n.Translate("en", "maintenance_page_title"))
	page := defaultMaintenanceHTML(c)
	if !strings.Contains(page, `<html lang="en">`) || !strings.Contains(page, "<title>"+heading+"</title>") ||
		!strings.Contains(page, `<h1 style="font-size: 1.25rem">`+heading+"</h1>") ||
		!strings.Contains(page, "<p>"+html.EscapeString(i18n.Translate("en", "maintenance_page_body"))+"</p>") {
		t.Fatalf("maintenance page:\n%s", page)
	}
	rec := httptest.NewRecorder()
	c = echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/?lang=en", nil), rec)
	if err := basicAuthChallenge(c); err != nil {
		t.Fatal(err)
	}
	esc := func(key string) string { return html.EscapeString(i18n.Translate("en", key)) }
	want := strings.NewReplacer("<title>"+heading+"</title>", "<title>401 Unauthorized</title>",
		">"+heading+"</h1>", ">"+esc("basic_auth_required_title")+"</h1>",
		"<p>"+esc("maintenance_page_body")+"</p>", "<p>"+esc("basic_auth_required_body")+"</p>").Replace(page)
	if rec.Code != http.StatusUnauthorized || rec.Body.String() != want {
		t.Fatalf("401 page (%d):\n%s\nwant:\n%s", rec.Code, rec.Body.String(), want)
	}
}
