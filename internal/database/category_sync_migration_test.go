package database

import (
	"testing"

	"github.com/jmoiron/sqlx"
)

// v24 は公開サーバーにあるカテゴリの記録 remote_categories を足し、記事一覧の「表示する記事」（front_sections の article_tag）に
// 名前で保存した値を、公開ページと同じ決まり（スラッグの一致を優先）で一度だけスラッグに直す。
func TestMigrateV24ConvertsArticleTagNamesToSlugs(t *testing.T) {
	db := openMigratedTo(t, "v23.db", 23)
	mustExec(t, db, `INSERT INTO categories (name, slug) VALUES ('未分類', 'uncategorized'), ('研究室便り', 'lab-news'), ('lab-news', 'other')`)
	mustExec(t, db, `INSERT INTO settings (key, value) VALUES ('front_sections', ?)`,
		`[{"type":"article_list","article_tag":"研究室便り","title":"便り"},{"type":"article_list","article_tag":"lab-news"},`+
			`{"type":"article_list","article_tag":"無いカテゴリ"},{"type":"hero","link_url":"/categories/lab-news"}]`)
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate v23 -> v%d: %v", SchemaVersion(), err)
	}
	var got []struct {
		Type  string `db:"type"`
		Tag   string `db:"tag"`
		Title string `db:"title"`
		Link  string `db:"link"`
	}
	if err := db.Select(&got, `SELECT COALESCE(json_extract(j.value, '$.type'), '') AS type, COALESCE(json_extract(j.value, '$.article_tag'), '') AS tag,
		COALESCE(json_extract(j.value, '$.title'), '') AS title, COALESCE(json_extract(j.value, '$.link_url'), '') AS link
		FROM settings s, json_each(s.value) j WHERE s.key = 'front_sections' ORDER BY j.key`); err != nil {
		t.Fatal(err)
	}
	want := [][4]string{{"article_list", "lab-news", "便り", ""}, {"article_list", "lab-news", "", ""},
		{"article_list", "無いカテゴリ", "", ""}, {"hero", "", "", "/categories/lab-news"}}
	if len(got) != len(want) {
		t.Fatalf("front_sections = %+v", got)
	}
	for i, w := range want {
		if g := [4]string{got[i].Type, got[i].Tag, got[i].Title, got[i].Link}; g != w {
			t.Errorf("section %d = %q, want %q", i, g, w)
		}
	}
	// 公開サーバーに接続していなければ、公開サーバーにあるカテゴリの記録は無い。
	var n int
	if err := db.Get(&n, `SELECT COUNT(*) FROM remote_categories`); err != nil || n != 0 {
		t.Errorf("remote_categories = %d (%v), want empty", n, err)
	}
}

// 壊れた front_sections（公開サイトは空として読む）があっても移行は止まらず、値も変えない。
func TestMigrateV24KeepsBrokenFrontSections(t *testing.T) {
	db := openMigratedTo(t, "v23-broken.db", 23)
	mustExec(t, db, `INSERT INTO settings (key, value) VALUES ('front_sections', '{broken')`)
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate v23 -> v%d: %v", SchemaVersion(), err)
	}
	var value string
	if err := db.Get(&value, `SELECT value FROM settings WHERE key = 'front_sections'`); err != nil || value != "{broken" {
		t.Errorf("front_sections = %q (%v)", value, err)
	}
}

// 公開サーバーに接続して使っているサイトでは、どの公開サーバーにも初めからある「未分類」だけを、公開サーバーにあるものとして
// 記録する（変えていなければ未反映に数えない）。ほかのカテゴリは記録が無く、未反映として届けられる。
func TestMigrateV24RecordsDefaultCategoryWhenConnected(t *testing.T) {
	db := openMigratedTo(t, "v23-connected.db", 23)
	mustExec(t, db, `INSERT INTO categories (name, slug, name_en) VALUES ('その他', 'uncategorized', ''), ('お知らせ', 'news', 'News')`)
	mustExec(t, db, `INSERT INTO settings (key, value) VALUES ('remote_server_url', 'https://pub.example.jp')`)
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate v23 -> v%d: %v", SchemaVersion(), err)
	}
	var rows []string
	if err := db.Select(&rows, `SELECT uid || '|' || slug || '|' || name || '|' || name_en FROM remote_categories`); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0] != "uncategorized|uncategorized|未分類|Uncategorized" {
		t.Errorf("remote_categories = %q, want only the default category as a new server has it", rows)
	}
}

// 前からあるカテゴリの ID はスラッグになる（PC と公開サーバーで同じ値になり、記事の指紋も変わらない）。その後に足したカテゴリの ID は、
// 同じスラッグを使い回しても一意で、未分類だけがどの DB でも同じ値になる。
func TestMigrateV24GivesCategoriesStableIDs(t *testing.T) {
	uids := func(db *sqlx.DB) map[string]string {
		t.Helper()
		var rows []struct{ Slug, UID string }
		if err := db.Select(&rows, `SELECT slug, uid FROM categories`); err != nil {
			t.Fatal(err)
		}
		m := make(map[string]string)
		for _, r := range rows {
			m[r.Slug] = r.UID
		}
		return m
	}
	db := openMigratedTo(t, "v23-uid.db", 23)
	mustExec(t, db, `INSERT INTO categories (name, slug) VALUES ('未分類', 'uncategorized'), ('お知らせ', 'news')`)
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate v23 -> v%d: %v", SchemaVersion(), err)
	}
	if got := uids(db); got["uncategorized"] != "uncategorized" || got["news"] != "news" {
		t.Errorf("ids of the existing categories = %v, want their slugs", got)
	}
	mustExec(t, db, `UPDATE categories SET slug = 'topics' WHERE slug = 'news'`)
	mustExec(t, db, `INSERT INTO categories (name, slug) VALUES ('新しい', 'news'), ('旅行', 'travel')`)
	got := uids(db)
	if got["topics"] != "news" || len(got["news"]) != 32 || len(got["travel"]) != 32 || got["news"] == got["travel"] {
		t.Errorf("ids = %v, want the renamed category to keep its id and the new ones to get unique ids", got)
	}

	fresh := openMigratedTo(t, "fresh.db", SchemaVersion())
	mustExec(t, fresh, `INSERT INTO categories (name, slug) VALUES ('お知らせ', 'news'), ('未分類', 'uncategorized')`)
	if got := uids(fresh); got["uncategorized"] != "uncategorized" || len(got["news"]) != 32 {
		t.Errorf("ids in a new database = %v", got)
	}
}

// 未分類のスラッグを変えていても、前の版と同じ行（スラッグが uncategorized のもの、無ければ id が 1 のもの）が未分類の ID になる。
// 変えたスラッグは、消したカテゴリの ID として残す。
func TestMigrateV24KeepsRenamedDefaultCategory(t *testing.T) {
	for name, tc := range map[string]struct {
		categories   string
		want, buried string
	}{
		"renamed":            {`(1, 'その他', 'misc'), (2, 'お知らせ', 'news')`, "misc=uncategorized,news=news", "misc"},
		"slug takes over":    {`(1, 'その他', 'misc'), (2, '未分類', 'uncategorized')`, "misc=misc,uncategorized=uncategorized", ""},
		"unchanged":          {`(1, '未分類', 'uncategorized'), (2, 'お知らせ', 'news')`, "news=news,uncategorized=uncategorized", ""},
		"no default to find": {`(2, 'お知らせ', 'news')`, "news=news", ""},
	} {
		t.Run(name, func(t *testing.T) {
			db := openMigratedTo(t, "v23-default.db", 23)
			mustExec(t, db, `INSERT INTO categories (id, name, slug) VALUES `+tc.categories)
			if err := Migrate(db); err != nil {
				t.Fatalf("Migrate v23 -> v%d: %v", SchemaVersion(), err)
			}
			var got, buried string
			if err := db.Get(&got, `SELECT group_concat(slug || '=' || uid, ',') FROM (SELECT slug, uid FROM categories ORDER BY slug)`); err != nil {
				t.Fatal(err)
			}
			if err := db.Get(&buried, `SELECT COALESCE(group_concat(uid, ','), '') FROM deleted_categories`); err != nil {
				t.Fatal(err)
			}
			if got != tc.want || buried != tc.buried {
				t.Errorf("ids = %q, deleted = %q, want %q and %q", got, buried, tc.want, tc.buried)
			}
		})
	}
}
