package server

// 公開サーバーが数えた読者の数字を、つないだ PC の sorus に出す（docs/specs/analytics-unify.md §6 Q1・SourceRemote）。
// デスクトップ版は読者の訪問を受け取れない（builtinAnalyticsMeasurable）が、公開サーバー（--public-only）は公開サイトを
// 配信して自分で数えている。公開サーバーが同期 API の server_info で analytics を示していれば、外部の出どころの1つとして
// （Cloudflare Web Analytics の次に）同期 API の analytics_report で数字を読む（handlers_sync_analytics.go）。
// server_info を確かめるのは、この出どころの数字を読むとき（前の出どころで取得できなかったとき）だけ。出どころの候補を
// 並べるときは公開サーバーに問い合わせない（Cloudflare から取得できる画面を、応答しない公開サーバーで待たせない）。
//
// 通信は公開サーバー連携の部品（callRemote: HTTP クライアント・トークン・転送を追わない・429 の待ち・応答の大きさの上限）を
// そのまま使う。記事はスラッグで照合する（PC と公開サーバーで記事 ID が違うため。原則「参照はスラッグ」）。
//
// 覚えておく時間（メモリ）: 読んだ数字は 10 分、取得できなかったこと（接続できない・招待が認められないなど）は 2 分。
// 公開サーバーが読み出しに対応しているかは、対応していれば 1 日、対応していなければ 5 分（公開サーバーを更新したら、その
// うちに出る）。鍵は接続先（同期 API の URL とトークン。remoteProbeKey）ごとのため、公開サーバーの接続を変える・参加し
// 直すと前の結果は使わない。照合する PC の記事は覚えず、毎回読む（取り込んだばかりの記事にもすぐ数字が付く）。

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"sorus/internal/analytics"
)

// analyticsLabelRemote は公開サーバーの数字を出すときの出どころの1行の i18n キー。
const analyticsLabelRemote = "analytics_source_remote"

// 公開サーバーの数字が取得できなかった理由の i18n キー（analyticsNoticeError）。
const (
	// analyticsNoticeRemoteFailed は接続できない・時間切れ・公開サーバーの誤り・応答を読めない。
	analyticsNoticeRemoteFailed = "analytics_notice_remote_failed"
	// analyticsNoticeRemoteAuth は招待が認められない（期限切れ・取り消し済み・別の公開サーバーの招待）。
	analyticsNoticeRemoteAuth = "analytics_notice_remote_auth"
	// analyticsNoticeRemotePermission は招待のロール（ライター）では数字を読めない（編集者・管理者の招待が要る）。
	analyticsNoticeRemotePermission = "analytics_notice_remote_permission"
)

const (
	// remoteAnalyticsTTL は公開サーバーから読んだ数字を覚えておく時間。画面を開くたびに公開サーバーへ問い合わせない。
	remoteAnalyticsTTL = 10 * time.Minute
	// remoteAnalyticsFailureTTL は取得できなかったことを覚えておく時間。そのあいだ、画面を開くたびに公開サーバーを最大
	// remoteAnalyticsTimeout 待たない。
	remoteAnalyticsFailureTTL = 2 * time.Minute
	// remoteAnalyticsSupportedTTL・remoteAnalyticsRecheck は、公開サーバーが読み出しに対応している・いないと分かった
	// 結果を覚えておく時間。
	remoteAnalyticsSupportedTTL = 24 * time.Hour
	remoteAnalyticsRecheck      = 5 * time.Minute
	// remoteAnalyticsTimeout は公開サーバーへの1回の問い合わせの制限時間。ダッシュボードの表示を長く待たせない。
	remoteAnalyticsTimeout = 10 * time.Second
)

// remoteAnalyticsCache は公開サーバーから読んだ結果（取得できなかったことを含む）を、決まった時間だけ覚えておく。
// 鍵に接続先（remoteProbeKey）を含むため、同じプロセスの複数のサイトで共有してよい。時刻は clockNow（試験で進められる）。
var remoteAnalyticsCache = struct {
	sync.Mutex
	m map[string]remoteAnalyticsEntry
}{m: map[string]remoteAnalyticsEntry{}}

// remoteAnalyticsEntry は覚えた結果。err があれば取得できなかったことを覚えている。
type remoteAnalyticsEntry struct {
	value   any
	err     error
	expires time.Time
}

// remoteAnalyticsCached は key で覚えた結果を返す。覚えていない・時間切れなら ok=false。
func remoteAnalyticsCached(key string) (value any, err error, ok bool) {
	remoteAnalyticsCache.Lock()
	defer remoteAnalyticsCache.Unlock()
	e, found := remoteAnalyticsCache.m[key]
	if !found || !clockNow().Before(e.expires) {
		delete(remoteAnalyticsCache.m, key)
		return nil, nil, false
	}
	return e.value, e.err, true
}

// rememberRemoteAnalytics は key の結果を ttl だけ覚える。時間切れの結果はこのときに捨てる。
func rememberRemoteAnalytics(key string, value any, err error, ttl time.Duration) {
	remoteAnalyticsCache.Lock()
	defer remoteAnalyticsCache.Unlock()
	now := clockNow()
	for k, e := range remoteAnalyticsCache.m {
		if !now.Before(e.expires) {
			delete(remoteAnalyticsCache.m, k)
		}
	}
	remoteAnalyticsCache.m[key] = remoteAnalyticsEntry{value: value, err: err, expires: now.Add(ttl)}
}

// remoteAnalyticsError は公開サーバーから数字を読めなかった理由を、画面に出す1行の i18n キーで伝える（analyticsNoticeError）。
type remoteAnalyticsError struct {
	key string
	err error
}

func (e remoteAnalyticsError) Error() string {
	if e.err != nil {
		return "remote analytics: " + e.err.Error()
	}
	return "remote analytics: " + e.key
}
func (e remoteAnalyticsError) Unwrap() error     { return e.err }
func (e remoteAnalyticsError) NoticeKey() string { return e.key }

// remoteAnalyticsFailure は公開サーバーとの通信の失敗 err を、理由の i18n キー付きのエラーにする。
func remoteAnalyticsFailure(err error) error {
	key := analyticsNoticeRemoteFailed
	var re *remoteError
	if errors.As(err, &re) {
		switch re.Status {
		case http.StatusUnauthorized:
			key = analyticsNoticeRemoteAuth
		case http.StatusForbidden:
			key = analyticsNoticeRemotePermission
		}
	}
	return remoteAnalyticsError{key: key, err: err}
}

// remoteAnalyticsSupported は公開サーバーが analytics_report に対応しているか（server_info の analytics）を返す。
// PC と公開サーバーは同じ版で動かすため、server_info の応答が無い・読めない・action が違う・対応していないときは、
// 無通知の切り替えをせず、通常の接続/応答エラーとして返す。対応の有無が分かる応答は覚えておく。
func remoteAnalyticsSupported(ctx context.Context, cfg remoteConfig) (bool, error) {
	key := "probe\x00" + remoteProbeKey(cfg)
	if v, err, ok := remoteAnalyticsCached(key); ok {
		if err != nil {
			return false, err
		}
		return v.(bool), nil
	}
	cctx, cancel := context.WithTimeout(ctx, remoteAnalyticsTimeout)
	defer cancel()
	var out SyncServerInfoResponse
	if err := callRemote(cctx, cfg, SyncRequest{Action: SyncActionServerInfo}, &out); err != nil {
		err = remoteAnalyticsFailure(err)
		// 呼び出し側が要求をやめた（ctx が終わった）ための失敗は、公開サーバーの状態ではないため覚えない。
		if ctx.Err() == nil {
			rememberRemoteAnalytics(key, nil, err, remoteAnalyticsFailureTTL)
		}
		return false, err
	}
	if out.Action != SyncActionServerInfo {
		err := remoteAnalyticsError{key: analyticsNoticeRemoteFailed,
			err: errors.New("remote analytics: unexpected server_info action")}
		if ctx.Err() == nil {
			rememberRemoteAnalytics(key, nil, err, remoteAnalyticsFailureTTL)
		}
		return false, err
	}
	ttl := remoteAnalyticsRecheck
	if out.Analytics {
		ttl = remoteAnalyticsSupportedTTL
	}
	rememberRemoteAnalytics(key, out.Analytics, nil, ttl)
	return out.Analytics, nil
}

// remoteAnalyticsCandidate は、この sorus がデスクトップ版で公開サーバーとつないでいれば、公開サーバーの数字を外部の
// 出どころとして返す。決めるのはこの PC の設定と招待（期限・ロール）だけで、公開サーバーには問い合わせない。招待の
// 期限切れは、理由を伝える出どころ（いつも取得に失敗する）にし、画面に1行で出す。公開サーバーが読み出しに対応して
// いるか・ライターの招待かは、数字を読むときに確かめる（remoteAnalyticsProvider.ready）。
func (s *Server) remoteAnalyticsCandidate() (analyticsCandidate, bool) {
	if !s.cfg.Desktop {
		return analyticsCandidate{}, false
	}
	cfg := s.loadRemoteConfig()
	if !cfg.connected() {
		return analyticsCandidate{}, false
	}
	info, err := parseRemoteToken(cfg.Token, time.Now())
	if err != nil {
		return analyticsCandidate{}, false
	}
	c := analyticsCandidate{Name: analytics.SourceRemote, SourceLabel: analyticsLabelRemote}
	if info.Expired {
		c.Provider = unavailableAnalytics{remoteAnalyticsError{key: analyticsNoticeRemoteAuth}}
		return c, true
	}
	c.Provider = remoteAnalyticsProvider{s: s, cfg: cfg, permitted: syncPermissions[SyncActionAnalyticsReport](info.Role)}
	return c, true
}

// unavailableAnalytics は数字を読めない理由（err）だけを返す出どころ。
type unavailableAnalytics struct{ err error }

func (u unavailableAnalytics) Report(context.Context, int) (analytics.Report, error) {
	return analytics.Report{}, u.err
}
func (u unavailableAnalytics) ArticleViews(context.Context, int) (map[string]int64, error) {
	return nil, u.err
}

// remoteAnalyticsProvider は公開サーバーが数えた数字を、ほかの出どころと同じ analytics.Provider として使う。
type remoteAnalyticsProvider struct {
	s   *Server
	cfg remoteConfig
	// permitted は招待のロールで数字を読めるか（ライターの招待では読めない。syncPermissions）。
	permitted bool
}

// ready は公開サーバーから数字を読めるかを確かめる（server_info。覚えた結果があればそれを使う）。公開サーバーが
// 読み出しに対応していない（server_info が無い・読めない・対応していない）ときも、無通知で飛ばさず理由付きの
// エラーとして返す（selectAnalytics が理由の1行を添えて内蔵の数字に切り替える）。対応していて招待のロールでは
// 読めなければ、その理由を返す（analytics_report は送らない）。
func (p remoteAnalyticsProvider) ready(ctx context.Context) error {
	supported, err := remoteAnalyticsSupported(ctx, p.cfg)
	switch {
	case err != nil:
		return err
	case !supported:
		return remoteAnalyticsError{key: analyticsNoticeRemoteFailed,
			err: errors.New("remote analytics: the public server does not offer numbers")}
	case !p.permitted:
		return remoteAnalyticsError{key: analyticsNoticeRemotePermission}
	}
	return nil
}

// fetch は直近 days 日の数字を公開サーバーから読む（覚えた結果があればそれを返す）。読めるか（ready）を先に確かめる。
func (p remoteAnalyticsProvider) fetch(ctx context.Context, days int) (*SyncAnalyticsReportResponse, error) {
	if err := p.ready(ctx); err != nil {
		return nil, err
	}
	key := "report\x00" + remoteProbeKey(p.cfg) + "\x00" + strconv.Itoa(days)
	if v, err, ok := remoteAnalyticsCached(key); ok {
		if err != nil {
			return nil, err
		}
		return v.(*SyncAnalyticsReportResponse), nil
	}
	cctx, cancel := context.WithTimeout(ctx, remoteAnalyticsTimeout)
	defer cancel()
	var out SyncAnalyticsReportResponse
	if err := callRemote(cctx, p.cfg, SyncRequest{Action: SyncActionAnalyticsReport, Days: days}, &out); err != nil {
		err = remoteAnalyticsFailure(err)
		if ctx.Err() == nil {
			rememberRemoteAnalytics(key, nil, err, remoteAnalyticsFailureTTL)
		}
		return nil, err
	}
	rememberRemoteAnalytics(key, &out, nil, remoteAnalyticsTTL)
	return &out, nil
}

// localIDsBySlug は slugs のスラッグを持つ、この PC の記事（ゴミ箱を除く）の ID をスラッグごとに返す。
func (p remoteAnalyticsProvider) localIDsBySlug(ctx context.Context, slugs []string) (map[string]string, error) {
	refs, err := p.s.analyticsArticleRefs(ctx, "slug", slugs)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]string, len(refs))
	for _, r := range refs {
		ids[r.Slug] = r.ID
	}
	return ids, nil
}

// Report は公開サーバーの数字を analytics.Report にする。よく読まれているページは、同じスラッグの記事がこの PC にあれば
// その記事（タイトルと開く先は topPageRows が PC の記事から付ける）、無ければ公開サーバーでのパスとタイトルにする。
// PC に無い記事は照合済み（Unmatched）として渡し、topPageRows がパスで PC の記事と照合し直さないようにする（公開
// サーバーにだけあるトップのページ / を、PC のトップのページとして出さない）。
func (p remoteAnalyticsProvider) Report(ctx context.Context, days int) (analytics.Report, error) {
	res, err := p.fetch(ctx, days)
	if err != nil {
		return analytics.Report{}, err
	}
	pages := res.TopPages[:min(len(res.TopPages), analytics.TopLimit)]
	slugs := make([]string, 0, len(pages))
	for _, pg := range pages {
		slugs = append(slugs, pg.Slug)
	}
	local, err := p.localIDsBySlug(ctx, slugs)
	if err != nil {
		return analytics.Report{}, err
	}
	r := analytics.Report{
		Source: analytics.SourceRemote,
		Today:  analyticsTotals(res.Today), Yesterday: analyticsTotals(res.Yesterday),
		Period: analyticsTotals(res.Period), PrevPeriod: analyticsTotals(res.PrevPeriod),
		Daily:     make([]analytics.DailyPoint, 0, len(res.Daily)),
		TopPages:  make([]analytics.PageViews, 0, len(pages)),
		Referrers: make([]analytics.ReferrerViews, 0, len(res.Referrers)),
	}
	for _, d := range res.Daily[:min(len(res.Daily), MaxSyncAnalyticsDays)] {
		r.Daily = append(r.Daily, analytics.DailyPoint{Date: d.Date, Views: d.Views, Visitors: d.Visitors})
	}
	for _, pg := range pages {
		if id, ok := local[pg.Slug]; ok {
			r.TopPages = append(r.TopPages, analytics.PageViews{ArticleID: id, Title: pg.Title, Views: pg.Views})
			continue
		}
		// 公開サーバーのパスは、この PC の公開 URL の起点に続けて開く先にするため、サイト内のパス（/ で始まり // でない）
		// だけを使う。
		if path := pg.Path; strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") {
			r.TopPages = append(r.TopPages, analytics.PageViews{Path: path, Title: pg.Title, Views: pg.Views, Unmatched: true})
		}
	}
	for _, ref := range res.Referrers[:min(len(res.Referrers), analytics.TopLimit)] {
		r.Referrers = append(r.Referrers, analytics.ReferrerViews{Host: ref.Host, Views: ref.Views})
	}
	return r, nil
}

// ArticleViews は公開サーバーの記事ごとの閲覧数を、同じスラッグのこの PC の記事 ID ごとにして返す。この PC に無い記事は含めない。
func (p remoteAnalyticsProvider) ArticleViews(ctx context.Context, days int) (map[string]int64, error) {
	res, err := p.fetch(ctx, days)
	if err != nil {
		return nil, err
	}
	slugs := make([]string, 0, len(res.Articles))
	for _, a := range res.Articles {
		slugs = append(slugs, a.Slug)
	}
	local, err := p.localIDsBySlug(ctx, slugs)
	if err != nil {
		return nil, err
	}
	views := make(map[string]int64, len(local))
	for _, a := range res.Articles {
		if id, ok := local[a.Slug]; ok {
			views[id] += a.Views
		}
	}
	return views, nil
}

func analyticsTotals(t SyncAnalyticsTotals) analytics.Totals {
	return analytics.Totals{Views: t.Views, Visitors: t.Visitors}
}
