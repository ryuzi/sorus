package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sorus/internal/analytics"
)

// 試験だけの Cloudflare の値（実際のトークン・アカウントではない）。
const (
	cfTestToken   = "cf-test-token-THIS-MUST-NEVER-BE-SHOWN-0123"
	cfTestAccount = "0123456789abcdef0123456789abcdef"
	// cfTestSiteURL は試験の公開サイトの URL（generalSettingsForm の base_url と同じ）。cfTestHost はそのホスト名。
	cfTestSiteURL = "https://media.example.jp"
	cfTestHost    = "media.example.jp"
	// gaTestTag は Cloudflare のものでない計測タグ。Cloudflare の数字は計測タグに頼らないことを確かめるのに使う。
	gaTestTag = `<script async src="https://www.googletagmanager.com/gtag/js?id=G-TEST"></script>`
)

// fakeCFAnalytics は Cloudflare の GraphQL Analytics API の模擬サーバー。status・report・pages で応答を決める。
// pagesFn があれば、記事ごとの閲覧数の問い合わせには pagesFn（続きの $after を受け取る）の応答を返す。
type fakeCFAnalytics struct {
	srv   *httptest.Server
	calls atomic.Int32

	mu       sync.Mutex
	status   int
	report   string
	pages    string
	pagesFn  func(after string) string
	auths    []string
	hosts    []string
	accounts []string
	afters   []string
	// siteTagged は siteTag で絞った（または $site を送った）問い合わせの数。0 でなければならない。
	siteTagged int
}

// useFakeCloudflareAnalytics は Cloudflare への問い合わせ先を模擬サーバーにし、覚えた数字を捨てる。
func useFakeCloudflareAnalytics(t *testing.T) *fakeCFAnalytics {
	t.Helper()
	f := &fakeCFAnalytics{status: http.StatusOK, report: cfReportResponse(), pages: cfPagesResponse}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		var body struct {
			Query     string            `json:"query"`
			Variables map[string]string `json:"variables"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.auths = append(f.auths, r.Header.Get("Authorization"))
		f.hosts = append(f.hosts, body.Variables["host"])
		if _, ok := body.Variables["site"]; ok || strings.Contains(body.Query, "siteTag") {
			f.siteTagged++
		}
		f.accounts = append(f.accounts, body.Variables["account"])
		status, out := f.status, f.report
		if strings.Contains(body.Query, "SorusPages") {
			out = f.pages
			if f.pagesFn != nil {
				out = f.pagesFn(body.Variables["after"])
			}
			f.afters = append(f.afters, body.Variables["after"])
		}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, out)
	}))
	prev := cloudflareAnalyticsEndpoint
	cloudflareAnalyticsEndpoint = f.srv.URL
	cloudflareAnalyticsCache.Clear()
	t.Cleanup(func() {
		cloudflareAnalyticsEndpoint = prev
		cloudflareAnalyticsCache.Clear()
		f.srv.Close()
	})
	return f
}

func (f *fakeCFAnalytics) respond(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.report, f.pages, f.pagesFn = status, body, body, nil
}

// respondPages は記事ごとの閲覧数の問い合わせに、fn（続きの $after を受け取る）の応答を返させる。
func (f *fakeCFAnalytics) respondPages(fn func(after string) string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pagesFn = fn
}

// healthy は応答を、数字を返す既定の状態に戻す。
func (f *fakeCFAnalytics) healthy() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.report, f.pages, f.pagesFn = http.StatusOK, cfReportResponse(), cfPagesResponse, nil
}

func (f *fakeCFAnalytics) lastRequest(t *testing.T) (auth, host, account string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.auths) == 0 {
		t.Fatal("no request reached the fake Cloudflare")
	}
	n := len(f.auths) - 1
	if f.siteTagged != 0 {
		t.Errorf("%d requests filtered by siteTag; the site must be chosen by requestHost only", f.siteTagged)
	}
	return f.auths[n], f.hosts[n], f.accounts[n]
}

// cfReportResponse は Report の応答: 今日 11 PV（訪問 7）・昨日 3 PV・直近30日 300 PV・前の30日 200 PV。ページは記事・
// 末尾の / 違い・一覧・トップ、流入元は検索・直接・自分のサイト（直接にまとめる）。1時間ごとの区切りは協定世界時で、
// 今日の 11 PV は日本時間の午前0時台（4）と午前8時台（7）。どちらも協定世界時ではまだ前の日だが、サイトのタイムゾーン
// （日本時間）で今日に入る。昨日の 3 PV は日本時間の午後11時台。
func cfReportResponse() string {
	y, m, d := clockNow().In(jst).Date()
	hour := func(daysAgo, h int) string {
		return time.Date(y, m, d-daysAgo, h, 0, 0, 0, jst).UTC().Format(time.RFC3339)
	}
	return `{"data":{"viewer":{"accounts":[{
	  "hourly":[
	    {"count":286,"sum":{"visits":111},"dimensions":{"datetimeHour":"` + hour(10, 12) + `"}},
	    {"count":3,"sum":{"visits":2},"dimensions":{"datetimeHour":"` + hour(1, 23) + `"}},
	    {"count":4,"sum":{"visits":3},"dimensions":{"datetimeHour":"` + hour(0, 0) + `"}},
	    {"count":7,"sum":{"visits":4},"dimensions":{"datetimeHour":"` + hour(0, 8) + `"}}],
	  "previous":[{"count":200,"sum":{"visits":100}}],
	  "pages":[
	    {"count":90,"dimensions":{"requestPath":"/articles/keion-live"}},
	    {"count":40,"dimensions":{"requestPath":"/tags/news"}},
	    {"count":30,"dimensions":{"requestPath":"/"}},
	    {"count":10,"dimensions":{"requestPath":"/articles/keion-live/"}}],
	  "referrers":[
	    {"count":50,"dimensions":{"refererHost":"news.google.com"}},
	    {"count":15,"dimensions":{"refererHost":""}},
	    {"count":10,"dimensions":{"refererHost":"media.example.ac.jp"}}]
	}]}},"errors":null}`
}

// cfPagesResponse は記事ごとの閲覧数の応答: 軽音楽部の記事が 700 + 77、図書館の記事が 3、下書きのパスが 5（照合しない）。
const cfPagesResponse = `{"data":{"viewer":{"accounts":[{"pages":[
  {"count":700,"dimensions":{"requestPath":"/articles/keion-live"}},
  {"count":77,"dimensions":{"requestPath":"/articles/keion-live/"}},
  {"count":5,"dimensions":{"requestPath":"/articles/secret-draft"}},
  {"count":3,"dimensions":{"requestPath":"/articles/library-room"}}]}]}}}`

// cfNoDataResponse は問い合わせは通ったが、このサイトのデータが無い（1回も読まれていない）応答。
const cfNoDataResponse = `{"data":{"viewer":{"accounts":[{"hourly":[],"previous":[],"pages":[],"referrers":[]}]}}}`

// cfPathsPage は記事ごとの閲覧数の応答の1回分（paths をそれぞれ views 回）。
func cfPathsPage(paths []string, views int) string {
	groups := make([]string, len(paths))
	for i, p := range paths {
		groups[i] = fmt.Sprintf(`{"count":%d,"dimensions":{"requestPath":%q}}`, views, p)
	}
	return `{"data":{"viewer":{"accounts":[{"pages":[` + strings.Join(groups, ",") + `]}]}}}`
}

// configureCloudflareAnalytics は API トークン・アカウント ID を保存する。計測タグは Cloudflare のものでなくてよい
// （Cloudflare の数字は計測タグに頼らない）。公開サイトの URL が無ければ cfTestSiteURL を保存する。
func configureCloudflareAnalytics(t *testing.T, env *testEnv) {
	t.Helper()
	settings := map[string]string{"analytics_tag": gaTestTag, settingCFAnalyticsToken: cfTestToken, settingCFAnalyticsAccount: cfTestAccount}
	if env.server.getSetting("base_url", env.server.getBaseURL()) == "" {
		settings["base_url"] = cfTestSiteURL
	}
	for k, v := range settings {
		if err := upsertSetting(env.db, k, v); err != nil {
			t.Fatal(err)
		}
	}
}

// captureLogs は Echo のログ（警告・誤り）を logs にも書かせる。
func captureLogs(env *testEnv) *lockedBuffer {
	logs := &lockedBuffer{}
	env.server.echo.Logger.SetOutput(logs)
	return logs
}

// expectNoToken は API トークンが画面・ログのどこにも出ていないことを確かめる。
func expectNoToken(t *testing.T, where, text string) {
	t.Helper()
	if strings.Contains(text, cfTestToken[:10]) || strings.Contains(text, "THIS-MUST-NEVER-BE-SHOWN") {
		t.Errorf("%s contains the Cloudflare API token", where)
	}
}

// generalFormWithCloudflare は基本設定のフォームに Cloudflare Web Analytics の欄を足したもの。計測タグは Cloudflare の
// ものでない（要らないことを確かめる）。公開サイトの URL は cfTestSiteURL。
func generalFormWithCloudflare(token, account string) url.Values {
	form := generalSettingsForm()
	form.Set("analytics_tag", gaTestTag)
	form.Set("base_url", cfTestSiteURL+"/")
	form.Set(formCFAnalyticsToken, token)
	form.Set(formCFAnalyticsAccount, account)
	return form
}

// 基本設定で API トークンとアカウント ID を保存する。トークンは画面に出さず、空欄で保存すれば保存済みのものを使い続け、
// 「接続を解除」で消す。アカウント ID は 32 桁の16進数だけを受け付ける。公開サーバーへ送る設定は変わらない。
func TestCloudflareAnalyticsSettingsSave(t *testing.T) {
	env := newTestEnv(t)
	logs := captureLogs(env)
	adm := env.loggedIn(admin)

	pushedBefore := env.server.remoteGeneralSettings()
	expectRedirect(t, adm.postForm("/admin/settings/general", generalFormWithCloudflare(" "+cfTestToken+" ", strings.ToUpper(cfTestAccount))),
		"/admin/settings/general?flash=settings_saved")
	if got := env.setting(settingCFAnalyticsToken); got != cfTestToken {
		t.Fatalf("saved token = %q", got)
	}
	if got := env.setting(settingCFAnalyticsAccount); got != cfTestAccount {
		t.Fatalf("saved account = %q, want lower case", got)
	}
	after := env.server.remoteGeneralSettings()
	expectNoToken(t, "the settings pushed to the publish server", fmt.Sprintf("%+v", after))
	if after.AnalyticsTag != gaTestTag || pushedBefore.AnalyticsTag == after.AnalyticsTag {
		t.Errorf("the tracking tag should still be pushed: %+v", after)
	}

	body := adm.get("/admin/settings/general").Body
	expectNoToken(t, "the settings page", body)
	sec := body[indexOf(t, body, `<div id="cf-analytics"`):]
	sec = sec[:indexOf(t, sec, "</fieldset>")]
	expectContains(t, sec, "Cloudflare Web Analytics の数字を SORUS に表示する（任意）", `name="cf_analytics_api_token" type="password"`,
		`placeholder="保存済み（変えるときだけ入力）"`, `name="cf_analytics_account_id" type="text" value="`+cfTestAccount+`"`,
		`id="cf-analytics-status"`, "接続済みです。", `name="cf_analytics_test" value="1" class="btn btn-secondary btn-sm">保存して接続テスト</button>`,
		`name="cf_analytics_disconnect" value="1" class="btn btn-ghost btn-sm" data-confirm=`, "「＋トークンを作成」",
		"権限で「アカウント分析」を検索して「読み取り」だけを許可したトークン", "この画面の上の「公開サイトURL」のドメイン")
	expectNotContains(t, sec, "計測タグから", "Account Analytics: Read")

	// トークンの欄が空なら、保存済みのトークンを使い続ける（アカウント ID は入力どおりにする）。
	expectRedirect(t, adm.postForm("/admin/settings/general", generalFormWithCloudflare("", "")), "/admin/settings/general?flash=settings_saved")
	if got := env.setting(settingCFAnalyticsToken); got != cfTestToken {
		t.Errorf("token after a blank save = %q, want the saved token", got)
	}
	if got := env.setting(settingCFAnalyticsAccount); got != "" {
		t.Errorf("account after clearing = %q", got)
	}
	// 欄の無い古い画面から送られても、保存済みの値を残す。
	expectRedirect(t, adm.postForm("/admin/settings/general", generalSettingsForm()), "/admin/settings/general?flash=settings_saved")
	if got := env.setting(settingCFAnalyticsToken); got != cfTestToken {
		t.Errorf("token after a save without the fields = %q", got)
	}

	// 入力の誤り: 何も保存せず、入力したアカウント ID を残して表示し直す（トークンは表示し直さない）。
	form := generalFormWithCloudflare("new-token-0123456789", "not-an-account-id")
	form.Set("site_name", "保存されない名前")
	res := adm.postForm("/admin/settings/general", form)
	expectStatus(t, res, http.StatusUnprocessableEntity)
	expectContains(t, res.Body, "アカウント ID は 32 文字の英数字（0〜9・a〜f）で入力してください。", `value="not-an-account-id"`)
	expectNotContains(t, res.Body, "new-token-0123456789")
	if env.setting("site_name") == "保存されない名前" || env.setting(settingCFAnalyticsToken) != cfTestToken {
		t.Error("an invalid form must not save anything")
	}
	res = adm.postForm("/admin/settings/general", generalFormWithCloudflare("token with spaces", ""))
	expectStatus(t, res, http.StatusUnprocessableEntity)
	expectContains(t, res.Body, "API トークンの長さまたは文字を確かめてください")
	expectNotContains(t, res.Body, "token with spaces")

	// 接続を解除すると、トークンを消す。
	form = generalFormWithCloudflare("", "")
	form.Set(formCFAnalyticsDisconnect, "1")
	expectRedirect(t, adm.postForm("/admin/settings/general", form), "/admin/settings/general?flash=settings_saved")
	if got := env.server.getSetting(settingCFAnalyticsToken, "none"); got != "none" {
		t.Errorf("token after disconnect = %q", got)
	}
	body = adm.get("/admin/settings/general").Body
	expectContains(t, body, "未接続です。API トークンを入れて「保存して接続テスト」を押してください。")
	expectNotContains(t, body, `name="cf_analytics_disconnect"`, "保存済み（変えるときだけ入力）")

	// 管理者だけが保存でき、CSRF トークンが要る。
	writer := env.loggedIn(studentA)
	expectStatus(t, writer.postForm("/admin/settings/general", generalFormWithCloudflare("writer-token-0123456789", "")), http.StatusForbidden)
	noCSRF := generalFormWithCloudflare("forged-token-0123456789", "")
	noCSRF.Set(CSRFFormField, "wrong")
	expectStatus(t, adm.postRaw("/admin/settings/general", noCSRF), http.StatusForbidden)
	if got := env.server.getSetting(settingCFAnalyticsToken, ""); got != "" {
		t.Errorf("token saved without permission: %q", got)
	}
	expectNoToken(t, "the logs", logs.String())

	// 英語の画面。
	adm.useEnglish()
	en := adm.get("/admin/settings/general").Body
	expectContains(t, en, "Show Cloudflare Web Analytics numbers in SORUS (optional)", "Save and test connection", "API token", "Account ID")
}

// 基本設定の「アクセス解析」の並び（計測タグ → Cloudflare → 詳細な URL）。計測タグが Cloudflare のものでなくても、
// 計測タグを貼るようには求めない（未接続の案内）。
// Enter キーで送ったときに「保存して接続テスト」が既定のボタンにならないよう、先頭に「設定を保存する」を置く。
func TestCloudflareAnalyticsSettingsSection(t *testing.T) {
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	if err := upsertSetting(env.db, "analytics_tag", gaTestTag); err != nil {
		t.Fatal(err)
	}
	body := adm.get("/admin/settings/general").Body
	sec := body[indexOf(t, body, `<fieldset id="analytics"`):]
	sec = sec[:indexOf(t, sec, "</fieldset>")]
	iTag, iCF, iURL := strings.Index(sec, `name="analytics_tag"`), strings.Index(sec, `id="cf-analytics"`), strings.Index(sec, `name="analytics_dashboard_url"`)
	if iTag < 0 || iCF < 0 || iURL < 0 || !(iTag < iCF && iCF < iURL) {
		t.Errorf("order: tag=%d cloudflare=%d url=%d", iTag, iCF, iURL)
	}
	expectContains(t, sec, "未接続です。API トークンを入れて「保存して接続テスト」を押してください。")
	expectNotContains(t, sec, `name="cf_analytics_disconnect"`, "placeholder=\"0", "計測タグ」に Cloudflare")

	form := body[indexOf(t, body, `<form method="post" action="/admin/settings/general"`):]
	firstSubmit := form[indexOf(t, form, `type="submit"`)-len(`<button `):]
	if !strings.HasPrefix(firstSubmit, `<button type="submit" class="sr-only" tabindex="-1" aria-hidden="true">設定を保存する</button>`) {
		t.Errorf("the first submit button must be the hidden save button: %.120s", firstSubmit)
	}
	if strings.Contains(firstSubmit[:120], "cf_analytics") {
		t.Error("the default button must not run the connection test")
	}
}

// どのサイトの数字かは「公開サイトURL」のホスト名で決める。計測タグが Cloudflare のものでなくても（無くても）接続済みに
// なり、公開サイトの URL が空・この PC なら、その欄に入れるよう案内する（Cloudflare の数字は出さない）。
func TestCloudflareAnalyticsNeedsSiteURL(t *testing.T) {
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	configureCloudflareAnalytics(t, env)
	if err := upsertSetting(env.db, "analytics_tag", ""); err != nil {
		t.Fatal(err)
	}
	status := func() string {
		t.Helper()
		body := adm.get("/admin/settings/general").Body
		sec := body[indexOf(t, body, `<p id="cf-analytics-status"`):]
		return sec[:indexOf(t, sec, "</p>")]
	}
	expectContains(t, status(), "接続済みです。")
	if c, ok := env.server.cloudflareAnalyticsCandidate(); !ok || env.server.cloudflareAnalyticsConfig().Host != cfTestHost {
		t.Fatalf("with a site URL and no tag, Cloudflare must be a candidate: %+v %v", c, ok)
	}
	for _, siteURL := range []string{"", "http://localhost:8080", "http://127.0.0.1:8080/"} {
		if err := upsertSetting(env.db, "base_url", siteURL); err != nil {
			t.Fatal(err)
		}
		expectContains(t, status(), "この画面の上の「公開サイトURL」に、公開サイトの URL（例: https://media.example.jp）を入れてください。")
		if _, ok := env.server.cloudflareAnalyticsCandidate(); ok {
			t.Errorf("site URL %q: Cloudflare must not be a candidate", siteURL)
		}
	}
	adm.useEnglish()
	expectContains(t, status(), "Enter your public site&#39;s URL (e.g. https://media.example.jp) in &#34;Public site URL&#34; at the top of this page.")
}

// アカウント ID が空なら、公開先（Cloudflare Pages・Workers）のアカウント ID を使う。詳しい画面はそのアカウントの
// Web Analytics（基本設定の URL があればそちら）。
func TestCloudflareAnalyticsAccountFromPublish(t *testing.T) {
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	configureCloudflareAnalytics(t, env)
	if err := upsertSetting(env.db, settingCFAnalyticsAccount, ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := env.server.cloudflareAnalyticsCandidate(); ok {
		t.Fatal("without an account ID, Cloudflare must not be a candidate")
	}
	expectContains(t, adm.get("/admin/settings/general").Body, "アカウント ID を入れてください。")

	const pagesAccount = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cfg := env.server.loadPublishConfig()
	cfg.Kind = publishKindCloudflare
	cfg.Cloudflare = publishCloudflareConfig{AccountID: strings.ToUpper(pagesAccount), Project: "media", APIToken: "pages-token-0123456789"}
	if err := env.server.savePublishConfig(cfg); err != nil {
		t.Fatal(err)
	}
	c, ok := env.server.cloudflareAnalyticsCandidate()
	if !ok || c.DetailURL != "https://dash.cloudflare.com/"+pagesAccount+"/web-analytics" || c.SourceLabel != analyticsLabelCloudflare ||
		c.Name != analytics.SourceCloudflare {
		t.Fatalf("candidate = %+v (%v)", c, ok)
	}
	if got := env.server.cloudflareAnalyticsConfig(); got.AccountID != pagesAccount || got.Host != cfTestHost {
		t.Errorf("config = account %q host %q", got.AccountID, got.Host)
	}
	body := adm.get("/admin/settings/general").Body
	expectContains(t, body, `name="cf_analytics_account_id" type="text" value="" placeholder="`+pagesAccount+`"`,
		"空欄なら、公開先（Cloudflare）に設定したアカウント ID を使います。", "接続済みです。")
	expectNoToken(t, "the settings page", body)
	if strings.Contains(body, "pages-token-0123456789") {
		t.Error("the publish token must not be shown")
	}

	// Workers の公開先も同じ。入力したアカウント ID があればそちらを使う。
	const workersAccount = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	cfg.Kind = publishKindCloudflareWorkers
	cfg.CloudflareWorkers = publishCloudflareWorkersConfig{AccountID: workersAccount, Script: "media"}
	if err := env.server.savePublishConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if got := env.server.cloudflareAnalyticsConfig().AccountID; got != workersAccount {
		t.Errorf("workers account = %q", got)
	}
	if err := upsertSetting(env.db, settingCFAnalyticsAccount, cfTestAccount); err != nil {
		t.Fatal(err)
	}
	if got := env.server.cloudflareAnalyticsConfig().AccountID; got != cfTestAccount {
		t.Errorf("explicit account = %q", got)
	}
	// 公開先が Cloudflare でなければ使わない。
	if err := upsertSetting(env.db, settingCFAnalyticsAccount, ""); err != nil {
		t.Fatal(err)
	}
	cfg.Kind = publishKindFolder
	if err := env.server.savePublishConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if got := env.server.cloudflarePublishAccountID(); got != "" {
		t.Errorf("account from a folder destination = %q", got)
	}
	// 基本設定の詳しい画面の URL があれば、それを開く。
	if err := upsertSetting(env.db, settingCFAnalyticsAccount, cfTestAccount); err != nil {
		t.Fatal(err)
	}
	if err := upsertSetting(env.db, "analytics_dashboard_url", "https://dash.cloudflare.com/x/custom"); err != nil {
		t.Fatal(err)
	}
	if c, _ := env.server.cloudflareAnalyticsCandidate(); c.DetailURL != "https://dash.cloudflare.com/x/custom" {
		t.Errorf("detail URL = %q", c.DetailURL)
	}
}

// 「保存して接続テスト」は、フォームを保存してから、保存した設定で Cloudflare に問い合わせ、結果をトーストと
// Cloudflare の欄に出す。トークンの問題・データが無い・接続できない・足りない設定を区別する。
func TestCloudflareAnalyticsConnectionTest(t *testing.T) {
	env := newTestEnv(t)
	logs := captureLogs(env)
	f := useFakeCloudflareAnalytics(t)
	adm := env.loggedIn(admin)
	test := func(form url.Values) string {
		t.Helper()
		form.Set(formCFAnalyticsTest, "1")
		res := adm.postForm("/admin/settings/general", form)
		expectStatus(t, res, http.StatusOK)
		expectNoToken(t, "the connection test page", res.Body)
		return res.Body
	}

	body := test(generalFormWithCloudflare(cfTestToken, cfTestAccount))
	if env.setting(settingCFAnalyticsToken) != cfTestToken || env.setting("site_name") != "設定テストメディア" {
		t.Fatal("the connection test must save the form first")
	}
	expectContains(t, body, `<p id="cf-analytics-test" role="status" class="notice notice-success mt-2">Cloudflare Web Analytics に接続できました。直近30日の閲覧数は 300 です。</p>`)
	// トースト（layout.html の data-flash）でも知らせる。失敗はエラーの色にする。
	expectContains(t, body, `data-flash="Cloudflare Web Analytics に接続できました。直近30日の閲覧数は 300 です。"`, `data-flash-error="false"`)
	expectNotContains(t, body, `id="cf-analytics-status"`)
	auth, host, account := f.lastRequest(t)
	if auth != "Bearer "+cfTestToken || host != cfTestHost || account != cfTestAccount {
		t.Errorf("request: auth=%q host=%q account=%q", auth, host, account)
	}
	// ホスト名は公開サイトの URL から、小文字・ポートなしで取る（www は除かない）。
	upper := generalFormWithCloudflare("", cfTestAccount)
	upper.Set("base_url", "https://WWW.Example.JP:8443/blog/")
	expectContains(t, test(upper), "notice-success")
	if _, host, _ := f.lastRequest(t); host != "www.example.jp" {
		t.Errorf("host from an upper-case URL with a port = %q, want www.example.jp", host)
	}
	// 保存のたびに覚えた数字を捨てるため、続けて押しても毎回問い合わせる。
	before := f.calls.Load()
	test(generalFormWithCloudflare("", cfTestAccount))
	if f.calls.Load() != before+1 {
		t.Errorf("the second test did not reach Cloudflare (calls %d -> %d)", before, f.calls.Load())
	}

	// 接続できても1回も読まれていなければ、接続テストだけが、読んだホスト名を示して Cloudflare の画面を確かめるよう伝える。
	f.respond(http.StatusOK, cfNoDataResponse)
	body = test(generalFormWithCloudflare("", cfTestAccount))
	expectContains(t, body, `class="notice notice-warn mt-2">接続できましたが、直近30日に media.example.jp で読まれた記録がありません（画面には 0 と表示します）。Cloudflare の Web Analytics の画面に、このドメインの数字が出ているかを確かめてください。</p>`,
		`data-flash-error="true"`)
	// 項目名が違う（未確認の requestHost が通らない）などで Cloudflare が受け付けなければ、0 ではなく失敗として理由を短く出す。
	f.respond(http.StatusOK, `{"data":null,"errors":[{"message":"unknown field \"requestHost\""}]}`)
	body = test(generalFormWithCloudflare("", cfTestAccount))
	expectContains(t, body, "Cloudflare に接続できましたが、問い合わせを受け付けませんでした（理由: unknown field &#34;requestHost&#34;）。", `data-flash-error="true"`)
	expectNotContains(t, body, "閲覧数は 0", "記録がありません")
	f.respond(http.StatusUnauthorized, `{"errors":[{"message":"Unauthorized"}]}`)
	expectContains(t, test(generalFormWithCloudflare("", cfTestAccount)), "接続できませんでした。API トークンかアカウント ID が正しくないか、トークンに「アカウント分析の読み取り」の許可がありません。",
		`data-flash-error="true"`)
	f.respond(http.StatusBadGateway, `{"errors":[{"message":"upstream failure"},{"message":"`+strings.Repeat("x", 190)+cfTestToken+`"}]}`)
	expectContains(t, test(generalFormWithCloudflare("", cfTestAccount)), "Cloudflare に接続できませんでした。インターネットにつながっているかを確かめて")
	f.respond(http.StatusOK, `{"data":null,"errors":[{"message":"error for Bearer `+cfTestToken+`"}]}`)
	expectContains(t, test(generalFormWithCloudflare("", cfTestAccount)), "（理由: error for Bearer [redacted]）")
	f.srv.Close()
	expectContains(t, test(generalFormWithCloudflare("", cfTestAccount)), "Cloudflare に接続できませんでした。")

	// 足りない設定は問い合わせる前に伝える。
	calls := f.calls.Load()
	noSiteURL := generalFormWithCloudflare("", cfTestAccount)
	noSiteURL.Set("base_url", "")
	expectContains(t, test(noSiteURL), "この画面の上の「公開サイトURL」に、公開サイトの URL（例: https://media.example.jp）を入れてください。")
	if _, ok := env.server.cloudflareAnalyticsCandidate(); ok {
		t.Error("without the public site URL, Cloudflare must not be a candidate")
	}
	localSite := generalFormWithCloudflare("", cfTestAccount)
	localSite.Set("base_url", "http://localhost:8080")
	expectContains(t, test(localSite), "この画面の上の「公開サイトURL」に")
	noAccount := generalFormWithCloudflare("", "")
	expectContains(t, test(noAccount), "アカウント ID を入れてください。")
	disconnect := generalFormWithCloudflare("", cfTestAccount)
	disconnect.Set(formCFAnalyticsDisconnect, "1")
	expectRedirect(t, adm.postForm("/admin/settings/general", disconnect), "/admin/settings/general?flash=settings_saved")
	expectContains(t, test(generalFormWithCloudflare("", cfTestAccount)), "API トークンを入れてください。")
	if f.calls.Load() != calls {
		t.Error("missing settings must not reach Cloudflare")
	}
	expectNoToken(t, "the logs", logs.String())
	if !strings.Contains(logs.String(), "cloudflare analytics connection test") {
		t.Error("connection test failures should be logged (without the token)")
	}

	// 英語の画面。
	adm.useEnglish()
	expectContains(t, test(generalFormWithCloudflare("", cfTestAccount)), "Enter an API token.")
}

// Cloudflare につないでいれば、ダッシュボード・記事一覧・編集画面がその数字と出どころの1行を出す。パスは公開中の
// 記事と照合する。数字は 10 分覚え、基本設定を保存したら読み直す。トークンは画面・ログに出さない。
func TestDashboardShowsCloudflareNumbers(t *testing.T) {
	env := newPublicEnv(t)
	logs := captureLogs(env)
	f := useFakeCloudflareAnalytics(t)
	keion, library := env.articleIDBySlug("keion-live"), env.articleIDBySlug("library-room")
	seedViews(t, env, keion, 0, 5555, 1) // 内蔵の集計は出さない
	configureCloudflareAnalytics(t, env)

	c := env.loggedIn(admin)
	body := c.get("/admin").Body
	expectContains(t, body, `<p id="analytics-source" class="mt-0.5 text-xs text-neutral-500">Cloudflare Web Analytics の数字です</p>`,
		`id="analytics-external-link" href="https://dash.cloudflare.com/`+cfTestAccount+`/web-analytics"`, "前の30日より &#43;50%", "昨日 3")
	expectNotContains(t, body, "5,555", `id="analytics-notice"`, `id="analytics-unmeasurable"`)
	tile := body[indexOf(t, body, `id="stat-today-views"`):]
	expectContains(t, tile[:strings.Index(tile, "</div>")], ">11<")
	pop := body[indexOf(t, body, `id="popular-articles"`):]
	pop = pop[:strings.Index(pop, "</section>")]
	expectContains(t, pop, "軽音楽部の新歓ライブ", "100</span> PV", "/tags/news", "トップページ")
	refs := body[indexOf(t, body, `id="referrers"`):]
	refs = refs[:strings.Index(refs, "</section>")]
	expectContains(t, refs, "news.google.com", "直接（ブックマーク・URL の入力など）", ">25<")
	expectNotContains(t, refs, "media.example.ac.jp")
	expectNoToken(t, "the dashboard", body)

	list := c.get("/admin/articles?status=published").Body
	row := list[indexOf(t, list, `data-article-id="`+keion+`"`):]
	expectContains(t, row[:strings.Index(row, "</tr>")], `tabular-nums text-neutral-600">777</td>`)
	row = list[indexOf(t, list, `data-article-id="`+library+`"`):]
	expectContains(t, row[:strings.Index(row, "</tr>")], `tabular-nums text-neutral-600">3</td>`)
	expectContains(t, list, "閲覧数（30日）: Cloudflare Web Analytics の数字です")
	edit := c.get("/admin/articles/" + keion + "/edit").Body
	expectContains(t, edit, "直近30日で 777 回読まれています", "Cloudflare Web Analytics の数字です")

	// 覚えた数字を使い、同じ問い合わせを Cloudflare に送らない（ダッシュボード 1 回・記事ごと 1 回）。
	if n := f.calls.Load(); n != 2 {
		t.Errorf("Cloudflare calls = %d, want 2 (report and pages, then cached)", n)
	}
	c.get("/admin")
	c.get("/admin/articles?status=published")
	if n := f.calls.Load(); n != 2 {
		t.Errorf("Cloudflare calls after reloading = %d, want 2 (cached)", n)
	}
	// 基本設定を保存したら読み直す。
	form := generalSettingsForm()
	form.Set("analytics_tag", gaTestTag)
	form.Set("base_url", testBaseURL)
	expectRedirect(t, c.postForm("/admin/settings/general", form), "/admin/settings/general?flash=settings_saved")
	c.get("/admin")
	if n := f.calls.Load(); n != 3 {
		t.Errorf("Cloudflare calls after saving settings = %d, want 3", n)
	}
	expectNoToken(t, "the logs", logs.String())

	c.useEnglish()
	expectContains(t, c.get("/admin").Body, "From Cloudflare Web Analytics")
}

// Cloudflare から取得できなかったことは 2 分覚え、そのあいだはダッシュボード・記事一覧・編集画面を開いても Cloudflare に
// 問い合わせない（接続できない・トークンが無効なときに、画面を開くたびに待たせない）。2 分過ぎたら問い直す。基本設定の
// 保存と接続テストは覚えた失敗を捨て、必ず問い合わせる。
func TestCloudflareFailureIsRememberedBriefly(t *testing.T) {
	var now atomic.Int64
	now.Store(time.Date(2026, 11, 29, 12, 0, 0, 0, jst).UnixNano())
	prev := clockNow
	clockNow = func() time.Time { return time.Unix(0, now.Load()) }
	t.Cleanup(func() { clockNow = prev })
	advance := func(d time.Duration) { now.Add(int64(d)) }

	env := newPublicEnv(t)
	f := useFakeCloudflareAnalytics(t)
	keion := env.articleIDBySlug("keion-live")
	configureCloudflareAnalytics(t, env)
	c := env.loggedIn(admin)
	const notice = `id="analytics-notice" role="status" class="notice notice-warn mb-4">Cloudflare Web Analytics に接続できず`
	const fromCF = "Cloudflare Web Analytics の数字です"
	calls := func(want int32) {
		t.Helper()
		if n := f.calls.Load(); n != want {
			t.Fatalf("Cloudflare calls = %d, want %d", n, want)
		}
	}
	failing := func() { f.respond(http.StatusBadGateway, `upstream failure`) }

	failing()
	expectContains(t, c.get("/admin").Body, notice)
	calls(1)
	c.get("/admin/articles?status=published")
	calls(1)
	for _, path := range []string{"/admin", "/admin/articles?status=published", "/admin/articles/" + keion + "/edit"} {
		c.get(path)
	}
	calls(1)

	// 2 分のあいだは、Cloudflare が直っていても覚えた失敗を使う。
	f.healthy()
	advance(analytics.CloudflareFailureTTL - time.Second)
	expectContains(t, c.get("/admin").Body, notice)
	calls(1)
	// 2 分過ぎたら問い直す。
	advance(2 * time.Second)
	body := c.get("/admin").Body
	expectContains(t, body, fromCF)
	expectNotContains(t, body, `id="analytics-notice"`)
	calls(2)

	// 基本設定を保存したら、覚えた失敗を捨てて問い直す。
	failing()
	advance(analytics.CloudflareCacheTTL)
	expectContains(t, c.get("/admin").Body, notice)
	calls(3)
	f.healthy()
	expectRedirect(t, c.postForm("/admin/settings/general", generalFormWithCloudflare("", cfTestAccount)), "/admin/settings/general?flash=settings_saved")
	expectContains(t, c.get("/admin").Body, fromCF)
	calls(4)

	// 接続テストは、覚えた失敗があっても必ず Cloudflare に問い合わせ、覚えた失敗（記事ごとの閲覧数も）を捨てる。
	failing()
	advance(analytics.CloudflareCacheTTL)
	c.get("/admin")
	c.get("/admin/articles?status=published")
	calls(5)
	f.healthy()
	if res := env.server.testCloudflareAnalytics(context.Background(), "ja"); !res.OK {
		t.Fatalf("connection test after a remembered failure: %+v", res)
	}
	calls(6)
	list := c.get("/admin/articles?status=published").Body
	expectContains(t, list, "閲覧数（30日）: "+fromCF)
	calls(7)
	expectContains(t, c.get("/admin").Body, fromCF)
	calls(7) // 接続テストで読んだ数字を使う

	// 接続テストの失敗も 2 分覚える（直後に開いた画面を待たせない）。画面のボタンから押した接続テストも問い合わせ直す。
	failing()
	expectContains(t, func() string {
		form := generalFormWithCloudflare("", cfTestAccount)
		form.Set(formCFAnalyticsTest, "1")
		return c.postForm("/admin/settings/general", form).Body
	}(), "Cloudflare に接続できませんでした。")
	calls(8)
	expectContains(t, c.get("/admin").Body, notice)
	calls(8)
}

// Cloudflare から取得できなければ、内蔵の数字に戻し、理由を平易な1行で出す（トークン・Cloudflare の文言は出さない）。
func TestDashboardCloudflareFallback(t *testing.T) {
	env := newPublicEnv(t)
	logs := captureLogs(env)
	f := useFakeCloudflareAnalytics(t)
	keion := env.articleIDBySlug("keion-live")
	seedViews(t, env, keion, 0, 42, 40)
	configureCloudflareAnalytics(t, env)
	c := env.loggedIn(admin)

	for _, tc := range []struct {
		status int
		body   string
		want   string
	}{
		{http.StatusForbidden, `{"errors":[{"message":"Forbidden for Bearer ` + cfTestToken + `"}]}`, "Cloudflare Web Analytics から数字を取得できませんでした。API トークンかアカウント ID が正しくないか"},
		{http.StatusBadGateway, `upstream failure`, "Cloudflare Web Analytics に接続できず、数字を取得できませんでした。"},
	} {
		f.respond(tc.status, tc.body)
		cloudflareAnalyticsCache.Clear()
		body := c.get("/admin").Body
		expectContains(t, body, `<p id="analytics-notice" role="status" class="notice notice-warn mb-4">`+tc.want,
			`id="analytics-source" class="mt-0.5 text-xs text-neutral-500">この SORUS が数えた数字です</p>`)
		tile := body[indexOf(t, body, `id="stat-today-views"`):]
		expectContains(t, tile[:strings.Index(tile, "</div>")], ">42<")
		expectNotContains(t, body, "Cloudflare Web Analytics の数字です", "upstream failure", "Forbidden for")
		expectNoToken(t, "the dashboard", body)
		row := c.get("/admin/articles?status=published").Body
		row = row[indexOf(t, row, `data-article-id="`+keion+`"`):]
		expectContains(t, row[:strings.Index(row, "</tr>")], `tabular-nums text-neutral-600">42</td>`)
	}
	expectNoToken(t, "the logs", logs.String())
	if !strings.Contains(logs.String(), "server: analytics: cloudflare") {
		t.Error("the failure should be logged")
	}
	c.useEnglish()
	expectContains(t, c.get("/admin").Body, "Could not connect to Cloudflare Web Analytics to get the numbers.")
}

// 問い合わせが通って1回も読まれていない（データが無い）ときは、Cloudflare の 0 を出す（D1。内蔵の数字に戻さず、取得
// できなかったとも言わない）。データが無いことの理由の候補は、接続テストだけが伝える。
func TestDashboardCloudflareEmptyIsZero(t *testing.T) {
	env := newPublicEnv(t)
	f := useFakeCloudflareAnalytics(t)
	keion := env.articleIDBySlug("keion-live")
	seedViews(t, env, keion, 0, 42, 40) // 内蔵の集計は出さない
	configureCloudflareAnalytics(t, env)
	f.respond(http.StatusOK, cfNoDataResponse)
	c := env.loggedIn(admin)

	body := c.get("/admin").Body
	expectContains(t, body, `<p id="analytics-source" class="mt-0.5 text-xs text-neutral-500">Cloudflare Web Analytics の数字です</p>`)
	tile := body[indexOf(t, body, `id="stat-today-views"`):]
	expectContains(t, tile[:strings.Index(tile, "</div>")], ">0<")
	expectNotContains(t, body, `id="analytics-notice"`, `id="analytics-unmeasurable"`, ">42<",
		`id="analytics-source" class="mt-0.5 text-xs text-neutral-500">この SORUS が数えた数字です</p>`)
	list := c.get("/admin/articles?status=published").Body
	expectContains(t, list, "閲覧数（30日）: Cloudflare Web Analytics の数字です")
	row := list[indexOf(t, list, `data-article-id="`+keion+`"`):]
	expectContains(t, row[:strings.Index(row, "</tr>")], `tabular-nums text-neutral-600">0</td>`)
	expectContains(t, c.get("/admin/articles/"+keion+"/edit").Body, "直近30日で 0 回読まれています")

	// 接続テストは理由の候補を伝えるが、画面の数字は Cloudflare の 0 のまま（内蔵の数字に戻さない）。
	form := generalFormWithCloudflare("", cfTestAccount)
	form.Set(formCFAnalyticsTest, "1")
	expectContains(t, c.postForm("/admin/settings/general", form).Body, "接続できましたが、直近30日に media.example.jp で読まれた記録がありません")
	body = c.get("/admin").Body
	expectContains(t, body, "Cloudflare Web Analytics の数字です")
	expectNotContains(t, body, `id="analytics-notice"`)

	c.useEnglish()
	form.Set(formCFAnalyticsTest, "1")
	expectContains(t, c.postForm("/admin/settings/general", form).Body, "Connected, but no views on media.example.jp were recorded in the last 30 days (the screens show 0).")
}

// 記事ごとの閲覧数は、1000 件を超えるパスも続きを読んですべて数える（上位 1000 件より後の記事も 0 にならない）。
func TestCloudflareArticleViewsBeyondFirstPage(t *testing.T) {
	env := newPublicEnv(t)
	f := useFakeCloudflareAnalytics(t)
	keion, library := env.articleIDBySlug("keion-live"), env.articleIDBySlug("library-room")
	configureCloudflareAnalytics(t, env)
	// パスの順で記事より前に 1500 件のパスがあり、記事のパスは2回目の問い合わせで返る。
	paths := make([]string, 0, 1504)
	for i := range 1500 {
		paths = append(paths, fmt.Sprintf("/articles/filler-%04d", i))
	}
	f.respondPages(func(after string) string {
		start := 0
		for start < len(paths) && after != "" && paths[start] <= after {
			start++
		}
		end := min(start+1000, len(paths))
		page := cfPathsPage(paths[start:end], 1)
		if end == len(paths) {
			// 最後の回: 記事のパス（パスの順で filler より後）を足す。
			page = strings.Replace(page, `]}]}}}`, `,{"count":700,"dimensions":{"requestPath":"/articles/keion-live"}},`+
				`{"count":77,"dimensions":{"requestPath":"/articles/keion-live/"}},{"count":3,"dimensions":{"requestPath":"/articles/library-room"}}]}]}}}`, 1)
		}
		return page
	})
	c := env.loggedIn(admin)
	list := c.get("/admin/articles?status=published").Body
	expectContains(t, list, "閲覧数（30日）: Cloudflare Web Analytics の数字です")
	row := list[indexOf(t, list, `data-article-id="`+keion+`"`):]
	expectContains(t, row[:strings.Index(row, "</tr>")], `tabular-nums text-neutral-600">777</td>`)
	row = list[indexOf(t, list, `data-article-id="`+library+`"`):]
	expectContains(t, row[:strings.Index(row, "</tr>")], `tabular-nums text-neutral-600">3</td>`)
	expectContains(t, c.get("/admin/articles/"+keion+"/edit").Body, "直近30日で 777 回読まれています")
	f.mu.Lock()
	afters := append([]string(nil), f.afters...)
	f.mu.Unlock()
	if len(afters) != 2 || afters[0] != "" || afters[1] != paths[999] {
		t.Errorf("pages requests: afters = %q, want the first page and then after %q", afters, paths[999])
	}
}

// パスが多すぎて読みきれなかった（続きを上限まで読んでもまだある）ときは、Cloudflare の記事ごとの数字を使わない。
// 読めなかった記事を 0 と誤って出さず、サーバー版はこの sorus が数えた数字に戻し、PC に入れた sorus は列を出さない。
func TestCloudflareIncompleteArticleViews(t *testing.T) {
	endless := func(after string) string {
		n := 0
		if after != "" {
			if _, err := fmt.Sscanf(after, "/a/%06d", &n); err != nil {
				return `{"errors":[{"message":"bad after"}]}`
			}
			n++
		}
		paths := make([]string, 1000)
		for i := range paths {
			paths[i] = fmt.Sprintf("/a/%06d", n+i)
		}
		return cfPathsPage(paths, 1)
	}

	t.Run("server", func(t *testing.T) {
		env := newPublicEnv(t)
		f := useFakeCloudflareAnalytics(t)
		keion := env.articleIDBySlug("keion-live")
		seedViews(t, env, keion, 0, 42, 40)
		configureCloudflareAnalytics(t, env)
		f.respondPages(endless)
		c := env.loggedIn(admin)
		list := c.get("/admin/articles?status=published").Body
		row := list[indexOf(t, list, `data-article-id="`+keion+`"`):]
		expectContains(t, row[:strings.Index(row, "</tr>")], `tabular-nums text-neutral-600">42</td>`)
		expectContains(t, list, "閲覧数（30日）: この SORUS が数えた数字です")
		expectNotContains(t, list, "閲覧数（30日）: Cloudflare Web Analytics の数字です")
		expectContains(t, c.get("/admin/articles/"+keion+"/edit").Body, "直近30日で 42 回読まれています")
		if n := f.calls.Load(); n != 10 {
			t.Errorf("Cloudflare calls = %d, want 10 (the page limit, then remembered)", n)
		}
		// ダッシュボード（合計・よく読まれているページ）は Cloudflare の数字のまま出す。
		expectContains(t, c.get("/admin").Body, "Cloudflare Web Analytics の数字です")
	})

	t.Run("desktop", func(t *testing.T) {
		env := newDesktopEnvLogging(t, &lockedBuffer{})
		f := useFakeCloudflareAnalytics(t)
		c := env.completeSetup()
		configureCloudflareAnalytics(t, env)
		// 読みきれれば、PC に入れた sorus でも Cloudflare の記事ごとの数字の列を出す。
		expectContains(t, c.get("/admin/articles").Body, "閲覧数（30日）: Cloudflare Web Analytics の数字です")
		cloudflareAnalyticsCache.Clear()
		f.respondPages(endless)
		list := c.get("/admin/articles").Body
		expectNotContains(t, list, `id="article-views-source"`, "article-views whitespace-nowrap")
	})
}

// デスクトップ版（内蔵の集計で数えられない）で外部の出どころが失敗したら、測れない案内に、取得できなかった理由を添える
// （接続が切れたことに気づけるように）。外部の出どころがつながっていなければ理由は出さない。
func TestDesktopExternalFailureKeepsNotice(t *testing.T) {
	ctx := context.Background()
	t.Run("selection", func(t *testing.T) {
		env := newPublicEnv(t)
		env.server.cfg.Desktop = true
		t.Cleanup(func() { env.server.cfg.Desktop = false })
		view := func() analyticsView {
			t.Helper()
			v, err := env.server.analyticsView(ctx, analyticsDays)
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		useAnalyticsCandidates(t, analyticsCandidate{Name: "test", Provider: fakeAnalytics{err: errors.New("dial tcp: timeout")}})
		if v := view(); v.State != analyticsUnmeasurable || v.Notice != analyticsNoticeExternalErrorUnmeasurable {
			t.Errorf("generic failure = %+v", v)
		}
		useAnalyticsCandidates(t, analyticsCandidate{Name: "test", Provider: fakeAnalytics{err: noticeError{"analytics_test_notice"}}})
		if v := view(); v.State != analyticsUnmeasurable || v.Notice != "analytics_test_notice" {
			t.Errorf("failure with a notice key = %+v", v)
		}
		if _, v, err := env.server.articleViews(ctx, analyticsDays); err != nil || v.Measurable() || v.Notice != "analytics_test_notice" {
			t.Errorf("article views = %+v (%v)", v, err)
		}
		useAnalyticsCandidates(t)
		if v := view(); v.State != analyticsUnmeasurable || v.Notice != "" {
			t.Errorf("no external source = %+v", v)
		}
	})

	t.Run("dashboard", func(t *testing.T) {
		logs := &lockedBuffer{}
		env := newDesktopEnvLogging(t, logs)
		f := useFakeCloudflareAnalytics(t)
		f.respond(http.StatusInternalServerError, `{}`)
		c := env.completeSetup()
		configureCloudflareAnalytics(t, env)
		body := c.get("/admin").Body
		expectContains(t, body, `<p id="analytics-notice" role="status" class="notice notice-warn mb-4">Cloudflare Web Analytics に接続できず、数字を取得できませんでした。`,
			`id="analytics-unmeasurable"`, "この PC の SORUS では、読まれた数を数えられません")
		expectNotContains(t, body, `id="stat-today-views"`, `id="analytics-source"`, "この SORUS が数えた数字を表示しています")
		expectNoToken(t, "the dashboard", body)

		// Cloudflare から取得できれば、デスクトップ版でも数字を出す。
		f.respond(http.StatusOK, cfReportResponse())
		cloudflareAnalyticsCache.Clear()
		body = c.get("/admin").Body
		expectContains(t, body, `id="stat-today-views"`, "Cloudflare Web Analytics の数字です")
		expectNotContains(t, body, `id="analytics-unmeasurable"`, `id="analytics-notice"`)
		expectNoToken(t, "the logs", logs.String())
	})
}

// Cloudflare の誤りの種類は、画面の1行の i18n キーになる。
func TestCloudflareNoticeKeys(t *testing.T) {
	for kind, want := range map[analytics.CloudflareErrorKind]string{
		analytics.CloudflareAuth:        "analytics_notice_cf_auth",
		analytics.CloudflareUnavailable: "analytics_notice_cf_failed",
	} {
		err := error(cloudflareNoticeError{&analytics.CloudflareError{Kind: kind}})
		var ne analyticsNoticeError
		if !errors.As(err, &ne) || ne.NoticeKey() != want {
			t.Errorf("kind %d: notice key = %v, want %q", kind, ne, want)
		}
	}
	if got := (cloudflareNoticeError{errors.New("plain")}).NoticeKey(); got != "analytics_notice_cf_failed" {
		t.Errorf("plain error key = %q", got)
	}
}
