package analytics

// Cloudflare Web Analytics から数字を読む出どころ（SourceCloudflare）。Cloudflare 固有のこと（GraphQL Analytics API の
// データセット・項目・絞り込み・誤りの形）は、すべてこのファイルに閉じ込める。
//
// どのサイトの数字か: 公開サイトのホスト名（基本設定の「公開サイトURL」）で絞る。計測タグ（beacon）の "token" は、
// Cloudflare の画面の siteTag とは別の値だった（2026-11-29、実アカウントで確認）ため使わない。計測タグを貼らなくても
// Cloudflare が自動で測れるため、この機能は計測タグに頼らない。
//
// 未確認（docs/specs/analytics-unify.md §2）: Web Analytics のデータセット名 rumPageloadEventsAdaptiveGroups・項目名・
// ホスト名で絞る項目名（cfHostFilterField）・1回の問い合わせで取れる期間は、公式文書では確かめきれていない。既知の形で
// 実装し、模擬サーバーで試験している。利用者が自分のアカウントで「接続テスト」を押して確かめ、違っていたらここを直す
// （項目名が違えば GraphQL の誤り（CloudflareRejected）として理由を出し、0 とは出さない）。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// CloudflareGraphQLURL は Cloudflare の GraphQL Analytics API。
	CloudflareGraphQLURL = "https://api.cloudflare.com/client/v4/graphql"
	// CloudflareCacheTTL は取得した数字を覚えておく時間。画面を開くたびに Cloudflare へ問い合わせない。
	CloudflareCacheTTL = 10 * time.Minute
	// CloudflareFailureTTL は取得できなかったこと（接続できない・トークンが無効）を覚えておく時間。
	// そのあいだ、画面を開くたびに Cloudflare を最大 cloudflareTimeout 待たない。設定の保存・接続テストで捨てる。
	CloudflareFailureTTL = 2 * time.Minute
	// cloudflareTimeout は1回の問い合わせの待ち時間の上限。過ぎたら内蔵の数字に戻す。
	cloudflareTimeout = 10 * time.Second
	// cloudflareMaxResponse は読む応答の大きさの上限。
	cloudflareMaxResponse = 4 << 20
	// cloudflarePathPageSize は記事ごとの閲覧数（PageViews）で1回の問い合わせで読むパスの数。残りは続きから読む。
	cloudflarePathPageSize = 1000
	// cloudflarePathPages は PageViews で続きを読む回数の上限。読みきれなければ complete=false（0 と誤って出さない）。
	cloudflarePathPages = 10
	// cloudflarePagesTimeout は PageViews の問い合わせ全体（続きを含む）の待ち時間の上限。
	cloudflarePagesTimeout = 20 * time.Second
	// cloudflareReferrerLimit は流入元で読む件数。自分のサイト・空を「直接」にまとめても TopLimit 件残るよう多めに読む。
	cloudflareReferrerLimit = TopLimit * 2
)

// CloudflareErrorKind は Cloudflare から数字を読めなかった理由の種類。画面の1行（i18n のキー）は呼び出し側が決める。
type CloudflareErrorKind int

const (
	// CloudflareUnavailable は接続できない・時間切れ・Cloudflare 側の誤り・応答を読めない。
	CloudflareUnavailable CloudflareErrorKind = iota
	// CloudflareAuth は API トークンが無効・期限切れ・権限（アカウント分析の読み取り）が無い、またはアカウント ID が違う。
	CloudflareAuth
	// CloudflareRejected は接続・認証はできたが、Cloudflare が問い合わせを受け付けなかった（GraphQL の誤り。未確認の
	// 項目名が違っていたときなど）。Reason にその短い理由がある。
	CloudflareRejected
)

// CloudflareError は Cloudflare から数字を読めなかったときの誤り。Error() に API トークンは含めない。
type CloudflareError struct {
	Kind CloudflareErrorKind
	// Detail はログ向けの説明（HTTP の状態・Cloudflare の文言）。トークンは伏せてある。
	Detail string
	// Reason は CloudflareRejected のとき、画面に出せる短い理由（Cloudflare の最初の誤りの文言。トークンは伏せてある）。
	Reason string
}

func (e *CloudflareError) Error() string {
	kind := "unavailable"
	switch e.Kind {
	case CloudflareAuth:
		kind = "authentication failed"
	case CloudflareRejected:
		kind = "query rejected"
	}
	if e.Detail == "" {
		return "cloudflare web analytics: " + kind
	}
	return "cloudflare web analytics: " + kind + ": " + e.Detail
}

// CloudflareErrorReason は err が CloudflareRejected なら、画面に出せる短い理由を返す。無ければ ""。
func CloudflareErrorReason(err error) string {
	var ce *CloudflareError
	if errors.As(err, &ce) {
		return ce.Reason
	}
	return ""
}

// cfReasonMaxRunes は画面に出す理由（CloudflareError.Reason）の長さの上限（文字数）。
const cfReasonMaxRunes = 120

// CloudflareErrorKindOf は err の理由の種類を返す。CloudflareError でなければ CloudflareUnavailable。
func CloudflareErrorKindOf(err error) CloudflareErrorKind {
	var ce *CloudflareError
	if errors.As(err, &ce) {
		return ce.Kind
	}
	return CloudflareUnavailable
}

// cfHostFilterField は、公開サイトのホスト名で絞る rumPageloadEventsAdaptiveGroups の filter の項目名。未確認の名前
// （§2）。違っていたら、この1行だけを直す。
const cfHostFilterField = "requestHost"

// CloudflareHost は公開サイトの URL（基本設定の「公開サイトURL」）から、数字を読むホスト名を返す。小文字にし、ポートは
// 除く（www は除かない。Cloudflare には読まれたホスト名のまま記録されるため）。URL が空・読めなければ ""。
func CloudflareHost(siteURL string) string {
	siteURL = strings.TrimSpace(siteURL)
	if siteURL == "" {
		return ""
	}
	if !strings.Contains(siteURL, "://") {
		siteURL = "https://" + siteURL
	}
	u, err := url.Parse(siteURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

// CloudflareConfig は Cloudflare Web Analytics の出どころの設定。
type CloudflareConfig struct {
	// APIToken は「アカウント分析の読み取り」を許可した API トークン。AccountID はアカウント ID。Host は数字を読む
	// 公開サイトのホスト名（小文字・ポートなし。CloudflareHost）。
	APIToken, AccountID, Host string
	// Endpoint は GraphQL の URL（空なら CloudflareGraphQLURL）。試験だけが模擬サーバーに差し替える。
	Endpoint string
	// Location は日付を区切るタイムゾーン（nil なら UTC）。1時間ごとの数字を、このタイムゾーンの午前0時で日に分ける
	// （内蔵の集計と同じ区切り）。
	Location *time.Location
	// SelfHosts は自分のサイトのホスト名。そこからの移動は流入元を「直接」にする（内蔵の集計と同じ）。
	SelfHosts []string
	// Client は問い合わせに使う HTTP クライアント（nil なら 10 秒で打ち切る既定のもの）。
	Client *http.Client
	// Cache は結果（取得できなかったことを含む）を覚えておく場所（nil なら覚えない）。
	Cache *CloudflareCache
	// Now は今の時刻（nil なら time.Now）。
	Now func() time.Time
}

// Cloudflare は Cloudflare Web Analytics の数字を GraphQL Analytics API から読む。標準ライブラリの net/http だけを使う。
// 記事ごとの閲覧数はパスでしか分からないため、記事との照合は呼び出し側が PageViews の結果で行う。
type Cloudflare struct{ cfg CloudflareConfig }

// NewCloudflare は cfg で読む Cloudflare を返す。
func NewCloudflare(cfg CloudflareConfig) *Cloudflare {
	if cfg.Endpoint == "" {
		cfg.Endpoint = CloudflareGraphQLURL
	}
	if cfg.Location == nil {
		cfg.Location = time.UTC
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: cloudflareTimeout}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Cloudflare{cfg: cfg}
}

// cfGroup は rumPageloadEventsAdaptiveGroups の1行。count がページの読み込み（PV）、sum.visits が訪問。
type cfGroup struct {
	Count int64 `json:"count"`
	Sum   struct {
		Visits int64 `json:"visits"`
	} `json:"sum"`
	Dimensions struct {
		// DatetimeHour は1時間ごとの区切りの始まり（RFC 3339・協定世界時）。未確認の項目名（§2）。
		DatetimeHour string `json:"datetimeHour"`
		RequestPath  string `json:"requestPath"`
		RefererHost  string `json:"refererHost"`
	} `json:"dimensions"`
}

// cfAccount はアカウントの下で読んだ結果（別名ごと）。
type cfAccount struct {
	Hourly    []cfGroup `json:"hourly"`
	Previous  []cfGroup `json:"previous"`
	Pages     []cfGroup `json:"pages"`
	Referrers []cfGroup `json:"referrers"`
}

// cfReportQuery は Report の問い合わせ（1回）。今の期間の1時間ごと（hours 件。サイトのタイムゾーンの日付にまとめる）・
// 前の期間の合計・よく読まれているページ・流入元。期間は datetime の範囲 [$from, $to)（協定世界時の時刻）で絞る。
// 未確認（§2）: datetimeHour・datetime_geq・datetime_lt・Time 型。違っていたら、ここだけを直す。
func cfReportQuery(hours int) string {
	return fmt.Sprintf(`query SorusReport($account: string, $host: string, $from: Time, $to: Time, $prevFrom: Time) {
  viewer {
    accounts(filter: {accountTag: $account}) {
      hourly: rumPageloadEventsAdaptiveGroups(limit: %[2]d, filter: {%[1]s: $host, datetime_geq: $from, datetime_lt: $to}, orderBy: [datetimeHour_ASC]) {
        count
        sum { visits }
        dimensions { datetimeHour }
      }
      previous: rumPageloadEventsAdaptiveGroups(limit: 1, filter: {%[1]s: $host, datetime_geq: $prevFrom, datetime_lt: $from}) {
        count
        sum { visits }
      }
      pages: rumPageloadEventsAdaptiveGroups(limit: %[3]d, filter: {%[1]s: $host, datetime_geq: $from, datetime_lt: $to}, orderBy: [count_DESC]) {
        count
        dimensions { requestPath }
      }
      referrers: rumPageloadEventsAdaptiveGroups(limit: %[4]d, filter: {%[1]s: $host, datetime_geq: $from, datetime_lt: $to}, orderBy: [count_DESC]) {
        count
        dimensions { refererHost }
      }
    }
  }
}`, cfHostFilterField, hours, TopLimit, cloudflareReferrerLimit)
}

// cfPagesQuery は PageViews の問い合わせ。今の期間のパスごとの閲覧数を、パスの順に cloudflarePathPageSize 件ずつ読む。
// after が true なら、続き（$after より後のパス。filter の requestPath_gt）を読む。未確認（§2）: requestPath_gt と
// requestPath_ASC。最初の1回は続きの絞り込みを使わない（パスが少ないサイトは未確認の形に頼らない）。
func cfPagesQuery(after bool) string {
	vars, filter := "", ""
	if after {
		vars, filter = ", $after: string", ", requestPath_gt: $after"
	}
	return fmt.Sprintf(`query SorusPages($account: string, $host: string, $from: Time, $to: Time%[2]s) {
  viewer {
    accounts(filter: {accountTag: $account}) {
      pages: rumPageloadEventsAdaptiveGroups(limit: %[3]d, filter: {%[1]s: $host, datetime_geq: $from, datetime_lt: $to%[4]s}, orderBy: [requestPath_ASC]) {
        count
        dimensions { requestPath }
      }
    }
  }
}`, cfHostFilterField, vars, cloudflarePathPageSize, filter)
}

// cfPeriod は問い合わせる期間。境目はサイトのタイムゾーンの午前0時（問い合わせには協定世界時の時刻で送る）。
type cfPeriod struct {
	// days は今の期間の日付（"2006-01-02"・古い順）。
	days []string
	// 今の期間は [from, to)、前の期間は [prevFrom, from)。
	from, to, prevFrom time.Time
}

// period は今日を含む直近 days 日と、その前の days 日を返す。
func (c *Cloudflare) period(days int) cfPeriod {
	loc := c.cfg.Location
	y, m, d := c.cfg.Now().In(loc).Date()
	midnight := func(offset int) time.Time { return time.Date(y, m, d+offset, 0, 0, 0, 0, loc) }
	p := cfPeriod{from: midnight(-(days - 1)), to: midnight(1), prevFrom: midnight(-(2*days - 1))}
	for i := range days {
		p.days = append(p.days, midnight(i-(days-1)).Format(time.DateOnly))
	}
	return p
}

// hours は今の期間にかかる1時間の区切り（協定世界時）の数。タイムゾーンの時差が1時間単位でなければ1つ多い。
func (p cfPeriod) hours() int {
	first := p.from.Truncate(time.Hour)
	return int((p.to.Sub(first) + time.Hour - 1) / time.Hour)
}

// vars は問い合わせの変数（期間は協定世界時の RFC 3339）。
func (c *Cloudflare) vars(p cfPeriod) map[string]any {
	return map[string]any{"account": c.cfg.AccountID, "host": c.cfg.Host,
		"from": p.from.UTC().Format(time.RFC3339), "to": p.to.UTC().Format(time.RFC3339)}
}

// Report は直近 days 日（今日を含む）の数字を返す（SourceCloudflare）。TopPages はパスだけを持つ（記事との照合は画面側）。
// 問い合わせが通れば、1回も読まれていなくても 0 の数字を返す（D1。データが無いことの診断は接続テストだけが行う）。
func (c *Cloudflare) Report(ctx context.Context, days int) (Report, error) {
	days = max(days, 1)
	p := c.period(days)
	return cachedFetch(ctx, c, c.cacheKey("report", p), func() (Report, error) {
		vars := c.vars(p)
		vars["prevFrom"] = p.prevFrom.UTC().Format(time.RFC3339)
		acct, err := c.query(ctx, cfReportQuery(p.hours()), vars)
		if err != nil {
			return Report{}, err
		}
		return c.report(acct, p)
	})
}

// report は Report の問い合わせの結果を Report にする。1時間ごとの数字を、サイトのタイムゾーンの日付にまとめる。
func (c *Cloudflare) report(acct cfAccount, p cfPeriod) (Report, error) {
	byDate := make(map[string]Totals, len(p.days))
	for _, g := range acct.Hourly {
		at, err := time.Parse(time.RFC3339, g.Dimensions.DatetimeHour)
		if err != nil {
			return Report{}, &CloudflareError{Kind: CloudflareUnavailable, Detail: fmt.Sprintf("unexpected datetimeHour %q", g.Dimensions.DatetimeHour)}
		}
		// 時差が1時間単位でないタイムゾーンでは、最初の区切りが期間の始まりより前になる（中身は始まり以降）。
		if at.Before(p.from) {
			at = p.from
		}
		d := at.In(c.cfg.Location).Format(time.DateOnly)
		t := byDate[d]
		byDate[d] = Totals{Views: t.Views + g.Count, Visitors: t.Visitors + g.Sum.Visits}
	}
	days := len(p.days)
	r := Report{Source: SourceCloudflare, Daily: make([]DailyPoint, 0, days), TopPages: []PageViews{}, Referrers: []ReferrerViews{}}
	for _, d := range p.days {
		t := byDate[d]
		r.Daily = append(r.Daily, DailyPoint{Date: d, Views: t.Views, Visitors: t.Visitors})
		r.Period.Views, r.Period.Visitors = r.Period.Views+t.Views, r.Period.Visitors+t.Visitors
	}
	for _, g := range acct.Previous {
		r.PrevPeriod.Views, r.PrevPeriod.Visitors = r.PrevPeriod.Views+g.Count, r.PrevPeriod.Visitors+g.Sum.Visits
	}
	r.Today = byDate[p.days[days-1]]
	if days > 1 {
		r.Yesterday = byDate[p.days[days-2]]
	}
	for _, g := range acct.Pages {
		if g.Dimensions.RequestPath != "" && len(r.TopPages) < TopLimit {
			r.TopPages = append(r.TopPages, PageViews{Path: g.Dimensions.RequestPath, Views: g.Count})
		}
	}
	r.Referrers = c.referrers(acct.Referrers)
	return r, nil
}

// cfPages は PageViews の結果（覚えておく形）。
type cfPages struct {
	pages    []PageViews
	complete bool
}

// PageViews は直近 days 日（今日を含む）のパスごとの閲覧数を、多い順にすべて返す。1回も読まれていなければ空（誤りでは
// ない）。complete が false なら、パスが多すぎて読みきれなかった（cloudflarePathPages 回読んでも続きがある）。その
// pages は一部だけのため、記事ごとの数字に使うと読みきれなかった記事を 0 と誤って出す。
func (c *Cloudflare) PageViews(ctx context.Context, days int) (pages []PageViews, complete bool, err error) {
	days = max(days, 1)
	p := c.period(days)
	res, err := cachedFetch(ctx, c, c.cacheKey("pages", p), func() (cfPages, error) { return c.fetchPages(ctx, p) })
	return res.pages, res.complete, err
}

// fetchPages はパスの順に cloudflarePathPageSize 件ずつ、続き（最後に読んだパスより後）を読む。
func (c *Cloudflare) fetchPages(ctx context.Context, p cfPeriod) (cfPages, error) {
	ctx, cancel := context.WithTimeout(ctx, cloudflarePagesTimeout)
	defer cancel()
	vars := c.vars(p)
	seen := map[string]bool{}
	out := []PageViews{}
	for page := range cloudflarePathPages {
		if page > 0 {
			vars["after"] = out[len(out)-1].Path
		}
		acct, err := c.query(ctx, cfPagesQuery(page > 0), vars)
		if err != nil {
			return cfPages{}, err
		}
		for _, g := range acct.Pages {
			path := g.Dimensions.RequestPath
			if seen[path] {
				// 続きの絞り込みが効いていない（同じパスがまた返った）。数え直しで多く出さないよう、取得できなかったとする。
				return cfPages{}, &CloudflareError{Kind: CloudflareUnavailable, Detail: "the next page repeated a path"}
			}
			seen[path] = true
			if path != "" && g.Count > 0 {
				out = append(out, PageViews{Path: path, Views: g.Count})
			}
		}
		if len(acct.Pages) < cloudflarePathPageSize || len(out) == 0 {
			sortPageViews(out)
			return cfPages{pages: out, complete: true}, nil
		}
	}
	sortPageViews(out)
	return cfPages{pages: out, complete: false}, nil
}

// sortPageViews は閲覧数の多い順（同じならパスの順）に並べる。
func sortPageViews(pages []PageViews) {
	sort.Slice(pages, func(i, j int) bool {
		if pages[i].Views != pages[j].Views {
			return pages[i].Views > pages[j].Views
		}
		return pages[i].Path < pages[j].Path
	})
}

// cachedFetch は key で覚えた結果があればそれを返し（取得できなかったことも、覚えているあいだはそのまま返す）、無ければ
// fetch で読んで覚える。読めた結果は CloudflareCacheTTL、取得できなかったことは CloudflareFailureTTL だけ覚える。
// 呼び出し側が要求をやめた（ctx が終わった）ための失敗は、Cloudflare の状態ではないため覚えない。
func cachedFetch[T any](ctx context.Context, c *Cloudflare, key string, fetch func() (T, error)) (T, error) {
	if v, err, ok := c.cfg.Cache.get(key); ok {
		if err != nil {
			var zero T
			return zero, err
		}
		return v.(T), nil
	}
	v, err := fetch()
	switch {
	case err == nil:
		c.cfg.Cache.put(key, v, nil)
	case ctx.Err() == nil:
		c.cfg.Cache.put(key, nil, err)
	}
	return v, err
}

// referrers は流入元のホスト名を内蔵の集計と同じ規則（ReferrerHost）で整え、空・自分のサイト・この PC は「直接」（""）に
// まとめて、多い順に最大 TopLimit 件返す。
func (c *Cloudflare) referrers(groups []cfGroup) []ReferrerViews {
	byHost := map[string]int64{}
	for _, g := range groups {
		host := ""
		if h := strings.TrimSpace(g.Dimensions.RefererHost); h != "" {
			host = ReferrerHost("https://"+h+"/", c.cfg.SelfHosts...)
		}
		byHost[host] += g.Count
	}
	out := make([]ReferrerViews, 0, len(byHost))
	for host, views := range byHost {
		if views > 0 {
			out = append(out, ReferrerViews{Host: host, Views: views})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Views != out[j].Views {
			return out[i].Views > out[j].Views
		}
		return out[i].Host < out[j].Host
	})
	if len(out) > TopLimit {
		out = out[:TopLimit]
	}
	return out
}

// cfResponse は GraphQL の応答。data.viewer.accounts は accountTag で絞った1件。
type cfResponse struct {
	Data struct {
		Viewer struct {
			Accounts []cfAccount `json:"accounts"`
		} `json:"viewer"`
	} `json:"data"`
	Errors []cfAPIError `json:"errors"`
}

// cfAPIError は GraphQL・REST どちらの誤りの形も受ける（message と、REST の code）。
type cfAPIError struct {
	Message string `json:"message"`
	Code    int    `json:"code"`
}

// cfAuthErrorCodes は Cloudflare の REST の形の誤りで、トークン・権限の問題を表す code（Invalid request headers・
// Invalid format for Authorization header・Authentication error・Unauthorized など）。
var cfAuthErrorCodes = map[int]bool{6003: true, 6111: true, 9106: true, 9109: true, 10000: true, 10001: true}

// cfAuthWords は誤りの文言のうち、トークン・権限・アカウントの問題を表す語（小文字）。
var cfAuthWords = []string{"auth", "permission", "forbidden", "not authorized", "unauthorized", "access denied", "does not have access"}

// query は問い合わせを1回送り、アカウントの結果を返す。誤りは CloudflareError（Detail のトークンは伏せる）。
func (c *Cloudflare) query(ctx context.Context, query string, vars map[string]any) (cfAccount, error) {
	redact := func(s string) string {
		if c.cfg.APIToken != "" {
			s = strings.ReplaceAll(s, c.cfg.APIToken, "[redacted]")
		}
		return s
	}
	fail := func(kind CloudflareErrorKind, format string, args ...any) (cfAccount, error) {
		return cfAccount{}, &CloudflareError{Kind: kind, Detail: redact(fmt.Sprintf(format, args...))}
	}
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return fail(CloudflareUnavailable, "encode query: %v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, cloudflareTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Endpoint, bytes.NewReader(body))
	if err != nil {
		return fail(CloudflareUnavailable, "build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	res, err := c.cfg.Client.Do(req)
	if err != nil {
		return fail(CloudflareUnavailable, "request: %v", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, cloudflareMaxResponse+1))
	if err != nil {
		return fail(CloudflareUnavailable, "read response: %v", err)
	}
	if len(raw) > cloudflareMaxResponse {
		return fail(CloudflareUnavailable, "response too large")
	}
	var out cfResponse
	decodeErr := json.Unmarshal(raw, &out)
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return fail(CloudflareAuth, "HTTP %d%s", res.StatusCode, describeCFErrors(out.Errors))
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		kind := CloudflareUnavailable
		if cfErrorsAreAuth(out.Errors) {
			kind = CloudflareAuth
		}
		return fail(kind, "HTTP %d%s", res.StatusCode, describeCFErrors(out.Errors))
	}
	if decodeErr != nil {
		return fail(CloudflareUnavailable, "decode response: %v", decodeErr)
	}
	if len(out.Errors) > 0 {
		if cfErrorsAreAuth(out.Errors) {
			return fail(CloudflareAuth, "GraphQL%s", describeCFErrors(out.Errors))
		}
		// 接続・認証はできたのに受け付けられなかった（未確認の項目名が違っていたときなど）。0 とは出さず、理由を短く伝える。
		return cfAccount{}, &CloudflareError{Kind: CloudflareRejected, Detail: redact("GraphQL" + describeCFErrors(out.Errors)),
			Reason: shortenRunes(redact(strings.TrimSpace(out.Errors[0].Message)), cfReasonMaxRunes)}
	}
	// accountTag で絞ったアカウントが返らなければ、アカウント ID が違うか、トークンにそのアカウントを読む権限が無い。
	if len(out.Data.Viewer.Accounts) == 0 {
		return fail(CloudflareAuth, "the account is not visible to the token")
	}
	return out.Data.Viewer.Accounts[0], nil
}

// cfErrorsAreAuth は誤りがトークン・権限・アカウントの問題か。
func cfErrorsAreAuth(errs []cfAPIError) bool {
	for _, e := range errs {
		if cfAuthErrorCodes[e.Code] {
			return true
		}
		msg := strings.ToLower(e.Message)
		for _, w := range cfAuthWords {
			if strings.Contains(msg, w) {
				return true
			}
		}
	}
	return false
}

// shortenRunes は s を最大 n 文字にする（切ったら末尾に …）。
func shortenRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// describeCFErrors はログ向けに誤りの文言をまとめる（長すぎるものは切る）。
func describeCFErrors(errs []cfAPIError) string {
	var b strings.Builder
	for i, e := range errs {
		if i == 3 {
			b.WriteString("; ...")
			break
		}
		msg := e.Message
		if len(msg) > 200 {
			msg = msg[:200] + "..."
		}
		if e.Code != 0 {
			fmt.Fprintf(&b, "; %d %s", e.Code, msg)
		} else {
			fmt.Fprintf(&b, "; %s", msg)
		}
	}
	return b.String()
}

// cacheKey は結果を覚えておく鍵。アカウント・ホスト名・問い合わせの種類・期間（タイムゾーンと今日を含む）に、問い合わせ先と
// API トークンの指紋（トークンそのものは持たない）を加え、トークンを替えたら覚えた結果を使わない。
func (c *Cloudflare) cacheKey(kind string, p cfPeriod) string {
	sum := sha256.Sum256([]byte(c.cfg.APIToken))
	return strings.Join([]string{c.cfg.Endpoint, hex.EncodeToString(sum[:8]), c.cfg.AccountID, c.cfg.Host,
		kind, p.from.UTC().Format(time.RFC3339), p.to.UTC().Format(time.RFC3339)}, "\x00")
}

// CloudflareCache は Cloudflare から読んだ結果を決まった時間だけ覚えておく。読めた結果は ttl、取得できなかったこと
// （誤り）は failureTTL。複数の要求から同時に使える。零値は使えない（NewCloudflareCache で作る）。nil の
// CloudflareCache は何も覚えない。
type CloudflareCache struct {
	mu              sync.Mutex
	ttl, failureTTL time.Duration
	now             func() time.Time
	entries         map[string]cfCacheEntry
}

// cfCacheEntry は覚えた結果。err があれば取得できなかったことを覚えている。
type cfCacheEntry struct {
	value   any
	err     error
	expires time.Time
}

// NewCloudflareCache は、読めた結果を ttl、取得できなかったことを failureTTL だけ覚えておく CloudflareCache を返す。
// now が nil なら time.Now。
func NewCloudflareCache(ttl, failureTTL time.Duration, now func() time.Time) *CloudflareCache {
	if now == nil {
		now = time.Now
	}
	return &CloudflareCache{ttl: ttl, failureTTL: failureTTL, now: now, entries: map[string]cfCacheEntry{}}
}

// Clear は覚えた結果（取得できなかったことを含む）をすべて捨てる（設定を保存したとき・接続テストの前）。
func (c *CloudflareCache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.entries)
}

// get は key で覚えた結果を返す。取得できなかったことを覚えていれば err がその誤り。覚えていない・時間切れなら ok=false。
func (c *CloudflareCache) get(key string) (value any, err error, ok bool) {
	if c == nil {
		return nil, nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, found := c.entries[key]
	if !found || !c.now().Before(e.expires) {
		delete(c.entries, key)
		return nil, nil, false
	}
	return e.value, e.err, true
}

// put は key の結果を覚える。err が nil なら value を ttl、そうでなければ err を failureTTL だけ覚える。
func (c *CloudflareCache) put(key string, value any, err error) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for k, e := range c.entries {
		if !now.Before(e.expires) {
			delete(c.entries, k)
		}
	}
	ttl := c.ttl
	if err != nil {
		value, ttl = nil, c.failureTTL
	}
	c.entries[key] = cfCacheEntry{value: value, err: err, expires: now.Add(ttl)}
}
