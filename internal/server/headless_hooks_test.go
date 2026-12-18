package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// hookReceiver は「公開したら知らせる URL」の受け手（https のサーバー）。名前 example.com（httptest の証明書の名前）で
// 開き、届いた知らせを数える。statuses に入れた応答のステータスを前から順に返し、無くなったら 204 を返す。
type hookReceiver struct {
	srv      *httptest.Server
	mu       sync.Mutex
	bodies   [][]byte
	headers  []http.Header
	statuses []int
	// redirects は /hooks/build 以外（転送の先）に届いた数。
	redirects int
}

func newHookReceiver(t *testing.T) *hookReceiver {
	t.Helper()
	h := &hookReceiver{}
	h.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		defer h.mu.Unlock()
		if r.URL.Path != "/hooks/build" {
			h.redirects++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		h.bodies = append(h.bodies, body)
		h.headers = append(h.headers, r.Header.Clone())
		status := http.StatusNoContent
		if len(h.statuses) > 0 {
			status, h.statuses = h.statuses[0], h.statuses[1:]
		}
		if status == http.StatusFound {
			w.Header().Set("Location", "https://example.com:"+h.port()+"/elsewhere")
		}
		w.WriteHeader(status)
	}))
	onCleanup(t, h.srv.Close)
	return h
}

func (h *hookReceiver) port() string {
	_, port, _ := net.SplitHostPort(h.srv.Listener.Addr().String())
	return port
}

// url は知らせる URL（https://example.com:<port>/hooks/build）。
func (h *hookReceiver) url() string { return "https://example.com:" + h.port() + "/hooks/build" }

// config は h へ届く接続。example.com をこのサーバー（127.0.0.1）に解決し、試験のためにこの PC のアドレスへの接続を
// 許し、httptest の証明書を信じる。送り直す前の待ち時間は短くする。
func (h *hookReceiver) config() deployHookConfig {
	return deployHookConfig{
		dialer: publicDialer{
			lookup: func(_ context.Context, host string) ([]net.IPAddr, error) {
				if host == "example.com" {
					return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
				}
				return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
			},
			allow: func(net.IP) bool { return true },
		},
		tls:       h.srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone(),
		retryWait: time.Millisecond,
	}
}

func (h *hookReceiver) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.bodies)
}

func (h *hookReceiver) respond(statuses ...int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.statuses = append(h.statuses, statuses...)
}

func (h *hookReceiver) last(t *testing.T) (map[string]any, http.Header) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.bodies) == 0 {
		t.Fatal("no notification was received")
	}
	var body map[string]any
	if err := json.Unmarshal(h.bodies[len(h.bodies)-1], &body); err != nil {
		t.Fatalf("notification body: %v\n%s", err, h.bodies[len(h.bodies)-1])
	}
	return body, h.headers[len(h.headers)-1]
}

// 「公開したら知らせる URL」は https で、ID・パスワード・フラグメントの無い URL だけ。この PC・社内を指す名前とアドレスは、
// 保存の時点で断る。
func TestHeadlessDeployHookURLValidation(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]error{
		"https://api.vercel.com/v1/integrations/deploy/abc":                      nil,
		" https://hooks.example.com/build?token=1 ":                              nil,
		"http://hooks.example.com/build":                                         errDeployHookHTTPS,
		"ftp://hooks.example.com/build":                                          errDeployHookHTTPS,
		"https://localhost/build":                                                errDeployHookPrivate,
		"https://app.localhost/build":                                            errDeployHookPrivate,
		"https://127.0.0.1/build":                                                errDeployHookPrivate,
		"https://10.1.2.3/build":                                                 errDeployHookPrivate,
		"https://192.168.0.10/build":                                             errDeployHookPrivate,
		"https://169.254.169.254/latest/meta-data":                               errDeployHookPrivate,
		"https://[::1]/build":                                                    errDeployHookPrivate,
		"https://user:pass@hooks.example.com/build":                              errHeadlessURL,
		"https://hooks.example.com/build#frag":                                   errHeadlessURL,
		"https:///build":                                                         errHeadlessURL,
		"https://hooks.example.com/" + strings.Repeat("a", maxHeadlessURLLength): errHeadlessURL,
	} {
		got, err := normalizeDeployHookURL(raw)
		if !errors.Is(err, want) || (want == nil && got != strings.TrimSpace(raw)) {
			t.Errorf("normalizeDeployHookURL(%q) = %q, %v; want error %v", raw, got, err, want)
		}
	}
}

// 送るときは、名前を解決したアドレスがインターネットに公開されているときだけ接続し（この PC・社内には送らない）、転送は
// 追わない。届いた知らせは小さな JSON で、記事の内容・秘密を含まない。つながらない・一時的な失敗は送り直す。
func TestHeadlessDeployHookSendSSRFRedirectAndRetry(t *testing.T) {
	t.Parallel()
	h := newHookReceiver(t)
	ctx := context.Background()

	t.Run("delivers a small JSON body", func(t *testing.T) {
		res := h.config().send(ctx, h.url(), deployHookEventUpdated, deployHookAttempts)
		if !res.OK || res.Status != http.StatusNoContent {
			t.Fatalf("send = %+v", res)
		}
		body, header := h.last(t)
		if keys := slices.Sorted(maps.Keys(body)); !slices.Equal(keys, []string{"event", "sent_at", "source"}) {
			t.Errorf("body keys = %v, want only event, sent_at and source", keys)
		}
		if body["source"] != "sorus" || body["event"] != deployHookEventUpdated {
			t.Errorf("body = %v", body)
		}
		if _, err := time.Parse(time.RFC3339, body["sent_at"].(string)); err != nil {
			t.Errorf("sent_at = %v: %v", body["sent_at"], err)
		}
		if ct := header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q", ct)
		}
	})

	t.Run("names resolving to this computer or a private network are refused", func(t *testing.T) {
		before := h.count()
		local := h.config()
		local.dialer.allow = nil // 既定の確かめ方（publicIP）。example.com は 127.0.0.1 に解決される。
		if res := local.send(ctx, h.url(), deployHookEventUpdated, deployHookAttempts); res.OK || res.Reason != "headless_hook_reason_private" {
			t.Errorf("send to a loopback address = %+v, want refused as private", res)
		}
		private := h.config()
		private.dialer.allow = nil
		private.dialer.lookup = func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("10.0.0.5")}}, nil
		}
		if res := private.send(ctx, h.url(), deployHookEventUpdated, deployHookAttempts); res.OK || res.Reason != "headless_hook_reason_private" {
			t.Errorf("send to a private address = %+v, want refused as private", res)
		}
		for _, raw := range []string{"http://example.com:" + h.port() + "/hooks/build", "https://127.0.0.1:" + h.port() + "/hooks/build"} {
			if res := h.config().send(ctx, raw, deployHookEventUpdated, deployHookAttempts); res.OK {
				t.Errorf("send(%q) = %+v, want refused", raw, res)
			}
		}
		if got := h.count(); got != before {
			t.Errorf("received %d notifications from refused targets", got-before)
		}
	})

	t.Run("redirects are not followed", func(t *testing.T) {
		before := h.count()
		h.respond(http.StatusFound)
		res := h.config().send(ctx, h.url(), deployHookEventUpdated, deployHookAttempts)
		if res.OK || res.Reason != "headless_hook_reason_redirect" || res.Status != http.StatusFound {
			t.Errorf("send = %+v, want a redirect failure", res)
		}
		h.mu.Lock()
		redirects := h.redirects
		h.mu.Unlock()
		if redirects != 0 || h.count() != before+1 {
			t.Errorf("followed the redirect (%d) or retried (%d sends)", redirects, h.count()-before)
		}
		if msg := res.message("ja"); !strings.Contains(msg, "転送") || !strings.Contains(msg, "「公開したら知らせる URL」を確かめてください") {
			t.Errorf("message = %q, want the cause and the next step", msg)
		}
	})

	t.Run("temporary failures are retried a few times", func(t *testing.T) {
		before := h.count()
		h.respond(http.StatusServiceUnavailable, http.StatusTooManyRequests)
		if res := h.config().send(ctx, h.url(), deployHookEventUpdated, deployHookAttempts); !res.OK {
			t.Errorf("send = %+v, want delivered on the third try", res)
		}
		if got := h.count() - before; got != 3 {
			t.Errorf("sent %d times, want 3", got)
		}
		before = h.count()
		h.respond(http.StatusInternalServerError, http.StatusInternalServerError, http.StatusInternalServerError)
		res := h.config().send(ctx, h.url(), deployHookEventUpdated, deployHookAttempts)
		if res.OK || res.Status != http.StatusInternalServerError || h.count()-before != deployHookAttempts {
			t.Errorf("send = %+v after %d tries, want %d tries and a failure", res, h.count()-before, deployHookAttempts)
		}
		if msg := res.message("en"); !strings.Contains(msg, "HTTP 500") {
			t.Errorf("message = %q", msg)
		}
		before = h.count()
		h.respond(http.StatusBadRequest)
		if res := h.config().send(ctx, h.url(), deployHookEventUpdated, deployHookAttempts); res.OK || h.count()-before != 1 {
			t.Errorf("send = %+v after %d tries, want one try for a client error", res, h.count()-before)
		}
	})
}

// 「ほかのサイトやアプリで使う」の保存。知らせる URL は保存したあとは画面に出さず（保存済み）、空のまま保存すると残し、
// 「保存した URL を消す」で消す。誤りは何も保存せず、折りたたみを開いて誤りを出す（入れた URL は表示し直さない）。
func TestPublishHeadlessSettingsSaveAndSecret(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL}, nil)
	c := env.loggedIn(admin)
	s := env.server

	page := c.get("/admin/publish")
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page.Body, `<details id="headless" class="publish-manage">`, "ほかのサイトやアプリで使う", "記事データの URL",
		testBaseURL+"/api-data/site.json", "公開したら知らせる URL", "表示をすべて自分のサイトで行う", "読者が見るサイト",
		`data-external-saved="false"`)
	expectNotContainsAny(t, "publish page", page.Body, "Webhook", "CORS", "ヘッドレス", "確認に使うページ", `id="headless-hook-clear"`)

	hook := "https://hooks.example.com/build?token=SECRET-TOKEN"
	expectRedirect(t, c.postForm("/admin/publish/headless", url.Values{"deploy_hook_url": {hook}, "external_site_url": {""}}),
		"/admin/publish?flash=headless_saved")
	if got := s.getSetting(settingDeployHookURL, ""); got != hook {
		t.Fatalf("saved hook = %q", got)
	}
	// 保存したあとは折りたたみを開いて見せる。
	page = c.get("/admin/publish?flash=headless_saved")
	expectContains(t, page.Body, `<details id="headless" class="publish-manage" open>`, `placeholder="保存済み（変更するときだけ入力）"`, `id="headless-hook-clear"`)
	expectNotContains(t, page.Body, "SECRET-TOKEN")

	// 空のまま保存すると残る。読者が見るサイトは保存する（空から入れたので、次からは確かめない）。
	expectRedirect(t, c.postForm("/admin/publish/headless", url.Values{"deploy_hook_url": {""}, "external_site_url": {"https://www.example.jp/"}}),
		"/admin/publish?flash=headless_saved")
	if got, site := s.getSetting(settingDeployHookURL, ""), s.externalSiteURL(); got != hook || site != "https://www.example.jp" {
		t.Errorf("hook = %q, external site = %q after saving with an empty hook field", got, site)
	}
	expectContains(t, c.get("/admin/publish").Body, `data-external-saved="true"`, `value="https://www.example.jp"`)

	// 誤り: http の URL。何も変えず、開いた折りたたみに誤りを出す。入れた URL は表示し直さない。
	bad := c.postForm("/admin/publish/headless", url.Values{"deploy_hook_url": {"http://hooks.example.com/PLAIN-SECRET"}, "external_site_url": {""}})
	expectStatus(t, bad, http.StatusUnprocessableEntity)
	expectContains(t, bad.Body, `<details id="headless" class="publish-manage" open>`, "https:// で始まる URL にしてください")
	expectNotContains(t, bad.Body, "PLAIN-SECRET")
	if got, site := s.getSetting(settingDeployHookURL, ""), s.externalSiteURL(); got != hook || site == "" {
		t.Errorf("a failed save changed the settings: hook = %q, external site = %q", got, site)
	}
	priv := c.postForm("/admin/publish/headless", url.Values{"deploy_hook_url": {"https://192.168.1.20/build"}})
	expectStatus(t, priv, http.StatusUnprocessableEntity)
	expectContains(t, priv.Body, "社内のネットワークの中を指す URL は使えません")

	// 消す。
	expectRedirect(t, c.postForm("/admin/publish/headless", url.Values{"deploy_hook_url": {""}, "clear_deploy_hook": {"1"}, "external_site_url": {""}}),
		"/admin/publish?flash=headless_saved")
	if got, site := s.getSetting(settingDeployHookURL, ""), s.externalSiteURL(); got != "" || site != "" {
		t.Errorf("after clearing: hook = %q, external site = %q", got, site)
	}

	// 管理者だけ。
	for _, u := range []testUser{chief, studentA} {
		res := env.loggedIn(u).postForm("/admin/publish/headless", url.Values{"deploy_hook_url": {hook}})
		if res.StatusCode != http.StatusForbidden && res.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status = %d, want forbidden", u.Username, res.StatusCode)
		}
	}
	if got := s.getSetting(settingDeployHookURL, ""); got != "" {
		t.Errorf("a non-admin saved the hook: %q", got)
	}
}

// 「試しに送る」は欄の URL（空なら保存済みの URL）へ試しの知らせを1回送り、結果を1行で返す。保存はしない。
func TestPublishDeployHookTestButton(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	h := newHookReceiver(t)
	env.server.deployHook = h.config()
	c := env.loggedIn(admin)
	var out publishTestResult
	expectStatus(t, c.postJSON("/admin/publish/headless/test", url.Values{"deploy_hook_url": {""}}, &out), http.StatusOK)
	if out.OK || out.Message != "「公開したら知らせる URL」を入れてください。" {
		t.Errorf("empty test = %+v", out)
	}
	expectStatus(t, c.postJSON("/admin/publish/headless/test", url.Values{"deploy_hook_url": {h.url()}}, &out), http.StatusOK)
	if !out.OK || out.Message != "試しの知らせが届きました。" || h.count() != 1 {
		t.Errorf("test = %+v, received %d", out, h.count())
	}
	if body, _ := h.last(t); body["event"] != deployHookEventTest {
		t.Errorf("test event = %v", body["event"])
	}
	if got := env.server.getSetting(settingDeployHookURL, ""); got != "" {
		t.Errorf("the test saved the URL: %q", got)
	}
	h.respond(http.StatusNotFound)
	expectStatus(t, c.postJSON("/admin/publish/headless/test", url.Values{"deploy_hook_url": {h.url()}}, &out), http.StatusOK)
	if out.OK || !strings.Contains(out.Message, "HTTP 404") || !strings.Contains(out.Message, "確かめてください") {
		t.Errorf("failed test = %+v", out)
	}
}

// 静的サイトへの反映: 変わったファイルを送り終えたら1回だけ知らせ、結果を反映の結果とダッシュボードの1行に出す。変わった
// ところが無い反映・下書きの保存では知らせない。届かなければ、理由と次の1手を注意に出す（反映は成功のまま）。
func TestPublishDeployHookAfterReflect(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	h := newHookReceiver(t)
	env.server.deployHook = h.config()
	publishedArticle(t, env, "公開中の記事", "live-post")
	c := env.loggedIn(admin)
	out := filepath.Join(t.TempDir(), "site-export")
	saveFolderDestination(t, c, out)

	// 知らせる URL が無ければ、何もしない。
	if first := c.reflectAndWait(); !first.OK || first.Notify != nil || h.count() != 0 {
		t.Fatalf("reflect without a hook = %+v, received %d", first, h.count())
	}
	expectRedirect(t, c.postForm("/admin/publish/headless", url.Values{"deploy_hook_url": {h.url()}}), "/admin/publish?flash=headless_saved")

	publishedArticle(t, env, "2本目の記事", "second-post")
	got := c.reflectAndWait()
	if !got.OK || got.Notify == nil || !got.Notify.OK || h.count() != 1 {
		t.Fatalf("reflect = %+v, received %d, want one notification", got, h.count())
	}
	if !slices.Contains(got.Details, "公開したことを知らせました。") {
		t.Errorf("details = %q", got.Details)
	}
	expectContains(t, c.get("/admin/publish/panel").Body, `data-publish-notify="ok"`, "公開したことを知らせました。")

	// 変わったところが無い・下書きを保存しただけの反映では知らせない。
	seedArticle(t, env.db, article.Article{Title: "下書き", Slug: "draft-only", ContentMarkdown: "下書きの本文", Status: article.StatusDraft})
	if again := c.reflectAndWait(); !again.OK || again.Uploaded != 0 || again.Notify != nil || h.count() != 1 {
		t.Errorf("unchanged reflect = %+v, received %d", again, h.count())
	}

	// 届かない: 反映は成功のまま、理由と次の1手を注意に出す。
	h.respond(http.StatusInternalServerError, http.StatusInternalServerError, http.StatusInternalServerError)
	publishedArticle(t, env, "3本目の記事", "third-post")
	failed := c.reflectAndWait()
	if !failed.OK || failed.Notify == nil || failed.Notify.OK {
		t.Fatalf("reflect with a failing hook = %+v", failed)
	}
	if w := strings.Join(failed.Warnings, "\n"); !strings.Contains(w, "HTTP 500") || !strings.Contains(w, "「公開したら知らせる URL」を確かめてください") {
		t.Errorf("warnings = %q", failed.Warnings)
	}
	expectContains(t, c.get("/admin/publish/panel").Body, `data-publish-notify="error"`)
}

// 予約投稿の自動の反映・MCP からの反映も、送り終えたあとに1回知らせる（どれも runReflectWithCDN を通る）。
func TestPublishDeployHookAfterScheduledAndMCPReflect(t *testing.T) {
	t.Parallel()
	env := newTestEnvWithoutScheduler(t, Config{})
	h := newHookReceiver(t)
	env.server.deployHook = h.config()
	c := env.loggedIn(admin)
	saveFolderDestination(t, c, filepath.Join(t.TempDir(), "site-export"))
	if err := env.server.putSetting(settingDeployHookURL, h.url()); err != nil {
		t.Fatal(err)
	}
	base := time.Now()
	env.setClock(base)
	at := base.Add(time.Minute)
	seedArticle(t, env.db, article.Article{Title: "予約の記事", Slug: "scheduled-post", ContentMarkdown: "予約投稿",
		Status: article.StatusPublished, PublishedAt: &at})
	env.setClock(at.Add(time.Second))
	if n := env.runScheduler(); n != 1 {
		t.Fatalf("scheduler notified %d articles", n)
	}
	if got := waitReflectDone(t, env.server); !got.OK || got.Trigger != publishTriggerSchedule || got.Notify == nil || !got.Notify.OK {
		t.Fatalf("scheduled reflect = %+v", got)
	}
	if h.count() != 1 {
		t.Fatalf("received %d notifications after the scheduled reflect, want 1", h.count())
	}

	publishedArticle(t, env, "MCP で公開した記事", "mcp-post")
	if _, err := env.server.mcpPublishSite(context.Background(), false, 20*time.Second); err != nil {
		t.Fatalf("mcpPublishSite: %v", err)
	}
	waitReflectDone(t, env.server)
	if h.count() != 2 {
		t.Errorf("received %d notifications after the MCP reflect, want 2", h.count())
	}
}

// 公開サーバー（この sorus が読者にサイトを見せている）: 公開・更新・取り下げ・設定の反映のあと、少し待ってまとめてから
// 1回知らせる。下書きの提出・保存では知らせない。
func TestSyncDeployHookOnServerChanges(t *testing.T) {
	t.Parallel()
	e := newSyncEnv(t)
	h := newHookReceiver(t)
	e.server.deployHook = h.config()
	if err := upsertSetting(e.db, settingDeployHookURL, h.url()); err != nil {
		t.Fatal(err)
	}
	writer, editor, adm := e.token("writer", auth.RoleWriter), e.token("editor", auth.RoleEditor), e.token("root", auth.RoleAdmin)
	fire := func() int { return fireReflectTimers(e.server) }

	// 下書きの提出・保存: 知らせを待ち始めない。
	before := e.timers.scheduled()
	expectSyncStatus(t, e.call(writer, submitRequest(SyncArticle{Title: "提出だけの記事", ContentMarkdown: "本文"})), http.StatusOK)
	if got := e.timers.scheduled(); got != before {
		t.Fatalf("submitting a draft scheduled %d notifications", got-before)
	}

	// 公開と取り下げを続けて行っても、知らせは1回にまとめる。
	id := e.seedReview("公開する記事", "hook-publish")
	expectSyncStatus(t, e.call(editor, e.latest(publishRequest(id))), http.StatusOK)
	other := seedArticle(t, e.db, article.Article{Title: "取り下げる記事", Slug: "hook-unpublish", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	expectSyncStatus(t, e.call(editor, e.latest(SyncRequest{Action: SyncActionUnpublishArticle, ArticleID: other})), http.StatusOK)
	if fired := fire(); fired != 1 || h.count() != 1 {
		t.Fatalf("fired %d timers, received %d notifications; want one notification for the burst", fired, h.count())
	}
	if body, _ := h.last(t); body["event"] != deployHookEventUpdated {
		t.Errorf("event = %v", body["event"])
	}

	// 予約中の記事の取り下げ（読者に見えていない）は知らせない。
	future := time.Now().UTC().Add(time.Hour)
	scheduled := seedArticle(t, e.db, article.Article{Title: "予約中の記事", Slug: "hook-scheduled", Status: article.StatusPublished, PublishedAt: &future})
	before = e.timers.scheduled()
	expectSyncStatus(t, e.call(editor, e.latest(SyncRequest{Action: SyncActionUnpublishArticle, ArticleID: scheduled})), http.StatusOK)
	if got := e.timers.scheduled(); got != before {
		t.Errorf("unpublishing a scheduled article scheduled %d notifications", got-before)
	}

	// 設定（サイト名・サイト構成など）の反映。
	expectSyncStatus(t, e.call(adm, SyncRequest{Action: SyncActionSyncSettings, Settings: &SyncSettings{SiteName: strPtr("新しいサイト名")}}), http.StatusOK)
	if fire(); h.count() != 2 {
		t.Errorf("received %d notifications after sync_settings, want 2", h.count())
	}

	// 予約時刻の到来。
	e.server.onScheduledPublished([]string{id})
	if fire(); h.count() != 3 {
		t.Errorf("received %d notifications after a scheduled article went live, want 3", h.count())
	}

	// 知らせる URL を消したら、待ち始めない。
	if err := upsertSetting(e.db, settingDeployHookURL, ""); err != nil {
		t.Fatal(err)
	}
	before = e.timers.scheduled()
	id2 := e.seedReview("URL を消したあとの記事", "hook-none")
	expectSyncStatus(t, e.call(editor, e.latest(publishRequest(id2))), http.StatusOK)
	if got := e.timers.scheduled(); got != before || h.count() != 3 {
		t.Errorf("without a hook: scheduled %d, received %d", got-before, h.count())
	}
}

// 公開サーバーの「公開したら知らせる URL」「読者が見るサイト」は、PC の「公開サーバーへ反映する」で送る（知らせる URL は
// 公開サーバーの応答に出さない）。同期 API の sync_settings は保存と同じ検査をする。
func TestSyncHeadlessSettingsPushAndValidate(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	adm := env.local.loggedIn(admin)

	page := adm.get("/admin/settings/remote")
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page.Body, `<details id="headless" class="publish-manage">`, `name="return" value="remote"`)

	hook := "https://hooks.example.com/build?token=PUSHED-SECRET"
	expectRedirect(t, adm.postForm("/admin/publish/headless", url.Values{"return": {"remote"}, "deploy_hook_url": {hook},
		"external_site_url": {"https://www.example.jp"}}), "/admin/settings/remote?flash=headless_saved")
	if dirty := env.local.server.remoteDirty(); !slices.Contains(dirty, remoteDirtyGeneral) {
		t.Errorf("unreflected settings = %v, want general", dirty)
	}
	var out struct {
		Message  string             `json:"message"`
		Settings SyncSettingsValues `json:"settings"`
	}
	res := adm.postJSON("/admin/remote/settings/push", nil, &out)
	expectStatus(t, res, http.StatusOK)
	expectNotContains(t, res.Body, "PUSHED-SECRET")
	if out.Settings.ExternalSiteURL == nil || *out.Settings.ExternalSiteURL != "https://www.example.jp" ||
		out.Settings.DeployHookSet == nil || !*out.Settings.DeployHookSet {
		t.Errorf("pushed settings = %+v", out.Settings)
	}
	if got, site := env.remote.setting(settingDeployHookURL), env.remote.setting(settingExternalSiteURL); got != hook || site != "https://www.example.jp" {
		t.Errorf("public server: hook = %q, external site = %q", got, site)
	}
	// 公開サーバーは HTML のページを出さなくなる。
	expectSyncStatus(t, env.remote.get("/"), http.StatusNotFound)
	expectSyncStatus(t, env.remote.get("/api-data/site.json"), http.StatusOK)

	// 消して反映すると、公開サーバーでも消える。
	expectRedirect(t, adm.postForm("/admin/publish/headless", url.Values{"return": {"remote"}, "clear_deploy_hook": {"1"},
		"external_site_url": {""}}), "/admin/settings/remote?flash=headless_saved")
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, &out), http.StatusOK)
	if got, site := env.remote.setting(settingDeployHookURL), env.remote.setting(settingExternalSiteURL); got != "" || site != "" {
		t.Errorf("after clearing: public server hook = %q, external site = %q", got, site)
	}
	expectSyncStatus(t, env.remote.get("/"), http.StatusOK)

	// sync_settings の検査。
	root := env.remote.token("root2", auth.RoleAdmin)
	for _, s := range []*SyncSettings{
		{DeployHookURL: strPtr("http://hooks.example.com/build")},
		{DeployHookURL: strPtr("https://10.0.0.1/build")},
		{ExternalSiteURL: strPtr("javascript:alert(1)")},
	} {
		expectSyncStatus(t, env.remote.call(root, SyncRequest{Action: SyncActionSyncSettings, Settings: s}), http.StatusUnprocessableEntity)
	}
	if got := env.remote.setting(settingDeployHookURL); got != "" {
		t.Errorf("an invalid sync_settings saved the hook: %q", got)
	}
}

// 管理者の PC が参加したとき（fetch_settings）、「公開したら知らせる URL」「読者が見るサイト」も取り込む（次の反映で
// 公開サーバーの値を消してしまわない）。
func TestSyncFetchSettingsHeadlessFromRemote(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	for key, value := range map[string]string{settingDeployHookURL: "https://hooks.example.com/build", settingExternalSiteURL: "https://www.example.jp"} {
		if err := upsertSetting(env.remote.db, key, value); err != nil {
			t.Fatal(err)
		}
	}
	s := env.local.server
	if err := s.FetchSettingsFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, site := s.getSetting(settingDeployHookURL, ""), s.externalSiteURL(); got != "https://hooks.example.com/build" || site != "https://www.example.jp" {
		t.Errorf("fetched: hook = %q, external site = %q", got, site)
	}
}

// 外部表示モード（ライブ）: 読者向けの HTML のページ・フィード・サイトマップ・llms.txt・PWA のファイルは 404（HTML を
// 返さない）。記事データ・画像・OGP 画像・/healthz・管理画面はそのまま。「読者が見るサイト」を消すと元に戻る。
func TestHeadlessExternalModeLive(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL}, nil)
	seedArticle(t, env.db, article.Article{Title: "公開中の記事", Slug: "live-post", ContentMarkdown: "本文", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	seedArticle(t, env.db, article.Article{Kind: article.KindPage, Title: "概要", Slug: "about", ContentMarkdown: "概要の本文", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	writeTestFile(t, filepath.Join(env.uploadDir, "photo-800.webp"), "RIFFphotoWEBP")
	if err := env.server.putSetting(settingMultilingualEnabled, "1"); err != nil {
		t.Fatal(err)
	}
	anon := env.newClient()
	readerPaths := []string{"/", "/articles", "/articles/live-post", "/categories/uncategorized", "/search", "/feed.xml", "/sitemap.xml",
		"/robots.txt", "/llms.txt", "/llms-full.txt", "/manifest.json", "/sw.js", "/about", "/en/", "/en/articles", "/no-such-page"}
	for _, p := range readerPaths[:len(readerPaths)-1] {
		if p == "/en/" || p == "/en/articles" {
			continue
		}
		expectStatus(t, anon.get(p), http.StatusOK)
	}

	if err := env.server.putSetting(settingExternalSiteURL, "https://www.example.jp"); err != nil {
		t.Fatal(err)
	}
	for _, p := range readerPaths {
		res := anon.get(p)
		expectStatus(t, res, http.StatusNotFound)
		if strings.Contains(strings.ToLower(res.Body), "<html") {
			t.Errorf("%s: 404 is an HTML page: %.200s", p, res.Body)
		}
	}
	for _, p := range []string{"/api-data/site.json", "/api-data/articles.json", "/api-data/articles/live-post.json", "/api-data/pages/about.json",
		"/uploads/photo-800.webp", "/og-image/site.png", "/og-image/live-post.png", "/healthz", "/admin/login", "/static/css/admin.css"} {
		expectStatus(t, anon.get(p), http.StatusOK)
	}
	// 管理画面は使える。
	expectStatus(t, env.loggedIn(admin).get("/admin/publish"), http.StatusOK)

	if err := env.server.putSetting(settingExternalSiteURL, ""); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, anon.get("/articles/live-post"), http.StatusOK)
}

// 外部表示モード（静的な書き出し）: HTML のページ・フィード・サイトマップ・llms.txt・検索用インデックス・PWA のファイル・
// 静的アセットを書き出さず、記事データ（api-data/）・OGP 画像・添付資料・アップロード画像だけを書き出す。スラッグの検査は
// 続ける。
func TestExportExternalModeWritesOnlyData(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL}, nil)
	seedHeadlessMedia(t, env, "hero", 1600, 900)
	post := seedArticle(t, env.db, article.Article{Title: "公開中の記事", Slug: "live-post", FeaturedImage: "/uploads/hero-1200.webp",
		ContentMarkdown: "資料: [配布PDF](/attachments/att-post/download)", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	seedAttachmentRow(t, env, post, "att-post", "handout.pdf", []byte("PUBLIC handout"))
	seedArticle(t, env.db, article.Article{Title: "画像の無い記事", Slug: "plain-post", ContentMarkdown: "本文", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	if err := env.server.putSetting(settingExternalSiteURL, "https://www.example.jp"); err != nil {
		t.Fatal(err)
	}

	outDir := filepath.Join(t.TempDir(), "dist")
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: outDir}); err != nil {
		t.Fatalf("Export: %v", err)
	}
	files := filesIn(t, outDir)
	for _, f := range files {
		top, _, _ := strings.Cut(f, "/")
		switch top {
		case "api-data", "og-image", "attachments", "uploads", "_headers", exportMarkerFile:
		default:
			t.Errorf("external mode exported %s", f)
		}
	}
	for _, want := range []string{"api-data/site.json", "api-data/articles/live-post.json", "api-data/articles/plain-post.json",
		"og-image/site.png", "og-image/plain-post.png", "attachments/handout.pdf", "uploads/hero-1200.webp", "_headers"} {
		if !slices.Contains(files, want) {
			t.Errorf("external mode did not export %s (files: %v)", want, files)
		}
	}
	for _, gone := range []string{"index.html", "feed.xml", "sitemap.xml", "llms.txt", "llms-full.txt", "robots.txt",
		strings.TrimPrefix(searchIndexPath, "/"), "manifest.json", "sw.js", "articles/live-post/index.html"} {
		if _, err := os.Stat(filepath.Join(outDir, filepath.FromSlash(gone))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("external mode exported %s (%v)", gone, err)
		}
	}

	// 予約語のスラッグの固定ページは、外部表示モードでも書き出さずに止める。
	page := seedArticle(t, env.db, article.Article{Kind: article.KindPage, Title: "検索", Slug: "search-page", ContentMarkdown: "本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	if _, err := env.db.Exec(`UPDATE articles SET slug = 'search' WHERE id = ?`, page); err != nil {
		t.Fatal(err)
	}
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: filepath.Join(t.TempDir(), "dist2")}); err == nil ||
		!strings.Contains(err.Error(), "reserved") {
		t.Errorf("Export with a reserved page slug = %v, want a reserved-slug error", err)
	}
}

// 下書きの JSON（デスクトップモードだけ）: 「確認に使うページ」があると、「公開デザインで確認」はそのページを
// ?sorus_preview=<この PC の /_preview/<token>.json> で開く。JSON は公開データの記事1件と同じ形で、この PC のホストにだけ、
// CORS のヘッダーなしで、期限内なら何度でも返す。DB は変えない。
func TestPreviewDraftJSONDesktopOnly(t *testing.T) {
	t.Setenv("THEMES_DIR", t.TempDir())
	opened := stubDesktopOpenBrowser(t, nil)
	env, _ := newDesktopEnv(t)
	c := env.completeSetup()
	id := c.createArticle("公開中の記事", "保存済みの本文")
	if _, err := env.db.Exec(`UPDATE articles SET slug = 'preview-json', status = ?, published_at = ? WHERE id = ?`,
		article.StatusPublished, ago(time.Hour), id); err != nil {
		t.Fatal(err)
	}
	snapshot := articleSnapshot(t, env, id)

	page := c.get("/admin/publish")
	expectContains(t, page.Body, "確認に使うページ", "このパソコン", env.srv.URL+"/api-data/site.json")
	expectRedirect(t, c.postForm("/admin/publish/headless", url.Values{"external_preview_url": {"http://localhost:3000/preview?mode=draft"}}),
		"/admin/publish?flash=headless_saved")

	form := articleFormValues(id, "入力中のタイトル", "## はじめに\n\n入力中の段落です。")
	form.Set("slug", "preview-json")
	expectStatus(t, c.postAPI(designPreviewPath+"/open", "application/x-www-form-urlencoded", strings.NewReader(form.Encode())), http.StatusNoContent)
	if len(*opened) != 1 {
		t.Fatalf("opened %q", *opened)
	}
	u, err := url.Parse((*opened)[0])
	if err != nil || u.Scheme+"://"+u.Host+u.Path != "http://localhost:3000/preview" || u.Query().Get("mode") != "draft" {
		t.Fatalf("opened %q, want the preview page with its query kept", (*opened)[0])
	}
	jsonURL := u.Query().Get(previewQueryParam)
	path, ok := strings.CutPrefix(jsonURL, env.srv.URL+PreviewTokenPath+"/")
	token, isJSON := strings.CutSuffix(path, ".json")
	if !ok || !isJSON || !designPreviewTokenPattern.MatchString(token) {
		t.Fatalf("sorus_preview = %q, want %s%s/<token>.json", jsonURL, env.srv.URL, PreviewTokenPath)
	}

	res := apiGet(t, env, PreviewTokenPath+"/"+token+".json")
	expectStatus(t, res, http.StatusOK)
	for header, want := range map[string]string{"Content-Type": headlessContentType, "Cache-Control": "no-store", "X-Robots-Tag": "noindex",
		"Access-Control-Allow-Origin": ""} {
		if got := res.Header.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	var draft map[string]any
	if err := json.Unmarshal([]byte(res.Body), &draft); err != nil {
		t.Fatal(err)
	}
	if draft["title"] != "入力中のタイトル" || !strings.Contains(draft["html"].(string), "入力中の段落です。") {
		t.Errorf("draft JSON = %s", res.Body)
	}
	var live map[string]any
	decodeAPI(t, apiGet(t, env, "/api-data/articles/preview-json.json"), &live)
	if got, want := slices.Sorted(maps.Keys(draft)), slices.Sorted(maps.Keys(live)); !slices.Equal(got, want) {
		t.Errorf("draft JSON keys = %v, want the same as /api-data/articles/<slug>.json %v", got, want)
	}
	// 何度でも読める。HTML のトークンとしては開けない。ほかのホスト名では読めない。
	expectStatus(t, apiGet(t, env, PreviewTokenPath+"/"+token+".json"), http.StatusOK)
	expectStatus(t, env.newClient().get(PreviewTokenPath+"/"+token), http.StatusNotFound)
	expectStatus(t, apiGet(t, env, PreviewTokenPath+"/"+token+".json", "Host", "attacker.example"), http.StatusNotFound)
	expectStatus(t, apiGet(t, env, PreviewTokenPath+"/"+strings.Repeat("0", 32)+".json"), http.StatusNotFound)
	if got := articleSnapshot(t, env, id); got != snapshot {
		t.Errorf("the preview changed the article:\nbefore %s\nafter  %s", snapshot, got)
	}

	// 「確認に使うページ」を消すと、いままでどおり /_preview/<token> を開く。
	expectRedirect(t, c.postForm("/admin/publish/headless", url.Values{"external_preview_url": {""}}), "/admin/publish?flash=headless_saved")
	openDesignPreview(t, env, c, opened, form)
}

// サーバーモードには下書きの JSON のルートが無い（無いページと同じ 404）。
func TestPreviewDraftJSONNotInServerMode(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	res := env.newClient().get(PreviewTokenPath + "/" + strings.Repeat("a", 32) + ".json")
	expectStatus(t, res, http.StatusNotFound)
}
