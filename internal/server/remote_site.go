package server

import (
	"context"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
)

// 公開サーバーの見分け方。
//
// 記事の同期の基準（最後に送った・受け取った版）は、それをそろえた公開サーバーでだけ意味がある。別の公開サーバーの基準を使うと、届いて
// いない記事を届いているものとし、一覧に無い記事を取り下げられたものとして消してしまう。URL・同期 API のパス・招待は、同じ公開サーバーでも
// 変わり、作り直しても同じことがあるため、公開サーバーの DB の固有の ID（SyncSiteState.SiteID）で見分ける。
//
// PC は、公開済みの記事を最後までそろえ終えた公開サーバーの ID を1つだけ覚える（rememberSite）。覚えていない間（つないだばかり・この ID が
// 無い版から上げた直後）は、まだ一度もそろえていない公開サーバーとして扱う。
//
// 公開サーバーを前のバックアップに戻したときは ID が同じなので、別の公開サーバーとはみなさない。

const (
	// settingSiteID はこの DB の固有の ID（database.schemaV28）。設定の画面・同期する設定（siteSettings）には含めない。
	settingSiteID = "site_id"
	// remoteSettingSiteID は、この PC が最後に記事をそろえ終えた公開サーバーの ID。
	remoteSettingSiteID = "remote_site_id"
)

// forgetOtherSite は、公開サーバー cfg の ID siteID が、同期の基準をそろえた公開サーバーのものでなければ、前の公開サーバーの記録をすべて
// つないだばかりの状態に戻し、other を返す。記事そのものは変えない。応答から何かを取り込む・消す前に呼ぶ。
//
// rawListed は公開一覧の記事の ID（articleIDList。まだ読んでいなければ空）。ID を覚えていない PC に基準があるとき、読者に見えている記事が
// 1件も一覧に無ければ、別の公開サーバーの基準とみなす（予約中の記事は一覧に出ないため、比べない）。1件でもあれば同じ公開サーバーとみなし、
// 送っていない変更の比べ先を残す。
func (s *Server) forgetOtherSite(ctx context.Context, cfg remoteConfig, siteID, rawListed string) (other bool, err error) {
	last := s.getSetting(remoteSettingSiteID, "")
	if siteID == "" || siteID == last || last == "" && rawListed == "" {
		return false, nil
	}
	err = s.whileConnected(cfg, func() error {
		err := s.immediateTx(ctx, func(tx *sqlx.Conn) error {
			if last == "" {
				if err := tx.GetContext(ctx, &other, `WITH based AS (SELECT a.id FROM articles a WHERE `+article.VisibleCondition+` AND a.remote_fingerprint != '')
					SELECT EXISTS (SELECT 1 FROM based) AND NOT EXISTS (SELECT 1 FROM based WHERE id IN (SELECT value FROM json_each(?)))`,
					article.StatusPublished, s.now().UTC(), rawListed); err != nil {
					return err
				}
			} else if err := tx.GetContext(ctx, &other, `SELECT EXISTS (SELECT 1 FROM settings WHERE key = ? AND value = ?)`,
				remoteSettingSiteID, last); err != nil { // 待つ間に、ほかの取り込みが戻し終えていれば何もしない。
				return err
			}
			if !other {
				return nil
			}
			if err := resetRemoteRecords(ctx, tx, true); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key IN (?, ?)`, remoteSettingSiteID, remoteSettingSharedAttachments); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE articles SET remote_updated_at = NULL, remote_fingerprint = '', remote_author_id = ''
				WHERE remote_fingerprint != '' OR remote_updated_at IS NOT NULL OR remote_author_id != ''`)
			return err
		})
		if err != nil || !other {
			return err
		}
		s.remoteDestinationRev++
		s.remoteSync.forgetPulls()
		return nil
	})
	if err != nil {
		return false, err
	}
	return other, nil
}

// rememberSite は、公開サーバー cfg の公開済みの記事をそろえ終えたことを、その ID siteID で覚える。
func (s *Server) rememberSite(ctx context.Context, cfg remoteConfig, siteID string) error {
	if siteID == "" || s.getSetting(remoteSettingSiteID, "") == siteID {
		return nil
	}
	return s.inRemoteTx(ctx, cfg, func(tx *sqlx.Conn) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`, remoteSettingSiteID, siteID)
		return err
	})
}

// resetRemoteRecords は、公開サーバーと最後にそろった設定・カテゴリ・画像と、送れていない操作・この PC の編集中の印の記録を、公開サーバーに
// つないだばかりの状態に戻す。connected が false なら、どこにもつないでいない。
func resetRemoteRecords(ctx context.Context, q sqlx.ExecerContext, connected bool) error {
	if _, err := q.ExecContext(ctx, `DELETE FROM settings WHERE key IN (?, ?)`, remoteSettingDirtyArticles, remoteSettingCheckouts); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `DELETE FROM remote_settings`); err != nil {
		return err
	}
	if err := resetRemoteCategories(ctx, q, connected); err != nil {
		return err
	}
	return resetRemoteMedia(ctx, q)
}

// markRemoteMirror は、記事 id が、ほかの執筆者の記事を受け取って作った写しであることを記録する（withdrawnMirrors）。
func markRemoteMirror(ctx context.Context, q dbConn, id string) error {
	_, err := q.ExecContext(ctx, `UPDATE articles SET remote_mirror = 1 WHERE id = ?`, id)
	return err
}
