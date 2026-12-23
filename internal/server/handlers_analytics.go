package server

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/analytics"
	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
)

const (
	// 推移グラフ（SVG）の座標系。左の余白に目盛りの数値を置く。
	chartWidth   = 720
	chartHeight  = 220
	chartLeft    = 44
	chartRight   = 8
	chartTop     = 12
	chartBottom  = 28
	chartBarGap  = 2
	chartBarEdge = 4
)

// analyticsDate は日次集計の日付の形式。日付はサイトのタイムゾーン（timeLocation）の暦日。
const analyticsDate = "2006-01-02"

// timeLocation は PV の日次集計の日付を区切るタイムゾーン。Config.Location を省略したら管理画面の表示と同じ JST。
func (s *Server) timeLocation() *time.Location {
	if s.cfg.Location != nil {
		return s.cfg.Location
	}
	return jst
}

// dashboardData は dashboard.html に渡すデータ。
type dashboardData struct {
	// Analytics は読者の数字（出どころ・状態・期間。analyticsView が選ぶ）。測れないときは数字を出さない。
	Analytics analyticsView
	// ViewsChange・VisitorsChange は直近の期間の閲覧数・訪問者数の、前の期間との比較。
	ViewsChange, VisitorsChange periodChange
	Trend                       trendChart
	DailyViews                  []dailyViewRow
	// TopPages はよく読まれているページ、Referrers は流入元（どちらも閲覧数の多い順）。
	TopPages  []popularRow
	Referrers []referrerRow
	// 記事の状態ごとの件数。
	Drafts, Reviews, Scheduled int
	// TimeZone は日付の区切りに使うタイムゾーンの略称（例: JST）。表で見るの見出しに出す。
	TimeZone string
	// CanEditSettings は設定への入口（詳細なアクセス解析の URL・測れないときの選べる道）を出すか（管理者だけが設定できる）。
	CanEditSettings bool
	// RemoteSync は公開サーバーの校閲待ち記事の一覧を表示するか（公開サーバーの設定とロールから決める）。
	RemoteSync remoteSyncView
	// 上段に出す管理者向けの項目。正常時は表示しない。
	PublishAttention, BackupAttention bool
	PublishPending                    bool
	// Proposals は AI アプリから届いた確認待ちの変更案（AI 機能が ON で、記事を書ける人だけ。handlers_proposal_inbox.go）。
	Proposals proposalDashboard
	// Onboarding は新しいサイトの「はじめの3ステップ」（handlers_dashboard.go）。
	Onboarding onboardingView
}

// HasActions は対応項目があるか、公開サーバーから後で取得できるときに true を返す。
func (d dashboardData) HasActions() bool {
	return d.Drafts > 0 || d.Reviews > 0 || d.Scheduled > 0 || d.Proposals.Total > 0 ||
		d.PublishAttention || d.BackupAttention || d.RemoteSync.CanReview
}

// periodChange は直近の期間の数と、前の期間の数との比較。Percent は増減の割合（例: "+12%"）で、前の期間が 0 なら空。
type periodChange struct {
	Prev    int64
	Percent string
}

// comparePeriods は直近の期間 cur と前の期間 prev を比べる。割合は四捨五入した整数。
func comparePeriods(cur, prev int64) periodChange {
	c := periodChange{Prev: prev}
	if prev <= 0 {
		return c
	}
	pct := int64(math.Round(float64(cur-prev) / float64(prev) * 100))
	switch {
	case pct > 0:
		c.Percent = fmt.Sprintf("+%d%%", pct)
	case pct < 0:
		c.Percent = fmt.Sprintf("%d%%", pct)
	default:
		c.Percent = "±0%"
	}
	return c
}

// referrerRow は流入元の1行。Host は表示する名前で、空なら直接。上位に入らなかった流入元をまとめた行
// （analytics.OtherHost）は「その他」の文言になる。Bar は最も多い流入元を 100 とした横棒の長さ。
type referrerRow struct {
	Host  string
	Views int64
	Bar   float64
}

// referrerRows は流入元の一覧を、横棒の長さを付けて返す。lang は「その他」の文言の言語。
func referrerRows(refs []analytics.ReferrerViews, lang string) []referrerRow {
	rows := make([]referrerRow, 0, len(refs))
	var top int64
	for _, r := range refs {
		top = max(top, r.Views)
	}
	for _, r := range refs {
		row := referrerRow{Host: r.Host, Views: r.Views}
		if r.Host == analytics.OtherHost {
			row.Host = i18n.Translate(lang, "analytics_referrer_other")
		}
		if top > 0 {
			row.Bar = math.Round(float64(r.Views)*1000/float64(top)) / 10
		}
		rows = append(rows, row)
	}
	return rows
}

// trendChart は PV 推移の棒グラフ（サーバーで座標を計算した SVG）。
type trendChart struct {
	Width, Height int
	Bars          []trendBar
	Grid          []gridLine
	// BaselineY は棒の下端（0 の位置）。PlotLeft・PlotRight・PlotTop は描画領域の左右端と上端。
	BaselineY, PlotLeft, PlotRight, PlotTop float64
	// PlotHeight は描画領域の高さ（ホバー判定の列の高さ）。
	PlotHeight float64
	// FirstLabel・LastLabel は横軸の両端の日付。
	FirstLabel, LastLabel string
	// Empty は期間中の PV が 0 か。
	Empty bool
}

// trendBar は1日分の棒。Path は上端だけを角丸にした棒、HitX・HitWidth はホバー判定用の列。
type trendBar struct {
	Date, Label         string
	Views, Unique       int64
	Path                string
	HitX, HitWidth      float64
	TooltipX, TooltipY  float64
	IsToday, IsMaxValue bool
}

type dailyViewRow struct {
	analytics.DailyPoint
	ViewsPerVisitor string
}

// dailyViewRows は日別の集計を新しい日付から順に並べ、1人あたりの閲覧数を表示用に整える。
func dailyViewRows(points []analytics.DailyPoint) []dailyViewRow {
	rows := make([]dailyViewRow, 0, len(points))
	for _, point := range slices.Backward(points) {
		row := dailyViewRow{DailyPoint: point, ViewsPerVisitor: "—"}
		if point.Visitors > 0 {
			row.ViewsPerVisitor = fmt.Sprintf("%.1f", float64(point.Views)/float64(point.Visitors))
		}
		rows = append(rows, row)
	}
	return rows
}

// gridLine は横の目盛り線。
type gridLine struct {
	Y     float64
	Label string
}

// popularRow はよく読まれているページの1行。ID が空なら公開中の記事・ページと照合できなかったパス（Path）。
type popularRow struct {
	Rank        int
	ID          string         `db:"id"`
	Title       string         `db:"title"`
	Slug        string         `db:"slug"`
	Status      article.Status `db:"status"`
	Kind        article.Kind   `db:"kind"`
	Lang        string         `db:"lang"`
	PublishedAt *time.Time     `db:"published_at"`
	Views       int64
	// Path は照合できなかったページのパス（例: /tags/news）。ID があれば空。
	Path string
	// 公開中でも、外部表示で行き先が分からなければ PublicURL は空。
	Published bool
	PublicURL string
}

// handleDashboard は管理画面トップ（/admin）に、記事の状況と、直近30日の読者の数字（今日・前の期間との比較・推移・
// よく読まれているページ・流入元）を表示する。数字の出どころは analyticsView が1つ選ぶ。
func (s *Server) handleDashboard(c echo.Context) error {
	ctx := c.Request().Context()
	now := s.now().In(s.timeLocation())
	user := currentUser(c)
	data := dashboardData{RemoteSync: s.remoteSyncViewFor(user), TimeZone: now.Format("MST"),
		CanEditSettings: user.HasRole(auth.RoleAdmin)}
	pending := s.staticPendingCheck(ctx, now)
	if data.CanEditSettings {
		data.PublishAttention, data.PublishPending = s.dashboardPublishAttention(c, pending)
		if s.cfg.Desktop {
			data.BackupAttention = s.autoBackupView(false).needsAttention()
		}
	}

	var err error
	if data.Analytics, err = s.analyticsView(ctx, analyticsDays); err != nil {
		return err
	}
	if r := data.Analytics.Report; data.Analytics.Measurable() {
		data.ViewsChange = comparePeriods(r.Period.Views, r.PrevPeriod.Views)
		data.VisitorsChange = comparePeriods(r.Period.Visitors, r.PrevPeriod.Visitors)
		data.Trend = buildTrendChart(r.Daily)
		data.DailyViews = dailyViewRows(r.Daily)
		data.Referrers = referrerRows(r.Referrers, string(language(c)))
		if data.TopPages, err = s.topPageRows(ctx, r.TopPages); err != nil {
			return err
		}
	}
	// ダッシュボードの件数は記事・ページを合わせて数える（校閲待ちのページも見落とさない）。件数のリンク先の記事一覧と同じ記事
	// （公開サーバー接続中は「自分の記事」）を数える。
	counts, err := s.countByStatus("", s.now().UTC(), "", "", false, s.ownArticleSource(ctx, user))
	if err != nil {
		return err
	}
	data.Drafts, data.Reviews = counts[article.StatusDraft], counts[article.StatusReview]
	data.Scheduled = counts[article.StatusScheduled]
	if data.Onboarding, err = s.dashboardOnboarding(ctx, user, pending); err != nil {
		return err
	}
	if data.Onboarding.Show && !data.Onboarding.Destination {
		// 公開先を選ぶ案内は「はじめの3ステップ」の 2. にまとめ、下の対応項目に同じ案内（publish_panel）を重ねて出さない。
		data.PublishAttention = false
	}
	if s.aiEnabled() && user.HasRole(auth.RoleEditor, auth.RoleWriter) {
		// 公開サーバーの案は、公開サーバーの一覧を読んだ後に remote_sync.js がこの枠を描き直して加える（handleRemotePending）。
		if data.Proposals, err = s.proposalDashboardFor(c, nil); err != nil {
			return err
		}
	}
	return s.render(c, http.StatusOK, "dashboard", pageTitle(c, "dashboard"), data)
}

// topPageRows はよく読まれているページに、記事・ページのタイトルと開く先を付ける。記事 ID があればその記事、無ければ
// パスを公開中の記事・ページ（/articles/<slug>・/<slug>・トップに出しているページは /。英語は /en/ の下で、/en/ は
// トップのページの英語版）と照合する。出どころが照合済みで記事が無いと分かっているページ（Unmatched）は照合しない。
// 同じ記事に当たったパスはまとめる。照合できないパスはパスのまま出す。集計後に削除（ゴミ箱を空に）された記事は外す。
// 公開ページの URL は publicSiteOrigin があれば本番の URL、無ければこの PC の相対パス。
func (s *Server) topPageRows(ctx context.Context, pages []analytics.PageViews) ([]popularRow, error) {
	out := []popularRow{}
	if len(pages) == 0 {
		return out, nil
	}
	fronts, err := s.frontPageSlugs(ctx)
	if err != nil {
		return nil, err
	}
	type pathRef struct {
		kind       article.Kind
		slug, lang string
	}
	refs := make([]pathRef, len(pages))
	ids := []string{}
	slugs := []string{}
	for i, p := range pages {
		if p.ArticleID != "" {
			ids = append(ids, p.ArticleID)
			continue
		}
		if p.Unmatched {
			continue
		}
		if kind, slug, lang, ok := parsePublicPath(p.Path, fronts); ok {
			refs[i] = pathRef{kind, slug, lang}
			slugs = append(slugs, slug)
		}
	}
	byID := map[string]popularRow{}
	bySlug := map[string]popularRow{}
	if len(ids)+len(slugs) > 0 {
		query, args, err := sqlx.In(`SELECT id, title, slug, status, kind, COALESCE(NULLIF(lang, ''), 'ja') AS lang, published_at
			FROM articles WHERE id IN (?) OR slug IN (?)`, append(ids, ""), append(slugs, ""))
		if err != nil {
			return nil, err
		}
		var rows []popularRow
		if err := s.db.SelectContext(ctx, &rows, query, args...); err != nil {
			return nil, err
		}
		for _, r := range rows {
			byID[r.ID] = r
			bySlug[r.Slug] = r
		}
	}
	now := s.now()
	external := s.externalArticleSite()
	origin := s.publicSiteOrigin()
	index := map[string]int{} // 記事 ID または照合できなかったパス → out の位置
	for i, p := range pages {
		var row popularRow
		var ok bool
		if p.ArticleID != "" {
			row, ok = byID[p.ArticleID]
			if !ok {
				continue
			}
		} else if ref := refs[i]; ref.slug != "" {
			r, found := bySlug[ref.slug]
			// パスで照合するのは、読者に見えている同じ種類・言語の記事だけ。
			if found && r.Kind == ref.kind && r.Lang == ref.lang && r.Status != article.StatusDeleted &&
				article.IsVisible(&article.Article{Status: r.Status, PublishedAt: r.PublishedAt}, now) {
				row, ok = r, true
			}
		}
		key := row.ID
		if !ok {
			if p.Path == "" {
				continue
			}
			row = popularRow{Path: p.Path, Title: p.Title}
			key = "path:" + cleanPublicPath(p.Path)
		}
		// 未照合のパスと公開サーバーで集計したページは、PC の記事の状態によらず公開ページとして扱う。
		useSourcePath := !ok || (p.ArticleID != "" && p.Path != "")
		row.Published = useSourcePath || article.IsVisible(&article.Article{Status: row.Status, PublishedAt: row.PublishedAt}, now)
		if row.Published && !external {
			if useSourcePath {
				row.PublicURL = origin + cleanPublicPath(p.Path)
			} else {
				row.PublicURL = origin + publicURLPath(row.Kind, row.Slug, fronts.forLang(row.Lang), row.Lang)
			}
		}
		if at, seen := index[key]; seen {
			out[at].Views += p.Views
			continue
		}
		row.Views = p.Views
		index[key] = len(out)
		out = append(out, row)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Views > out[j].Views })
	for i := range out {
		out[i].Rank = i + 1
	}
	return out, nil
}

// cleanPublicPath は公開ページのパス（URL でもよい）から、クエリ・フラグメントを除いたパスを返す。
func cleanPublicPath(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.EscapedPath() == "" {
		return "/"
	}
	return u.EscapedPath()
}

// frontSlugs はトップに出しているページのスラッグを言語ごとに持つ。EN は日本語のトップのページの英語版（同じ翻訳の
// まとまりの公開中の英語のページ）で、無ければ空（/en/ はトップのページを出さない。publicIndex と同じ）。
type frontSlugs struct{ JA, EN string }

// forLang は lang（"en" なら英語、それ以外は日本語）のトップのページのスラッグを返す。
func (f frontSlugs) forLang(lang string) string {
	if lang == "en" {
		return f.EN
	}
	return f.JA
}

// frontPageSlugs はトップに出しているページのスラッグを、日本語（frontPageSlug）と英語版の両方について返す。
func (s *Server) frontPageSlugs(ctx context.Context) (frontSlugs, error) {
	st := s.loadSiteStructure(ctx)
	refs, err := s.resolveStructureRefs(ctx, SiteStructure{FrontPage: st.FrontPage}, false)
	if err != nil {
		return frontSlugs{}, err
	}
	f := frontSlugs{JA: resolvedFrontPage(st, refs)}
	if en, ok := refs.EnPages[f.JA]; ok && f.JA != "" {
		f.EN = en.Slug
	}
	return f, nil
}

// parsePublicPath は公開ページのパスから、記事（/articles/<slug>）・ページ（/<slug>）・トップに出しているページ（/）の
// 種類・スラッグ・言語を読み取る。英語は /en/ の下で、/en/ は英語のトップのページ（fronts.EN）。末尾の / と
// index.html（静的に書き出したサイト）は無視する。記事・ページでないパス（一覧・タグなど）なら ok=false。
func parsePublicPath(raw string, fronts frontSlugs) (kind article.Kind, slug, lang string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", "", "", false
	}
	p := strings.TrimSuffix(u.Path, "index.html")
	if p != "/" {
		p = strings.TrimSuffix(p, "/")
	}
	lang = "ja"
	if p == "/en" || strings.HasPrefix(p, "/en/") {
		lang, p = "en", strings.TrimPrefix(p, "/en")
		if p == "" {
			p = "/"
		}
	}
	switch {
	case p == "/articles":
		return "", "", "", false
	case p == "/":
		front := fronts.forLang(lang)
		if front == "" {
			return "", "", "", false
		}
		return article.KindPage, front, lang, true
	case strings.HasPrefix(p, "/articles/"):
		slug = strings.TrimPrefix(p, "/articles/")
		kind = article.KindPost
	case strings.HasPrefix(p, "/"):
		slug = strings.TrimPrefix(p, "/")
		kind = article.KindPage
	}
	if slug == "" || strings.Contains(slug, "/") {
		return "", "", "", false
	}
	return kind, slug, lang, true
}

// publicSiteOrigin は公開ページの URL の起点（末尾の / なし）を返す。公開サイトの URL（base_url）がループバック
// 以外ならそれ、無ければ公開サーバーの URL（スキーム+ホスト）。どちらも無ければ空（この PC の相対パスで開く）。
func (s *Server) publicSiteOrigin() string {
	if base := strings.TrimRight(s.getSetting("base_url", s.getBaseURL()), "/"); base != "" {
		if u, err := url.Parse(base); err == nil && u.Scheme != "" && u.Host != "" && !isLoopbackHost(u.Hostname()) {
			return base
		}
	}
	if remote := s.loadRemoteConfig().URL; remote != "" {
		if u, err := url.Parse(remote); err == nil && u.Scheme != "" && u.Host != "" && !isLoopbackHost(u.Hostname()) {
			return u.Scheme + "://" + u.Host
		}
	}
	return ""
}

// buildTrendChart は日ごとの閲覧数（古い順・最後が今日）の棒グラフを組み立てる。
func buildTrendChart(points []analytics.DailyPoint) trendChart {
	ch := trendChart{
		Width: chartWidth, Height: chartHeight,
		PlotLeft: chartLeft, PlotRight: chartWidth - chartRight, PlotTop: chartTop,
		BaselineY: chartHeight - chartBottom, PlotHeight: chartHeight - chartBottom - chartTop,
	}
	var max int64
	for i, p := range points {
		max = maxInt64(max, p.Views)
		label := p.Date
		if d, err := time.Parse(analyticsDate, p.Date); err == nil {
			label = d.Format("1/2")
		}
		ch.Bars = append(ch.Bars, trendBar{Date: p.Date, Label: label, Views: p.Views, Unique: p.Visitors, IsToday: i == len(points)-1})
	}
	ch.Empty = max == 0
	top := niceCeil(max)
	plotHeight := ch.PlotHeight
	for _, v := range []int64{top / 2, top} {
		ch.Grid = append(ch.Grid, gridLine{Y: ch.BaselineY - plotHeight*float64(v)/float64(top), Label: formatCount(v)})
	}
	if len(ch.Bars) == 0 {
		return ch
	}
	slot := (ch.PlotRight - ch.PlotLeft) / float64(len(ch.Bars))
	for i := range ch.Bars {
		b := &ch.Bars[i]
		x := ch.PlotLeft + slot*float64(i)
		b.HitX, b.HitWidth = x, slot
		b.TooltipX = x + slot/2
		h := plotHeight * float64(b.Views) / float64(top)
		b.TooltipY = ch.BaselineY - h
		b.IsMaxValue = b.Views == max && max > 0
		if b.Views > 0 {
			b.Path = barPath(x+chartBarGap/2, ch.BaselineY-h, slot-chartBarGap, h)
		}
	}
	ch.FirstLabel, ch.LastLabel = ch.Bars[0].Label, ch.Bars[len(ch.Bars)-1].Label
	return ch
}

// barPath は下端が直角・上端だけ角丸の棒の SVG パス。低い棒は角丸の半径を高さに合わせて縮める。
func barPath(x, y, w, h float64) string {
	r := min(chartBarEdge, w/2, h)
	bottom := y + h
	return fmt.Sprintf("M%.1f %.1fV%.1fQ%.1f %.1f %.1f %.1fH%.1fQ%.1f %.1f %.1f %.1fV%.1fZ",
		x, bottom, y+r, x, y, x+r, y, x+w-r, x+w, y, x+w, y+r, bottom)
}

// niceCeil は v 以上で、目盛りに使いやすい値（2・3・4・5・6・8・10 × 10^n。半分の目盛りも切りのよい数になる）を返す。
// 最小は 10。最大値との差を小さくし、グラフの上部に空きを作りすぎない。
func niceCeil(v int64) int64 {
	if v <= 10 {
		return 10
	}
	base := int64(1)
	for base*10 < v {
		base *= 10
	}
	for _, m := range []int64{2, 3, 4, 5, 6, 8, 10} {
		if base*m >= v {
			return base * m
		}
	}
	return base * 10
}

// formatCount は 1,234 のように3桁区切りで数を返す。
func formatCount(n int64) string {
	if n < 0 {
		return "-" + formatCount(-n)
	}
	s := fmt.Sprint(n)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// recordView は公開記事の閲覧を PV として記録する（非同期・Cookie 不使用）。流入元は Referer のホスト名だけを
// 記録し、このサイト自身（要求のホスト名・公開サイトの URL）からの移動は直接として数える。
// 先読み（prefetch）・HEAD・静的エクスポート（「サイトに反映」）の内部要求・ログイン中の編集部員の閲覧
// （Config.CountStaffViews が false のとき）は数えない。
// Bot の除外と、IP・User-Agent の日替わりソルト付きハッシュ化は analytics.Service が行う。
func (s *Server) recordView(c echo.Context, articleID string) {
	r := c.Request()
	if s.analytics == nil || r.Method != http.MethodGet || isPrefetch(r) || isStaticExport(c) {
		return
	}
	if !s.cfg.CountStaffViews && s.isStaff(c) {
		return
	}
	referrer := analytics.ReferrerHost(r.Referer(), r.Host)
	if referrer != "" {
		// リバースプロキシの後ろなどで要求のホスト名が公開サイトの URL と違っても、サイト内の移動は直接にする。
		if u, err := url.Parse(s.getSetting("base_url", s.getBaseURL())); err == nil && analytics.ReferrerHost(r.Referer(), u.Host) == "" {
			referrer = ""
		}
	}
	s.analytics.RecordViewFrom(articleID, c.RealIP(), r.UserAgent(), referrer)
}

// isPrefetch はブラウザの先読み・事前レンダリングの要求かを返す。読者が実際に開いた閲覧ではない。
func isPrefetch(r *http.Request) bool {
	for _, h := range []string{"Sec-Purpose", "Purpose", "X-Purpose", "X-Moz"} {
		if v := strings.ToLower(r.Header.Get(h)); strings.Contains(v, "prefetch") || strings.Contains(v, "preview") {
			return true
		}
	}
	return false
}

// isStaff はログイン中の管理画面ユーザー（有効なセッション Cookie を持つ）からの要求かを返す。
// 一般の読者は Cookie を持たないため、DB を引くのはセッション Cookie がある要求だけ。
func (s *Server) isStaff(c echo.Context) bool {
	cookie, err := c.Cookie(s.cookies.Session)
	if err != nil || cookie.Value == "" {
		return false
	}
	_, err = auth.ValidateSession(s.db, cookie.Value)
	return err == nil
}
