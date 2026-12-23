package database

// schemaV26 は、画像の説明（代替テキスト・キャプション・タグ）も、設定・カテゴリと同じ決まりで PC と公開サーバーの間でそろえるための表を
// 足す（internal/server/media_descriptions.go）。
//
//   - remote_media: PC が覚える、公開サーバーのメディアライブラリの画像と、最後にそろった説明。この PC の今の説明と比べて、「公開サーバーへ
//     反映する」で送る変更を決める。NULL の項目は、最後にそろった値が分からない。deleted は、ほかの PC が公開サーバーから消した画像か。
//   - 接続して使っているサイトでは、送っていない説明の印（local_dirty_meta。schemaV22）の無かった画像を、今の説明でそろっているものとして
//     入れる（公開サーバーに無い画像の行は、次に取り込んだときに消える）。印のあった画像は入れない（公開サーバーと違えば尋ねる）。
//   - 比べれば分かるようになった印（local_dirty_meta と、設定の remote_dirty_settings）を消す。
const schemaV26 = `
CREATE TABLE remote_media (
    media_id TEXT PRIMARY KEY,
    alt      TEXT,
    caption  TEXT,
    ai_tags  TEXT,
    deleted  INTEGER NOT NULL DEFAULT 0
);
INSERT INTO remote_media (media_id, alt, caption, ai_tags)
    SELECT id, alt, caption, ai_tags FROM media
    WHERE local_dirty_meta = 0 AND EXISTS (SELECT 1 FROM settings WHERE key = 'remote_server_url' AND value <> '');
ALTER TABLE media DROP COLUMN local_dirty_meta;
DELETE FROM settings WHERE key = 'remote_dirty_settings';
`
