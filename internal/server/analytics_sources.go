package server

import (
	"context"
	"errors"

	"sorus/internal/analytics"
)

// analyticsDays は管理画面で読者の数字を出す期間（今日を含む直近の日数）。ダッシュボード・記事一覧・編集画面で共通。
const analyticsDays = 30

// 読者の数字の状態（analyticsView.State）。
const (
	// analyticsOK は選んだ出どころの数字を出す。
	analyticsOK = "ok"
	// analyticsFallback は外部の解析サービスから取得できず、次の出どころの数字を出す（Notice に理由）。
	analyticsFallback = "fallback"
	// analyticsUnmeasurable はこの構成では読者の訪問を数えられず、外部の解析サービスもつないでいない。
	// 数字・グラフは出さず、理由と選べる道を出す。
	analyticsUnmeasurable = "unmeasurable"
)

// 出どころの1行（analyticsView.SourceLabel）と、外部から取得できなかったときの理由の既定（Notice）の i18n キー。
// 測れない構成では、「この sorus が数えた数字を表示しています」と言わない文（…Unmeasurable）にする。
const (
	analyticsLabelBuiltin                    = "analytics_source_builtin"
	analyticsNoticeExternalError             = "analytics_notice_external_failed"
	analyticsNoticeExternalErrorUnmeasurable = "analytics_notice_external_failed_unmeasurable"
)

// analyticsCandidate は数字を取り込める外部の出どころ（Cloudflare Web Analytics・公開サーバーなど）。
type analyticsCandidate struct {
	// Name は出どころ（analytics.SourceCloudflare など）。
	Name string
	// SourceLabel は出どころの1行の i18n キー（例: 「Cloudflare Web Analytics の数字です」）。
	SourceLabel string
	// DetailURL はその出どころの詳しい画面（「詳細なアクセス解析を開く」）。空なら基本設定の URL を使う。
	DetailURL string
	Provider  analytics.Provider
}

// analyticsNoticeError は外部の出どころが、取得できなかった理由を i18n キーで伝えるときに返すエラー。
// これ以外のエラーは analyticsNoticeExternalError（取得できなかった、とだけ伝える）にする。
type analyticsNoticeError interface {
	error
	NoticeKey() string
}

// errAnalyticsUnsupported は、外部の出どころがこの接続先では数字を出さないと分かったときに返すエラー（つないでいる公開
// サーバーが古く、数字の読み出しに対応していないなど）。selectAnalytics はその出どころを、つないでいないのと同じく飛ばす
// （理由の1行も警告のログも出さない）。
var errAnalyticsUnsupported = errors.New("analytics: the source does not offer numbers")

// analyticsView は画面に出す読者の数字。出どころは selectAnalytics だけが決める。
type analyticsView struct {
	// State は analyticsOK・analyticsFallback・analyticsUnmeasurable のどれか。
	State string
	// Report は State が analyticsUnmeasurable 以外のときの数字（analyticsView で取得したときだけ。articleViews では空）。
	Report analytics.Report
	// Days は期間（analyticsDays）。
	Days int
	// SourceLabel は出どころの1行の i18n キー。Notice は外部の出どころから取得できなかった理由の i18n キー（State が
	// analyticsFallback のとき、または analyticsUnmeasurable で外部の出どころが失敗したとき）。
	SourceLabel, Notice string
	// DetailURL は外部の詳しい画面の URL（無ければ空）。
	DetailURL string
}

// Measurable は数字を出せるか（測れない構成でないか）。
func (v analyticsView) Measurable() bool { return v.State != analyticsUnmeasurable }

// extraAnalyticsCandidates は試験で外部の出どころを差し込むためのもの（clockNow と同じく、本番では nil）。
var extraAnalyticsCandidates func(*Server) []analyticsCandidate

// externalAnalyticsCandidates は数字を取り込める外部の出どころを、優先する順に返す。接続していないものは含めない。
// 決めるのはこの sorus の設定だけで、外部には問い合わせない（前の出どころで取得できたら、後ろの出どころは待たない）。
// 外部に問い合わせて分かること（公開サーバーが古く数字の読み出しに対応していないなど）は、数字を読むときに
// errAnalyticsUnsupported で伝える。順は Cloudflare Web Analytics（handlers_analytics_cloudflare.go）
// → つないでいる公開サーバーが数えた数字（analytics_remote.go。デスクトップ版だけ）。
func (s *Server) externalAnalyticsCandidates() []analyticsCandidate {
	var out []analyticsCandidate
	if c, ok := s.cloudflareAnalyticsCandidate(); ok {
		out = append(out, c)
	}
	if c, ok := s.remoteAnalyticsCandidate(); ok {
		out = append(out, c)
	}
	if extraAnalyticsCandidates != nil {
		out = append(out, extraAnalyticsCandidates(s)...)
	}
	return out
}

// builtinAnalyticsMeasurable は内蔵の集計が読者の訪問を受け取れる構成か。サーバー版は公開サイトを自分で配信するため
// 数えられる。デスクトップ版は 127.0.0.1 だけで待ち受け、読者は公開先（静的なサイトなど）を見るため数えられない。
func (s *Server) builtinAnalyticsMeasurable() bool { return !s.cfg.Desktop }

// selectAnalytics は読者の数字の出どころを1つ選び、fetch でその出どころから数字を読む。ダッシュボード・記事一覧・
// 編集画面はすべてこれを通し（analyticsView・articleViews）、同じ出どころの数字を出す。fetch はそれぞれの画面に要る
// 数字だけを読む（記事一覧のたびにダッシュボード全体の数字を読まないため）。
//
// 選ぶ順: 外部の出どころ（externalAnalyticsCandidates の順）で取得できた最初のもの → 内蔵の集計（数えられる構成のとき）
// → 測れない（analyticsUnmeasurable。fetch は呼ばない）。外部の出どころで取得に失敗したら飛ばし、次の出どころの数字に理由
// （Notice）を添える。測れない構成でも理由は残す（デスクトップ版で外部の接続が切れたことに気づけるように）。数字を出さない
// と分かった出どころ（errAnalyticsUnsupported）は、理由を添えずに飛ばす。内蔵の集計の読み出し（DB）の失敗だけをエラーと
// して返す。
func (s *Server) selectAnalytics(ctx context.Context, days int, fetch func(analytics.Provider) error) (analyticsView, error) {
	v := analyticsView{Days: days, DetailURL: s.analyticsDashboardURL()}
	for _, c := range s.externalAnalyticsCandidates() {
		if err := fetch(c.Provider); err != nil {
			if errors.Is(err, errAnalyticsUnsupported) {
				continue
			}
			s.echo.Logger.Warnf("server: analytics: %s: %v", c.Name, err)
			if v.Notice == "" {
				v.Notice = analyticsNoticeExternalError
				var ne analyticsNoticeError
				if errors.As(err, &ne) && ne.NoticeKey() != "" {
					v.Notice = ne.NoticeKey()
				}
			}
			continue
		}
		v.State, v.SourceLabel = analyticsOK, c.SourceLabel
		if v.Notice != "" {
			v.State = analyticsFallback
			// 汎用の理由は「この SORUS が数えた数字を表示」と書くため、後ろの外部の出どころの数字を出すときは
			// 出どころに触れない文にする（出どころは SourceLabel が示す）。
			if v.Notice == analyticsNoticeExternalError {
				v.Notice = analyticsNoticeExternalErrorUnmeasurable
			}
		}
		if c.DetailURL != "" {
			v.DetailURL = c.DetailURL
		}
		return v, nil
	}
	if !s.builtinAnalyticsMeasurable() || s.analytics == nil {
		v.State = analyticsUnmeasurable
		if v.Notice == analyticsNoticeExternalError {
			v.Notice = analyticsNoticeExternalErrorUnmeasurable
		}
		return v, nil
	}
	if err := fetch(s.analytics); err != nil {
		return analyticsView{}, err
	}
	v.State, v.SourceLabel = analyticsOK, analyticsLabelBuiltin
	if v.Notice != "" {
		v.State = analyticsFallback
	}
	return v, nil
}

// analyticsView は直近 days 日の読者の数字（ダッシュボードの合計・推移・ページ・流入元）を、選んだ出どころから返す。
func (s *Server) analyticsView(ctx context.Context, days int) (analyticsView, error) {
	var report analytics.Report
	v, err := s.selectAnalytics(ctx, days, func(p analytics.Provider) error {
		r, err := p.Report(ctx, days)
		if err == nil {
			report = r
		}
		return err
	})
	v.Report = report
	return v, err
}

// articleViews は記事 ID ごとの直近 days 日の閲覧数を、選んだ出どころから返す（記事一覧の列・編集画面の1行）。
// 測れないときは v.Measurable() が false で、views は nil（記事ごとの数字を出さない）。
func (s *Server) articleViews(ctx context.Context, days int) (views map[string]int64, v analyticsView, err error) {
	v, err = s.selectAnalytics(ctx, days, func(p analytics.Provider) error {
		m, err := p.ArticleViews(ctx, days)
		if err == nil {
			views = m
		}
		return err
	})
	return views, v, err
}
