package server

import (
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
)

// mediaTagged のタグの一致は mediaTagMatchSQL と、いつも同じ結果になる。
func TestMediaTaggedMatchesTheQuery(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	tags := []string{"学校", "学校, 行事", "行事, 学校, 2025年", "中学校", "Art", "cart", "art, 100%", "a_b, 学校", "axb", "", "行事"}
	for _, tag := range []string{"学校", "行事", "art", "ART", "cart", "100%", "%", "a_b", "行事,学校", "学校,行事", "2025年", "無い", ""} {
		for _, own := range tags {
			var want bool
			if err := env.db.Get(&want, `SELECT `+mediaTagMatchSQL+` FROM (SELECT ? AS ai_tags)`, mediaTagMatchArg(tag), own); err != nil {
				t.Fatal(err)
			}
			if got := mediaTagged(own, tag); got != want {
				t.Errorf("mediaTagged(%q, %q) = %t, SQL %t", own, tag, got, want)
			}
		}
	}
}

// 管理画面を開くたびに調べる「まだ反映していない変更」が、すべての記事の本文をたどらない（索引だけで足りる）ことを確かめる。
func TestPendingChecksDoNotReadEveryArticle(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	now := time.Now()
	for _, tc := range []struct {
		query, want string
		args        []any
	}{
		{readerArticlesQuery + env.server.enExcludedCondition() + ` ORDER BY a.published_at, a.id`, "COVERING INDEX idx_articles_reader", []any{true, article.StatusPublished, now}},
		{galleryBodiesQuery, "INDEX idx_articles_gallery", []any{article.StatusPublished, now}},
		{sentGalleryBodiesQuery, "INDEX idx_articles_gallery", []any{article.StatusPublished}},
	} {
		var plan []struct {
			ID, Parent, NotUsed int
			Detail              string
		}
		if err := env.db.Select(&plan, "EXPLAIN QUERY PLAN "+tc.query, tc.args...); err != nil {
			t.Fatal(err)
		}
		if len(plan) == 0 || !strings.Contains(plan[0].Detail, tc.want) {
			t.Errorf("plan = %+v, want %s first", plan, tc.want)
		}
	}
}
