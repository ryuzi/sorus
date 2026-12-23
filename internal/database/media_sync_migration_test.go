package database

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
)

// openMigratedTo は version までのスキーマを適用したファイル DB を返す。
func openMigratedTo(t *testing.T, name string, version int) *sqlx.DB {
	t.Helper()
	db, err := Connect(filepath.Join(t.TempDir(), name))
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := MigrateTo(db, version); err != nil {
		t.Fatalf("MigrateTo %d: %v", version, err)
	}
	return db
}

// v22 は既存の画像の記録を変えずに、送っていない説明の印（local_dirty_meta: 0）と、消した画像の墓標の表を足す。
func TestMigrateV22AddsMediaSyncState(t *testing.T) {
	db := openMigratedTo(t, "v21.db", 21)
	insertUser(t, db, "u1", "alice")
	mustExec(t, db, `INSERT INTO media (id, filename, path_original, mime_type, uploaded_by, alt, caption, ai_tags)
		VALUES ('m-1', 'a.jpg', 'uploads/a-original.webp', 'image/webp', 'u1', '代替', '説明', '花, 春')`)

	if err := MigrateTo(db, 22); err != nil {
		t.Fatalf("Migrate v21 -> v22: %v", err)
	}
	var row struct {
		Alt   string `db:"alt"`
		Tags  string `db:"ai_tags"`
		Dirty int    `db:"local_dirty_meta"`
	}
	if err := db.Get(&row, `SELECT alt, ai_tags, local_dirty_meta FROM media WHERE id = 'm-1'`); err != nil {
		t.Fatalf("select media: %v", err)
	}
	if row.Alt != "代替" || row.Tags != "花, 春" || row.Dirty != 0 {
		t.Errorf("existing media = %+v, want unchanged with local_dirty_meta 0", row)
	}
	mustExec(t, db, `UPDATE media SET local_dirty_meta = 1 WHERE id = 'm-1'`)

	// 墓標は ID ごとに1件で、消した日時は既定で入り、公開サーバーで消したことの確認（remote_deleted_at）は NULL から始まる。
	mustExec(t, db, `INSERT INTO media_tombstones (media_id) VALUES ('m-gone')`)
	var tomb struct {
		DeletedAt       time.Time  `db:"deleted_at"`
		RemoteDeletedAt *time.Time `db:"remote_deleted_at"`
	}
	if err := db.Get(&tomb, `SELECT deleted_at, remote_deleted_at FROM media_tombstones WHERE media_id = 'm-gone'`); err != nil {
		t.Fatalf("select tombstone: %v", err)
	}
	if tomb.DeletedAt.IsZero() || tomb.RemoteDeletedAt != nil {
		t.Errorf("tombstone = %+v, want deleted_at set and remote_deleted_at NULL", tomb)
	}
	if _, err := db.Exec(`INSERT INTO media_tombstones (media_id) VALUES ('m-gone')`); err == nil {
		t.Error("duplicate tombstone was accepted, want PRIMARY KEY violation")
	}
	if _, err := db.Exec(`INSERT INTO media_tombstones (media_id, deleted_at) VALUES ('m-null', NULL)`); err == nil {
		t.Error("tombstone without deleted_at was accepted, want NOT NULL violation")
	}

	// もう一度実行しても何も変えない。
	if err := MigrateTo(db, 22); err != nil {
		t.Fatalf("Migrate again: %v", err)
	}
	var dirty, tombs int
	if err := db.Get(&dirty, `SELECT local_dirty_meta FROM media WHERE id = 'm-1'`); err != nil || dirty != 1 {
		t.Errorf("local_dirty_meta after re-migrate = %d (%v), want 1", dirty, err)
	}
	if err := db.Get(&tombs, `SELECT COUNT(*) FROM media_tombstones`); err != nil || tombs != 1 {
		t.Errorf("tombstones after re-migrate = %d (%v), want 1", tombs, err)
	}
}

// 列や表が先に足されている DB でも v22 の移行が失敗せず、既存の値を変えないこと。
func TestMigrateV22ToleratesExistingColumnAndTable(t *testing.T) {
	db := openMigratedTo(t, "v21-pre.db", 21)
	mustExec(t, db, `ALTER TABLE media ADD COLUMN local_dirty_meta INTEGER NOT NULL DEFAULT 0`)
	mustExec(t, db, `CREATE TABLE media_tombstones (
		media_id TEXT PRIMARY KEY, deleted_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, remote_deleted_at DATETIME)`)
	mustExec(t, db, `INSERT INTO media_tombstones (media_id) VALUES ('m-kept')`)
	if err := MigrateTo(db, 22); err != nil {
		t.Fatalf("Migrate with pre-existing column and table: %v", err)
	}
	var n int
	if err := db.Get(&n, `SELECT COUNT(*) FROM pragma_table_info('media') WHERE name = 'local_dirty_meta'`); err != nil || n != 1 {
		t.Errorf("local_dirty_meta columns = %d (%v), want 1", n, err)
	}
	if err := db.Get(&n, `SELECT COUNT(*) FROM media_tombstones WHERE media_id = 'm-kept'`); err != nil || n != 1 {
		t.Errorf("existing tombstone = %d (%v), want 1", n, err)
	}
}

// 画像ごとの印の無い版（v0.20.0 まで）は、画像のどれかが未反映だという印だけを持つ。v22 は、どの画像かが分からないため、すべての画像に印を
// 付ける。読めない形の印も、画像が未反映かもしれないものとして扱う。
func TestMigrateV22MarksMediaOfUnsentKind(t *testing.T) {
	for _, tc := range []struct {
		dirty string
		want  int
	}{
		{"", 0}, {`["general"]`, 0}, {`["general","media"]`, 2}, {`general,media`, 2}, {`["media"`, 2},
	} {
		db := openMigratedTo(t, "v21.db", 21)
		mustExec(t, db, `INSERT INTO media (id, filename, path_original, mime_type) VALUES
			('a', 'a.jpg', 'uploads/a-original.webp', 'image/webp'), ('b', 'b.jpg', 'uploads/b-original.webp', 'image/webp')`)
		mustExec(t, db, `INSERT INTO settings (key, value) VALUES ('remote_dirty_settings', ?)`, tc.dirty)
		if err := MigrateTo(db, 22); err != nil {
			t.Fatalf("Migrate v21 -> v22: %v", err)
		}
		var marked int
		if err := db.Get(&marked, `SELECT COUNT(*) FROM media WHERE local_dirty_meta = 1`); err != nil || marked != tc.want {
			t.Errorf("mark %q: marked media = %d (%v), want %d", tc.dirty, marked, err, tc.want)
		}
	}
}

// v26 は、接続しているサイトの画像を、公開サーバーにあるとは分かっていないもの（on_server が NULL）として記録する。送っていない説明の印の
// あった画像だけは、最後にそろった説明も分からない。前の版（v0.25.0）で画像の説明を1つ変え、設定にも画像が未反映だという印が残っていても、
// 印の無い画像は、そろったものとして移す（公開サーバーと違っても、尋ねずに受け取る）。
func TestMigrateV26RecordsMediaAsUnchecked(t *testing.T) {
	for _, tt := range []struct {
		connected bool
		want      []string
	}{
		{connected: true, want: []string{"changed|?|?|?|?", "sent|代替|説明|花, 春|?"}},
		{want: []string{}},
	} {
		db := openMigratedTo(t, "v22.db", 22)
		insertUser(t, db, "u1", "alice")
		mustExec(t, db, `INSERT INTO media (id, filename, path_original, mime_type, uploaded_by, alt, caption, ai_tags, local_dirty_meta) VALUES
			('sent', 'a.jpg', 'uploads/a-original.webp', 'image/webp', 'u1', '代替', '説明', '花, 春', 0),
			('changed', 'b.jpg', 'uploads/b-original.webp', 'image/webp', 'u1', '変えた', '', '', 1)`)
		mustExec(t, db, `INSERT INTO settings (key, value) VALUES ('remote_dirty_settings', '["media"]')`)
		if tt.connected {
			mustExec(t, db, `INSERT INTO settings (key, value) VALUES ('remote_server_url', 'https://example.com')`)
		}
		if err := Migrate(db); err != nil {
			t.Fatalf("Migrate v22 -> v%d: %v", SchemaVersion(), err)
		}
		var records []string
		if err := db.Select(&records, `SELECT concat_ws('|', media_id, ifnull(alt, '?'), ifnull(caption, '?'), ifnull(ai_tags, '?'), ifnull(on_server, '?'))
			FROM remote_media ORDER BY media_id`); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(records, tt.want) {
			t.Errorf("connected %t: records = %q, want %q", tt.connected, records, tt.want)
		}
		var alts []string
		if err := db.Select(&alts, `SELECT alt FROM media ORDER BY id`); err != nil || !slices.Equal(alts, []string{"変えた", "代替"}) {
			t.Errorf("media = %q (%v), want both kept", alts, err)
		}
		var marks int
		if err := db.Get(&marks, `SELECT (SELECT COUNT(*) FROM settings WHERE key = 'remote_dirty_settings')
			+ (SELECT COUNT(*) FROM pragma_table_info('media') WHERE name = 'local_dirty_meta')`); err != nil || marks != 0 {
			t.Errorf("marks left = %d (%v)", marks, err)
		}
	}
}
