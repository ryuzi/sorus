package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"
)

// schemaV24 は、公開サーバーにあると分かっているカテゴリの記録 remote_categories を足す。この PC のカテゴリ（categories）と
// 比べて、「公開サーバーへ反映する」で送る変更を決める（internal/server/remote_categories.go）。
//
//   - slug と名前・説明: 最後に送った・受け取ったときの、公開サーバーでの値。
//   - category_id: この PC のカテゴリ。NULL は、この PC で消し、まだ公開サーバーで消していないこと。
//
// 公開サーバーに接続していなければ空。接続して使っているサイトでは、どの公開サーバーにも初めからある「未分類」だけを入れる
// （接続したときと同じ。server.resetRemoteCategories）。ほかのカテゴリは公開サーバーにあるか分からないため記録せず、次の反映で届ける。
//
// article_tag を名前で保存していた記事一覧は articleTagNamesToSlugs（migrationHooks）で一度だけスラッグに直す。
const schemaV24 = `
CREATE TABLE remote_categories (
    slug           TEXT PRIMARY KEY,
    category_id    INTEGER UNIQUE REFERENCES categories(id) ON DELETE SET NULL,
    name           TEXT NOT NULL,
    description    TEXT NOT NULL DEFAULT '',
    name_en        TEXT NOT NULL DEFAULT '',
    description_en TEXT NOT NULL DEFAULT ''
);
INSERT INTO remote_categories (slug, category_id, name, name_en)
    SELECT 'uncategorized', id, '未分類', 'Uncategorized' FROM categories
    WHERE (id = 1 OR slug = 'uncategorized') AND EXISTS (SELECT 1 FROM settings WHERE key = 'remote_server_url' AND value <> '')
    ORDER BY slug = 'uncategorized' DESC, id LIMIT 1;
`

// articleTagNamesToSlugs は、保存済みのトップの構成（front_sections）の article_tag のうち、カテゴリの名前で保存した値をスラッグに
// 直す。スラッグと一致する値とどのカテゴリにも合わない値は変えない。読めない JSON（公開サイトは空として読む）も変えない。
func articleTagNamesToSlugs(ctx context.Context, conn *sqlx.Conn) error {
	var raw string
	err := conn.GetContext(ctx, &raw, `SELECT value FROM settings WHERE key = 'front_sections'`)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load front_sections: %w", err)
	}
	var sections []map[string]any
	if json.Unmarshal([]byte(raw), &sections) != nil {
		return nil
	}
	changed := false
	for _, section := range sections {
		tag, _ := section["article_tag"].(string)
		if tag = strings.TrimSpace(tag); tag == "" {
			continue
		}
		var slug string
		err := conn.GetContext(ctx, &slug, `SELECT slug FROM categories WHERE slug = ? OR name = ? ORDER BY slug = ? DESC LIMIT 1`, tag, tag, tag)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("resolve article_tag %q: %w", tag, err)
		}
		if slug != section["article_tag"] {
			section["article_tag"], changed = slug, true
		}
	}
	if !changed {
		return nil
	}
	next, err := json.Marshal(sections)
	if err != nil {
		return fmt.Errorf("encode front_sections: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE settings SET value = ? WHERE key = 'front_sections'`, string(next)); err != nil {
		return fmt.Errorf("save front_sections: %w", err)
	}
	return nil
}
