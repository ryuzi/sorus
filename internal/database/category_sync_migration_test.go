package database

import "testing"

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
	mustExec(t, db, `INSERT INTO categories (name, slug, name_en) VALUES ('その他', 'misc', ''), ('お知らせ', 'news', 'News')`)
	mustExec(t, db, `INSERT INTO settings (key, value) VALUES ('remote_server_url', 'https://pub.example.jp')`)
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate v23 -> v%d: %v", SchemaVersion(), err)
	}
	var rows []struct {
		Slug       string `db:"slug"`
		CategoryID int64  `db:"category_id"`
		Name       string `db:"name"`
		NameEn     string `db:"name_en"`
	}
	if err := db.Select(&rows, `SELECT slug, category_id, name, name_en FROM remote_categories`); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Slug != "uncategorized" || rows[0].CategoryID != 1 || rows[0].Name != "未分類" || rows[0].NameEn != "Uncategorized" {
		t.Errorf("remote_categories = %+v, want only the default category as a new server has it", rows)
	}
}
