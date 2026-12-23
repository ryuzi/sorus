package server

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/markdown"
)

// mediaByTag のタグの一致は mediaTagMatchSQL と、readerGalleries の画像の選び方は公開ページのギャラリー（resolveGalleryPage）と、いつも同じ結果に
// なる。
func TestReaderGalleriesPickTheShownPictures(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	tags := []string{"学校", "学校, 行事", "行事, 学校, 2025年", "中学校", "Art", "cart", "art, 100%", "a_b, 学校", "axb", "", "行事"}
	for i := range 44 {
		mime := "image/webp"
		if i%9 == 8 {
			mime = "video/mp4"
		}
		if _, err := env.db.Exec(`INSERT INTO media (id, filename, mime_type, path_original, alt, caption, ai_tags, width, taken_at, created_at)
			VALUES (?, 'a.webp', ?, ?, ?, '説明', ?, ?, ?, '2024-01-01 00:00:00')`, "m"+strconv.Itoa(i), mime, "uploads/"+strconv.Itoa(i)+".webp", "写真"+strconv.Itoa(i),
			tags[i%len(tags)], 400+i%3*400, []any{nil, "2024-01-01 00:00:00", "2025-05-0" + strconv.Itoa(1+i%9) + " 00:00:00"}[i%3]); err != nil {
			t.Fatal(err)
		}
	}
	asked := []string{"学校", "行事", "art", "ART", "cart", "100%", "%", "a_b", "行事,学校", "学校,行事", "2025年", "無い", ""}
	for _, tag := range asked {
		for _, own := range tags {
			var want bool
			if err := env.db.Get(&want, `SELECT `+mediaTagMatchSQL+` FROM (SELECT ? AS ai_tags)`, mediaTagMatchArg(tag), own); err != nil {
				t.Fatal(err)
			}
			if got := len(indexMediaTags([]*mediaRecord{{AITags: own}}).with(tag)) == 1; got != want {
				t.Errorf("tag %q on %q = %t, SQL %t", tag, own, got, want)
			}
			if got := mediaTagged(own, tag); got != want {
				t.Errorf("mediaTagged(%q, %q) = %t, SQL %t", own, tag, got, want)
			}
		}
	}

	var body string
	var queries []markdown.GalleryQuery
	for _, tag := range asked[:len(asked)-1] {
		for _, attrs := range []string{"", ` limit="3"`, ` limit="3" sort="oldest"`, ` min_width="800"`, ` limit="2" min_width="1200" sort="oldest"`} {
			body += ":::gallery tag=\"" + tag + "\"" + attrs + "\n:::\n\n"
		}
	}
	for _, g := range markdown.TagGalleries(body) {
		queries = append(queries, g.GalleryQuery)
	}
	seedArticle(t, env.db, article.Article{Title: "写真", Slug: "pictures", ContentMarkdown: body, Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	galleries, err := env.server.readerGalleries(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	shown := 0
	for _, q := range queries {
		i := slices.IndexFunc(galleries, func(g readerGallery) bool { return g.GalleryQuery == q })
		if i < 0 {
			t.Fatalf("no gallery for %+v", q)
		}
		images, err := env.server.resolveGallery(q)
		if err != nil {
			t.Fatal(err)
		}
		var got, want []string
		for _, p := range galleries[i].Pictures {
			got = append(got, p[1])
		}
		for _, img := range images {
			want = append(want, img.Alt)
		}
		if shown += len(want); !slices.Equal(got, want) {
			t.Errorf("%+v: pictures = %q, the page shows %q", q, got, want)
		}
	}
	if shown == 0 {
		t.Error("no pictures were compared")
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
