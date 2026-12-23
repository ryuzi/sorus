package server

import (
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
)

// 管理画面でカテゴリを改名・削除した直後のサイト内検索は、記事の保存し直しも再起動もせずに今のカテゴリで当たる。
func TestSiteSearchFollowsCategoryChanges(t *testing.T) {
	t.Parallel()
	var id int64
	env := newTestEnvWith(t, Config{}, func(db *sqlx.DB) {
		seedCategory(t, db, "未分類", "uncategorized", "")
		id = seedCategory(t, db, "旅行", "travel", "")
		setCategoryEnglish(t, db, "travel", "Trip", "")
		for _, a := range []article.Article{
			{Title: "秋の散歩", Slug: "aki", Lang: "ja", Status: article.StatusPublished, PublishedAt: ago(time.Hour)},
			{Title: "Autumn walk", Slug: "autumn", Lang: "en", Status: article.StatusPublished, PublishedAt: ago(time.Hour)},
			{Title: "秘密の下書き", Slug: "draft", Lang: "ja", Status: article.StatusDraft},
		} {
			a.ContentMarkdown, a.CategoryID = "紅葉 leaves", id
			seedArticle(t, db, a)
		}
		enableMultilingual(t, db)
	})
	ed, c := env.loggedIn(chief), env.newClient()
	search := func(t *testing.T, path, q string, want []string, not ...string) {
		t.Helper()
		// 見出しや検索窓にも検索語が出るので、結果の部分だけを見る。
		partial := c.rawRequest(http.MethodGet, path+"?q="+url.QueryEscape(q), map[string]string{"HX-Request": "true"})
		expectStatus(t, partial, http.StatusOK)
		expectContains(t, partial.Body, want...)
		expectNotContainsAny(t, path+" "+q, partial.Body, append(not, "秘密の下書き")...)
	}
	search(t, "/search", "旅行", []string{"秋の散歩", "旅行"})
	search(t, "/en/search", "Trip", []string{"Autumn", "Trip"}, "旅行")

	editPath := categorySettingsPath + "/" + strconv.FormatInt(id, 10)
	form := categoryValues("おでかけ", "travel", "")
	form.Set("name_en", "Outing")
	form.Set("description_en", "")
	expectRedirect(t, ed.postForm(editPath+"/edit", form), categorySettingsPath+"?flash=category_saved")
	search(t, "/search", "おでかけ", []string{"秋の散歩", "おでかけ"}, "旅行")
	search(t, "/en/search", "Outing", []string{"Autumn", "Outing"}, "Trip")
	search(t, "/search", "旅行", nil, "秋の散歩")
	search(t, "/en/search", "Trip", nil, "Autumn")

	expectRedirect(t, ed.postForm(editPath+"/delete", nil), categorySettingsPath+"?flash=category_deleted")
	search(t, "/search", "おでかけ", nil, "秋の散歩")
	search(t, "/search", "未分類", []string{"秋の散歩", "未分類"}, "おでかけ")
	search(t, "/search", "紅葉", []string{"秋の散歩", "未分類"}, "おでかけ")
}
