package database

import (
	"path/filepath"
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

	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate v21 -> v%d: %v", SchemaVersion(), err)
	}
	var version int
	if err := db.Get(&version, "PRAGMA user_version"); err != nil || version != SchemaVersion() || SchemaVersion() < 22 {
		t.Fatalf("user_version = %d (%v), SchemaVersion = %d, want >= 22", version, err, SchemaVersion())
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
	if err := Migrate(db); err != nil {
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
	if err := Migrate(db); err != nil {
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

// 新しくインストールした DB にも、印の列と墓標の表がある。
func TestFreshInstallHasMediaSyncState(t *testing.T) {
	db := openMigratedTo(t, "fresh.db", SchemaVersion())
	var n int
	if err := db.Get(&n, `SELECT COUNT(*) FROM pragma_table_info('media') WHERE name = 'local_dirty_meta'`); err != nil || n != 1 {
		t.Errorf("local_dirty_meta columns = %d (%v), want 1", n, err)
	}
	if err := db.Get(&n, `SELECT COUNT(*) FROM pragma_table_info('media_tombstones')
		WHERE name IN ('media_id', 'deleted_at', 'remote_deleted_at')`); err != nil || n != 3 {
		t.Errorf("media_tombstones columns = %d (%v), want 3", n, err)
	}
}
