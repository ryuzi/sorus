package database

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"
)

// SettingRemoteAlignedWith は、公開サーバーの公開済みの記事を最後までそろえ終えた接続を覚える settings のキー
// （internal/server/remote_site.go）。その間に公開サーバーが変わったかもしれないため、バックアップには含めない（internal/backup）。
const SettingRemoteAlignedWith = "remote_aligned_with"

// schemaV28 は、つなぎ直しと裏の同期で PC の記事を失わないための記録を足す（internal/server/remote_site.go）。
//
//   - settings の site_id: この DB の固有の ID。公開サーバーは PC にこれを返し、PC は、前と違う公開サーバーにつないだかを見分ける。DB と
//     いっしょに動くので、引っ越し・バックアップからの復元では変わらず、作り直すと変わる。
//   - articles.remote_mirror: ほかの執筆者の記事として公開サーバーから受け取って、この PC に作った写し。公開サーバーで取り下げられたとき、
//     裏の同期が消してよいのは写しだけ。前の版の記事には markReceivedMirrors が付ける。
//   - settings の remote_shared_attachments: 公開サーバーとそろえた記録（remote_fingerprint）があるのに、添付資料をそろえた記録が無い記事
//     （その記録が入る前に送った・受け取った記事）の今の添付資料を、そろえたものとする（内容は同じなのに未反映と数えない）。ID の形は、
//     送れる添付資料（syncAttachmentIDPattern）と同じ。
//   - deleted_attachments: 記事から消した添付資料の ID。公開サーバーは、これを PC に伝え、まだ知らない PC から届いても登録し直さない。一覧に
//     無いだけの資料（作り直した・前のバックアップに戻した公開サーバーにまだ届いていない）と区別する。記事を完全に削除すると、いっしょに消える。
const schemaV28 = `
INSERT INTO settings (key, value) VALUES ('site_id', lower(hex(randomblob(16))));
ALTER TABLE articles ADD COLUMN remote_mirror INTEGER NOT NULL DEFAULT 0;
INSERT INTO settings (key, value)
	SELECT 'remote_shared_attachments', json_patch(
		(SELECT json_group_object(article_id, json(ids)) FROM (
			SELECT at.article_id, json_group_array(at.id ORDER BY at.id) AS ids FROM attachments at JOIN articles a ON a.id = at.article_id
			WHERE a.remote_fingerprint != '' AND length(at.id) = 32 AND at.id NOT GLOB '*[^0-9a-f]*' GROUP BY at.article_id)),
		COALESCE((SELECT value FROM settings WHERE key = 'remote_shared_attachments' AND json_valid(value)), '{}'))
	WHERE true
	ON CONFLICT (key) DO UPDATE SET value = excluded.value;
DELETE FROM settings WHERE key = 'remote_shared_attachments' AND value = '{}';
CREATE TABLE deleted_attachments (
	article_id    TEXT NOT NULL REFERENCES articles(id) ON DELETE CASCADE,
	attachment_id TEXT NOT NULL,
	PRIMARY KEY (article_id, attachment_id)
) WITHOUT ROWID;
`

// markReceivedMirrors は、前の版で受け取った記事のうち、ほかの執筆者の記事の写しと確かに分かるものだけに remote_mirror を付ける。分からない
// ものは写しとしない（裏の同期が消さない）。写しは、版の履歴が受け取った記録（第1版から）だけで、この PC で一度も保存しておらず、執筆者が
// いまの招待の本人でない記事。この PC で作った記事と同じ執筆者（前の招待の本人）の記事も除く。招待が読めなければ、本人か分からないため付けない。
func markReceivedMirrors(ctx context.Context, conn *sqlx.Conn) error {
	var token string
	if err := conn.GetContext(ctx, &token, `SELECT COALESCE((SELECT value FROM settings WHERE key = 'remote_token'), '')`); err != nil {
		return fmt.Errorf("read the invite: %w", err)
	}
	var claims struct {
		ID string `json:"jti"`
	}
	if parts := strings.Split(token, "."); len(parts) == 3 {
		if payload, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			_ = json.Unmarshal(payload, &claims)
		}
	}
	if claims.ID == "" {
		return nil
	}
	_, err := conn.ExecContext(ctx, `WITH received AS (
			SELECT article_id FROM article_revisions WHERE revision_num = 1 AND comment IN ('公開サーバーから同期', '公開サーバーから取り込み')
		)
		UPDATE articles SET remote_mirror = 1
		WHERE remote_author_id NOT IN ('', ?) AND id IN (SELECT article_id FROM received)
			AND NOT EXISTS (SELECT 1 FROM article_revisions r WHERE r.article_id = articles.id
				AND r.comment NOT IN ('公開サーバーから同期', '公開サーバーから取り込み'))
			AND remote_author_id NOT IN (SELECT remote_author_id FROM articles WHERE id NOT IN (SELECT article_id FROM received))`,
		"sync-tok-"+claims.ID)
	if err != nil {
		return fmt.Errorf("mark received articles: %w", err)
	}
	return nil
}
