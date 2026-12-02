package analytics

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	cfTestToken   = "cf-secret-token-0123456789abcdefghij"
	cfTestAccount = "0123456789abcdef0123456789abcdef"
	cfTestHost    = "media.example.jp"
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

// cfTestNow は試験の「今」: 日本時間 2026-11-29 15:00。直近30日は日本時間の 2026-10-31 0:00 から 2026-11-30 0:00 まで
// （協定世界時の 2026-10-30T15:00:00Z から 2026-11-29T15:00:00Z まで）。
var cfTestNow = time.Date(2026, 11, 29, 15, 0, 0, 0, jstForTest)

var jstForTest = time.FixedZone("JST", 9*60*60)

// cfReportBody は Report の問い合わせへの応答（1時間ごとの区切りは協定世界時）。日本時間の日付にまとめると、今の期間の
// 初日 5 PV・昨日 3 PV（午前5時と午後11時）・今日 11 PV（午前0時と午後2時）、前の期間 200 PV。
// 2026-11-28T15:00:00Z は協定世界時では 11月28日だが、日本時間では 11月29日の午前0時（今日）。
const cfReportBody = `{"data":{"viewer":{"accounts":[{
  "hourly":[
    {"count":5,"sum":{"visits":4},"dimensions":{"datetimeHour":"2026-10-30T15:00:00Z"}},
    {"count":1,"sum":{"visits":1},"dimensions":{"datetimeHour":"2026-11-27T20:00:00Z"}},
    {"count":2,"sum":{"visits":1},"dimensions":{"datetimeHour":"2026-11-28T14:00:00Z"}},
    {"count":4,"sum":{"visits":3},"dimensions":{"datetimeHour":"2026-11-28T15:00:00Z"}},
    {"count":7,"sum":{"visits":4},"dimensions":{"datetimeHour":"2026-11-29T05:00:00Z"}}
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

// cfEmptyReportBody は問い合わせが通ったが、1回も読まれていない（データが無い）ときの応答。
const cfEmptyReportBody = `{"data":{"viewer":{"accounts":[{"hourly":[],"previous":[],"pages":[],"referrers":[]}]}},"errors":null}`

func newTestCloudflare(f *fakeCloudflare, cache *CloudflareCache) *Cloudflare {
	return NewCloudflare(CloudflareConfig{APIToken: cfTestToken, AccountID: cfTestAccount, Host: cfTestHost,
		Endpoint: f.srv.URL, Location: jstForTest, SelfHosts: []string{"media.example.jp"}, Cache: cache,
		Now: func() time.Time { return cfTestNow }})
}

// 問い合わせの形: Bearer のトークン・JSON・データセット・公開サイトのホスト名（requestHost。siteTag は使わない）と時刻の範囲（今日を含む30日と、その前の30日。境目は
// サイトのタイムゾーンの午前0時を協定世界時で送る）・1時間ごと（30日 = 720 時間）。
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
		"hourly: rumPageloadEventsAdaptiveGroups(limit: 720, filter: {requestHost: $host, datetime_geq: $from, datetime_lt: $to}, orderBy: [datetimeHour_ASC])",
		"previous: rumPageloadEventsAdaptiveGroups(limit: 1, filter: {requestHost: $host, datetime_geq: $prevFrom, datetime_lt: $from})",
		"pages: rumPageloadEventsAdaptiveGroups(limit: 10, filter: {requestHost: $host, datetime_geq: $from, datetime_lt: $to}, orderBy: [count_DESC])",
		"dimensions { requestPath }",
		"referrers: rumPageloadEventsAdaptiveGroups(limit: 20, filter: {requestHost: $host, datetime_geq: $from, datetime_lt: $to}, orderBy: [count_DESC])",
		"dimensions { refererHost }", "count", "sum { visits }", "dimensions { datetimeHour }",
	} {
		if !strings.Contains(req.Query, want) {
			t.Errorf("query lacks %q:\n%s", want, req.Query)
		}
	}
	if strings.Contains(req.Query, "siteTag") || strings.Contains(req.Query, "$site") {
		t.Errorf("the query must not filter by siteTag:\n%s", req.Query)
	}
	want := map[string]string{"account": cfTestAccount, "host": cfTestHost,
		"from": "2026-10-30T15:00:00Z", "to": "2026-11-29T15:00:00Z", "prevFrom": "2026-09-30T15:00:00Z"}
	for k, v := range want {
		if req.Variables[k] != v {
			t.Errorf("variable %s = %q, want %q", k, req.Variables[k], v)
		}
	}
	if len(req.Variables) != len(want) {
		t.Errorf("variables = %v, want exactly %v", req.Variables, want)
	}
	if strings.Contains(req.Query, cfTestHost) || strings.Contains(req.Query, cfTestAccount) {
		t.Error("the host and account must be sent as variables, not in the query text")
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
	if r.Daily[0].Views != 5 || r.Daily[0].Visitors != 4 || r.Daily[1].Views != 0 || r.Daily[28] != (DailyPoint{Date: "2026-11-28", Views: 3, Visitors: 2}) {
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

// 日付はサイトのタイムゾーンで区切る（内蔵の集計と同じ）。日本時間の午前0時から午前9時までの訪問（協定世界時ではまだ前の日）
// は日本時間の今日に入り、日本時間の午後11時台の訪問は昨日に入る。同じ応答でも、サイトのタイムゾーンが協定世界時なら
// 協定世界時の日付で区切る。
func TestCloudflareReportSiteTimeZoneDays(t *testing.T) {
	body := `{"data":{"viewer":{"accounts":[{"hourly":[
		{"count":2,"sum":{"visits":2},"dimensions":{"datetimeHour":"2026-11-28T14:00:00Z"}},
		{"count":3,"sum":{"visits":1},"dimensions":{"datetimeHour":"2026-11-28T15:00:00Z"}},
		{"count":5,"sum":{"visits":4},"dimensions":{"datetimeHour":"2026-11-28T23:00:00Z"}}
	],"previous":[],"pages":[],"referrers":[]}]}}}`
	f := newFakeCloudflare(t, func(cfRequest) (int, string) { return http.StatusOK, body })

	// 日本時間: 23:00Z（日本時間 11月29日の午前8時）と 15:00Z（同じく午前0時）は今日、14:00Z（11月28日の午後11時）は昨日。
	r, err := newTestCloudflare(f, nil).Report(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if r.Today != (Totals{8, 5}) || r.Yesterday != (Totals{2, 2}) || r.Period != (Totals{10, 7}) {
		t.Errorf("JST: today=%+v yesterday=%+v period=%+v, want today 8/5, yesterday 2/2", r.Today, r.Yesterday, r.Period)
	}
	if len(r.Daily) != 7 || r.Daily[6] != (DailyPoint{Date: "2026-11-29", Views: 8, Visitors: 5}) ||
		r.Daily[5] != (DailyPoint{Date: "2026-11-28", Views: 2, Visitors: 2}) {
		t.Errorf("JST daily = %+v", r.Daily)
	}
	if req := f.last(t); req.Variables["from"] != "2026-11-22T15:00:00Z" || req.Variables["to"] != "2026-11-29T15:00:00Z" ||
		req.Variables["prevFrom"] != "2026-11-15T15:00:00Z" || !strings.Contains(req.Query, "hourly: rumPageloadEventsAdaptiveGroups(limit: 168,") {
		t.Errorf("JST request: variables %v, query:\n%s", req.Variables, req.Query)
	}

	// 協定世界時のサイト: 今は 2026-11-29T06:00Z。14:00Z・15:00Z・23:00Z はすべて 11月28日（昨日）。
	utc := NewCloudflare(CloudflareConfig{APIToken: cfTestToken, AccountID: cfTestAccount, Host: cfTestHost,
		Endpoint: f.srv.URL, Location: time.UTC, Now: func() time.Time { return cfTestNow }})
	r, err = utc.Report(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if r.Today != (Totals{}) || r.Yesterday != (Totals{10, 7}) {
		t.Errorf("UTC: today=%+v yesterday=%+v, want today 0, yesterday 10/7", r.Today, r.Yesterday)
	}
	if req := f.last(t); req.Variables["from"] != "2026-11-23T00:00:00Z" || req.Variables["to"] != "2026-11-30T00:00:00Z" {
		t.Errorf("UTC request variables = %v", req.Variables)
	}
}

// 時差が1時間単位でないタイムゾーン（インド標準時 +5:30）: 期間の始まり（協定世界時の 18:30）を含む 18:00 の区切りを
// 1つ多く読み、その区切りは期間の初日に入れる（問い合わせの範囲は期間の始まりからのため、中身は初日のもの）。
func TestCloudflareReportHalfHourTimeZone(t *testing.T) {
	ist := time.FixedZone("IST", 5*60*60+30*60)
	f := newFakeCloudflare(t, func(cfRequest) (int, string) {
		return http.StatusOK, `{"data":{"viewer":{"accounts":[{"hourly":[
			{"count":2,"sum":{"visits":1},"dimensions":{"datetimeHour":"2026-11-28T18:00:00Z"}},
			{"count":3,"sum":{"visits":2},"dimensions":{"datetimeHour":"2026-11-29T18:00:00Z"}}
		]}]}}}`
	})
	cf := NewCloudflare(CloudflareConfig{APIToken: cfTestToken, AccountID: cfTestAccount, Host: cfTestHost,
		Endpoint: f.srv.URL, Location: ist, Now: func() time.Time { return cfTestNow }})
	r, err := cf.Report(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if r.Today != (Totals{5, 3}) || len(r.Daily) != 1 || r.Daily[0].Date != "2026-11-29" {
		t.Errorf("today = %+v, daily = %+v; want 5/3 on 2026-11-29", r.Today, r.Daily)
	}
	req := f.last(t)
	if req.Variables["from"] != "2026-11-28T18:30:00Z" || req.Variables["to"] != "2026-11-29T18:30:00Z" ||
		!strings.Contains(req.Query, "hourly: rumPageloadEventsAdaptiveGroups(limit: 25,") {
		t.Errorf("request: variables %v, query:\n%s", req.Variables, req.Query)
	}
}

// 時差が1時間単位でないタイムゾーン（+5:30）で複数日を読むとき、期間内の各日の境目（現地の午前0時 = 協定世界時の 18:30）は
// 1時間の区切りの途中にある。区切り（datetimeHour）では日に分けられないため、各日の範囲の合計を1回の問い合わせで読み、
// 現地の日付に入れる。現地 11月29日 0:15 の閲覧（協定世界時 11月28日 18:45）は 11月29日に入る。
func TestCloudflareReportHalfHourMultiDay(t *testing.T) {
	visits := []struct {
		at             string
		views, visitor int
	}{
		{"2026-11-27T18:30:00Z", 1, 1}, // 現地 11月28日 0:00（初日の始まり）
		{"2026-11-28T18:29:59Z", 2, 1}, // 現地 11月28日 23:59
		{"2026-11-28T18:45:00Z", 5, 3}, // 現地 11月29日 0:15（同じ 18 時の区切り）
		{"2026-11-29T18:29:59Z", 4, 2}, // 現地 11月29日 23:59
	}
	sum := func(from, to string) (views, visitors int) {
		for _, v := range visits {
			if from <= v.at && v.at < to {
				views, visitors = views+v.views, visitors+v.visitor
			}
		}
		return views, visitors
	}
	var dropDay atomic.Bool
	f := newFakeCloudflare(t, func(req cfRequest) (int, string) {
		if dropDay.Load() {
			return http.StatusOK, `{"data":{"viewer":{"accounts":[{"d0":[],"previous":[],"pages":[],"referrers":[]}]}}}`
		}
		// 各別名の始まり・終わりの変数は、送られたクエリから読む（実装が選んだ変数の値で数える）。
		var days []string
		for _, m := range cfDayAlias.FindAllStringSubmatch(req.Query, -1) {
			views, visitors := sum(req.Variables[m[2]], req.Variables[m[3]])
			days = append(days, fmt.Sprintf(`"%s":[{"count":%d,"sum":{"visits":%d}}]`, m[1], views, visitors))
		}
		return http.StatusOK, `{"data":{"viewer":{"accounts":[{` + strings.Join(days, ",") +
			`,"previous":[{"count":9,"sum":{"visits":6}}],"pages":[{"count":12,"dimensions":{"requestPath":"/"}}],"referrers":[]}]}}}`
	})
	cf := newTestCloudflare(f, nil)
	cf.cfg.Location = time.FixedZone("IST", 5*60*60+30*60)
	r, err := cf.Report(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	want := []DailyPoint{{"2026-11-28", 3, 2}, {"2026-11-29", 9, 5}}
	if len(r.Daily) != 2 || r.Daily[0] != want[0] || r.Daily[1] != want[1] || r.Yesterday != (Totals{3, 2}) ||
		r.Today != (Totals{9, 5}) || r.Period != (Totals{12, 7}) || r.PrevPeriod != (Totals{9, 6}) {
		t.Errorf("report = %+v, want daily %+v", r, want)
	}
	if len(r.TopPages) != 1 || r.TopPages[0].Views != 12 {
		t.Errorf("top pages = %+v", r.TopPages)
	}
	if n := f.calls.Load(); n != 1 {
		t.Errorf("calls = %d, want 1 (one query for all days)", n)
	}
	req := f.last(t)
	if req.Variables["d0"] != "2026-11-27T18:30:00Z" || req.Variables["d1"] != "2026-11-28T18:30:00Z" || req.Variables["d2"] != "2026-11-29T18:30:00Z" ||
		req.Variables["from"] != "2026-11-27T18:30:00Z" || req.Variables["to"] != "2026-11-29T18:30:00Z" || req.Variables["prevFrom"] != "2026-11-25T18:30:00Z" ||
		strings.Contains(req.Query, "hourly:") || !strings.Contains(req.Query, "$d0: Time, $d1: Time, $d2: Time)") {
		t.Errorf("request: variables %v, query:\n%s", req.Variables, req.Query)
	}

	// 日ごとの別名が欠けた応答は 0 と出さず、取得できなかったとする。
	dropDay.Store(true)
	if _, err := cf.Report(context.Background(), 2); err == nil || CloudflareErrorKindOf(err) != CloudflareUnavailable {
		t.Errorf("missing day: err = %v, want unavailable", err)
	}
}

// 問い合わせが通れば、1回も読まれていなくても誤りにしない（D1: 接続して取得できたら外部の数字を出す）。30日分の 0 の
// Report を返し、ほかの出どころに戻さない。前の期間だけ数字があるときも同じ。0 の結果も 10 分覚える。
func TestCloudflareReportEmptyIsZero(t *testing.T) {
	f := newFakeCloudflare(t, func(cfRequest) (int, string) { return http.StatusOK, cfEmptyReportBody })
	cache := NewCloudflareCache(CloudflareCacheTTL, CloudflareFailureTTL, func() time.Time { return cfTestNow })
	cf := newTestCloudflare(f, cache)
	for range 2 {
		r, err := cf.Report(context.Background(), 30)
		if err != nil {
			t.Fatalf("empty data must be a zero report, not an error: %v", err)
		}
		if r.Source != SourceCloudflare || len(r.Daily) != 30 || r.Today != (Totals{}) || r.Yesterday != (Totals{}) ||
			r.Period != (Totals{}) || r.PrevPeriod != (Totals{}) || r.TopPages == nil || len(r.TopPages) != 0 ||
			r.Referrers == nil || len(r.Referrers) != 0 {
			t.Fatalf("report = %+v, want a Cloudflare report of zeros", r)
		}
		for _, d := range r.Daily {
			if d.Views != 0 || d.Visitors != 0 || d.Date == "" {
				t.Fatalf("daily = %+v, want dated zeros", r.Daily)
			}
		}
	}
	if n := f.calls.Load(); n != 1 {
		t.Errorf("calls = %d, want 1 (a zero report is cached like any result)", n)
	}

	f = newFakeCloudflare(t, func(cfRequest) (int, string) {
		return http.StatusOK, `{"data":{"viewer":{"accounts":[{"hourly":[],"previous":[{"count":40,"sum":{"visits":9}}]}]}}}`
	})
	r, err := newTestCloudflare(f, nil).Report(context.Background(), 30)
	if err != nil || r.Period != (Totals{}) || r.PrevPeriod != (Totals{40, 9}) {
		t.Errorf("only the previous period: report = %+v, err = %v", r, err)
	}
}

// pagedPaths は PageViews の模擬サーバー。paths（パスの順）のうち、$after より後のものを cloudflarePathPageSize 件ずつ返す。
// 閲覧数はパスの番号で変える（多い順に並ぶかを確かめるため）。
func pagedPaths(paths []string) func(cfRequest) (int, string) {
	return func(req cfRequest) (int, string) {
		start := 0
		if after, ok := req.Variables["after"]; ok {
			for start < len(paths) && paths[start] <= after {
				start++
			}
		}
		end := min(start+cloudflarePathPageSize, len(paths))
		groups := make([]string, 0, end-start)
		for i := start; i < end; i++ {
			groups = append(groups, fmt.Sprintf(`{"count":%d,"dimensions":{"requestPath":%q}}`, i%7+1, paths[i]))
		}
		return http.StatusOK, `{"data":{"viewer":{"accounts":[{"pages":[` + strings.Join(groups, ",") + `]}]}}}`
	}
}

// numberedPaths は /articles/p00000 から n 件のパス（パスの順）。
func numberedPaths(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("/articles/p%05d", i)
	}
	return out
}

// PageViews はパスごとの閲覧数（記事との照合は画面側）。問い合わせは今の期間だけ。最初の1回は続きの絞り込みを使わない。
func TestCloudflarePageViews(t *testing.T) {
	f := newFakeCloudflare(t, func(cfRequest) (int, string) {
		return http.StatusOK, `{"data":{"viewer":{"accounts":[{"pages":[
			{"count":1,"dimensions":{"requestPath":""}},{"count":2,"dimensions":{"requestPath":"/en/articles/b/"}},
			{"count":7,"dimensions":{"requestPath":"/articles/a"}},{"count":0,"dimensions":{"requestPath":"/zero"}}]}]}}}`
	})
	pages, complete, err := newTestCloudflare(f, nil).PageViews(context.Background(), 30)
	if err != nil {
		t.Fatal(err)
	}
	if !complete || len(pages) != 2 || pages[0] != (PageViews{Path: "/articles/a", Views: 7}) || pages[1] != (PageViews{Path: "/en/articles/b/", Views: 2}) {
		t.Errorf("pages = %+v, complete = %v", pages, complete)
	}
	req := f.last(t)
	if !strings.Contains(req.Query, "pages: rumPageloadEventsAdaptiveGroups(limit: 1000, filter: {requestHost: $host, datetime_geq: $from, datetime_lt: $to}, orderBy: [requestPath_ASC])") ||
		strings.Contains(req.Query, "requestPath_gt") || strings.Contains(req.Query, "$after") {
		t.Errorf("first pages query:\n%s", req.Query)
	}
	if req.Variables["from"] != "2026-10-30T15:00:00Z" || req.Variables["to"] != "2026-11-29T15:00:00Z" ||
		req.Variables["host"] != cfTestHost || req.Variables["account"] != cfTestAccount || req.Auth != "Bearer "+cfTestToken {
		t.Errorf("pages request = %+v", req)
	}
	if _, ok := req.Variables["after"]; ok {
		t.Errorf("the first query must not send $after: %v", req.Variables)
	}

	// 1回も読まれていなければ空（誤りではない）。
	f = newFakeCloudflare(t, func(cfRequest) (int, string) { return http.StatusOK, `{"data":{"viewer":{"accounts":[{"pages":[]}]}}}` })
	pages, complete, err = newTestCloudflare(f, nil).PageViews(context.Background(), 30)
	if err != nil || !complete || len(pages) != 0 {
		t.Errorf("empty pages = %+v, complete = %v, err = %v; want none, complete, no error", pages, complete, err)
	}
}

// 1000 件を超えるパスも、続き（最後に読んだパスより後。requestPath_gt）を読んですべて数える。下位のパスも 0 にならない。
func TestCloudflarePageViewsMoreThanAPage(t *testing.T) {
	paths := numberedPaths(2500)
	f := newFakeCloudflare(t, pagedPaths(paths))
	pages, complete, err := newTestCloudflare(f, nil).PageViews(context.Background(), 30)
	if err != nil {
		t.Fatal(err)
	}
	if !complete || len(pages) != len(paths) {
		t.Fatalf("got %d pages (complete=%v), want all %d", len(pages), complete, len(paths))
	}
	if n := f.calls.Load(); n != 3 {
		t.Errorf("calls = %d, want 3 (1000 + 1000 + 500)", n)
	}
	views := map[string]int64{}
	for i, p := range pages {
		views[p.Path] = p.Views
		if i > 0 && (pages[i-1].Views < p.Views || pages[i-1].Views == p.Views && pages[i-1].Path > p.Path) {
			t.Fatalf("pages are not sorted by views (then path) at %d: %+v, %+v", i, pages[i-1], p)
		}
	}
	for i, p := range paths {
		if views[p] != int64(i%7+1) {
			t.Fatalf("views[%s] = %d, want %d", p, views[p], i%7+1)
		}
	}
	f.mu.Lock()
	reqs := append([]cfRequest(nil), f.requests...)
	f.mu.Unlock()
	for i, wantAfter := range []string{"", paths[999], paths[1999]} {
		after, ok := reqs[i].Variables["after"]
		if (i == 0) == ok || after != wantAfter {
			t.Errorf("request %d: after = %q (sent %v), want %q", i, after, ok, wantAfter)
		}
		if i > 0 && (!strings.Contains(reqs[i].Query, "$after: string") ||
			!strings.Contains(reqs[i].Query, "filter: {requestHost: $host, datetime_geq: $from, datetime_lt: $to, requestPath_gt: $after}, orderBy: [requestPath_ASC]")) {
			t.Errorf("request %d query:\n%s", i, reqs[i].Query)
		}
	}

	// ちょうど 1000 件なら、続き（空）を1回だけ確かめて読み終える。
	f = newFakeCloudflare(t, pagedPaths(numberedPaths(cloudflarePathPageSize)))
	pages, complete, err = newTestCloudflare(f, nil).PageViews(context.Background(), 30)
	if err != nil || !complete || len(pages) != cloudflarePathPageSize || f.calls.Load() != 2 {
		t.Errorf("exactly one page: %d pages, complete=%v, err=%v, calls=%d", len(pages), complete, err, f.calls.Load())
	}
}

// 続きを cloudflarePathPages 回読んでもまだあれば、読みきれなかった（complete=false）と伝える。続きの絞り込みが効かず
// 同じパスが返ったら、数え直して多く出さないよう取得できなかったとする。
func TestCloudflarePageViewsIncomplete(t *testing.T) {
	paths := numberedPaths(cloudflarePathPageSize*cloudflarePathPages + 1)
	f := newFakeCloudflare(t, pagedPaths(paths))
	pages, complete, err := newTestCloudflare(f, nil).PageViews(context.Background(), 30)
	if err != nil {
		t.Fatal(err)
	}
	if complete || len(pages) != cloudflarePathPageSize*cloudflarePathPages {
		t.Errorf("got %d pages (complete=%v), want %d and incomplete", len(pages), complete, cloudflarePathPageSize*cloudflarePathPages)
	}
	if n := f.calls.Load(); n != cloudflarePathPages {
		t.Errorf("calls = %d, want %d (the limit)", n, cloudflarePathPages)
	}

	ignoresAfter := pagedPaths(numberedPaths(cloudflarePathPageSize * 2))
	f = newFakeCloudflare(t, func(req cfRequest) (int, string) {
		delete(req.Variables, "after")
		return ignoresAfter(req)
	})
	if _, _, err := newTestCloudflare(f, nil).PageViews(context.Background(), 30); err == nil || CloudflareErrorKindOf(err) != CloudflareUnavailable {
		t.Errorf("repeated page: err = %v, want unavailable", err)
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
	for range 2 {
		if _, complete, err := cf.PageViews(ctx, 30); err != nil || !complete {
			t.Fatalf("pages: complete=%v err=%v", complete, err)
		}
	}
	if n := f.calls.Load(); n != 2 {
		t.Fatalf("calls = %d, want 2 (one report, one pages)", n)
	}
	report(cf, 7)
	if n := f.calls.Load(); n != 3 {
		t.Fatalf("calls after another period = %d, want 3", n)
	}
	other := NewCloudflare(CloudflareConfig{APIToken: "another-token-0123456789", AccountID: cfTestAccount, Host: cfTestHost,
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

// 取得できなかったこと（接続できない・トークンが無効）は同じ鍵で CloudflareFailureTTL だけ覚え、そのあいだは Cloudflare に
// 問い合わせずに同じ種類の誤りを返す。時間が過ぎたら問い直す。Clear で捨てる。呼び出し側が要求をやめた（ctx が終わった）
// ための失敗は覚えない。
func TestCloudflareCacheFailures(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		kind   CloudflareErrorKind
	}{
		{"unavailable", http.StatusBadGateway, `bad gateway`, CloudflareUnavailable},
		{"auth", http.StatusForbidden, `{"errors":[{"message":"Forbidden"}]}`, CloudflareAuth},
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
			if _, _, err := cf.PageViews(ctx, 7); err == nil || CloudflareErrorKindOf(err) != tc.kind {
				t.Fatal("expected pages to reuse the connection failure across periods")
			}
			if n := f.calls.Load(); n != 1 {
				t.Fatalf("calls after fetching pages = %d, want 1", n)
			}
			other := newTestCloudflare(f, cache)
			other.cfg.APIToken = "different-test-token"
			if _, err := other.Report(ctx, 7); err != nil {
				t.Fatalf("after changing the token: %v", err)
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
			if _, _, err := cf.PageViews(context.Background(), 30); CloudflareErrorKindOf(err) != CloudflareUnavailable || err == nil {
				t.Fatalf("err = %v, want unavailable", err)
			}
		}
		if _, err := cf.Report(context.Background(), 30); err == nil {
			t.Fatal("expected report to reuse the pages failure")
		}
		if n := f.calls.Load(); n != 1 {
			t.Fatalf("calls = %d, want 1", n)
		}
	})

	// この問い合わせだけの失敗（GraphQL の拒否・続きの絞り込みが効かない）は、ほかの問い合わせには使わない。
	for name, body := range map[string]string{
		"rejected":      `{"data":null,"errors":[{"message":"unknown field requestPath_gt"}]}`,
		"repeated path": `{"data":{"viewer":{"accounts":[{"pages":[{"count":1,"dimensions":{"requestPath":"/a"}},{"count":1,"dimensions":{"requestPath":"/a"}}]}]}}}`,
	} {
		t.Run("query-only failure: "+name, func(t *testing.T) {
			f := newFakeCloudflare(t, func(req cfRequest) (int, string) {
				if strings.Contains(req.Query, "SorusPages") {
					return http.StatusOK, body
				}
				return http.StatusOK, cfReportBody
			})
			cf := newTestCloudflare(f, NewCloudflareCache(CloudflareCacheTTL, CloudflareFailureTTL, func() time.Time { return cfTestNow }))
			for range 2 {
				if _, _, err := cf.PageViews(context.Background(), 30); err == nil {
					t.Fatal("want an error from pages")
				}
			}
			if _, err := cf.Report(context.Background(), 30); err != nil {
				t.Fatalf("report after a pages-only failure: %v", err)
			}
			if n := f.calls.Load(); n != 2 {
				t.Fatalf("calls = %d, want 2 (pages once, report once)", n)
			}
		})
	}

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

// 誤りの種類: トークン・権限・アカウントの問題（CloudflareAuth）と、それ以外（CloudflareUnavailable。読めない時刻の形を
// 含む）。どの誤りの文にも API トークンを含めない。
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
		{"graphql other error", http.StatusOK, `{"data":null,"errors":[{"message":"unknown field rumPageloadEventsAdaptiveGroups"}]}`, CloudflareRejected},
		// ホスト名で絞る項目名（cfHostFilterField）が違っていたときの形。0 ではなく、取得できなかったとする。
		{"graphql unknown filter field", http.StatusOK, `{"data":null,"errors":[{"message":"unknown field \"requestHost\" in RumPageloadEventsAdaptiveGroupsFilter_InputObject","path":["viewer","accounts",0,"hourly"]}]}`, CloudflareRejected},
		{"unexpected datetimeHour", http.StatusOK, `{"data":{"viewer":{"accounts":[{"hourly":[{"count":1,"sum":{"visits":1},"dimensions":{"datetimeHour":"2026-11-29"}}]}]}}}`, CloudflareUnavailable},
		{"500", http.StatusInternalServerError, `upstream error`, CloudflareUnavailable},
		{"broken json", http.StatusOK, `{"data":`, CloudflareUnavailable},
		{"echoes the token", http.StatusBadGateway, `{"errors":[{"message":"bad gateway for Bearer ` + cfTestToken + `"}]}`, CloudflareUnavailable},
		// トークンが文言を切る 200 バイト目をまたぐ。切ってから伏せると、トークンの前半がログに残る。
		{"token across the cut", http.StatusBadGateway, `{"errors":[{"message":"` + strings.Repeat("x", 190) + cfTestToken + `"}]}`, CloudflareUnavailable},
		{"graphql token across the cut", http.StatusOK, `{"data":null,"errors":[{"message":"` + strings.Repeat("x", 190) + cfTestToken + `"}]}`, CloudflareRejected},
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
			if strings.Contains(err.Error(), cfTestToken[:8]) {
				t.Error("error contains (part of) the token")
			}
			if tc.name == "unexpected datetimeHour" && (!strings.Contains(err.Error(), "datetimeHour") || strings.Contains(err.Error(), "2026-11-29")) {
				t.Error("invalid datetimeHour must identify only the field")
			}
		})
	}

	// 接続できない・時間切れは CloudflareUnavailable。
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	cf := NewCloudflare(CloudflareConfig{APIToken: cfTestToken, AccountID: cfTestAccount, Host: cfTestHost, Endpoint: closed.URL})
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
	cf = NewCloudflare(CloudflareConfig{APIToken: cfTestToken, AccountID: cfTestAccount, Host: cfTestHost, Endpoint: slow.URL,
		Client: &http.Client{Timeout: 50 * time.Millisecond}})
	if _, err := cf.Report(context.Background(), 30); CloudflareErrorKindOf(err) != CloudflareUnavailable || err == nil {
		t.Errorf("timeout error = %v", err)
	}
	if CloudflareErrorKindOf(io.EOF) != CloudflareUnavailable || CloudflareErrorReason(io.EOF) != "" {
		t.Error("a plain error must be reported as unavailable")
	}
}

// 公開サイトの URL から、数字を読むホスト名を得る（小文字・ポートなし・www は残す）。
func TestCloudflareHost(t *testing.T) {
	for _, tc := range []struct{ url, want string }{
		{"https://media.example.jp", "media.example.jp"},
		{"https://Media.Example.JP:8443/blog/", "media.example.jp"},
		{"https://www.example.jp/", "www.example.jp"},
		{"  http://example.jp.  ", "example.jp"},
		{"example.jp/path", "example.jp"},
		{"", ""},
		{"   ", ""},
		{"https://", ""},
		{"https://[::1]:8080", "::1"},
	} {
		if got := CloudflareHost(tc.url); got != tc.want {
			t.Errorf("CloudflareHost(%q) = %q, want %q", tc.url, got, tc.want)
		}
	}
}

// Cloudflare が問い合わせを受け付けなかった（未確認の項目名が違うなど）ときは、0 の数字ではなく CloudflareRejected の
// 誤りにし、画面に出せる短い理由（トークンを伏せ、長すぎれば切る）を持たせる。覚えておく場合も同じ誤りを返す。
func TestCloudflareRejectedQuery(t *testing.T) {
	long := strings.Repeat("x", 300)
	f := newFakeCloudflare(t, func(cfRequest) (int, string) {
		return http.StatusOK, `{"data":null,"errors":[{"message":"unknown field \"requestHost\" (token ` + cfTestToken + `) ` + long + `"},{"message":"second"}]}`
	})
	cache := NewCloudflareCache(time.Minute, time.Minute, func() time.Time { return cfTestNow })
	for range 2 {
		r, err := newTestCloudflare(f, cache).Report(context.Background(), 30)
		if err == nil {
			t.Fatalf("want an error, got report %+v", r.Period)
		}
		if CloudflareErrorKindOf(err) != CloudflareRejected {
			t.Fatalf("kind = %d, want CloudflareRejected (%v)", CloudflareErrorKindOf(err), err)
		}
		reason := CloudflareErrorReason(err)
		if !strings.HasPrefix(reason, `unknown field "requestHost" (token [redacted]) xxx`) || !strings.HasSuffix(reason, "…") ||
			len([]rune(reason)) != cfReasonMaxRunes+1 {
			t.Errorf("reason = %q", reason)
		}
		if strings.Contains(reason, cfTestToken) || strings.Contains(err.Error(), cfTestToken) {
			t.Errorf("the token leaked: %q / %v", reason, err)
		}
	}
	if n := f.calls.Load(); n != 1 {
		t.Errorf("calls = %d, want 1 (the failure is remembered briefly)", n)
	}
}

// 記事別のパスの問い合わせだけが受ける失敗（認証以外の HTTP 400 などの明示的な拒否・続きを含むページ取得全体の期限切れ）は、
// 記事別の問い合わせだけに覚える。正常なレポートの問い合わせは送り、ダッシュボードを使えるままにする。認証・通信の失敗は
// 今までどおり接続ごとに共有する。
func TestCloudflarePagesOnlyFailuresStayWithPages(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pages  func(req cfRequest) (int, string)
		shared bool
	}{
		{"HTTP 400 on the next page", func(req cfRequest) (int, string) {
			if _, ok := req.Variables["after"]; ok {
				return http.StatusBadRequest, `{"errors":[{"message":"unknown filter requestPath_gt"}]}`
			}
			return pagedPaths(numberedPaths(cloudflarePathPageSize * 2))(req)
		}, false},
		{"HTTP 400 on the first page", func(cfRequest) (int, string) {
			return http.StatusBadRequest, `{"errors":[{"message":"unknown field requestPath"}]}`
		}, false},
		{"HTTP 400 with an auth error", func(cfRequest) (int, string) {
			return http.StatusBadRequest, `{"errors":[{"code":10000,"message":"Authentication error"}]}`
		}, true},
		{"HTTP 502", func(cfRequest) (int, string) { return http.StatusBadGateway, `bad gateway` }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeCloudflare(t, func(req cfRequest) (int, string) {
				if strings.Contains(req.Query, "SorusPages") {
					return tc.pages(req)
				}
				return http.StatusOK, cfReportBody
			})
			cf := newTestCloudflare(f, NewCloudflareCache(CloudflareCacheTTL, CloudflareFailureTTL, func() time.Time { return cfTestNow }))
			if _, _, err := cf.PageViews(context.Background(), 30); err == nil {
				t.Fatal("want an error from pages")
			}
			before := f.calls.Load()
			_, err := cf.Report(context.Background(), 30)
			asked := f.calls.Load() > before
			if tc.shared {
				if err == nil || asked {
					t.Errorf("report: err = %v, asked Cloudflare = %v; want the shared connection failure without asking", err, asked)
				}
				return
			}
			if err != nil || !asked {
				t.Errorf("report after a pages-only failure: err = %v, asked Cloudflare = %v; want a fresh successful report", err, asked)
			}
			// 記事別の失敗は記事別の問い合わせには覚えている（2 分のあいだは送り直さない）。
			before = f.calls.Load()
			if _, _, err := cf.PageViews(context.Background(), 30); err == nil || f.calls.Load() != before {
				t.Errorf("pages again: err = %v, calls %d -> %d; want the remembered failure", err, before, f.calls.Load())
			}
		})
	}

	t.Run("total deadline of all pages", func(t *testing.T) {
		prev := cloudflarePagesTimeout
		cloudflarePagesTimeout = 150 * time.Millisecond
		t.Cleanup(func() { cloudflarePagesTimeout = prev })
		paged := pagedPaths(numberedPaths(cloudflarePathPageSize * 5))
		f := newFakeCloudflare(t, func(req cfRequest) (int, string) {
			if strings.Contains(req.Query, "SorusPages") {
				time.Sleep(60 * time.Millisecond) // 1ページずつは間に合うが、合わせると期限を超える
				return paged(req)
			}
			return http.StatusOK, cfReportBody
		})
		cf := newTestCloudflare(f, NewCloudflareCache(CloudflareCacheTTL, CloudflareFailureTTL, func() time.Time { return cfTestNow }))
		if _, _, err := cf.PageViews(context.Background(), 30); err == nil {
			t.Fatal("want the total deadline to fail pages")
		}
		before := f.calls.Load()
		if _, err := cf.Report(context.Background(), 30); err != nil || f.calls.Load() == before {
			t.Errorf("report after the pages deadline: err = %v, asked Cloudflare = %v", err, f.calls.Load() > before)
		}
	})
}

// 接続テストが覚えた結果を捨てた（Clear）あとで、捨てる前に始まった問い合わせが失敗しても、その失敗は覚えない
// （成功した接続テストの直後に、古い失敗で記事一覧を失敗扱いにしない）。
func TestCloudflareClearDiscardsEarlierRequests(t *testing.T) {
	waiting, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	// 失敗の経路（t.Fatal を含む）でも、待たせている要求を必ず終わらせる（模擬サーバーの Close が待ち続けない）。
	// t.Cleanup は登録の逆順に走るため、newFakeCloudflare の Close より後に登録して先に解放する。
	var first atomic.Bool
	first.Store(true)
	f := newFakeCloudflare(t, func(req cfRequest) (int, string) {
		if first.CompareAndSwap(true, false) {
			close(waiting) // 最初の要求が待ち始めた
			<-release
			return http.StatusBadGateway, `bad gateway`
		}
		if strings.Contains(req.Query, "SorusPages") {
			return http.StatusOK, `{"data":{"viewer":{"accounts":[{"pages":[{"count":3,"dimensions":{"requestPath":"/a"}}]}]}}}`
		}
		return http.StatusOK, cfReportBody
	})
	t.Cleanup(unblock)
	cache := NewCloudflareCache(CloudflareCacheTTL, CloudflareFailureTTL, func() time.Time { return cfTestNow })
	cf := newTestCloudflare(f, cache)
	done := make(chan error, 1)
	go func() {
		_, err := cf.Report(context.Background(), 30)
		done <- err
	}()
	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("the first request never reached Cloudflare")
	}
	cache.Clear() // 接続テスト
	if _, err := cf.Report(context.Background(), 7); err != nil {
		t.Fatalf("connection test: %v", err)
	}
	unblock()
	if err := <-done; err == nil {
		t.Fatal("the earlier request should have failed")
	}
	pages, _, err := cf.PageViews(context.Background(), 30)
	if err != nil || len(pages) != 1 {
		t.Errorf("pages after a successful connection test: %+v, %v; the earlier failure must not be remembered", pages, err)
	}
	if _, err := cf.Report(context.Background(), 30); err != nil {
		t.Errorf("report after a successful connection test: %v", err)
	}
}

// 覚えた結果を確かめて（どちらの鍵にも無い）から問い合わせを始めるまでのあいだに接続テストが Clear して成功しても、
// その前に確かめた要求の失敗は新しい世代に覚えない（確かめたときの世代で照合する）。
func TestCloudflareClearBetweenLookupAndFetch(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	f := newFakeCloudflare(t, func(req cfRequest) (int, string) {
		if fail.Load() {
			return http.StatusBadGateway, `bad gateway`
		}
		if strings.Contains(req.Query, "SorusPages") {
			return http.StatusOK, `{"data":{"viewer":{"accounts":[{"pages":[{"count":3,"dimensions":{"requestPath":"/a"}}]}]}}}`
		}
		return http.StatusOK, cfReportBody
	})
	cache := NewCloudflareCache(CloudflareCacheTTL, CloudflareFailureTTL, func() time.Time { return cfTestNow })
	cf := newTestCloudflare(f, cache)
	var ran atomic.Bool
	prev := cfAfterLookup
	cfAfterLookup = func() {
		if !ran.CompareAndSwap(false, true) {
			return // 接続テスト自身の問い合わせ
		}
		cache.Clear() // 接続テスト（Cloudflare は回復している）
		fail.Store(false)
		if _, err := cf.Report(context.Background(), 7); err != nil {
			t.Errorf("connection test: %v", err)
		}
		fail.Store(true) // 確かめ終えた要求は、この後で失敗を受け取る
	}
	t.Cleanup(func() { cfAfterLookup = prev })

	if _, err := cf.Report(context.Background(), 30); err == nil {
		t.Fatal("the request that looked up before the clear should have failed")
	}
	if !ran.Load() {
		t.Fatal("the hook between the lookup and the fetch did not run")
	}
	fail.Store(false)
	pages, _, err := cf.PageViews(context.Background(), 30)
	if err != nil || len(pages) != 1 {
		t.Errorf("pages after a successful connection test: %+v, %v; the failure of a request that looked up before the clear must not be remembered", pages, err)
	}
}

// 日ごとの範囲で読むとき、ある日の値が null なら、その問い合わせは取得できなかったとする（0 と出さない）。空の配列 [] は
// 1回も読まれなかった日（0）。null は接続の失敗ではないため、記事別の問い合わせには使わない。
func TestCloudflareReportNullDay(t *testing.T) {
	var d1 atomic.Value
	d1.Store("null")
	f := newFakeCloudflare(t, func(req cfRequest) (int, string) {
		if strings.Contains(req.Query, "SorusPages") {
			return http.StatusOK, `{"data":{"viewer":{"accounts":[{"pages":[]}]}}}`
		}
		return http.StatusOK, `{"data":{"viewer":{"accounts":[{"d0":[{"count":4,"sum":{"visits":2}}],"d1":` + d1.Load().(string) +
			`,"previous":[],"pages":[],"referrers":[]}]}},"errors":[]}`
	})
	cf := newTestCloudflare(f, NewCloudflareCache(CloudflareCacheTTL, CloudflareFailureTTL, func() time.Time { return cfTestNow }))
	cf.cfg.Location = time.FixedZone("IST", 5*60*60+30*60)
	if r, err := cf.Report(context.Background(), 2); err == nil || CloudflareErrorKindOf(err) != CloudflareUnavailable {
		t.Errorf("null day: report = %+v, err = %v; want unavailable", r, err)
	}
	before := f.calls.Load()
	if _, _, err := cf.PageViews(context.Background(), 2); err != nil || f.calls.Load() == before {
		t.Errorf("pages after a null day: err = %v; want a fresh query", err)
	}

	d1.Store("[]")
	cf.cfg.Cache = nil
	r, err := cf.Report(context.Background(), 2)
	if err != nil || r.Today != (Totals{}) || r.Yesterday != (Totals{4, 2}) {
		t.Errorf("empty day: report = %+v, err = %v; want 0 today and 4/2 yesterday", r, err)
	}
}

// cfDayAlias は日ごとの範囲の別名1つ（クエリから読んだ別名・始まりと終わりの変数名）。
var cfDayAlias = regexp.MustCompile(`(d\d+): rumPageloadEventsAdaptiveGroups\(limit: 1, filter: \{requestHost: \$host, datetime_geq: \$(\w+), datetime_lt: \$(\w+)\}\)`)

// 時差が1時間単位でないタイムゾーン（+5:30・+5:45）で、現地の午前0時の前後の閲覧を日ごとに分ける。模擬サーバーは各別名の
// 始まり・終わりの変数をクエリから読み、その値（協定世界時）の範囲で数える。各別名の範囲が現地の各日とちょうど一致することも確かめる。
func TestCloudflareReportFractionalZoneMidnight(t *testing.T) {
	for _, zone := range []struct {
		name   string
		offset time.Duration
	}{
		{"UTC+05:30", 5*time.Hour + 30*time.Minute},
		{"UTC+05:45", 5*time.Hour + 45*time.Minute},
	} {
		t.Run(zone.name, func(t *testing.T) {
			loc := time.FixedZone(zone.name, int(zone.offset/time.Second))
			local := func(day, hour, minute, second int) time.Time {
				return time.Date(2026, 11, day, hour, minute, second, 0, loc)
			}
			visits := []struct {
				at      time.Time
				views   int
				visitor int
			}{
				{local(27, 23, 59, 59), 100, 50}, // 期間の前（数えない）
				{local(28, 0, 0, 0), 1, 1},       // 初日の始まり
				{local(28, 23, 59, 59), 2, 1},    // 初日の終わり
				{local(29, 0, 0, 0), 5, 3},       // 今日の始まり（協定世界時では前日）
				{local(29, 0, 1, 0), 7, 4},
				{local(29, 23, 59, 59), 4, 2},
				{local(30, 0, 0, 0), 100, 50}, // 期間の後（数えない）
			}
			type span struct{ from, to string }
			var mu sync.Mutex
			var spans []span
			f := newFakeCloudflare(t, func(req cfRequest) (int, string) {
				var days []string
				mu.Lock()
				spans = spans[:0]
				for _, m := range cfDayAlias.FindAllStringSubmatch(req.Query, -1) {
					from, to := req.Variables[m[2]], req.Variables[m[3]]
					spans = append(spans, span{from, to})
					start, err1 := time.Parse(time.RFC3339, from)
					end, err2 := time.Parse(time.RFC3339, to)
					if err1 != nil || err2 != nil {
						mu.Unlock()
						return http.StatusBadRequest, `{"errors":[{"message":"bad time"}]}`
					}
					views, visitors := 0, 0
					for _, v := range visits {
						if !v.at.Before(start) && v.at.Before(end) {
							views, visitors = views+v.views, visitors+v.visitor
						}
					}
					days = append(days, fmt.Sprintf(`"%s":[{"count":%d,"sum":{"visits":%d}}]`, m[1], views, visitors))
				}
				mu.Unlock()
				return http.StatusOK, `{"data":{"viewer":{"accounts":[{` + strings.Join(days, ",") + `,"previous":[],"pages":[],"referrers":[]}]}}}`
			})
			cf := newTestCloudflare(f, nil)
			cf.cfg.Location = loc
			cf.cfg.Now = func() time.Time { return local(29, 0, 2, 0) } // 現地の午前0時の直後
			r, err := cf.Report(context.Background(), 2)
			if err != nil {
				t.Fatal(err)
			}
			want := []DailyPoint{{"2026-11-28", 3, 2}, {"2026-11-29", 16, 9}}
			if len(r.Daily) != 2 || r.Daily[0] != want[0] || r.Daily[1] != want[1] || r.Today != (Totals{16, 9}) || r.Yesterday != (Totals{3, 2}) {
				t.Errorf("report = %+v, want daily %+v", r, want)
			}
			utc := func(day int) string { return local(day, 0, 0, 0).UTC().Format(time.RFC3339) }
			mu.Lock()
			got := append([]span(nil), spans...)
			mu.Unlock()
			wantSpans := []span{{utc(28), utc(29)}, {utc(29), utc(30)}}
			if len(got) != len(wantSpans) || got[0] != wantSpans[0] || got[1] != wantSpans[1] {
				t.Errorf("day spans sent = %+v, want %+v", got, wantSpans)
			}
		})
	}
}
