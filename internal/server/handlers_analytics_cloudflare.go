package server

// Cloudflare Web Analytics の数字を sorus に表示する（docs/specs/analytics-unify.md D5・D6・§3.3-2）。基本設定の
// 「アクセス解析」で、アカウント分析の読み取りだけを許可した API トークン1つ（と、要ればアカウント ID）を保存すると、
// ダッシュボード・記事一覧・編集画面がその数字を出す（出どころの選び方は analytics_sources.go）。どのサイトの数字かは、
// 基本設定の「公開サイトURL」のホスト名で決める（計測タグは要らない。Cloudflare が自動で測れるため）。Cloudflare 固有の
// 問い合わせは internal/analytics/cloudflare.go に閉じ込め、ここでは設定の保存・接続テスト・記事との照合だけを行う。
//
// 秘密情報: API トークンは公開先の秘密情報と同じく settings に保存し、画面に出さない（空欄で保存すれば保存済みのものを
// 使い続ける）。ログ・誤りの文・画面の1行に出さない。公開サーバーへは送らない（remoteGeneralSettings に含めない）。

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/labstack/echo/v4"

	"sorus/internal/analytics"
	"sorus/internal/i18n"
)

// Cloudflare Web Analytics の設定を保存する settings のキー。
const (
	settingCFAnalyticsToken   = "cf_analytics_api_token"
	settingCFAnalyticsAccount = "cf_analytics_account_id"
)

// 基本設定のフォームの Cloudflare Web Analytics の欄とボタンの名前。
const (
	formCFAnalyticsToken      = "cf_analytics_api_token"
	formCFAnalyticsAccount    = "cf_analytics_account_id"
	formCFAnalyticsTest       = "cf_analytics_test"
	formCFAnalyticsDisconnect = "cf_analytics_disconnect"
)

// analyticsLabelCloudflare は Cloudflare Web Analytics の数字を出すときの出どころの1行の i18n キー。
const analyticsLabelCloudflare = "analytics_source_cloudflare"

// cloudflareAnalyticsEndpoint は GraphQL Analytics API の URL。試験と画面の確認だけが模擬サーバーに差し替える
// （本番では変えない。実際のトークンを使わずに確かめるため）。
var cloudflareAnalyticsEndpoint = analytics.CloudflareGraphQLURL

// cloudflareAnalyticsCache は Cloudflare から読んだ数字を 10 分、取得できなかったこと（接続できない・トークンが無効など）を
// 2 分覚えておく（そのあいだ、ダッシュボード・記事一覧・編集画面を開くたびに Cloudflare を待たない）。鍵に問い合わせ先・
// トークンの指紋・アカウント・サイト・日数・種類・日付を含むため、同じプロセスの複数のサイトで共有してよい。基本設定の
// 保存と接続テストで捨てる。時刻は clockNow（試験で進められる）。
var cloudflareAnalyticsCache = analytics.NewCloudflareCache(analytics.CloudflareCacheTTL, analytics.CloudflareFailureTTL,
	func() time.Time { return clockNow() })

// cloudflareAnalyticsConfig は保存済みの設定から決めた、Cloudflare Web Analytics を読むのに要るもの。
type cloudflareAnalyticsConfig struct {
	// Host は数字を読む公開サイトのホスト名（cloudflareAnalyticsHost）。
	Token, AccountID, Host string
}

// ready は数字を読めるだけの設定がそろっているか。
func (c cloudflareAnalyticsConfig) ready() bool {
	return c.Token != "" && c.AccountID != "" && c.Host != ""
}

// cloudflareAnalyticsConfig は保存済みの設定を読む。アカウント ID が空なら公開先（Cloudflare Pages・Workers）の
// アカウント ID を使う。
func (s *Server) cloudflareAnalyticsConfig() cloudflareAnalyticsConfig {
	cfg := cloudflareAnalyticsConfig{Token: s.getSetting(settingCFAnalyticsToken, ""), AccountID: s.getSetting(settingCFAnalyticsAccount, "")}
	if cfg.Token == "" {
		return cfg
	}
	if cfg.AccountID == "" {
		cfg.AccountID = s.cloudflarePublishAccountID()
	}
	cfg.Host = s.cloudflareAnalyticsHost()
	return cfg
}

// cloudflareAnalyticsHost は Cloudflare Web Analytics の数字を読む公開サイトのホスト名（基本設定の「公開サイトURL」。
// 小文字・ポートなし）。公開サイトの URL が無い・この PC（localhost など）なら ""（公開サイトの URL を入れるよう伝える）。
func (s *Server) cloudflareAnalyticsHost() string {
	host := analytics.CloudflareHost(s.getSetting("base_url", s.getBaseURL()))
	if host == "" || isLoopbackHost(host) {
		return ""
	}
	return host
}

// cloudflarePublishAccountID は公開先が Cloudflare Pages・Workers なら、そのアカウント ID を返す。無ければ ""。
func (s *Server) cloudflarePublishAccountID() string {
	cfg := s.loadPublishConfig()
	var id string
	switch cfg.Kind {
	case publishKindCloudflare:
		id = cfg.Cloudflare.AccountID
	case publishKindCloudflareWorkers:
		id = cfg.CloudflareWorkers.AccountID
	}
	if id = strings.ToLower(strings.TrimSpace(id)); validCFAccountID(id) {
		return id
	}
	return ""
}

// validCFAccountID は Cloudflare のアカウント ID の形（32 桁の16進数・小文字）か。
func validCFAccountID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, r := range id {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// newCloudflareAnalytics は cfg で Cloudflare Web Analytics を読む部品を作る。日付はサイトのタイムゾーン、流入元は
// 自分のサイトのホスト名からの移動を「直接」にする（内蔵の集計と同じ）。
func (s *Server) newCloudflareAnalytics(cfg cloudflareAnalyticsConfig) *analytics.Cloudflare {
	return analytics.NewCloudflare(analytics.CloudflareConfig{
		APIToken: cfg.Token, AccountID: cfg.AccountID, Host: cfg.Host,
		Endpoint: cloudflareAnalyticsEndpoint, Location: s.timeLocation(), SelfHosts: s.analyticsSelfHosts(),
		Cache: cloudflareAnalyticsCache, Now: clockNow,
	})
}

// analyticsSelfHosts は自分のサイトのホスト名（公開サイトの URL・公開サーバー）。
func (s *Server) analyticsSelfHosts() []string {
	var hosts []string
	for _, raw := range []string{s.getSetting("base_url", s.getBaseURL()), s.publicSiteOrigin()} {
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			hosts = append(hosts, u.Hostname())
		}
	}
	return hosts
}

// cloudflareAnalyticsCandidate は設定がそろっていれば、Cloudflare Web Analytics を外部の出どころとして返す。
// 「詳細なアクセス解析を開く」は、基本設定の URL があればそれ、無ければ Cloudflare の Web Analytics の画面。
func (s *Server) cloudflareAnalyticsCandidate() (analyticsCandidate, bool) {
	cfg := s.cloudflareAnalyticsConfig()
	if !cfg.ready() {
		return analyticsCandidate{}, false
	}
	detail := s.analyticsDashboardURL()
	if detail == "" {
		detail = "https://dash.cloudflare.com/" + cfg.AccountID + "/web-analytics"
	}
	return analyticsCandidate{Name: analytics.SourceCloudflare, SourceLabel: analyticsLabelCloudflare, DetailURL: detail,
		Provider: cloudflareProvider{s: s, cf: s.newCloudflareAnalytics(cfg)}}, true
}

// cloudflareProvider は Cloudflare Web Analytics を、ほかの出どころと同じ analytics.Provider として使う。記事ごとの
// 閲覧数は、パスをダッシュボードのよく読まれているページと同じ規則（topPageRows）で公開中の記事・ページと照合する。
type cloudflareProvider struct {
	s  *Server
	cf *analytics.Cloudflare
}

func (p cloudflareProvider) Report(ctx context.Context, days int) (analytics.Report, error) {
	r, err := p.cf.Report(ctx, days)
	if err != nil {
		return analytics.Report{}, cloudflareNoticeError{err}
	}
	return r, nil
}

func (p cloudflareProvider) ArticleViews(ctx context.Context, days int) (map[string]int64, error) {
	pages, complete, err := p.cf.PageViews(ctx, days)
	if err != nil {
		return nil, cloudflareNoticeError{err}
	}
	if !complete {
		// パスが多すぎて読みきれなかった。読めなかった記事を 0 と誤って出さないよう、Cloudflare の記事ごとの数字は使わない
		// （内蔵の数字に戻すか、測れなければ列を出さない）。
		return nil, errors.New("cloudflare web analytics: too many pages to count every article")
	}
	rows, err := p.s.topPageRows(ctx, pages)
	if err != nil {
		return nil, err
	}
	views := make(map[string]int64, len(rows))
	for _, r := range rows {
		if r.ID != "" {
			views[r.ID] += r.Views
		}
	}
	return views, nil
}

// cloudflareNoticeError は Cloudflare から読めなかった理由を、画面に出す1行の i18n キーで伝える（analyticsNoticeError）。
type cloudflareNoticeError struct{ err error }

func (e cloudflareNoticeError) Error() string { return e.err.Error() }
func (e cloudflareNoticeError) Unwrap() error { return e.err }

func (e cloudflareNoticeError) NoticeKey() string {
	switch analytics.CloudflareErrorKindOf(e.err) {
	case analytics.CloudflareAuth:
		return "analytics_notice_cf_auth"
	}
	return "analytics_notice_cf_failed"
}

// cloudflareAnalyticsSettings は基本設定の「Cloudflare Web Analytics の数字を sorus に表示する」の表示内容。
// API トークンそのものは持たない（画面に出さない）。
type cloudflareAnalyticsSettings struct {
	// TokenSet は API トークンを保存済みか。
	TokenSet bool
	// AccountID は保存済み（入力の誤りで表示し直すときは入力中）のアカウント ID。PublishAccountID は公開先
	// （Cloudflare Pages・Workers）のアカウント ID で、AccountID が空のときに使う。
	AccountID, PublishAccountID string
	// Host は数字を読む公開サイトのホスト名（「公開サイトURL」から。無ければ ""）。
	Host string
	// Test は「保存して接続テスト」の結果（押したときだけ）。
	Test *cloudflareAnalyticsTest
}

// cloudflareAnalyticsTest は接続テストの結果。Message は表示言語の文（トークンを含まない）。
type cloudflareAnalyticsTest struct {
	OK      bool
	Message string
}

// Status は今の状態を表す1行の i18n キー。
func (v cloudflareAnalyticsSettings) Status() string {
	switch {
	case !v.TokenSet:
		return "cf_analytics_status_off"
	case v.AccountID == "" && v.PublishAccountID == "":
		return "cf_analytics_status_need_account"
	case v.Host == "":
		return "cf_analytics_status_no_site_url"
	}
	return "cf_analytics_status_on"
}

// cloudflareAnalyticsSettings は基本設定の画面に出す、保存済みの Cloudflare Web Analytics の設定。
func (s *Server) cloudflareAnalyticsSettings() cloudflareAnalyticsSettings {
	return cloudflareAnalyticsSettings{
		TokenSet:         s.getSetting(settingCFAnalyticsToken, "") != "",
		AccountID:        s.getSetting(settingCFAnalyticsAccount, ""),
		PublishAccountID: s.cloudflarePublishAccountID(),
		Host:             s.cloudflareAnalyticsHost(),
	}
}

// cloudflareAnalyticsForm は基本設定のフォーム（handleGeneralSettingsSave）から、Cloudflare Web Analytics の保存する
// 設定を読む。API トークンの欄が空なら保存済みのトークンを使い続け、「接続を解除」なら消す。欄が送られてこなければ
// （古い画面）保存済みの値を残す。accountInput は入力の誤りで表示し直すときのアカウント ID の欄の値。errKey は入力の
// 誤りの i18n キー（無ければ ""）。
func (s *Server) cloudflareAnalyticsForm(c echo.Context) (values map[string]string, accountInput, errKey string) {
	token := s.getSetting(settingCFAnalyticsToken, "")
	account := s.getSetting(settingCFAnalyticsAccount, "")
	accountInput = account
	if formHas(c, formCFAnalyticsAccount) {
		accountInput = strings.TrimSpace(c.FormValue(formCFAnalyticsAccount))
		account = strings.ToLower(accountInput)
		if account != "" && !validCFAccountID(account) {
			return nil, accountInput, "cf_analytics_err_account"
		}
	}
	if c.FormValue(formCFAnalyticsDisconnect) != "" {
		token = ""
	} else if v := strings.TrimSpace(c.FormValue(formCFAnalyticsToken)); v != "" {
		if len(v) > maxPublishSecretLength || strings.ContainsFunc(v, unicode.IsSpace) || hasControl(v) {
			return nil, accountInput, "cf_analytics_err_token"
		}
		token = v
	}
	return map[string]string{settingCFAnalyticsToken: token, settingCFAnalyticsAccount: account}, accountInput, ""
}

// cloudflareAnalyticsSaved は基本設定を保存したあとに呼ぶ。覚えておいた数字を捨て、次に画面を開いたときに新しい設定で
// 読み直す。
func (s *Server) cloudflareAnalyticsSaved() { cloudflareAnalyticsCache.Clear() }

// wantsCloudflareAnalyticsTest は基本設定の保存が「保存して接続テスト」のボタンで送られたか。
func wantsCloudflareAnalyticsTest(c echo.Context) bool { return c.FormValue(formCFAnalyticsTest) != "" }

// renderCloudflareAnalyticsTest は保存したばかりの設定で Cloudflare Web Analytics に接続できるかを確かめ、基本設定の
// 画面に結果を出す（トーストと、Cloudflare の欄の1行）。JavaScript が無くても、フォームの送信だけで完結する。
func (s *Server) renderCloudflareAnalyticsTest(c echo.Context) error {
	res := s.testCloudflareAnalytics(c.Request().Context(), string(language(c)))
	data := s.generalSettings()
	data.CloudflareAnalytics.Test = &res
	return s.renderPage(c, http.StatusOK, "settings_general", pageTitle(c, "general_settings_title"), data, res.Message, !res.OK)
}

// testCloudflareAnalytics は保存済みの設定で直近 analyticsDays 日の数字を読んでみる。覚えておいた結果（取得できなかった
// ことを含む）は捨ててから、必ず Cloudflare に問い合わせる。足りない設定・トークンの問題・データが無い（ホスト名の
// 違いを含む）・接続できないを区別して伝える。
func (s *Server) testCloudflareAnalytics(ctx context.Context, lang string) cloudflareAnalyticsTest {
	cloudflareAnalyticsCache.Clear()
	msg := func(key string, args ...any) string { return i18n.Translate(lang, key, args...) }
	cfg := s.cloudflareAnalyticsConfig()
	switch {
	case cfg.Token == "":
		return cloudflareAnalyticsTest{Message: msg("cf_analytics_test_need_token")}
	case cfg.AccountID == "":
		return cloudflareAnalyticsTest{Message: msg("cf_analytics_status_need_account")}
	case cfg.Host == "":
		return cloudflareAnalyticsTest{Message: msg("cf_analytics_status_no_site_url")}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	r, err := s.newCloudflareAnalytics(cfg).Report(ctx, analyticsDays)
	if err != nil {
		s.echo.Logger.Warnf("server: cloudflare analytics connection test: %v", err)
		switch analytics.CloudflareErrorKindOf(err) {
		case analytics.CloudflareAuth:
			return cloudflareAnalyticsTest{Message: msg("cf_analytics_test_auth")}
		case analytics.CloudflareRejected:
			// 未確認の項目名（ホスト名で絞る項目など）が違っていたときなど。0 とは出さず、Cloudflare の理由を短く出す。
			return cloudflareAnalyticsTest{Message: msg("cf_analytics_test_rejected", analytics.CloudflareErrorReason(err))}
		}
		return cloudflareAnalyticsTest{Message: msg("cf_analytics_test_failed")}
	}
	// 接続できても1回も読まれていなければ、画面は 0 を出す（D1）。ここでだけ、読んだホスト名を示し、Cloudflare の画面に
	// そのドメインの数字が出ているかを確かめるよう伝える。
	if r.Period.Views == 0 {
		return cloudflareAnalyticsTest{Message: msg("cf_analytics_test_no_data", analyticsDays, cfg.Host)}
	}
	return cloudflareAnalyticsTest{OK: true, Message: msg("cf_analytics_test_ok", analyticsDays, formatCount(r.Period.Views))}
}
