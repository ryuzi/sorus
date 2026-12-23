package database

// schemaV25 は、サイトの設定を PC と公開サーバーの間で項目ごとにそろえるための表を足す（internal/server/remote_settings.go）。
//
//   - remote_settings: PC が覚える、公開サーバーと最後にそろった値（settings と同じキーごと）。この PC の今の値と比べて、
//     「公開サーバーへ反映する」で送る変更を決める。行が無い項目は、最後にそろった値が分からない。
//   - 接続して使っているサイトでは、前の版の未反映の印（remote_dirty_settings の general・theme・structure）が無かった種類の項目を、
//     今の値でそろっているものとして入れる（次に公開サーバーの値を取り込む）。印のあった種類は入れない（違えば尋ねる）。独自テーマの
//     値は ID だけになり、ファイルの中身を問わず同じとみなす（server.sameSetting）。読めない形の印は、すべての種類の印として扱う。
//     Favicon は前の版では送っておらず、印も無かったため入れない。印は画像（media）だけを残す。
//   - schemaV5 が入れたまま、だれも選んでいないテーマ（最初の利用者を作るまでに書かれた blog）を消す。どのサイトでも一度も設定していない
//     項目には行が無い、という決まりにそろえる（行があれば、公開サーバーでだれかが決めた値として扱う）。
const schemaV25 = `
CREATE TABLE remote_settings (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);
DELETE FROM settings WHERE key = 'theme' AND value = 'blog'
    AND NOT EXISTS (SELECT 1 FROM users WHERE julianday(users.created_at) < julianday(settings.updated_at));
UPDATE settings SET value = '["general","theme","structure","media"]' WHERE key = 'remote_dirty_settings' AND value <> ''
    AND iif(json_valid(value), json_type(value), '') <> 'array';
INSERT INTO remote_settings (key, value)
    SELECT s.key, s.value FROM settings s JOIN (
        SELECT 'site_name' AS key, 'general' AS kind UNION ALL SELECT 'site_name_en', 'general'
        UNION ALL SELECT 'site_description', 'general' UNION ALL SELECT 'site_description_en', 'general'
        UNION ALL SELECT 'copyright', 'general' UNION ALL SELECT 'analytics_tag', 'general'
        UNION ALL SELECT 'base_url', 'general' UNION ALL SELECT 'show_author', 'general'
        UNION ALL SELECT 'multilingual_enabled', 'general' UNION ALL SELECT 'og_image_design', 'general'
        UNION ALL SELECT 'site_og_image', 'general' UNION ALL SELECT 'ai_enabled', 'general'
        UNION ALL SELECT 'deploy_hook_url', 'general' UNION ALL SELECT 'external_site_url', 'general'
        UNION ALL SELECT 'theme', 'theme' UNION ALL SELECT 'show_front_card_images', 'theme'
        UNION ALL SELECT 'show_article_card_images', 'theme' UNION ALL SELECT 'show_related_card_images', 'theme'
        UNION ALL SELECT 'site_menu', 'structure' UNION ALL SELECT 'site_footer_menu', 'structure'
        UNION ALL SELECT 'front_page', 'structure' UNION ALL SELECT 'front_sections', 'structure'
    ) items ON items.key = s.key
    WHERE EXISTS (SELECT 1 FROM settings WHERE key = 'remote_server_url' AND value <> '')
      AND NOT EXISTS (SELECT 1 FROM settings WHERE key = 'remote_dirty_settings' AND value LIKE '%"' || items.kind || '"%');
UPDATE settings SET value = '["media"]' WHERE key = 'remote_dirty_settings' AND value LIKE '%"media"%';
DELETE FROM settings WHERE key = 'remote_dirty_settings' AND value <> '["media"]';
`
