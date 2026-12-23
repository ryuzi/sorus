package database

// schemaV26 は、画像の説明（代替テキスト・キャプション・タグ）も、設定・カテゴリと同じ決まりで PC と公開サーバーの間でそろえるための表を
// 足す（internal/server/media_descriptions.go）。
//
//   - remote_media: PC が覚える、公開サーバーのメディアライブラリの画像と、最後にそろった説明。この PC の今の説明と比べて、「公開サーバーへ
//     反映する」で送る変更を決める。NULL の項目は、最後にそろった値が分からない。on_server は、公開サーバーにあるか（0 はほかの PC が
//     消した画像。NULL は、まだ確かめていない）。
//   - 接続して使っているサイトの画像は、つないだばかりの PC と同じく、公開サーバーにあるかも、最後にそろった説明も分からないものとして
//     入れる（server.resetRemoteMedia）。前の版は、一度も送っていない画像を見分けていなかった。送っていない印（local_dirty_meta）が無い
//     ことも、公開サーバーと同じ証拠にならない。ほかの PC の反映は、変えていない画像の説明も送って公開サーバーの説明を変えたが、この PC には
//     届かなかった（schemaV25 の設定と同じ）。
//   - 比べれば分かるようになった印を消す。
const schemaV26 = `
CREATE TABLE remote_media (
    media_id  TEXT PRIMARY KEY,
    alt       TEXT,
    caption   TEXT,
    ai_tags   TEXT,
    on_server INTEGER
);
INSERT INTO remote_media (media_id) SELECT id FROM media
    WHERE EXISTS (SELECT 1 FROM settings WHERE key = 'remote_server_url' AND value <> '');
ALTER TABLE media DROP COLUMN local_dirty_meta;
`
