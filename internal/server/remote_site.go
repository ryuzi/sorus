package server

import (
	"context"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
	"sorus/internal/database"
)

// 公開サーバーの見分け方。
//
// 記事の同期の基準（最後に送った・受け取った版）は、それをそろえた公開サーバーでだけ意味がある。別の公開サーバーの基準を使うと、届いて
// いない記事を届いているものとし、一覧に無い記事を取り下げられたものとして消してしまう。URL・同期 API のパス・招待は、同じ公開サーバーでも
// 変わり、作り直しても同じことがあるため、公開サーバーの DB の固有の ID（SyncSiteState.SiteID）で見分ける。
//
// PC は、いまの基準がどの公開サーバーのものか（remoteSettingSiteID）と、公開済みの記事を最後までそろえ終えた接続（remoteSettingAlignedWith）を
// 1つずつ覚える。接続（URL・パス・招待）が変われば、公開サーバーの ID を確かめてそろえ終えるまで、基準が今の公開サーバーのものか分からない
// ため、届いていない記事を数えない（comparePublished）。招待コード・詳細設定・復元のどれで変わったかは問わない。
//
// 公開サーバーを前のバックアップに戻したときは ID が同じなので、別の公開サーバーとはみなさない。

const (
	// settingSiteID はこの DB の固有の ID（database.schemaV28）。設定の画面・同期する設定（siteSettings）には含めない。
	settingSiteID = "site_id"
	// remoteSettingSiteID は、この PC の同期の基準をそろえた公開サーバーの ID。
	remoteSettingSiteID = "remote_site_id"
	// remoteSettingAlignedWith は、公開済みの記事を最後までそろえ終えた接続（remoteConnectionKey）。その間に公開サーバーが変わったかもしれない
	// ため、バックアップには含めない（database.SettingRemoteAlignedWith）。
	remoteSettingAlignedWith = database.SettingRemoteAlignedWith
)

// alignedWith は、公開済みの記事を、いまの接続 cfg で最後までそろえ終えたか。
func (s *Server) alignedWith(cfg remoteConfig) bool {
	return s.getSetting(remoteSettingAlignedWith, "") == remoteConnectionKey(cfg)
}

// forgetOtherSite は、公開サーバー cfg の ID siteID が、同期の基準をそろえた公開サーバーのものでなければ、前の公開サーバーの記録をすべて
// つないだばかりの状態に戻し、other を返す。記事そのものは変えない（前の公開サーバーから受け取った写しも、これからはこの PC の記事として残す）。
// 応答から何かを取り込む・消す前に呼ぶ。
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
			if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key IN (?, ?)`, remoteSettingAlignedWith, remoteSettingSharedAttachments); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE articles SET remote_updated_at = NULL, remote_fingerprint = '', remote_author_id = '', remote_mirror = 0
				WHERE remote_fingerprint != '' OR remote_updated_at IS NOT NULL OR remote_author_id != '' OR remote_mirror != 0`); err != nil {
				return err
			}
			return upsertSettingIn(ctx, tx, remoteSettingSiteID, siteID)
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

// rememberSite は、接続 cfg の公開サーバー（ID は siteID）の公開済みの記事を、最後までそろえ終えたことを覚える。
func (s *Server) rememberSite(ctx context.Context, cfg remoteConfig, siteID string) error {
	if siteID == "" || s.getSetting(remoteSettingSiteID, "") == siteID && s.alignedWith(cfg) {
		return nil
	}
	return s.inRemoteTx(ctx, cfg, func(tx *sqlx.Conn) error {
		if err := upsertSettingIn(ctx, tx, remoteSettingSiteID, siteID); err != nil {
			return err
		}
		return upsertSettingIn(ctx, tx, remoteSettingAlignedWith, remoteConnectionKey(cfg))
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

// markRemoteMirror は、記事 id が、ほかの執筆者の記事を受け取って作った写しであることを記録する（withdrawnMirrors）。この PC から送った記事
// （recordSentBaseline）と、別の公開サーバーにつないだ後の記事（forgetOtherSite）は、写しではなくする。
func markRemoteMirror(ctx context.Context, q dbConn, id string) error {
	_, err := q.ExecContext(ctx, `UPDATE articles SET remote_mirror = 1 WHERE id = ?`, id)
	return err
}
