package server

import (
	"context"
	"slices"
	"testing"

	"github.com/jmoiron/sqlx"
)

// site.json の記事一覧の article_tag は、保存した値がカテゴリの名前でもスラッグにして出す（英語の記事の
// category.name は英語のため、表示側はスラッグで照合する）。解決は公開ページと同じで、該当するカテゴリが無い値はそのまま出す。
func TestHeadlessSiteArticleTagIsSlug(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL}, func(db *sqlx.DB) {
		seedCategory(t, db, "未分類", "uncategorized", "")
		seedCategory(t, db, "研究室便り", "lab-news", "")
		// 名前が別のカテゴリのスラッグと同じなら、公開ページと同じくスラッグの一致を優先する。
		seedCategory(t, db, "lab-news", "other", "")
	})
	var sections []FrontSection
	for _, tag := range []string{"研究室便り", "lab-news", "無いカテゴリ", ""} {
		sections = append(sections, FrontSection{Type: FrontSectionArticleList, ArticleTag: tag})
	}
	if err := env.server.saveSiteStructure(context.Background(), SiteStructure{FrontSections: sections}); err != nil {
		t.Fatal(err)
	}
	var site struct {
		Front headlessFront `json:"front"`
	}
	decodeAPI(t, apiGet(t, env, "/api-data/site.json"), &site)
	var got []string
	for _, section := range site.Front.Sections {
		got = append(got, section.ArticleTag)
	}
	if want := []string{"lab-news", "lab-news", "無いカテゴリ", ""}; !slices.Equal(got, want) {
		t.Errorf("article_tag = %q, want %q", got, want)
	}
}
