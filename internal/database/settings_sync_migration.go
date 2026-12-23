package database

// schemaV25 は、サイトの設定を PC と公開サーバーの間で項目ごとにそろえるための表を足す（internal/server/remote_settings.go）。
//
//   - remote_settings: PC が覚える、公開サーバーと最後にそろった値（settings と同じキーごと）。この PC の今の値と比べて、
//     「公開サーバーへ反映する」で送る変更を決める。行が無い項目は、最後にそろった値が分からない。
//   - 接続して使っているサイトでは、前の版の未反映の印（remote_dirty_settings の general・theme・structure）が無かった種類の項目を、
//     今の値でそろっているものとして入れる（次に公開サーバーの値を取り込む）。印のあった種類は入れない（違えば尋ねる）。独自テーマの
//     値は ID だけになり、ファイルの中身を問わず同じとみなす（server.sameSetting）。読めない形の印は、すべての種類の印として扱う。
//     Favicon は前の版では送っておらず、印も無かったため入れない。比べれば分かるようになった印は消す（画像の印は schemaV22 で画像ごとの
//     印に移してある）。
//   - 入れた項目のうち、だれも設定していないのに前の版が書いた行を消す。残すと、公開サーバーには行が無いため、変えていないのに未反映になる。
//     利用者が決めた値なら公開サーバーにも行があり、次の取り込みで戻る。接続していないサイトと、印のあった種類では見分けられないため、変えない。
//     空の行と、既定の値と同じ行: 基本設定の画面は入力しなかった欄を空で、公開サーバーからの取り込みと「はじめに」は既定の値を書いていた。
//     サイト名とトップの構成: 招待コードで始めた PC の「はじめに」は、公開サーバーのホスト名と、空の構成を書いていた。
//   - remote_categories: 最後にそろった値が分からない項目を NULL にする（作り直す。前は空文字で、空にした項目と見分けられなかった）。
//     空のままの記録のうち、この PC に内容がある項目は、分からないものとして残す。「未分類」の記録は初めの内容（schemaV24）なので変えない。
//   - schemaV5 が入れたまま、だれも選んでいないテーマ（最初の利用者を作るまでに書かれた blog）を消す。一度も設定していない項目には行が
//     無い、という決まりに、どのサイトもそろえる（行があれば、公開サーバーでだれかが決めた値として扱う）。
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
UPDATE settings SET value = '["general","theme","structure"]' WHERE key = 'remote_dirty_settings' AND value <> ''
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
DELETE FROM settings WHERE key = 'remote_dirty_settings';
DELETE FROM settings WHERE key IN (SELECT key FROM remote_settings) AND (value = ''
    OR (key, value) IN (VALUES ('show_author', '0'), ('og_image_design', 'clean'), ('site_menu', '[]'), ('site_footer_menu', '[]'))
    OR key = 'multilingual_enabled' AND value = iif(EXISTS (SELECT 1 FROM articles WHERE lang = 'en' AND status <> 'deleted'), '1', '0')
    OR key = 'front_sections' AND value = '[{"type":"article_list"}]'
        AND NOT EXISTS (SELECT 1 FROM settings WHERE key = 'front_page' AND value <> ''));
DELETE FROM settings WHERE key IN (SELECT key FROM remote_settings) AND (key = 'site_name' OR key = 'front_sections' AND value = '[]')
    AND EXISTS (SELECT 1 FROM settings name JOIN settings url ON url.key = 'remote_server_url' WHERE name.key = 'site_name'
        AND instr(replace(replace(url.value, 'https://', ''), 'http://', '') || ':', name.value || ':') = 1);
DELETE FROM remote_settings WHERE key NOT IN (SELECT key FROM settings);
`
