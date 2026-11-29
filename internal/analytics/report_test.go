package analytics

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

// 流入元はホスト名（小文字・ポートなし）だけを取り出す。空・解析できない・http(s) 以外・この PC・自分のサイトは直接（""）。
func TestReferrerHost(t *testing.T) {
	self := []string{"news.example.jp", "Media.Example.JP:8443"}
	for _, tc := range []struct{ referer, want string }{
		{"https://www.google.com/search?q=secret+words", "www.google.com"},
		{"https://T.CO/abc", "t.co"},
		{"http://blog.example.org:8080/2026/11/post.html#top", "blog.example.org"},
		{"https://example.org./path", "example.org"},
		{"https://203.0.113.5/page", "203.0.113.5"},
		{"", ""},
		{"   ", ""},
		{"not a url", ""},
		{"/relative/path", ""},
		{"%zz", ""},
		{"android-app://com.google.android.gm/", ""},
		{"javascript:alert(1)", ""},
		{"https://news.example.jp/articles/a", ""},  // 自分のサイト内の移動
		{"https://NEWS.example.jp:443/", ""},        // 大文字・ポート付きでも自分のサイト
		{"https://media.example.jp/articles/b", ""}, // selfHosts のポートは無視
		{"http://localhost:8080/admin", ""},
		{"http://127.0.0.1:3000/", ""},
		{"http://[::1]/", ""},
		{"http://dev.localhost/", ""},
		{"https://ex%41mple.com/", ""}, // ホスト名に使えない文字
		{"https://bücher.example/", ""},
	} {
		if got := ReferrerHost(tc.referer, self...); got != tc.want {
			t.Errorf("ReferrerHost(%q) = %q, want %q", tc.referer, got, tc.want)
		}
	}
	long := "https://" + strings.Repeat("a.", 130) + "com/"
	if got := ReferrerHost(long); got != "" {
		t.Errorf("ReferrerHost(too long) = %q, want direct", got)
	}
}

// 流入元は日ごと・ホスト名ごとに閲覧数だけを数える。Bot は数えず、ホスト名でないものとこの PC は直接にまとめる。
func TestRecordViewFromAggregatesReferrerHosts(t *testing.T) {
	db := analyticsDB(t)
	now := time.Date(2026, 11, 28, 3, 0, 0, 0, time.UTC) // JST 11/28 12:00
	s := NewService(db, WithLocation(jst), WithClock(func() time.Time { return now }))
	for _, v := range []struct {
		ua, host string
		ok       bool
	}{
		{"Mozilla/5.0", "www.google.com", true},
		{"Mozilla/5.0", "WWW.GOOGLE.COM", true},
		{"Mozilla/5.0", "t.co", true},
		{"Mozilla/5.0", "", true},
		{"Mozilla/5.0", "https://evil.example/path?q=1", true}, // ホスト名でない値は直接
		{"Mozilla/5.0", "localhost", true},
		{"Googlebot/2.1", "www.google.com", false},
	} {
		if got := s.RecordViewFrom("a1", "192.0.2.1", v.ua, v.host); got != v.ok {
			t.Fatalf("RecordViewFrom(%q, %q) = %v, want %v", v.ua, v.host, got, v.ok)
		}
	}
	if !s.RecordView("a2", "192.0.2.9", "Mozilla/5.0") {
		t.Fatal("RecordView rejected")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Date  string `db:"date"`
		Host  string `db:"host"`
		Views int64  `db:"views"`
	}
	if err := db.Select(&rows, `SELECT date, host, views FROM referrer_views_daily ORDER BY host`); err != nil {
		t.Fatal(err)
	}
	type row = struct {
		Date  string `db:"date"`
		Host  string `db:"host"`
		Views int64  `db:"views"`
	}
	want := []row{{"2026-11-28", "", 4}, {"2026-11-28", "t.co", 1}, {"2026-11-28", "www.google.com", 2}}
	if !reflect.DeepEqual(rows, want) {
		t.Fatalf("referrer_views_daily = %+v, want %+v", rows, want)
	}
	var site int64
	if err := db.Get(&site, `SELECT views FROM site_views_daily WHERE date = '2026-11-28'`); err != nil || site != 7 {
		t.Errorf("site views = %d (%v), want 7 (referrer rows add up to the site total)", site, err)
	}
}

// 流入元の集計は書き出しのたびに足し込む（同じ日・同じホストは1行）。
func TestReferrerViewsAccumulateAcrossFlushes(t *testing.T) {
	db := analyticsDB(t)
	for range 2 {
		s := NewService(db)
		if !s.RecordViewFrom("a1", "192.0.2.1", "Mozilla/5.0", "example.org") {
			t.Fatal("record rejected")
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	var n, views int64
	if err := db.Get(&n, `SELECT COUNT(*) FROM referrer_views_daily`); err != nil || n != 1 {
		t.Fatalf("rows = %d (%v), want 1", n, err)
	}
	if err := db.Get(&views, `SELECT views FROM referrer_views_daily WHERE host = 'example.org'`); err != nil || views != 2 {
		t.Fatalf("views = %d (%v), want 2", views, err)
	}
}

// Report は直近 days 日と前の days 日、今日・昨日、日ごとの推移（欠けた日は 0）、よく読まれているページ、流入元を返す。
func TestBuiltinReport(t *testing.T) {
	db := analyticsDB(t)
	seed := func(date string, views, unique int64) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO site_views_daily (date, views, unique_visitors) VALUES (?, ?, ?)`, date, views, unique); err != nil {
			t.Fatal(err)
		}
	}
	seed("2026-11-28", 50, 40)  // 今日（JST）
	seed("2026-11-27", 7, 6)    // 昨日
	seed("2026-11-22", 3, 3)    // 期間の初日
	seed("2026-11-21", 20, 10)  // 前の期間の最終日
	seed("2026-11-15", 100, 90) // 前の期間の初日
	seed("2026-11-14", 9000, 1) // どちらの期間にも入らない
	seed("2026-11-29", 7777, 1) // 未来（タイムゾーンを変えた後など）
	for _, v := range []struct {
		id, date string
		views    int64
	}{{"a1", "2026-11-28", 30}, {"a2", "2026-11-28", 40}, {"a1", "2026-11-23", 25}, {"a2", "2026-11-21", 500}} {
		if _, err := db.Exec(`INSERT INTO article_views_daily (article_id, date, views, unique_visitors) VALUES (?, ?, ?, 1)`, v.id, v.date, v.views); err != nil {
			t.Fatal(err)
		}
	}
	for _, v := range []struct {
		date, host string
		views      int64
	}{{"2026-11-28", "", 9}, {"2026-11-28", "www.google.com", 30}, {"2026-11-24", "t.co", 9}, {"2026-11-20", "old.example", 999}} {
		if _, err := db.Exec(`INSERT INTO referrer_views_daily (date, host, views) VALUES (?, ?, ?)`, v.date, v.host, v.views); err != nil {
			t.Fatal(err)
		}
	}
	// UTC では 11/27 だが、JST では 11/28 01:30。直近7日は 11/22〜11/28、前の7日は 11/15〜11/21。
	now := time.Date(2026, 11, 27, 16, 30, 0, 0, time.UTC)
	s := NewService(db, WithLocation(jst), WithClock(func() time.Time { return now }))
	defer s.Close()
	r, err := s.Report(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if r.Source != SourceBuiltin {
		t.Errorf("Source = %q, want %q", r.Source, SourceBuiltin)
	}
	if r.Today != (Totals{50, 40}) || r.Yesterday != (Totals{7, 6}) {
		t.Errorf("Today = %+v, Yesterday = %+v", r.Today, r.Yesterday)
	}
	if r.Period != (Totals{60, 49}) || r.PrevPeriod != (Totals{120, 100}) {
		t.Errorf("Period = %+v, PrevPeriod = %+v, want {60 49} / {120 100}", r.Period, r.PrevPeriod)
	}
	if len(r.Daily) != 7 || r.Daily[0] != (DailyPoint{"2026-11-22", 3, 3}) || r.Daily[6] != (DailyPoint{"2026-11-28", 50, 40}) ||
		r.Daily[1] != (DailyPoint{"2026-11-23", 0, 0}) {
		t.Errorf("Daily = %+v", r.Daily)
	}
	wantPages := []PageViews{{ArticleID: "a1", Title: "First", Views: 55}, {ArticleID: "a2", Title: "Second", Views: 40}}
	if !reflect.DeepEqual(r.TopPages, wantPages) {
		t.Errorf("TopPages = %+v, want %+v", r.TopPages, wantPages)
	}
	wantRefs := []ReferrerViews{{"www.google.com", 30}, {"", 9}, {"t.co", 9}}
	if !reflect.DeepEqual(r.Referrers, wantRefs) {
		t.Errorf("Referrers = %+v, want %+v", r.Referrers, wantRefs)
	}

	views, err := s.ArticleViews(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(views, map[string]int64{"a1": 55, "a2": 40}) {
		t.Errorf("ArticleViews = %v", views)
	}
}

// データが無くても日数ぶんの 0 の推移と、空の一覧を返す。上位は TopLimit 件まで。
func TestBuiltinReportEmptyAndLimit(t *testing.T) {
	db := analyticsDB(t)
	s := NewService(db)
	defer s.Close()
	r, err := s.Report(context.Background(), 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Daily) != 30 || r.Period != (Totals{}) || r.TopPages == nil || len(r.TopPages) != 0 || r.Referrers == nil || len(r.Referrers) != 0 {
		t.Fatalf("empty report = %+v", r)
	}
	today := time.Now().Format("2006-01-02")
	for i := range TopLimit + 3 {
		if _, err := db.Exec(`INSERT INTO referrer_views_daily (date, host, views) VALUES (?, ?, ?)`, today, strings.Repeat("x", i+1)+".example", i+1); err != nil {
			t.Fatal(err)
		}
	}
	if r, err = s.Report(context.Background(), 30); err != nil {
		t.Fatal(err)
	}
	if len(r.Referrers) != TopLimit || r.Referrers[0].Views != TopLimit+3 {
		t.Errorf("referrers = %d (first %+v), want %d, most viewed first", len(r.Referrers), r.Referrers[0], TopLimit)
	}
	if r, err = s.Report(context.Background(), 0); err != nil || len(r.Daily) != 1 {
		t.Errorf("Report(0): daily = %d (%v), want 1", len(r.Daily), err)
	}
}
