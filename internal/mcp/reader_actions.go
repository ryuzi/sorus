package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/jmoiron/sqlx"
)

// 読者に見える状態を変える道具（公開・予約・非公開・サイトへの反映・メニューやトップページの変更・テーマの取り込み/適用/削除）は、
// 既定では AI アプリから使えない。管理者が管理画面（設定 → AI → 外部の AI アプリとつなぐ）で道具ごとにオンにしたときだけ
// tools/list に出し、呼び出しを受け付ける。オンにしても、道具ごとの役割の検査（編集者・管理者）は今と同じく道具の側で行う。
// 設定は呼び出しのたびに読むため、オン/オフはサーバーを再起動しなくてもすぐ効く。
//
// 新しい道具を同じ扱いにするには、readerActions に道具の名前を足し、internal/i18n に表示名
// （mcp_action_<道具の名前>）と危険の説明（mcp_action_<道具の名前>_risk）を日本語・英語の両方で足す。

// ReaderActionsKey はオンにした道具の名前（JSON の文字列の配列）を置く settings のキー。
const ReaderActionsKey = "mcp_reader_actions"

// readerActions は読者に見える状態を変える道具の名前。管理画面にはこの順に並べる。
var readerActions = []string{
	"cms_approve_and_publish",
	"cms_apply_proposal",
	"cms_unpublish_article",
	"cms_publish_site",
	"cms_update_site_structure",
	"cms_install_theme",
	"cms_activate_theme",
	"cms_uninstall_theme",
}

// siteActions は、readerActions のうち公開サイトの設定（サイト構成・テーマ）を変える道具。公開サイトの設定を変えられない PC では使えない
// （canChangeSite）。
var siteActions = []string{
	"cms_update_site_structure",
	"cms_install_theme",
	"cms_activate_theme",
	"cms_uninstall_theme",
}

// readerActionNote は読者に見える状態を変える道具の説明の末尾に添える一文。オフの道具は一覧に出さないため、
// 説明を読めるのはオンにしたときだけだが、既定はオフであることも伝える。
const readerActionNote = "読者に見える状態を変える操作のため、管理者が SORUS の管理画面でオンにしたときだけ使えます（既定はオフ）。"

// ReaderActions は読者に見える状態を変える道具の名前を、管理画面に並べる順に返す。
func ReaderActions() []string { return slices.Clone(readerActions) }

// IsReaderAction は name が読者に見える状態を変える道具（既定でオフ）かを返す。
func IsReaderAction(name string) bool { return slices.Contains(readerActions, name) }

// ChangesSite は name が公開サイトの設定を変える道具かを返す。
func ChangesSite(name string) bool { return slices.Contains(siteActions, name) }

// LoadReaderActions はオンにした道具の名前の集合を返す。設定が無い・読めない値なら、すべてオフ（空の集合）。
func LoadReaderActions(ctx context.Context, db sqlx.QueryerContext) (map[string]bool, error) {
	var raw string
	err := sqlx.GetContext(ctx, db, &raw, `SELECT value FROM settings WHERE key = ?`, ReaderActionsKey)
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("mcp: load reader actions: %w", err)
	}
	var names []string
	if json.Unmarshal([]byte(raw), &names) != nil {
		return map[string]bool{}, nil
	}
	on := map[string]bool{}
	for _, n := range names {
		if IsReaderAction(n) {
			on[n] = true
		}
	}
	return on, nil
}

// SaveReaderActions は names の道具をオンに、それ以外の読者に見える状態を変える道具をオフにして保存する。
// readerActions に無い名前は無視する。
func SaveReaderActions(ctx context.Context, db sqlx.ExecerContext, names []string) error {
	on := []string{}
	for _, n := range readerActions {
		if slices.Contains(names, n) {
			on = append(on, n)
		}
	}
	value, err := json.Marshal(on)
	if err != nil {
		return fmt.Errorf("mcp: encode reader actions: %w", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`, ReaderActionsKey, string(value)); err != nil {
		return fmt.Errorf("mcp: save reader actions: %w", err)
	}
	return nil
}

// enabledReaderActions はオンにした道具の集合を返す。読めなければ記録して、すべてオフとして扱う（安全側）。
// 公開サーバー（PublicOnly）には管理画面が無く、オン/オフを人が確かめる場所が無いため、保存された設定（通常モードで
// オンにした DB を使う場合も）にかかわらず、すべてオフにする（publicOnlyInstructions の約束）。
func (s *Server) enabledReaderActions(ctx context.Context) map[string]bool {
	if s.cfg.PublicOnly {
		return map[string]bool{}
	}
	on, err := LoadReaderActions(ctx, s.db)
	if err != nil {
		s.logger.Printf("%v", err)
		return map[string]bool{}
	}
	return on
}

// offered は道具 name を AI アプリに見せて使わせるか（読者に見える状態を変える道具は、オンにしたときだけ）を返す。
func offered(name string, on map[string]bool) bool {
	return !IsReaderAction(name) || on[name]
}

// errReaderActionOff は、オフの道具を呼ばれたときに AI アプリへ返す案内。人が管理画面で行うよう伝え、
// AI アプリに任せる場合のオンにする場所を示す。管理画面の無い公開サーバーでは PC の SORUS へ案内する。
func (s *Server) errReaderActionOff(name string) error {
	if s.cfg.PublicOnly {
		return toolErrKey("mcp_err_027", name)
	}
	return toolErrKey("mcp_err_028", name)
}
