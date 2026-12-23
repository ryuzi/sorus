package database

// schemaV25 は、サイトの設定を PC と公開サーバーの間で項目ごとにそろえるための表を足す（internal/server/remote_settings.go）。
//
//   - remote_settings: PC が覚える、公開サーバーと最後にそろった値（settings と同じキーごと）。この PC の今の値と比べて、
//     「公開サーバーへ反映する」で送る変更を決める。行が無い項目は、最後にそろった値が分からず、公開サーバーと違えば尋ねる。
//   - 前の版の未反映の印（remote_dirty_settings の general・theme・structure）が無くても、公開サーバーと同じとは限らない。ほかの PC の
//     反映で公開サーバーの値が変わっても、この PC には届かず、印も付かなかった。そこで、つないだばかりの PC と同じく、記録を入れない。
//     入れるのは、前の版が公開サーバーから受け取ったと分かる値（「はじめに」での参加のとき）だけ。基本設定・「ほかのサイトやアプリで
//     使う」の画面は、保存すると、受け取らない項目（analytics_dashboard_url・external_preview_url）の行も必ず書く。その行が無いのに、
//     受け取ると必ず書く show_author の行があれば、その画面の値は受け取ったままで、この PC のだれも決めていない。
//   - 独自テーマのファイルの中身は SQL では比べられず、尋ねても名前は同じに見える。印の無いテーマは、中身の分からない記録（ID の後に @）を
//     入れ、公開サーバーのテーマが同じ ID なら、同じテーマとみなす（server.sameSetting）。
//   - 比べれば分かるようになった印は消す（画像の説明は schemaV26）。前の版が反映したときに残した公開サーバーの状態（remote_ai_state）も、
//     この版で比べた記録と見分けられるよう消す（server.unsentKinds）。読めない形の印は、すべての種類の印として扱う。
//   - だれも設定していないのに前の版が書いた行を消す。残すと、公開サーバーと違うだけで、変えていないのに未反映になり、尋ねてしまう。利用者が
//     決めた値なら公開サーバーにも行があり、次の取り込みで戻る。接続していないサイトと、印のあった種類では見分けられないため、変えない。
//     既定の値（v25_unmarked の initial。サイトの設定のすべての項目を並べる）と空の行: 画面は、変えていない欄も既定の値や空で保存し、公開
//     サーバーからの取り込みと「はじめに」も既定の値を書いていた。トップに出すページを選んだサイトの構成は、選んだページと組なので残す。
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
INSERT INTO remote_settings (key, value) SELECT key, value FROM settings
    WHERE (key IN ('site_name', 'site_name_en', 'site_description', 'site_description_en', 'copyright', 'analytics_tag', 'base_url',
            'show_author', 'multilingual_enabled', 'og_image_design')
        OR key IN ('deploy_hook_url', 'external_site_url') AND NOT EXISTS (SELECT 1 FROM settings WHERE key = 'external_preview_url'))
    AND EXISTS (SELECT 1 FROM settings WHERE key = 'show_author')
    AND NOT EXISTS (SELECT 1 FROM settings WHERE key = 'analytics_dashboard_url')
    AND EXISTS (SELECT 1 FROM settings WHERE key = 'remote_server_url' AND value <> '');
CREATE TABLE v25_unmarked AS
    WITH items(key, kind, initial) AS (VALUES ('site_name', 'general', 'SORUS'), ('site_name_en', 'general', ''),
        ('site_description', 'general', ''), ('site_description_en', 'general', ''), ('copyright', 'general', ''),
        ('analytics_tag', 'general', ''), ('base_url', 'general', ''), ('show_author', 'general', '0'),
        ('multilingual_enabled', 'general', iif(EXISTS (SELECT 1 FROM articles WHERE lang = 'en' AND status <> 'deleted'), '1', '0')),
        ('favicon_url', 'general', ''), ('site_og_image', 'general', ''), ('og_image_design', 'general', 'clean'),
        ('ai_enabled', 'general', '1'), ('deploy_hook_url', 'general', ''), ('external_site_url', 'general', ''),
        ('theme', 'theme', ''), ('show_front_card_images', 'theme', 'false'), ('show_article_card_images', 'theme', 'true'),
        ('show_related_card_images', 'theme', 'true'), ('site_menu', 'structure', '[]'), ('site_footer_menu', 'structure', '[]'),
        ('front_page', 'structure', ''), ('front_sections', 'structure',
            iif(EXISTS (SELECT 1 FROM settings WHERE key = 'front_page' AND value <> ''), '', '[{"type":"article_list"}]')))
    SELECT key, initial FROM items WHERE EXISTS (SELECT 1 FROM settings WHERE key = 'remote_server_url' AND value <> '')
        AND NOT EXISTS (SELECT 1 FROM settings WHERE key = 'remote_dirty_settings' AND value LIKE '%"' || items.kind || '"%');
DELETE FROM settings WHERE key IN ('remote_dirty_settings', 'remote_ai_state');
DELETE FROM settings WHERE key IN (SELECT key FROM v25_unmarked WHERE settings.value COLLATE NOCASE IN ('', initial))
    OR key = 'front_sections' AND value = '[]' AND key IN (SELECT key FROM v25_unmarked) AND EXISTS (SELECT 1 FROM remote_settings);
DELETE FROM settings WHERE key IN (SELECT key FROM v25_unmarked) AND (key = 'site_name' OR key = 'front_sections' AND value = '[]')
    AND EXISTS (SELECT 1 FROM settings name JOIN settings url ON url.key = 'remote_server_url' WHERE name.key = 'site_name'
        AND instr(replace(replace(url.value, 'https://', ''), 'http://', '') || ':', name.value || ':') = 1);
DELETE FROM remote_settings WHERE key NOT IN (SELECT key FROM settings);
INSERT INTO remote_settings (key, value) SELECT key, value || '@' FROM settings
    WHERE key = 'theme' AND key IN (SELECT key FROM v25_unmarked);
DROP TABLE v25_unmarked;
`
