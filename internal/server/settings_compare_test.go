package server

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// 公開サーバーでだれも決めていない項目と、最後にそろった値が分からない項目の決まりの試験。

// v0250Server は、v0.25.0 のうちに管理者が1人参加しただけの公開サーバーに残る設定（参加した PC が必ず送った AI 機能の ON/OFF）。
var v0250Server = []string{settingAIEnabled, "1"}

func seedEnglishArticle(t *testing.T, e *testEnv) {
	t.Helper()
	seedArticle(t, e.db, article.Article{Title: "Hello", Slug: "hello", Lang: "en", ContentMarkdown: "Hi", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
}

// 前の版でつなぎ、設定を一度も反映していない1人の人には、公開サーバーでだれも決めていない項目を尋ねずに届ける（初期値の「SORUS」か自分の
// サイト名か、とは尋ねない）。PC の値が初期値と同じ項目は、反映しなくても同じなので、未反映にしない。
func TestSettingsNobodyDecidedIsNotAsked(t *testing.T) {
	t.Parallel()
	e, _ := newCategoryEnv(t)
	upgradeSite(t, e.remote.testEnv, remoteConfig{}, v0250Server...)
	seedEnglishArticle(t, e.remote.testEnv)
	want := map[string]string{"site_name": "学校", settingMultilingualEnabled: "0", "theme": "docs", settingFrontSections: `[{"type":"hero"}]`}
	rows := []string{settingShowAuthor, "0", settingOGImageDesign, "clean", settingSiteMenu, "[]"}
	for key, value := range want {
		rows = append(rows, key, value)
	}
	upgradeSite(t, e.local, e.local.server.loadRemoteConfig(), rows...)
	adm := e.local.loggedIn(admin)
	expectBanner(t, adm, true)
	pushToServer(t, adm)
	expectSettings(t, "server", e.remote.testEnv, want)
	expectSettings(t, "server", e.remote.testEnv, map[string]string{settingShowAuthor: "(未設定)", settingSiteMenu: "(未設定)"})
	expectDirty(t, e, "")
}

// 上げてから初めて変えた項目も、公開サーバーでだれも決めていなければ、尋ねずに届く。
func TestSettingsFirstChangeAfterComparingIsNotAsked(t *testing.T) {
	t.Parallel()
	e, _ := newCategoryEnv(t)
	upgradeSite(t, e.remote.testEnv, remoteConfig{}, v0250Server...)
	upgradeSite(t, e.local, e.local.server.loadRemoteConfig(), "analytics_dashboard_url", "")
	adm := e.local.loggedIn(admin)
	syncPC(t, e)
	saveGeneral(t, adm, url.Values{"copyright": {"(c) 学校"}, "base_url": {"https://school.example.jp"}, settingShowAuthor: {"1"}})
	saveStructure(t, adm, "メニュー")
	pushToServer(t, adm)
	expectSettings(t, "server", e.remote.testEnv, map[string]string{"copyright": "(c) 学校", "base_url": "https://school.example.jp", settingShowAuthor: "1"})
	expectDirty(t, e, "")
}

// 新しい公開サーバーへ初めてつなぐ PC には、AI 機能の OFF が参加と同時に届いても、反映より先に記事が公開されても、尋ねない。
func TestSettingsJoinNewServerAsksNothing(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t)
	upgradeSite(t, e.local, remoteConfig{}, "site_name", "学校", "copyright", "(c) 学校", settingMultilingualEnabled, "0", settingAIEnabled, "0",
		"base_url", "https://school.example.jp", "theme", "magazine", settingFrontPage, "about", settingFrontSections, `[{"type":"hero"}]`)
	adm := e.local.loggedIn(admin)
	code, err := EncodeInviteCode(e.remote.srv.URL+e.remote.server.cfg.SyncAPIPath, e.remote.token("root", auth.RoleAdmin))
	if err != nil {
		t.Fatal(err)
	}
	expectRedirect(t, adm.postForm("/admin/settings/remote/join", url.Values{"invite_code": {code}}), "/admin/settings/remote?flash=remote_joined_ai_off")
	e.local.server.WaitForMediaSync(t.Context())
	expectSettings(t, "server after joining", e.remote.testEnv, map[string]string{settingAIEnabled: "0", "site_name": "(未設定)"})
	seedEnglishArticle(t, e.remote.testEnv)
	syncPC(t, e)
	expectDirty(t, e, "general,theme,structure")
	pushToServer(t, adm)
	expectDirty(t, e, "")
}

// 招待が期限切れ・無効で比べられない間は、未反映を今までどおり出し、招待の入れ直しに進むボタンを置く。入れ直すと比べ直す。
func TestSettingsUnusableInviteLeadsToRejoin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		refuse func(t *testing.T, e *remoteEnv) (token string)
	}{
		{"expired", func(t *testing.T, e *remoteEnv) string {
			return signedToken(e.remote.priv, `{"alg":"EdDSA","typ":"sorus-cap"}`, `{"sub":"root","role":"admin","exp":1000,"jti":"0123456789abcdef0123456789abcdef"}`)
		}},
		{"refused by the server", func(t *testing.T, e *remoteEnv) string {
			_, other, err := auth.GenerateKeyPair()
			if err != nil {
				t.Fatal(err)
			}
			token, err := auth.IssueToken(other, "root", string(auth.RoleAdmin), time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			return token
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newRemoteEnv(t)
			e.configure("root", auth.RoleAdmin)
			cfg := e.local.server.loadRemoteConfig()
			upgradeSite(t, e.remote.testEnv, remoteConfig{}, "site_name", "学校")
			bad := cfg
			bad.Token = tc.refuse(t, e)
			upgradeSite(t, e.local, bad, "site_name", "学校", "copyright", "(c) 学校")
			adm := e.local.loggedIn(admin)
			const rejoin = `id="remote-rejoin" href="/admin/settings/remote#remote-join"`
			expectBanner(t, adm, true)
			body := adm.get("/admin").Body
			if !strings.Contains(body, rejoin) || strings.Contains(body, `id="remote-push-settings"`) {
				t.Error("the banner does not lead to entering a new invite")
			}
			expectContains(t, adm.get("/admin/settings/remote").Body, `<details id="remote-manage" class="publish-manage" open>`)

			if err := e.local.server.saveRemoteConfig(cfg); err != nil {
				t.Fatal(err)
			}
			body = adm.get("/admin").Body
			if strings.Contains(body, rejoin) || !strings.Contains(body, `id="remote-push-settings"`) {
				t.Error("the banner still leads to entering a new invite after rejoining")
			}
			pushToServer(t, adm)
			expectDirty(t, e, "")
		})
	}
}
