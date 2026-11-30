// Package analytics records privacy-preserving local page-view statistics and reads them, like any other
// source of reader statistics, as a Report (see Provider).
package analytics

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
)

const (
	flushInterval = 10 * time.Second
	bufferSize    = 4096
)

var botUserAgent = regexp.MustCompile(`(?i)(bot|crawler|spider|crawl|slurp|Googlebot|BingPreview|DuckDuckBot|YandexBot|Baiduspider|facebookexternalhit|Twitterbot|curl|wget|python-requests|Go-http-client|HeadlessChrome)`)

// Stats is a site's or article's daily aggregate.
type Stats struct {
	Date           string `db:"date" json:"date"`
	Views          int64  `db:"views" json:"views"`
	UniqueVisitors int64  `db:"unique_visitors" json:"unique_visitors"`
}

// PopularArticle contains an article identifier and its aggregate page views.
type PopularArticle struct {
	ArticleID      string `db:"article_id" json:"article_id"`
	Views          int64  `db:"views" json:"views"`
	UniqueVisitors int64  `db:"unique_visitors" json:"unique_visitors"`
}

type event struct {
	articleID string
	date      string
	visitor   string
	// referrer は流入元のホスト名（"" は直接）。
	referrer string
}
type aggregate struct{ views, unique int64 }

// Service batches page views in memory and persists only daily aggregates: views and unique visitors per
// article and per site, and views per referrer host. Days older than DailyRetentionDays are rolled up into monthly
// totals by Compact, so the stored data stays bounded. Daily dates are calendar days in the service's location
// (see WithLocation). Service is also the built-in Provider (SourceBuiltin).
type Service struct {
	db            *sqlx.DB
	loc           *time.Location
	now           func() time.Time
	mu            sync.Mutex // protects closed, salt rotation, and channel sends
	closed        bool
	day           string
	salt          []byte
	events        chan event
	flushRequests chan chan error
	stop          chan struct{}
	done          chan struct{}
	closeErr      error
}

// Option configures a Service.
type Option func(*Service)

// WithLocation sets the time zone whose calendar days bound the daily aggregates.
// A nil location means time.Local (the default).
func WithLocation(loc *time.Location) Option {
	return func(s *Service) { s.loc = loc }
}

// WithClock sets the function that returns the current time (the default is time.Now).
func WithClock(now func() time.Time) Option {
	return func(s *Service) { s.now = now }
}

// NewService starts a service that flushes pending aggregates every ten seconds.
func NewService(db *sqlx.DB, opts ...Option) *Service {
	s := &Service{db: db, events: make(chan event, bufferSize), flushRequests: make(chan chan error), stop: make(chan struct{}), done: make(chan struct{})}
	for _, opt := range opts {
		opt(s)
	}
	if s.loc == nil {
		s.loc = time.Local
	}
	if s.now == nil {
		s.now = time.Now
	}
	_ = s.rotateSalt(s.now())
	go s.run()
	return s
}

// Location returns the time zone whose calendar days bound the daily aggregates.
func (s *Service) Location() *time.Location { return s.loc }

// date returns the aggregate date (YYYY-MM-DD) of t in the service's location.
func (s *Service) date(t time.Time) string { return t.In(s.loc).Format("2006-01-02") }

// period returns the first and last dates of the trailing days that end today (inclusive).
// Rows dated after today (e.g. recorded before a time zone change) are left out.
func (s *Service) period(days int) (from, to string) {
	today := s.now().In(s.loc)
	return s.date(today.AddDate(0, 0, -(days - 1))), s.date(today)
}

// rotateSalt replaces the visitor-hash salt when the local day changes, so a visitor is
// counted once per aggregate date and hashes cannot be linked across days.
func (s *Service) rotateSalt(now time.Time) error {
	day := s.date(now)
	if s.day == day && len(s.salt) != 0 {
		return nil
	}
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		return fmt.Errorf("analytics: generate daily salt: %w", err)
	}
	s.day, s.salt = day, salt
	return nil
}

// RecordView queues a page view without a referrer (counted as direct). See RecordViewFrom.
func (s *Service) RecordView(articleID, ip, userAgent string) bool {
	return s.RecordViewFrom(articleID, ip, userAgent, "")
}

// RecordViewFrom queues a page view that came from referrerHost (see ReferrerHost; "" is direct). It returns
// false for bots, blank article IDs, a closed service, or a full buffer; accepted views are persisted
// asynchronously. Only the referrer's host name is kept: anything that is not a plain host name, or that points
// to this computer, is counted as direct. The IP address and User-Agent are only hashed with a daily salt to
// count unique visitors and are never stored.
func (s *Service) RecordViewFrom(articleID, ip, userAgent, referrerHost string) bool {
	if strings.TrimSpace(articleID) == "" || botUserAgent.MatchString(userAgent) {
		return false
	}
	referrer := normalizeHost(referrerHost)
	if referrer != "" && isLocalHost(referrer) {
		referrer = ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.rotateSalt(s.now()) != nil {
		return false
	}
	mac := hmac.New(sha256.New, s.salt)
	_, _ = mac.Write([]byte(ip + "\x00" + userAgent))
	e := event{articleID: articleID, date: s.day, visitor: string(mac.Sum(nil)), referrer: referrer}
	select {
	case s.events <- e:
		return true
	default:
		return false
	}
}

// TrackView is an alias for RecordView.
func (s *Service) TrackView(articleID, ip, userAgent string) bool {
	return s.RecordView(articleID, ip, userAgent)
}

func (s *Service) run() {
	defer close(s.done)
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	articleTotals := make(map[string]aggregate)
	siteTotals := make(map[string]aggregate)
	articleUnique := make(map[string]map[string]struct{})
	siteUnique := make(map[string]map[string]struct{})
	// referrerTotals は "日付\x00ホスト名" ごとの閲覧数。
	referrerTotals := make(map[string]int64)
	flush := func() error {
		if len(articleTotals) == 0 && len(siteTotals) == 0 && len(referrerTotals) == 0 {
			return nil
		}
		tx, err := s.db.Beginx()
		if err != nil {
			return fmt.Errorf("analytics: begin flush: %w", err)
		}
		for key, a := range articleTotals {
			date, id, _ := strings.Cut(key, "\x00")
			// Skip articles removed since the view was queued (e.g. by a backup restore); a foreign key
			// failure would otherwise abort every later flush.
			if _, err = tx.Exec(`INSERT INTO article_views_daily (article_id, date, views, unique_visitors)
				SELECT ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM articles WHERE id = ?)
				ON CONFLICT(article_id, date) DO UPDATE SET views = views + excluded.views, unique_visitors = unique_visitors + excluded.unique_visitors`, id, date, a.views, a.unique, id); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("analytics: flush article views: %w", err)
			}
		}
		for date, a := range siteTotals {
			if _, err = tx.Exec(`INSERT INTO site_views_daily (date, views, unique_visitors) VALUES (?, ?, ?)
				ON CONFLICT(date) DO UPDATE SET views = views + excluded.views, unique_visitors = unique_visitors + excluded.unique_visitors`, date, a.views, a.unique); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("analytics: flush site views: %w", err)
			}
		}
		for key, views := range referrerTotals {
			date, host, _ := strings.Cut(key, "\x00")
			if _, err = tx.Exec(`INSERT INTO referrer_views_daily (date, host, views) VALUES (?, ?, ?)
				ON CONFLICT(date, host) DO UPDATE SET views = views + excluded.views`, date, host, views); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("analytics: flush referrer views: %w", err)
			}
		}
		if err = tx.Commit(); err != nil {
			return fmt.Errorf("analytics: commit flush: %w", err)
		}
		clear(articleTotals)
		clear(siteTotals)
		clear(referrerTotals)
		return nil
	}
	consume := func(e event) {
		ak := e.date + "\x00" + e.articleID
		a := articleTotals[ak]
		a.views++
		if articleUnique[ak] == nil {
			articleUnique[ak] = make(map[string]struct{})
		}
		if _, exists := articleUnique[ak][e.visitor]; !exists {
			articleUnique[ak][e.visitor] = struct{}{}
			a.unique++
		}
		articleTotals[ak] = a
		s := siteTotals[e.date]
		s.views++
		if siteUnique[e.date] == nil {
			siteUnique[e.date] = make(map[string]struct{})
		}
		if _, exists := siteUnique[e.date][e.visitor]; !exists {
			siteUnique[e.date][e.visitor] = struct{}{}
			s.unique++
		}
		siteTotals[e.date] = s
		referrerTotals[e.date+"\x00"+e.referrer]++
	}
	// Capture the queue length so incoming views cannot starve a requested flush.
	drain := func() {
		for range len(s.events) {
			consume(<-s.events)
		}
	}
	for {
		select {
		case e := <-s.events:
			consume(e)
		case <-ticker.C:
			if err := flush(); err != nil {
				s.rememberError(err)
			}
		case reply := <-s.flushRequests:
			drain()
			reply <- flush()
		case <-s.stop:
			drain()
			if err := flush(); err != nil {
				s.rememberError(err)
			}
			return
		}
	}
}
func (s *Service) rememberError(err error) {
	s.mu.Lock()
	s.closeErr = errors.Join(s.closeErr, err)
	s.mu.Unlock()
}

// Close stops accepting views and synchronously flushes all queued aggregates.
func (s *Service) Close() error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.stop)
	}
	s.mu.Unlock()
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closeErr
}

// Shutdown is an alias for Close.
func (s *Service) Shutdown() error { return s.Close() }

// GetArticleViews returns an article's all-time totals: its daily statistics plus the monthly totals that older
// days were rolled up into (see Compact).
func (s *Service) GetArticleViews(id string) (Stats, error) {
	var result Stats
	result.Date = "all"
	err := s.db.Get(&result, `SELECT COALESCE(SUM(views), 0) AS views, COALESCE(SUM(unique_visitors), 0) AS unique_visitors FROM (
		SELECT views, unique_visitors FROM article_views_daily WHERE article_id = ?
		UNION ALL SELECT views, unique_visitors_sum FROM article_views_monthly WHERE article_id = ?)`, id, id)
	if err != nil {
		return Stats{}, fmt.Errorf("analytics: get article views: %w", err)
	}
	return result, nil
}

// GetPopularArticles returns the most viewed articles in the trailing days (local dates, inclusive).
func (s *Service) GetPopularArticles(limit, days int) ([]PopularArticle, error) {
	if limit <= 0 || days <= 0 {
		return []PopularArticle{}, nil
	}
	from, to := s.period(days)
	var result []PopularArticle
	err := s.db.Select(&result, `SELECT article_id, SUM(views) AS views, SUM(unique_visitors) AS unique_visitors FROM article_views_daily WHERE date BETWEEN ? AND ? GROUP BY article_id ORDER BY views DESC, article_id LIMIT ?`, from, to, limit)
	if err != nil {
		return nil, fmt.Errorf("analytics: get popular articles: %w", err)
	}
	return result, nil
}

// GetSiteStats returns daily site totals in the trailing days (local dates, inclusive), newest first.
func (s *Service) GetSiteStats(days int) ([]Stats, error) {
	if days <= 0 {
		return []Stats{}, nil
	}
	from, to := s.period(days)
	var result []Stats
	err := s.db.Select(&result, `SELECT date, views, unique_visitors FROM site_views_daily WHERE date BETWEEN ? AND ? ORDER BY date DESC LIMIT ?`, from, to, days)
	if errors.Is(err, sql.ErrNoRows) {
		return []Stats{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("analytics: get site stats: %w", err)
	}
	return result, nil
}

// Service は内蔵の集計の Provider。
var _ Provider = (*Service)(nil)

// reportReader binds all the queries in a report to one reference time in the site's location.
type reportReader struct {
	db         sqlx.QueryerContext
	today      time.Time
	publicOnly bool
}

// PublicSnapshot reads sync analytics from the caller's read-only transaction. Only pages
// visible to readers at the reference time can appear in the publish server's ranking.
func (s *Service) PublicSnapshot(tx *sqlx.Tx) Provider {
	return reportReader{db: tx, today: s.now().In(s.loc), publicOnly: true}
}

// Report は直近 days 日（今日を含む）の内蔵の集計を返す（SourceBuiltin）。日付はサービスのタイムゾーンの暦日。
// TopPages は記事 ID とタイトルだけを持つ（公開 URL は画面側が記事の種類・トップページの設定から決める）。
// days が 1 未満なら 1 日とみなす。
func (s *Service) Report(ctx context.Context, days int) (Report, error) {
	return reportReader{db: s.db, today: s.now().In(s.loc)}.Report(ctx, days)
}

func (reader reportReader) Report(ctx context.Context, days int) (Report, error) {
	days = max(days, 1)
	today := reader.today
	start := today.AddDate(0, 0, -(days - 1))
	prevStart := start.AddDate(0, 0, -days)
	from, to := start.Format(time.DateOnly), today.Format(time.DateOnly)

	var rows []Stats
	if err := sqlx.SelectContext(ctx, reader.db, &rows, `SELECT date, views, unique_visitors FROM site_views_daily WHERE date BETWEEN ? AND ?`,
		prevStart.Format(time.DateOnly), to); err != nil {
		return Report{}, fmt.Errorf("analytics: report site views: %w", err)
	}
	byDate := make(map[string]Totals, len(rows))
	for _, r := range rows {
		byDate[r.Date] = Totals{Views: r.Views, Visitors: r.UniqueVisitors}
	}
	r := Report{Source: SourceBuiltin, Daily: make([]DailyPoint, 0, days), TopPages: []PageViews{}, Referrers: []ReferrerViews{}}
	for i := range days {
		d := start.AddDate(0, 0, i).Format(time.DateOnly)
		t := byDate[d]
		r.Daily = append(r.Daily, DailyPoint{Date: d, Views: t.Views, Visitors: t.Visitors})
		r.Period.Views, r.Period.Visitors = r.Period.Views+t.Views, r.Period.Visitors+t.Visitors
		p := byDate[prevStart.AddDate(0, 0, i).Format(time.DateOnly)]
		r.PrevPeriod.Views, r.PrevPeriod.Visitors = r.PrevPeriod.Views+p.Views, r.PrevPeriod.Visitors+p.Visitors
	}
	r.Today, r.Yesterday = byDate[to], byDate[today.AddDate(0, 0, -1).Format(time.DateOnly)]

	var pages []struct {
		ArticleID string `db:"article_id"`
		Title     string `db:"title"`
		Views     int64  `db:"views"`
	}
	filter := ""
	args := []any{from, to}
	if reader.publicOnly {
		filter = " AND a.slug <> '' AND " + article.VisibleCondition
		args = append(args, article.StatusPublished, today.UTC())
	}
	if err := sqlx.SelectContext(ctx, reader.db, &pages, `SELECT v.article_id, a.title, SUM(v.views) AS views
		FROM article_views_daily v JOIN articles a ON a.id = v.article_id
		WHERE v.date BETWEEN ? AND ?`+filter+` GROUP BY v.article_id ORDER BY views DESC, v.article_id LIMIT ?`, append(args, TopLimit)...); err != nil {
		return Report{}, fmt.Errorf("analytics: report top pages: %w", err)
	}
	for _, p := range pages {
		r.TopPages = append(r.TopPages, PageViews{ArticleID: p.ArticleID, Title: p.Title, Views: p.Views})
	}
	var refs []struct {
		Host  string `db:"host"`
		Views int64  `db:"views"`
	}
	if err := sqlx.SelectContext(ctx, reader.db, &refs, `SELECT host, SUM(views) AS views FROM referrer_views_daily
		WHERE date BETWEEN ? AND ? GROUP BY host ORDER BY views DESC, host LIMIT ?`, from, to, TopLimit); err != nil {
		return Report{}, fmt.Errorf("analytics: report referrers: %w", err)
	}
	for _, ref := range refs {
		r.Referrers = append(r.Referrers, ReferrerViews{Host: ref.Host, Views: ref.Views})
	}
	return r, nil
}

// ArticleViews は記事 ID ごとの直近 days 日（今日を含む）の閲覧数を返す。days が 1 未満なら 1 日とみなす。
func (s *Service) ArticleViews(ctx context.Context, days int) (map[string]int64, error) {
	return reportReader{db: s.db, today: s.now().In(s.loc)}.ArticleViews(ctx, days)
}

func (reader reportReader) ArticleViews(ctx context.Context, days int) (map[string]int64, error) {
	from, to := reader.today.AddDate(0, 0, 1-max(days, 1)).Format(time.DateOnly), reader.today.Format(time.DateOnly)
	var rows []struct {
		ArticleID string `db:"article_id"`
		Views     int64  `db:"views"`
	}
	if err := sqlx.SelectContext(ctx, reader.db, &rows, `SELECT article_id, SUM(views) AS views FROM article_views_daily
		WHERE date BETWEEN ? AND ? GROUP BY article_id`, from, to); err != nil {
		return nil, fmt.Errorf("analytics: article views: %w", err)
	}
	views := make(map[string]int64, len(rows))
	for _, r := range rows {
		views[r.ArticleID] = r.Views
	}
	return views, nil
}
