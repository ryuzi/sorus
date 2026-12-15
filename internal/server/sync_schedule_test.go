package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
)

// 公開サーバー連携での予約公開の試験。公開サーバー側は同期 API の
// schedule_article・unschedule_article と fetch_pending の予約中の記事、ローカル CMS 側は
// 予約の選択肢・予約中の記事の表示・取り消しと、公開サーバーが予約を断ったときの振る舞いを確かめる。

func scheduleRequest(id string, at time.Time) SyncRequest {
	return SyncRequest{Action: SyncActionScheduleArticle, ArticleID: id, PublishAt: &at}
}

func unscheduleRequest(id string) SyncRequest {
	return SyncRequest{Action: SyncActionUnscheduleArticle, ArticleID: id}
}

// syncSearchCount は公開サーバーのサイト内検索で q の件数を返す。
func syncSearchCount(t *testing.T, env *syncEnv, q string) string {
	t.Helper()
	rec := env.get("/search?q=" + url.QueryEscape(q))
	expectSyncStatus(t, rec, http.StatusOK)
	m := regexp.MustCompile(`の検索結果: (\d+)件`).FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatalf("result count not found: %.1000s", rec.Body.String())
	}
	return m[1]
}

// 予約した記事は、公開専用モードの公開サーバーで、公開日時まで読者向けのどこ（記事・トップ・一覧・RSS・サイトマップ・
// 検索）にも出ず、公開日時を過ぎると記事を保存し直さなくても出る。公開サーバーで時刻のために動く処理は無い。
func TestSyncAPIScheduleArticleIsShownFromPublishTime(t *testing.T) {
	t.Parallel()
	env := newSyncEnvWith(t, Config{PublicOnly: true, SyncAPIPath: newSecretSyncAPIPath(t), BaseURL: testBaseURL + "/"}, nil)
	// 予約の受け付け・読者向けのページ・検索は、どれもサーバーの時計で絞る。時計を公開日時の前後に動かして確かめる。
	publishAt := time.Now().UTC().Add(4 * time.Second).Truncate(time.Second)
	env.setClock(publishAt.Add(-time.Hour))

	submitted := decodeSync[SyncSubmitResponse](t, env.call(env.token("tanaka", auth.RoleWriter), submitRequest(SyncArticle{
		Title: "文化祭の模擬店レポート", Slug: "festival-report", ContentMarkdown: "模擬店の焼きそばが昼までに完売した。",
	})))
	id := submitted.Article.ID

	rec := env.call(env.token("desk", auth.RoleEditor), env.latest(scheduleRequest(id, publishAt)))
	expectSyncStatus(t, rec, http.StatusOK)
	res := decodeSync[SyncPublishResponse](t, rec)
	if res.Action != SyncActionScheduleArticle || res.Article.ID != id || res.Article.Status != article.StatusPublished ||
		res.Article.PublishedAt == nil || !res.Article.PublishedAt.Equal(publishAt) {
		t.Errorf("response = %+v", res)
	}
	stored := env.mustGetArticle(id)
	if stored.Status != article.StatusPublished || stored.PublishedAt == nil || !stored.PublishedAt.Equal(publishAt) || stored.LockedBy != nil {
		t.Fatalf("scheduled article = status %s published_at %v locked_by %v", stored.Status, stored.PublishedAt, stored.LockedBy)
	}
	env.expectNoStoredScheduled("schedule_article")

	// 索引は予約のときに作ったまま、公開日時を迎えても作り直さない（検索は時計で絞る）。
	shown := func() map[string]bool {
		t.Helper()
		got := map[string]bool{}
		got["article page"] = env.get("/articles/festival-report").Code == http.StatusOK
		got["top"] = strings.Contains(env.get("/").Body.String(), "文化祭の模擬店レポート")
		got["list"] = strings.Contains(env.get(articlesListPath).Body.String(), "文化祭の模擬店レポート")
		got["rss"] = strings.Contains(env.get("/feed.xml").Body.String(), "文化祭の模擬店レポート")
		got["sitemap"] = strings.Contains(env.get("/sitemap.xml").Body.String(), testBaseURL+"/articles/festival-report")
		got["search"] = syncSearchCount(t, env, "焼きそば") == "1"
		return got
	}

	for _, at := range []time.Time{publishAt.Add(-time.Hour), publishAt.Add(-time.Second)} {
		env.setClock(at)
		for name, ok := range shown() {
			if ok {
				t.Errorf("at %v (before publish time): shown in %s", at, name)
			}
		}
	}

	env.setClock(publishAt.Add(time.Second))
	got := shown()
	for name, ok := range got {
		if !ok {
			t.Errorf("after publish time: not shown in %s", name)
		}
	}
	if len(got) != 6 {
		t.Errorf("checked %d readers: %v", len(got), got)
	}
	// 公開日時を迎えても記事は保存し直さない（状態・更新日時はそのまま）。
	if a := env.mustGetArticle(id); a.Status != article.StatusPublished || !a.UpdatedAt.Equal(stored.UpdatedAt) {
		t.Errorf("article changed at publish time: status=%s updated_at=%v, want %v", a.Status, a.UpdatedAt, stored.UpdatedAt)
	}
}

// 予約できるのは公開と同じ立場（editor・admin）で、校閲待ちの記事だけ。読者に見えている記事や一度公開した記事は
// 見えなくなる事故を防ぐため 422、今から1分以上先でない日時も 422 で断り、断ったときは記事を変えない。
func TestSyncAPIScheduleArticlePreconditions(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	now := time.Date(2026, 11, 1, 1, 0, 0, 0, time.UTC)
	env.setClock(now)
	editor := env.token("desk", auth.RoleEditor)
	future := now.Add(48 * time.Hour)

	expectRefused := func(t *testing.T, rec *httptest.ResponseRecorder, status int, msg, id string) {
		t.Helper()
		before := env.mustGetArticle(id)
		expectSyncStatus(t, rec, status)
		if msg != "" && !strings.Contains(syncErrorMessage(t, rec), msg) {
			t.Errorf("message = %q, want it to contain %q", syncErrorMessage(t, rec), msg)
		}
		after := env.mustGetArticle(id)
		if after.Status != before.Status || !sameTimePtr(after.PublishedAt, before.PublishedAt) || after.LockedBy != nil {
			t.Errorf("refused request changed the article: %s %v -> %s %v (locked_by %v)",
				before.Status, before.PublishedAt, after.Status, after.PublishedAt, after.LockedBy)
		}
	}

	t.Run("writer is forbidden", func(t *testing.T) {
		id := env.seedReview("ライターの予約", "writer-schedule")
		expectRefused(t, env.call(env.token("tanaka", auth.RoleWriter), scheduleRequest(id, future)), http.StatusForbidden, "", id)
		expectRefused(t, env.call(env.token("tanaka", auth.RoleWriter), unscheduleRequest(id)), http.StatusForbidden, "", id)
	})
	t.Run("visible article is refused", func(t *testing.T) {
		id := seedArticle(t, env.db, article.Article{Title: "公開中の記事", Slug: "visible", Status: article.StatusPublished,
			PublishedAt: ptrTime(now.Add(-time.Hour))})
		expectRefused(t, env.call(editor, scheduleRequest(id, future)), http.StatusUnprocessableEntity, "公開中", id)
	})
	t.Run("once published article in review is refused", func(t *testing.T) {
		id := seedArticle(t, env.db, article.Article{Title: "一度公開した記事", Slug: "once-published", Status: article.StatusReview,
			PublishedAt: ptrTime(now.Add(-24 * time.Hour))})
		expectRefused(t, env.call(editor, scheduleRequest(id, future)), http.StatusUnprocessableEntity, "一度公開した記事", id)
	})
	t.Run("time not in the future is refused", func(t *testing.T) {
		id := env.seedReview("日時を確かめる記事", "check-time")
		for _, at := range []time.Time{now.Add(-time.Hour), now, now.Add(59 * time.Second)} {
			expectRefused(t, env.call(editor, scheduleRequest(id, at)), http.StatusUnprocessableEntity, "1分以上先", id)
		}
		expectRefused(t, env.call(editor, SyncRequest{Action: SyncActionScheduleArticle, ArticleID: id}), http.StatusBadRequest, "publish_at", id)
		// ちょうど1分後は受け付ける。
		expectSyncStatus(t, env.call(editor, env.latest(scheduleRequest(id, now.Add(MinScheduleLead)))), http.StatusOK)
	})
	t.Run("not in review is a conflict", func(t *testing.T) {
		draft := seedArticle(t, env.db, article.Article{Title: "下書きの記事", Slug: "draft", Status: article.StatusDraft})
		expectRefused(t, env.call(editor, scheduleRequest(draft, future)), http.StatusConflict, "下書き", draft)
		scheduled := seedArticle(t, env.db, article.Article{Title: "予約済みの記事", Slug: "already-scheduled", Status: article.StatusPublished,
			PublishedAt: ptrTime(now.Add(time.Hour))})
		expectRefused(t, env.call(editor, scheduleRequest(scheduled, future)), http.StatusConflict, "予約投稿", scheduled)
	})
	t.Run("locked by another user", func(t *testing.T) {
		id := env.seedReview("編集中の記事", "locked-schedule")
		if _, err := env.server.locker.Acquire(context.Background(), id, studentB.ID); err != nil {
			t.Fatal(err)
		}
		rec := env.call(editor, scheduleRequest(id, future))
		expectSyncStatus(t, rec, http.StatusConflict)
		if a := env.mustGetArticle(id); a.Status != article.StatusReview || a.PublishedAt != nil {
			t.Errorf("locked article = %s %v", a.Status, a.PublishedAt)
		}
	})
	t.Run("bad requests", func(t *testing.T) {
		expectSyncStatus(t, env.call(editor, scheduleRequest("", future)), http.StatusBadRequest)
		expectSyncStatus(t, env.call(editor, scheduleRequest("bad id", future)), http.StatusBadRequest)
		expectSyncStatus(t, env.call(editor, scheduleRequest("missing-article", future)), http.StatusNotFound)
		expectSyncStatus(t, env.call(editor, unscheduleRequest("")), http.StatusBadRequest)
		expectSyncStatus(t, env.call(editor, unscheduleRequest("missing-article")), http.StatusNotFound)
	})
	t.Run("admin can schedule", func(t *testing.T) {
		id := env.seedReview("管理者の予約", "admin-schedule")
		expectSyncStatus(t, env.call(env.token("chief-admin", auth.RoleAdmin), env.latest(scheduleRequest(id, future))), http.StatusOK)
		if a := env.mustGetArticle(id); !article.IsScheduled(a, now) {
			t.Errorf("article is not scheduled: %s %v", a.Status, a.PublishedAt)
		}
	})
}

func ptrTime(t time.Time) *time.Time { return &t }

func sameTimePtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// unschedule_article は予約中の記事だけを校閲待ちに戻し、公開日時を消す。戻した記事は fetch_pending の校閲待ちに戻り、
// もう一度予約できる。公開日時を過ぎて読者に見えた記事や、予約中でない記事は 409 で断る。
func TestSyncAPIUnscheduleArticle(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	now := time.Date(2026, 11, 1, 1, 0, 0, 0, time.UTC)
	env.setClock(now)
	editor := env.token("desk", auth.RoleEditor)
	id := env.seedReview("取り消す記事", "to-unschedule")
	at := now.Add(2 * time.Hour)
	expectSyncStatus(t, env.call(editor, env.latest(scheduleRequest(id, at))), http.StatusOK)

	rec := env.call(env.token("chief-admin", auth.RoleAdmin), env.latest(unscheduleRequest(id)))
	expectSyncStatus(t, rec, http.StatusOK)
	res := decodeSync[SyncPublishResponse](t, rec)
	if res.Action != SyncActionUnscheduleArticle || res.Article.Status != article.StatusReview || res.Article.PublishedAt != nil {
		t.Errorf("response = %+v", res)
	}
	if a := env.mustGetArticle(id); a.Status != article.StatusReview || a.PublishedAt != nil || a.LockedBy != nil {
		t.Errorf("unscheduled article = %s %v locked_by %v", a.Status, a.PublishedAt, a.LockedBy)
	}
	pending := decodeSync[SyncPendingResponse](t, env.call(editor, SyncRequest{Action: SyncActionFetchPending}))
	if len(pending.Articles) != 1 || pending.Articles[0].ID != id || len(pending.Scheduled) != 0 {
		t.Errorf("fetch_pending after unschedule = %+v", pending)
	}

	t.Run("not scheduled", func(t *testing.T) {
		rec := env.call(editor, env.latest(unscheduleRequest(id)))
		expectSyncStatus(t, rec, http.StatusConflict)
		if !strings.Contains(syncErrorMessage(t, rec), "校閲待ち") {
			t.Errorf("message = %s", rec.Body.String())
		}
	})
	t.Run("visible article stays visible", func(t *testing.T) {
		visible := seedArticle(t, env.db, article.Article{Title: "公開中の記事", Slug: "visible-stays", Status: article.StatusPublished,
			PublishedAt: ptrTime(now.Add(-time.Hour))})
		expectSyncStatus(t, env.call(editor, env.latest(unscheduleRequest(visible))), http.StatusConflict)
		if a := env.mustGetArticle(visible); !article.IsVisible(a, now) {
			t.Errorf("visible article changed: %s %v", a.Status, a.PublishedAt)
		}
	})
	t.Run("publish time passed", func(t *testing.T) {
		again := env.seedReview("時刻を過ぎた予約", "passed")
		expectSyncStatus(t, env.call(editor, env.latest(scheduleRequest(again, at))), http.StatusOK)
		env.setClock(at.Add(time.Minute))
		rec := env.call(editor, env.latest(unscheduleRequest(again)))
		expectSyncStatus(t, rec, http.StatusConflict)
		if !strings.Contains(syncErrorMessage(t, rec), "すでに公開") {
			t.Errorf("message = %s", rec.Body.String())
		}
		if a := env.mustGetArticle(again); a.Status != article.StatusPublished || a.PublishedAt == nil || !a.PublishedAt.Equal(at) {
			t.Errorf("published article changed: %s %v", a.Status, a.PublishedAt)
		}
	})
}

// fetch_pending は予約中の記事を、校閲待ち（articles）とは別の scheduled に公開日時つきで返す。予約を知らない古い
// ローカル CMS は、今までの形のまま校閲待ちだけを読み、予約中の記事を校閲待ちとして扱わない。
func TestSyncAPIFetchPendingScheduled(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	now := time.Date(2026, 11, 1, 1, 0, 0, 0, time.UTC)
	env.setClock(now)
	editor := env.token("desk", auth.RoleEditor)
	review := env.seedReview("校閲待ちの記事", "waiting")
	later := env.seedReview("あとの予約", "later")
	sooner := env.seedReview("さきの予約", "sooner")
	expectSyncStatus(t, env.call(editor, env.latest(scheduleRequest(later, now.Add(48*time.Hour)))), http.StatusOK)
	expectSyncStatus(t, env.call(editor, env.latest(scheduleRequest(sooner, now.Add(3*time.Hour)))), http.StatusOK)
	seedArticle(t, env.db, article.Article{Title: "公開中の記事", Status: article.StatusPublished, PublishedAt: ptrTime(now.Add(-time.Hour))})

	rec := env.call(editor, SyncRequest{Action: SyncActionFetchPending})
	expectSyncStatus(t, rec, http.StatusOK)
	res := decodeSync[SyncPendingResponse](t, rec)
	if len(res.Articles) != 1 || res.Articles[0].ID != review || res.Articles[0].PublishedAt != nil {
		t.Errorf("articles = %+v, want only the article in review", res.Articles)
	}
	if len(res.Scheduled) != 2 || res.Scheduled[0].ID != sooner || res.Scheduled[1].ID != later {
		t.Fatalf("scheduled = %+v, want [sooner later]", res.Scheduled)
	}
	if s := res.Scheduled[0]; s.Status != article.StatusPublished || s.PublishedAt == nil || !s.PublishedAt.Equal(now.Add(3*time.Hour)) ||
		s.Title != "さきの予約" || s.ContentMarkdown != "さきの予約の本文" {
		t.Errorf("scheduled[0] = %+v", s)
	}

	t.Run("old desktop still parses it", func(t *testing.T) {
		// 予約を知らない版のローカル CMS が読む形（この変更の前の SyncPendingResponse・SyncPendingArticle）。
		var old struct {
			Action   string `json:"action"`
			Articles []struct {
				ID              string         `json:"id"`
				Title           string         `json:"title"`
				Slug            string         `json:"slug"`
				ContentMarkdown string         `json:"content_markdown"`
				Excerpt         string         `json:"excerpt"`
				Status          article.Status `json:"status"`
				Kind            article.Kind   `json:"kind,omitempty"`
				Category        string         `json:"category"`
				CategoryName    string         `json:"category_name"`
				AuthorID        string         `json:"author_id"`
				AuthorName      string         `json:"author_name"`
				CreatedAt       time.Time      `json:"created_at"`
				UpdatedAt       time.Time      `json:"updated_at"`
			} `json:"articles"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &old); err != nil {
			t.Fatalf("old client cannot parse fetch_pending: %v", err)
		}
		if old.Action != SyncActionFetchPending || len(old.Articles) != 1 || old.Articles[0].ID != review ||
			old.Articles[0].Status != article.StatusReview || old.Articles[0].ContentMarkdown != "校閲待ちの記事の本文" {
			t.Errorf("old client reads %+v", old)
		}
		// 今までの項目は名前を変えず、すべて残している（足した項目だけが増える）。
		var raw struct {
			Articles []map[string]json.RawMessage `json:"articles"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"id", "title", "slug", "content_markdown", "excerpt", "status", "kind", "category",
			"category_name", "author_id", "author_name", "created_at", "updated_at"} {
			if _, ok := raw.Articles[0][key]; !ok {
				t.Errorf("articles[0] lost the field %q", key)
			}
		}
	})
}

// --- ローカル CMS（デスクトップ） ---

func TestScheduleTimeText(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 1, 10, 0, 0, 0, jst)
	for _, tc := range []struct {
		at   time.Time
		lang i18n.Lang
		want string
	}{
		{time.Date(2026, 11, 3, 9, 0, 0, 0, jst), i18n.JA, "11月3日 9:00"},
		{time.Date(2026, 11, 3, 0, 5, 0, 0, time.UTC), i18n.JA, "11月3日 9:05"},
		{time.Date(2027, 1, 2, 18, 30, 0, 0, jst), i18n.JA, "2027年1月2日 18:30"},
		{time.Date(2026, 11, 3, 9, 0, 0, 0, jst), i18n.EN, "Nov 3, 9:00"},
		{time.Date(2027, 1, 2, 18, 30, 0, 0, jst), i18n.EN, "Jan 2, 2027, 18:30"},
	} {
		if got := scheduleTimeText(tc.lang, jst, tc.at, now); got != tc.want {
			t.Errorf("scheduleTimeText(%s, %v) = %q, want %q", tc.lang, tc.at, got, tc.want)
		}
	}
	for _, tc := range []struct{ now, want time.Time }{
		{time.Date(2026, 11, 1, 10, 0, 0, 0, jst), time.Date(2026, 11, 1, 11, 0, 0, 0, jst)},
		{time.Date(2026, 11, 1, 10, 54, 59, 0, jst), time.Date(2026, 11, 1, 11, 0, 0, 0, jst)},
		{time.Date(2026, 11, 1, 10, 56, 0, 0, jst), time.Date(2026, 11, 1, 12, 0, 0, 0, jst)},
		{time.Date(2026, 11, 1, 23, 58, 0, 0, jst), time.Date(2026, 11, 2, 1, 0, 0, 0, jst)},
	} {
		if got := defaultScheduleAt(tc.now, jst); !got.Equal(tc.want) {
			t.Errorf("defaultScheduleAt(%v) = %v, want %v", tc.now, got.In(jst), tc.want)
		}
	}
	// サイトのタイムゾーンが UTC との差が時間単位でない（インドは +5:30）ときも、そのタイムゾーンの日時と正時で出す。
	ist := time.FixedZone("IST", 5*60*60+30*60)
	if got := scheduleTimeText(i18n.JA, ist, time.Date(2026, 11, 3, 3, 30, 0, 0, time.UTC), now); got != "11月3日 9:00" {
		t.Errorf("scheduleTimeText in IST = %q, want 11月3日 9:00", got)
	}
	if got, want := defaultScheduleAt(time.Date(2026, 11, 1, 10, 0, 0, 0, ist), ist), time.Date(2026, 11, 1, 11, 0, 0, 0, ist); !got.Equal(want) {
		t.Errorf("defaultScheduleAt in IST = %v, want %v", got.In(ist), want)
	}
}

// 公開サーバーの予約は、記事の予約と同じくサイトのタイムゾーン（Config.Location）で選び、表示する。日本時間に固定すると、
// 日本以外のタイムゾーンのサイトでは、入力欄の見出し・初期値と、実際に予約される日時が食い違う。
func TestRemoteScheduleFollowsSiteTimeZone(t *testing.T) {
	t.Parallel()
	est := time.FixedZone("EST", -5*60*60)
	env := &remoteEnv{local: newTestEnvWith(t, Config{Location: est}, nil), remote: newSyncEnv(t)}
	now := time.Date(2026, 11, 1, 10, 0, 0, 0, est)
	env.local.setClock(now)
	env.remote.setClock(now)
	env.configure("sato", auth.RoleEditor)
	submitted := decodeSync[SyncSubmitResponse](t, env.remote.call(env.remote.token("tanaka", auth.RoleWriter), submitRequest(SyncArticle{
		Title: "冬の演奏会", Slug: "winter-concert-est", ContentMarkdown: "演奏会の案内。",
	})))
	id := submitted.Article.ID
	editor := env.local.loggedIn(chief)

	var list remotePendingList
	expectStatus(t, editor.getJSON("/admin/remote/pending", &list), http.StatusOK)
	if want := (remoteScheduleView{Available: true, Default: "2026-11-01T11:00", Min: "2026-11-01T10:01"}); list.Schedule != want {
		t.Errorf("schedule = %+v, want %+v (in the site time zone)", list.Schedule, want)
	}
	inbox := editor.get("/admin/manuscripts").Body
	expectContains(t, inbox, "公開する日時（EST）", `value="2026-11-01T11:00"`)
	expectNotContains(t, inbox, "日本時間")
	en := env.local.loggedIn(chief)
	en.useEnglish()
	expectContains(t, en.get("/admin/manuscripts").Body, "Publish date and time (EST)")

	var scheduled struct {
		PublishAt time.Time `json:"publish_at"`
		Label     string    `json:"label"`
	}
	expectStatus(t, editor.postJSON("/admin/remote/pending/"+id+"/schedule", url.Values{
		"publish_at":      {"2026-11-03T09:00"},
		"base_updated_at": {env.remote.mustGetArticle(id).UpdatedAt.Format(time.RFC3339Nano)},
	}, &scheduled), http.StatusOK)
	wantAt := time.Date(2026, 11, 3, 14, 0, 0, 0, time.UTC) // EST の 11月3日 9:00
	if !scheduled.PublishAt.Equal(wantAt) || scheduled.Label != "予約: 11月3日 9:00" {
		t.Errorf("schedule = %+v, want publish_at %v labelled in EST", scheduled, wantAt)
	}
	if a := env.remote.mustGetArticle(id); a.PublishedAt == nil || !a.PublishedAt.Equal(wantAt) {
		t.Fatalf("remote published_at = %v, want %v", a.PublishedAt, wantAt)
	}

}

// remotePendingList は /admin/remote/pending の応答。
type remotePendingList struct {
	Count     int                   `json:"count"`
	Articles  []remotePendingItem   `json:"articles"`
	Scheduled []remoteScheduledItem `json:"scheduled"`
	Schedule  remoteScheduleView    `json:"schedule"`
}

// 予約に対応した公開サーバーでは、「届いた原稿」と「公開サーバー」の一覧に「日時を決めて予約」を出し、サイトのタイムゾーン
// （既定は日本時間）で選んだ日時を UTC にして予約する。予約中の記事は「予約: 11月3日 9:00」と「予約を取り消す」つきで並び、取り消すと校閲待ちに戻る。
// 予約と取り消しは CSRF トークンの無い要求を断る。
func TestRemoteScheduleFromDesktop(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	now := time.Date(2026, 11, 1, 10, 0, 0, 0, jst)
	env.local.setClock(now)
	env.remote.setClock(now)
	env.configure("sato", auth.RoleEditor)
	submitted := decodeSync[SyncSubmitResponse](t, env.remote.call(env.remote.token("tanaka", auth.RoleWriter), submitRequest(SyncArticle{
		Title: "合唱部の冬の演奏会", Slug: "choir-winter", ContentMarkdown: "冬の演奏会の案内。",
	})))
	id := submitted.Article.ID
	editor := env.local.loggedIn(chief)

	var list remotePendingList
	expectStatus(t, editor.getJSON("/admin/remote/pending", &list), http.StatusOK)
	if want := (remoteScheduleView{Available: true, Default: "2026-11-01T11:00", Min: "2026-11-01T10:01"}); list.Schedule != want {
		t.Errorf("schedule = %+v, want %+v", list.Schedule, want)
	}
	if len(list.Articles) != 1 || len(list.Scheduled) != 0 {
		t.Fatalf("pending = %+v", list)
	}

	// 「届いた原稿」の公開サーバーの原稿に、「日時を決めて予約」の入力欄（次の正時が初期値）を出す。
	inbox := editor.get("/admin/manuscripts")
	expectStatus(t, inbox, http.StatusOK)
	expectContains(t, inbox.Body, "日時を決めて予約", `type="datetime-local"`, `name="publish_at"`, `value="2026-11-01T11:00"`,
		`min="2026-11-01T10:01"`, `data-remote-schedule-form="`+id+`"`, "data-server-updated-at=", "公開サーバーで公開する", "/static/js/remote_sync.js")
	if strings.Contains(inbox.Body, "公開サーバーを更新すると") {
		t.Error("inbox shows the update note for a server that supports scheduling")
	}

	path := "/admin/remote/pending/" + id + "/schedule"
	t.Run("csrf is required", func(t *testing.T) {
		expectStatus(t, editor.postRaw(path, url.Values{"publish_at": {"2026-11-03T09:00"}}), http.StatusForbidden)
		if a := env.remote.mustGetArticle(id); a.Status != article.StatusReview {
			t.Errorf("scheduled without a CSRF token: %s", a.Status)
		}
	})
	t.Run("invalid times", func(t *testing.T) {
		for _, v := range []string{"", "11月3日", "2026-11-01T10:00", "2026-10-31T09:00"} {
			res := editor.postJSON(path, url.Values{"publish_at": {v}}, nil)
			expectStatus(t, res, http.StatusUnprocessableEntity)
		}
	})
	t.Run("writer cannot schedule", func(t *testing.T) {
		expectStatus(t, env.local.loggedIn(studentA).postJSON(path, url.Values{"publish_at": {"2026-11-03T09:00"}}, nil), http.StatusForbidden)
	})

	var scheduled struct {
		Message   string         `json:"message"`
		Article   SyncArticleRef `json:"article"`
		PublishAt time.Time      `json:"publish_at"`
		Label     string         `json:"label"`
	}
	expectStatus(t, editor.postJSON(path, url.Values{
		"publish_at":      {"2026-11-03T09:00"},
		"base_updated_at": {env.remote.mustGetArticle(id).UpdatedAt.Format(time.RFC3339Nano)},
	}, &scheduled), http.StatusOK)
	wantAt := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC) // 日本時間の 11月3日 9:00
	if scheduled.Label != "予約: 11月3日 9:00" || !scheduled.PublishAt.Equal(wantAt) || !strings.Contains(scheduled.Message, "11月3日 9:00") {
		t.Errorf("schedule = %+v", scheduled)
	}
	if a := env.remote.mustGetArticle(id); a.Status != article.StatusPublished || a.PublishedAt == nil || !a.PublishedAt.Equal(wantAt) {
		t.Fatalf("remote article = %s %v, want published at %v", a.Status, a.PublishedAt, wantAt)
	}
	expectSyncStatus(t, env.remote.get("/articles/choir-winter"), http.StatusNotFound)

	list = remotePendingList{}
	expectStatus(t, editor.getJSON("/admin/remote/pending", &list), http.StatusOK)
	if list.Count != 0 || len(list.Scheduled) != 1 {
		t.Fatalf("pending after schedule = %+v", list)
	}
	if s := list.Scheduled[0]; s.ID != id || s.Label != "予約: 11月3日 9:00" || !s.PublishAt.Equal(wantAt) ||
		s.UnscheduleConfirm != "「合唱部の冬の演奏会」の予約を取り消し、校閲待ちに戻します。よろしいですか？" {
		t.Errorf("scheduled item = %+v", s)
	}

	// 「届いた原稿」には、予約中の記事が日時と「予約を取り消す」（確認つき）とともに並ぶ。
	inbox = editor.get("/admin/manuscripts")
	expectStatus(t, inbox, http.StatusOK)
	expectContains(t, inbox.Body, "公開サーバーで予約中の記事", "予約: 11月3日 9:00", "合唱部の冬の演奏会", "予約を取り消す",
		`data-remote-unschedule="`+id+`"`, `data-confirm="「合唱部の冬の演奏会」の予約を取り消し、校閲待ちに戻します。よろしいですか？"`)

	unschedule := "/admin/remote/scheduled/" + id + "/unschedule"
	t.Run("unschedule requires csrf", func(t *testing.T) {
		expectStatus(t, editor.postRaw(unschedule, nil), http.StatusForbidden)
		if a := env.remote.mustGetArticle(id); a.Status != article.StatusPublished {
			t.Errorf("unscheduled without a CSRF token: %s", a.Status)
		}
	})
	var cancelled struct {
		Message string         `json:"message"`
		Article SyncArticleRef `json:"article"`
	}
	expectStatus(t, editor.postJSON(unschedule, url.Values{
		"base_updated_at": {env.remote.mustGetArticle(id).UpdatedAt.Format(time.RFC3339Nano)},
	}, &cancelled), http.StatusOK)
	if cancelled.Article.Status != article.StatusReview || cancelled.Message != "予約を取り消し、校閲待ちに戻しました" {
		t.Errorf("unschedule = %+v", cancelled)
	}
	if a := env.remote.mustGetArticle(id); a.Status != article.StatusReview || a.PublishedAt != nil {
		t.Errorf("remote article after unschedule = %s %v", a.Status, a.PublishedAt)
	}
	list = remotePendingList{}
	expectStatus(t, editor.getJSON("/admin/remote/pending", &list), http.StatusOK)
	if list.Count != 1 || len(list.Scheduled) != 0 {
		t.Errorf("pending after unschedule = %+v", list)
	}

	t.Run("publishing a scheduled article now is a conflict", func(t *testing.T) {
		expectStatus(t, editor.postJSON(path, url.Values{
			"publish_at":      {"2026-11-03T09:00"},
			"base_updated_at": {env.remote.mustGetArticle(id).UpdatedAt.Format(time.RFC3339Nano)},
		}, nil), http.StatusOK)
		res := editor.postJSON("/admin/remote/pending/"+id+"/publish", url.Values{
			"base_updated_at": {env.remote.mustGetArticle(id).UpdatedAt.Format(time.RFC3339Nano)},
		}, nil)
		expectStatus(t, res, http.StatusBadGateway)
		if a := env.remote.mustGetArticle(id); !article.IsScheduled(a, env.remote.server.now()) {
			t.Errorf("scheduled article was published now: %s %v", a.Status, a.PublishedAt)
		}
	})
}

// 一覧の部品（ダッシュボードと「公開サーバー」の画面）は、「承認して本番公開」の横に「日時を決めて予約」の入力欄と、
// 予約中の記事の一覧を置く。ブラウザのスクリプトは予約・取り消しの API を CSRF トークン付きで呼ぶ。
func TestRemoteSchedulePartials(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	var buf bytes.Buffer
	if err := env.server.echo.Renderer.Render(&buf, "remote_pending_panel", page{Translator: i18n.Translator{Lang: "ja"}}, nil); err != nil {
		t.Fatal(err)
	}
	expectContains(t, buf.String(), "公開サーバーで公開する", "日時を決めて予約", `type="datetime-local"`, `name="publish_at"`,
		"data-remote-schedule-template", `id="remote-sync-modal-schedule"`, "data-remote-scheduled-list", "公開サーバーで予約中の記事",
		`data-unschedule-label="予約を取り消す"`)
	// 予約の説明の差し込み先（data-remote-schedule-note）は、どのスクリプトも使わないため置かない。
	expectNotContains(t, buf.String(), "data-remote-schedule-note")

	buf.Reset()
	if err := env.server.echo.Renderer.Render(&buf, "remote_pending_panel", page{Translator: i18n.Translator{Lang: "en"}}, nil); err != nil {
		t.Fatal(err)
	}
	expectContains(t, buf.String(), "Schedule for this time", "Scheduled on the publish server", "Cancel schedule")

	res := env.newClient().get("/static/js/remote_sync.js")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, "/schedule'", "/admin/remote/scheduled/", "/unschedule'", "data-remote-unschedule", "data-server-updated-at", "base_updated_at", "sorus.postJSON(")
	// CSRF トークンは共通部品（sorus_common.js）の要求が付ける。
	expectContains(t, env.newClient().get("/static/js/sorus_common.js").Body, "X-CSRF-Token")
}

// refusingScheduleServer は schedule_article・unschedule_article の要求を 400 で断る公開サーバーを模す。
// 同期 API へのそのほかの要求は本物の公開サーバー（remote）に中継する。届いた action を記録する。
type refusingScheduleServer struct {
	srv     *httptest.Server
	mu      sync.Mutex
	actions []string
}

func newRefusingScheduleServer(t *testing.T, remote *syncEnv) *refusingScheduleServer {
	t.Helper()
	o := &refusingScheduleServer{}
	o.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req struct {
			Action string `json:"action"`
		}
		_ = json.Unmarshal(body, &req)
		o.mu.Lock()
		o.actions = append(o.actions, req.Action)
		o.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		switch req.Action {
		case SyncActionScheduleArticle, SyncActionUnscheduleArticle:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"message":%q}`, fmt.Sprintf("未対応の action です: %q", req.Action))
		default:
			remote.server.Handler().ServeHTTP(w, r)
		}
	}))
	onCleanup(t, o.srv.Close)
	return o
}

func (o *refusingScheduleServer) called(action string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Contains(o.actions, action)
}

// 予約に対応しているかは問い合わせず、公開の権限がある招待なら予約の選択肢を出す。公開サーバーが予約・予約の取り消しを
// 断ったときは通常のエラーとして止め、即時公開（publish_article）には切り替えない。
func TestRemoteScheduleRefusedByServer(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	now := time.Date(2026, 11, 1, 10, 0, 0, 0, jst)
	env.local.setClock(now)
	env.remote.setClock(now)
	refusing := newRefusingScheduleServer(t, env.remote)
	cfg := remoteConfig{URL: refusing.srv.URL, SyncPath: env.remote.server.cfg.SyncAPIPath, Token: env.remote.token("sato", auth.RoleEditor)}
	if err := env.local.server.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	submitted := decodeSync[SyncSubmitResponse](t, env.remote.call(env.remote.token("tanaka", auth.RoleWriter), submitRequest(SyncArticle{
		Title: "予約を断るサーバーの記事", Slug: "refusing-server", ContentMarkdown: "予約を断る公開サーバーに届いた原稿。",
	})))
	id := submitted.Article.ID
	editor := env.local.loggedIn(chief)

	var list remotePendingList
	expectStatus(t, editor.getJSON("/admin/remote/pending", &list), http.StatusOK)
	if want := (remoteScheduleView{Available: true, Default: "2026-11-01T11:00", Min: "2026-11-01T10:01"}); list.Schedule != want || list.Count != 1 {
		t.Errorf("pending = %+v, want the schedule option %+v", list, want)
	}
	refusing.mu.Lock()
	got := slices.Clone(refusing.actions)
	refusing.mu.Unlock()
	if !slices.Equal(got, []string{SyncActionFetchPending}) {
		t.Errorf("actions = %v, want only fetch_pending (no capability check)", got)
	}

	expectRefused := func(t *testing.T) {
		t.Helper()
		res := editor.postJSON("/admin/remote/pending/"+id+"/schedule", url.Values{"publish_at": {"2026-11-03T09:00"}}, nil)
		expectStatus(t, res, http.StatusBadGateway)
		if msg := jsonMessage(t, res); !strings.Contains(msg, "要求が正しくありません") || strings.Contains(msg, "更新") {
			t.Errorf("schedule against a refusing server = %s", res.Body)
		}
		if !refusing.called(SyncActionScheduleArticle) {
			t.Error("schedule_article was not sent")
		}
		if refusing.called(SyncActionPublishArticle) {
			t.Fatal("the desktop fell back to publish_article")
		}
		if a := env.remote.mustGetArticle(id); a.Status != article.StatusReview || a.PublishedAt != nil {
			t.Fatalf("remote article changed: %s %v", a.Status, a.PublishedAt)
		}
	}
	t.Run("schedule attempt", expectRefused)
	t.Run("second attempt also fails", expectRefused)
	t.Run("unschedule against a refusing server", func(t *testing.T) {
		res := editor.postJSON("/admin/remote/scheduled/"+id+"/unschedule", nil, nil)
		expectStatus(t, res, http.StatusBadGateway)
		if msg := jsonMessage(t, res); msg == "" {
			t.Errorf("unschedule against a refusing server = %s", res.Body)
		}
	})
}

// TestRemoteScheduleManuscriptsHTMLRoundTrip は、「届いた原稿」HTML に描画された
// data-server-updated-at（ナノ秒保持）をそのまま使って未取得原稿の予約・予約取り消しを往復できることを確かめる。
func TestRemoteScheduleManuscriptsHTMLRoundTrip(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	now := time.Date(2026, 11, 1, 10, 0, 0, 345678912, jst)
	env.local.setClock(now)
	env.remote.setClock(now)
	env.configure("sato", auth.RoleEditor)
	editor := env.local.loggedIn(chief)
	const title = "HTML往復予約テスト"
	failSchedule, _ := remoteArticleFailureProxy(t, env, SyncActionScheduleArticle, http.StatusPreconditionFailed, "version_mismatch")

	id := seedArticle(t, env.remote.db, article.Article{
		Title: title, Slug: "html-roundtrip-sched", ContentMarkdown: "本文",
		Status: article.StatusReview, AuthorID: studentA.ID,
	})
	initialAt := time.Date(2026, 11, 1, 0, 15, 0, 654321987, time.UTC)
	if _, err := env.remote.db.Exec(`UPDATE articles SET updated_at = ? WHERE id = ?`, initialAt, id); err != nil {
		t.Fatal(err)
	}

	inbox := editor.get("/admin/manuscripts")
	expectStatus(t, inbox, http.StatusOK)
	schedBase := extractHTMLTagAttr(t, inbox.Body, `data-remote-schedule-form="`+id+`"`, "data-server-updated-at")
	if !strings.Contains(schedBase, ".654321987Z") {
		t.Fatalf("schedule form data-server-updated-at = %q, want RFC3339Nano", schedBase)
	}

	future := now.In(jst).Add(48 * time.Hour).Format("2006-01-02T15:04")
	schedulePath := "/admin/remote/pending/" + id + "/schedule"
	scheduleForm := url.Values{
		"publish_at":      {future},
		"base_updated_at": {schedBase},
		"title":           {extractHTMLTagAttr(t, inbox.Body, `data-remote-schedule-form="`+id+`"`, "data-remote-article-title")},
	}
	failSchedule.Store(true)
	expectStatus(t, editor.postJSON(schedulePath, scheduleForm, nil), http.StatusBadGateway)
	if got := env.local.server.remoteDirtyArticles()[id].Title; got != title {
		t.Errorf("pending schedule title = %q, want %q", got, title)
	}
	failSchedule.Store(false)
	expectStatus(t, editor.postJSON(schedulePath, scheduleForm, nil), http.StatusOK)

	inbox = editor.get("/admin/manuscripts")
	expectStatus(t, inbox, http.StatusOK)
	unschedBase := extractHTMLTagAttr(t, inbox.Body, `data-remote-unschedule="`+id+`"`, "data-server-updated-at")
	if !strings.Contains(unschedBase, ".345678912Z") {
		t.Fatalf("unschedule button data-server-updated-at = %q, want RFC3339Nano", unschedBase)
	}

	failUnschedule, _ := remoteArticleFailureProxy(t, env, SyncActionUnscheduleArticle, http.StatusPreconditionFailed, "version_mismatch")
	unschedulePath := "/admin/remote/scheduled/" + id + "/unschedule"
	unscheduleForm := url.Values{
		"base_updated_at": {unschedBase},
		"title":           {extractHTMLTagAttr(t, inbox.Body, `data-remote-unschedule="`+id+`"`, "data-remote-article-title")},
	}
	failUnschedule.Store(true)
	expectStatus(t, editor.postJSON(unschedulePath, unscheduleForm, nil), http.StatusBadGateway)
	if got := env.local.server.remoteDirtyArticles()[id].Title; got != title {
		t.Errorf("pending unschedule title = %q, want %q", got, title)
	}
	failUnschedule.Store(false)
	expectStatus(t, editor.postJSON(unschedulePath, unscheduleForm, nil), http.StatusOK)
	if a := env.remote.mustGetArticle(id); a.Status != article.StatusReview || a.PublishedAt != nil {
		t.Fatalf("after unschedule = status:%s pub:%v", a.Status, a.PublishedAt)
	}
}
