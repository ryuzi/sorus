package database

// schemaV25 は、サイトの設定を PC と公開サーバーの間で項目ごとにそろえるための表を足す（internal/server/remote_settings.go）。
//
//   - remote_settings: PC が覚える、公開サーバーと最後にそろった値（settings と同じキーごと）。この PC の今の値と比べて、
//     「公開サーバーへ反映する」で送る変更を決める。行が無い項目は、最後にそろった値が分からず、公開サーバーと違えば尋ねる。
//     前の版の行が、だれかの決めた値か、触っていない初期値かは記録が無く、推し量らない。どの項目も、分からないものとして始める。
//   - 比べれば分かるようになった、前の版の未反映の印（remote_dirty_settings。画像の説明は schemaV26）と、使わなくなった公開サーバーの
//     AI 機能の記録（remote_ai_state・remote_revoke_mcp_pending）は消す。
//   - schemaV5 が入れたまま、だれも選んでいないテーマ（最初の利用者を作るまでに書かれた blog）を消す。残すと、公開サーバーのテーマを
//     だれかが決めたことになり、初めて反映する人に、どちらにするかを尋ねてしまう。
const schemaV25 = `
CREATE TABLE remote_settings (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
DELETE FROM settings WHERE key = 'theme' AND value = 'blog'
    AND NOT EXISTS (SELECT 1 FROM users WHERE julianday(users.created_at) < julianday(settings.updated_at));
DELETE FROM settings WHERE key IN ('remote_dirty_settings', 'remote_ai_state', 'remote_revoke_mcp_pending');
`
