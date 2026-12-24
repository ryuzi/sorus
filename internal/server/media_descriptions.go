package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/i18n"
	"sorus/internal/image"
)

// 画像の説明（代替テキスト・キャプション・タグ）を、PC と公開サーバーの間でそろえる。
//
// PC は、公開サーバーのメディアライブラリにある画像と、公開サーバーから最後に受け取った説明を表 remote_media（schemaV26）に覚える。
// 未反映の印は持たず、この PC の今の説明と比べて決める。
//
//   - 送るのも受け取るのも、変えた欄だけ（mergeMediaMeta）。設定・カテゴリと違い、どちらの内容にするかは尋ねない。短く、書き直せるため、
//     2人が同じ欄を変えたら、後から反映した方が残る。タグは1つずつが項目で、両方の付け外しを合わせる。
//   - 最後に受け取った値が分からない欄（つないだばかり・前の版から上げた）は、公開サーバーに内容があればそれにし、空ならこの PC の内容を送る
//     （remoteMediaRecord.base）。分かる前にこの PC で変えた欄は、変える前の値を覚えて、変えた欄として残す（beforeMediaEdit）。
//   - 公開サーバーにあると分かった画像は、消せない招待の PC では消せない（lockedMedia）。説明を送れない招待（執筆者）の PC では、
//     説明も見るだけにする（mediaViewOnly）。
//   - 公開サーバーに無い画像は、ギャラリーに要るものだけを、ファイルといっしょに送る（pushRemoteMedia）。ほかの画像の説明は、届け先が
//     無いため未反映に数えない。
//   - ほかの PC で消した画像は、公開サーバーでは消えたままにする。この PC の画像と説明は残し、送らず、未反映にも数えない。また使うなら、
//     新しくアップロードすれば（別の ID の画像として）届く。

func mediaTagList(tags string) []string { return splitMediaTags(normalizeMediaTags(tags)) }

// mergeTags は、base から mine への付け外しを theirs にも行う。
func mergeTags(base, mine, theirs string) string {
	before, after := mediaTagList(base), mediaTagList(mine)
	out := slices.DeleteFunc(mediaTagList(theirs), func(tag string) bool {
		return slices.Contains(before, tag) && !slices.Contains(after, tag)
	})
	for _, tag := range after {
		if !slices.Contains(before, tag) && !slices.Contains(out, tag) {
			out = append(out, tag)
		}
	}
	return strings.Join(out, ", ")
}

// mergeMediaMeta は、base から mine へ変えた欄だけを theirs に書いた説明を返す。合わせたタグが長すぎれば、mine のタグにする。
func mergeMediaMeta(base, mine, theirs mediaMeta) mediaMeta {
	if mine.Alt != base.Alt {
		theirs.Alt = mine.Alt
	}
	if mine.Caption != base.Caption {
		theirs.Caption = mine.Caption
	}
	if theirs.AITags = mergeTags(base.AITags, mine.AITags, theirs.AITags); utf8.RuneCountInString(theirs.AITags) > maxMediaTagsRunes {
		theirs.AITags = mine.AITags
	}
	return theirs
}

func (m mediaRecord) meta() mediaMeta {
	return mediaMeta{Alt: m.Alt, Caption: m.Caption, AITags: m.AITags}
}

func (m SyncMedia) meta() mediaMeta {
	return mediaMeta{Alt: m.Alt, Caption: m.Caption, AITags: m.AITags}
}

// loadMediaRecords は、画像 ids のうち記録のあるものを返す（ID・ファイルの場所・説明）。
func loadMediaRecords(ctx context.Context, q sqlx.QueryerContext, ids []string) (map[string]mediaRecord, error) {
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	var rows []mediaRecord
	if err := sqlx.SelectContext(ctx, q, &rows, `SELECT id, filename, path_original, path_large, path_medium, path_small, mime_type,
			alt, caption, ai_tags FROM media WHERE id IN (SELECT value FROM json_each(?))`, string(list)); err != nil {
		return nil, fmt.Errorf("server: read media: %w", err)
	}
	out := make(map[string]mediaRecord, len(rows))
	for _, r := range rows {
		out[r.ID] = r
	}
	return out, nil
}

// deletedMedia は、画像 ids のうちここで消したもの（墓標があり、記録の無いもの）を返す。
func deletedMedia(ctx context.Context, q sqlx.QueryerContext, ids []string) ([]string, error) {
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	var deleted []string
	if err := sqlx.SelectContext(ctx, q, &deleted, `SELECT media_id FROM media_tombstones
		WHERE media_id IN (SELECT value FROM json_each(?)) AND media_id NOT IN (SELECT id FROM media) ORDER BY media_id`, string(list)); err != nil {
		return nil, fmt.Errorf("server: read deleted media: %w", err)
	}
	return deleted, nil
}

func writeMediaMeta(ctx context.Context, q sqlx.ExecerContext, id string, meta mediaMeta) error {
	_, err := q.ExecContext(ctx, `UPDATE media SET alt = ?, caption = ?, ai_tags = ? WHERE id = ?`, meta.Alt, meta.Caption, meta.AITags, id)
	return err
}

// --- 公開サーバー（受け取る側） ---

// normalizeMediaChanges は sync_settings の画像の変更を検査し、値を整えて返す。
func normalizeMediaChanges(in []SyncMediaChange) ([]SyncMediaChange, error) {
	changes := slices.Clone(in)
	seen := make(map[string]bool, len(changes))
	for i, ch := range changes {
		if !syncArticleIDPattern.MatchString(ch.ID) || seen[ch.ID] {
			return nil, echo.NewHTTPError(http.StatusBadRequest, "画像の変更が正しくありません: "+ch.ID)
		}
		seen[ch.ID] = true
		var invalid *localizedError
		if changes[i].Value, invalid = newMediaMeta(ch.Value.Alt, ch.Value.Caption, ch.Value.AITags); invalid != nil {
			return nil, syncSettingInvalid(fmt.Sprintf("画像 %s: %s", ch.ID, invalid.text(string(i18n.JA))))
		}
	}
	return changes, nil
}

// changedMediaIDs は変更 changes の画像の ID を返す。
func changedMediaIDs(changes []SyncMediaChange) []string {
	ids := make([]string, len(changes))
	for i, ch := range changes {
		ids[i] = ch.ID
	}
	return ids
}

// applyMediaChanges は、届いた画像の変更 changes を書き、説明が変わった画像があるかを返す。公開サーバーに無い画像の変更は何もしない
// （PC は応答で、消したのか無いだけなのかを知る）。
func applyMediaChanges(ctx context.Context, q dbConn, changes []SyncMediaChange) (changed bool, err error) {
	saved, err := loadMediaRecords(ctx, q, changedMediaIDs(changes))
	if err != nil {
		return false, err
	}
	for _, ch := range changes {
		row, ok := saved[ch.ID]
		next := mergeMediaMeta(ch.Base, ch.Value, row.meta())
		if !ok || next == row.meta() {
			continue
		}
		if err := writeMediaMeta(ctx, q, ch.ID, next); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

// mediaState は画像 ids の、公開サーバーでのいまの状態を返す。
func mediaState(ctx context.Context, q sqlx.QueryerContext, ids []string) (SyncMediaState, error) {
	state := SyncMediaState{Items: []SyncMedia{}}
	if len(ids) == 0 {
		return state, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return state, err
	}
	var rows []fetchedMediaRow
	if err := sqlx.SelectContext(ctx, q, &rows, `SELECT `+fetchedMediaColumns+` FROM media m
		WHERE m.id IN (SELECT value FROM json_each(?)) ORDER BY m.rowid`, string(list)); err != nil {
		return state, fmt.Errorf("server: read media state: %w", err)
	}
	for _, r := range rows {
		state.Items = append(state.Items, r.syncMedia())
	}
	state.Deleted, err = deletedMedia(ctx, q, ids)
	return state, err
}

// --- PC（送る側） ---

// remoteMediaRecord は、公開サーバーのメディアライブラリの画像1つと、最後に受け取った説明（表 remote_media の1行）。
type remoteMediaRecord struct {
	ID string `db:"media_id"`
	// Alt・Caption・AITags は、最後に受け取った値が分からなければ NULL。公開サーバーにあると分かった画像では、どれも分かっている。
	Alt     sql.NullString `db:"alt"`
	Caption sql.NullString `db:"caption"`
	AITags  sql.NullString `db:"ai_tags"`
	// OnServer は、公開サーバーにあると分かっていれば true、ほかの PC が消していれば false、どちらとも分かっていなければ NULL。
	OnServer sql.NullBool `db:"on_server"`
}

// receivedMedia は、公開サーバーにある画像 id の説明 meta を受け取った記録。
func receivedMedia(id string, meta mediaMeta) remoteMediaRecord {
	value := func(v string) sql.NullString { return sql.NullString{String: v, Valid: true} }
	return remoteMediaRecord{id, value(meta.Alt), value(meta.Caption), value(meta.AITags), sql.NullBool{Bool: true, Valid: true}}
}

// base は、この PC の説明 mine のどの欄を変えたかを決めるもとの値。最後に受け取った値が分からない欄は、公開サーバーの値 theirs に内容が
// あれば変えていないもの、空なら変えたものとする。
func (r remoteMediaRecord) base(mine, theirs mediaMeta) mediaMeta {
	value := func(last sql.NullString, mine, theirs string) string {
		if !last.Valid && theirs != "" {
			return mine
		}
		return last.String
	}
	return mediaMeta{value(r.Alt, mine.Alt, theirs.Alt), value(r.Caption, mine.Caption, theirs.Caption), value(r.AITags, mine.AITags, theirs.AITags)}
}

// resetRemoteMedia は、接続先が変わったときに、記録を公開サーバーにつないだばかりの状態に戻す。この PC の画像は、公開サーバーにあるかも、
// その説明も分からないものとし、次の取り込みで確かめる。まだ送っていない欄の、変える前の値だけは残す（beforeMediaEdit）。
func resetRemoteMedia(ctx context.Context, q sqlx.ExecerContext) error {
	_, err := q.ExecContext(ctx, `UPDATE remote_media AS r SET on_server = NULL, alt = NULLIF(r.alt, m.alt), caption = NULLIF(r.caption, m.caption),
			ai_tags = NULLIF(r.ai_tags, m.ai_tags) FROM media m WHERE m.id = r.media_id;
		INSERT OR IGNORE INTO remote_media (media_id) SELECT id FROM media`)
	return err
}

// mediaRecords は公開サーバーの画像の記録（ID → 記録）。
type mediaRecords map[string]remoteMediaRecord

// loadRemoteMedia は画像 ids（nil ならすべて）の記録を返す。
func loadRemoteMedia(ctx context.Context, q sqlx.QueryerContext, ids []string) (mediaRecords, error) {
	query, args := `SELECT media_id, alt, caption, ai_tags, on_server FROM remote_media`, []any{}
	if ids != nil {
		list, err := json.Marshal(ids)
		if err != nil {
			return nil, err
		}
		query, args = query+` WHERE media_id IN (SELECT value FROM json_each(?))`, append(args, string(list))
	}
	var rows []remoteMediaRecord
	if err := sqlx.SelectContext(ctx, q, &rows, query, args...); err != nil {
		return nil, fmt.Errorf("server: read remote media records: %w", err)
	}
	records := make(mediaRecords, len(rows))
	for _, r := range rows {
		records[r.ID] = r
	}
	return records, nil
}

// pendingMediaChanges は、公開サーバーにある画像のうち、この PC で説明を変えたものを返す。
func pendingMediaChanges(ctx context.Context, q sqlx.QueryerContext) ([]SyncMediaChange, error) {
	var rows []struct {
		mediaRecord
		BaseAlt     string `db:"base_alt"`
		BaseCaption string `db:"base_caption"`
		BaseTags    string `db:"base_tags"`
	}
	if err := sqlx.SelectContext(ctx, q, &rows, `SELECT m.id, m.alt, m.caption, m.ai_tags, r.alt AS base_alt, r.caption AS base_caption, r.ai_tags AS base_tags
		FROM media m JOIN remote_media r ON r.media_id = m.id
		WHERE r.on_server = 1 AND (m.alt, m.caption, m.ai_tags) <> (r.alt, r.caption, r.ai_tags) ORDER BY m.rowid`); err != nil {
		return nil, fmt.Errorf("server: compare media: %w", err)
	}
	var changes []SyncMediaChange
	for _, r := range rows {
		ch := SyncMediaChange{ID: r.ID, Base: mediaMeta{r.BaseAlt, r.BaseCaption, r.BaseTags}, Value: r.meta()}
		if mergeMediaMeta(ch.Base, ch.Value, ch.Base) != ch.Base { // タグの並び順だけの違いは送らない。
			changes = append(changes, ch)
		}
	}
	return changes, nil
}

// beforeMediaEdit は、この PC で画像 id の説明を next に変える前に、同じトランザクションの中で呼ぶ。説明を見るだけの画像なら
// *localizedError を返す。最後に受け取った値の分からない欄を変えるなら、変える前の値を覚え、取り込みで公開サーバーの値に戻らないようにする。
func (s *Server) beforeMediaEdit(ctx context.Context, q dbConn, id string, next mediaMeta) error {
	if s.mediaViewOnly() {
		if records, err := loadRemoteMedia(ctx, q, []string{id}); err != nil {
			return err
		} else if records[id].OnServer.Bool {
			return newLocalizedError("media_view_only")
		}
	}
	_, err := q.ExecContext(ctx, `INSERT INTO remote_media (media_id, alt, caption, ai_tags)
		SELECT id, CASE WHEN alt <> ?2 THEN alt END, CASE WHEN caption <> ?3 THEN caption END, CASE WHEN ai_tags <> ?4 THEN ai_tags END FROM media WHERE id = ?1
		ON CONFLICT(media_id) DO UPDATE SET alt = COALESCE(alt, excluded.alt), caption = COALESCE(caption, excluded.caption),
			ai_tags = COALESCE(ai_tags, excluded.ai_tags)`, id, next.Alt, next.Caption, next.AITags)
	return err
}

// saveMediaMeta は画像 id の説明を保存する。開いたときの説明 opened（nil なら今の説明）から利用者が変えた欄だけを meta の値にし、開いた
// 後に公開サーバーから届いた説明を、変えていない欄の古い値で戻さない。画像が無ければ sql.ErrNoRows、この PC では見るだけの
// 画像なら *localizedError を返す。
func (s *Server) saveMediaMeta(ctx context.Context, id string, opened *mediaMeta, meta mediaMeta) error {
	return s.immediateTx(ctx, func(tx *sqlx.Conn) error {
		rows, err := loadMediaRecords(ctx, tx, []string{id})
		if err != nil {
			return err
		}
		row, ok := rows[id]
		if !ok {
			return sql.ErrNoRows
		}
		now := row.meta()
		if opened == nil {
			opened = &now
		}
		next := mergeMediaMeta(*opened, meta, now)
		if err := s.beforeMediaEdit(ctx, tx, id, next); err != nil {
			return err
		}
		return writeMediaMeta(ctx, tx, id, next)
	})
}

// mediaAlignment は alignMedia に渡す、公開サーバーの画像のいまの状態。
type mediaAlignment struct {
	SyncMediaState
	// asked は状態を尋ねた画像。応答のどこにも無ければ、公開サーバーに無い。一覧を読んだときは nil（ほかのページにあるかもしれない）。
	asked []string
	// records は尋ねる前の記録。応答を待つ間に別の反映・取り込みで記録が進んだ画像は、古い状態で戻さない。
	records mediaRecords
	// sent は送った説明（画像の ID → 説明。取り込みなら nil）。
	sent map[string]mediaMeta
}

// alignMedia は、この PC のメディアライブラリを公開サーバー cfg の画像の状態 in にそろえ、記録を進める。結果を res に足し、画像・動画の
// ファイルのうちこの PC に無いものを取得の待ち行列に入れる。res は nil でもよい。
//
//   - この PC に無い画像は登録する。この PC で消した画像は登録しない（公開サーバーから消せていなくても）。
//   - この PC で変えた欄は残し、ほかは公開サーバーの値にする。送った説明（in.sent）は、送った後に変えた欄だけが残る。
//   - ほかの PC が消した画像は、この PC の記事が使っているかもしれないため消さない。消えたことだけを覚え、最後に受け取った説明はそのままに
//     する（公開サーバーが消す前のバックアップに戻ったとき、その後に変えた説明が未反映に戻る）。
func (s *Server) alignMedia(ctx context.Context, cfg remoteConfig, in mediaAlignment, res *RemoteMediaSyncResult) error {
	if res == nil {
		res = new(RemoteMediaSyncResult)
	}
	var ids []string
	items := make(map[string]SyncMedia, len(in.Items))
	for _, m := range in.Items {
		// 公開サーバーが sync_media で受け付けるのと同じ形の記録だけを取り込む（ファイル名の無い記録・長すぎる説明などは読み飛ばす）。
		norm, err := normalizeSyncMedia([]SyncMedia{m})
		if err != nil || items[norm[0].ID].ID != "" {
			res.Skipped++
			continue
		}
		items[norm[0].ID] = norm[0]
		ids = append(ids, norm[0].ID)
	}
	for _, id := range in.asked {
		if items[id].ID == "" {
			ids = append(ids, id)
		}
	}
	files := make(map[string][]string)
	err := s.inRemoteTx(ctx, cfg, func(tx *sqlx.Conn) error {
		records, err := loadRemoteMedia(ctx, tx, ids)
		if err != nil {
			return err
		}
		local, err := loadMediaRecords(ctx, tx, ids)
		if err != nil {
			return err
		}
		removed, err := deletedMedia(ctx, tx, ids)
		if err != nil {
			return err
		}
		for _, id := range ids {
			record := records[id]
			theirs, found := items[id]
			row, exists := local[id]
			switch {
			case !exists && slices.Contains(removed, id):
				if found {
					res.Skipped++
				}
				continue
			case record != in.records[id]:
				continue
			case found && !exists:
				if err := s.addRemoteMedia(ctx, tx, theirs); err != nil {
					return err
				}
				res.Added++
				files[id] = theirs.files()
				record = receivedMedia(id, theirs.meta())
			case found:
				files[id] = row.fileNames()
				mine := row.meta()
				base, sent := in.sent[id]
				if !sent {
					base = record.base(mine, theirs.meta())
				}
				if next := mergeMediaMeta(base, mine, theirs.meta()); next != mine {
					if err := writeMediaMeta(ctx, tx, id, next); err != nil {
						return err
					}
					res.Updated++
				}
				record = receivedMedia(id, theirs.meta())
			case exists && slices.Contains(in.Hidden, id):
				record = receivedMedia(id, row.meta()) // 説明は受け取れない。この PC のものと同じとしておく。
			case exists && slices.Contains(in.Deleted, id):
				record.ID, record.OnServer = id, sql.NullBool{Valid: true}
			default:
				if _, err := tx.ExecContext(ctx, `DELETE FROM remote_media WHERE media_id = ?`, id); err != nil {
					return err
				}
				continue
			}
			if record == records[id] {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO remote_media (media_id, alt, caption, ai_tags, on_server) VALUES (?, ?, ?, ?, ?)`,
				id, record.Alt, record.Caption, record.AITags, record.OnServer); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("server: remote media: %w", err)
	}
	for _, id := range ids {
		res.Files += s.enqueueRemoteFiles(cfg, id, remoteMediaFetchOrder(files[id]))
	}
	return nil
}

// addRemoteMedia は公開サーバーの画像の記録 m を、この PC のメディアライブラリに登録する（登録した人は分からないため空）。
func (s *Server) addRemoteMedia(ctx context.Context, q sqlx.ExecerContext, m SyncMedia) error {
	path := func(name string) string {
		if name == "" {
			return ""
		}
		return filepath.ToSlash(filepath.Join(s.cfg.UploadDir, name))
	}
	var takenAt any
	if m.TakenAt != nil {
		takenAt = m.TakenAt.Format(image.TakenAtLayout)
	}
	if _, err := q.ExecContext(ctx, `INSERT INTO media (id, filename, path_original, path_large, path_medium,
			path_small, width, height, mime_type, uploaded_by, alt, caption, ai_tags, created_at, taken_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?, ?, ?)`,
		m.ID, m.Filename, path(m.PathOriginal), path(m.PathLarge), path(m.PathMedium), path(m.PathSmall),
		m.Width, m.Height, m.MimeType, m.Alt, m.Caption, m.AITags, m.CreatedAt.UTC().Format(image.TakenAtLayout), takenAt); err != nil {
		return fmt.Errorf("add %s: %w", m.ID, err)
	}
	return nil
}

// lockedMedia は、この PC では消せない画像（公開サーバーにあると分かっているもの）の ID を返す。設定を反映できる PC では空。消しても公開
// サーバーに残るため、削除のボタンの代わりに理由を出し、受け付けない（カテゴリの lockedCategories と同じ）。
func (s *Server) lockedMedia(ctx context.Context) (map[string]bool, error) {
	if !s.siteSettingsReadOnly() {
		return nil, nil
	}
	records, err := loadRemoteMedia(ctx, s.db, nil)
	if err != nil {
		return nil, err
	}
	locked := make(map[string]bool, len(records))
	for id, r := range records {
		locked[id] = r.OnServer.Bool
	}
	return locked, nil
}

// mediaViewOnly は、この PC の招待では画像の説明を送れない（執筆者）ため、公開サーバーにある画像の説明・タグを見るだけにするか。
func (s *Server) mediaViewOnly() bool {
	return s.siteSettingsReadOnly() && !s.canSendContent(s.loadRemoteConfig())
}
