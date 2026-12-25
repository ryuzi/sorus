package database

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
)

// v28 は、DB の固有の ID を1つ作り、ほかの執筆者の記事を受け取っただけで、この PC で一度も保存していない写しにだけ印を付ける。この PC で
// 作った・直した記事、自分の招待で書いた記事、受け取った記録（第1版）の残っていない記事には付けない（裏の同期が消さない）。招待が読めず、
// 自分の記事か分からない PC では、どれにも付けない。
func TestMigrateV28MarksMirrors(t *testing.T) {
	const jti = "0123456789abcdef0123456789abcdef"
	invite := "e30." + base64.RawURLEncoding.EncodeToString([]byte(`{"jti":"`+jti+`","sub":"me","role":"editor"}`)) + ".c2ln"
	const sync, pull, save, before = "公開サーバーから同期", "公開サーバーから取り込み", "保存", "公開サーバーから取り込む前の版"
	var db *sqlx.DB
	for i, tc := range []struct{ name, token, want string }{
		{"connected", invite, "imported synced synced-again"},
		{"no invite", "", ""},
		{"unreadable invite", "not-a-token", ""},
	} {
		db = openMigratedTo(t, fmt.Sprintf("v27-%d.db", i), 27)
		mustExec(t, db, `INSERT INTO users (id, username, display_name, password_hash, role) VALUES ('u', 'u', 'u', 'x', 'admin')`)
		mustExec(t, db, `INSERT INTO categories (name, slug) VALUES ('未分類', 'uncategorized')`)
		if tc.token != "" {
			mustExec(t, db, `INSERT INTO settings (key, value) VALUES ('remote_token', '`+tc.token+`')`)
		}
		for _, a := range []struct {
			id, author string
			first      int // 残っている最初の版の番号。
			comments   []string
		}{
			{"written-here", "sync-old-me", 1, []string{"作成"}},
			{"written-elsewhere-by-old-me", "sync-old-me", 1, []string{sync}},
			{"written-elsewhere-by-me", "sync-tok-" + jti, 1, []string{sync}},
			{"synced", "sync-other", 1, []string{sync}},
			{"synced-again", "sync-other", 1, []string{sync, pull, sync}},
			{"imported", "sync-other", 1, []string{pull}},
			{"edited-here", "sync-other", 1, []string{sync, save}},
			{"edited-here-then-synced", "sync-other", 1, []string{sync, before, sync}},
			{"replaced-later", "", 2, []string{sync}},
			{"history-pruned", "sync-third", 2, []string{sync}},
			{"unknown-author", "", 1, []string{sync}},
			{"no-history", "sync-fourth", 1, nil},
		} {
			mustExec(t, db, `INSERT INTO articles (id, title, slug, author_id, category_id, status, remote_author_id)
				VALUES ('`+a.id+`', 'x', '`+a.id+`', 'u', 1, 'published', '`+a.author+`')`)
			for n, comment := range a.comments {
				mustExec(t, db, fmt.Sprintf(`INSERT INTO article_revisions (id, article_id, revision_num, title, content_markdown, author_id, comment)
					VALUES ('r%d-%s', '%s', %d, 'x', '', 'u', '%s')`, n, a.id, a.id, a.first+n, comment))
			}
		}
		if err := Migrate(db); err != nil {
			t.Fatalf("Migrate v27 -> v%d: %v", SchemaVersion(), err)
		}
		var mirrors []string
		if err := db.Select(&mirrors, `SELECT id FROM articles WHERE remote_mirror = 1 ORDER BY id`); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(mirrors, " "); got != tc.want {
			t.Errorf("%s: mirrors = %q, want %q", tc.name, got, tc.want)
		}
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

// v28 は、公開サーバーとそろえた記録があるのに、添付資料をそろえた記録が無い記事（その記録が入る前に送った・受け取った記事）の今の添付資料を、
// そろえたものとして記録する。もうある記録と、まだ一度もそろえていない記事は変えない。
func TestMigrateV28RecordsSharedAttachments(t *testing.T) {
	const a, b, c, d = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "cccccccccccccccccccccccccccccccc", "dddddddddddddddddddddddddddddddd"
	for _, tc := range []struct{ name, record, want string }{
		{"no record", "", `{"sent":["` + a + `","` + b + `"]}`},
		{"some records", `{"recorded":["` + d + `"],"no-files":[]}`, `{"no-files":[],"recorded":["` + d + `"],"sent":["` + a + `","` + b + `"]}`},
		{"broken record", `{`, `{"sent":["` + a + `","` + b + `"]}`},
	} {
		db := openMigratedTo(t, strings.ReplaceAll(tc.name, " ", "-")+".db", 27)
		mustExec(t, db, `INSERT INTO users (id, username, display_name, password_hash, role) VALUES ('u', 'u', 'u', 'x', 'admin')`)
		mustExec(t, db, `INSERT INTO categories (name, slug) VALUES ('未分類', 'uncategorized')`)
		for _, id := range []string{"sent", "recorded", "never-sent", "no-files"} {
			fingerprint := "f"
			if id == "never-sent" {
				fingerprint = ""
			}
			mustExec(t, db, `INSERT INTO articles (id, title, slug, author_id, category_id, status, remote_fingerprint)
				VALUES ('`+id+`', 'x', '`+id+`', 'u', 1, 'published', '`+fingerprint+`')`)
		}
		for id, article := range map[string]string{b: "sent", a: "sent", "not-a-sendable-id": "sent", d: "never-sent"} {
			mustExec(t, db, `INSERT INTO attachments (id, article_id, filename, file_path, file_size, mime_type, uploaded_by)
				VALUES ('`+id+`', '`+article+`', 'x.pdf', 'x.pdf', 1, 'application/pdf', 'u')`)
		}
		if strings.Contains(tc.record, "recorded") {
			mustExec(t, db, `INSERT INTO attachments (id, article_id, filename, file_path, file_size, mime_type, uploaded_by)
				VALUES ('`+c+`', 'recorded', 'x.pdf', 'x.pdf', 1, 'application/pdf', 'u')`)
		}
		if tc.record != "" {
			mustExec(t, db, `INSERT INTO settings (key, value) VALUES ('remote_shared_attachments', '`+tc.record+`')`)
		}
		if err := Migrate(db); err != nil {
			t.Fatalf("Migrate v27 -> v%d: %v", SchemaVersion(), err)
		}
		var raw string
		var got map[string][]string
		if err := db.Get(&raw, `SELECT COALESCE((SELECT value FROM settings WHERE key = 'remote_shared_attachments'), '{}')`); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatalf("%s: %v in %s", tc.name, err, raw)
		}
		if sorted, _ := json.Marshal(got); string(sorted) != tc.want {
			t.Errorf("%s: shared attachments = %s, want %s", tc.name, sorted, tc.want)
		}
	}
}

// v28 は、記事から消した添付資料の印の表を足す。前の版にある資料は変えず、印は1つも付けない（残っている資料を、消したものと取り違えない）。印は
// 記事を完全に削除するといっしょに消える。
func TestMigrateV28AddsDeletedAttachments(t *testing.T) {
	db := openMigratedTo(t, "v27.db", 27)
	mustExec(t, db, `INSERT INTO users (id, username, display_name, password_hash, role) VALUES ('u', 'u', 'u', 'x', 'admin')`)
	mustExec(t, db, `INSERT INTO categories (name, slug) VALUES ('未分類', 'uncategorized')`)
	mustExec(t, db, `INSERT INTO articles (id, title, slug, author_id, category_id, status) VALUES ('a', 'x', 'a', 'u', 1, 'published'), ('b', 'x', 'b', 'u', 1, 'published')`)
	mustExec(t, db, `INSERT INTO attachments (id, article_id, filename, file_path, file_size, mime_type, uploaded_by, download_count)
		VALUES ('kept', 'a', '資料.pdf', 'kept.pdf', 3, 'application/pdf', 'u', 7)`)
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate v27 -> v%d: %v", SchemaVersion(), err)
	}
	expect := func(step, query, want string) {
		t.Helper()
		var got string
		if err := db.Get(&got, query); err != nil || got != want {
			t.Errorf("%s = %q (%v), want %q", step, got, err, want)
		}
	}
	const marks = `SELECT COALESCE(group_concat(article_id || '/' || attachment_id, ' ' ORDER BY article_id), '') FROM deleted_attachments`
	expect("attachments", `SELECT group_concat(concat_ws('|', id, article_id, filename, file_path, file_size, download_count)) FROM attachments`, "kept|a|資料.pdf|kept.pdf|3|7")
	expect("marks after migrating", marks, "")

	mustExec(t, db, `INSERT INTO deleted_attachments (article_id, attachment_id) VALUES ('a', 'gone'), ('b', 'gone')`)
	if _, err := db.Exec(`INSERT INTO deleted_attachments (article_id, attachment_id) VALUES ('a', 'gone')`); err == nil {
		t.Error("a duplicate mark was accepted")
	}
	mustExec(t, db, `DELETE FROM articles WHERE id = 'a'`)
	expect("marks after deleting the article", marks, "b/gone")
}
