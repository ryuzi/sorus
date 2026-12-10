package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/analytics"
)

// 閲覧数の日別の詳細を90日に収める処理（analytics.Service.Maintain）は、サーバー版・デスクトップ版・公開専用サーバーの
// どれでも、起動直後に定期処理（scheduler の1日1回の枠）から動く。古い日は月別の表へ移り、直近の日は残る。
func TestAnalyticsRetentionRunsOnStartInEveryMode(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]Config{
		"server":      {},
		"desktop":     {Desktop: true},
		"public-only": {PublicOnly: true},
	} {
		t.Run(name, func(t *testing.T) {
			env := newTestEnvWith(t, cfg, func(db *sqlx.DB) {
				if _, err := db.Exec(`INSERT INTO site_views_daily (date, views, unique_visitors) VALUES
					(date('now', '-400 days'), 7, 3), (date('now', '-10 days'), 5, 2)`); err != nil {
					t.Fatal(err)
				}
			})
			if env.server.scheduler == nil {
				t.Fatal("scheduler is not running")
			}
			waitForCond(t, "old daily views to move into monthly totals", func() bool {
				var n int
				return env.db.Get(&n, `SELECT COUNT(*) FROM site_views_daily`) == nil && n == 1
			})
			var views int64
			if err := env.db.Get(&views, `SELECT SUM(views) FROM site_views_monthly`); err != nil || views != 7 {
				t.Errorf("monthly views = %d (%v), want 7", views, err)
			}
		})
	}
}

// 1日の上位に入らなかった流入元をまとめた行（analytics.OtherHost）は、ダッシュボードの流入元に「その他」と出る。
func TestDashboardShowsMergedReferrersAsOther(t *testing.T) {
	t.Parallel()
	env := newPublicEnv(t)
	env.setClock(time.Date(2026, 11, 28, 3, 0, 0, 0, time.UTC))
	if _, err := env.db.Exec(`INSERT INTO referrer_views_daily (date, host, views) VALUES
		('2026-11-27', ?, 9), ('2026-11-27', 'www.google.com', 5), ('2026-11-27', '', 3)`, analytics.OtherHost); err != nil {
		t.Fatal(err)
	}
	c := env.loggedIn(studentA)
	referrers := func() string {
		t.Helper()
		res := c.get("/admin")
		expectStatus(t, res, http.StatusOK)
		sec := res.Body[indexOf(t, res.Body, `id="referrers"`):]
		return sec[:strings.Index(sec, "</section>")]
	}
	sec := referrers()
	expectContains(t, sec, ">その他</span>", ">www.google.com</span>", "直接（ブックマーク")
	expectNotContains(t, sec, ">"+analytics.OtherHost+"</span>")
	c.useEnglish()
	expectContains(t, referrers(), ">Other</span>")
}
