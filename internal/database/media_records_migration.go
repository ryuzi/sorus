package database

// schemaV26 は、画像の説明（代替テキスト・キャプション・タグ）を PC と公開サーバーの間でそろえるための表を足す
// （internal/server/media_descriptions.go）。
//
//   - remote_media: PC が覚える、公開サーバーのメディアライブラリの画像と、最後に受け取った説明。この PC の今の説明と比べて、「公開サーバーへ
//     反映する」で送る変更を決める。NULL の項目は、最後に受け取った値が分からない。on_server は、公開サーバーにあるか（0 はほかの PC が
//     消した画像。NULL は、まだ確かめていない）。
//   - 今ある画像は、つないだばかりの PC と同じく、分からないものとして入れる（server.resetRemoteMedia）。前の版で説明を変えて、まだ送って
//     いない画像（local_dirty_meta）だけは、説明を空から変えたものとし、取り込みで消えないようにする。
const schemaV26 = `
CREATE TABLE remote_media (
    media_id  TEXT PRIMARY KEY,
    alt       TEXT,
    caption   TEXT,
    ai_tags   TEXT,
    on_server INTEGER
);
INSERT INTO remote_media (media_id, alt, caption, ai_tags)
    SELECT id, iif(local_dirty_meta, '', NULL), iif(local_dirty_meta, '', NULL), iif(local_dirty_meta, '', NULL) FROM media;
ALTER TABLE media DROP COLUMN local_dirty_meta;
`
