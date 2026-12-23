package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/i18n"
)

// カテゴリの同期のうち、PC と公開サーバーの両方が使う処理。
//
// 同じカテゴリかどうかは、PC と公開サーバーで共通の変わらない ID（categories.uid。schemaV24）で決める。記事の指紋にもスラッグでなく
// ID を使うため、名前やスラッグを変えても記事は「変わった」にならない。2台の PC が同じカテゴリを別々に作ったときだけ、同じスラッグの
// ものを1つにする（linkCategories）。
//
//   - 作成は記事と一緒に届く（syncArticleCategory）。公開サーバーにあるカテゴリの内容は変えない。
//   - 変更と消去は、管理者の「公開サーバーへ反映する」で届く（applyCategoryChanges）。この PC で変えたものだけを送る。
//   - 公開サーバーのカテゴリは、参加・定期の同期・反映の応答で PC に届く（syncCategories → alignCategories）。
//
// PC が覚える記録と、何が未反映かは remote_categories.go。

// dbConn は、読み書きの両方に使う DB・トランザクション・接続（*sqlx.DB・*sqlx.Tx・*sqlx.Conn）。
type dbConn interface {
	sqlx.QueryerContext
	sqlx.ExecerContext
}

// defaultCategoryUID は「未分類」の ID。どの sorus でも同じ値で、名前やスラッグを変えても未分類と分かる。
const defaultCategoryUID = "uncategorized"

const categoryColumns = `uid, slug, name, description, name_en, description_en`

func loadCategories(ctx context.Context, q sqlx.QueryerContext) ([]managedCategory, error) {
	var rows []managedCategory
	err := sqlx.SelectContext(ctx, q, &rows, `SELECT id, `+categoryColumns+` FROM categories ORDER BY id`)
	return rows, err
}

// defaultCategoryID は、カテゴリの決まらない記事と、消したカテゴリの記事を入れる未分類の ID を返す。未分類が無ければ、ID が最小の
// カテゴリ。
func defaultCategoryID(ctx context.Context, q sqlx.QueryerContext) (int64, error) {
	var id int64
	err := sqlx.GetContext(ctx, q, &id, `SELECT id FROM categories ORDER BY uid = ? DESC, id LIMIT 1`, defaultCategoryUID)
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
	if _, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO deleted_categories (uid) SELECT uid FROM categories WHERE id = ?`, id); err != nil {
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
	if c.UID == "" || len(c.UID) > maxCategoryUIDBytes {
		return echo.NewHTTPError(http.StatusBadRequest, "カテゴリの ID が正しくありません")
	}
	if reasons := validateCategoryForm(c); len(reasons) > 0 {
		return &invalidCategoryError{name: cmp.Or(c.Name, c.Slug), reasons: reasons}
	}
	return nil
}

// linkCategories は、届いたカテゴリ incoming のそれぞれに当たる rows の番号を返す（無ければ -1）。ID が同じもの、無ければ、同じ
// スラッグのもの（2台の PC が別々に作ったとき・公開サーバーを作り直したとき。incoming のほかのカテゴリと ID が同じものは除く）。
func linkCategories(rows []managedCategory, incoming []SyncCategory) []int {
	uids := make(map[string]bool, len(incoming))
	for _, c := range incoming {
		uids[c.UID] = true
	}
	links := make([]int, len(incoming))
	for i, c := range incoming {
		links[i] = slices.IndexFunc(rows, func(r managedCategory) bool { return r.UID == c.UID })
		if links[i] < 0 {
			links[i] = slices.IndexFunc(rows, func(r managedCategory) bool { return r.Slug == c.Slug && !uids[r.UID] })
		}
	}
	return links
}

// mergeCategory は、c のうち base から変えた項目を残し、ほかの項目と ID を theirs の値にする。
func mergeCategory(c, base, theirs SyncCategory) SyncCategory {
	pick := func(value, base, theirs string) string {
		if value != base {
			return value
		}
		return theirs
	}
	return SyncCategory{
		UID: theirs.UID, Slug: pick(c.Slug, base.Slug, theirs.Slug), Name: pick(c.Name, base.Name, theirs.Name),
		Description: pick(c.Description, base.Description, theirs.Description),
		NameEn:      pick(c.NameEn, base.NameEn, theirs.NameEn), DescriptionEn: pick(c.DescriptionEn, base.DescriptionEn, theirs.DescriptionEn),
	}
}

// categoryEdit は、カテゴリ1件の今の内容 from と書く内容 to。id が 0 なら新しく作り、writeCategories が id を入れる。
type categoryEdit struct {
	id       int64
	from, to SyncCategory
	// public は公開サーバーにある値（無ければ空）。名前・スラッグがほかのカテゴリと重なったら、これと同じ値を残し、まだ公開サーバーに
	// 無い値の方を変える。
	public SyncCategory
}

// writeCategories は edits（すべてのカテゴリ）を書き、スラッグの変わったカテゴリの、前のスラッグから新しいスラッグへの対応を返す。
// 名前やスラッグの入れ替えで一意制約に当たらないよう、変えるカテゴリをいったん使われない値にしてから書く。
func writeCategories(ctx context.Context, q dbConn, edits []categoryEdit) (map[string]string, error) {
	uniqueCategoryValues(edits, func(c *SyncCategory) *string { return &c.Slug }, func(c SyncCategory, n int) string {
		return numberedSlug(c.Slug, n)
	})
	uniqueCategoryValues(edits, func(c *SyncCategory) *string { return &c.Name }, func(c SyncCategory, n int) string {
		if n == 2 {
			return c.Name + " (" + c.Slug + ")"
		}
		return c.Name + " (" + numberedSlug(c.Slug, n) + ")"
	})
	for _, e := range edits {
		if e.id != 0 && e.from != e.to {
			if _, err := q.ExecContext(ctx, `UPDATE categories SET name = char(0) || id, slug = char(0) || id WHERE id = ?`, e.id); err != nil {
				return nil, err
			}
		}
	}
	renames := make(map[string]string)
	for i := range edits {
		e := &edits[i]
		var err error
		switch {
		case e.id == 0:
			err = sqlx.GetContext(ctx, q, &e.id, `INSERT INTO categories (`+categoryColumns+`) VALUES (?, ?, ?, ?, ?, ?) RETURNING id`,
				e.to.UID, e.to.Slug, e.to.Name, e.to.Description, e.to.NameEn, e.to.DescriptionEn)
		case e.from != e.to:
			if _, err = q.ExecContext(ctx, `UPDATE categories SET uid = ? WHERE id = ?`, e.to.UID, e.id); err == nil {
				err = updateCategory(ctx, q, e.id, e.to)
			}
			if e.from.Slug != e.to.Slug {
				renames[e.from.Slug] = e.to.Slug
			}
		}
		if err != nil {
			return nil, fmt.Errorf("server: save category %s: %w", e.to.Slug, err)
		}
	}
	return renames, nil
}

// uniqueCategoryValues は、edits の書く内容の value が重ならないようにする。公開サーバーにある値を先に取り、残りのうち重なるものを
// other(元の内容, 2, 3, …) の最初の空きにする。
func uniqueCategoryValues(edits []categoryEdit, value func(*SyncCategory) *string, other func(c SyncCategory, n int) string) {
	used := make(map[string]bool, len(edits))
	public := func(e *categoryEdit) bool { return *value(&e.to) == *value(&e.public) }
	for i := range edits {
		if public(&edits[i]) {
			used[*value(&edits[i].to)] = true
		}
	}
	for i := range edits {
		e := &edits[i]
		if public(e) {
			continue
		}
		wanted, v := e.to, value(&e.to)
		for n := 2; used[*v]; n++ {
			*v = other(wanted, n)
		}
		used[*v] = true
	}
}

func numberedSlug(slug string, n int) string { return slug + "-" + strconv.Itoa(n) }

// updateCategory はカテゴリ id の内容を c にする（ID の uid は変えない）。
func updateCategory(ctx context.Context, q sqlx.ExecerContext, id int64, c SyncCategory) error {
	_, err := q.ExecContext(ctx, `UPDATE categories SET slug = ?, name = ?, description = ?, name_en = ?, description_en = ? WHERE id = ?`,
		c.Slug, c.Name, c.Description, c.NameEn, c.DescriptionEn, id)
	return err
}

// movedArticles は、カテゴリ deleted（ID）を消して記事が未分類へ移ったために変わった、記事の印の前と後を返す。未分類のどの記事がどの
// カテゴリにあったかは残っていないため、未分類のすべての記事（readable が nil でなければ、true を返すもの）について、それぞれの
// カテゴリにあったときの印を計算する。受け取る側は、前の印が照合の基準と同じ記事だけを進める。
func movedArticles(ctx context.Context, q sqlx.QueryerContext, deleted []string, readable func(*SyncPendingArticle) bool) ([]SyncFingerprintChange, error) {
	if len(deleted) == 0 {
		return nil, nil
	}
	id, err := defaultCategoryID(ctx, q)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryxContext(ctx, syncPendingSelect+`WHERE a.category_id = ?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SyncFingerprintChange
	for rows.Next() {
		var p SyncPendingArticle
		if err := rows.StructScan(&p); err != nil {
			return nil, err
		}
		if readable != nil && !readable(&p) {
			continue
		}
		to := p.fingerprint()
		for _, uid := range deleted {
			p.Category = uid
			out = append(out, SyncFingerprintChange{ID: p.ID, From: p.fingerprint(), To: to})
		}
	}
	return out, rows.Err()
}

// --- 公開サーバー（受け取る側） ---

// maxCategoryUIDBytes は受け取るカテゴリの ID の長さの上限（前からあるカテゴリの ID はスラッグ。schemaV24）。
const maxCategoryUIDBytes = 1000

// syncArticleCategory は、記事と一緒に届いたカテゴリ（ID が uid、内容が content）の ID を返す。公開サーバーにあれば、内容は変えずに
// そのまま使う。消したカテゴリは作り直さず、未分類にする。公開サーバーにまだ無ければ content で作る。記事を保存するトランザクション
// q の中で呼ぶ（記事を保存できなければ、カテゴリも残らない）。
func syncArticleCategory(ctx context.Context, q dbConn, uid string, content *SyncCategory) (int64, error) {
	var id int64
	err := sqlx.GetContext(ctx, q, &id, `SELECT id FROM categories WHERE uid = ?`, uid)
	if !errors.Is(err, sql.ErrNoRows) {
		return id, err
	}
	if content == nil || content.UID != uid {
		return defaultCategoryID(ctx, q)
	}
	if err := validateSyncCategory(*content); err != nil {
		return 0, syncCategoryError(err)
	}
	saved, _, err := applyCategoryChanges(ctx, q, []SyncCategoryChange{{SyncCategory: *content, Base: *content}})
	if err != nil {
		return 0, err
	}
	return saved[0].ID, nil
}

// validateCategoryChanges は sync_settings のカテゴリの変更を、管理画面のカテゴリ設定と同じ決まりで検査する。
func validateCategoryChanges(changes []SyncCategoryChange) error {
	for _, ch := range changes {
		if ch.Deleted {
			continue
		}
		if err := validateSyncCategory(ch.SyncCategory); err != nil {
			return syncCategoryError(err)
		}
	}
	return nil
}

// applyCategoryChanges は、PC から届いたカテゴリの変更を適用し、変更ごとの適用した後のカテゴリ（消したカテゴリは未分類）と、スラッグの
// 変わったカテゴリの対応（前 → 後）を返す。
//
//   - 消去を先に行う。未分類と、もう無いカテゴリの消去は何もしない。
//   - 変更は、PC が Base から変えた項目だけに行う。当たるカテゴリが無ければ作る。消したカテゴリの変更は何もしない（PC は、応答で
//     消えたことを知る）。ただし、PC が新しいカテゴリとして送ったもの（Base が空）は作り直す。接続し直して前の消去を知らない PC から
//     届いたときで、何もしないと、何度反映しても未反映のまま残る。
//
// 同じ変更をもう一度受け取っても（応答が PC に届かなかったとき）同じ結果になる。
func applyCategoryChanges(ctx context.Context, q dbConn, changes []SyncCategoryChange) ([]managedCategory, map[string]string, error) {
	fallback, err := defaultCategoryID(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	rows, err := loadCategories(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	for _, ch := range changes {
		i := slices.IndexFunc(rows, func(r managedCategory) bool { return r.UID == ch.UID })
		if !ch.Deleted || i < 0 || rows[i].ID == fallback {
			continue
		}
		if err := removeCategory(ctx, q, rows[i].ID, fallback); err != nil {
			return nil, nil, err
		}
		rows = slices.Delete(rows, i, i+1)
	}
	var deleted []string
	if err := sqlx.SelectContext(ctx, q, &deleted, `SELECT uid FROM deleted_categories`); err != nil {
		return nil, nil, err
	}
	edits := make([]categoryEdit, len(rows))
	at := make([]int, len(changes)) // 変更ごとの、edits の番号。
	for i, r := range rows {
		edits[i] = categoryEdit{id: r.ID, from: r.SyncCategory, to: r.SyncCategory, public: r.SyncCategory}
	}
	var incoming []SyncCategory
	var index []int
	for i, ch := range changes {
		at[i] = slices.IndexFunc(rows, func(r managedCategory) bool { return r.ID == fallback })
		if ch.Deleted {
			continue
		}
		if slices.Contains(deleted, ch.UID) {
			if ch.Base != (SyncCategory{}) {
				continue
			}
			if _, err := q.ExecContext(ctx, `DELETE FROM deleted_categories WHERE uid = ?`, ch.UID); err != nil {
				return nil, nil, err
			}
		}
		incoming, index = append(incoming, ch.SyncCategory), append(index, i)
	}
	for n, link := range linkCategories(rows, incoming) {
		if link < 0 {
			link = len(edits)
			edits = append(edits, categoryEdit{to: incoming[n]})
		} else {
			edits[link].to = mergeCategory(incoming[n], changes[index[n]].Base, edits[link].from)
		}
		at[index[n]] = link
	}
	renames, err := writeCategories(ctx, q, edits)
	if err != nil {
		return nil, nil, err
	}
	saved := make([]managedCategory, len(changes))
	for i, n := range at {
		saved[i] = managedCategory{ID: edits[n].id, SyncCategory: edits[n].to}
	}
	return saved, renames, nil
}

// sentCategorySlugs は、PC でのカテゴリのスラッグから、公開サーバーの今のスラッグへの対応を返す（違うものだけ）。PC から届いたサイト
// 構成を直すのに使う。違うのは、PC がほかの PC の改名をまだ知らないときと、届いたスラッグをほかのカテゴリが使っていたとき。known は
// SyncRequest.KnownCategories、saved は変更 changes を適用した後のカテゴリ（applyCategoryChanges）。
func sentCategorySlugs(ctx context.Context, q sqlx.QueryerContext, known map[string]string, changes []SyncCategoryChange, saved []managedCategory) (map[string]string, error) {
	rows, err := loadCategories(ctx, q)
	if err != nil {
		return nil, err
	}
	slugs := make(map[string]string)
	for _, r := range rows {
		changed := slices.ContainsFunc(changes, func(ch SyncCategoryChange) bool { return ch.UID == r.UID })
		if slug, ok := known[r.UID]; ok && !changed && slug != r.Slug {
			slugs[slug] = r.Slug
		}
	}
	for i, ch := range changes {
		if !ch.Deleted && saved[i].UID == ch.UID && ch.Slug != saved[i].Slug {
			slugs[ch.Slug] = saved[i].Slug
		}
	}
	return slugs, nil
}

// syncCategories は PC に返す、公開サーバーのカテゴリの今の状態を読む。known は SyncRequest.KnownCategories、readable は PC の招待で
// 読める記事か（nil なら全部）。
func syncCategories(ctx context.Context, q sqlx.QueryerContext, known map[string]string, readable func(*SyncPendingArticle) bool) (*SyncCategories, error) {
	out := &SyncCategories{All: []SyncCategory{}}
	if err := sqlx.SelectContext(ctx, q, &out.All, `SELECT `+categoryColumns+` FROM categories ORDER BY id`); err != nil {
		return nil, fmt.Errorf("server: sync categories: %w", err)
	}
	if len(known) == 0 {
		return out, nil
	}
	raw, err := json.Marshal(slices.Collect(maps.Keys(known)))
	if err != nil {
		return nil, err
	}
	if err := sqlx.SelectContext(ctx, q, &out.Deleted, `SELECT uid FROM deleted_categories WHERE uid IN (SELECT value FROM json_each(?))`, string(raw)); err != nil {
		return nil, fmt.Errorf("server: sync categories: %w", err)
	}
	// 2つの問い合わせの間に消したカテゴリは、消したものとして返す。
	out.All = slices.DeleteFunc(out.All, func(c SyncCategory) bool { return slices.Contains(out.Deleted, c.UID) })
	if out.Moved, err = movedArticles(ctx, q, out.Deleted, readable); err != nil {
		return nil, fmt.Errorf("server: sync categories: %w", err)
	}
	return out, nil
}

// followDeletedCategory は、PC が最後に知った版の印（req.BaseFingerprint）が、カテゴリの消去で未分類へ移る前の、今の記事の印なら、今の
// 印に直す。消去を知らない PC からの操作を、ほかの人の変更との食い違いにしない。
func followDeletedCategory(ctx context.Context, q sqlx.QueryerContext, req *SyncRequest) error {
	id := req.ArticleID
	if req.Article != nil {
		id = cmp.Or(req.Article.ID, id)
	}
	if id == "" || req.BaseFingerprint == "" {
		return nil
	}
	p, err := storedSyncArticle(ctx, q, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	current := p.fingerprint()
	if current == req.BaseFingerprint {
		return nil
	}
	var deleted []string
	if err := sqlx.SelectContext(ctx, q, &deleted, `SELECT uid FROM deleted_categories`); err != nil {
		return err
	}
	for _, p.Category = range deleted {
		if p.fingerprint() == req.BaseFingerprint {
			req.BaseFingerprint = current
			break
		}
	}
	return nil
}
