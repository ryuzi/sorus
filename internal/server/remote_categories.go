package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// この PC が覚える、公開サーバーのカテゴリ（表 remote_categories。schemaV24）。
//
// 表の1行は「公開サーバーにあると分かっているカテゴリ1つと、そのときの内容」。未反映の印は持たず、この PC のカテゴリと ID で比べて
// 決める（pendingCategoryChanges）。カテゴリを変える画面・MCP・取り込みが印を付けて回らなくてよく、反映の途中で保存した変更や、元に
// 戻した変更も、比べるだけで正しく分かる。
//
//   - この PC のカテゴリと内容が違う: 変更。
//   - 行の無いカテゴリ: 公開サーバーに無い（追加）。
//   - 行だけがあるカテゴリ: この PC で消した（消去）。行が無いまま消したカテゴリは、公開サーバーに無かったので送らない。
//
// 公開サーバーから受け取るのは、参加・定期の同期・反映の応答・知らないカテゴリの記事のどれも alignCategories で行う。

// resetRemoteCategories は記録を、公開サーバーにつないだばかりの状態に戻す。どの公開サーバーにも初めからある未分類
// （ensureDefaultCategory）だけを、公開サーバーにあるものとする。connected が false（接続をやめた）なら空にする。
func resetRemoteCategories(q sqlx.Execer, connected bool) error {
	if _, err := q.Exec(`DELETE FROM remote_categories`); err != nil || !connected {
		return err
	}
	_, err := q.Exec(`INSERT INTO remote_categories (uid, slug, name, name_en)
		SELECT uid, 'uncategorized', '未分類', 'Uncategorized' FROM categories WHERE uid = ?`, defaultCategoryUID)
	return err
}

// loadRemoteCategories は、公開サーバーにあると分かっているカテゴリの記録を読む。
func loadRemoteCategories(ctx context.Context, q sqlx.QueryerContext) ([]SyncCategory, error) {
	var records []SyncCategory
	err := sqlx.SelectContext(ctx, q, &records, `SELECT `+categoryColumns+` FROM remote_categories ORDER BY uid`)
	return records, err
}

// knownCategories は、この PC が知っているすべてのカテゴリを SyncRequest.KnownCategories の形で返す。記録のあるものだけでなく、
// 今あるもの（接続し直すと記録は無くなる）と、この PC で消したものも尋ね、公開サーバーで消えていれば揃える。
func knownCategories(ctx context.Context, q sqlx.QueryerContext) (map[string]string, error) {
	var rows []struct{ UID, Slug string }
	err := sqlx.SelectContext(ctx, q, &rows, `SELECT uid, slug FROM categories
		UNION ALL SELECT uid, '' FROM (SELECT uid FROM remote_categories UNION SELECT uid FROM deleted_categories)
			WHERE uid NOT IN (SELECT uid FROM categories)`)
	if err != nil {
		return nil, fmt.Errorf("server: known categories: %w", err)
	}
	known := make(map[string]string, len(rows))
	for _, r := range rows {
		known[r.UID] = r.Slug
	}
	return known, nil
}

func hasCategory(categories []SyncCategory, uid string) bool {
	return slices.ContainsFunc(categories, func(c SyncCategory) bool { return c.UID == uid })
}

// wireCategory はこの PC のカテゴリ id を、記事と一緒に送る形で返す。公開サーバーにまだ無いカテゴリのスラッグを、公開サーバーでは別の
// カテゴリが使っている（この PC で改名・消去して、まだ反映していない）なら、記事がそのカテゴリに入らないよう番号を付ける。反映すれば、
// この PC と同じスラッグになる。
func wireCategory(ctx context.Context, q sqlx.QueryerContext, id int64) (SyncCategory, error) {
	var c SyncCategory
	if err := sqlx.GetContext(ctx, q, &c, `SELECT `+categoryColumns+` FROM categories WHERE id = ?`, id); err != nil {
		return c, err
	}
	records, err := loadRemoteCategories(ctx, q)
	if err != nil || hasCategory(records, c.UID) {
		return c, err
	}
	slug := c.Slug
	for n := 2; slices.ContainsFunc(records, func(r SyncCategory) bool { return r.Slug == c.Slug }); n++ {
		c.Slug = numberedSlug(slug, n)
	}
	return c, nil
}

// pendingCategoryChanges は、公開サーバー cfg へ届いていないカテゴリの変更を返す。設定を反映できない招待（管理者以外）では、
// この PC だけのカテゴリを含めない（記事と一緒に届くため、反映を頼まなくてよい）。
func (s *Server) pendingCategoryChanges(ctx context.Context, cfg remoteConfig) ([]SyncCategoryChange, error) {
	if !cfg.connected() {
		return nil, nil
	}
	info, err := parseRemoteToken(cfg.Token, s.now())
	canPush := err == nil && auth.CanSyncSettings(info.Role)
	records, err := loadRemoteCategories(ctx, s.db)
	if err != nil {
		return nil, err
	}
	local, err := loadCategories(ctx, s.db)
	if err != nil {
		return nil, err
	}
	base := make(map[string]SyncCategory, len(records))
	var changes []SyncCategoryChange
	for _, r := range records {
		base[r.UID] = r
		if !slices.ContainsFunc(local, func(c managedCategory) bool { return c.UID == r.UID }) {
			changes = append(changes, SyncCategoryChange{SyncCategory: r, Deleted: true})
		}
	}
	for _, c := range local {
		r, recorded := base[c.UID]
		if c.SyncCategory != r && (recorded || canPush) {
			changes = append(changes, SyncCategoryChange{SyncCategory: c.SyncCategory, Base: r})
		}
	}
	return changes, nil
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

// alignCategories は、この PC のカテゴリを公開サーバーの今の状態 got に揃え、記録を got のとおりにする。
//
//   - 公開サーバーで消したカテゴリは消す（dropDeletedCategory）。
//   - この PC で変えていない項目は公開サーバーの値にし、変えた項目は残す（次の反映で届ける）。記録の無い、同じスラッグの
//     カテゴリは、空でない項目を変えたものとみなす。join（参加したとき）では、公開サーバーの値にする。
//   - この PC で消して、まだ反映していないカテゴリは作り直さない。
//   - 記録にあったのに got のどこにも無いカテゴリ（公開サーバーを前のバックアップに戻したときなど）は、公開サーバーに無い
//     カテゴリとして残る。
//
// 名前・スラッグが公開サーバーのカテゴリと重なったら、この PC で付けた値の方を変える（writeCategories）。サイト構成のリンクも、
// 変わったスラッグに直す。
func alignCategories(ctx context.Context, q dbConn, got SyncCategories, join bool) error {
	records, err := loadRemoteCategories(ctx, q)
	if err != nil {
		return err
	}
	base := make(map[string]SyncCategory, len(records))
	for _, r := range records {
		base[r.UID] = r
	}
	for _, uid := range got.Deleted {
		if err := dropDeletedCategory(ctx, q, uid, base); err != nil {
			return err
		}
		// 公開サーバーでも消えたと分かったので、次からは尋ねない（knownCategories）。
		if _, err := q.ExecContext(ctx, `DELETE FROM deleted_categories WHERE uid = ?`, uid); err != nil {
			return err
		}
	}
	local, err := loadCategories(ctx, q)
	if err != nil {
		return err
	}
	edits := make([]categoryEdit, len(local))
	exists := make(map[string]bool, len(local))
	for i, c := range local {
		edits[i] = categoryEdit{id: c.ID, from: c.SyncCategory, to: c.SyncCategory}
		exists[c.UID] = true
	}
	var incoming []SyncCategory
	for _, c := range got.All {
		if _, recorded := base[c.UID]; !recorded || exists[c.UID] {
			incoming = append(incoming, c)
		}
	}
	for i, link := range linkCategories(local, incoming) {
		if link < 0 {
			edits = append(edits, categoryEdit{to: incoming[i], public: incoming[i]})
			continue
		}
		e := &edits[link]
		r, recorded := base[e.from.UID]
		if join && !recorded {
			r = e.from
		}
		e.to, e.public = mergeCategory(e.from, r, incoming[i]), incoming[i]
	}
	renames, err := writeCategories(ctx, q, edits)
	if err != nil {
		return err
	}
	if len(renames) > 0 {
		if _, err := renameStructureCategories(ctx, q, renames); err != nil {
			return err
		}
	}
	if err := saveRemoteCategories(ctx, q, records, got.All); err != nil {
		return err
	}
	// 未分類へ移った記事の照合の基準を進める。この PC の記事が最後に送った・受け取った版のままなら、この PC で計算した印で、送って
	// いない変更があれば、公開サーバーが今の記事から計算した印で進む。
	moved, err := movedArticles(ctx, q, got.Deleted, nil)
	if err != nil {
		return err
	}
	return advanceRemoteBaselines(ctx, q, append(moved, got.Moved...))
}

// dropDeletedCategory は、公開サーバーで消したカテゴリ uid をこの PC からも消し、公開サーバーにあった記事とゴミ箱の記事を未分類へ
// 移す。この PC だけの記事（下書きなど）が残るか、この PC で変えて（records の記録と違って）いれば、消さずに公開サーバーに無い別の
// カテゴリにする（ID を付け直す。消したカテゴリの ID のままでは、公開サーバーが受け付けない）。
func dropDeletedCategory(ctx context.Context, q dbConn, uid string, records map[string]SyncCategory) error {
	var c managedCategory
	err := sqlx.GetContext(ctx, q, &c, `SELECT id, `+categoryColumns+` FROM categories WHERE uid = ?`, uid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // この PC でも消した。
	} else if err != nil {
		return err
	}
	into, err := defaultCategoryID(ctx, q)
	if err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `UPDATE articles SET category_id = ?, version = version + 1
		WHERE category_id = ? AND category_id <> ? AND (remote_fingerprint <> '' OR status = ?)`, into, c.ID, into, article.StatusDeleted); err != nil {
		return err
	}
	var used bool
	if err := sqlx.GetContext(ctx, q, &used, `SELECT EXISTS (SELECT 1 FROM articles WHERE category_id = ?)`, c.ID); err != nil {
		return err
	}
	if record, recorded := records[uid]; used || recorded && c.SyncCategory != record || c.ID == into {
		_, err := q.ExecContext(ctx, `UPDATE categories SET uid = lower(hex(randomblob(16))) WHERE id = ?`, c.ID)
		return err
	}
	return removeCategory(ctx, q, c.ID, into)
}

// saveRemoteCategories は記録 records を now に置き換える（同じなら何も書かない）。
func saveRemoteCategories(ctx context.Context, q dbConn, records, now []SyncCategory) error {
	now = slices.SortedFunc(slices.Values(now), func(a, b SyncCategory) int { return cmp.Compare(a.UID, b.UID) })
	if slices.Equal(records, now) {
		return nil
	}
	if _, err := q.ExecContext(ctx, `DELETE FROM remote_categories`); err != nil {
		return err
	}
	for _, c := range now {
		if _, err := q.ExecContext(ctx, `INSERT INTO remote_categories (`+categoryColumns+`) VALUES (?, ?, ?, ?, ?, ?)`,
			c.UID, c.Slug, c.Name, c.Description, c.NameEn, c.DescriptionEn); err != nil {
			return err
		}
	}
	return nil
}

// settlePushedCategories は、反映の応答 got にこの PC のカテゴリを揃える。送った内容 sent を先に記録し、送った後にこの PC で変えた・
// 消したカテゴリが、応答の内容に戻らず未反映のまま残るようにする。
func settlePushedCategories(ctx context.Context, q dbConn, sent []SyncCategoryChange, got SyncCategories) error {
	for _, ch := range sent {
		if ch.Deleted || !hasCategory(got.All, ch.UID) {
			continue
		}
		if _, err := q.ExecContext(ctx, `INSERT OR REPLACE INTO remote_categories (`+categoryColumns+`) VALUES (?, ?, ?, ?, ?, ?)`,
			ch.UID, ch.Slug, ch.Name, ch.Description, ch.NameEn, ch.DescriptionEn); err != nil {
			return err
		}
	}
	return alignCategories(ctx, q, got, false)
}

// receiveCategory は、公開サーバーから届いた記事のカテゴリ in に当たる、この PC のカテゴリの ID を返す。まだ知らないカテゴリなら、
// この PC にも揃える。この PC で消して、まだ反映していないカテゴリは未分類にする（反映すると公開サーバーでも同じになる）。
func receiveCategory(ctx context.Context, q dbConn, in SyncCategory) (int64, error) {
	if in.UID == "" {
		return defaultCategoryID(ctx, q)
	}
	records, err := loadRemoteCategories(ctx, q)
	if err != nil {
		return 0, err
	}
	if !hasCategory(records, in.UID) {
		if err := alignCategories(ctx, q, SyncCategories{All: append(records, in)}, false); err != nil {
			return 0, err
		}
	}
	var id int64
	err = sqlx.GetContext(ctx, q, &id, `SELECT id FROM categories WHERE uid = ?`, in.UID)
	if errors.Is(err, sql.ErrNoRows) {
		return defaultCategoryID(ctx, q)
	}
	return id, err
}

// settleSentCategory は、公開サーバーが記事 a を入れたカテゴリ placed に、この PC の記事と送った形 sent も揃える。送ったカテゴリと違うのは、
// 公開サーバーで消えていた（未分類に入る）か、別の PC が同じスラッグで先に作っていたとき。送っている間にこの PC でカテゴリを
// 変えていれば、記事は変えない。
func (s *Server) settleSentCategory(ctx context.Context, cfg remoteConfig, a *article.Article, sent *SyncArticle, placed *SyncCategory) error {
	if placed == nil {
		return nil
	}
	err := s.inRemoteCategoryTx(ctx, cfg, func(tx *sqlx.Tx) error {
		id, err := receiveCategory(ctx, tx, *placed)
		if err != nil || placed.UID == sent.Category {
			return err
		}
		sent.Category = placed.UID
		if id == a.CategoryID {
			return nil
		}
		err = tx.GetContext(ctx, &a.Version, `UPDATE articles SET category_id = ?, version = version + 1 WHERE id = ? AND category_id = ? RETURNING version`,
			id, a.ID, a.CategoryID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		a.CategoryID = id
		return err
	})
	if err != nil {
		return fmt.Errorf("server: record category of sent article %s: %w", a.ID, err)
	}
	return nil
}

// advanceRemoteBaselines は、カテゴリの消去だけで公開サーバーの印が変わった記事 changes の、照合の基準と、送り直しを待つ操作
// （remote_dirty_articles）の基準を進める。remoteDirtyMu を持って呼ぶ。
func advanceRemoteBaselines(ctx context.Context, q dbConn, changes []SyncFingerprintChange) error {
	if len(changes) == 0 {
		return nil
	}
	raw, err := json.Marshal(changes)
	if err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `UPDATE articles SET remote_fingerprint = json_extract(j.value, '$.to')
		FROM json_each(?) j WHERE articles.id = json_extract(j.value, '$.id') AND articles.remote_fingerprint = json_extract(j.value, '$.from')`, string(raw)); err != nil {
		return err
	}
	var saved string
	err = sqlx.GetContext(ctx, q, &saved, `SELECT value FROM settings WHERE key = ?`, remoteSettingDirtyArticles)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	var items map[string]remoteDirtyArticle
	if json.Unmarshal([]byte(saved), &items) != nil {
		return nil // 読めない記録は、ほかの処理と同じく無いものとして扱う。
	}
	advanced := false
	for _, ch := range changes {
		if item, ok := items[ch.ID]; ok && item.Fingerprint == ch.From {
			item.Fingerprint, advanced = ch.To, true
			items[ch.ID] = item
		}
	}
	if !advanced {
		return nil
	}
	if raw, err = json.Marshal(items); err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `UPDATE settings SET value = ?, updated_at = CURRENT_TIMESTAMP WHERE key = ?`, string(raw), remoteSettingDirtyArticles)
	return err
}
