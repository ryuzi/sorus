package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"sorus/internal/analytics"
	"sorus/internal/article"
)

// fakeAnalytics は外部の出どころ（Cloudflare Web Analytics など）の代わり。err があれば取得に失敗する。
type fakeAnalytics struct {
	report analytics.Report
	views  map[string]int64
	err    error
}

func (f fakeAnalytics) Report(context.Context, int) (analytics.Report, error) { return f.report, f.err }
func (f fakeAnalytics) ArticleViews(context.Context, int) (map[string]int64, error) {
	return f.views, f.err
}

// noticeError は取得できなかった理由を i18n キーで伝える外部の出どころのエラー。
type noticeError struct{ key string }

func (e noticeError) Error() string     { return "external analytics: token rejected" }
func (e noticeError) NoticeKey() string { return e.key }

// useAnalyticsCandidates は外部の出どころ（externalAnalyticsCandidates）を差し替える。
func useAnalyticsCandidates(t *testing.T, cands ...analyticsCandidate) {
	t.Helper()
	prev := extraAnalyticsCandidates
	extraAnalyticsCandidates = func(*Server) []analyticsCandidate { return cands }
	onCleanup(t, func() { extraAnalyticsCandidates = prev })
}

// externalReport は外部の出どころが返す30日分の数字。今日が 11 PV、直近30日が 300 PV（前の30日は 200 PV）。
func externalReport() analytics.Report {
	today := time.Now().In(jst)
	r := analytics.Report{
		Source: analytics.SourceCloudflare,
		Today:  analytics.Totals{Views: 11, Visitors: 7}, Yesterday: analytics.Totals{Views: 3, Visitors: 2},
		Period: analytics.Totals{Views: 300, Visitors: 120}, PrevPeriod: analytics.Totals{Views: 200, Visitors: 100},
		TopPages: []analytics.PageViews{
			{Path: "/articles/keion-live", Views: 90},
			{Path: "/tags/news?utm=x", Views: 40},
			{Path: "/", Views: 30},
			{Path: "/articles/keion-live/", Views: 10}, // 末尾の / 違いは同じ記事にまとめる
			{Path: "/articles/secret-draft", Views: 5}, // 下書きは記事と照合しない
		},
		Referrers: []analytics.ReferrerViews{{Host: "news.google.com", Views: 50}, {Host: "", Views: 25}},
	}
	for i := range analyticsDays {
		d := today.AddDate(0, 0, i-(analyticsDays-1)).Format(analyticsDate)
		r.Daily = append(r.Daily, analytics.DailyPoint{Date: d})
	}
	r.Daily[analyticsDays-1].Views, r.Daily[analyticsDays-1].Visitors = 11, 7
	return r
}

// 出どころの選び方: 外部の出どころで取得できた最初のもの → 内蔵の集計（サーバー版）→ 測れない（デスクトップ版）。
// 外部で取得に失敗したら内蔵の数字に理由を添え、理由のキーを持つエラーならそのキーを出す。
func TestAnalyticsViewSelectsSource(t *testing.T) {
	env := newPublicEnv(t)
	keion := env.articleIDBySlug("keion-live")
	seedViews(t, env, keion, 0, 42, 40)
	ctx := context.Background()
	view := func() analyticsView {
		t.Helper()
		v, err := env.server.analyticsView(ctx, analyticsDays)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	// サーバー版で外部をつないでいなければ内蔵の集計。
	v := view()
	if v.State != analyticsOK || v.Report.Source != analytics.SourceBuiltin || v.SourceLabel != analyticsLabelBuiltin || v.Notice != "" ||
		v.Report.Today.Views != 42 || len(v.Report.Daily) != analyticsDays || v.Days != analyticsDays {
		t.Fatalf("builtin view = %+v", v)
	}
	articleViews := func() (map[string]int64, analyticsView) {
		t.Helper()
		views, v, err := env.server.articleViews(ctx, analyticsDays)
		if err != nil {
			t.Fatal(err)
		}
		return views, v
	}
	if views, av := articleViews(); views[keion] != 42 || av.State != analyticsOK || av.SourceLabel != analyticsLabelBuiltin {
		t.Errorf("builtin article views = %v (%+v)", views, av)
	}

	// 外部で取得できたら外部の数字（詳しい画面の URL も外部のもの）。
	ext := analyticsCandidate{Name: analytics.SourceCloudflare, SourceLabel: "analytics_test_source", DetailURL: "https://dash.example/cf",
		Provider: fakeAnalytics{report: externalReport(), views: map[string]int64{keion: 777}}}
	useAnalyticsCandidates(t, ext)
	v = view()
	if v.State != analyticsOK || v.Report.Source != analytics.SourceCloudflare || v.SourceLabel != "analytics_test_source" ||
		v.DetailURL != "https://dash.example/cf" || v.Notice != "" || v.Report.Today.Views != 11 {
		t.Fatalf("external view = %+v", v)
	}
	if views, av := articleViews(); views[keion] != 777 || av.State != analyticsOK || av.SourceLabel != "analytics_test_source" {
		t.Errorf("external article views = %v (%+v)", views, av)
	}

	// 外部で失敗したら内蔵の数字と、取得できなかった理由。
	failing := analyticsCandidate{Name: analytics.SourceCloudflare, SourceLabel: "analytics_test_source", DetailURL: "https://dash.example/cf",
		Provider: fakeAnalytics{err: errors.New("dial tcp: timeout")}}
	useAnalyticsCandidates(t, failing)
	v = view()
	if v.State != analyticsFallback || v.Report.Source != analytics.SourceBuiltin || v.SourceLabel != analyticsLabelBuiltin ||
		v.Notice != analyticsNoticeExternalError || v.Report.Today.Views != 42 || v.DetailURL != "" {
		t.Fatalf("fallback view = %+v", v)
	}
	// 記事ごとの数字も同じ順で選び、同じく内蔵の数字に戻る。
	if views, av := articleViews(); views[keion] != 42 || av.State != analyticsFallback || av.Notice != analyticsNoticeExternalError {
		t.Errorf("fallback article views = %v (%+v)", views, av)
	}
	useAnalyticsCandidates(t, analyticsCandidate{Name: analytics.SourceCloudflare, Provider: fakeAnalytics{err: noticeError{"analytics_test_notice"}}})
	if v = view(); v.State != analyticsFallback || v.Notice != "analytics_test_notice" {
		t.Fatalf("fallback with a notice key = %+v", v)
	}
	// 前の候補が失敗しても、後ろの候補で取得できればその数字と、前の候補で取得できなかった理由（直す理由に気づけるように）。
	// 汎用の理由は「この SORUS が数えた数字」と書かない文にする。
	useAnalyticsCandidates(t, failing, ext)
	if v = view(); v.State != analyticsFallback || v.SourceLabel != "analytics_test_source" || v.Notice != analyticsNoticeExternalErrorUnmeasurable ||
		v.Report.Source != analytics.SourceCloudflare {
		t.Fatalf("second candidate view = %+v", v)
	}
	if views, av := articleViews(); views[keion] != 777 || av.SourceLabel != "analytics_test_source" || av.Notice != analyticsNoticeExternalErrorUnmeasurable {
		t.Errorf("second candidate article views = %v (%+v)", views, av)
	}
	useAnalyticsCandidates(t, analyticsCandidate{Name: analytics.SourceCloudflare, Provider: fakeAnalytics{err: noticeError{"analytics_test_notice"}}}, ext)
	if v = view(); v.State != analyticsFallback || v.SourceLabel != "analytics_test_source" || v.Notice != "analytics_test_notice" {
		t.Fatalf("second candidate view with a notice key = %+v", v)
	}
	// 数字を読めない出どころ（公開サーバーの応答の問題など）は、無通知で飛ばさず、理由を添えて内蔵の数字に
	// 切り替える。後ろの出どころが取得できればそちらを使う（理由は残す）。
	remoteFailed := analyticsCandidate{Name: analytics.SourceRemote, SourceLabel: "analytics_test_remote",
		Provider: fakeAnalytics{err: noticeError{analyticsNoticeRemoteFailed}}}
	useAnalyticsCandidates(t, remoteFailed)
	if v = view(); v.State != analyticsFallback || v.SourceLabel != analyticsLabelBuiltin || v.Notice != analyticsNoticeRemoteFailed {
		t.Fatalf("view with a failing remote source = %+v", v)
	}
	if views, av := articleViews(); views[keion] != 42 || av.State != analyticsFallback || av.Notice != analyticsNoticeRemoteFailed {
		t.Errorf("article views with a failing remote source = %v (%+v)", views, av)
	}
	useAnalyticsCandidates(t, remoteFailed, ext)
	if v = view(); v.State != analyticsFallback || v.SourceLabel != "analytics_test_source" || v.Notice != analyticsNoticeRemoteFailed ||
		v.Report.Source != analytics.SourceCloudflare {
		t.Fatalf("view after a failing remote source = %+v", v)
	}
	if views, av := articleViews(); views[keion] != 777 || av.State != analyticsFallback || av.SourceLabel != "analytics_test_source" || av.Notice != analyticsNoticeRemoteFailed {
		t.Errorf("article views after a failing remote source = %v (%+v)", views, av)
	}

	// デスクトップ版は内蔵の集計で数えられない。外部も取得できなければ測れない（理由は出さず、案内だけ）。
	env.server.cfg.Desktop = true
	onCleanup(t, func() { env.server.cfg.Desktop = false })
	useAnalyticsCandidates(t)
	if v = view(); v.State != analyticsUnmeasurable || v.Measurable() || v.Notice != "" {
		t.Fatalf("desktop view = %+v", v)
	}
	if views, av := articleViews(); views != nil || av.Measurable() {
		t.Errorf("article views while unmeasurable = %v (%+v)", views, av)
	}
	useAnalyticsCandidates(t, failing)
	if v = view(); v.State != analyticsUnmeasurable {
		t.Fatalf("desktop view with a failing candidate = %+v", v)
	}
	// 測れない構成でも、外部の失敗の理由は残す（公開サーバーの応答の問題に気づけるように）。
	useAnalyticsCandidates(t, remoteFailed)
	if v = view(); v.State != analyticsUnmeasurable || v.Notice != analyticsNoticeRemoteFailed {
		t.Fatalf("desktop view with a failing remote source = %+v", v)
	}
	useAnalyticsCandidates(t, ext)
	if v = view(); v.State != analyticsOK || v.Report.Source != analytics.SourceCloudflare {
		t.Fatalf("desktop view with an external source = %+v", v)
	}
}

// デスクトップ版（読者の訪問が届かない）で外部もつないでいなければ、数字・グラフ・記事一覧の列・編集画面の1行を出さず、
// 理由と選べる道（外部の解析サービス・公開サーバー）を出す。内蔵の集計にデータがあっても出さない。
func TestDashboardUnmeasurableInDesktopMode(t *testing.T) {
	env, _ := newDesktopEnv(t)
	c := env.completeSetup()
	id := c.createArticle("公開中の記事", "本文")
	if _, err := env.db.Exec(`UPDATE articles SET status = 'published', published_at = ?, slug = 'published-one' WHERE id = ?`,
		time.Now().UTC().Add(-time.Hour), id); err != nil {
		t.Fatal(err)
	}
	seedViews(t, env, id, 0, 1234, 10)

	res := c.get("/admin")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `id="analytics-unmeasurable"`, "この PC の SORUS では、読まれた数を数えられません",
		"公開したサイトへの訪問は、この PC には届かないためです。", "外部の解析サービス（Cloudflare Web Analytics・Google Analytics など）をつなぐ",
		`href="/admin/settings/general#analytics"`, "SORUS の公開サーバーで公開する", `href="/admin/settings/remote"`)
	expectNotContains(t, res.Body, `id="stat-today-views"`, `class="pv-chart`, `id="popular-articles"`, `id="referrers"`,
		`id="analytics-source"`, `id="analytics-external-setup"`, `id="analytics-notice"`, "1,234", `id="analytics-ask-admin"`)

	list := c.get("/admin/articles?status=published")
	expectStatus(t, list, http.StatusOK)
	expectContains(t, list.Body, "公開中の記事")
	expectNotContains(t, list.Body, `class="article-views`, "閲覧数（30日）", `id="article-views-source"`)
	edit := c.get("/admin/articles/" + id + "/edit")
	expectStatus(t, edit, http.StatusOK)
	expectNotContains(t, edit.Body, `id="article-views-line"`, "回読まれています")

	// 詳しい画面の URL を設定してあれば、案内と一緒に開くボタンを出す。
	if err := upsertSetting(env.db, "analytics_dashboard_url", "https://dash.cloudflare.com/abc/web-analytics"); err != nil {
		t.Fatal(err)
	}
	expectContains(t, c.get("/admin").Body, `id="analytics-external-link" href="https://dash.cloudflare.com/abc/web-analytics"`, `id="analytics-unmeasurable"`)

	// 英語の画面。
	c.useEnglish()
	en := c.get("/admin").Body
	expectContains(t, en, "This SORUS on your PC cannot count readers", "Open Analytics in General settings", "Open publish server settings")

	// 外部の出どころから取得できれば、デスクトップ版でも数字を出す。
	useAnalyticsCandidates(t, analyticsCandidate{Name: analytics.SourceCloudflare, SourceLabel: "analytics_test_source",
		Provider: fakeAnalytics{report: externalReport(), views: map[string]int64{id: 5}}})
	expectContains(t, c.get("/admin").Body, `id="stat-today-views"`, "analytics_test_source")
	expectNotContains(t, c.get("/admin").Body, `id="analytics-unmeasurable"`)
	expectContains(t, c.get("/admin/articles?status=published").Body, `class="article-views`)
}

// 外部の出どころの数字: ダッシュボード（今日・前の期間との増減・推移・よく読まれているページ・流入元）、記事一覧の列、
// 編集画面の1行が、すべて同じ出どころの数字と出どころの1行を出す。パスは公開中の記事と照合してタイトルと開く先を付ける。
func TestDashboardShowsExternalSource(t *testing.T) {
	env := newPublicEnv(t)
	keion := env.articleIDBySlug("keion-live")
	seedViews(t, env, keion, 0, 5555, 1) // 内蔵の集計は出さない
	useAnalyticsCandidates(t, analyticsCandidate{Name: analytics.SourceCloudflare, SourceLabel: "analytics_test_source",
		DetailURL: "https://dash.example/cf", Provider: fakeAnalytics{report: externalReport(), views: map[string]int64{keion: 777}}})

	c := env.loggedIn(studentA)
	res := c.get("/admin")
	expectStatus(t, res, http.StatusOK)
	body := res.Body
	expectContains(t, body, `<p id="analytics-source" class="mt-0.5 text-xs text-neutral-500">analytics_test_source</p>`,
		`id="analytics-external-link" href="https://dash.example/cf"`, "前の30日より &#43;50%", "前の30日より &#43;20%", "昨日 3")
	expectNotContains(t, body, "5,555", `id="analytics-notice"`, `id="analytics-unmeasurable"`)
	tile := body[indexOf(t, body, `id="stat-today-views"`):]
	expectContains(t, tile[:strings.Index(tile, "</div>")], ">11<")

	// よく読まれているページ: 同じ記事のパスはまとめ（90 + 10）、照合できないパスはパスのまま、/ はトップページ。
	pop := body[indexOf(t, body, `id="popular-articles"`):]
	pop = pop[:strings.Index(pop, "</section>")]
	iKeion, iTags, iHome, iDraft := strings.Index(pop, "軽音楽部の新歓ライブ"), strings.Index(pop, "/tags/news?utm=x"),
		strings.Index(pop, "トップページ"), strings.Index(pop, "/articles/secret-draft")
	if iKeion < 0 || iTags < 0 || iHome < 0 || iDraft < 0 || !(iKeion < iTags && iTags < iHome && iHome < iDraft) {
		t.Errorf("top pages order (keion=%d tags=%d home=%d draft=%d)", iKeion, iTags, iHome, iDraft)
	}
	expectContains(t, pop, `href="`+testBaseURL+`/articles/keion-live"`, "100</span> PV", `href="`+testBaseURL+`/tags/news"`,
		`href="`+testBaseURL+`/"`, `href="`+testBaseURL+`/articles/secret-draft"`, `href="/admin/articles/`+keion+`/edit" class="popular-edit`)
	if n := strings.Count(pop, `class="popular-edit`); n != 1 {
		t.Errorf("edit buttons = %d, want 1 (only the matched article)", n)
	}
	expectNotContains(t, pop, "未公開の下書き記事")

	// 流入元: ホスト名と直接。横棒は最も多い流入元を 100 とする。
	refs := body[indexOf(t, body, `id="referrers"`):]
	refs = refs[:strings.Index(refs, "</section>")]
	expectContains(t, refs, "news.google.com", "直接（ブックマーク・URL の入力など）", `width="100"`, `width="50"`)
	if strings.Index(refs, "news.google.com") > strings.Index(refs, "直接（") {
		t.Error("referrers are not ordered by views")
	}

	list := c.get("/admin/articles?status=published").Body
	row := list[indexOf(t, list, `data-article-id="`+keion+`"`):]
	expectContains(t, row[:strings.Index(row, "</tr>")], `tabular-nums text-neutral-600">777</td>`)
	expectContains(t, list, "閲覧数（30日）: analytics_test_source")

	edit := c.get("/admin/articles/" + keion + "/edit").Body
	expectContains(t, edit, `<span id="article-views-line" class="text-xs text-neutral-500">直近30日で 777 回読まれています<span class="text-neutral-400"> · analytics_test_source</span></span>`)
}

// 外部の出どころで取得できなければ、内蔵の数字を出し、理由を1行で出す。
func TestDashboardFallsBackToBuiltin(t *testing.T) {
	env := newPublicEnv(t)
	keion := env.articleIDBySlug("keion-live")
	seedViews(t, env, keion, 0, 42, 40)
	useAnalyticsCandidates(t, analyticsCandidate{Name: analytics.SourceCloudflare, SourceLabel: "analytics_test_source",
		Provider: fakeAnalytics{err: errors.New("401 Unauthorized")}})

	c := env.loggedIn(admin)
	body := c.get("/admin").Body
	expectContains(t, body, `<p id="analytics-notice" role="status" class="notice notice-warn mb-4">外部の解析サービスから数字を取得できなかったため、この SORUS が数えた数字を表示しています。</p>`,
		`id="analytics-source" class="mt-0.5 text-xs text-neutral-500">この SORUS が数えた数字です</p>`, `id="stat-today-views"`)
	tile := body[indexOf(t, body, `id="stat-today-views"`):]
	expectContains(t, tile[:strings.Index(tile, "</div>")], ">42<")
	expectNotContains(t, body, "analytics_test_source", "401 Unauthorized")
	row := c.get("/admin/articles?status=published").Body
	row = row[indexOf(t, row, `data-article-id="`+keion+`"`):]
	expectContains(t, row[:strings.Index(row, "</tr>")], `tabular-nums text-neutral-600">42</td>`)
	c.useEnglish()
	expectContains(t, c.get("/admin").Body, "Could not get numbers from the external analytics service")
}

// 編集画面: 公開中の記事にだけ、直近30日の閲覧数と出どころを1行で出す（下書き・予約は出さない）。
func TestArticleEditShowsRecentViews(t *testing.T) {
	t.Parallel()
	env := newPublicEnv(t)
	keion, draft := env.articleIDBySlug("keion-live"), env.articleIDBySlug("secret-draft")
	seedViews(t, env, keion, 0, 1000, 10)
	seedViews(t, env, keion, 29, 234, 10)
	seedViews(t, env, keion, 30, 9000, 10) // 直近30日の外
	c := env.loggedIn(admin)
	edit := c.get("/admin/articles/" + keion + "/edit").Body
	expectContains(t, edit, `<span id="article-views-line" class="text-xs text-neutral-500">直近30日で 1,234 回読まれています<span class="text-neutral-400"> · この SORUS が数えた数字です</span></span>`)
	expectNotContains(t, c.get("/admin/articles/"+draft+"/edit").Body, `id="article-views-line"`)
	expectNotContains(t, c.get("/admin/articles/"+env.articleIDBySlug("scheduled")+"/edit").Body, `id="article-views-line"`)
	// 読まれていない公開中の記事は 0 回。
	expectContains(t, c.get("/admin/articles/"+env.articleIDBySlug("library-room")+"/edit").Body, "直近30日で 0 回読まれています")
	c.useEnglish()
	expectContains(t, c.get("/admin/articles/"+keion+"/edit").Body, "Read 1,234 times in the last 30 days", "Counted by this SORUS")
}

// 公開ページの閲覧の流入元は、Referer のホスト名だけを日ごとに数える。自分のサイト（要求のホスト名・公開サイトの URL）・
// 空・解析できない Referer は直接。Bot・ログイン中の編集部員・先読みは数えない。パス・クエリ・IP は保存しない。
func TestPublicPageViewsRecordReferrerHost(t *testing.T) {
	t.Parallel()
	env := newPublicEnv(t)
	reader := env.newClient()
	view := func(ua, referer string, extra map[string]string) {
		t.Helper()
		h := map[string]string{"Referer": referer}
		for k, v := range extra {
			h[k] = v
		}
		expectStatus(t, reader.getAs("/articles/keion-live", ua, h), http.StatusOK)
	}
	view(browserUA, "https://www.Google.com/search?q=private+words", nil)
	view(browserUA, "https://www.google.com/", nil)
	view(browserUA, "https://t.co/abcdef", nil)
	view(browserUA, "", nil)
	view(browserUA, env.srv.URL+"/articles/library-room", nil) // 同じサイト内の移動
	view(browserUA, testBaseURL+"/", nil)                      // 公開サイトの URL からの移動
	view(browserUA, "not a url", nil)
	view("Mozilla/5.0 (compatible; Googlebot/2.1)", "https://www.bing.com/", nil)
	view(browserUA, "https://www.bing.com/", map[string]string{"Sec-Purpose": "prefetch"})
	staff := env.loggedIn(studentA)
	expectStatus(t, staff.getAs("/articles/keion-live", browserUA, map[string]string{"Referer": "https://www.bing.com/"}), http.StatusOK)
	env.flushAnalytics()

	var rows []struct {
		Host  string `db:"host"`
		Views int64  `db:"views"`
	}
	if err := env.db.Select(&rows, `SELECT host, SUM(views) AS views FROM referrer_views_daily GROUP BY host ORDER BY host`); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, r := range rows {
		got[r.Host] = r.Views
	}
	if len(got) != 3 || got[""] != 4 || got["www.google.com"] != 2 || got["t.co"] != 1 {
		t.Errorf("referrer views = %v, want direct 4, www.google.com 2, t.co 1", got)
	}
	if n := env.countRows(`SELECT COALESCE(SUM(views), 0) FROM site_views_daily`); n != 7 {
		t.Errorf("site views = %d, want 7", n)
	}
	var cols []string
	if err := env.db.Select(&cols, `SELECT name FROM pragma_table_info('referrer_views_daily')`); err != nil {
		t.Fatal(err)
	}
	if strings.Join(cols, ",") != "date,host,views" {
		t.Errorf("referrer_views_daily columns = %v, want only date, host, views", cols)
	}

	// ダッシュボードの流入元に出る。
	body := env.loggedIn(admin).get("/admin").Body
	refs := body[indexOf(t, body, `id="referrers"`):]
	refs = refs[:strings.Index(refs, "</section>")]
	expectContains(t, refs, "www.google.com", "t.co", "直接（ブックマーク・URL の入力など）")
	expectNotContains(t, refs, "private", "search")
}

// 基本設定の「アクセス解析」は1か所にまとまり、計測タグ・詳細なアクセス解析の URL（任意）と、内蔵の集計が使える条件の説明を持つ。
func TestGeneralSettingsAnalyticsSection(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	body := adm.get("/admin/settings/general").Body
	sec := body[indexOf(t, body, `<fieldset id="analytics"`):]
	sec = sec[:strings.Index(sec, "</fieldset>")]
	expectContains(t, sec, `<legend class="sr-only">アクセス解析</legend>`, "計測タグ（任意）", "詳細なアクセス解析の URL（任意）",
		"サーバー版の SORUS が公開サイトを配信しているときは", "読者の訪問がこの PC に届かないため", "外部の解析サービスの計測タグを貼ると",
		`name="analytics_tag"`, `name="analytics_dashboard_url"`)
	if strings.Index(sec, `name="analytics_tag"`) > strings.Index(sec, `name="analytics_dashboard_url"`) {
		t.Error("the tracking tag must come before the detailed analytics URL")
	}
	if n := strings.Count(body, `name="analytics_tag"`); n != 1 {
		t.Errorf("analytics_tag fields = %d, want 1", n)
	}
	adm.useEnglish()
	en := adm.get("/admin/settings/general").Body
	expectContains(t, en, `<legend class="sr-only">Analytics</legend>`, "Tracking tag (optional)", "Detailed analytics URL (optional)")
}

func TestComparePeriods(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		cur, prev int64
		want      periodChange
	}{
		{120, 100, periodChange{100, "+20%"}},
		{80, 100, periodChange{100, "-20%"}},
		{100, 100, periodChange{100, "±0%"}},
		{1, 3, periodChange{3, "-67%"}},
		{5, 0, periodChange{0, ""}},
		{0, 0, periodChange{0, ""}},
	} {
		if got := comparePeriods(tc.cur, tc.prev); got != tc.want {
			t.Errorf("comparePeriods(%d, %d) = %+v, want %+v", tc.cur, tc.prev, got, tc.want)
		}
	}
}

func TestParsePublicPath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path, front, kind, slug, lang string
		ok                            bool
	}{
		{"/articles/keion-live", "", "post", "keion-live", "ja", true},
		{"/articles/keion-live/", "", "post", "keion-live", "ja", true},
		{"/articles/keion-live/index.html", "", "post", "keion-live", "ja", true},
		{"https://media.example.ac.jp/articles/keion-live?ref=x", "", "post", "keion-live", "ja", true},
		{"/articles/%E5%AD%A6%E5%9C%92%E7%A5%AD", "", "post", "学園祭", "ja", true},
		{"/en/articles/hello", "", "post", "hello", "en", true},
		{"/research", "", "page", "research", "ja", true},
		{"/en/research/", "", "page", "research", "en", true},
		{"/", "research", "page", "research", "ja", true},
		{"/en/", "research", "page", "research", "en", true},
		{"/", "", "", "", "", false},
		{"/articles/", "", "", "", "", false},
		{"/articles/page/2", "", "", "", "", false},
		{"/tags/news", "", "", "", "", false},
		{"%zz", "", "", "", "", false},
	} {
		kind, slug, lang, ok := parsePublicPath(tc.path, frontSlugs{JA: tc.front, EN: tc.front})
		if ok != tc.ok || string(kind) != tc.kind || slug != tc.slug || lang != tc.lang {
			t.Errorf("parsePublicPath(%q, %q) = %q, %q, %q, %v; want %q, %q, %q, %v", tc.path, tc.front, kind, slug, lang, ok, tc.kind, tc.slug, tc.lang, tc.ok)
		}
	}
	// /en/ は英語のトップのページ（日本語のトップのページの英語版）。英語版が無ければ、トップのページとは照合しない。
	fronts := frontSlugs{JA: "welcome", EN: "welcome-en"}
	if kind, slug, lang, ok := parsePublicPath("/en/", fronts); !ok || kind != article.KindPage || slug != "welcome-en" || lang != "en" {
		t.Errorf("parsePublicPath(/en/) = %q, %q, %q, %v; want page welcome-en en", kind, slug, lang, ok)
	}
	if _, slug, _, ok := parsePublicPath("/", fronts); !ok || slug != "welcome" {
		t.Errorf("parsePublicPath(/) = %q, %v; want welcome", slug, ok)
	}
	if _, _, _, ok := parsePublicPath("/en/", frontSlugs{JA: "welcome"}); ok {
		t.Error("parsePublicPath(/en/) matched the Japanese front page without an English translation")
	}
}

// よく読まれているページの /en/ は、英語のトップのページ（同じ翻訳のまとまりの英語のページ）のタイトルと記事 ID を付け、
// 開く先を /en/ にする（日本語のトップのページのスラッグで照合して、英語のトップが照合できなかった不具合の再現）。
func TestTopPagesEnglishFrontPage(t *testing.T) {
	t.Parallel()
	env := newPublicEnv(t)
	ja := seedArticle(t, env.db, article.Article{Title: "ようこそ", Slug: "welcome", Kind: article.KindPage, ContentMarkdown: "本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), Lang: "ja", TranslationGroupID: "grp-front"})
	en := seedArticle(t, env.db, article.Article{Title: "Welcome", Slug: "welcome-en", Kind: article.KindPage, ContentMarkdown: "Body",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), Lang: "en", TranslationGroupID: "grp-front"})
	if err := env.server.saveSiteStructure(context.Background(), SiteStructure{FrontPage: "welcome"}); err != nil {
		t.Fatal(err)
	}
	rows, err := env.server.topPageRows(context.Background(), []analytics.PageViews{{Path: "/en/", Views: 9}, {Path: "/", Views: 5}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %+v, want 2", rows)
	}
	if r := rows[0]; r.ID != en || r.Title != "Welcome" || r.PublicURL != testBaseURL+"/en/" || r.Path != "" {
		t.Errorf("/en/ row = %+v, want the English front page at %s/en/", r, testBaseURL)
	}
	if r := rows[1]; r.ID != ja || r.Title != "ようこそ" || r.PublicURL != testBaseURL+"/" {
		t.Errorf("/ row = %+v, want the Japanese front page at %s/", r, testBaseURL)
	}

	// 英語版を下書きに戻すと、/en/ はトップのページとして照合せず、パスのまま出す（公開サイトの /en/ もトップのページを出さない）。
	if _, err := env.db.Exec(`UPDATE articles SET status = 'draft' WHERE id = ?`, en); err != nil {
		t.Fatal(err)
	}
	rows, err = env.server.topPageRows(context.Background(), []analytics.PageViews{{Path: "/en/", Views: 9}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != "" || rows[0].Path != "/en/" {
		t.Errorf("rows without an English front page = %+v, want the path /en/", rows)
	}
}

// 出どころが照合済みで記事が無いと分かっているページ（Unmatched。公開サーバーにだけある記事など）は、パスがこの sorus の
// トップのページ（/・/en/）と同じでも照合せず、出どころのタイトルとパスのまま出す（この sorus のトップのページの数字に足さず、
// 編集の対象にしない）。照合済みでないパスは今までどおりトップのページと照合する。
func TestTopPagesUnmatchedPagesAreNotPathMatched(t *testing.T) {
	t.Parallel()
	env := newPublicEnv(t)
	ja := seedArticle(t, env.db, article.Article{Title: "ようこそ", Slug: "welcome", Kind: article.KindPage, ContentMarkdown: "本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), Lang: "ja", TranslationGroupID: "grp-front"})
	seedArticle(t, env.db, article.Article{Title: "Welcome", Slug: "welcome-en", Kind: article.KindPage, ContentMarkdown: "Body",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), Lang: "en", TranslationGroupID: "grp-front"})
	if err := env.server.saveSiteStructure(context.Background(), SiteStructure{FrontPage: "welcome"}); err != nil {
		t.Fatal(err)
	}
	rows, err := env.server.topPageRows(context.Background(), []analytics.PageViews{
		{Path: "/", Title: "公開サーバーのトップ", Views: 9, Unmatched: true},
		{Path: "/", Views: 5},
		{Path: "/en/", Title: "Server home", Views: 3, Unmatched: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %+v, want 3", rows)
	}
	if r := rows[0]; r.ID != "" || r.Title != "公開サーバーのトップ" || r.Path != "/" || r.PublicURL != testBaseURL+"/" || r.Views != 9 {
		t.Errorf("unmatched / row = %+v, want the source title and path", r)
	}
	if r := rows[1]; r.ID != ja || r.Views != 5 {
		t.Errorf("/ row = %+v, want the front page with its own 5 views", r)
	}
	if r := rows[2]; r.ID != "" || r.Title != "Server home" || r.Path != "/en/" || r.PublicURL != testBaseURL+"/en/" {
		t.Errorf("unmatched /en/ row = %+v, want the source title and path", r)
	}
}

// よく読まれているページのうち、この sorus の記事と照合できなかったページは、出どころ（公開サーバーなど）が付けたタイトルを
// 出してパスを下に添え、公開ページを開く。タイトルが無ければパス（トップは「トップページ」）を出す。照合できた記事は、この
// sorus の記事のタイトルを出す（出どころのタイトルは使わない）。照合できなかったページに編集ボタンは出さない。
func TestDashboardTopPagesUseSourceTitle(t *testing.T) {
	env := newPublicEnv(t)
	r := externalReport()
	r.TopPages = []analytics.PageViews{
		{Path: "/articles/graduates-message", Title: "卒業生からのメッセージ", Views: 50},
		{Path: "/articles/keion-live", Title: "出どころのタイトル", Views: 40},
		{Path: "/tags/news", Views: 20},
		{Path: "/", Views: 10},
	}
	useAnalyticsCandidates(t, analyticsCandidate{Name: "test", SourceLabel: analyticsLabelCloudflare, Provider: fakeAnalytics{report: r}})
	c := env.loggedIn(admin)
	const link = `" target="_blank" rel="noopener" class="popular-title line-clamp-2 text-sm font-medium text-neutral-900 hover:text-zinc-600 [overflow-wrap:anywhere]">`
	popular := func() string {
		t.Helper()
		body := c.get("/admin").Body
		pop := body[indexOf(t, body, `id="popular-articles"`):]
		return pop[:strings.Index(pop, "</section>")]
	}
	pop := popular()
	expectContains(t, pop,
		`<a href="`+testBaseURL+`/articles/graduates-message`+link+`卒業生からのメッセージ<span`,
		`<span class="popular-path [overflow-wrap:anywhere]">/articles/graduates-message</span>`,
		link+`軽音楽部の新歓ライブ<span`,
		`<a href="`+testBaseURL+`/tags/news`+link+`/tags/news<span`,
		`<a href="`+testBaseURL+`/`+link+`トップページ<span`)
	expectNotContains(t, pop, "出どころのタイトル", `popular-path [overflow-wrap:anywhere]">/tags/news`, `popular-path [overflow-wrap:anywhere]">/<`)
	if n := strings.Count(pop, `class="popular-edit`); n != 1 {
		t.Errorf("edit buttons = %d, want 1 (only the matched article)", n)
	}

	c.useEnglish()
	expectContains(t, popular(), link+`卒業生からのメッセージ<span`, link+`/tags/news<span`)
}

func TestReferrerRows(t *testing.T) {
	t.Parallel()
	rows := referrerRows([]analytics.ReferrerViews{{Host: "a.example", Views: 30}, {Host: "", Views: 10}, {Host: "b.example", Views: 0}}, "ja")
	if len(rows) != 3 || rows[0].Bar != 100 || rows[1].Bar != 33.3 || rows[2].Bar != 0 || rows[1].Host != "" {
		t.Errorf("rows = %+v", rows)
	}
	// 上位に入らなかった流入元をまとめた行（analytics.OtherHost）は「その他」と表示する。
	for lang, want := range map[string]string{"ja": "その他", "en": "Other"} {
		if rows := referrerRows([]analytics.ReferrerViews{{Host: analytics.OtherHost, Views: 5}}, lang); rows[0].Host != want {
			t.Errorf("%s other row = %q, want %q", lang, rows[0].Host, want)
		}
	}
	if rows := referrerRows(nil, "ja"); rows == nil || len(rows) != 0 {
		t.Errorf("empty rows = %+v", rows)
	}
}
