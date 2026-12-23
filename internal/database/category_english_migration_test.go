package database

import "testing"

// v23 はカテゴリに英語の名前と説明を足し、それまで英語のメニューが推測して出していた名前を name_en に一度だけ入れる。
// 推測が名前と同じになるカテゴリは空のまま（同じ表示になる）。最初からある「未分類」は、名前を変えていれば触らない。
func TestMigrateV23FillsCategoryEnglishNames(t *testing.T) {
	cases := []struct{ name, slug, want string }{
		{"未分類", "uncategorized", "Uncategorized"},
		{"お知らせ", "news", "News"},
		{"サークル", "circle", "Club Activity"},
		{"話題", "Topics-2026", "Topics-2026"},
		{"活動", "activity", "Activity"},
		{"Research Notes", "research", "Research"},
		{"Diary", "diary", ""},
		{"研究", "研究", ""},
	}
	db := openMigratedTo(t, "v22.db", 22)
	for _, c := range cases {
		mustExec(t, db, `INSERT INTO categories (name, slug, description) VALUES (?, ?, '説明')`, c.name, c.slug)
	}
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate v22 -> v%d: %v", SchemaVersion(), err)
	}
	for _, c := range cases {
		var row struct {
			Name          string `db:"name"`
			NameEn        string `db:"name_en"`
			Description   string `db:"description"`
			DescriptionEn string `db:"description_en"`
		}
		if err := db.Get(&row, `SELECT name, name_en, description, description_en FROM categories WHERE slug = ?`, c.slug); err != nil {
			t.Fatalf("select %s: %v", c.slug, err)
		}
		if row.NameEn != c.want || row.Name != c.name || row.Description != "説明" || row.DescriptionEn != "" {
			t.Errorf("category %s = %+v, want name_en %q", c.slug, row, c.want)
		}
	}
}

// 「未分類」の名前を変えているサイトでは、name_en を入れない。
func TestMigrateV23KeepsRenamedDefaultCategory(t *testing.T) {
	db := openMigratedTo(t, "v22-renamed.db", 22)
	mustExec(t, db, `INSERT INTO categories (name, slug) VALUES ('その他', 'uncategorized')`)
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate v22 -> v%d: %v", SchemaVersion(), err)
	}
	var nameEn string
	if err := db.Get(&nameEn, `SELECT name_en FROM categories WHERE slug = 'uncategorized'`); err != nil || nameEn != "" {
		t.Errorf("name_en = %q (%v), want empty", nameEn, err)
	}
}
