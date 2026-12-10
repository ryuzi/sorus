package database

import (
	"context"

	"github.com/jmoiron/sqlx"
)

// ImmediateTx は、1つの接続（*sqlx.Conn）で BEGIN IMMEDIATE から始めたトランザクション（BeginImmediate）。
// 書き込みのロックを始めた時点で取るため、読み取りから始めて後で書き込んでも、ほかの書き込みと重なって SQLITE_BUSY で
// 失敗しない（txLock と同じ理由）。トランザクションの中の文は、その接続で ctx を渡して実行する。
type ImmediateTx struct {
	conn *sqlx.Conn
	// ctx は BeginImmediate に渡した context。終わっていれば確定しない（Commit）。
	ctx context.Context
	// end は COMMIT・ROLLBACK の文に使う、取り消されない context。
	end context.Context
	// done は確定したか、巻き戻したか。
	done bool
}

// BeginImmediate は conn で BEGIN IMMEDIATE を実行し、トランザクションを返す。呼び出し側はすぐに defer tx.Rollback() し、
// 書き終えたら Commit する。
//
// modernc.org/sqlite は、文を実行し終えた直後に ctx が終わると、成功した文にも ctx のエラーを返す。BEGIN が成功していたのに
// エラーとして返り、巻き戻さないまま接続をプールへ返すと、開いたままのトランザクションが書き込みのロックを持ち続け、ほかの
// 接続の書き込みがすべて SQLITE_BUSY で失敗する（バックグラウンドの仕事を止めたとき・要求が途中で切れたとき）。そのため
// BEGIN がエラーを返したときも巻き戻す（BEGIN が本当に失敗していれば、ROLLBACK は何もしない）。
func BeginImmediate(ctx context.Context, conn *sqlx.Conn) (*ImmediateTx, error) {
	tx := &ImmediateTx{conn: conn, ctx: ctx, end: context.WithoutCancel(ctx)}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// Commit は確定する。ctx（BeginImmediate に渡したもの）が先に終わっていれば確定せず、ctx のエラーを返す（取り消された
// 要求の書き込みは残さない）。COMMIT の文は取り消されない context で実行し、確定できたのにエラーを返すことはない（返すと、
// 呼び出し側は書いた内容を確定していないものとして扱ってしまう）。エラーを返したときは、続く Rollback で巻き戻す。
func (tx *ImmediateTx) Commit() error {
	if err := tx.ctx.Err(); err != nil {
		return err
	}
	if _, err := tx.conn.ExecContext(tx.end, "COMMIT"); err != nil {
		return err
	}
	tx.done = true
	return nil
}

// Rollback は、まだ確定していなければ巻き戻す。ctx が終わっていても巻き戻す。確定したあとに呼んでも何もしない。
func (tx *ImmediateTx) Rollback() {
	if tx.done {
		return
	}
	tx.done = true
	_, _ = tx.conn.ExecContext(tx.end, "ROLLBACK")
}
