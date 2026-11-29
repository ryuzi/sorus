package analytics

// Cloudflare Web Analytics から数字を読む出どころ（SourceCloudflare）。Cloudflare 固有のこと（GraphQL Analytics API の
// データセット・項目・絞り込み・誤りの形）は、すべてこのファイルに閉じ込める。
//
// 未確認（docs/specs/analytics-unify.md §2）: Web Analytics のデータセット名 rumPageloadEventsAdaptiveGroups・項目名・
// siteTag での絞り込み・1回の問い合わせで取れる期間は、公式文書では確かめきれていない。既知の形で実装し、模擬サーバーで
// 試験している。利用者が自分のアカウントで「接続テスト」を押して確かめ、違っていたらここを直す。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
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
	// CloudflareFailureTTL は取得できなかったこと（接続できない・トークンが無効・データが無い）を覚えておく時間。
	// そのあいだ、画面を開くたびに Cloudflare を最大 cloudflareTimeout 待たない。設定の保存・接続テストで捨てる。
	CloudflareFailureTTL = 2 * time.Minute
	// cloudflareTimeout は1回の問い合わせの待ち時間の上限。過ぎたら内蔵の数字に戻す。
	cloudflareTimeout = 10 * time.Second
	// cloudflareMaxResponse は読む応答の大きさの上限。
	cloudflareMaxResponse = 4 << 20
	// cloudflarePathLimit は記事ごとの閲覧数（PageViews）で読むページ（パス）の数の上限。
	cloudflarePathLimit = 1000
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
	// CloudflareNoData は問い合わせは通ったが、このサイト（siteTag）の直近の期間のデータが無い。タグの読み取り
	// （CloudflareSiteTag）が違う、計測タグが公開サイトに入っていない、まだ誰も読んでいない、のどれか。
	CloudflareNoData
)

// CloudflareError は Cloudflare から数字を読めなかったときの誤り。Error() に API トークンは含めない。
type CloudflareError struct {
	Kind CloudflareErrorKind
	// Detail はログ向けの説明（HTTP の状態・Cloudflare の文言）。トークンは伏せてある。
	Detail string
}

func (e *CloudflareError) Error() string {
	kind := "unavailable"
	switch e.Kind {
	case CloudflareAuth:
		kind = "authentication failed"
	case CloudflareNoData:
		kind = "no data for the site"
	}
	if e.Detail == "" {
		return "cloudflare web analytics: " + kind
	}
	return "cloudflare web analytics: " + kind + ": " + e.Detail
}

// CloudflareErrorKindOf は err の理由の種類を返す。CloudflareError でなければ CloudflareUnavailable。
func CloudflareErrorKindOf(err error) CloudflareErrorKind {
	var ce *CloudflareError
	if errors.As(err, &ce) {
		return ce.Kind
	}
	return CloudflareUnavailable
}

// cfBeaconAttr は計測タグの data-cf-beacon 属性（JSON。シングル・ダブルどちらの引用符でもよい）。
var cfBeaconAttr = regexp.MustCompile(`(?is)data-cf-beacon\s*=\s*(?:'([^']*)'|"([^"]*)")`)

// cfSiteTagPattern は siteTag として受け付ける文字（Cloudflare のタグの token は 32 桁の16進数）。形が変わっても動くよう
// 少し広めにし、問い合わせには GraphQL の変数で渡す。
var cfSiteTagPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)

// CloudflareSiteTag は、基本設定に貼られた計測タグが Cloudflare Web Analytics のもの（data-cf-beacon 付きの
// beacon.min.js）なら、その JSON の "token" を返す。違えば ""。
//
// 未確認の対応: Cloudflare の画面が出す計測タグの "token" を、GraphQL の siteTag としてそのまま使う
// （docs/specs/analytics-unify.md §2）。違っていたら、この関数だけを直す。違っていると、接続テストで「データがありません」
// （CloudflareNoData）と出る。
func CloudflareSiteTag(tag string) string {
	m := cfBeaconAttr.FindStringSubmatch(tag)
	if m == nil {
		return ""
	}
	raw := m[1]
	if raw == "" {
		raw = m[2]
	}
	var beacon struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(html.UnescapeString(raw)), &beacon); err != nil {
		return ""
	}
	if token := strings.TrimSpace(beacon.Token); cfSiteTagPattern.MatchString(token) {
		return token
	}
	return ""
}

// CloudflareConfig は Cloudflare Web Analytics の出どころの設定。
type CloudflareConfig struct {
	// APIToken は「アカウント分析の読み取り」を許可した API トークン。AccountID はアカウント ID、SiteTag はサイトの
	// 識別子（CloudflareSiteTag）。
	APIToken, AccountID, SiteTag string
	// Endpoint は GraphQL の URL（空なら CloudflareGraphQLURL）。試験だけが模擬サーバーに差し替える。
	Endpoint string
	// Location は日付を区切るタイムゾーン（nil なら UTC）。Cloudflare の date は協定世界時の暦日のため、そのまま
	// 同じ日付の日として扱う（日本時間では午前9時が区切りになる）。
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
		Date        string `json:"date"`
		RequestPath string `json:"requestPath"`
		RefererHost string `json:"refererHost"`
	} `json:"dimensions"`
}

// cfAccount はアカウントの下で読んだ結果（別名ごと）。
type cfAccount struct {
	Daily     []cfGroup `json:"daily"`
	Previous  []cfGroup `json:"previous"`
	Pages     []cfGroup `json:"pages"`
	Referrers []cfGroup `json:"referrers"`
}

// cfReportQuery は Report の問い合わせ（1回）。今の期間の日ごと（days 件）・前の期間の合計・よく読まれているページ・流入元。
func cfReportQuery(days int) string {
	return fmt.Sprintf(`query SorusReport($account: string, $site: string, $from: Date, $to: Date, $prevFrom: Date, $prevTo: Date) {
  viewer {
    accounts(filter: {accountTag: $account}) {
      daily: rumPageloadEventsAdaptiveGroups(limit: %d, filter: {siteTag: $site, date_geq: $from, date_leq: $to}, orderBy: [date_ASC]) {
        count
        sum { visits }
        dimensions { date }
      }
      previous: rumPageloadEventsAdaptiveGroups(limit: 1, filter: {siteTag: $site, date_geq: $prevFrom, date_leq: $prevTo}) {
        count
        sum { visits }
      }
      pages: rumPageloadEventsAdaptiveGroups(limit: %d, filter: {siteTag: $site, date_geq: $from, date_leq: $to}, orderBy: [count_DESC]) {
        count
        dimensions { requestPath }
      }
      referrers: rumPageloadEventsAdaptiveGroups(limit: %d, filter: {siteTag: $site, date_geq: $from, date_leq: $to}, orderBy: [count_DESC]) {
        count
        dimensions { refererHost }
      }
    }
  }
}`, days, TopLimit, cloudflareReferrerLimit)
}

// cfPagesQuery は PageViews の問い合わせ。今の期間のパスごとの閲覧数（多い順に cloudflarePathLimit 件まで）。
var cfPagesQuery = fmt.Sprintf(`query SorusPages($account: string, $site: string, $from: Date, $to: Date) {
  viewer {
    accounts(filter: {accountTag: $account}) {
      pages: rumPageloadEventsAdaptiveGroups(limit: %d, filter: {siteTag: $site, date_geq: $from, date_leq: $to}, orderBy: [count_DESC]) {
        count
        dimensions { requestPath }
      }
    }
  }
}`, cloudflarePathLimit)

// period は今日を含む直近 days 日の最初と最後の日、その前の days 日の最初と最後の日（"2006-01-02"）を返す。
func (c *Cloudflare) period(days int) (start time.Time, from, to, prevFrom, prevTo string) {
	today := c.cfg.Now().In(c.cfg.Location)
	start = today.AddDate(0, 0, -(days - 1))
	return start, start.Format(time.DateOnly), today.Format(time.DateOnly),
		start.AddDate(0, 0, -days).Format(time.DateOnly), start.AddDate(0, 0, -1).Format(time.DateOnly)
}

// Report は直近 days 日（今日を含む）の数字を返す（SourceCloudflare）。TopPages はパスだけを持つ（記事との照合は画面側）。
// 今の期間に1回も読まれていなければ CloudflareNoData（サイトの識別子の取り違えを、0 の数字として出さないため）。
func (c *Cloudflare) Report(ctx context.Context, days int) (Report, error) {
	days = max(days, 1)
	start, from, to, prevFrom, prevTo := c.period(days)
	return cachedFetch(ctx, c, c.cacheKey("report", days, to), func() (Report, error) {
		acct, err := c.query(ctx, cfReportQuery(days), map[string]any{"account": c.cfg.AccountID, "site": c.cfg.SiteTag,
			"from": from, "to": to, "prevFrom": prevFrom, "prevTo": prevTo})
		if err != nil {
			return Report{}, err
		}
		return c.report(acct, days, start, to)
	})
}

// report は Report の問い合わせの結果を Report にする。start は今の期間の初日、to は今日。
func (c *Cloudflare) report(acct cfAccount, days int, start time.Time, to string) (Report, error) {
	byDate := make(map[string]Totals, len(acct.Daily))
	for _, g := range acct.Daily {
		t := byDate[g.Dimensions.Date]
		byDate[g.Dimensions.Date] = Totals{Views: t.Views + g.Count, Visitors: t.Visitors + g.Sum.Visits}
	}
	r := Report{Source: SourceCloudflare, Daily: make([]DailyPoint, 0, days), TopPages: []PageViews{}, Referrers: []ReferrerViews{}}
	for i := range days {
		d := start.AddDate(0, 0, i).Format(time.DateOnly)
		t := byDate[d]
		r.Daily = append(r.Daily, DailyPoint{Date: d, Views: t.Views, Visitors: t.Visitors})
		r.Period.Views, r.Period.Visitors = r.Period.Views+t.Views, r.Period.Visitors+t.Visitors
	}
	if r.Period.Views == 0 {
		return Report{}, &CloudflareError{Kind: CloudflareNoData}
	}
	for _, g := range acct.Previous {
		r.PrevPeriod.Views, r.PrevPeriod.Visitors = r.PrevPeriod.Views+g.Count, r.PrevPeriod.Visitors+g.Sum.Visits
	}
	r.Today = byDate[to]
	if days > 1 {
		r.Yesterday = byDate[r.Daily[days-2].Date]
	}
	for _, g := range acct.Pages {
		if g.Dimensions.RequestPath != "" && len(r.TopPages) < TopLimit {
			r.TopPages = append(r.TopPages, PageViews{Path: g.Dimensions.RequestPath, Views: g.Count})
		}
	}
	r.Referrers = c.referrers(acct.Referrers)
	return r, nil
}

// PageViews は直近 days 日（今日を含む）のパスごとの閲覧数を、多い順に返す（最大 cloudflarePathLimit 件）。
// 今の期間に1回も読まれていなければ CloudflareNoData（Report と同じ判定。画面ごとに出どころが食い違わないため）。
func (c *Cloudflare) PageViews(ctx context.Context, days int) ([]PageViews, error) {
	days = max(days, 1)
	_, from, to, _, _ := c.period(days)
	return cachedFetch(ctx, c, c.cacheKey("pages", days, to), func() ([]PageViews, error) {
		acct, err := c.query(ctx, cfPagesQuery, map[string]any{"account": c.cfg.AccountID, "site": c.cfg.SiteTag, "from": from, "to": to})
		if err != nil {
			return nil, err
		}
		pages := make([]PageViews, 0, len(acct.Pages))
		for _, g := range acct.Pages {
			if g.Dimensions.RequestPath != "" && g.Count > 0 {
				pages = append(pages, PageViews{Path: g.Dimensions.RequestPath, Views: g.Count})
			}
		}
		if len(pages) == 0 {
			return nil, &CloudflareError{Kind: CloudflareNoData}
		}
		return pages, nil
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
	fail := func(kind CloudflareErrorKind, format string, args ...any) (cfAccount, error) {
		detail := fmt.Sprintf(format, args...)
		if c.cfg.APIToken != "" {
			detail = strings.ReplaceAll(detail, c.cfg.APIToken, "[redacted]")
		}
		return cfAccount{}, &CloudflareError{Kind: kind, Detail: detail}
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
		kind := CloudflareUnavailable
		if cfErrorsAreAuth(out.Errors) {
			kind = CloudflareAuth
		}
		return fail(kind, "GraphQL%s", describeCFErrors(out.Errors))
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

// cacheKey は結果を覚えておく鍵。アカウント・サイト・日数・問い合わせの種類・今日の日付に、問い合わせ先と API トークン
// の指紋（トークンそのものは持たない）を加え、トークンを替えたら覚えた結果を使わない。
func (c *Cloudflare) cacheKey(kind string, days int, today string) string {
	sum := sha256.Sum256([]byte(c.cfg.APIToken))
	return strings.Join([]string{c.cfg.Endpoint, hex.EncodeToString(sum[:8]), c.cfg.AccountID, c.cfg.SiteTag,
		fmt.Sprint(days), kind, today}, "\x00")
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
