package analytics

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
)

// compactService は時刻を *now に固定した（JST の）サービスを返す。*now を進めると翌日の処理を試せる。
func compactService(t *testing.T, db *sqlx.DB, now *time.Time) *Service {
	t.Helper()
	s := NewService(db, WithLocation(jst), WithClock(func() time.Time { return *now }))
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// daysAgo は today（JST）から n 日前の日付（"2006-01-02"）。
func daysAgo(today time.Time, n int) string {
	return today.In(jst).AddDate(0, 0, -n).Format("2006-01-02")
}

// statsSnapshot は閲覧数の6つの表の全行を、比べられる文字列にして（文字列のバイト順で）返す。
func statsSnapshot(t *testing.T, db *sqlx.DB) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for table, query := range map[string]string{
		"article_daily":    `SELECT article_id || '|' || date || '|' || views || '|' || unique_visitors FROM article_views_daily ORDER BY 1`,
		"site_daily":       `SELECT date || '|' || views || '|' || unique_visitors FROM site_views_daily ORDER BY 1`,
		"referrer_daily":   `SELECT date || '|' || host || '|' || views FROM referrer_views_daily ORDER BY 1`,
		"article_monthly":  `SELECT article_id || '|' || month || '|' || views || '|' || unique_visitors_sum FROM article_views_monthly ORDER BY 1`,
		"site_monthly":     `SELECT month || '|' || views || '|' || unique_visitors_sum FROM site_views_monthly ORDER BY 1`,
		"referrer_monthly": `SELECT month || '|' || host || '|' || views FROM referrer_views_monthly ORDER BY 1`,
	} {
		var rows []string
		if err := db.Select(&rows, query); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		out[table] = rows
	}
	return out
}

// 直近90日（今日を含む）より前の日別の行は、月ごとにちょうど同じ合計で月別の表へ移り、日別からは消える。
// 90日以内の行と今日より後の日付の行には触れない。もう一度実行しても何も変わらない。
func TestCompactRollsOldDaysIntoMonthlyTotals(t *testing.T) {
	db := analyticsDB(t)
	now := time.Date(2026, 11, 28, 3, 0, 0, 0, time.UTC) // JST 2026-11-28 12:00
	s := compactService(t, db, &now)

	oldest := daysAgo(now, DailyRetentionDays) // 移る（最後に移る日）
	kept := daysAgo(now, DailyRetentionDays-1) // 残る（日別に残る最も古い日）
	future := now.In(jst).AddDate(0, 0, 1).Format("2006-01-02")
	if oldest != "2026-08-30" || kept != "2026-08-31" {
		t.Fatalf("boundary = %s / %s, want 2026-08-30 / 2026-08-31", oldest, kept)
	}
	for _, r := range []struct {
		date        string
		views, uniq int64
	}{
		{"2026-07-01", 10, 4}, {"2026-07-31", 5, 2}, {"2026-08-01", 7, 3}, {oldest, 1, 1},
		{kept, 100, 50}, {daysAgo(now, 0), 9, 9}, {future, 3, 3},
	} {
		mustExec(t, db, `INSERT INTO site_views_daily (date, views, unique_visitors) VALUES (?, ?, ?)`, r.date, r.views, r.uniq)
		mustExec(t, db, `INSERT INTO article_views_daily (article_id, date, views, unique_visitors) VALUES ('a1', ?, ?, ?)`, r.date, r.views, r.uniq)
		mustExec(t, db, `INSERT INTO article_views_daily (article_id, date, views, unique_visitors) VALUES ('a2', ?, 1, 1)`, r.date)
		mustExec(t, db, `INSERT INTO referrer_views_daily (date, host, views) VALUES (?, 'www.google.com', ?), (?, '', 1)`, r.date, r.views, r.date)
	}
	// 外部キーを守らずに足された記事の無い行は、移さずに消す。
	mustExec(t, db, `PRAGMA foreign_keys = OFF`)
	mustExec(t, db, `INSERT INTO article_views_daily (article_id, date, views, unique_visitors) VALUES ('gone', '2026-07-02', 8, 8)`)
	mustExec(t, db, `PRAGMA foreign_keys = ON`)
	totalBefore, _ := s.GetArticleViews("a1")

	res, err := s.Compact(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// 移した日は4日: サイト4行・記事 a1 と a2 で8行（記事の無い行1つも消える）・流入元 8 行。
	if res.MovedRows != 4+9+8 || res.MergedReferrers != 0 {
		t.Errorf("Compact = %+v, want 21 moved rows and no merged referrers", res)
	}
	got := statsSnapshot(t, db)
	want := map[string][]string{
		"site_daily":    {kept + "|100|50", "2026-11-28|9|9", future + "|3|3"},
		"article_daily": {"a1|" + kept + "|100|50", "a1|2026-11-28|9|9", "a1|" + future + "|3|3", "a2|" + kept + "|1|1", "a2|2026-11-28|1|1", "a2|" + future + "|1|1"},
		"referrer_daily": {kept + "|www.google.com|100", kept + "||1", "2026-11-28|www.google.com|9", "2026-11-28||1",
			future + "|www.google.com|3", future + "||1"},
		"site_monthly":     {"2026-07|15|6", "2026-08|8|4"},
		"article_monthly":  {"a1|2026-07|15|6", "a1|2026-08|8|4", "a2|2026-07|2|2", "a2|2026-08|2|2"},
		"referrer_monthly": {"2026-07|www.google.com|15", "2026-07||2", "2026-08|www.google.com|8", "2026-08||2"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("after Compact:\n got %v\nwant %v", got, want)
	}
	// 記事の通算の閲覧数は月別へ移しても変わらない。
	if totalAfter, _ := s.GetArticleViews("a1"); totalAfter != totalBefore {
		t.Errorf("GetArticleViews after Compact = %+v, want %+v", totalAfter, totalBefore)
	}

	// もう一度実行しても二重に数えない。
	again, err := s.Compact(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if again != (CompactResult{}) {
		t.Errorf("second Compact = %+v, want nothing to do", again)
	}
	if after := statsSnapshot(t, db); !reflect.DeepEqual(after, want) {
		t.Errorf("second Compact changed the data:\n got %v\nwant %v", after, want)
	}

	// 翌日は、90日の外に出た1日分だけが同じ月の合計に足される。
	now = now.AddDate(0, 0, 1)
	next, err := s.Compact(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if next.MovedRows != 1+2+2 {
		t.Errorf("next-day Compact = %+v, want 5 moved rows", next)
	}
	got = statsSnapshot(t, db)
	if w := []string{"2026-07|15|6", "2026-08|108|54"}; !reflect.DeepEqual(got["site_monthly"], w) {
		t.Errorf("site_monthly after next day = %v, want %v", got["site_monthly"], w)
	}
	if w := []string{"a1|2026-07|15|6", "a1|2026-08|108|54", "a2|2026-07|2|2", "a2|2026-08|3|3"}; !reflect.DeepEqual(got["article_monthly"], w) {
		t.Errorf("article_monthly after next day = %v, want %v", got["article_monthly"], w)
	}
}

// 今日より前の日の流入元は、日ごとに閲覧数の多い50件だけが残り、残りは「その他」（OtherHost）の1行にまとまる。
// 直接（""）はいつも残す。閲覧数の合計は変わらない。今日の分は数えている途中のため絞らない。
func TestCompactCapsReferrerHostsPerDay(t *testing.T) {
	db := analyticsDB(t)
	now := time.Date(2026, 11, 28, 3, 0, 0, 0, time.UTC)
	s := compactService(t, db, &now)
	yesterday, today := daysAgo(now, 1), daysAgo(now, 0)
	// host01 が 1 回、host55 が 55 回。上位50件は host06〜host55、まとまるのは host01〜host05（1+2+3+4+5 = 15 回）。
	for i := 1; i <= 55; i++ {
		host := fmt.Sprintf("host%02d.example", i)
		mustExec(t, db, `INSERT INTO referrer_views_daily (date, host, views) VALUES (?, ?, ?), (?, ?, ?)`,
			yesterday, host, i, today, host, i)
	}
	mustExec(t, db, `INSERT INTO referrer_views_daily (date, host, views) VALUES (?, '', 1), (?, '', 1)`, yesterday, today)
	sum := func(date string) (n int64) {
		if err := db.Get(&n, `SELECT SUM(views) FROM referrer_views_daily WHERE date = ?`, date); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := sum(yesterday)

	res, err := s.Compact(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.MergedReferrers != 5 || res.MovedRows != 0 {
		t.Errorf("Compact = %+v, want 5 merged referrers", res)
	}
	var hosts []string
	if err := db.Select(&hosts, `SELECT host FROM referrer_views_daily WHERE date = ? ORDER BY host`, yesterday); err != nil {
		t.Fatal(err)
	}
	if len(hosts) != ReferrerDailyCap+2 || hosts[0] != "" || hosts[1] != OtherHost || hosts[2] != "host06.example" {
		t.Errorf("yesterday hosts = %d %v, want direct, other and host06..host55", len(hosts), hosts[:3])
	}
	var other int64
	if err := db.Get(&other, `SELECT views FROM referrer_views_daily WHERE date = ? AND host = ?`, yesterday, OtherHost); err != nil || other != 15 {
		t.Errorf("other = %d (%v), want 15", other, err)
	}
	if after := sum(yesterday); after != before {
		t.Errorf("yesterday total = %d, want %d", after, before)
	}
	var todayRows int
	if err := db.Get(&todayRows, `SELECT COUNT(*) FROM referrer_views_daily WHERE date = ?`, today); err != nil || todayRows != 56 {
		t.Errorf("today rows = %d (%v), want 56 (not capped)", todayRows, err)
	}

	// もう一度実行しても何も変わらない。後から届いた分（日付が変わる直前の閲覧の書き出しなど）は、次の実行で
	// 既にある「その他」に足される。
	snap := statsSnapshot(t, db)
	if again, err := s.Compact(context.Background()); err != nil || again != (CompactResult{}) {
		t.Errorf("second Compact = %+v (%v), want nothing to do", again, err)
	}
	if after := statsSnapshot(t, db); !reflect.DeepEqual(after, snap) {
		t.Error("second Compact changed the data")
	}
	mustExec(t, db, `INSERT INTO referrer_views_daily (date, host, views) VALUES (?, 'late.example', 2)`, yesterday)
	if late, err := s.Compact(context.Background()); err != nil || late.MergedReferrers != 1 {
		t.Errorf("Compact after a late host = %+v (%v), want 1 merged", late, err)
	}
	if err := db.Get(&other, `SELECT views FROM referrer_views_daily WHERE date = ? AND host = ?`, yesterday, OtherHost); err != nil || other != 17 {
		t.Errorf("other after a late host = %d (%v), want 17", other, err)
	}

	// 画面の流入元にも「その他」がそのまま出る（ラベルは画面側が付ける）。
	r, err := s.Report(context.Background(), 30)
	if err != nil {
		t.Fatal(err)
	}
	if r.Referrers[0].Host != "host55.example" || r.Referrers[0].Views != 110 {
		t.Errorf("top referrer = %+v, want host55.example with 110 views", r.Referrers[0])
	}
}

// 記事を削除すると、その記事の月別の行も消える（日別と同じ）。
func TestArticleMonthlyViewsCascadeOnDelete(t *testing.T) {
	db := analyticsDB(t)
	mustExec(t, db, `INSERT INTO article_views_monthly (article_id, month, views, unique_visitors_sum) VALUES ('a1', '2026-07', 5, 3), ('a2', '2026-07', 1, 1)`)
	mustExec(t, db, `DELETE FROM articles WHERE id = 'a1'`)
	var ids []string
	if err := db.Select(&ids, `SELECT article_id FROM article_views_monthly`); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ids, []string{"a2"}) {
		t.Errorf("monthly rows after deleting a1 = %v, want [a2]", ids)
	}
}

// 管理画面の数字（今日・直近30日・前の30日・推移・よく読まれているページ・流入元・記事ごとの閲覧数）は、
// 1年分のデータに Compact をかけた前後で変わらない。
func TestCompactKeepsDashboardNumbers(t *testing.T) {
	db := analyticsDB(t)
	now := time.Date(2026, 11, 28, 3, 0, 0, 0, time.UTC)
	s := compactService(t, db, &now)
	for d := 0; d < 400; d++ {
		date := daysAgo(now, d)
		v := int64(d%17 + 1)
		mustExec(t, db, `INSERT INTO site_views_daily (date, views, unique_visitors) VALUES (?, ?, ?)`, date, 3*v, v)
		mustExec(t, db, `INSERT INTO article_views_daily (article_id, date, views, unique_visitors) VALUES ('a1', ?, ?, ?), ('a2', ?, ?, ?)`,
			date, v, 1, date, 2*v, v)
		for h := 0; h < 12; h++ {
			mustExec(t, db, `INSERT INTO referrer_views_daily (date, host, views) VALUES (?, ?, ?)`, date, fmt.Sprintf("h%d.example", (d+h)%20), int64(h+1))
		}
	}
	type numbers struct {
		Report  Report
		Views   map[string]int64
		Site    []Stats
		Popular []PopularArticle
	}
	read := func() numbers {
		ctx := context.Background()
		var n numbers
		var err error
		if n.Report, err = s.Report(ctx, 30); err != nil {
			t.Fatal(err)
		}
		if n.Views, err = s.ArticleViews(ctx, 30); err != nil {
			t.Fatal(err)
		}
		if n.Site, err = s.GetSiteStats(60); err != nil {
			t.Fatal(err)
		}
		if n.Popular, err = s.GetPopularArticles(10, 60); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := read()
	if before.Report.PrevPeriod.Views == 0 || len(before.Site) != 60 {
		t.Fatalf("seed did not cover 60 days: %+v", before.Report.PrevPeriod)
	}
	if res, err := s.Compact(context.Background()); err != nil || res.MovedRows == 0 {
		t.Fatalf("Compact = %+v (%v), want old rows moved", res, err)
	}
	if after := read(); !reflect.DeepEqual(after, before) {
		t.Errorf("dashboard numbers changed by Compact:\n got %+v\nwant %+v", after, before)
	}
}

func mustExec(t *testing.T, db *sqlx.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func TestCompactFlushesPastDayBeforeRanking(t *testing.T) {
	for _, failFlush := range []bool{false, true} {
		t.Run(fmt.Sprintf("flush_error_%t", failFlush), func(t *testing.T) {
			db := analyticsDB(t)
			now := time.Date(2026, 11, 29, 23, 59, 0, 0, jst)
			s := compactService(t, db, &now)
			day := s.date(now)
			for i := range ReferrerDailyCap {
				mustExec(t, db, `INSERT INTO referrer_views_daily VALUES (?,?,10)`, day, fmt.Sprintf("h%02d.example", i))
			}
			mustExec(t, db, `INSERT INTO referrer_views_daily VALUES (?,'late.example',9)`, day)
			for range 2 {
				if !s.RecordViewFrom("a1", "192.0.2.1", "Mozilla/5.0", "late.example") {
					t.Fatal("view rejected")
				}
			}
			now = now.Add(2 * time.Minute)
			if failFlush {
				mustExec(t, db, `CREATE TRIGGER block_flush BEFORE INSERT ON site_views_daily BEGIN SELECT RAISE(ABORT, 'flush failed'); END`)
				if _, err := s.Compact(t.Context()); err == nil {
					t.Error("compaction succeeded during failed flush")
				}
				var other int
				if err := db.Get(&other, `SELECT COUNT(*) FROM referrer_views_daily WHERE host=?`, OtherHost); err != nil || other != 0 {
					t.Fatalf("partial day compacted: other rows=%d, err=%v", other, err)
				}
				mustExec(t, db, `DROP TRIGGER block_flush`)
			}
			if _, err := s.Compact(t.Context()); err != nil {
				t.Fatal(err)
			}
			var top, other, total int
			if err := db.QueryRow(`SELECT COALESCE(SUM(CASE WHEN host='late.example' THEN views END),0), SUM(CASE WHEN host=? THEN views END), SUM(views) FROM referrer_views_daily WHERE date=?`, OtherHost, day).Scan(&top, &other, &total); err != nil {
				t.Fatal(err)
			}
			if top != 11 || other != 10 || total != 511 {
				t.Errorf("late=%d other=%d total=%d, want 11/10/511", top, other, total)
			}
		})
	}
}
