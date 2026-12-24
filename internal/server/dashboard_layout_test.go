package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/backup"
)

// indexOf は body の中で s が最初に現れる位置を返す。無ければテストを止める。
func indexOf(t *testing.T, body, s string) int {
	t.Helper()
	i := strings.Index(body, s)
	if i < 0 {
		t.Fatalf("body does not contain %q", s)
	}
	return i
}

// 上部ナビの入口とダッシュボードの見出しは同じ名前（JA=ダッシュボード / EN=Dashboard）。
func TestDashboardNavMatchesHeading(t *testing.T) {
	t.Parallel()
	env := newPagesEnv(t, Config{})
	c := env.loggedIn(admin)
	body := c.get("/admin").Body
	expectContains(t, body, `aria-current="page">ダッシュボード</a>`, `<h1 class="text-xl font-bold text-neutral-900">ダッシュボード</h1>`)
	button := between(t, body, `id="dashboard-new-article"`, "</a>")
	expectContains(t, button, `<svg`, `<span>新しい記事</span>`)
	expectNotContains(t, body, `>ホーム</a>`, "やるべきことと、サイトの読まれ方をまとめて確認できます。")
	c.useEnglish()
	body = c.get("/admin").Body
	expectContains(t, body, `aria-current="page">Dashboard</a>`, `<h1 class="text-xl font-bold text-neutral-900">Dashboard</h1>`)
	expectNotContains(t, body, `>Home</a>`)
}

// よく読まれているページ: 公開中の記事は公開ページ（新しいタブ。公開サイトの URL があれば本番の URL）、未公開の記事は編集画面へ。各行の右に「編集」を置く
// （記事を編集できるライター・編集者・管理者だけ）。
func TestDashboardPopularLinks(t *testing.T) {
	t.Parallel()
	env := newPublicEnv(t)
	keion := env.articleIDBySlug("keion-live")
	draft := seedArticle(t, env.db, article.Article{Title: "まだ下書きの記事", Slug: "still-draft", ContentMarkdown: "本文",
		AuthorID: studentA.ID, Status: article.StatusDraft})
	seedViews(t, env, keion, 0, 50, 40)
	seedViews(t, env, draft, 0, 20, 10)

	popular := func(c *client) string {
		t.Helper()
		res := c.get("/admin")
		expectStatus(t, res, http.StatusOK)
		return res.Body[indexOf(t, res.Body, `id="popular-articles"`):]
	}
	for _, u := range []testUser{studentA, chief, admin} {
		pop := popular(env.loggedIn(u))
		expectContains(t, pop,
			`<a href="`+testBaseURL+`/articles/keion-live" target="_blank" rel="noopener" class="popular-title`,
			`<a href="/admin/articles/`+draft+`/edit" class="popular-title`, "未公開",
			`<a href="/admin/articles/`+keion+`/edit" class="popular-edit btn btn-secondary btn-sm shrink-0"`,
			`<a href="/admin/articles/`+draft+`/edit" class="popular-edit btn btn-secondary btn-sm shrink-0"`)
		// 公開中の記事のタイトルは編集画面へ行かない（編集は右の「編集」から）。
		expectNotContains(t, pop, `<a href="/admin/articles/`+keion+`/edit" class="popular-title`)
	}

	c := env.loggedIn(studentA)
	c.useEnglish()
	expectContains(t, popular(c), "Not public", ">Edit</a>", "opens the public page in a new tab")
}

func TestDashboardShowsOnlyArticleStatusesWithWork(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	c := env.loggedIn(chief)
	c.useEnglish()
	body := c.get("/admin").Body
	expectContains(t, body, `href="/admin/articles/new" id="dashboard-new-article"`, `<span>New article</span>`,
		">Analytics</h2>", "Last 30 days")
	expectNotContains(t, body, `id="dashboard-actions"`, `id="article-status"`, `id="dashboard-status"`,
		`id="remote-pending"`, `id="ai-proposals"`, "See what needs your attention", "View published articles")

	for _, status := range []article.Status{article.StatusReview, article.StatusDraft, article.StatusScheduled} {
		a := article.Article{Title: string(status), Slug: string(status), Status: status}
		if status == article.StatusScheduled {
			a.Status = article.StatusPublished
			at := time.Now().Add(time.Hour)
			a.PublishedAt = &at
		}
		seedArticle(t, env.db, a)
		body = c.get("/admin").Body
	}
	expectContains(t, body, ">Action needed</h2>", "Articles awaiting review", "Unfinished drafts", "Scheduled to publish",
		`href="/admin/articles?status=review"`, `href="/admin/articles?status=draft"`, `href="/admin/articles?status=scheduled"`)
	actions := indexOf(t, body, `id="article-status"`)
	analytics := indexOf(t, body, `id="analytics"`)
	if actions > analytics {
		t.Fatal("article actions should appear above analytics")
	}
	expectNotContains(t, body[actions:analytics], `href="/admin/articles?status=published"`, "校閲待ち", "下書き", "公開予約")
	expectNotContains(t, body[analytics:], `id="analytics-articles-link"`, `href="/admin/articles?status=published"`)
}

func TestDashboardAnalyticsVisibleOnDesktopOnboarding(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{Desktop: true}, nil)
	res := env.loggedIn(admin).get("/admin")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `id="dashboard-onboarding"`, `data-onboarding-step="1" data-done="false"`,
		`<section id="analytics"`, `id="analytics-unmeasurable"`)
	expectNotContains(t, res.Body, "analytics-quiet")
}

func TestDashboardDailyTableCollapsedWithoutViews(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	res := env.loggedIn(admin).get("/admin")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `data-onboarding-step="1" data-done="false"`, `<section id="analytics"`)
	expectNotContains(t, res.Body, "analytics-quiet")
	trend := between(t, res.Body, `id="pv-trend"`, "</section>")
	expectContains(t, trend, `id="pv-trend-empty"`, `<details class="mt-3 text-sm">`)
	expectNotContains(t, trend, `<details open `)
}

func TestDashboardDailyTable(t *testing.T) {
	t.Parallel()
	env := newPublicEnv(t)
	env.setClock(time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC))
	seedViews(t, env, "", 0, 8, 3)
	seedViews(t, env, "", 1, 5, 0)
	seedViews(t, env, "", 2, 4, 2)
	c := env.loggedIn(chief)

	res := c.get("/admin")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, ">確認・対応が必要な項目</h2>", ">アクセス解析</h2>")
	expectNotContains(t, res.Body, "公開中の記事を見る")
	trend := between(t, res.Body, `id="pv-trend"`, "</section>")
	expectContains(t, trend, `<details open `, ">1人あたりの閲覧数</th>")
	chart := between(t, trend, `<svg class="pv-chart`, "</svg>")
	if oldest, today := indexOf(t, chart, `data-date="2026-09-21"`), indexOf(t, chart, `data-date="2026-10-20"`); oldest >= today {
		t.Error("chart should show the oldest date before today")
	}

	table := between(t, trend, "<tbody", "</tbody>")
	rows := strings.Split(table, "<tr>")
	if got := len(rows) - 1; got != analyticsDays {
		t.Fatalf("daily table has %d rows, want %d", got, analyticsDays)
	}
	for i, row := range rows[1:] {
		date := env.server.now().In(env.server.timeLocation()).AddDate(0, 0, -i).Format(analyticsDate)
		expectContains(t, row, ">"+date+"</td>")
	}
	expectContains(t, rows[1], ">8</td>", ">3</td>", ">2.7</td>")
	expectContains(t, rows[2], ">5</td>", ">0</td>", ">—</td>")
	expectContains(t, rows[3], ">4</td>", ">2</td>", ">2.0</td>")

	c.useEnglish()
	trend = between(t, c.get("/admin").Body, `id="pv-trend"`, "</section>")
	expectContains(t, trend, `<details open `, ">Views / visitor</th>")
	expectNotContains(t, trend, "1人あたりの閲覧数")
}

func TestDashboardPublishPanelPlacement(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{Desktop: true}, nil)
	c := env.loggedIn(admin)
	const panel = `data-publish-panel="/admin/publish/panel"`

	// 公開先が無いうちは、公開先を選ぶ案内を「はじめの3ステップ」の 2. にまとめ、下の対応項目に同じ案内を重ねない。
	body := c.get("/admin").Body
	expectContains(t, body, `id="dashboard-onboarding"`, `id="onboarding-destination"`)
	expectNotContains(t, body, panel)
	expectContains(t, c.get("/admin/publish/panel").Body, `id="publish-dashboard-setup"`)
	if indexOf(t, body, `id="onboarding-destination"`) > indexOf(t, body, `id="analytics"`) {
		t.Error("publish setup should appear above analytics")
	}

	saveFolderDestination(t, c, filepath.Join(t.TempDir(), "out"))
	if out := c.reflectAndWait(); !out.OK {
		t.Fatalf("initial reflect failed: %s", out.Error)
	}
	body = c.get("/admin").Body
	expectNotContains(t, body, "data-publish-panel", `id="dashboard-status"`)
	expectContains(t, body, `id="analytics-unmeasurable"`)

	id := publishedArticle(t, env, "未反映の記事", "pending")
	expectContains(t, c.get("/admin").Body, panel)
	expectContains(t, c.get("/admin/publish/panel").Body, "まだサイトに反映していない変更があります")
	if out := c.reflectAndWait(); !out.OK {
		t.Fatalf("article reflect failed: %s", out.Error)
	}
	expectNotContains(t, c.get("/admin").Body, "data-publish-panel")

	a, err := env.server.articles.GetByID(id)
	if err != nil {
		t.Fatal(err)
	}
	a.Title = "公開済みの記事を編集"
	if err := env.server.articles.Save(a); err != nil {
		t.Fatal(err)
	}
	expectContains(t, c.get("/admin").Body, panel)

	st := env.server.publishState()
	st.mu.Lock()
	st.last = &publishOutcome{OK: false, FinishedText: "11/18 10:00"}
	st.mu.Unlock()
	expectContains(t, c.get("/admin").Body, panel)
	expectContains(t, c.get("/admin/publish/panel").Body, "できませんでした")

	// 予約時刻を過ぎた記事の確認は一度だけ尋ねる。
	st.mu.Lock()
	st.last = &publishOutcome{OK: true, FinishedText: "11/18 10:05"}
	st.addOverdue("overdue-1")
	st.overdueAsked = false
	st.mu.Unlock()
	expectContains(t, c.get("/admin").Body, panel)
	expectContains(t, c.get("/admin/publish/panel").Body, "予約時刻を過ぎた記事が 1 件あります。")
	expectNotContains(t, c.get("/admin/publish/panel").Body, "予約時刻を過ぎた記事")
	expectNotContains(t, newPagesEnv(t, Config{}).loggedIn(chief).get("/admin").Body, "data-publish-panel")
}

func TestDashboardBackupStatusPlacement(t *testing.T) {
	t.Parallel()
	env, _ := newDesktopEnv(t)
	c := env.completeSetup()
	const panel = `data-desktop-part="/admin/backup/status"`

	body := c.get("/admin").Body
	expectContains(t, body, panel, `src="/static/js/desktop_care.js?v=`)
	if indexOf(t, body, panel) > indexOf(t, body, `id="analytics"`) {
		t.Error("backup setup should appear above analytics")
	}
	expectContains(t, c.get(backupStatusPath).Body, "バックアップ先がまだ決まっていません")

	folder := filepath.Join(t.TempDir(), "OneDrive", backup.FolderName)
	expectRedirect(t, c.postForm(autoBackupPath, url.Values{"folder": {folder}}), backupPagePath+"?flash=backup_auto_saved")
	expectNotContains(t, c.get("/admin").Body, `id="backup-status-panel"`, `id="dashboard-status"`)

	raw, err := json.Marshal(autoBackupStatus{At: time.Now().UTC(), OK: false, Message: "保存先に書き込めませんでした"})
	if err != nil {
		t.Fatal(err)
	}
	if err := upsertSetting(env.db, autoBackupLastSetting, string(raw)); err != nil {
		t.Fatal(err)
	}
	expectContains(t, c.get("/admin").Body, panel)
	expectContains(t, c.get(backupStatusPath).Body, `data-backup-result="failed"`, "保存先に書き込めませんでした")
}

func TestDashboardDesktopUpdateAppearsOnlyWhenAvailable(t *testing.T) {
	withRunningVersion(t, "v1.0.0")
	env, _ := newDesktopEnv(t)
	c := env.completeSetup()
	expectContains(t, c.get("/admin").Body, `id="update-banner" class="mb-6 empty:hidden" data-desktop-part="/admin/update/banner"`)
	if body := c.get(updateBannerPath).Body; body != "" {
		t.Fatalf("banner without a newer release = %q, want empty", body)
	}
	if err := upsertSetting(env.db, updateLatestSetting, "v1.1.0"); err != nil {
		t.Fatal(err)
	}
	expectContains(t, c.get(updateBannerPath).Body, "v1.1.0")
	expectStatus(t, c.postAPI(updateDismissPath, "", nil), http.StatusNoContent)
	if body := c.get(updateBannerPath).Body; body != "" {
		t.Fatalf("dismissed banner = %q, want empty", body)
	}
}
