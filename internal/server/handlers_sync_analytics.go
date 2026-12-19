package server

// 公開サーバーが数えた読者の数字を、つないだ PC の sorus に返す（同期 API の analytics_report。
// docs/specs/analytics-unify.md §6 Q1）。公開サーバーは公開サイトを自分で配信するため、内蔵の集計（analytics.Service）で
// 読まれた数を数えている。デスクトップ版の PC は読者の訪問を受け取れないため、この数字を読んで出す（analytics_remote.go）。
//
// 返すのは管理画面に出す範囲（analytics.Report と同じ項目）と記事ごとの閲覧数だけで、訪問者ごとの記録（ハッシュを含む）は
// 返さない。記事には公開サーバーの記事 ID とスラッグを付ける。PC と公開サーバーでは記事 ID が違うため、PC はスラッグで
// 自分の記事と照合する（原則「参照はスラッグ」）。読み取りだけで、何も変えない。回数の制限は同期 API 全体のもの
// （syncHandler）がそのままかかる。

import (
	"context"
	"database/sql"
	"net/http"
	"sort"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/analytics"
	"sorus/internal/article"
)

// syncAnalyticsDays は analytics_report の期間を 1〜MaxSyncAnalyticsDays に収める。省略（0）なら管理画面と同じ analyticsDays。
func syncAnalyticsDays(days int) int {
	switch {
	case days == 0:
		return analyticsDays
	case days < 1:
		return 1
	case days > MaxSyncAnalyticsDays:
		return MaxSyncAnalyticsDays
	}
	return days
}

// syncAnalyticsBetweenReads は試験だけが差し込む（本番では nil）。記事の順位を読んだ後、記事ごとの閲覧数を読む前に呼ぶ
// （そのあいだに別の接続の書き込みが確定しても、同じスナップショットを読むことを確かめる）。
var syncAnalyticsBetweenReads func()

// syncAnalyticsReport は直近 req.Days 日の読者の数字を返す（SyncAnalyticsReportResponse）。
func (s *Server) syncAnalyticsReport(c echo.Context, req *SyncRequest) error {
	if s.analytics == nil {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "この公開サーバーは読者の数字を数えていません")
	}
	ctx := c.Request().Context()
	days := syncAnalyticsDays(req.Days)
	tx, err := s.db.BeginTxx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	snapshot := s.analytics.PublicSnapshot(tx)
	r, err := snapshot.Report(ctx, days)
	if err != nil {
		return err
	}
	if syncAnalyticsBetweenReads != nil {
		syncAnalyticsBetweenReads()
	}
	views, err := snapshot.ArticleViews(ctx, days)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(views)+len(r.TopPages))
	for id := range views {
		ids = append(ids, id)
	}
	for _, p := range r.TopPages {
		ids = append(ids, p.ArticleID)
	}
	refs, err := analyticsArticleRefs(ctx, tx, "id", ids)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	byID := make(map[string]analyticsArticleRef, len(refs))
	for _, ref := range refs {
		byID[ref.ID] = ref
	}
	fronts, err := s.frontPageSlugs(ctx)
	if err != nil {
		return err
	}

	res := SyncAnalyticsReportResponse{
		ExternalSite: s.externalSite(),
		Action:       SyncActionAnalyticsReport, Days: days,
		Today: syncAnalyticsTotals(r.Today), Yesterday: syncAnalyticsTotals(r.Yesterday),
		Period: syncAnalyticsTotals(r.Period), PrevPeriod: syncAnalyticsTotals(r.PrevPeriod),
		Daily:     make([]SyncAnalyticsDay, 0, len(r.Daily)),
		TopPages:  make([]SyncAnalyticsPage, 0, len(r.TopPages)),
		Referrers: make([]SyncAnalyticsReferrer, 0, len(r.Referrers)),
		Articles:  make([]SyncAnalyticsArticle, 0, len(views)),
		DayEndsIn: s.analyticsDayEndsIn(r),
	}
	for _, d := range r.Daily {
		res.Daily = append(res.Daily, SyncAnalyticsDay{Date: d.Date, Views: d.Views, Visitors: d.Visitors})
	}
	// よく読まれているページは記事 ID で数えている。ゴミ箱の記事・消えた記事は外す（PC でも照合できないため）。
	for _, p := range r.TopPages {
		ref, ok := byID[p.ArticleID]
		if !ok {
			continue
		}
		res.TopPages = append(res.TopPages, SyncAnalyticsPage{ArticleID: ref.ID, Slug: ref.Slug, Title: ref.Title, Views: p.Views,
			Path: publicURLPath(ref.Kind, ref.Slug, fronts.forLang(ref.Lang), ref.Lang)})
	}
	for _, ref := range r.Referrers {
		res.Referrers = append(res.Referrers, SyncAnalyticsReferrer{Host: ref.Host, Views: ref.Views})
	}
	for id, v := range views {
		if ref, ok := byID[id]; ok {
			res.Articles = append(res.Articles, SyncAnalyticsArticle{ID: id, Slug: ref.Slug, Views: v})
		}
	}
	sort.Slice(res.Articles, func(i, j int) bool {
		a, b := res.Articles[i], res.Articles[j]
		return a.Views > b.Views || a.Views == b.Views && a.Slug < b.Slug
	})
	return c.JSON(http.StatusOK, res)
}

// analyticsDayEndsIn は r を集計した日（Daily の最後の日付。サイトのタイムゾーンの今日）が終わるまでの秒数を返す（1秒未満は
// 切り捨て）。残りが1秒未満・読み終えた時点で日付が変わっていた・日付が分からないときは 0（PC は覚えない）。
func (s *Server) analyticsDayEndsIn(r analytics.Report) *int64 {
	var secs int64
	if len(r.Daily) > 0 {
		if day, err := time.Parse(time.DateOnly, r.Daily[len(r.Daily)-1].Date); err == nil {
			left := nextDayStart(day.Year(), day.Month(), day.Day(), s.analytics.Location()).Sub(s.now())
			secs = max(int64(left/time.Second), 0)
		}
	}
	return &secs
}

// nextDayStart は、loc の暦日 y-m-d の翌日が始まる時刻（loc でその日付になる最初の時刻）を返す。日付は中立の暦で数え、
// 夏時間で翌日の午前0時が無い日（America/Santiago の夏時間の始まり。0:00 が 1:00 に飛ぶ）は、時計が飛ぶ切り替えの時刻に
// する（time.Date は無い時刻を前後どちらにも正規化しうるため、正規化された結果から切り替えの時刻を求める）。
func nextDayStart(y int, m time.Month, d int, loc *time.Location) time.Time {
	next := time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)
	t := time.Date(next.Year(), next.Month(), next.Day(), 0, 0, 0, 0, loc)
	calendarDay := func(t time.Time) time.Time {
		y, m, d := t.Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	}
	if calendarDay(t).Before(next) { // 前日の時刻（23:00 など）に正規化された。翌日はこの時間帯が終わる切り替えで始まる
		if _, end := t.ZoneBounds(); !end.IsZero() {
			return end
		}
		return t
	}
	// 切り替えの後（1:00 など）に正規化されていれば、翌日は切り替えの時刻で始まる。
	if start, _ := t.ZoneBounds(); start.Before(t) && !calendarDay(start).Before(next) {
		return start
	}
	return t
}

func syncAnalyticsTotals(t analytics.Totals) SyncAnalyticsTotals {
	return SyncAnalyticsTotals{Views: t.Views, Visitors: t.Visitors}
}

// analyticsArticleRef は読者の数字に付ける記事の情報。
type analyticsArticleRef struct {
	ID    string       `db:"id"`
	Slug  string       `db:"slug"`
	Title string       `db:"title"`
	Kind  article.Kind `db:"kind"`
	Lang  string       `db:"lang"`
}

// analyticsArticleRefsChunk は analyticsArticleRefs が1回の問い合わせで照合する値の数（SQLite の変数の数の上限より十分小さく）。
const analyticsArticleRefsChunk = 500

// analyticsArticleRefs は記事 ID（by が "id"）またはスラッグ（by が "slug"）が values のどれかに当たる、ゴミ箱に無い記事を
// 返す。空の値は無視する。公開サーバーは記事 ID で、PC はスラッグで照合する（PC と公開サーバーで記事 ID が違うため）。
func analyticsArticleRefs(ctx context.Context, db sqlx.QueryerContext, by string, values []string) ([]analyticsArticleRef, error) {
	column := "id"
	if by == "slug" {
		column = "slug"
	}
	seen := make(map[string]bool, len(values))
	uniq := make([]string, 0, len(values))
	for _, v := range values {
		if v != "" && !seen[v] {
			seen[v] = true
			uniq = append(uniq, v)
		}
	}
	var out []analyticsArticleRef
	for start := 0; start < len(uniq); start += analyticsArticleRefsChunk {
		q, args, err := sqlx.In(`SELECT id, slug, title, kind, COALESCE(NULLIF(lang, ''), 'ja') AS lang FROM articles
			WHERE `+column+` IN (?) AND status <> ? AND slug <> ''`, uniq[start:min(start+analyticsArticleRefsChunk, len(uniq))], article.StatusDeleted)
		if err != nil {
			return nil, err
		}
		var rows []analyticsArticleRef
		if err := sqlx.SelectContext(ctx, db, &rows, q, args...); err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}
