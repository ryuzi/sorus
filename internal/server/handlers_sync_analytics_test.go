package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/analytics"
	"sorus/internal/article"
	"sorus/internal/auth"
)

// newAnalyticsPublicServer は公開記事（記事・固定ページ・英語の記事）・下書き・ゴミ箱の記事を入れた公開専用サーバーを起動し、
// スラッグごとの記事 ID を返す。
func newAnalyticsPublicServer(t *testing.T) (*syncEnv, map[string]string) {
	t.Helper()
	return newAnalyticsPublicServerIn(t, nil)
}

// newAnalyticsPublicServerIn は newAnalyticsPublicServer と同じ公開専用サーバーを、サイトのタイムゾーンを loc（nil なら
// 既定の日本時間）にして起動する。
func newAnalyticsPublicServerIn(t *testing.T, loc *time.Location) (*syncEnv, map[string]string) {
	t.Helper()
	ids := map[string]string{}
	env := newSyncEnvWith(t, Config{PublicOnly: true, SyncAPIPath: newSecretSyncAPIPath(t), Location: loc}, func(db *sqlx.DB) {
		seedCategory(t, db, "未分類", "uncategorized", "")
		for _, a := range []article.Article{
			{Title: "軽音楽部の新歓ライブ", Slug: "keion-live", Status: article.StatusPublished, PublishedAt: ago(2 * time.Hour)},
			{Title: "図書館の新しい自習室", Slug: "library-room", Status: article.StatusPublished, PublishedAt: ago(time.Hour)},
			{Title: "研究室の紹介", Slug: "about", Kind: article.KindPage, Status: article.StatusPublished, PublishedAt: ago(time.Hour)},
			{Title: "Spring Live", Slug: "spring-live-en", Lang: "en", Status: article.StatusPublished, PublishedAt: ago(time.Hour)},
			{Title: "公開サーバーで書いた記事", Slug: "server-only", Status: article.StatusPublished, PublishedAt: ago(time.Hour)},
			{Title: "未公開の下書き", Slug: "draft-one"},
			{Title: "ゴミ箱の記事", Slug: "trashed", Status: article.StatusPublished, PublishedAt: ago(time.Hour)},
		} {
			a.ContentMarkdown = "本文"
			ids[a.Slug] = seedArticle(t, db, a)
		}
		if err := article.NewService(db).SoftDelete(ids["trashed"]); err != nil {
			t.Fatalf("SoftDelete: %v", err)
		}
	})
	return env, ids
}

// seedReferrer は流入元の日次の集計を直接入れる。
func seedReferrer(t *testing.T, env *testEnv, daysAgo int, host string, views int64) {
	t.Helper()
	date := clockNow().In(env.server.timeLocation()).AddDate(0, 0, -daysAgo).Format(analyticsDate)
	if _, err := env.db.Exec(`INSERT INTO referrer_views_daily (date, host, views) VALUES (?, ?, ?)
		ON CONFLICT(date, host) DO UPDATE SET views = views + excluded.views`, date, host, views); err != nil {
		t.Fatal(err)
	}
}

// analytics_report は編集者・管理者の招待だけが使える（ライターは 403、閲覧者のトークンはそもそも認められない）。
// PC も同じ判定（syncPermissions）で、送る前に読めない招待かを確かめる。
func TestSyncAnalyticsReportPermissions(t *testing.T) {
	env, _ := newAnalyticsPublicServer(t)
	for _, tc := range []struct {
		role auth.Role
		want int
	}{
		{auth.RoleWriter, http.StatusForbidden},
		{auth.RoleEditor, http.StatusOK},
		{auth.RoleAdmin, http.StatusOK},
	} {
		t.Run(string(tc.role), func(t *testing.T) {
			rec := env.call(env.token("member-"+string(tc.role), tc.role), SyncRequest{Action: SyncActionAnalyticsReport, Days: 7})
			expectSyncStatus(t, rec, tc.want)
			if tc.want == http.StatusForbidden {
				if msg := syncErrorMessage(t, rec); !strings.Contains(msg, SyncActionAnalyticsReport) {
					t.Errorf("message = %q, want it to name the action", msg)
				}
				return
			}
			if res := decodeSync[SyncAnalyticsReportResponse](t, rec); res.Action != SyncActionAnalyticsReport || res.Days != 7 {
				t.Errorf("response = %+v", res)
			}
		})
	}

	allowed := syncPermissions[SyncActionAnalyticsReport]
	for role, want := range map[auth.Role]bool{auth.RoleReader: false, auth.RoleWriter: false, auth.RoleEditor: true, auth.RoleAdmin: true} {
		if got := allowed(role); got != want {
			t.Errorf("syncPermissions[analytics_report](%s) = %v, want %v", role, got, want)
		}
	}
	// 閲覧者（reader）のトークンは招待として発行できず、署名が正しくても同期 API が認めない。
	if _, err := auth.IssueToken(env.priv, "reader-1", string(auth.RoleReader), time.Hour); err == nil {
		t.Error("IssueToken accepted the reader role")
	}
	now := time.Now().Unix()
	reader := signedToken(env.priv, `{"alg":"EdDSA","typ":"sorus-cap"}`,
		fmt.Sprintf(`{"sub":"reader-1","role":"reader","exp":%d,"iat":%d,"jti":"0123456789abcdef0123456789abcdef"}`, now+3600, now))
	body, err := json.Marshal(SyncRequest{Action: SyncActionAnalyticsReport})
	if err != nil {
		t.Fatal(err)
	}
	expectSyncStatus(t, env.callRaw("Bearer "+reader, "application/json", body), http.StatusUnauthorized)
}

// 期間は 1〜45 日に収める。省略（0）なら管理画面と同じ30日。Daily はちょうどその日数分。
func TestSyncAnalyticsReportDays(t *testing.T) {
	for in, want := range map[int]int{-5: 1, 0: analyticsDays, 1: 1, 30: 30, 45: 45, 46: 45, 100000: 45} {
		if got := syncAnalyticsDays(in); got != want {
			t.Errorf("syncAnalyticsDays(%d) = %d, want %d", in, got, want)
		}
	}
	env, _ := newAnalyticsPublicServer(t)
	tok := env.token("editor-1", auth.RoleEditor)
	for in, want := range map[int]int{-3: 1, 0: 30, 7: 7, 500: 45} {
		res := decodeSync[SyncAnalyticsReportResponse](t, env.call(tok, SyncRequest{Action: SyncActionAnalyticsReport, Days: in}))
		if res.Days != want || len(res.Daily) != want {
			t.Errorf("days %d: response days = %d, len(daily) = %d; want %d", in, res.Days, len(res.Daily), want)
		}
	}
}

// 応答は管理画面に出す範囲（合計・推移・よく読まれているページ・流入元）と記事ごとの閲覧数だけ。記事には公開サーバーの
// 記事 ID・スラッグ・公開 URL のパスを付ける。ゴミ箱の記事は外し、期間の外の閲覧は数えない。読み取りだけで何も変えない。
func TestSyncAnalyticsReportShape(t *testing.T) {
	env, ids := newAnalyticsPublicServer(t)
	if err := env.server.saveSiteStructure(t.Context(), SiteStructure{FrontPage: "about"}); err != nil {
		t.Fatal(err)
	}
	seedViews(t, env.testEnv, ids["keion-live"], 0, 50, 20)
	seedViews(t, env.testEnv, ids["keion-live"], 3, 30, 10)
	seedViews(t, env.testEnv, ids["about"], 1, 40, 15)
	seedViews(t, env.testEnv, ids["spring-live-en"], 2, 12, 5)
	seedViews(t, env.testEnv, ids["server-only"], 2, 8, 4)
	seedViews(t, env.testEnv, ids["trashed"], 0, 99, 9)
	seedViews(t, env.testEnv, ids["library-room"], 40, 700, 70) // 直近30日の外（前の期間）
	seedReferrer(t, env.testEnv, 0, "news.google.com", 60)
	seedReferrer(t, env.testEnv, 1, "", 25)
	before := env.countRows(`SELECT COUNT(*) FROM article_views_daily`)

	rec := env.call(env.token("editor-1", auth.RoleEditor), SyncRequest{Action: SyncActionAnalyticsReport, Days: 30})
	expectSyncStatus(t, rec, http.StatusOK)
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}

	// 項目は決めた形のものだけ（訪問者ごとの記録・ハッシュは含めない）。day_ends_in は集計した日の残り秒数。
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range raw {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"action", "articles", "daily", "day_ends_in", "days", "period", "prev_period", "referrers", "today", "top_pages", "yesterday"}; !slices.Equal(keys, want) {
		t.Errorf("response keys = %v, want %v", keys, want)
	}

	res := decodeSync[SyncAnalyticsReportResponse](t, rec)
	if res.Today != (SyncAnalyticsTotals{Views: 149, Visitors: 29}) || res.Yesterday != (SyncAnalyticsTotals{Views: 40, Visitors: 15}) {
		t.Errorf("today = %+v, yesterday = %+v", res.Today, res.Yesterday)
	}
	if res.Period != (SyncAnalyticsTotals{Views: 239, Visitors: 63}) || res.PrevPeriod != (SyncAnalyticsTotals{Views: 700, Visitors: 70}) {
		t.Errorf("period = %+v, prev = %+v", res.Period, res.PrevPeriod)
	}
	if len(res.Daily) != 30 || res.Daily[29].Views != 149 || res.Daily[29].Date != clockNow().In(jst).Format(analyticsDate) {
		t.Errorf("daily = %d points, last = %+v", len(res.Daily), res.Daily[len(res.Daily)-1])
	}

	wantPages := []SyncAnalyticsPage{
		{ArticleID: ids["keion-live"], Slug: "keion-live", Path: "/articles/keion-live", Title: "軽音楽部の新歓ライブ", Views: 80},
		{ArticleID: ids["about"], Slug: "about", Path: "/", Title: "研究室の紹介", Views: 40},
		{ArticleID: ids["spring-live-en"], Slug: "spring-live-en", Path: "/en/articles/spring-live-en", Title: "Spring Live", Views: 12},
		{ArticleID: ids["server-only"], Slug: "server-only", Path: "/articles/server-only", Title: "公開サーバーで書いた記事", Views: 8},
	}
	if !slices.Equal(res.TopPages, wantPages) {
		t.Errorf("top pages =\n%+v\nwant\n%+v", res.TopPages, wantPages)
	}
	if want := []SyncAnalyticsReferrer{{Host: "news.google.com", Views: 60}, {Host: "", Views: 25}}; !slices.Equal(res.Referrers, want) {
		t.Errorf("referrers = %+v, want %+v", res.Referrers, want)
	}
	wantArticles := []SyncAnalyticsArticle{
		{ID: ids["keion-live"], Slug: "keion-live", Views: 80}, {ID: ids["about"], Slug: "about", Views: 40},
		{ID: ids["spring-live-en"], Slug: "spring-live-en", Views: 12}, {ID: ids["server-only"], Slug: "server-only", Views: 8},
	}
	if !slices.Equal(res.Articles, wantArticles) {
		t.Errorf("articles =\n%+v\nwant\n%+v", res.Articles, wantArticles)
	}
	if strings.Contains(rec.Body.String(), "trashed") || strings.Contains(rec.Body.String(), "ゴミ箱") {
		t.Error("the response includes the trashed article")
	}
	if after := env.countRows(`SELECT COUNT(*) FROM article_views_daily`); after != before {
		t.Errorf("analytics_report changed the stored views: %d -> %d rows", before, after)
	}

	// 読まれた記事が1つも無くても、空の配列で答える（null にしない）。
	empty, _ := newAnalyticsPublicServer(t)
	body := empty.call(empty.token("admin-1", auth.RoleAdmin), SyncRequest{Action: SyncActionAnalyticsReport}).Body.String()
	for _, want := range []string{`"top_pages":[]`, `"referrers":[]`, `"articles":[]`} {
		if !strings.Contains(body, want) {
			t.Errorf("empty report %s does not contain %s", body, want)
		}
	}
}

// server_info は analytics_report に対応していることを示す（PC はこれを見てから呼ぶ）。ライターの招待でも問い合わせられる。
func TestSyncServerInfoAdvertisesAnalytics(t *testing.T) {
	env, _ := newAnalyticsPublicServer(t)
	for _, role := range []auth.Role{auth.RoleWriter, auth.RoleEditor} {
		res := decodeSync[SyncServerInfoResponse](t, env.call(env.token("m-"+string(role), role), SyncRequest{Action: SyncActionServerInfo}))
		if !res.Analytics || !res.Schedule {
			t.Errorf("%s: server_info = %+v, want analytics and schedule", role, res)
		}
	}
	if analytics.SourceRemote != "remote" {
		t.Errorf("SourceRemote = %q", analytics.SourceRemote)
	}
}

func TestSyncAnalyticsTopPagesExcludeNonPublicBeforeRanking(t *testing.T) {
	env, ids := newAnalyticsPublicServer(t)
	for i := range analytics.TopLimit {
		slug := fmt.Sprintf("deleted-%d", i)
		id := seedArticle(t, env.db, article.Article{Title: slug, Slug: slug, ContentMarkdown: "body", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
		seedViews(t, env.testEnv, id, 0, 100, 1)
		if err := article.NewService(env.db).SoftDelete(id); err != nil {
			t.Fatal(err)
		}
	}
	seedViews(t, env.testEnv, ids["draft-one"], 0, 12, 1)
	scheduled := seedArticle(t, env.db, article.Article{Title: "Scheduled", Slug: "scheduled-one", ContentMarkdown: "body", Status: article.StatusPublished, PublishedAt: ago(-time.Hour)})
	seedViews(t, env.testEnv, scheduled, 0, 11, 1)
	seedViews(t, env.testEnv, ids["about"], 0, 10, 1)
	res := decodeSync[SyncAnalyticsReportResponse](t, env.call(env.token("editor", auth.RoleEditor), SyncRequest{Action: SyncActionAnalyticsReport}))
	if len(res.TopPages) != 1 || res.TopPages[0].ArticleID != ids["about"] || res.TopPages[0].Views != 10 {
		t.Errorf("top pages = %+v, want the public page with 10 views", res.TopPages)
	}
}

func TestSyncAnalyticsSnapshotDuringFlush(t *testing.T) {
	advance := useAdvancingClock(t)
	env, ids := newAnalyticsPublicServer(t)
	id := ids["about"]
	seedViews(t, env.testEnv, id, 0, 10, 1)
	tx, err := env.db.BeginTxx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	reader := env.server.analytics.PublicSnapshot(tx)
	r, err := reader.Report(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.TopPages) != 1 || r.TopPages[0].Views != 10 {
		t.Fatalf("top pages = %+v", r.TopPages)
	}
	writer := analytics.NewService(env.db, analytics.WithClock(clockNow), analytics.WithLocation(jst))
	if !writer.RecordView(id, "192.0.2.1", "Mozilla/5.0") {
		t.Fatal("flush fixture rejected")
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	views, err := reader.ArticleViews(t.Context(), 1)
	if err != nil || views[id] != 10 {
		t.Errorf("after flush: views = %v (%v), want 10", views, err)
	}
	advance(24 * time.Hour)
	views, err = reader.ArticleViews(t.Context(), 1)
	if err != nil || views[id] != 10 {
		t.Errorf("after midnight: views = %v (%v), want 10", views, err)
	}
}

// 実際の analytics_report のハンドラは、記事の順位（top_pages）と記事ごとの閲覧数（articles）を同じ読み取りの
// スナップショットから返す。2つの読み取りのあいだに別の接続の書き込みが確定しても、同じ記事の2つの数はそろう。
func TestSyncAnalyticsReportHandlerUsesOneSnapshot(t *testing.T) {
	useAdvancingClock(t)
	env, ids := newAnalyticsPublicServer(t)
	id := ids["about"]
	seedViews(t, env.testEnv, id, 0, 10, 1)
	wrote := false
	prev := syncAnalyticsBetweenReads
	syncAnalyticsBetweenReads = func() {
		writer := analytics.NewService(env.db, analytics.WithClock(clockNow), analytics.WithLocation(jst))
		if !writer.RecordView(id, "192.0.2.1", "Mozilla/5.0") {
			t.Error("flush fixture rejected")
		}
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
		wrote = true
	}
	t.Cleanup(func() { syncAnalyticsBetweenReads = prev })

	res := decodeSync[SyncAnalyticsReportResponse](t, env.call(env.token("editor", auth.RoleEditor), SyncRequest{Action: SyncActionAnalyticsReport}))
	if !wrote {
		t.Fatal("the handler did not run the hook between its reads")
	}
	var ranked, counted int64 = -1, -1
	for _, p := range res.TopPages {
		if p.ArticleID == id {
			ranked = p.Views
		}
	}
	for _, a := range res.Articles {
		if a.ID == id {
			counted = a.Views
		}
	}
	if ranked != 10 || counted != 10 {
		t.Errorf("top_pages views = %d, articles views = %d; want both 10 from the same snapshot", ranked, counted)
	}
	// 書き込みは確定している（次の応答には入る）。
	syncAnalyticsBetweenReads = prev
	res = decodeSync[SyncAnalyticsReportResponse](t, env.call(env.token("editor", auth.RoleEditor), SyncRequest{Action: SyncActionAnalyticsReport}))
	for _, a := range res.Articles {
		if a.ID == id && a.Views != 11 {
			t.Errorf("next response: views = %d, want 11", a.Views)
		}
	}
}

// analytics_report は、集計に使った公開サーバーの日（サイトのタイムゾーン）の残り秒数を day_ends_in で返す（1秒未満は
// 切り捨て。残りが1秒未満なら明示的な 0 = PC は覚えない）。日別の最後の日付はその日。
// 時計（clockNow）はサーバーが裏でも読むため、ケースごとに t.Run で分け、前のケースのサーバーを止めてから
// 次の時計にする（t.Cleanup は登録の逆順に動くので、サーバーの停止が時計を戻すより先に終わる）。
func TestSyncAnalyticsReportDayEndsIn(t *testing.T) {
	today := time.Now().In(jst)
	for _, tc := range []struct {
		at   time.Duration // 当日の 23:59:00 からの経過
		want int64
	}{
		{0, 60},
		{700 * time.Millisecond, 59},
		{59*time.Second + 100*time.Millisecond, 0},
	} {
		t.Run(fmt.Sprintf("23:59:00+%v", tc.at), func(t *testing.T) {
			useAdvancingClockFrom(t, time.Date(today.Year(), today.Month(), today.Day(), 23, 59, 0, 0, jst).Add(tc.at))
			env, _ := newAnalyticsPublicServer(t)
			rec := env.call(env.token("editor", auth.RoleEditor), SyncRequest{Action: SyncActionAnalyticsReport, Days: 3})
			if !strings.Contains(rec.Body.String(), fmt.Sprintf(`"day_ends_in":%d`, tc.want)) {
				t.Errorf("body %s, want day_ends_in %d (sent even when 0)", rec.Body.String(), tc.want)
			}
			res := decodeSync[SyncAnalyticsReportResponse](t, rec)
			if len(res.Daily) != 3 || res.Daily[2].Date != today.Format(time.DateOnly) {
				t.Errorf("daily = %+v, want 3 days ending %s", res.Daily, today.Format(time.DateOnly))
			}
		})
	}
}

// loadZone はタイムゾーン name を読む（読めなければ試験を失敗させる）。
func loadZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("time zone %s: %v", name, err)
	}
	return loc
}

// unusualDay は、今日以降で loc の暦日が match に当たる最初の日（y, m, d）を返す（1年半以内）。
func unusualDay(t *testing.T, loc *time.Location, match func(y int, m time.Month, d int) bool) (int, time.Month, int) {
	t.Helper()
	now := time.Now().UTC()
	for i := range 550 {
		day := time.Date(now.Year(), now.Month(), now.Day()+i, 0, 0, 0, 0, time.UTC)
		if match(day.Year(), day.Month(), day.Day()) {
			return day.Year(), day.Month(), day.Day()
		}
	}
	t.Fatalf("no such day in %s", loc)
	return 0, 0, 0
}

// longDayStart は、夏時間の終わりで26時間ある日（Antarctica/Troll の10月。時計が2時間戻る）の午前0時を返す。
func longDayStart(t *testing.T) time.Time {
	t.Helper()
	loc := loadZone(t, "Antarctica/Troll")
	y, m, d := unusualDay(t, loc, func(y int, m time.Month, d int) bool {
		return time.Date(y, m, d+1, 0, 0, 0, 0, loc).Sub(time.Date(y, m, d, 0, 0, 0, 0, loc)) == 26*time.Hour
	})
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}

// noMidnightNoon は、夏時間の始まりで午前0時が無い日（America/Santiago の9月。0:00 が 1:00 に飛ぶ）の正午を返す。
func noMidnightNoon(t *testing.T) time.Time {
	t.Helper()
	loc := loadZone(t, "America/Santiago")
	y, m, d := unusualDay(t, loc, func(y int, m time.Month, d int) bool {
		midnight := time.Date(y, m, d, 0, 0, 0, 0, loc)
		return midnight.Day() != d || midnight.Hour() != 0
	})
	return time.Date(y, m, d, 12, 0, 0, 0, loc)
}

// 26時間の日の始まりには、残り 26 時間（93,600 秒）を返す。午前0時が無い日の正午には、翌日の午前0時までの残り
// （12 時間）を返す（日付の始まりが前日の 23 時に正規化されても、期限を過去にしない）。
func TestSyncAnalyticsReportDayEndsInUnusualDays(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   time.Time
		want int64
	}{
		{"26-hour day", longDayStart(t), 26 * 60 * 60},
		{"day without midnight", noMidnightNoon(t), 12 * 60 * 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useAdvancingClockFrom(t, tc.at)
			env, _ := newAnalyticsPublicServerIn(t, tc.at.Location())
			res := decodeSync[SyncAnalyticsReportResponse](t, env.call(env.token("editor", auth.RoleEditor), SyncRequest{Action: SyncActionAnalyticsReport, Days: 3}))
			if res.DayEndsIn == nil || *res.DayEndsIn != tc.want {
				t.Errorf("day_ends_in = %v, want %d", res.DayEndsIn, tc.want)
			}
			if last := res.Daily[len(res.Daily)-1].Date; last != tc.at.Format(time.DateOnly) {
				t.Errorf("last day = %s, want %s", last, tc.at.Format(time.DateOnly))
			}
		})
	}
}

// nextDayStart は、翌日の日付になる最初の時刻を返す。午前0時が無い日の翌日の始まりは、時計が飛ぶ切り替えの時刻。
func TestNextDayStart(t *testing.T) {
	troll := longDayStart(t)
	if got := nextDayStart(troll.Year(), troll.Month(), troll.Day(), troll.Location()); got.Sub(troll) != 26*time.Hour {
		t.Errorf("Troll: next day starts %v after the day start, want 26h", got.Sub(troll))
	}
	noon := noMidnightNoon(t)
	loc := noon.Location()
	// 午前0時が無い日そのもの（その前日の翌日）は、1:00（切り替えの時刻）に始まる。
	prev := noon.AddDate(0, 0, -1)
	got := nextDayStart(prev.Year(), prev.Month(), prev.Day(), loc)
	if got.In(loc).Format("2006-01-02 15:04") != noon.Format("2006-01-02")+" 01:00" || got.Add(-time.Nanosecond).In(loc).Day() != prev.Day() {
		t.Errorf("Santiago: day without midnight starts at %v", got.In(loc))
	}
	if got := nextDayStart(noon.Year(), noon.Month(), noon.Day(), loc); got.Sub(noon) != 12*time.Hour {
		t.Errorf("Santiago: next day starts %v after noon, want 12h", got.Sub(noon))
	}
	if got := nextDayStart(2026, time.December, 31, jst); !got.Equal(time.Date(2027, time.January, 1, 0, 0, 0, 0, jst)) {
		t.Errorf("JST new year = %v", got)
	}
}
