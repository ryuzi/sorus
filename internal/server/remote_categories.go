package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
	"sorus/internal/database"
)

// この PC が覚える、公開サーバーのカテゴリ（表 remote_categories。schemaV25）。
//
// 表の1行は「公開サーバーにあると分かっているカテゴリ1つと、最後にそろった内容」。未反映の印は持たず、この PC のカテゴリと ID で比べて
// 決める（pendingCategoryChanges）。カテゴリを変える画面・MCP・取り込みが印を付けて回らなくてよく、反映の途中で保存した変更や、元に
// 戻した変更も、比べるだけで正しく分かる。
//
//   - この PC のカテゴリと内容が違う: 変更。
//   - 行の無いカテゴリ: 公開サーバーに無い（追加）。
//   - 行だけがあるカテゴリ: この PC で消した（消去）。行が無いまま消したカテゴリは、公開サーバーに無かったので送らない。
//
// 内容の項目は1つずつ比べる。変えた項目の記録は、公開サーバーから取り込んでも進めない（反映するときに、ほかの PC でも変えていたと
// 分かるようにする）。最後にそろった値が分からない項目は、記録に無い（表では NULL。設定の記録 remote_settings に行が無いのと同じで、
// 空にした項目とは見分ける）。
//
// 公開サーバーから受け取るのは、設定と同じ機会（remote_settings.go の alignSite）と、知らないカテゴリの記事が届いたとき
// （receiveCategory）。

// resetRemoteCategories は記録を、公開サーバーにつないだばかりの状態に戻す。どの公開サーバーにも初めからある未分類
// （ensureDefaultCategory）だけを、公開サーバーにあるものとする。connected が false（接続をやめた）なら空にする。
func resetRemoteCategories(q sqlx.Execer, connected bool) error {
	if _, err := q.Exec(`DELETE FROM remote_categories`); err != nil || !connected {
		return err
	}
	_, err := q.Exec(`INSERT INTO remote_categories (`+categoryColumns+`)
		SELECT uid, 'uncategorized', '未分類', '', 'Uncategorized', '' FROM categories WHERE uid = ?`, defaultCategoryUID)
	return err
}

// categoryRecords は、公開サーバーにあると分かっているカテゴリの記録（ID → 項目 → 最後にそろった値）。
type categoryRecords map[string]map[string]string

func (r categoryRecords) equal(o categoryRecords) bool {
	return maps.EqualFunc(r, o, func(a, b map[string]string) bool { return maps.Equal(a, b) })
}

func loadRemoteCategories(ctx context.Context, q sqlx.QueryerContext) (categoryRecords, error) {
	rows, err := q.QueryxContext(ctx, `SELECT `+categoryColumns+` FROM remote_categories`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := make(categoryRecords)
	for rows.Next() {
		row := make(map[string]any)
		if err := rows.MapScan(row); err != nil {
			return nil, err
		}
		values := make(map[string]string, len(categoryFields))
		for _, f := range categoryFields {
			if value, known := row[f.name].(string); known {
				values[f.name] = value
			}
		}
		records[row["uid"].(string)] = values
	}
	return records, rows.Err()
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
	if err != nil || records[c.UID] != nil {
		return c, err
	}
	used := make(map[string]bool, len(records))
	for _, r := range records {
		used[r["slug"]] = true
	}
	slug := c.Slug
	for n := 2; used[c.Slug]; n++ {
		c.Slug = numberedSlug(slug, n)
	}
	return c, nil
}

// pendingCategoryChanges は、公開サーバーへ届いていないカテゴリの変更を返す（設定を反映できる招待の PC で呼ぶ）。
func pendingCategoryChanges(ctx context.Context, q sqlx.QueryerContext) ([]SyncCategoryChange, error) {
	records, err := loadRemoteCategories(ctx, q)
	if err != nil {
		return nil, err
	}
	local, err := loadCategories(ctx, q)
	if err != nil {
		return nil, err
	}
	var changes []SyncCategoryChange
	for _, uid := range slices.Sorted(maps.Keys(records)) {
		if !slices.ContainsFunc(local, func(c managedCategory) bool { return c.UID == uid }) {
			changes = append(changes, SyncCategoryChange{SyncCategory: SyncCategory{UID: uid}, Base: records[uid], Deleted: true})
		}
	}
	for _, c := range local {
		ch := SyncCategoryChange{SyncCategory: c.SyncCategory, Base: records[c.UID]}
		if slices.ContainsFunc(categoryFields, ch.changed) {
			changes = append(changes, ch)
		}
	}
	return changes, nil
}

// 公開サーバーの応答を使う書き込みは、すべて次のどちらかの中で行う。応答を待っている間に接続が変わっていれば、前の公開サーバーの応答を
// 今の公開サーバーのものとして取り込んだり記録したりしないよう、何もせずに errRemoteChanged を返す。
//
//   - whileConnected（inRemoteTx）: 公開サーバーから読んだ内容。接続先と招待のどちらが変わっても書かない（読める記事は招待で違う）。
//   - whileSameServer（inSentTx）: この PC が送った結果（次に送るときの照合の基準・カテゴリの記録）。接続先が変わったときだけ書かない。
//     招待だけを変えたときは、送った先が今の公開サーバーなので書く（書かないと、次に送るときに自分が送った内容と食い違う）。
//     送り直しを待つ記録（recordRemoteArticleResult）も、同じロックの中で接続先が変わっていないことを確かめる。
//
// fn の間は接続を変えられない（saveRemoteConfig）。fn は remoteDirtyMu を取らず、通信もしない。

func (s *Server) whileConnected(cfg remoteConfig, fn func() error) error {
	return s.holdConnection(func(now remoteConfig) bool { return now == cfg }, fn)
}

func (s *Server) whileSameServer(cfg remoteConfig, fn func() error) error {
	return s.holdConnection(func(now remoteConfig) bool { return now.URL == cfg.URL }, fn)
}

func (s *Server) holdConnection(same func(now remoteConfig) bool, fn func() error) error {
	s.remoteDirtyMu.Lock()
	defer s.remoteDirtyMu.Unlock()
	if !same(s.loadRemoteConfig()) {
		return errRemoteChanged
	}
	return fn()
}

func (s *Server) inRemoteTx(ctx context.Context, cfg remoteConfig, fn func(conn *sqlx.Conn) error) error {
	return s.whileConnected(cfg, func() error { return s.immediateTx(ctx, fn) })
}

func (s *Server) inSentTx(ctx context.Context, cfg remoteConfig, fn func(conn *sqlx.Conn) error) error {
	return s.whileSameServer(cfg, func() error { return s.immediateTx(ctx, fn) })
}

// immediateTx は fn を1つの書き込みトランザクションの中で実行する。同期は途中のどこでも取り消されるため、取り消されても開いたままの
// トランザクションを残さず、確定したかどうかを正しく返す database.BeginImmediate を使う。
func (s *Server) immediateTx(ctx context.Context, fn func(conn *sqlx.Conn) error) error {
	conn, err := s.db.Connx(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := database.BeginImmediate(ctx, conn)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(conn); err != nil {
		return err
	}
	return tx.Commit()
}

// alignCategories は、この PC のカテゴリを公開サーバーの今の状態 got に揃え、記録を進める。canPush は、この PC の変更を反映できるか。
//
//   - 公開サーバーで消したカテゴリは消す（dropDeletedCategory）。
//   - この PC で変えていない項目は公開サーバーの値にし、変えた項目とその記録は残す（takeCategories）。
//   - この PC で消して、まだ反映していないカテゴリは作り直さない。
//   - 記録にあったのに got のどこにも無いカテゴリ（公開サーバーを前のバックアップに戻したときなど）は、公開サーバーに無い
//     カテゴリとして残る。
//   - 反映できない招待の PC では、変えた・消したカテゴリも公開サーバーのとおりに戻す。
func alignCategories(ctx context.Context, q dbConn, got SyncCategories, canPush bool) error {
	saved, err := loadRemoteCategories(ctx, q)
	if err != nil {
		return err
	}
	records := maps.Clone(saved)
	kept := make(categoryRecords)
	for _, uid := range got.Deleted {
		record, recorded := records[uid]
		keep, err := dropDeletedCategory(ctx, q, uid, func(c SyncCategory) bool {
			return canPush && recorded && !maps.Equal(categoryFieldValues(c), record)
		})
		if err != nil {
			return err
		}
		if keep {
			kept[uid] = record
		}
		// 公開サーバーでも消えたと分かったので、次からは尋ねない（knownCategories）。
		if _, err := q.ExecContext(ctx, `DELETE FROM deleted_categories WHERE uid = ?`, uid); err != nil {
			return err
		}
	}
	// 未分類へ移った記事の照合の基準を進める。この PC の記事が最後に送った・受け取った版のままなら、この PC で計算した印で、送って
	// いない変更があれば、公開サーバーが今の記事から計算した印で進む。
	moved, err := movedArticles(ctx, q, got.Deleted, nil)
	if err != nil {
		return err
	}
	if err := advanceRemoteBaselines(ctx, q, append(moved, got.Moved...)); err != nil {
		return err
	}
	if err := takeCategories(ctx, q, got.All, records, canPush); err != nil {
		return err
	}
	maps.DeleteFunc(records, func(uid string, _ map[string]string) bool { return !hasCategory(got.All, uid) })
	maps.Copy(records, kept)
	return saveRemoteCategories(ctx, q, saved, records)
}

// takeCategories は、公開サーバーのカテゴリ incoming をこの PC に取り込み、記録 records を進める。
//
// 同じカテゴリ（linkCategories）は、この PC で変えていない項目だけを公開サーバーの値にする。変えた項目は次の反映で届けるため残し、
// 公開サーバーでも変わっていれば、その記録も進めない。名前・スラッグがほかのカテゴリと重なったら、公開サーバーに無い値の方を変え
// （writeCategories）、サイト構成のリンクも変わったスラッグに直す。
func takeCategories(ctx context.Context, q dbConn, incoming []SyncCategory, records categoryRecords, canPush bool) error {
	local, err := loadCategories(ctx, q)
	if err != nil {
		return err
	}
	edits := make([]categoryEdit, len(local))
	exists := make(map[string]bool, len(local))
	for i, c := range local {
		edits[i] = categoryEdit{id: c.ID, from: c.SyncCategory, to: c.SyncCategory}
		for _, f := range categoryFields {
			*f.value(&edits[i].public) = records[c.UID][f.name]
		}
		exists[c.UID] = true
	}
	incoming = slices.DeleteFunc(slices.Clone(incoming), func(c SyncCategory) bool {
		_, recorded := records[c.UID]
		return canPush && recorded && !exists[c.UID] // この PC で消して、まだ反映していない。
	})
	var created []string
	for i, link := range linkCategories(local, incoming) {
		theirs := incoming[i]
		if link < 0 {
			edits = append(edits, categoryEdit{to: theirs, public: theirs})
			records[theirs.UID] = categoryFieldValues(theirs)
			created = append(created, theirs.UID)
			continue
		}
		e := &edits[link]
		to, record := theirs, categoryFieldValues(theirs)
		if ch := (SyncCategoryChange{SyncCategory: e.from, Base: records[e.from.UID]}); canPush {
			to = ch.merge(theirs)
			for _, f := range categoryFields {
				if value := *f.value(&theirs); *f.value(&to) == value || !ch.differs(f, value) {
					continue
				}
				delete(record, f.name)
				if base, known := ch.Base[f.name]; known {
					record[f.name] = base
				}
			}
		}
		delete(records, e.from.UID)
		e.to, e.public, records[theirs.UID] = to, theirs, record
	}
	renames, err := writeCategories(ctx, q, edits)
	if err != nil {
		return err
	}
	if err := renameStructureCategories(ctx, q, renames); err != nil {
		return err
	}
	for _, uid := range created {
		if err := restoreCategoryArticles(ctx, q, uid); err != nil {
			return err
		}
	}
	return nil
}

// restoreCategoryArticles は、この PC で消したカテゴリ uid が公開サーバーのとおりに戻ったとき、消したときに未分類へ移した記事を戻す。
// 移した後に変えていない記事だけが分かる（カテゴリを戻すと、最後に送った・受け取った版と同じになる）。
func restoreCategoryArticles(ctx context.Context, q dbConn, uid string) error {
	res, err := q.ExecContext(ctx, `DELETE FROM deleted_categories WHERE uid = ?`, uid)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	moved, err := movedArticles(ctx, q, []string{uid}, nil)
	if err != nil || len(moved) == 0 {
		return err
	}
	raw, err := json.Marshal(moved)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `UPDATE articles SET category_id = (SELECT id FROM categories WHERE uid = ?), version = version + 1
		FROM json_each(?) j WHERE articles.id = json_extract(j.value, '$.id') AND articles.remote_fingerprint = json_extract(j.value, '$.from')`, uid, string(raw))
	return err
}

// dropDeletedCategory は、公開サーバーで消したカテゴリ uid をこの PC からも消し、公開サーバーにあった記事とゴミ箱の記事を未分類へ
// 移す。この PC で変えた（changed）カテゴリは、反映するときに残すかを尋ねるため、消さずに true を返す。この PC だけの記事（下書き
// など）が残るなら、消さずに公開サーバーに無い別のカテゴリにする（ID を付け直す。消したカテゴリの ID のままでは、公開サーバーが受け
// 付けない）。
func dropDeletedCategory(ctx context.Context, q dbConn, uid string, changed func(SyncCategory) bool) (keep bool, err error) {
	var c managedCategory
	err = sqlx.GetContext(ctx, q, &c, `SELECT id, `+categoryColumns+` FROM categories WHERE uid = ?`, uid)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil // この PC でも消した。
	} else if err != nil {
		return false, err
	}
	into, err := defaultCategoryID(ctx, q)
	if err != nil {
		return false, err
	}
	if _, err := q.ExecContext(ctx, `UPDATE articles SET category_id = ?, version = version + 1
		WHERE category_id = ? AND category_id <> ? AND (remote_fingerprint <> '' OR status = ?)`, into, c.ID, into, article.StatusDeleted); err != nil {
		return false, err
	}
	if changed(c.SyncCategory) {
		return true, nil
	}
	var used bool
	if err := sqlx.GetContext(ctx, q, &used, `SELECT EXISTS (SELECT 1 FROM articles WHERE category_id = ?)`, c.ID); err != nil {
		return false, err
	}
	if used || c.ID == into {
		_, err := q.ExecContext(ctx, `UPDATE categories SET uid = lower(hex(randomblob(16))) WHERE id = ?`, c.ID)
		return false, err
	}
	return false, removeCategory(ctx, q, c.ID, into)
}

// saveRemoteCategories は記録 saved を now に置き換える（同じなら何も書かない）。
func saveRemoteCategories(ctx context.Context, q dbConn, saved, now categoryRecords) error {
	if saved.equal(now) {
		return nil
	}
	if _, err := q.ExecContext(ctx, `DELETE FROM remote_categories`); err != nil {
		return err
	}
	for uid, values := range now {
		if err := recordRemoteCategory(ctx, q, uid, values); err != nil {
			return err
		}
	}
	return nil
}

// recordRemoteCategory はカテゴリ uid の、最後にそろった値 values（項目 → 値）を記録する。無い項目は NULL にする。
func recordRemoteCategory(ctx context.Context, q sqlx.ExecerContext, uid string, values map[string]string) error {
	columns, args := "uid", []any{uid}
	for _, f := range categoryFields {
		value, known := values[f.name]
		columns, args = columns+", "+f.name, append(args, sql.NullString{String: value, Valid: known})
	}
	_, err := q.ExecContext(ctx, `INSERT OR REPLACE INTO remote_categories (`+columns+`) VALUES (?`+strings.Repeat(", ?", len(categoryFields))+`)`, args...)
	return err
}

// recordSentCategories は、反映で送ったカテゴリ sent を、最後にそろった内容として記録する。送った後にこの PC で変えた・消したカテゴリは、
// 記録と違うため未反映のまま残る。送ったのに公開サーバーの内容 got と違うのは、利用者が公開サーバーの内容を残すと選んだ項目で、この後の
// 取り込み（alignCategories）で公開サーバーの内容になる。
func recordSentCategories(ctx context.Context, q dbConn, sent []SyncCategoryChange, got SyncCategories) error {
	for _, ch := range sent {
		var err error
		switch {
		case !ch.Deleted:
			err = recordRemoteCategory(ctx, q, ch.UID, categoryFieldValues(ch.SyncCategory))
		case hasCategory(got.All, ch.UID):
			_, err = q.ExecContext(ctx, `DELETE FROM remote_categories WHERE uid = ?`, ch.UID)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// forgetReceivedCategoryFields は、カテゴリ c（この PC の今の内容）の項目 fields のうち、公開サーバーから取り込んだままのものの、最後に
// そろった値の記録を消す（saveCategory。forgetReceivedSettings と同じ）。
func forgetReceivedCategoryFields(ctx context.Context, q sqlx.ExecerContext, c SyncCategory, fields []string) error {
	for _, f := range categoryFields {
		if !slices.Contains(fields, f.name) {
			continue
		}
		if _, err := q.ExecContext(ctx, `UPDATE remote_categories SET `+f.name+` = NULL WHERE uid = ? AND `+f.name+` = ?`, c.UID, *f.value(&c)); err != nil {
			return err
		}
	}
	return nil
}

// receiveCategory は、公開サーバーから届いた記事のカテゴリ in に当たる、この PC のカテゴリの ID を返す。まだ知らないカテゴリなら、
// この PC にも取り込む。この PC で消して、まだ反映していないカテゴリは未分類にする（反映すると公開サーバーでも同じになる）。
func receiveCategory(ctx context.Context, q dbConn, in SyncCategory) (int64, error) {
	if in.UID == "" {
		return defaultCategoryID(ctx, q)
	}
	saved, err := loadRemoteCategories(ctx, q)
	if err != nil {
		return 0, err
	}
	if saved[in.UID] == nil {
		records := maps.Clone(saved)
		if err := takeCategories(ctx, q, []SyncCategory{in}, records, true); err != nil {
			return 0, err
		}
		if err := saveRemoteCategories(ctx, q, saved, records); err != nil {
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

// settleSentCategory は、公開サーバーが記事 a を入れたカテゴリ（応答 res）に、この PC の記事と送った形 sent も揃える。送ったカテゴリと
// 違うのは、公開サーバーで消えていた（未分類に入る）か、別の PC が同じスラッグで先に作っていたとき。送っている間にこの PC で
// カテゴリを変えていれば、記事は変えない。この PC のカテゴリを公開サーバーに作ったときは、その内容を記録する。
func (s *Server) settleSentCategory(ctx context.Context, cfg remoteConfig, a *article.Article, sent *SyncArticle, res SyncSubmitResponse) error {
	placed := res.Category
	if placed == nil {
		return nil
	}
	err := s.inSentTx(ctx, cfg, func(tx *sqlx.Conn) error {
		if res.CategoryCreated {
			return recordRemoteCategory(ctx, tx, placed.UID, categoryFieldValues(*placed))
		}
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
