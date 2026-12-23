package server

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/i18n"
)

// カテゴリの同期のうち、PC と公開サーバーの両方が使う処理。
//
//   - 作成は記事と一緒に届く（ensureCategory）。受け取る側は、同じスラッグのカテゴリがあれば内容を変えない。
//   - 変更と消去は、管理者の「公開サーバーへ反映する」で届く（applyCategoryChanges）。この PC で変えたものだけを送る。
//
// PC が覚える記録と、何が未反映かは remote_categories.go。

// dbConn は、読み書きの両方に使う DB・トランザクション・接続（*sqlx.DB・*sqlx.Tx・*sqlx.Conn）。
type dbConn interface {
	sqlx.QueryerContext
	sqlx.ExecerContext
}

const categoryColumns = `slug, name, description, name_en, description_en`

// uniqueCategoryName は、名前が別のスラッグのカテゴリに使われているときに付ける名前「名前 (スラッグ)」を返す。
func uniqueCategoryName(name, slug string) string { return name + " (" + slug + ")" }

// ensureCategory はスラッグ in.Slug のカテゴリの ID を返す。無ければ in の内容で作る。あれば内容は変えない。名前が別のスラッグに
// 使われていれば「名前 (スラッグ)」で作る。
func ensureCategory(ctx context.Context, q dbConn, in SyncCategory) (int64, error) {
	var id int64
	err := sqlx.GetContext(ctx, q, &id, `SELECT id FROM categories WHERE slug = ?`, in.Slug)
	if !errors.Is(err, sql.ErrNoRows) {
		return id, err
	}
	for _, name := range []string{in.Name, uniqueCategoryName(in.Name, in.Slug)} {
		err = sqlx.GetContext(ctx, q, &id, `INSERT INTO categories (`+categoryColumns+`) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT DO NOTHING RETURNING id`, in.Slug, name, in.Description, in.NameEn, in.DescriptionEn)
		if !errors.Is(err, sql.ErrNoRows) {
			break
		}
	}
	if err != nil {
		return 0, fmt.Errorf("server: create category %s: %w", in.Slug, err)
	}
	return id, nil
}

// defaultCategoryID は、カテゴリの決まらない記事と、消したカテゴリの記事を入れる未分類の ID を返す。未分類が無ければ、ID が最小の
// カテゴリ。
func defaultCategoryID(ctx context.Context, q sqlx.QueryerContext) (int64, error) {
	var id int64
	err := sqlx.GetContext(ctx, q, &id, `SELECT id FROM categories ORDER BY slug = 'uncategorized' DESC, id LIMIT 1`)
	if err != nil {
		return 0, fmt.Errorf("server: default category: %w", err)
	}
	return id, nil
}

// removeCategory はカテゴリ id を消し、記事を into へ移す。記事の版を進め、消す前に開いた編集画面からの保存（SaveIfUnchanged）を
// 古い保存として断る。更新日時は変えない（ゴミ箱の保存期限の起点のため。カテゴリの名前を変えたときも記事の更新日時は変わらない）。
func removeCategory(ctx context.Context, q sqlx.ExecerContext, id, into int64) error {
	if _, err := q.ExecContext(ctx, `UPDATE articles SET category_id = ?, version = version + 1 WHERE category_id = ?`, into, id); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `DELETE FROM categories WHERE id = ?`, id)
	return err
}

// invalidCategoryError は、カテゴリ name を理由 reasons（i18n のキー category_err_*）で使えないこと。
type invalidCategoryError struct {
	name    string
	reasons []string
}

func (e *invalidCategoryError) Error() string {
	return fmt.Sprintf("category %q: %v", e.name, e.reasons)
}

// text は使えない理由を lang の文にする。
func (e *invalidCategoryError) text(lang string) string {
	text := i18n.Translate(lang, "remote_category_invalid", e.name)
	for _, key := range e.reasons {
		if i18n.Has(key) {
			text = joinPushNote(lang, text, i18n.Translate(lang, key))
		}
	}
	return text
}

// syncCategoryError は err が invalidCategoryError なら同期 API の 422 にする。それ以外はそのまま返す。
func syncCategoryError(err error) error {
	var invalid *invalidCategoryError
	if !errors.As(err, &invalid) {
		return err
	}
	return echo.NewHTTPError(http.StatusUnprocessableEntity, map[string]any{
		"message": invalid.text(string(i18n.JA)), "code": SyncCategoryInvalidCode,
		"category": invalid.name, "reasons": invalid.reasons,
	})
}

func validateSyncCategory(c SyncCategory) error {
	if reasons := validateCategoryForm(c); len(reasons) > 0 {
		return &invalidCategoryError{name: cmp.Or(c.Name, c.Slug), reasons: reasons}
	}
	return nil
}

// upsertCategories は changes（消去を除く）のとおりにカテゴリを変え、無ければ作る。
//
// 変える相手は、変更ごとに「前のスラッグ（FormerSlug）のカテゴリ、無ければ新しいスラッグのカテゴリ」。前のスラッグと新しいスラッグの
// 両方があれば（先に記事が届いて作られた場合など）、記事をまとめて1つにする。同じ変更をもう一度受け取っても（応答が PC に届かなかった
// とき）同じ結果になるよう、もう変更の後の内容になっているカテゴリを先に見分ける。名前やスラッグの入れ替えで一意制約に当たらない
// よう、変えるカテゴリをいったん使われない値にしてから書く。
//
// 名前が changes に無いカテゴリに使われていれば、rename が true なら「名前 (スラッグ)」にし、false なら invalidCategoryError を返す。
func upsertCategories(ctx context.Context, q dbConn, changes []SyncCategoryChange, rename bool) error {
	var rows []*managedCategory
	if err := sqlx.SelectContext(ctx, q, &rows, `SELECT id, `+categoryColumns+` FROM categories`); err != nil {
		return err
	}
	bySlug := make(map[string]*managedCategory, len(rows))
	for _, r := range rows {
		bySlug[r.Slug] = r
	}
	targets := make([]*managedCategory, len(changes))
	taken := make(map[*managedCategory]bool) // 変更の相手に決まったカテゴリ。
	claim := func(i int, r *managedCategory) {
		targets[i], taken[r] = r, true
	}
	// merge は変更の相手 targets[i] に、同じカテゴリになる from の記事をまとめる。未分類は消さずに残す。
	merge := func(i int, from *managedCategory) error {
		into := targets[i]
		if isUncategorized(*from) && !isUncategorized(*into) {
			into, from = from, into
		}
		claim(i, into)
		delete(bySlug, from.Slug)
		rows = slices.DeleteFunc(rows, func(r *managedCategory) bool { return r == from })
		return removeCategory(ctx, q, from.ID, into.ID)
	}
	for i, ch := range changes {
		if r := bySlug[ch.Slug]; r != nil && r.SyncCategory == ch.SyncCategory {
			claim(i, r)
		}
	}
	for _, slugOf := range []func(SyncCategoryChange) string{
		func(ch SyncCategoryChange) string { return ch.FormerSlug },
		func(ch SyncCategoryChange) string { return ch.Slug },
	} {
		for i, ch := range changes {
			r := bySlug[slugOf(ch)]
			if r == nil || taken[r] {
				continue
			}
			if targets[i] == nil {
				claim(i, r)
			} else if err := merge(i, r); err != nil {
				return err
			}
		}
	}
	names := make(map[string]bool)
	for _, r := range rows {
		if !taken[r] {
			names[r.Name] = true
		}
	}
	for i := range changes {
		c := &changes[i].SyncCategory
		if names[c.Name] {
			if !rename {
				return &invalidCategoryError{name: c.Name, reasons: []string{"remote_category_name_taken"}}
			}
			c.Name = uniqueCategoryName(c.Name, c.Slug)
		}
		names[c.Name] = true
	}
	for i, r := range targets {
		if r == nil || r.SyncCategory == changes[i].SyncCategory {
			continue
		}
		if _, err := q.ExecContext(ctx, `UPDATE categories SET name = char(0) || id, slug = char(0) || id WHERE id = ?`, r.ID); err != nil {
			return err
		}
	}
	for i, ch := range changes {
		var err error
		if r := targets[i]; r == nil {
			_, err = q.ExecContext(ctx, `INSERT INTO categories (`+categoryColumns+`) VALUES (?, ?, ?, ?, ?)`,
				ch.Slug, ch.Name, ch.Description, ch.NameEn, ch.DescriptionEn)
		} else if r.SyncCategory != ch.SyncCategory {
			err = updateCategory(ctx, q, r.ID, ch.SyncCategory)
		}
		if err != nil {
			return fmt.Errorf("server: save category %s: %w", ch.Slug, err)
		}
	}
	return nil
}

func updateCategory(ctx context.Context, q sqlx.ExecerContext, id int64, c SyncCategory) error {
	_, err := q.ExecContext(ctx, `UPDATE categories SET slug = ?, name = ?, description = ?, name_en = ?, description_en = ? WHERE id = ?`,
		c.Slug, c.Name, c.Description, c.NameEn, c.DescriptionEn, id)
	return err
}

// --- 公開サーバー（受け取る側） ---

// syncArticleCategory は、記事と一緒に届いたカテゴリ（スラッグ slug と内容 content）の ID を返し、公開サーバーに無ければ作る。
// slug が空なら 0。記事を保存するトランザクション q の中で呼ぶ（記事を保存できなければ、カテゴリも残らない）。
func syncArticleCategory(ctx context.Context, q dbConn, slug string, content *SyncCategory) (int64, error) {
	if slug == "" {
		return 0, nil
	}
	c := SyncCategory{Name: slug}
	if content != nil {
		c = *content
	}
	c.Slug = slug
	var exists bool
	if err := sqlx.GetContext(ctx, q, &exists, `SELECT EXISTS (SELECT 1 FROM categories WHERE slug = ?)`, slug); err != nil {
		return 0, err
	}
	if !exists {
		if err := validateSyncCategory(c); err != nil {
			return 0, syncCategoryError(err)
		}
	}
	return ensureCategory(ctx, q, c)
}

// validateCategoryChanges は sync_settings のカテゴリの変更を、管理画面のカテゴリ設定と同じ決まりで検査する。
func validateCategoryChanges(changes []SyncCategoryChange) error {
	slugs, names := make(map[string]bool), make(map[string]bool)
	for _, ch := range changes {
		if ch.Deleted {
			continue
		}
		err := validateSyncCategory(ch.SyncCategory)
		switch {
		case err != nil:
		case slugs[ch.Slug]:
			err = &invalidCategoryError{name: ch.Name, reasons: []string{"category_err_slug_taken"}}
		case names[ch.Name]:
			err = &invalidCategoryError{name: ch.Name, reasons: []string{"category_err_name_taken"}}
		}
		if err != nil {
			return syncCategoryError(err)
		}
		slugs[ch.Slug], names[ch.Name] = true, true
	}
	return nil
}

// applyCategoryChanges は PC の反映で届いたカテゴリの変更を適用し、印の変わった記事を返す。消去を先に行う（PC で消して同じスラッグで
// 作り直したカテゴリは、新しいカテゴリになる）。もう無いカテゴリの消去は何もしない。未分類の消去も何もしない（PC は自分の未分類の
// 消去を送らないが、公開サーバーの未分類のスラッグが変わっていると、ほかの PC がふつうのカテゴリとして消すことがある。断ると、その
// PC は二度と反映できなくなる）。
func applyCategoryChanges(ctx context.Context, tx *sqlx.Tx, changes []SyncCategoryChange) ([]SyncFingerprintChange, error) {
	fallback, err := defaultCategoryID(ctx, tx)
	if err != nil {
		return nil, err
	}
	var upserts []SyncCategoryChange
	for _, ch := range changes {
		if !ch.Deleted {
			upserts = append(upserts, ch)
			continue
		}
		var cat managedCategory
		err := tx.GetContext(ctx, &cat, `SELECT id, `+categoryColumns+` FROM categories WHERE slug = ?`, ch.Slug)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (cat.ID == fallback || isUncategorized(cat)) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := removeCategory(ctx, tx, cat.ID, fallback); err != nil {
			return nil, err
		}
	}
	if err := upsertCategories(ctx, tx, upserts, false); err != nil {
		return nil, err
	}
	return categoryFingerprintChanges(ctx, tx, changes)
}

// categoryFingerprintChanges は、適用した変更 changes で記事のカテゴリのスラッグが変わったために変わった、記事の印の前と後を返す。
// いまの記事の印を前のスラッグで計算し直すため、同じ変更を受け取り直しても（応答が PC に届かなかったとき）同じ答えになる。
func categoryFingerprintChanges(ctx context.Context, tx *sqlx.Tx, changes []SyncCategoryChange) ([]SyncFingerprintChange, error) {
	out := []SyncFingerprintChange{}
	for _, ch := range changes {
		former, where, args := ch.FormerSlug, `c.slug = ?`, []any{ch.Slug}
		if ch.Deleted {
			// 消したカテゴリの記事は未分類にある。
			id, err := defaultCategoryID(ctx, tx)
			if err != nil {
				return nil, err
			}
			former, where, args = ch.Slug, `c.id = ?`, []any{id}
		}
		if former == "" {
			continue
		}
		var articles []SyncPendingArticle
		if err := tx.SelectContext(ctx, &articles, syncPendingSelect+`WHERE `+where, args...); err != nil {
			return nil, err
		}
		for _, p := range articles {
			to := p.fingerprint()
			p.Category = former
			if from := p.fingerprint(); from != to {
				out = append(out, SyncFingerprintChange{ID: p.ID, From: from, To: to})
			}
		}
	}
	return out, nil
}

// formerCategorySlugs は、変更 changes のうちスラッグを変えたものの、前のスラッグから新しいスラッグへの対応。
func formerCategorySlugs(changes []SyncCategoryChange) map[string]string {
	renames := make(map[string]string)
	for _, ch := range changes {
		if !ch.Deleted && ch.FormerSlug != "" && ch.FormerSlug != ch.Slug {
			renames[ch.FormerSlug] = ch.Slug
		}
	}
	return renames
}
