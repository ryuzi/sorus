package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jmoiron/sqlx"

	"sorus/internal/auth"
)

// この PC が覚える、公開サーバーのカテゴリ（表 remote_categories。schemaV24）。
//
// 表の1行は「公開サーバーにあると分かっているカテゴリ1つと、そのときの内容」。未反映の印は持たず、この PC のカテゴリと比べて決める
// （pendingCategoryChanges）。カテゴリを変える画面・MCP・取り込みが印を付けて回らなくてよく、反映の途中で保存した変更や、元に
// 戻した変更も、比べるだけで正しく分かる。
//
//   - この PC のカテゴリと内容が違う: 変更。スラッグが違えば、行のスラッグを「前のスラッグ」として送る。
//   - 行の無いカテゴリ: 公開サーバーに無い（追加）。記事と一緒に届けば、その応答で行ができる。
//   - category_id が NULL の行: この PC で消した（消去）。行が無いまま消したカテゴリは、公開サーバーに無かったので送らない。
//
// スラッグを変えても、反映するまでは、記事を前のスラッグ（公開サーバーでのスラッグ）で送り、比べる。記事の指紋はカテゴリの
// スラッグを含むため、こうしないとカテゴリの全記事が「送っていない変更あり」になり、先に送った記事が別のカテゴリを作ってしまう。

// resetRemoteCategories は記録を、公開サーバーにつないだばかりの状態に戻す。どの公開サーバーにも初めからある未分類
// （ensureDefaultCategory）だけを、公開サーバーにあるものとする。connected が false（接続をやめた）なら空にする。
func resetRemoteCategories(q sqlx.Execer, connected bool) error {
	if _, err := q.Exec(`DELETE FROM remote_categories`); err != nil || !connected {
		return err
	}
	_, err := q.Exec(`INSERT INTO remote_categories (slug, category_id, name, name_en)
		SELECT 'uncategorized', id, '未分類', 'Uncategorized' FROM categories
		WHERE id = 1 OR slug = 'uncategorized' ORDER BY slug = 'uncategorized' DESC, id LIMIT 1`)
	return err
}

// wireCategory はこの PC のカテゴリ id を、記事と一緒に送る形で返す。スラッグは公開サーバーでのスラッグ。
func wireCategory(ctx context.Context, q sqlx.QueryerContext, id int64) (SyncCategory, error) {
	var c SyncCategory
	err := sqlx.GetContext(ctx, q, &c, `SELECT COALESCE(r.slug, c.slug) AS slug, c.name, c.description, c.name_en, c.description_en
		FROM categories c LEFT JOIN remote_categories r ON r.category_id = c.id WHERE c.id = ?`, id)
	return c, err
}

// localSyncArticle は保存済みの記事 id を、公開サーバーとやり取りする形で読む（カテゴリは公開サーバーでのスラッグ）。
func localSyncArticle(ctx context.Context, q sqlx.QueryerContext, id string) (*SyncPendingArticle, error) {
	p, err := storedSyncArticle(ctx, q, id)
	if err != nil {
		return p, err
	}
	err = sqlx.GetContext(ctx, q, &p.Category, `SELECT COALESCE((SELECT r.slug FROM remote_categories r
		JOIN articles a ON a.category_id = r.category_id WHERE a.id = ?), ?)`, id, p.Category)
	return p, err
}

// receiveCategory は、公開サーバーから届いた記事のカテゴリ in に当たる、この PC のカテゴリの ID を返す。無ければ in の内容で作り、
// 公開サーバーにあるものとして記録する。この PC でスラッグを変えたカテゴリはそのカテゴリに、消したカテゴリは未分類にする
// （どちらも反映すると公開サーバーでも同じになる。受け取りで元に戻さない）。
func receiveCategory(ctx context.Context, q dbConn, in SyncCategory) (int64, error) {
	if in.Slug == "" {
		return defaultCategoryID(ctx, q)
	}
	in.Name = cmp.Or(in.Name, in.Slug)
	var linked sql.NullInt64
	err := sqlx.GetContext(ctx, q, &linked, `SELECT category_id FROM remote_categories WHERE slug = ?`, in.Slug)
	switch {
	case err == nil && linked.Valid:
		return linked.Int64, nil
	case err == nil:
		return defaultCategoryID(ctx, q)
	case !errors.Is(err, sql.ErrNoRows):
		return 0, err
	}
	id, err := ensureCategory(ctx, q, in)
	if err != nil {
		return 0, err
	}
	return id, recordRemoteCategory(ctx, q, id, in)
}

// recordRemoteCategory は、この PC のカテゴリ id が公開サーバーに remote の内容であると分かったことを記録する。id の記録が既に
// あれば変えない（この PC で変えて、まだ反映していない変更を失わないため）。名前の重なりを避けて「名前 (スラッグ)」にしただけの
// 違いは、変更に数えない。通信の間に id を消していれば、公開サーバーでも消すものとして記録する。
func recordRemoteCategory(ctx context.Context, q dbConn, id int64, remote SyncCategory) error {
	var name string
	err := sqlx.GetContext(ctx, q, &name, `SELECT name FROM categories WHERE id = ?`, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if name != "" && (remote.Name == uniqueCategoryName(name, remote.Slug) || name == uniqueCategoryName(remote.Name, remote.Slug)) {
		remote.Name = name
	}
	_, err = q.ExecContext(ctx, `INSERT INTO remote_categories (category_id, `+categoryColumns+`)
		SELECT (SELECT id FROM categories WHERE id = ?), ?, ?, ?, ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM remote_categories WHERE category_id = ?)
		ON CONFLICT (slug) DO UPDATE SET category_id = excluded.category_id, name = excluded.name, description = excluded.description,
			name_en = excluded.name_en, description_en = excluded.description_en WHERE remote_categories.category_id IS NULL`,
		id, remote.Slug, remote.Name, remote.Description, remote.NameEn, remote.DescriptionEn, id)
	return err
}

// noteSentCategory は、カテゴリ id の記事を送った応答の、公開サーバーのカテゴリ remote を記録する。失敗しても、記事は送れている
// ため、ログに残すだけにする（カテゴリは未反映のまま残り、次の送信か反映で記録する）。
func (s *Server) noteSentCategory(ctx context.Context, cfg remoteConfig, id int64, remote *SyncCategory) {
	if remote == nil || remote.Slug == "" {
		return
	}
	err := s.inRemoteCategoryTx(ctx, cfg, func(tx *sqlx.Tx) error { return recordRemoteCategory(ctx, tx, id, *remote) })
	if err != nil {
		s.echo.Logger.Warnf("remote: record category %s: %v", remote.Slug, err)
	}
}

// inRemoteCategoryTx は、接続先が cfg のままなら fn をトランザクションの中で実行する（変わっていれば、前の接続先の答えを新しい
// 接続先の記録にしないよう、何もしない）。
func (s *Server) inRemoteCategoryTx(ctx context.Context, cfg remoteConfig, fn func(tx *sqlx.Tx) error) error {
	s.remoteDirtyMu.Lock()
	defer s.remoteDirtyMu.Unlock()
	if s.loadRemoteConfig().URL != cfg.URL {
		return nil
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ensureRemoteCategories は、公開サーバーの記事 listed のカテゴリをこの PC に揃える（receiveCategory）。
func (s *Server) ensureRemoteCategories(ctx context.Context, cfg remoteConfig, listed []*SyncPendingArticle) error {
	err := s.inRemoteCategoryTx(ctx, cfg, func(tx *sqlx.Tx) error {
		done := make(map[string]bool)
		for _, p := range listed {
			if p.Category == "" || done[p.Category] {
				continue
			}
			done[p.Category] = true
			if _, err := receiveCategory(ctx, tx, p.CategoryContent); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("server: sync published: categories: %w", err)
	}
	return nil
}

// localCategory はこの PC のカテゴリと、公開サーバーでの内容の記録。
type localCategory struct {
	managedCategory
	Remote struct {
		Slug          sql.NullString `db:"slug"`
		Name          sql.NullString `db:"name"`
		Description   sql.NullString `db:"description"`
		NameEn        sql.NullString `db:"name_en"`
		DescriptionEn sql.NullString `db:"description_en"`
	} `db:"remote"`
}

// recorded は、公開サーバーにあると分かっているか。
func (c localCategory) recorded() bool { return c.Remote.Slug.Valid }

// reflected は、この PC の内容が公開サーバーに届いているか。
func (c localCategory) reflected() bool {
	r := c.Remote
	return c.recorded() && c.SyncCategory == SyncCategory{Slug: r.Slug.String, Name: r.Name.String, Description: r.Description.String,
		NameEn: r.NameEn.String, DescriptionEn: r.DescriptionEn.String}
}

func loadLocalCategories(ctx context.Context, q sqlx.QueryerContext) ([]localCategory, error) {
	var rows []localCategory
	err := sqlx.SelectContext(ctx, q, &rows, `SELECT c.id, c.slug, c.name, c.description, c.name_en, c.description_en,
			r.slug AS "remote.slug", r.name AS "remote.name", r.description AS "remote.description",
			r.name_en AS "remote.name_en", r.description_en AS "remote.description_en"
		FROM categories c LEFT JOIN remote_categories r ON r.category_id = c.id ORDER BY c.id`)
	return rows, err
}

// removedRemoteCategories は、この PC で消し、まだ公開サーバーで消していないカテゴリのスラッグを返す。
func removedRemoteCategories(ctx context.Context, q sqlx.QueryerContext) ([]string, error) {
	var slugs []string
	err := sqlx.SelectContext(ctx, q, &slugs, `SELECT slug FROM remote_categories WHERE category_id IS NULL ORDER BY slug`)
	return slugs, err
}

// pendingCategory は、公開サーバーへ届いていないカテゴリの変更1件と、この PC のカテゴリの ID（消したカテゴリは 0）。
type pendingCategory struct {
	id     int64
	change SyncCategoryChange
}

// pendingCategoryChanges は、公開サーバー cfg へ届いていないカテゴリの変更を返す。設定を反映できない招待（管理者以外）では、
// この PC だけのカテゴリを含めない（記事と一緒に届くため、反映を頼まなくてよい）。
func (s *Server) pendingCategoryChanges(ctx context.Context, cfg remoteConfig) ([]pendingCategory, error) {
	if !cfg.connected() {
		return nil, nil
	}
	info, err := parseRemoteToken(cfg.Token, s.now())
	canPush := err == nil && auth.CanSyncSettings(info.Role)
	removed, err := removedRemoteCategories(ctx, s.db)
	if err != nil {
		return nil, err
	}
	var pending []pendingCategory
	for _, slug := range removed {
		pending = append(pending, pendingCategory{change: SyncCategoryChange{SyncCategory: SyncCategory{Slug: slug}, Deleted: true}})
	}
	categories, err := loadLocalCategories(ctx, s.db)
	if err != nil {
		return nil, err
	}
	for _, c := range categories {
		if c.reflected() || !c.recorded() && !canPush {
			continue
		}
		p := pendingCategory{id: c.ID, change: SyncCategoryChange{SyncCategory: c.SyncCategory}}
		if c.Remote.Slug.String != c.Slug {
			p.change.FormerSlug = c.Remote.Slug.String
		}
		pending = append(pending, p)
	}
	return pending, nil
}

// settlePushedCategories は、反映できたカテゴリの変更 sent を、送ったときの内容で記録する（送った後に保存した変更は、比べると
// 違うため未反映のまま残る）。公開サーバーで印の変わった記事 articles は、照合の基準と、送り直しを待つ操作の基準を新しい印に進める。
func (s *Server) settlePushedCategories(ctx context.Context, cfg remoteConfig, sent []pendingCategory, articles []SyncFingerprintChange) error {
	if len(sent) == 0 {
		return nil
	}
	raw, err := json.Marshal(articles)
	if err != nil {
		return err
	}
	err = s.inRemoteCategoryTx(ctx, cfg, func(tx *sqlx.Tx) error {
		for _, p := range sent {
			if _, err := tx.ExecContext(ctx, `DELETE FROM remote_categories WHERE slug IN (?, ?) OR category_id = ?`,
				p.change.Slug, p.change.FormerSlug, p.id); err != nil {
				return err
			}
		}
		for _, p := range sent {
			if p.change.Deleted {
				continue
			}
			if err := recordRemoteCategory(ctx, tx, p.id, p.change.SyncCategory); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE articles SET remote_fingerprint = json_extract(j.value, '$.to')
			FROM json_each(?) j WHERE articles.id = json_extract(j.value, '$.id') AND articles.remote_fingerprint = json_extract(j.value, '$.from')`, string(raw))
		return err
	})
	if err != nil {
		return fmt.Errorf("server: record pushed categories: %w", err)
	}
	return s.advanceRemoteDirtyArticles(cfg, articles)
}

// importRemoteCategories は、公開サーバーのカテゴリ remote をこの PC に取り込む（参加したとき。FetchSettingsFromRemote）。無いカテゴリは
// 作り、同じスラッグのカテゴリは公開サーバーの内容に合わせる。この PC で変えて（消して）まだ反映していないカテゴリと、問い合わせの
// 前に読んだ before から変わったカテゴリは、この PC を優先する。公開サーバーの未分類（スラッグ defaultSlug）は、スラッグが変わっていても
// この PC の未分類と同じカテゴリにする（この PC の未分類の記事を送っても、公開サーバーにもう1つの未分類を作らない）。
func importRemoteCategories(ctx context.Context, tx *sqlx.Tx, before []localCategory, remote []SyncCategory, defaultSlug string) error {
	known := make(map[int64]SyncCategory, len(before))
	for _, c := range before {
		known[c.ID] = c.SyncCategory
	}
	categories, err := loadLocalCategories(ctx, tx)
	if err != nil {
		return err
	}
	keep := make(map[string]bool) // 取り込まないスラッグ。
	for _, c := range categories {
		if c.recorded() && !c.reflected() || known[c.ID] != c.SyncCategory {
			keep[c.Slug], keep[c.Remote.Slug.String] = true, true
		}
	}
	removed, err := removedRemoteCategories(ctx, tx)
	if err != nil {
		return err
	}
	for _, slug := range removed {
		keep[slug] = true
	}
	localDefault, err := defaultCategoryID(ctx, tx)
	if err != nil {
		return err
	}
	var formerDefault string
	for _, c := range categories {
		if c.ID == localDefault && !keep[c.Slug] {
			formerDefault = c.Slug
		}
	}
	var changes []SyncCategoryChange
	for _, c := range remote {
		if c.Slug == "" || c.Name == "" || keep[c.Slug] {
			continue
		}
		ch := SyncCategoryChange{SyncCategory: c}
		if c.Slug == defaultSlug {
			ch.FormerSlug = formerDefault
		}
		changes = append(changes, ch)
	}
	if err := upsertCategories(ctx, tx, changes, true); err != nil {
		return err
	}
	if _, err := renameStructureCategoriesTx(ctx, tx, formerCategorySlugs(changes)); err != nil {
		return err
	}
	for _, ch := range changes {
		var id int64
		if err := tx.GetContext(ctx, &id, `SELECT id FROM categories WHERE slug = ?`, ch.Slug); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM remote_categories WHERE slug = ? OR category_id = ?`, ch.Slug, id); err != nil {
			return err
		}
		if err := recordRemoteCategory(ctx, tx, id, ch.SyncCategory); err != nil {
			return err
		}
	}
	return nil
}
