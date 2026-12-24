package database

// schemaV28 は、つなぎ直しと裏の同期で PC の記事を失わないための記録を足す（internal/server/remote_site.go）。
//
//   - settings の site_id: この DB の固有の ID。公開サーバーは PC にこれを返し、PC は、前と違う公開サーバーにつないだかを見分ける。DB と
//     いっしょに動くので、引っ越し・バックアップからの復元では変わらず、作り直すと変わる。
//   - articles.remote_mirror: ほかの執筆者の記事として公開サーバーから受け取って、この PC に作った写し。公開サーバーで取り下げられたとき、
//     裏の同期が消してよいのは写しだけ。前の版の記事は、受け取った記録で始まる（第1版のメモ）ものだけを写しとする。この PC で作った記事と
//     同じ執筆者（招待）の記事は自分の記事なので除き、分からないものは写しとしない（消さない）。
const schemaV28 = `
INSERT INTO settings (key, value) VALUES ('site_id', lower(hex(randomblob(16))));
ALTER TABLE articles ADD COLUMN remote_mirror INTEGER NOT NULL DEFAULT 0;
WITH received AS (
    SELECT article_id FROM article_revisions
    WHERE revision_num = 1 AND comment IN ('公開サーバーから同期', '公開サーバーから取り込み')
)
UPDATE articles SET remote_mirror = 1
WHERE remote_author_id != '' AND id IN (SELECT article_id FROM received)
    AND remote_author_id NOT IN (SELECT remote_author_id FROM articles WHERE id NOT IN (SELECT article_id FROM received));
`
