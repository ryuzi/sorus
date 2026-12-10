package server

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/lock"
	"sorus/internal/mcp"
)

// サーバーの時計（Config.Now・試験の setClock）は、記事・リビジョン・編集ロック・検索・回数の制限・MCP のすべてに届く。
// どこかに実時間（time.Now）が残ると、時計を進めて予約の公開やロックの失効を確かめたとき、その部分だけ判定が食い違う。
func TestServerClockReachesArticlesRevisionsLocksSearchRateLimitsAndMCP(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	s := env.server
	ctx := context.Background()
	t0 := time.Date(2031, 4, 1, 9, 0, 0, 0, time.UTC)
	var now atomic.Int64
	now.Store(t0.UnixNano())
	env.setClockFunc(func() time.Time { return time.Unix(0, now.Load()).UTC() })
	advance := func(d time.Duration) { now.Add(int64(d)) }

	// 記事の公開日時・更新日時と、リビジョンの記録日時。
	a := &article.Article{Title: "時計の記事", Slug: "clock-article", ContentMarkdown: "時計を確かめる本文", AuthorID: studentA.ID,
		CategoryID: 1, Status: article.StatusPublished}
	if err := s.articles.Save(a); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if a.PublishedAt == nil || !a.PublishedAt.Equal(t0) || !a.UpdatedAt.Equal(t0) {
		t.Fatalf("article PublishedAt = %v, UpdatedAt = %v, want the server clock %v", a.PublishedAt, a.UpdatedAt, t0)
	}
	rev, _, err := s.revisions.SaveSnapshot(ctx, a, studentA.ID, "")
	if err != nil || !rev.CreatedAt.Equal(t0) {
		t.Fatalf("revision = %+v, %v; want CreatedAt %v", rev, err, t0)
	}

	// 編集ロックの獲得日時と失効。
	info, err := s.locker.Acquire(ctx, a.ID, studentA.ID)
	if err != nil || !info.LockedAt.Equal(t0) {
		t.Fatalf("lock = %+v, %v; want LockedAt %v", info, err, t0)
	}
	if _, err := s.locker.Acquire(ctx, a.ID, studentB.ID); !errors.Is(err, lock.ErrAlreadyLocked) {
		t.Fatalf("second writer acquired a live lock: %v", err)
	}
	// 記事の一覧の「編集中」も、ロックと同じ時計で失効を決める。
	lockedBy := func() string {
		t.Helper()
		rows, err := s.listArticles(article.KindPost, article.StatusPublished, s.now(), 10, 0, "", "", "", false)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.ID == a.ID {
				return r.LockedBy
			}
		}
		t.Fatalf("article %s is not listed", a.ID)
		return ""
	}
	if got := lockedBy(); got != studentA.DisplayName {
		t.Fatalf("list LockedBy = %q, want %q", got, studentA.DisplayName)
	}
	advance(s.cfg.LockTTL + time.Second)
	if got := lockedBy(); got != "" {
		t.Fatalf("list still shows an expired lock by %q", got)
	}
	if _, err := s.locker.Acquire(ctx, a.ID, studentB.ID); err != nil {
		t.Fatalf("lock did not expire on the server clock: %v", err)
	}

	// 検索と MCP は、予約の記事を公開日時（サーバーの時計）まで出さない。
	at := time.Unix(0, now.Load()).UTC().Add(time.Hour)
	sched := &article.Article{Title: "予約の記事", Slug: "clock-scheduled", ContentMarkdown: "焼きそばの特集", AuthorID: studentA.ID,
		CategoryID: 1, Status: article.StatusPublished, PublishedAt: &at}
	if err := s.articles.Save(sched); err != nil {
		t.Fatalf("Save scheduled: %v", err)
	}
	if err := s.search.IndexArticle(sched, "", ""); err != nil {
		t.Fatalf("IndexArticle: %v", err)
	}
	tok, _, err := mcp.IssueToken(ctx, env.db, chief.ID, "clock", nil, s.now())
	if err != nil {
		t.Fatal(err)
	}
	listed := func(status string) bool {
		t.Helper()
		isErr, text := env.mcpToolJSON(tok, "cms_list_articles", map[string]any{"status": status}, nil)
		if isErr {
			t.Fatalf("cms_list_articles(%s): %s", status, text)
		}
		return strings.Contains(text, sched.ID)
	}
	hits := func() uint64 {
		t.Helper()
		res, err := s.search.Search("焼きそば", 1, 10)
		if err != nil {
			t.Fatal(err)
		}
		return res.Total
	}
	if hits() != 0 || !listed("scheduled") || listed("published") {
		t.Fatalf("before the publish time: search hits %d, MCP scheduled %v, published %v; want 0, true, false",
			hits(), listed("scheduled"), listed("published"))
	}
	now.Store(at.UnixNano())
	if hits() != 1 || listed("scheduled") || !listed("published") {
		t.Fatalf("at the publish time: search hits %d, MCP scheduled %v, published %v; want 1, false, true",
			hits(), listed("scheduled"), listed("published"))
	}

	// 編集画面からゴミ箱へ移すときの更新日時も、サーバーの時計で付ける。
	read, err := s.articles.GetByID(sched.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.softDeleteIfUnchanged(ctx, read, nil); err != nil {
		t.Fatalf("softDeleteIfUnchanged: %v", err)
	}
	var updated time.Time
	if err := env.db.Get(&updated, `SELECT updated_at FROM articles WHERE id = ?`, sched.ID); err != nil || !updated.Equal(at) {
		t.Fatalf("trashed updated_at = %v, %v; want the server clock %v", updated, err, at)
	}

	// 回数の制限の区切りも、サーバーの時計で進む。
	l := s.oauthLimits.adminLoginUser
	for range adminLoginFailPerUser {
		l.hit("clock-user")
	}
	if _, blocked := l.blocked("clock-user"); !blocked {
		t.Fatal("rate limit did not block after the limit")
	}
	advance(oauthRateWindow)
	if _, blocked := l.blocked("clock-user"); blocked {
		t.Fatal("rate limit window did not move with the server clock")
	}
}
