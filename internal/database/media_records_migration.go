package database

// schemaV26 は、画像の説明（代替テキスト・キャプション・タグ）も、設定・カテゴリと同じ決まりで PC と公開サーバーの間でそろえるための表を
// 足す（internal/server/media_descriptions.go）。
//
//   - remote_media: PC が覚える、公開サーバーのメディアライブラリの画像と、最後にそろった説明。この PC の今の説明と比べて、「公開サーバーへ
//     反映する」で送る変更を決める。NULL の項目は、最後にそろった値が分からない。on_server は、公開サーバーにあるか（0 はほかの PC が
//     消した画像。NULL は、まだ確かめていない）。
//   - 接続して使っているサイトの画像は、公開サーバーにあるかを確かめていないものとして入れる。次に取り込んだときに、あれば 1 になり、無ければ
//     行が消える。前の版は、一度も送っていない画像を見分けていなかったため。説明は、送っていない印の無い画像なら、公開サーバーにあったときに
//     最後にそろった値なので残し、印のあった画像では分からない（公開サーバーと違えば尋ねる）。画像ごとの印（local_dirty_meta）は schemaV22
//     からで、その前の版は、どれかの画像が未反映だという印（remote_dirty_settings の media）だけを持つ。これがあれば、どの画像も分からない。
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
    SELECT id, iif(unsent, NULL, alt), iif(unsent, NULL, caption), iif(unsent, NULL, ai_tags)
    FROM (SELECT id, alt, caption, ai_tags,
        local_dirty_meta OR EXISTS (SELECT 1 FROM settings WHERE key = 'remote_dirty_settings') AS unsent FROM media)
    WHERE EXISTS (SELECT 1 FROM settings WHERE key = 'remote_server_url' AND value <> '');
ALTER TABLE media DROP COLUMN local_dirty_meta;
DELETE FROM settings WHERE key = 'remote_dirty_settings';
`
