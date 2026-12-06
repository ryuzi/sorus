package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"sorus/internal/auth"
)

// G1 の指摘の再発防止: 公開サーバーの応答の文言（re.Message）を、利用者に見せる文に使わない。
// 失敗はすべて結果コードからこの PC の言葉に訳す。サーバー側の日本語文面（XYZ の目印付き）が
// 応答に混ざらないことと、英語モードの応答に日本語が混ざらないことを EN/JA 両方で確かめる。

// pushFailureFake は server_info に応え、sync_settings を status・body で失敗させる公開サーバーの代わり。
func pushFailureFake(t *testing.T, status int, body string) *fakeRemote {
	t.Helper()
	return newFakeRemote(t, func(req SyncRequest) (int, string) {
		if req.Action == SyncActionServerInfo {
			return http.StatusOK, `{"action":"server_info","schedule":true,"custom_themes":true}`
		}
		return status, body
	})
}

func TestPushFailureSpeaksPCLanguage(t *testing.T) {
	for _, lang := range []string{"ja", "en"} {
		t.Run(lang, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				status  int
				body    string
				closed  bool
				want    []string
				wantEN  []string
				notWant string
			}{
				{name: "rejected", status: http.StatusUnprocessableEntity,
					body:    `{"message":"サーバー側の失敗文面422XYZ"}`,
					want:    []string{"要求が正しくありません", "公開サーバーの設定とテーマは変更されていません"},
					wantEN:  []string{"The request is not valid", "The publish server rejected the request"},
					notWant: "サーバー側の失敗文面422XYZ"},
				{name: "server error", status: http.StatusInternalServerError,
					body:    `{"message":"サーバー側の失敗文面500XYZ"}`,
					want:    []string{"公開サーバーでエラーが発生しました（500）", "分かりません"},
					wantEN:  []string{"The publish server returned an error (500)", "unknown whether the settings reached"},
					notWant: "サーバー側の失敗文面500XYZ"},
				{name: "unreachable", closed: true,
					want:    []string{"接続できませんでした", "公開サーバーの設定とテーマは変更していません"},
					wantEN:  []string{"Could not connect to the publish server", "nothing was sent"},
					notWant: "サーバー側の失敗文面XYZ"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					local := newTestEnv(t)
					fake := pushFailureFake(t, tc.status, tc.body)
					configureFake(t, local, fake)
					if tc.closed {
						fake.srv.Close()
					}
					c := local.loggedIn(admin)
					if lang == "en" {
						c.useEnglish()
					}
					var out struct {
						Message string `json:"message"`
					}
					res := c.postJSON("/admin/remote/settings/push", nil, &out)
					expectStatus(t, res, http.StatusBadGateway)
					want := tc.want
					if lang == "en" {
						want = tc.wantEN
						expectNoJapanese(t, "English push failure message", out.Message)
					}
					expectContains(t, out.Message, want...)
					if strings.Contains(out.Message, tc.notWant) {
						t.Errorf("message shows the public server's wording: %q", out.Message)
					}
				})
			}
		})
	}
}

func TestPushGalleryFailureSpeaksPCLanguage(t *testing.T) {
	for _, lang := range []string{"ja", "en"} {
		t.Run(lang, func(t *testing.T) {
			local := newTestEnv(t)
			fake := newFakeRemote(t, func(req SyncRequest) (int, string) {
				switch req.Action {
				case SyncActionServerInfo:
					return http.StatusOK, `{"action":"server_info","schedule":true,"custom_themes":true}`
				case SyncActionSyncSettings:
					return http.StatusOK, `{"action":"sync_settings","settings":{"site_menu":[],"site_footer_menu":[],"front_sections":[],"show_author":false,"ai_enabled":true}}`
				default:
					return http.StatusInternalServerError, `{"message":"サーバー側のギャラリー文面XYZ"}`
				}
			})
			configureFake(t, local, fake)
			if err := local.server.saveSiteStructure(t.Context(), SiteStructure{
				FrontSections: []FrontSection{{Type: FrontSectionGallery, Tag: "学校", Title: "写真", Limit: 4}},
			}); err != nil {
				t.Fatal(err)
			}
			c := local.loggedIn(admin)
			if lang == "en" {
				c.useEnglish()
			}
			var out struct {
				Message string `json:"message"`
				Partial bool   `json:"partial"`
			}
			res := c.postJSON("/admin/remote/settings/push", nil, &out)
			expectStatus(t, res, http.StatusBadGateway)
			if !out.Partial {
				t.Errorf("gallery failure must be partial: %+v", out)
			}
			want := []string{"フォトギャラリーの画像を反映できませんでした", "公開サーバーでエラーが発生しました（500）"}
			if lang == "en" {
				want = []string{"photo gallery pictures could not be sent", "The publish server returned an error (500)"}
				expectNoJapanese(t, "English gallery failure message", out.Message)
			}
			expectContains(t, out.Message, want...)
			if strings.Contains(out.Message, "サーバー側のギャラリー文面XYZ") {
				t.Errorf("message shows the public server's wording: %q", out.Message)
			}
		})
	}
}

func TestRemoteMCPInfoFailureSpeaksPCLanguage(t *testing.T) {
	for _, lang := range []string{"ja", "en"} {
		t.Run(lang, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				status  int
				body    string
				want    []string
				wantEN  []string
				notWant string
			}{
				{name: "known code", status: http.StatusUnauthorized,
					body:    `{"message":"サーバー側のMCP文面401XYZ","code":"unauthorized"}`,
					want:    []string{"認められませんでした"},
					wantEN:  []string{"did not accept the token"},
					notWant: "サーバー側のMCP文面401XYZ"},
				{name: "unknown code", status: http.StatusInternalServerError,
					body:    `{"message":"サーバー側のMCP文面500XYZ","code":"mystery_xyz"}`,
					want:    []string{"公開サーバーでエラーが発生しました（500）"},
					wantEN:  []string{"The publish server returned an error (500)"},
					notWant: "サーバー側のMCP文面500XYZ"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					local := newTestEnv(t)
					fake := newFakeRemote(t, func(SyncRequest) (int, string) { return tc.status, tc.body })
					configureFake(t, local, fake)
					c := local.loggedIn(admin)
					if lang == "en" {
						c.useEnglish()
					}
					var out struct {
						Error string `json:"error"`
					}
					expectStatus(t, c.getJSON(MCPRemoteSettingsPath, &out), http.StatusOK)
					if out.Error == "" {
						t.Fatal("MCP info failure has no error message")
					}
					want := tc.want
					if lang == "en" {
						want = tc.wantEN
						expectNoJapanese(t, "English MCP failure message", out.Error)
					}
					expectContains(t, out.Error, want...)
					if strings.Contains(out.Error, tc.notWant) {
						t.Errorf("message shows the public server's wording: %q", out.Error)
					}
				})
			}
		})
	}
}

func TestRemoteJoinPingFailureSpeaksPCLanguage(t *testing.T) {
	_, priv, err := auth.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	tok, err := auth.IssueToken(priv, "yamada", string(auth.RoleAdmin), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, lang := range []string{"ja", "en"} {
		t.Run(lang, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				handler func(SyncRequest) (int, string)
				closed  bool
				want    []string
				wantEN  []string
				notWant string
			}{
				{name: "rejected", handler: func(SyncRequest) (int, string) {
					return http.StatusUnauthorized, `{"message":"サーバー側の参加文面401XYZ","code":"unauthorized"}`
				},
					want:    []string{"まだ参加していません", "認められませんでした"},
					wantEN:  []string{"has not joined", "did not accept the token"},
					notWant: "サーバー側の参加文面401XYZ"},
				{name: "unreachable", closed: true,
					want:    []string{"まだ参加していません", "接続できませんでした"},
					wantEN:  []string{"has not joined", "Could not connect to the publish server"},
					notWant: "サーバー側の参加文面XYZ"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					local := newTestEnv(t)
					var code string
					if tc.closed {
						dead := httptest.NewServer(http.NotFoundHandler())
						dead.Close()
						var err error
						code, err = EncodeInviteCode(dead.URL+"/api/sync-fake", tok)
						if err != nil {
							t.Fatal(err)
						}
					} else {
						fake := newFakeRemote(t, tc.handler)
						var err error
						code, err = EncodeInviteCode(fake.srv.URL+"/api/sync-fake", tok)
						if err != nil {
							t.Fatal(err)
						}
					}
					c := local.loggedIn(admin)
					if lang == "en" {
						c.useEnglish()
					}
					res := c.postForm("/admin/settings/remote/join", url.Values{"invite_code": {code}})
					expectStatus(t, res, http.StatusUnprocessableEntity)
					want := tc.want
					if lang == "en" {
						want = tc.wantEN
					}
					expectContains(t, res.Body, want...)
					if strings.Contains(res.Body, tc.notWant) {
						t.Errorf("page shows the public server's wording %q", tc.notWant)
					}
					if cfg := local.server.loadRemoteConfig(); cfg.Token != "" {
						t.Errorf("failed join saved a token: %+v", cfg)
					}
				})
			}
		})
	}
}
