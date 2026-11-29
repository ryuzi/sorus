package analytics

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	cfTestToken   = "cf-secret-token-0123456789abcdefghij"
	cfTestAccount = "0123456789abcdef0123456789abcdef"
	cfTestSite    = "fedcba9876543210fedcba9876543210"
)

// cfRequest は模擬サーバーが受け取った問い合わせ。
type cfRequest struct {
	Auth, ContentType string
	Query             string
	Variables         map[string]string
}

// fakeCloudflare は GraphQL Analytics API の模擬サーバー。respond が応答（状態と本文）を決める。
type fakeCloudflare struct {
	srv      *httptest.Server
	mu       sync.Mutex
	requests []cfRequest
	calls    atomic.Int32
	respond  func(req cfRequest) (int, string)
}

func newFakeCloudflare(t *testing.T, respond func(req cfRequest) (int, string)) *fakeCloudflare {
	t.Helper()
	f := &fakeCloudflare{respond: respond}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		var body struct {
			Query     string            `json:"query"`
			Variables map[string]string `json:"variables"`
		}
		raw, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || json.Unmarshal(raw, &body) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		req := cfRequest{Auth: r.Header.Get("Authorization"), ContentType: r.Header.Get("Content-Type"), Query: body.Query, Variables: body.Variables}
		f.mu.Lock()
		f.requests = append(f.requests, req)
		f.mu.Unlock()
		status, out := f.respond(req)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, out)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCloudflare) last(t *testing.T) cfRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		t.Fatal("no request reached the fake Cloudflare")
	}
	return f.requests[len(f.requests)-1]
}

// cfTestNow は試験の「今」: 日本時間 2026-11-29 15:00。
var cfTestNow = time.Date(2026, 11, 29, 15, 0, 0, 0, jstForTest)

var jstForTest = time.FixedZone("JST", 9*60*60)

// cfReportBody は Report の問い合わせへの応答。今日 11 PV・昨日 3 PV・今の期間の初日 5 PV、前の期間 200 PV。
const cfReportBody = `{"data":{"viewer":{"accounts":[{
  "daily":[
    {"count":5,"sum":{"visits":4},"dimensions":{"date":"2026-10-31"}},
    {"count":3,"sum":{"visits":2},"dimensions":{"date":"2026-11-28"}},
    {"count":11,"sum":{"visits":7},"dimensions":{"date":"2026-11-29"}}
  ],
  "previous":[{"count":200,"sum":{"visits":90}}],
  "pages":[
    {"count":9,"dimensions":{"requestPath":"/articles/keion-live"}},
    {"count":4,"dimensions":{"requestPath":"/"}},
    {"count":2,"dimensions":{"requestPath":""}}
  ],
  "referrers":[
    {"count":6,"dimensions":{"refererHost":""}},
    {"count":5,"dimensions":{"refererHost":"www.google.com"}},
    {"count":4,"dimensions":{"refererHost":"Media.Example.jp"}},
    {"count":3,"dimensions":{"refererHost":"t.co"}},
    {"count":1,"dimensions":{"refererHost":"localhost"}}
  ]
}]}},"errors":null}`

func newTestCloudflare(f *fakeCloudflare, cache *CloudflareCache) *Cloudflare {
	return NewCloudflare(CloudflareConfig{APIToken: cfTestToken, AccountID: cfTestAccount, SiteTag: cfTestSite,
		Endpoint: f.srv.URL, Location: jstForTest, SelfHosts: []string{"media.example.jp"}, Cache: cache,
		Now: func() time.Time { return cfTestNow }})
}

// 問い合わせの形: Bearer のトークン・JSON・データセット・siteTag と日付の範囲（今日を含む30日と、その前の30日）。
func TestCloudflareReportRequestShape(t *testing.T) {
	f := newFakeCloudflare(t, func(cfRequest) (int, string) { return http.StatusOK, cfReportBody })
	if _, err := newTestCloudflare(f, nil).Report(context.Background(), 30); err != nil {
		t.Fatal(err)
	}
	req := f.last(t)
	if req.Auth != "Bearer "+cfTestToken || req.ContentType != "application/json" {
		t.Errorf("headers: Authorization=%q Content-Type=%q", req.Auth, req.ContentType)
	}
	for _, want := range []string{
		"accounts(filter: {accountTag: $account})",
		"daily: rumPageloadEventsAdaptiveGroups(limit: 30, filter: {siteTag: $site, date_geq: $from, date_leq: $to}, orderBy: [date_ASC])",
		"previous: rumPageloadEventsAdaptiveGroups(limit: 1, filter: {siteTag: $site, date_geq: $prevFrom, date_leq: $prevTo})",
		"pages: rumPageloadEventsAdaptiveGroups(limit: 10,", "dimensions { requestPath }",
		"referrers: rumPageloadEventsAdaptiveGroups(limit: 20,", "dimensions { refererHost }",
		"count", "sum { visits }", "dimensions { date }", "orderBy: [count_DESC]",
	} {
		if !strings.Contains(req.Query, want) {
			t.Errorf("query lacks %q:\n%s", want, req.Query)
		}
	}
	want := map[string]string{"account": cfTestAccount, "site": cfTestSite, "from": "2026-10-31", "to": "2026-11-29",
		"prevFrom": "2026-10-01", "prevTo": "2026-10-30"}
	for k, v := range want {
		if req.Variables[k] != v {
			t.Errorf("variable %s = %q, want %q", k, req.Variables[k], v)
		}
	}
	if strings.Contains(req.Query, cfTestSite) || strings.Contains(req.Query, cfTestAccount) {
		t.Error("the site tag and account must be sent as variables, not in the query text")
	}
}

// 応答を Report にする: 30日分（欠けた日は 0）・今日・昨日・期間・前の期間・ページ・流入元（空・自分のサイト・この PC は直接）。
func TestCloudflareReportParsesResponse(t *testing.T) {
	f := newFakeCloudflare(t, func(cfRequest) (int, string) { return http.StatusOK, cfReportBody })
	r, err := newTestCloudflare(f, nil).Report(context.Background(), 30)
	if err != nil {
		t.Fatal(err)
	}
	if r.Source != SourceCloudflare || len(r.Daily) != 30 || r.Daily[0].Date != "2026-10-31" || r.Daily[29].Date != "2026-11-29" {
		t.Fatalf("daily = %+v", r.Daily)
	}
	if r.Daily[0].Views != 5 || r.Daily[0].Visitors != 4 || r.Daily[1].Views != 0 || r.Daily[28].Views != 3 {
		t.Errorf("daily values = %+v", r.Daily)
	}
	if r.Today != (Totals{11, 7}) || r.Yesterday != (Totals{3, 2}) || r.Period != (Totals{19, 13}) || r.PrevPeriod != (Totals{200, 90}) {
		t.Errorf("totals: today=%+v yesterday=%+v period=%+v prev=%+v", r.Today, r.Yesterday, r.Period, r.PrevPeriod)
	}
	wantPages := []PageViews{{Path: "/articles/keion-live", Views: 9}, {Path: "/", Views: 4}}
	if len(r.TopPages) != len(wantPages) || r.TopPages[0] != wantPages[0] || r.TopPages[1] != wantPages[1] {
		t.Errorf("top pages = %+v", r.TopPages)
	}
	wantRefs := []ReferrerViews{{Host: "", Views: 11}, {Host: "www.google.com", Views: 5}, {Host: "t.co", Views: 3}}
	if len(r.Referrers) != len(wantRefs) {
		t.Fatalf("referrers = %+v", r.Referrers)
	}
	for i, w := range wantRefs {
		if r.Referrers[i] != w {
			t.Errorf("referrer %d = %+v, want %+v", i, r.Referrers[i], w)
		}
	}
}

// PageViews はパスごとの閲覧数（記事との照合は画面側）。問い合わせは今の期間だけ。
func TestCloudflarePageViews(t *testing.T) {
	f := newFakeCloudflare(t, func(cfRequest) (int, string) {
		return http.StatusOK, `{"data":{"viewer":{"accounts":[{"pages":[
			{"count":7,"dimensions":{"requestPath":"/articles/a"}},{"count":2,"dimensions":{"requestPath":"/en/articles/b/"}},
			{"count":0,"dimensions":{"requestPath":"/zero"}},{"count":1,"dimensions":{"requestPath":""}}]}]}}}`
	})
	pages, err := newTestCloudflare(f, nil).PageViews(context.Background(), 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 2 || pages[0] != (PageViews{Path: "/articles/a", Views: 7}) || pages[1] != (PageViews{Path: "/en/articles/b/", Views: 2}) {
		t.Errorf("pages = %+v", pages)
	}
	req := f.last(t)
	if !strings.Contains(req.Query, "pages: rumPageloadEventsAdaptiveGroups(limit: 1000,") || req.Variables["from"] != "2026-10-31" ||
		req.Variables["to"] != "2026-11-29" || req.Variables["site"] != cfTestSite || req.Auth != "Bearer "+cfTestToken {
		t.Errorf("pages request = %+v", req)
	}
}

// 結果は 10 分だけ覚え、同じ問い合わせを Cloudflare に送らない。Clear・時間切れ・トークンの変更・日数の違いでは読み直す。
func TestCloudflareCache(t *testing.T) {
	f := newFakeCloudflare(t, func(req cfRequest) (int, string) {
		if strings.Contains(req.Query, "SorusPages") {
			return http.StatusOK, `{"data":{"viewer":{"accounts":[{"pages":[{"count":1,"dimensions":{"requestPath":"/a"}}]}]}}}`
		}
		return http.StatusOK, cfReportBody
	})
	now := cfTestNow
	cache := NewCloudflareCache(CloudflareCacheTTL, CloudflareFailureTTL, func() time.Time { return now })
	cf := newTestCloudflare(f, cache)
	ctx := context.Background()
	report := func(c *Cloudflare, days int) {
		t.Helper()
		if _, err := c.Report(ctx, days); err != nil {
			t.Fatal(err)
		}
	}
	report(cf, 30)
	report(cf, 30)
	if _, err := cf.PageViews(ctx, 30); err != nil {
		t.Fatal(err)
	}
	if _, err := cf.PageViews(ctx, 30); err != nil {
		t.Fatal(err)
	}
	if n := f.calls.Load(); n != 2 {
		t.Fatalf("calls = %d, want 2 (one report, one pages)", n)
	}
	report(cf, 7)
	if n := f.calls.Load(); n != 3 {
		t.Fatalf("calls after another period = %d, want 3", n)
	}
	other := NewCloudflare(CloudflareConfig{APIToken: "another-token-0123456789", AccountID: cfTestAccount, SiteTag: cfTestSite,
		Endpoint: f.srv.URL, Location: jstForTest, Cache: cache, Now: func() time.Time { return cfTestNow }})
	report(other, 30)
	if n := f.calls.Load(); n != 4 {
		t.Fatalf("calls with another token = %d, want 4", n)
	}
	now = now.Add(CloudflareCacheTTL - time.Second)
	report(cf, 30)
	if n := f.calls.Load(); n != 4 {
		t.Fatalf("calls before expiry = %d, want 4", n)
	}
	now = now.Add(2 * time.Second)
	report(cf, 30)
	if n := f.calls.Load(); n != 5 {
		t.Fatalf("calls after expiry = %d, want 5", n)
	}
	cache.Clear()
	report(cf, 30)
	if n := f.calls.Load(); n != 6 {
		t.Fatalf("calls after Clear = %d, want 6", n)
	}
}

// 取得できなかったこと（接続できない・トークンが無効・データが無い）は同じ鍵で CloudflareFailureTTL だけ覚え、そのあいだは
// Cloudflare に問い合わせずに同じ種類の誤りを返す。時間が過ぎたら問い直す。Clear で捨てる。呼び出し側が要求をやめた
// （ctx が終わった）ための失敗は覚えない。
func TestCloudflareCacheFailures(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		kind   CloudflareErrorKind
	}{
		{"unavailable", http.StatusBadGateway, `bad gateway`, CloudflareUnavailable},
		{"auth", http.StatusForbidden, `{"errors":[{"message":"Forbidden"}]}`, CloudflareAuth},
		{"no data", http.StatusOK, `{"data":{"viewer":{"accounts":[{"daily":[],"previous":[],"pages":[],"referrers":[]}]}}}`, CloudflareNoData},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var healthy atomic.Bool
			f := newFakeCloudflare(t, func(cfRequest) (int, string) {
				if healthy.Load() {
					return http.StatusOK, cfReportBody
				}
				return tc.status, tc.body
			})
			now := cfTestNow
			cache := NewCloudflareCache(CloudflareCacheTTL, CloudflareFailureTTL, func() time.Time { return now })
			cf := newTestCloudflare(f, cache)
			ctx := context.Background()
			fails := func(want int32) {
				t.Helper()
				_, err := cf.Report(ctx, 30)
				if got := CloudflareErrorKindOf(err); err == nil || got != tc.kind {
					t.Fatalf("err = %v (kind %v), want kind %v", err, got, tc.kind)
				}
				if n := f.calls.Load(); n != want {
					t.Fatalf("calls = %d, want %d", n, want)
				}
			}
			fails(1)
			fails(1)
			// 同じ失敗を覚えているあいだは、Cloudflare が直っていても問い合わせない（覚える時間は短い）。
			healthy.Store(true)
			now = now.Add(CloudflareFailureTTL - time.Second)
			fails(1)
			// 鍵が違えば（別の日数）覚えた失敗を使わない。
			if _, err := cf.Report(ctx, 7); err != nil {
				t.Fatalf("another period: %v", err)
			}
			if n := f.calls.Load(); n != 2 {
				t.Fatalf("calls for another period = %d, want 2", n)
			}
			// 時間が過ぎたら問い直し、読めた結果を覚える。
			now = now.Add(2 * time.Second)
			if _, err := cf.Report(ctx, 30); err != nil {
				t.Fatalf("after the failure expired: %v", err)
			}
			if n := f.calls.Load(); n != 3 {
				t.Fatalf("calls after the failure expired = %d, want 3", n)
			}
			// Clear は覚えた失敗も捨てる。
			healthy.Store(false)
			cache.Clear()
			fails(4)
			fails(4)
			cache.Clear()
			fails(5)
		})
	}

	t.Run("pages", func(t *testing.T) {
		f := newFakeCloudflare(t, func(cfRequest) (int, string) { return http.StatusBadGateway, `bad gateway` })
		cf := newTestCloudflare(f, NewCloudflareCache(CloudflareCacheTTL, CloudflareFailureTTL, func() time.Time { return cfTestNow }))
		for range 3 {
			if _, err := cf.PageViews(context.Background(), 30); CloudflareErrorKindOf(err) != CloudflareUnavailable {
				t.Fatalf("err = %v, want unavailable", err)
			}
		}
		if n := f.calls.Load(); n != 1 {
			t.Fatalf("calls = %d, want 1", n)
		}
	})

	t.Run("canceled request is not cached", func(t *testing.T) {
		release := make(chan struct{})
		var slow atomic.Bool
		slow.Store(true)
		f := newFakeCloudflare(t, func(cfRequest) (int, string) {
			if slow.Load() {
				<-release
			}
			return http.StatusOK, cfReportBody
		})
		t.Cleanup(func() { close(release) })
		cf := newTestCloudflare(f, NewCloudflareCache(CloudflareCacheTTL, CloudflareFailureTTL, func() time.Time { return cfTestNow }))
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			for f.calls.Load() == 0 {
				time.Sleep(time.Millisecond)
			}
			cancel()
		}()
		if _, err := cf.Report(ctx, 30); err == nil {
			t.Fatal("want an error from the canceled request")
		}
		slow.Store(false)
		if _, err := cf.Report(context.Background(), 30); err != nil {
			t.Fatalf("after a canceled request: %v (the cancellation must not be cached)", err)
		}
		if n := f.calls.Load(); n != 2 {
			t.Fatalf("calls = %d, want 2", n)
		}
	})
}

// 誤りの種類: トークン・権限・アカウントの問題（CloudflareAuth）、データが無い（CloudflareNoData）、それ以外
// （CloudflareUnavailable）。どの誤りの文にも API トークンを含めない。
func TestCloudflareErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   CloudflareErrorKind
	}{
		{"401", http.StatusUnauthorized, `{"errors":[{"message":"Unauthorized"}]}`, CloudflareAuth},
		{"403", http.StatusForbidden, `not json`, CloudflareAuth},
		{"400 invalid headers", http.StatusBadRequest, `{"success":false,"errors":[{"code":6003,"message":"Invalid request headers"}]}`, CloudflareAuth},
		{"graphql authentication error", http.StatusOK, `{"data":null,"errors":[{"message":"authentication error"}]}`, CloudflareAuth},
		{"graphql not authorized", http.StatusOK, `{"data":null,"errors":[{"message":"not authorized for that account"}]}`, CloudflareAuth},
		{"no account", http.StatusOK, `{"data":{"viewer":{"accounts":[]}},"errors":null}`, CloudflareAuth},
		{"no rows", http.StatusOK, `{"data":{"viewer":{"accounts":[{"daily":[],"previous":[{"count":0,"sum":{"visits":0}}],"pages":[],"referrers":[]}]}}}`, CloudflareNoData},
		{"only the previous period", http.StatusOK, `{"data":{"viewer":{"accounts":[{"daily":[],"previous":[{"count":40,"sum":{"visits":9}}]}]}}}`, CloudflareNoData},
		{"graphql other error", http.StatusOK, `{"data":null,"errors":[{"message":"unknown field rumPageloadEventsAdaptiveGroups"}]}`, CloudflareUnavailable},
		{"500", http.StatusInternalServerError, `upstream error`, CloudflareUnavailable},
		{"broken json", http.StatusOK, `{"data":`, CloudflareUnavailable},
		{"echoes the token", http.StatusBadGateway, `{"errors":[{"message":"bad gateway for Bearer ` + cfTestToken + `"}]}`, CloudflareUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeCloudflare(t, func(cfRequest) (int, string) { return tc.status, tc.body })
			_, err := newTestCloudflare(f, nil).Report(context.Background(), 30)
			if err == nil {
				t.Fatal("want an error")
			}
			if got := CloudflareErrorKindOf(err); got != tc.want {
				t.Errorf("kind = %d, want %d (%v)", got, tc.want, err)
			}
			if strings.Contains(err.Error(), cfTestToken) {
				t.Errorf("error contains the token: %v", err)
			}
		})
	}

	// PageViews もデータが無ければ CloudflareNoData（Report と同じ判定）。
	f := newFakeCloudflare(t, func(cfRequest) (int, string) { return http.StatusOK, `{"data":{"viewer":{"accounts":[{"pages":[]}]}}}` })
	if _, err := newTestCloudflare(f, nil).PageViews(context.Background(), 30); CloudflareErrorKindOf(err) != CloudflareNoData {
		t.Errorf("empty pages error = %v, want no data", err)
	}

	// 接続できない・時間切れは CloudflareUnavailable。
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	cf := NewCloudflare(CloudflareConfig{APIToken: cfTestToken, AccountID: cfTestAccount, SiteTag: cfTestSite, Endpoint: closed.URL})
	if _, err := cf.Report(context.Background(), 30); CloudflareErrorKindOf(err) != CloudflareUnavailable || err == nil ||
		strings.Contains(err.Error(), cfTestToken) {
		t.Errorf("connection refused error = %v", err)
	}
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { close(release) })
	cf = NewCloudflare(CloudflareConfig{APIToken: cfTestToken, AccountID: cfTestAccount, SiteTag: cfTestSite, Endpoint: slow.URL,
		Client: &http.Client{Timeout: 50 * time.Millisecond}})
	if _, err := cf.Report(context.Background(), 30); CloudflareErrorKindOf(err) != CloudflareUnavailable || err == nil {
		t.Errorf("timeout error = %v", err)
	}
	if CloudflareErrorKindOf(io.EOF) != CloudflareUnavailable {
		t.Error("a plain error must be reported as unavailable")
	}
}

// 計測タグから Cloudflare Web Analytics のサイトの識別子（data-cf-beacon の token）を読む。
func TestCloudflareSiteTag(t *testing.T) {
	for _, tc := range []struct{ tag, want string }{
		{`<!-- Cloudflare Web Analytics --><script defer src='https://static.cloudflareinsights.com/beacon.min.js' data-cf-beacon='{"token": "0123456789abcdef0123456789abcdef"}'></script><!-- End Cloudflare Web Analytics -->`,
			"0123456789abcdef0123456789abcdef"},
		{`<script defer src="https://static.cloudflareinsights.com/beacon.min.js" data-cf-beacon="{&quot;token&quot;:&quot;abcdef0123456789abcdef0123456789&quot;,&quot;spa&quot;:true}"></script>`,
			"abcdef0123456789abcdef0123456789"},
		{"<script DATA-CF-BEACON = '{\"spa\": false, \"token\": \"  aaaaaaaa11111111  \"}'></script>", "aaaaaaaa11111111"},
		{`<script async src="https://www.googletagmanager.com/gtag/js?id=G-XXXX"></script>`, ""},
		{"", ""},
		{`<script data-cf-beacon='{"token": "short"}'></script>`, ""},
		{`<script data-cf-beacon='{"token": "bad token with spaces 0123"}'></script>`, ""},
		{`<script data-cf-beacon='{"token": "abc"`, ""},
		{`<script data-cf-beacon='not json'></script>`, ""},
	} {
		if got := CloudflareSiteTag(tc.tag); got != tc.want {
			t.Errorf("CloudflareSiteTag(%q) = %q, want %q", tc.tag, got, tc.want)
		}
	}
}
