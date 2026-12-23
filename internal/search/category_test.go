package search

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
)

// openCategoryDB はカテゴリ「旅行」（英語名 Travel）を加えた DB を返す。
func openCategoryDB(t *testing.T) *sqlx.DB {
	t.Helper()
	db := openDB(t)
	db.MustExec(`INSERT INTO categories (id, name, slug, name_en) VALUES (2, '旅行', 'travel', 'Travel')`)
	return db
}

func saveArticle(t *testing.T, db *sqlx.DB, a *article.Article) *article.Article {
	t.Helper()
	if a.AuthorID == "" {
		a.AuthorID = "u1"
	}
	if a.Status == "" {
		a.Status = article.StatusPublished
	}
	if err := article.NewService(db).Save(a); err != nil {
		t.Fatalf("Save(%s): %v", a.Title, err)
	}
	return a
}

func syncedIndex(t *testing.T, db *sqlx.DB) *Index {
	t.Helper()
	x := newTestIndex(t)
	if err := x.SyncFromDB(context.Background(), db); err != nil {
		t.Fatalf("SyncFromDB: %v", err)
	}
	return x
}

// assertCategory は q で id の記事だけが当たり、結果のカテゴリ名が category であることを確かめる。
func assertCategory(t *testing.T, x *Index, q, id, category string) {
	t.Helper()
	res := mustSearch(t, x, q)
	if len(res.Hits) != 1 || res.Total != 1 || res.Hits[0].ID != id || res.Hits[0].Category != category {
		t.Errorf("Search(%q) = %d件 %+v, want only %s in category %q", q, res.Total, res.Hits, id, category)
	}
}

func TestSearchUsesCurrentCategoryNames(t *testing.T) {
	db := openCategoryDB(t)
	a := saveArticle(t, db, &article.Article{Title: "秋の散歩", ContentMarkdown: "紅葉を見た", CategoryID: 2})
	x := syncedIndex(t, db)
	assertCategory(t, x, "旅行", a.ID, "旅行")
	assertCategory(t, x, "travel", a.ID, "旅行") // 英語名（大文字・小文字は区別しない）
	assertCategory(t, x, "ｔｒａｖｅｌ 紅葉", a.ID, "旅行")

	// 名前を変えた直後から、索引を更新せずに新しい名前で当たる。
	db.MustExec(`UPDATE categories SET name = 'おでかけ', name_en = 'Outing' WHERE id = 2`)
	assertCategory(t, x, "おでかけ", a.ID, "おでかけ")
	assertCategory(t, x, "outing 散歩", a.ID, "おでかけ")
	assertIDs(t, x, "旅行")
	assertIDs(t, x, "travel")
}

// カテゴリを削除すると記事は未分類へ移る（handleCategoryDelete。索引は更新しない）。
func TestSearchAfterCategoryIsDeleted(t *testing.T) {
	db := openCategoryDB(t)
	a := saveArticle(t, db, &article.Article{Title: "秋の散歩", ContentMarkdown: "紅葉を見た", CategoryID: 2})
	x := syncedIndex(t, db)

	db.MustExec(`UPDATE articles SET category_id = 1 WHERE category_id = 2`)
	db.MustExec(`DELETE FROM categories WHERE id = 2`)
	assertIDs(t, x, "旅行")
	assertCategory(t, x, "学園祭", a.ID, "学園祭")
	assertCategory(t, x, "紅葉", a.ID, "学園祭")
}

// カテゴリ名で当たるのは、読者に見えている記事だけ。固定ページはカテゴリ名では当たらない。
func TestSearchCategoryNameMatchesOnlyVisiblePosts(t *testing.T) {
	db := openCategoryDB(t)
	future := time.Now().Add(time.Hour)
	saveArticle(t, db, &article.Article{Title: "下書き", CategoryID: 2, Status: article.StatusDraft})
	saveArticle(t, db, &article.Article{Title: "予約", CategoryID: 2, PublishedAt: &future})
	saveArticle(t, db, &article.Article{Title: "案内", CategoryID: 2, Kind: article.KindPage})
	gone := saveArticle(t, db, &article.Article{Title: "ゴミ箱", CategoryID: 2})
	if err := article.NewService(db).SoftDelete(gone.ID); err != nil {
		t.Fatalf("SoftDelete: %v", err)
	}
	visible := saveArticle(t, db, &article.Article{Title: "公開", CategoryID: 2})
	x := syncedIndex(t, db)
	assertCategory(t, x, "旅行", visible.ID, "旅行")

	// 索引にまだ無い記事は、カテゴリ名が当たっても出ない。
	saveArticle(t, db, &article.Article{Title: "未反映", CategoryID: 2})
	assertCategory(t, x, "旅行", visible.ID, "旅行")
	db.MustExec(`DELETE FROM articles WHERE title = '未反映'`)

	// 索引に残ったままの取り下げた記事（反映に失敗した場合）も、カテゴリ名では当たらない。
	db.MustExec(`UPDATE articles SET status = 'draft' WHERE id = ?`, visible.ID)
	assertIDs(t, x, "旅行")
}

// カテゴリ名の一致は本文と同じく語単位で、タイトルの一致より下に並ぶ。
func TestSearchCategoryNameMatchingAndRanking(t *testing.T) {
	db := openCategoryDB(t)
	db.MustExec(`UPDATE categories SET name = '国内の旅行記' WHERE id = 2`)
	inCategory := saveArticle(t, db, &article.Article{Title: "秋の散歩", ContentMarkdown: "紅葉", CategoryID: 2})
	inTitle := saveArticle(t, db, &article.Article{Title: "旅行の準備", ContentMarkdown: "荷造り", CategoryID: 1})
	x := syncedIndex(t, db)

	if got := hitIDs(mustSearch(t, x, "旅行")); len(got) != 2 || got[0] != inTitle.ID || got[1] != inCategory.ID {
		t.Errorf("Search(旅行) = %v, want title match (%s) before category match (%s)", got, inTitle.ID, inCategory.ID)
	}
	// 同じ語に当たるカテゴリが複数あれば、名前が短いほど上に並ぶ。
	db.MustExec(`INSERT INTO categories (id, name, slug) VALUES (3, '紀行', 'long'), (4, '東北地方の紀行と写真の記録', 'longer')`)
	short := saveArticle(t, db, &article.Article{Title: "一", ContentMarkdown: "本文", CategoryID: 3})
	long := saveArticle(t, db, &article.Article{Title: "二", ContentMarkdown: "本文", CategoryID: 4})
	if err := x.SyncFromDB(context.Background(), db); err != nil {
		t.Fatalf("SyncFromDB: %v", err)
	}
	if got := hitIDs(mustSearch(t, x, "紀行")); len(got) != 2 || got[0] != short.ID || got[1] != long.ID {
		t.Errorf("Search(紀行) = %v, want the shorter category name (%s) before %s", got, short.ID, long.ID)
	}

	assertIDs(t, x, "旅", inTitle.ID, inCategory.ID) // 1文字
	assertIDs(t, x, "国内の旅行記 紅葉", inCategory.ID)     // 名前全体と本文の AND
	assertIDs(t, x, "国内旅行")                         // 名前に並んでいない文字の組は当たらない
	assertIDs(t, x, "！")                            // 語にならない検索語
}

// カテゴリ名だけで当たる記事が1ページに収まらなくても、件数・ページ数は全体の数で、続きは2ページ目に出る。
func TestSearchCategoryNameAcrossPages(t *testing.T) {
	db := openCategoryDB(t)
	saveArticle(t, db, &article.Article{Title: "別のカテゴリの記事", ContentMarkdown: "本文", CategoryID: 1})
	base := time.Now().Add(-time.Hour)
	var want []string // 同点の記事は公開日時の新しい順。
	for i := range 5 {
		at := base.Add(-time.Duration(i) * time.Minute)
		want = append(want, saveArticle(t, db, &article.Article{Title: fmt.Sprintf("散歩 %d", i), ContentMarkdown: "紅葉", CategoryID: 2, PublishedAt: &at}).ID)
	}
	x := syncedIndex(t, db)
	for page, ids := range map[int][]string{1: want[:2], 2: want[2:4], 3: want[4:], 4: nil} {
		res, err := x.Search("旅行", page, 2)
		if err != nil {
			t.Fatalf("Search page %d: %v", page, err)
		}
		if res.Total != 5 || res.TotalPages != 3 || res.Page != page || !slices.Equal(hitIDs(res), ids) {
			t.Errorf("page %d = %v (total %d, pages %d), want %v (total 5, pages 3)", page, hitIDs(res), res.Total, res.TotalPages, ids)
		}
	}
}

// 別の DB で SyncFromDB をやり直したら、カテゴリ名も新しい DB のものだけで照合する。
func TestSearchCategoryNamesFollowResyncedDB(t *testing.T) {
	old := openCategoryDB(t)
	saveArticle(t, old, &article.Article{Title: "秋の散歩", ContentMarkdown: "紅葉", CategoryID: 2})
	x := syncedIndex(t, old)

	db := openDB(t)
	db.MustExec(`INSERT INTO categories (id, name, slug) VALUES (2, '料理', 'cooking')`)
	a := saveArticle(t, db, &article.Article{Title: "冬の鍋", ContentMarkdown: "白菜", CategoryID: 2})
	if err := x.SyncFromDB(context.Background(), db); err != nil {
		t.Fatalf("SyncFromDB: %v", err)
	}
	assertIDs(t, x, "旅行")
	assertIDs(t, x, "travel")
	assertCategory(t, x, "料理", a.ID, "料理")
}
