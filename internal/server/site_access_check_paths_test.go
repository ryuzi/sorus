package server

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"sorus/internal/article"
)

// 閲覧制限の確認で外から開くパスは、開けるものだけにする。最新の公開記事は日本語の一覧と同じ条件で選び、多言語対応が
// OFF で最新が英語の記事でも、開けない /en のパスを返さない。
func TestSiteAccessCheckPathsSkipsEnglishArticle(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	seedArticle(t, env.db, article.Article{Title: "日本語の記事", Slug: "ja-older", Lang: "ja",
		Status: article.StatusPublished, PublishedAt: ago(2 * time.Hour)})
	seedArticle(t, env.db, article.Article{Title: "Newer in English", Slug: "en-newer", Lang: "en",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour)})

	paths := env.server.siteAccessCheckPaths(t.Context())
	if !slices.Contains(paths, "/articles/ja-older") {
		t.Errorf("check paths = %v, want the latest Japanese article", paths)
	}
	c := env.newClient()
	for _, path := range paths {
		expectStatus(t, c.get(path), http.StatusOK)
	}
}
