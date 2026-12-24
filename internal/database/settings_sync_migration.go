package database

// schemaV25 は、サイトの設定を PC と公開サーバーの間で項目ごとにそろえるための表を足す（internal/server/remote_settings.go）。
//
//   - remote_settings: PC が覚える、公開サーバーと最後にそろった値（settings と同じキーごと）。この PC の今の値と比べて、
//     「公開サーバーへ反映する」で送る変更を決める。行が無い項目は、最後にそろった値が分からず、公開サーバーと違えば尋ねる。
//     前の版の行が、だれかの決めた値か、触っていない初期値かは記録が無く、推し量らない。どの項目も、分からないものとして始める。
//   - 比べれば分かるようになった、前の版の未反映の印（remote_dirty_settings。画像の説明は schemaV26）と、使わなくなった公開サーバーの
//     AI 機能の記録（remote_ai_state・remote_revoke_mcp_pending）は消す。
//   - remote_categories: 最後にそろった値が分からない項目を NULL にする（作り直す。前は空文字で、空にした項目と見分けられなかった）。
//     空のままの記録のうち、この PC に内容がある項目は、分からないものとして残す。「未分類」の記録は初めの内容（schemaV24）なので変えない。
//   - schemaV5 が入れたまま、だれも選んでいないテーマ（最初の利用者を作るまでに書かれた blog）を消す。残すと、公開サーバーのテーマを
//     だれかが決めたことになり、初めて反映する人に、どちらにするかを尋ねてしまう。
const schemaV25 = `
CREATE TABLE remote_settings (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
ALTER TABLE remote_categories RENAME TO remote_categories_v24;
CREATE TABLE remote_categories (
    uid            TEXT PRIMARY KEY,
    slug           TEXT,
    name           TEXT,
    description    TEXT,
    name_en        TEXT,
    description_en TEXT
);
INSERT INTO remote_categories (uid, slug, name, description, name_en, description_en)
    SELECT r.uid, NULLIF(r.slug, ''), NULLIF(r.name, ''),
        iif(r.uid <> 'uncategorized' AND r.description = '' AND c.description <> '', NULL, r.description),
        iif(r.uid <> 'uncategorized' AND r.name_en = '' AND c.name_en <> '', NULL, r.name_en),
        iif(r.uid <> 'uncategorized' AND r.description_en = '' AND c.description_en <> '', NULL, r.description_en)
    FROM remote_categories_v24 r LEFT JOIN categories c ON c.uid = r.uid;
DROP TABLE remote_categories_v24;
DELETE FROM settings WHERE key = 'theme' AND value = 'blog'
    AND NOT EXISTS (SELECT 1 FROM users WHERE julianday(users.created_at) < julianday(settings.updated_at));
DELETE FROM settings WHERE key IN ('remote_dirty_settings', 'remote_ai_state', 'remote_revoke_mcp_pending');
`
