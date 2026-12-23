package server

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// 最後にそろった値が分からない項目を、公開サーバーが実際に使っている値（だれも決めていなければ初期値）と比べる決まりの試験。

// v0250Server は、v0.25.0 のうちに管理者が1人参加しただけの公開サーバーに残る設定（参加した PC が必ず送った AI 機能の ON/OFF）。
var v0250Server = []string{settingAIEnabled, "1"}

func seedEnglishArticle(t *testing.T, e *testEnv) {
	t.Helper()
	seedArticle(t, e.db, article.Article{Title: "Hello", Slug: "hello", Lang: "en", ContentMarkdown: "Hi", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
}

// 参加しただけの PC に前の版が書いた行（ホスト名のサイト名・空の構成・多言語対応の OFF）は、公開サーバーが使っている値と違うので、黙って
// 送らずに尋ねる。公開サーバーの内容を選べば、だれも決めていない値も PC の値になり、もう尋ねない。同じ値の行では何も出さない。
func TestSettingsJoinedPCAsksBeforeChangingTheSite(t *testing.T) {
	t.Parallel()
	e, _ := newCategoryEnv(t)
	upgradeSite(t, e.remote.testEnv, remoteConfig{}, v0250Server...)
	seedEnglishArticle(t, e.remote.testEnv)
	upgradeSite(t, e.local, e.local.server.loadRemoteConfig(), "site_name", "127.0.0.1", settingMultilingualEnabled, "0", settingShowAuthor, "0",
		settingOGImageDesign, "clean", settingSiteMenu, "[]", settingFrontSections, "[]")
	adm := e.local.loggedIn(admin)
	expectBanner(t, adm, true)
	conflicts := pushResult(t, adm, nil, http.StatusConflict).Conflicts
	asked := []string{settingLabel("site_name"), settingLabel(settingMultilingualEnabled), settingLabel(settingFrontSections)}
	if got := conflictLabels(conflicts); !slices.Equal(got, asked) {
		t.Fatalf("conflicts = %q, want %q", got, asked)
	}
	expectSettings(t, "server before the choice", e.remote.testEnv, map[string]string{"site_name": "(未設定)", settingMultilingualEnabled: "(未設定)", settingFrontSections: "(未設定)"})
	pushResult(t, adm, choose(conflicts, asked...), http.StatusOK)
	expectDirty(t, e, "")
	want := map[string]string{"site_name": DefaultSiteName, settingMultilingualEnabled: "1", settingFrontSections: `[{"type":"article_list"}]`}
	expectSettings(t, "PC", e.local, want)
	pushToServer(t, adm)
	expectDirty(t, e, "")
}

// だれも決めていない値が後で変わったら（英語の記事が公開されて、多言語対応が ON になった）、PC の OFF を黙って置き換えず、送りもせずに尋ねる。
func TestSettingsDefaultChangedLaterIsAsked(t *testing.T) {
	t.Parallel()
	e, _ := newCategoryEnv(t)
	upgradeSite(t, e.remote.testEnv, remoteConfig{}, v0250Server...)
	upgradeSite(t, e.local, e.local.server.loadRemoteConfig(), settingMultilingualEnabled, "0")
	adm := e.local.loggedIn(admin)
	expectBanner(t, adm, false)
	seedEnglishArticle(t, e.remote.testEnv)
	if err := e.local.server.SyncSettingsFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	expectSettings(t, "PC", e.local, map[string]string{settingMultilingualEnabled: "0"})
	expectDirty(t, e, remoteDirtyGeneral)
	pushChoosingThisPC(t, adm, settingLabel(settingMultilingualEnabled))
	expectSettings(t, "server", e.remote.testEnv, map[string]string{settingMultilingualEnabled: "0"})
	expectDirty(t, e, "")
}

// 上げてから初めて変えた項目は、公開サーバーでだれも決めていなくても、尋ねずに届く（比べたときの初期値を覚えている）。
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
	pushChoosingThisPC(t, adm, settingLabel(settingMultilingualEnabled)) // 英語の記事で初期値が変わった項目だけは尋ねる。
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
			pushChoosingThisPC(t, adm, settingLabel("copyright"))
			expectDirty(t, e, "")
		})
	}
}
