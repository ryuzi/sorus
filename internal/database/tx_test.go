package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/jmoiron/sqlx"
	"modernc.org/sqlite"
)

// lateCancelConn は、取り消せる ctx で cancelAfter の文を実行し終えたあと、1回だけ context.Canceled を返す接続。
// modernc.org/sqlite が、文を実行し終えた直後に ctx が終わると成功した文にも ctx のエラーを返すのを、時刻に頼らずに再現する
// （取り消せない ctx では、ドライバも ctx のエラーを返さない）。
type lateCancelConn struct {
	driver.Conn
	cancelAfter *atomic.Pointer[string]
}

func (c *lateCancelConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	r, err := c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
	if err == nil && ctx.Done() != nil {
		if q := c.cancelAfter.Load(); q != nil && *q == query && c.cancelAfter.CompareAndSwap(q, nil) {
			return nil, context.Canceled
		}
	}
	return r, err
}

func (c *lateCancelConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

type lateCancelConnector struct {
	dsn         string
	cancelAfter *atomic.Pointer[string]
}

func (c lateCancelConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := (&sqlite.Driver{}).Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &lateCancelConn{Conn: conn, cancelAfter: c.cancelAfter}, nil
}

func (c lateCancelConnector) Driver() driver.Driver { return &sqlite.Driver{} }

// openLateCancelDB は、マイグレーション済みの DB を lateCancelConn で開く。接続は1つだけにし、開いたままの
// トランザクションが接続に残っていれば、次の BEGIN が「トランザクションの中」で失敗して分かるようにする。
// 文を cancelAfter に入れると、その文の成功を1回だけ context.Canceled として返す。
func openLateCancelDB(t *testing.T) (*sqlx.DB, *atomic.Pointer[string]) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "late-cancel.db")
	setup, err := Connect(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Migrate(setup); err != nil {
		t.Fatal(err)
	}
	setup.Close()
	cancelAfter := &atomic.Pointer[string]{}
	db := sqlx.NewDb(sql.OpenDB(lateCancelConnector{dsn: buildDSN(path), cancelAfter: cancelAfter}), DriverName)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db, cancelAfter
}

func failOnce(p *atomic.Pointer[string], query string) { p.Store(&query) }

// BEGIN が成功したのに ctx のエラーが返っても（バックグラウンドの仕事を止めた・要求が切れた直後）、トランザクションを
// 開いたまま接続をプールへ返さない。返すと、その接続が書き込みのロックを持ち続け、ほかの書き込みがすべて SQLITE_BUSY になる。
func TestBeginImmediateRollsBackWhenBeginReportsCancel(t *testing.T) {
	t.Parallel()
	db, cancelAfter := openLateCancelDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := db.Connx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	failOnce(cancelAfter, "BEGIN IMMEDIATE")
	if _, err := BeginImmediate(ctx, conn); err == nil {
		t.Fatal("BeginImmediate = nil error, want the reported cancellation")
	}
	conn.Close()

	// 同じ（ただ1つの）接続で、新しいトランザクションを始められる。
	if _, err := db.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("the connection was returned to the pool inside a transaction: %v", err)
	}
	if _, err := db.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}
}

// COMMIT の文は ctx で止めない。確定できたのにエラーを返すと、呼び出し側は書いた内容が確定していないものとして扱う。
func TestImmediateTxCommitIsNotReportedAsCanceled(t *testing.T) {
	t.Parallel()
	db, cancelAfter := openLateCancelDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := db.Connx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := BeginImmediate(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := conn.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES ('tx-test', 'kept')`); err != nil {
		t.Fatal(err)
	}
	failOnce(cancelAfter, "COMMIT")
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit = %v, want nil (the commit succeeded)", err)
	}
	tx.Rollback() // 確定したあとは何もしない。
	conn.Close()

	var v string
	if err := db.Get(&v, `SELECT value FROM settings WHERE key = 'tx-test'`); err != nil || v != "kept" {
		t.Fatalf("committed value = %q, %v; want kept", v, err)
	}
}

// 確定する前に ctx が終わっていれば（要求が取り消された）、Commit は確定せずに ctx のエラーを返し、Rollback で巻き戻す。
func TestImmediateTxCommitAfterCancelDiscardsWrites(t *testing.T) {
	t.Parallel()
	db := openDB(t, "file")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := db.Connx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := BeginImmediate(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES ('tx-test', 'canceled')`); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := tx.Commit(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Commit after cancel = %v, want context.Canceled", err)
	}
	tx.Rollback()
	conn.Close()
	var n int
	if err := db.Get(&n, `SELECT COUNT(*) FROM settings WHERE key = 'tx-test'`); err != nil || n != 0 {
		t.Fatalf("rows after a canceled commit = %d, %v; want 0", n, err)
	}
	// 巻き戻したあとは、ほかの接続も書き込める（書き込みのロックを持ち続けない）。
	if _, err := db.Exec(`INSERT INTO settings (key, value) VALUES ('tx-test-after', 'ok')`); err != nil {
		t.Fatalf("write after a canceled commit: %v", err)
	}
}

// Commit しなければ、Rollback で書いた内容を巻き戻す。
func TestImmediateTxRollbackDiscardsWrites(t *testing.T) {
	t.Parallel()
	db := openDB(t, "file")
	ctx := context.Background()
	conn, err := db.Connx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := BeginImmediate(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES ('tx-test', 'dropped')`); err != nil {
		t.Fatal(err)
	}
	tx.Rollback()
	conn.Close()
	var n int
	if err := db.Get(&n, `SELECT COUNT(*) FROM settings WHERE key = 'tx-test'`); err != nil || n != 0 {
		t.Fatalf("rows after rollback = %d, %v; want 0", n, err)
	}
}
