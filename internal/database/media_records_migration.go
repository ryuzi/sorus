package database

// schemaV26 は、画像の説明（代替テキスト・キャプション・タグ）も、設定・カテゴリと同じ決まりで PC と公開サーバーの間でそろえるための表を
// 足す（internal/server/media_descriptions.go）。
//
//   - remote_media: PC が覚える、公開サーバーのメディアライブラリの画像と、最後にそろった説明。この PC の今の説明と比べて、「公開サーバーへ
//     反映する」で送る変更を決める。NULL の項目は、最後にそろった値が分からない。on_server は、公開サーバーにあるか（0 はほかの PC が
//     消した画像。NULL は、まだ確かめていない）。
//   - 接続して使っているサイトの画像は、公開サーバーにあるかを確かめていないものとして入れる。次に取り込んだときに、あれば 1 になり、無ければ
//     行が消える。前の版は、一度も送っていない画像を見分けていなかったため。説明は、送っていない印（local_dirty_meta。schemaV22）の無い
//     画像なら、公開サーバーにあったときに最後にそろった値なので残し、印のあった画像では分からない（公開サーバーと違えば尋ねる）。
//   - 比べれば分かるようになった印（local_dirty_meta と、設定の remote_dirty_settings）を消す。
const schemaV26 = `
CREATE TABLE remote_media (
    media_id  TEXT PRIMARY KEY,
    alt       TEXT,
    caption   TEXT,
    ai_tags   TEXT,
    on_server INTEGER
);
INSERT INTO remote_media (media_id, alt, caption, ai_tags)
    SELECT id, iif(local_dirty_meta, NULL, alt), iif(local_dirty_meta, NULL, caption), iif(local_dirty_meta, NULL, ai_tags) FROM media
    WHERE EXISTS (SELECT 1 FROM settings WHERE key = 'remote_server_url' AND value <> '');
ALTER TABLE media DROP COLUMN local_dirty_meta;
DELETE FROM settings WHERE key = 'remote_dirty_settings';
`
