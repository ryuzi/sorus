package database

import (
	"strings"
	"testing"
)

// v28 は、DB の固有の ID を1つ作り、ほかの執筆者の記事を受け取って作った写しだけに印を付ける。この PC で作った記事・自分の招待で書いた記事・
// 受け取った記録（第1版）の残っていない記事には付けない（裏の同期が消さない）。
func TestMigrateV28MarksMirrors(t *testing.T) {
	db := openMigratedTo(t, "v27.db", 27)
	mustExec(t, db, `INSERT INTO users (id, username, display_name, password_hash, role) VALUES ('u', 'u', 'u', 'x', 'admin')`)
	mustExec(t, db, `INSERT INTO categories (name, slug) VALUES ('未分類', 'uncategorized')`)
	for _, a := range []struct{ id, author, comment, num string }{
		{"written-here", "sync-me", "作成", "1"},
		{"written-elsewhere-by-me", "sync-me", "公開サーバーから同期", "1"},
		{"synced", "sync-other", "公開サーバーから同期", "1"},
		{"imported", "sync-other", "公開サーバーから取り込み", "1"},
		{"replaced-later", "", "公開サーバーから同期", "2"},
		{"history-pruned", "sync-third", "公開サーバーから同期", "2"},
		{"unknown-author", "", "公開サーバーから同期", "1"},
	} {
		mustExec(t, db, `INSERT INTO articles (id, title, slug, author_id, category_id, status, remote_author_id)
			VALUES ('`+a.id+`', 'x', '`+a.id+`', 'u', 1, 'published', '`+a.author+`')`)
		mustExec(t, db, `INSERT INTO article_revisions (id, article_id, revision_num, title, content_markdown, author_id, comment)
			VALUES ('r-`+a.id+`', '`+a.id+`', `+a.num+`, 'x', '', 'u', '`+a.comment+`')`)
	}
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate v27 -> v%d: %v", SchemaVersion(), err)
	}
	var mirrors []string
	if err := db.Select(&mirrors, `SELECT id FROM articles WHERE remote_mirror = 1 ORDER BY id`); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(mirrors, " "); got != "imported synced" {
		t.Errorf("mirrors = %q, want %q", got, "imported synced")
	}

	siteID := func() (id string) {
		t.Helper()
		if err := db.Get(&id, `SELECT value FROM settings WHERE key = 'site_id'`); err != nil {
			t.Fatal(err)
		}
		return id
	}
	id := siteID()
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	if len(id) != 32 || siteID() != id {
		t.Errorf("site ID = %q, then %q", id, siteID())
	}
	var other string
	if err := openMigratedTo(t, "other.db", SchemaVersion()).Get(&other, `SELECT value FROM settings WHERE key = 'site_id'`); err != nil {
		t.Fatal(err)
	}
	if other == id {
		t.Error("two databases have the same site ID")
	}
}
