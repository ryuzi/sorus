package database

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// schemaV24 は、カテゴリを PC と公開サーバーの間で同じものと見分けるための列と表を足す（internal/server/category_sync.go）。
//
//   - categories.uid: 変わらない ID。PC と公開サーバーで同じ値を持ち、名前やスラッグを変えても同じカテゴリと分かる。連番の id は
//     DB ごとに違い、バックアップに戻すと別のカテゴリに使い回されるため使わない。値を付けずに足した行にはトリガーが入れる
//     （未分類はどの DB でも uncategorized、ほかは一意の値）。前からあるカテゴリはスラッグを ID にする（PC と公開サーバーは
//     スラッグで見分けていたので両方で同じ値になり、保存済みの記事の指紋も変わらない）。前からある未分類は、前の版の決まり
//     （スラッグが uncategorized のもの、無ければ id が 1 のもの）で選ぶ。
//   - deleted_categories: 消したカテゴリの ID。公開サーバーは、消したカテゴリを、まだ届いていない・バックアップに戻して無くなった
//     カテゴリと見分ける。未分類のスラッグを変えていた DB では、そのスラッグも入れる。そのスラッグのカテゴリの記事として同期して
//     いた相手には、カテゴリを消して記事を未分類へ移したのと同じだから。
//   - remote_categories: PC が覚える、公開サーバーにあると分かっているカテゴリと、そのときの内容。この PC のカテゴリと比べて、
//     「公開サーバーへ反映する」で送る変更を決める（internal/server/remote_categories.go）。公開サーバーに接続していなければ空。
//     接続して使っているサイトでは、どの公開サーバーにも初めからある「未分類」だけを入れる（接続したときと同じ。
//     server.resetRemoteCategories）。
//
// 記事一覧の article_tag と、スラッグを変えていた未分類の記事の指紋は、migrateCategorySync（migrationHooks）で一度だけ直す。
const schemaV24 = `
ALTER TABLE categories ADD COLUMN uid TEXT NOT NULL DEFAULT '';
UPDATE categories SET uid = slug;
UPDATE categories SET uid = 'uncategorized' WHERE id = 1 AND NOT EXISTS (SELECT 1 FROM categories WHERE slug = 'uncategorized');
CREATE UNIQUE INDEX idx_categories_uid ON categories(uid);
CREATE TRIGGER categories_uid AFTER INSERT ON categories WHEN NEW.uid = ''
BEGIN
    UPDATE categories SET uid = CASE
        WHEN slug = 'uncategorized' AND NOT EXISTS (SELECT 1 FROM categories WHERE uid = 'uncategorized') THEN 'uncategorized'
        ELSE lower(hex(randomblob(16))) END
    WHERE id = NEW.id;
END;
CREATE TABLE deleted_categories (uid TEXT PRIMARY KEY);
INSERT INTO deleted_categories (uid) SELECT slug FROM categories WHERE uid = 'uncategorized' AND slug <> uid;
CREATE TABLE remote_categories (
    uid            TEXT PRIMARY KEY,
    slug           TEXT NOT NULL,
    name           TEXT NOT NULL,
    description    TEXT NOT NULL DEFAULT '',
    name_en        TEXT NOT NULL DEFAULT '',
    description_en TEXT NOT NULL DEFAULT ''
);
INSERT INTO remote_categories (uid, slug, name, name_en)
    SELECT uid, 'uncategorized', '未分類', 'Uncategorized' FROM categories
    WHERE uid = 'uncategorized' AND EXISTS (SELECT 1 FROM settings WHERE key = 'remote_server_url' AND value <> '');
`

// migrateCategorySync は schemaV24 のうち、SQL だけでは書けないデータの移行を行う。
func migrateCategorySync(ctx context.Context, conn *sqlx.Conn) error {
	if err := articleTagNamesToSlugs(ctx, conn); err != nil {
		return err
	}
	return rebaseDefaultCategoryArticles(ctx, conn)
}

// syncArticleV24 は、この版の時点で PC と公開サーバーが送り合う記事（server.SyncArticle）。その JSON の SHA-256 が記事の指紋なので、
// 項目・順序・名前は当時のまま変えない。
type syncArticleV24 struct {
	ID                 string     `db:"id" json:"id,omitempty"`
	Title              string     `db:"title" json:"title"`
	ContentMarkdown    string     `db:"content_markdown" json:"content_markdown"`
	Excerpt            string     `db:"excerpt" json:"excerpt"`
	Category           string     `db:"category" json:"category,omitempty"`
	Slug               string     `db:"slug" json:"slug,omitempty"`
	FeaturedImageURL   *string    `db:"featured_image_url" json:"featured_image_url,omitempty"`
	Status             string     `db:"status" json:"status,omitempty"`
	PublishedAt        *time.Time `db:"published_at" json:"published_at,omitempty"`
	Kind               string     `db:"kind" json:"kind,omitempty"`
	Lang               string     `db:"lang" json:"lang,omitempty"`
	ParentID           *string    `db:"parent_id" json:"parent_id,omitempty"`
	SortOrder          *int       `db:"sort_order" json:"sort_order,omitempty"`
	TranslationGroupID string     `db:"translation_group_id" json:"translation_group_id,omitempty"`
	SourceArticleID    string     `db:"source_article_id" json:"source_article_id,omitempty"`
	IsOutdated         bool       `db:"is_outdated" json:"is_outdated"`
}

func (a syncArticleV24) fingerprint() (string, error) {
	if a.PublishedAt != nil {
		at := a.PublishedAt.UTC()
		a.PublishedAt = &at
	}
	b, err := json.Marshal(a)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// rebaseDefaultCategoryArticles は、スラッグを変えていた未分類の記事のうち、最後に同期したときのままのものの照合の基準
// （articles.remote_fingerprint）を、カテゴリを ID で表した指紋に直す。前の版でこの基準ができたのは、公開サーバーの未分類も同じ
// スラッグだったとき。直さないと、上げただけで「送っていない変更あり」になる。
func rebaseDefaultCategoryArticles(ctx context.Context, conn *sqlx.Conn) error {
	// 本文をまとめて読むと記事の多いサイトでメモリが足りなくなるので、ID だけを先に読み、記事は1件ずつ読む。
	var ids []string
	if err := conn.SelectContext(ctx, &ids, `SELECT a.id FROM articles a JOIN categories c ON c.id = a.category_id
		WHERE c.uid <> c.slug AND a.remote_fingerprint <> ''`); err != nil {
		return fmt.Errorf("list articles of the default category: %w", err)
	}
	for _, id := range ids {
		if err := rebaseDefaultCategoryArticle(ctx, conn, id); err != nil {
			return fmt.Errorf("rebase article %s: %w", id, err)
		}
	}
	return nil
}

func rebaseDefaultCategoryArticle(ctx context.Context, conn *sqlx.Conn, id string) error {
	var a struct {
		syncArticleV24
		UID      string `db:"uid"`
		Baseline string `db:"remote_fingerprint"`
	}
	if err := conn.GetContext(ctx, &a, `SELECT a.id, a.title, a.content_markdown, a.excerpt, c.slug AS category, a.slug,
			a.featured_image_url, a.status, a.published_at, a.kind, COALESCE(NULLIF(a.lang, ''), 'ja') AS lang,
			COALESCE(a.parent_id, '') AS parent_id, a.sort_order, COALESCE(a.translation_group_id, '') AS translation_group_id,
			COALESCE(a.source_article_id, '') AS source_article_id, a.is_outdated, c.uid, a.remote_fingerprint
		FROM articles a JOIN categories c ON c.id = a.category_id WHERE a.id = ?`, id); err != nil {
		return err
	}
	before, err := a.fingerprint()
	if err != nil {
		return err
	}
	if before != a.Baseline {
		return nil // 送っていない変更がある。基準は、次の同期で公開サーバーが今の版から計算して進める。
	}
	a.Category = a.UID
	after, err := a.fingerprint()
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `UPDATE articles SET remote_fingerprint = ? WHERE id = ?`, after, id)
	return err
}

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
