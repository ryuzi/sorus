package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"sorus/internal/auth"
)

// 保存した変更を、公開サーバーへ自動で反映する。画面は「公開サーバーへ反映する」のボタンと同じ POST を送るため、ここでは、保存した後に開く画面が
// 送る状態になるか（data-flash-key と、隠したバナー）と、送る処理を確かめる。画面の動きは static_js_behavior_test.go。

var bannerTag = regexp.MustCompile(`<div id="remote-dirty-banner"[^>]*>`)

// expectSending は、画面 body が保存した変更を自動で反映する画面か（そのときは、バナーを隠してある）を確かめる。
func expectSending(t *testing.T, step, body string, want bool) {
	t.Helper()
	if got := strings.Contains(body, `data-flash-key="`+flashRemoteSending+`"`); got != want {
		t.Errorf("%s: sends automatically = %t, want %t", step, got, want)
	}
	if want && !strings.Contains(body, `id="remote-push-settings"`) {
		t.Errorf("%s: no button to send with", step)
	}
	if want && bannerShown(body) {
		t.Errorf("%s: the banner is shown while sending", step)
	}
}

// bannerShown は、画面 body に未反映のバナーが見えているか。
func bannerShown(body string) bool {
	tag := bannerTag.FindString(body)
	return tag != "" && !strings.Contains(tag, " hidden")
}

// savedPage は、保存の応答 res の移る先を開いた画面を返す。
func savedPage(t *testing.T, c *client, res *response) string {
	t.Helper()
	path, _, _ := strings.Cut(expectRedirect(t, res, "/admin/"), "#")
	page := c.get(path)
	expectStatus(t, page, http.StatusOK)
	return page.Body
}

// settingSaves は、公開サーバーへ届ける設定を変える画面の保存。どれも、続けて呼ぶと前と違う値を保存する。
func settingSaves(t *testing.T, e *remoteEnv, adm *client) []struct {
	name string
	save func() *response
} {
	t.Helper()
	category := func(op string) string {
		return categorySettingsPath + "/" + strconv.FormatInt(categoryID(t, e.local.db, "news"), 10) + "/" + op
	}
	general := func(changes url.Values) *response {
		return postOpenedForm(t, adm, adm.get("/admin/settings/general"), "/admin/settings/general", changes)
	}
	return []struct {
		name string
		save func() *response
	}{
		{"general", func() *response { return general(url.Values{"site_name": {"自動で届く名前"}}) }},
		{"theme", func() *response { return adm.postForm("/admin/settings/theme", url.Values{"theme": {"magazine"}}) }},
		{"card images", func() *response {
			return adm.postForm("/admin/settings/theme/card-images", url.Values{settingShowFrontCardImages: {"1"}})
		}},
		{"structure", func() *response {
			return adm.postForm("/admin/settings/structure", structureForm([][3]string{{"url", "https://www.example.ac.jp/", "ニュース"}}, ""))
		}},
		{"category created", func() *response {
			return adm.postForm(categorySettingsPath, categoryValues("お知らせ", "news", ""))
		}},
		{"category edited", func() *response { return adm.postForm(category("edit"), categoryValues("新着", "news", "説明")) }},
		{"category deleted", func() *response { return adm.postForm(category("delete"), nil) }},
		{"reader site", func() *response {
			return adm.postForm(headlessSettingsURL, url.Values{"external_site_url": {"https://www.example.jp"}})
		}},
		// 外部表示モードの静的サイトではテーマを使わないので反映しないが、公開サーバーには届ける。
		{"theme of an external site", func() *response { return adm.postForm("/admin/settings/theme", url.Values{"theme": {"docs"}}) }},
	}
}

// どの設定の保存でも、開いた画面が自動で反映し、公開サーバーに届いてバナーが残らない。もう一度開いた画面からは送らない。
func TestSavedSettingsAreSentAutomatically(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	pushToServer(t, adm)
	for _, at := range settingSaves(t, e, adm) {
		page := savedPage(t, adm, at.save())
		if e.local.remoteDirtyList() == "" {
			t.Fatalf("%s: the save changed nothing", at.name)
		}
		expectSending(t, at.name, page, true)
		again := adm.get("/admin").Body
		expectSending(t, at.name+": opened again", again, false)
		if !bannerShown(again) {
			t.Errorf("%s: another screen must show what is not sent", at.name)
		}
		pushToServer(t, adm)
		expectDirty(t, e, "")
		if bannerShown(adm.get("/admin").Body) {
			t.Errorf("%s: the banner stays after sending", at.name)
		}
	}
	expectSettings(t, "server", e.remote.testEnv, map[string]string{"site_name": "自動で届く名前", settingTheme: "docs", settingShowFrontCardImages: "true"})
	expectCategories(t, e.remote.db)
	if got := e.remote.setting(settingSiteMenu); !strings.Contains(got, "ニュース") {
		t.Errorf("site_menu on the server = %s", got)
	}

	// 変えずに保存したときは、送るものが無い。
	expectSending(t, "nothing changed", savedPage(t, adm, postOpenedForm(t, adm, adm.get("/admin/settings/general"), "/admin/settings/general", nil)), false)
}

// 使っている独自テーマの取り込み直しと、画面を移らずに描く「保存して接続テスト」でも届く。
func TestThemeUpdateAndConnectionTestAreSentAutomatically(t *testing.T) {
	t.Parallel()
	e, _, _ := newRemoteThemeEnv(t, false)
	adm := e.local.loggedIn(admin)
	files := testThemeFiles("lab-theme", "研究室テーマ")
	install := func() string {
		return savedPage(t, adm, adm.postThemeZip("lab.zip", testThemeZip(t, "lab-theme", files)))
	}
	pushToServer(t, adm)
	expectSending(t, "a theme that is not used", install(), false)
	expectSending(t, "apply", savedPage(t, adm, adm.postForm("/admin/settings/theme", url.Values{"theme": {"lab-theme"}})), true)
	pushToServer(t, adm)
	files["theme.css"] = "body { color: #abcdef; }"
	expectSending(t, "update the theme in use", install(), true)
	pushToServer(t, adm)
	expectDirty(t, e, "")

	form := formValues(t, adm.get("/admin/settings/general").Body, "/admin/settings/general")
	form.Set("site_name", "接続テストの名前")
	form.Set(formCFAnalyticsTest, "1")
	res := adm.postForm("/admin/settings/general", form)
	expectStatus(t, res, http.StatusOK)
	expectSending(t, "save and test the connection", res.Body, true)
}

// 画像の説明とタグは、画面を開き直さない保存でも自動で反映できる。オフなら、共通バナーに出す。
func TestMediaScreenSendsAutomatically(t *testing.T) {
	t.Parallel()
	for _, role := range []auth.Role{auth.RoleAdmin, auth.RoleEditor} {
		p := newGalleryPCs(t, role)
		auto := func() bool {
			return strings.Contains(bannerTag.FindString(p.admB.get("/admin/media").Body), " data-auto-send")
		}
		if !auto() {
			t.Errorf("%s: the media library does not send automatically", role)
		}
		editMedia(t, p.b, p.admB, p.gate, url.Values{"alt": {"B の正門"}})
		// 一括のタグ付けは、画面を開き直して反映する（static/js/media.js の reloadWithToast）。
		expectSending(t, "bulk tags", p.admB.get("/admin/media?reflect="+flashRemoteSending).Body, true)
		pushToServer(t, p.admB)
		expectServerMedia(t, p.b, p.gate, "B の正門", "", "学校")
		expectDirty(t, p.b, "")
		if err := upsertSetting(p.b.local.db, publishSettingAutoReflect, "0"); err != nil {
			t.Fatal(err)
		}
		if auto() {
			t.Errorf("%s: the media library sends automatically when it is off", role)
		}
	}
}

// オフ・送れない招待・使えない招待・静的サイト・公開先が未設定のときは、公開サーバーへ自動で送らない。URL で頼まれても同じ。
func TestSavedSettingsAreNotSentAutomatically(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		setup  func(t *testing.T, e *remoteEnv)
		banner bool
	}{
		{"off", func(t *testing.T, e *remoteEnv) {
			if err := upsertSetting(e.local.db, publishSettingAutoReflect, "0"); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"static site", func(t *testing.T, e *remoteEnv) {
			if err := e.local.server.savePublishConfig(publishConfig{Kind: publishKindFolder, Folder: publishFolderConfig{Path: t.TempDir()}}); err != nil {
				t.Fatal(err)
			}
			if err := upsertSetting(e.local.db, settingPublishActiveMethod, publishMethodStatic); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"expired invite", func(t *testing.T, e *remoteEnv) {
			cfg := e.local.server.loadRemoteConfig()
			cfg.Token = signedToken(e.remote.priv, `{"alg":"EdDSA","typ":"sorus-cap"}`, `{"sub":"root","role":"admin","exp":1000,"jti":"0123456789abcdef0123456789abcdef"}`)
			if err := e.local.server.saveRemoteConfig(cfg); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"editor invite", func(t *testing.T, e *remoteEnv) { e.configure("sato", auth.RoleEditor) }, false},
		{"writer invite", func(t *testing.T, e *remoteEnv) { e.configure("sato", auth.RoleWriter) }, false},
		{"no destination", func(t *testing.T, e *remoteEnv) {
			if err := e.local.server.saveRemoteConfig(remoteConfig{}); err != nil {
				t.Fatal(err)
			}
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, adm := newCategoryEnv(t)
			pushToServer(t, adm)
			tc.setup(t, e)
			changeSetting(t, e.local.server, "site_name", "届けない名前")
			// 執筆者・編集者の招待でも、新しいカテゴリは作れる（記事と一緒に届く）。
			page := savedPage(t, adm, adm.postForm(categorySettingsPath, categoryValues("お知らせ", "news", "")))
			expectSending(t, "after saving", page, false)
			if got := bannerShown(page); got != tc.banner {
				t.Errorf("banner after saving = %t, want %t", got, tc.banner)
			}
			expectSending(t, "asked by the address", adm.get("/admin?reflect="+flashRemoteSending).Body, false)
		})
	}

	// 管理者の招待の PC でも、設定を送れない編集者の保存では送らない。
	e, adm := newCategoryEnv(t)
	pushToServer(t, adm)
	ed := e.local.loggedIn(chief)
	expectSending(t, "saved by an editor", savedPage(t, ed, ed.postForm(categorySettingsPath, categoryValues("お知らせ", "news", ""))), false)
}

// AI アプリ（MCP）からの変更は、自動では送らない。次に開いた画面のバナーから反映できる。
func TestMCPChangesAreNotSentAutomatically(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	pushToServer(t, adm)
	e.local.allowMCPReaderActions("cms_update_site_structure")
	token := issueMCPToken(adm, "admin", "30")
	if isErr, text := e.local.mcpToolJSON(token, "cms_update_site_structure", map[string]any{"site_menu": []map[string]any{{"type": "articles", "label": "AI のメニュー"}}}, nil); isErr {
		t.Fatal(text)
	}
	page := adm.get("/admin").Body
	expectSending(t, "after a change by MCP", page, false)
	// AI アプリやほかのサイトが示したリンクを開いても、送らない。
	for _, site := range []string{"none", "cross-site", "same-site"} {
		expectSending(t, "a link from "+site, adm.from(site).get("/admin?reflect="+flashRemoteSending).Body, false)
	}
	if !bannerShown(page) || strings.Contains(e.remote.server.getSetting(settingSiteMenu, ""), "AI のメニュー") {
		t.Error("a change by MCP must wait for a person")
	}
}

// 静的サイトと同じ1つの設定を、公開サーバーの画面でも変えられる。
func TestAutoReflectSettingOnPublicServerScreen(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	pushToServer(t, adm)
	const path = "/admin/settings/remote"
	checked := regexp.MustCompile(`<input type="checkbox" id="publish-auto-reflect"[^>]*\bchecked\b`)
	both := func(want bool) {
		t.Helper()
		// 公開サーバーでは、オフでも記事の公開は届く。画面ごとに、オフにすると止まることだけを名前にする。
		for screen, label := range map[string]string{path: "設定や画像の説明を保存したら、自動で公開サーバーに反映する", "/admin/publish?view=static": "保存・公開したら、自動でサイトに反映する"} {
			body := adm.get(screen).Body
			expectContains(t, body, `id="publish-auto-reflect"`, label)
			if got := checked.MatchString(body); got != want {
				t.Errorf("%s: checked = %t, want %t", screen, got, want)
			}
		}
	}
	both(true)
	changeSetting(t, e.local.server, "site_name", "まだ届いていない名前")
	page := savedPage(t, adm, adm.postForm(path+"/auto-reflect", url.Values{publishSettingAutoReflect: {"0"}}))
	expectSending(t, "turned off", page, false)
	if !bannerShown(page) {
		t.Error("the banner must stay when it is turned off")
	}
	both(false)
	// オンにしたら、残っていた変更も届く（バナーを残さない）。
	expectSending(t, "turned on", savedPage(t, adm, adm.postForm(path+"/auto-reflect", url.Values{publishSettingAutoReflect: {"0", "1"}})), true)
	both(true)
	if !e.local.server.loadRemoteConfig().connected() {
		t.Error("the connection was lost")
	}

	// 何も送れない執筆者の招待では出さない。
	e.configure("sato", auth.RoleWriter)
	expectNotContains(t, adm.get(path).Body, `id="publish-auto-reflect"`)
}

// pushInFlight は、反映の要求を公開サーバーの手前で1つずつ止める。started は止まるたびに受け取り、release を受け取るまで進めない。
func pushInFlight(t *testing.T, e *remoteEnv) (started <-chan struct{}, release chan<- struct{}) {
	t.Helper()
	at, next, lost := make(chan struct{}, 8), make(chan struct{}, 8), false
	categorySyncProxy(t, e, func() { at <- struct{}{}; <-next }, &lost)
	return at, next
}

func receive(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// 反映の途中で別の画面へ移っても（要求が取り消されても）、最後まで届く。送っている間に開いた画面には、未反映のバナーを出さない。
func TestPushSurvivesLeavingTheScreen(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	pushToServer(t, adm)
	started, release := pushInFlight(t, e)
	saveGeneral(t, adm, url.Values{"site_name": {"途中で移った名前"}})

	ctx, leave := context.WithCancel(t.Context())
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, testPushPath, nil)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	base, err := url.Parse(e.local.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, cookie := range adm.http.Jar.Cookies(base) {
		req.AddCookie(cookie)
	}
	req.Host = base.Host
	rec, done := httptest.NewRecorder(), make(chan struct{})
	go func() {
		defer close(done)
		e.local.server.Handler().ServeHTTP(rec, req)
	}()
	receive(t, started, "the push")
	leave()
	if page := adm.get("/admin").Body; bannerShown(page) || strings.Contains(page, `data-flash-key="`+flashRemoteSending+`"`) {
		t.Error("the next screen must neither call the change unsent nor send it again while it is being sent")
	}
	release <- struct{}{}
	receive(t, done, "the end of the push")
	expectSettings(t, "server", e.remote.testEnv, map[string]string{"site_name": "途中で移った名前"})
	expectDirty(t, e, "")
	if bannerShown(adm.get("/admin").Body) {
		t.Error("the banner is shown after the change arrived")
	}
}

// 続けて2回保存して反映が重なっても、1つずつ送り、自分の変更どうしを重なりとして尋ねない。
func TestTwoSavesInARowAreSentInOrder(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	pushToServer(t, adm)
	started, release := pushInFlight(t, e)
	results := make(chan *response, 2)
	for i, name := range []string{"1回目の名前", "2回目の名前"} {
		saveGeneral(t, adm, url.Values{"site_name": {name}})
		go func() { results <- adm.postJSON(testPushPath, nil, nil) }()
		if i == 0 {
			receive(t, started, "the first push")
		}
	}
	// 2回目は、1回目が終わるまで公開サーバーへ送らない。
	for e.local.server.remotePushes.Load() < 2 {
		time.Sleep(time.Millisecond)
	}
	if len(started) != 0 {
		t.Error("the second push started before the first one ended")
	}
	release <- struct{}{}
	receive(t, started, "the second push")
	release <- struct{}{}
	for range 2 {
		if res := <-results; res.StatusCode != http.StatusOK {
			t.Errorf("push = %d %s", res.StatusCode, res.Body)
		}
	}
	expectSettings(t, "server", e.remote.testEnv, map[string]string{"site_name": "2回目の名前"})
	expectSettings(t, "PC", e.local, map[string]string{"site_name": "2回目の名前"})
	expectDirty(t, e, "")
}

// つながらない・重なったときは、保存した内容を残して未反映のままにし、次の画面のバナーから送り直せる。
func TestUnsentSettingsStayInTheBanner(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	pushToServer(t, adm)
	cfg := e.local.server.loadRemoteConfig()
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	if _, err := e.local.db.Exec(`UPDATE settings SET value = ? WHERE value = ?`, dead.URL, cfg.URL); err != nil {
		t.Fatal(err)
	}
	expectSending(t, "offline", savedPage(t, adm, postOpenedForm(t, adm, adm.get("/admin/settings/general"), "/admin/settings/general", url.Values{"site_name": {"つながらない名前"}})), true)
	if got := pushResult(t, adm, nil, http.StatusBadGateway); !slices.Equal(got.DirtySettings, []string{"general"}) {
		t.Errorf("unsent after the failure = %q", got.DirtySettings)
	}
	page := adm.get("/admin").Body
	expectSending(t, "next screen", page, false)
	if !bannerShown(page) || e.local.setting("site_name") != "つながらない名前" {
		t.Error("the saved change must stay on the PC and in the banner")
	}
	if _, err := e.local.db.Exec(`UPDATE settings SET value = ? WHERE value = ?`, cfg.URL, dead.URL); err != nil {
		t.Fatal(err)
	}

	changeSetting(t, e.remote.server, "site_name", "ほかの管理者の名前")
	conflicts := pushResult(t, adm, nil, http.StatusConflict).Conflicts
	if page := adm.get("/admin").Body; !bannerShown(page) {
		t.Error("the banner must stay when the choice is put off")
	}
	pushResult(t, adm, choose(conflicts), http.StatusOK)
	expectSettings(t, "server", e.remote.testEnv, map[string]string{"site_name": "つながらない名前"})
	expectDirty(t, e, "")
}
