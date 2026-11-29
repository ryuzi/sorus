package database

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"
)

// 読み取りから始めた書き込みのトランザクション（件数を数えてから行を足す、など）は、その間にほかの接続（アクセス解析の
// 集計・予約投稿の確認など、裏で動く書き込み）が書き込んで確定しても、待たずに失敗（SQLITE_BUSY）しない。
// トランザクションは始めた時点で書き込みのロックを取り（BEGIN IMMEDIATE）、ほかの書き込みは busy_timeout の範囲で待つ。
func TestWriteTxReadThenWriteWithConcurrentCommit(t *testing.T) {
	db := openDB(t, "file")
	insertUser(t, db, "u0", "user0")

	tx, err := db.Beginx()
	if err != nil {
		t.Fatalf("Beginx: %v", err)
	}
	defer tx.Rollback()
	var n int
	if err := tx.Get(&n, `SELECT COUNT(*) FROM users`); err != nil {
		t.Fatalf("select in tx: %v", err)
	}

	// ほかの接続が書き込んで確定する。tx が書き込みのロックを持っていなければすぐに確定し、持っていれば tx の確定まで待つ。
	done := make(chan error, 1)
	go func() {
		_, err := db.Exec(`INSERT INTO users (id, username, display_name, password_hash, role) VALUES ('u1', 'user1', 'user1', 'hash', 'writer')`)
		done <- err
	}()
	var otherErr error
	otherDone := false
	select {
	case otherErr = <-done:
		otherDone = true
	case <-time.After(200 * time.Millisecond):
	}

	if _, err := tx.Exec(`INSERT INTO users (id, username, display_name, password_hash, role) VALUES ('u2', 'user2', 'user2', 'hash', 'writer')`); err != nil {
		t.Fatalf("insert in tx after another connection wrote (committed before the insert: %v): %v", otherDone, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if !otherDone {
		otherErr = <-done
	}
	if otherErr != nil {
		t.Fatalf("concurrent insert: %v", otherErr)
	}
	if err := db.Get(&n, `SELECT COUNT(*) FROM users`); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("users = %d, want 3", n)
	}
}

// 多数の読み取りから始めた書き込みのトランザクションと、裏で書き込み続ける接続が重なっても、どれも失敗しない。
func TestWriteTxsUnderConcurrentWriterNeverBusy(t *testing.T) {
	db := openDB(t, "file")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 裏で書き込み続ける（アクセス解析の集計・圧縮にあたる）。読み取りから始め、確定したら少し間を置く（裏の書き込みは
	// 定期的に動く。SQLite のロックは順番待ちではないため、間を置かずに書き続ける接続があると、ほかの接続は待ち続ける）。
	var bg sync.WaitGroup
	bg.Add(1)
	go func() {
		defer bg.Done()
		for i := 0; ctx.Err() == nil; i++ {
			tx, err := db.BeginTxx(ctx, nil)
			if err != nil {
				if ctx.Err() == nil {
					t.Errorf("background begin: %v", err)
				}
				return
			}
			var n int
			err = tx.Get(&n, `SELECT COUNT(*) FROM settings`)
			if err == nil {
				_, err = tx.Exec(`INSERT INTO settings (key, value) VALUES ('bg', ?)
					ON CONFLICT(key) DO UPDATE SET value = excluded.value`, i)
			}
			if err == nil {
				err = tx.Commit()
			} else {
				_ = tx.Rollback()
			}
			if err != nil {
				if ctx.Err() == nil {
					t.Errorf("background write: %v", err)
				}
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	const workers, perWorker = 4, 25
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perWorker {
				tx, err := db.Beginx()
				if err != nil {
					t.Errorf("worker %d begin: %v", w, err)
					return
				}
				var n int
				if err := tx.Get(&n, `SELECT COUNT(*) FROM settings`); err != nil {
					_ = tx.Rollback()
					t.Errorf("worker %d select: %v", w, err)
					return
				}
				if _, err := tx.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)`,
					fmt.Sprintf("worker-%d-%d", w, i), n); err != nil {
					_ = tx.Rollback()
					t.Errorf("worker %d insert %d: %v", w, i, err)
					return
				}
				if err := tx.Commit(); err != nil {
					t.Errorf("worker %d commit %d: %v", w, i, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	cancel()
	bg.Wait()
}

// 読み取り専用のトランザクション（sql.TxOptions{ReadOnly: true}）は書き込みのロックを取らず、ほかの接続の書き込みを
// 止めない（長い読み取りの間も保存を待たせない）。
func TestReadOnlyTxDoesNotBlockWriters(t *testing.T) {
	db := openDB(t, "file")
	ctx := context.Background()
	tx, err := db.BeginTxx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("BeginTxx(ReadOnly): %v", err)
	}
	defer tx.Rollback()
	var n int
	if err := tx.Get(&n, `SELECT COUNT(*) FROM users`); err != nil {
		t.Fatalf("select in read-only tx: %v", err)
	}

	start := time.Now()
	insertUser(t, db, "u1", "user1")
	if d := time.Since(start); d > time.Second {
		t.Fatalf("write waited %v for a read-only transaction", d)
	}
	// 読み取り専用のトランザクションは始めた時点のスナップショットを読み続ける。
	if err := tx.Get(&n, `SELECT COUNT(*) FROM users`); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("read-only tx sees %d users, want its snapshot (0)", n)
	}
}
