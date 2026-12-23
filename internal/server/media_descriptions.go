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
// 考え方は設定・カテゴリ（remote_settings.go・remote_categories.go）と同じ。PC は、公開サーバーのメディアライブラリにある画像と、最後に
// そろった説明を表 remote_media（schemaV26）に覚える。未反映の印は持たず、この PC の今の説明と項目ごとに比べて決める。
//
//   - 変えた項目だけを、覚えている値を添えて sync_settings で送る（SyncSettings.MediaChanges）。設定・カテゴリと同じ1回の要求なので、
//     ほかの PC でも変えていれば、同じ画面でまとめて選べ、選ぶまでは何も変わらない。
//   - 公開サーバーから受け取るとき（alignMedia）は、変えていない項目だけを公開サーバーの値にし、変えた項目の記録は進めない。
//   - つないだとき（つなぎ直したとき・前の版から上げたときも）にこの PC にあった画像は、公開サーバーにあるかも、最後にそろった説明も、まだ
//     分からない（on_server が NULL。resetRemoteMedia・schemaV26）。取り込みで確かめるまでは、もう届いているかもしれないため、未反映と
//     言わず（unsentKinds）、公開サーバーの画像を消せない招待では消せない（lockedMedia。あれば公開サイトに残り、取り込み直せなくなる）。
//   - タグは1つずつが項目。付いているかいないかの2通りしかなく、2人が同じタグを変えれば同じ結果になるため、尋ねずに両方の付け外しを
//     合わせる（mergeTags）。
//   - 行の無い画像は、公開サーバーに無い。ギャラリーに要るものだけを、ファイルといっしょに送る（pushRemoteMedia）。ほかの画像の説明は、
//     届け先が無いため未反映に数えない。
//   - 届いたものとして記録し、知らせるのは、公開サーバーが受け取ったと答えたものだけ（SyncSettingsResponse.Received）。
//   - ほかの PC で消した画像は、公開サーバーでは消えたままにする。この PC の画像と説明は残し、送らず、未反映にも数えない。だれの内容も
//     失われないため尋ねない。また使うなら、新しくアップロードすれば（別の ID の画像として）届く。

// mediaField は画像の、1つずつそろえる項目。name は表の列と画面の欄の名前、label はメディアライブラリの見出し（i18n のキー）、limit は
// 文字数の上限。
type mediaField struct {
	name, label string
	limit       int
	clean       func(string) string
	value       func(*mediaMeta) *string
	record      func(*remoteMediaRecord) *sql.NullString
}

var mediaFields = []mediaField{
	{"alt", "media_alt_text", maxMediaAltRunes, strings.TrimSpace,
		func(m *mediaMeta) *string { return &m.Alt }, func(r *remoteMediaRecord) *sql.NullString { return &r.Alt }},
	{"caption", "media_caption", maxMediaCaptionRunes, func(v string) string { return strings.TrimSpace(normalizeNewlines(v)) },
		func(m *mediaMeta) *string { return &m.Caption }, func(r *remoteMediaRecord) *sql.NullString { return &r.Caption }},
	{mediaTagsField, "label_tags", maxMediaTagsRunes, normalizeMediaTags,
		func(m *mediaMeta) *string { return &m.AITags }, func(r *remoteMediaRecord) *sql.NullString { return &r.AITags }},
}

// mediaTagsField はタグの項目の名前。
const mediaTagsField = "ai_tags"

func mediaFieldFor(name string) (mediaField, bool) {
	i := slices.IndexFunc(mediaFields, func(f mediaField) bool { return f.name == name })
	if i < 0 {
		return mediaField{}, false
	}
	return mediaFields[i], true
}

// fits は、整えた値 value が文字数の上限に収まるか。
func (f mediaField) fits(value string) bool { return utf8.RuneCountInString(value) <= f.limit }

// same は a と b が同じ内容か。タグは並び順を問わない。
func (f mediaField) same(a, b string) bool {
	if f.name != mediaTagsField || a == b {
		return a == b
	}
	x, y := mediaTagList(a), mediaTagList(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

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
func normalizeMediaChanges(in []SyncSettingChange) ([]SyncSettingChange, error) {
	changes := slices.Clone(in)
	seen := make(map[string]bool, len(changes))
	for i, ch := range changes {
		id, name, _ := parseConflictKey(conflictMedia, ch.Key)
		f, ok := mediaFieldFor(name)
		if !ok || !syncArticleIDPattern.MatchString(id) || seen[ch.Key] {
			return nil, echo.NewHTTPError(http.StatusBadRequest, "画像の項目が正しくありません: "+ch.Key)
		}
		seen[ch.Key] = true
		if changes[i].Value = f.clean(ch.Value); !f.fits(changes[i].Value) {
			return nil, syncSettingInvalid(fmt.Sprintf("画像 %s の%sは%d文字以内にしてください", id, i18n.Translate(string(i18n.JA), f.label), f.limit))
		}
	}
	return changes, nil
}

// changedMediaIDs は変更 changes の画像の ID を返す。
func changedMediaIDs(changes []SyncSettingChange) []string {
	ids := make([]string, 0, len(changes))
	for _, ch := range changes {
		id, _, _ := parseConflictKey(conflictMedia, ch.Key)
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// checkMediaConflicts は、届いた画像の変更 changes の重なりを check に集め、説明が変わる画像の変えた後の説明を返す（公開サーバーの内容を
// 残すと選んだ項目は、公開サーバーの値のまま）。公開サーバーに無い画像の変更は受け取らない（PC は応答で、消したのか無いだけなのかを知る）。
func checkMediaConflicts(ctx context.Context, q dbConn, changes []SyncSettingChange, check *conflictCheck) (map[string]mediaMeta, error) {
	if len(changes) == 0 {
		return nil, nil
	}
	saved, err := loadMediaRecords(ctx, q, changedMediaIDs(changes))
	if err != nil {
		return nil, err
	}
	edits := make(map[string]mediaMeta)
	for _, ch := range changes {
		id, name, _ := parseConflictKey(conflictMedia, ch.Key)
		row, ok := saved[id]
		if !ok {
			continue
		}
		meta, edited := edits[id]
		if !edited {
			meta = row.meta()
		}
		f, _ := mediaFieldFor(name)
		theirs, value := *f.value(&meta), ch.Value
		moved := ch.Base == nil || !f.same(theirs, *ch.Base)
		if name == mediaTagsField && ch.Base != nil {
			if merged := mergeTags(*ch.Base, ch.Value, theirs); f.fits(merged) {
				value, moved = merged, false
			}
		}
		if check.apply(SyncConflict{Key: ch.Key, Value: theirs, Set: true}, f.same(value, theirs), moved) {
			*f.value(&meta) = value
			edits[id] = meta
		}
	}
	return edits, nil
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

// remoteMediaRecord は、公開サーバーのメディアライブラリの画像1つと、最後にそろった説明（表 remote_media の1行）。
type remoteMediaRecord struct {
	ID string `db:"media_id"`
	// Alt・Caption・AITags は、最後にそろった値が分からなければ NULL。
	Alt     sql.NullString `db:"alt"`
	Caption sql.NullString `db:"caption"`
	AITags  sql.NullString `db:"ai_tags"`
	// OnServer は公開サーバーにあるか。false は、ほかの PC が消した画像。NULL は、まだ確かめていない（schemaV26）。
	OnServer sql.NullBool `db:"on_server"`
}

// changes は、この PC の今の説明 meta のうち、最後にそろった値から変えた項目を返す。
func (r remoteMediaRecord) changes(meta mediaMeta) []SyncSettingChange {
	var out []SyncSettingChange
	for _, f := range mediaFields {
		base, value := *f.record(&r), *f.value(&meta)
		if base.Valid && f.same(value, base.String) {
			continue
		}
		ch := SyncSettingChange{Key: conflictKey(conflictMedia, r.ID, f.name), Value: value}
		if base.Valid {
			ch.Base = &base.String
		}
		out = append(out, ch)
	}
	return out
}

// resetRemoteMedia は記録を、公開サーバーにつないだばかりの状態に戻す。この PC の画像は、公開サーバーにあるかも、最後にそろった説明も
// 分からないものとする。connected が false（接続をやめた）なら空にする。
func resetRemoteMedia(q sqlx.Execer, connected bool) error {
	if _, err := q.Exec(`DELETE FROM remote_media`); err != nil || !connected {
		return err
	}
	_, err := q.Exec(`INSERT INTO remote_media (media_id) SELECT id FROM media`)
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

// pendingMediaChanges は、公開サーバーへ送る画像の説明の変更と、比べたときの記録を返す。ほかの PC で消した画像と、公開サーバーに無い画像の
// 変更は、届け先が無いため含めない。
func pendingMediaChanges(ctx context.Context, q sqlx.QueryerContext) ([]SyncSettingChange, mediaRecords, error) {
	var ids []string
	if err := sqlx.SelectContext(ctx, q, &ids, `SELECT m.id FROM media m JOIN remote_media r ON r.media_id = m.id
		WHERE r.on_server IS NOT 0 AND (m.alt IS NOT r.alt OR m.caption IS NOT r.caption OR m.ai_tags IS NOT r.ai_tags) ORDER BY m.rowid`); err != nil {
		return nil, nil, fmt.Errorf("server: compare media: %w", err)
	}
	if len(ids) == 0 {
		return nil, nil, nil
	}
	local, err := loadMediaRecords(ctx, q, ids)
	if err != nil {
		return nil, nil, err
	}
	records, err := loadRemoteMedia(ctx, q, ids)
	if err != nil {
		return nil, nil, err
	}
	var changes []SyncSettingChange
	for _, id := range ids {
		changes = append(changes, records[id].changes(local[id].meta())...)
	}
	return changes, records, nil
}

// saveMediaMeta は画像 id の説明を保存する。開いたときの説明 opened（nil なら今の説明）から利用者が変えた項目だけを meta の値にし、開いた
// 後に公開サーバーから届いた説明を、変えていない欄の古い値で戻さない。変えた項目にも、開いた後に届いた値があれば、利用者はそれを見て
// いないため、最後にそろった値の記録を消し、反映するときに重なりとして尋ねる（設定の saveOpenedSettings と同じ）。タグは1つずつの付け外し
// だけを行う。画像が無ければ sql.ErrNoRows、合わせたタグが長すぎれば *localizedError を返す。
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
		next := row.meta()
		if opened == nil {
			opened = &mediaMeta{next.Alt, next.Caption, next.AITags}
		}
		for _, f := range mediaFields {
			from, to, now := *f.value(opened), *f.value(&meta), *f.value(&next)
			switch {
			case f.same(from, to):
				continue
			case f.name == mediaTagsField:
				if to = mergeTags(from, to, now); !f.fits(to) {
					return newLocalizedError("media_err_tags_too_long", f.limit)
				}
			case now != from && now != to:
				if _, err := tx.ExecContext(ctx, `UPDATE remote_media SET `+f.name+` = NULL WHERE media_id = ? AND `+f.name+` = ?`, id, now); err != nil {
					return err
				}
			}
			*f.value(&next) = to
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
	// sent は、送って片づいた説明（公開サーバーが受け取ったもの。settledMedia。取り込みなら nil）。
	sent []SyncSettingChange
}

// settledMedia は、送った説明の変更 changes のうち、公開サーバーが受け取った received のものと、利用者が公開サーバーの内容を残すと選んだ
// ものを返す。どちらでもない変更は、公開サーバーに無い画像のもので、届いていない。
func settledMedia(changes []SyncSettingChange, received []string, choices []SyncConflictChoice) []SyncSettingChange {
	var out []SyncSettingChange
	for _, ch := range changes {
		if slices.Contains(received, ch.Key) || slices.ContainsFunc(choices, func(c SyncConflictChoice) bool { return c.Keep && c.Key == ch.Key }) {
			out = append(out, ch)
		}
	}
	return out
}

// alignMedia は、この PC のメディアライブラリを公開サーバー cfg の画像の状態 in にそろえ、記録を進める。結果を res に足し、画像・動画の
// ファイルのうちこの PC に無いものを取得の待ち行列に入れる。res は nil でもよい。
//
//   - この PC に無い画像は登録する。この PC で消した画像は登録しない（公開サーバーから消せていなくても）。
//   - この PC で変えていない項目は公開サーバーの値にし、変えた項目とその記録は残す（設定の alignSettings と同じ）。最後にそろった値が
//     分からず、公開サーバーと違う項目は、反映するときに尋ねるため残す。説明を送れない招待の PC では、尋ねても届けられず、残すと後の変更も
//     受け取れなくなるため、つないでから・前の版から上げてから初めて比べたときに、公開サーバーの値にする。反映の後（in.sent）は、
//     送った値を先に記録する。送った後に変えた項目は記録と違うため未反映のまま残り、公開サーバーの内容を残すと選んだ項目は、変えていない
//     項目として公開サーバーの値になる。
//   - ほかの PC が消した画像は、この PC の記事が使っているかもしれないため消さない。消えたことだけを覚え、最後にそろった説明はそのままに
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
	sent := make(map[string][]SyncSettingChange)
	for _, ch := range in.sent {
		id, _, _ := parseConflictKey(conflictMedia, ch.Key)
		sent[id] = append(sent[id], ch)
	}
	files, canSend := make(map[string][]string), s.canSendContent(cfg)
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
			record, recorded := records[id]
			stale := record != in.records[id]
			take := recorded && !record.OnServer.Valid && !canSend
			record.ID = id
			theirs, found := items[id]
			row, exists := local[id]
			for _, ch := range sent[id] {
				_, name, _ := parseConflictKey(conflictMedia, ch.Key)
				f, _ := mediaFieldFor(name)
				*f.record(&record) = sql.NullString{String: ch.Value, Valid: true}
			}
			switch {
			case !exists && slices.Contains(removed, id):
				if found {
					res.Skipped++
				}
				continue
			case stale:
				if len(sent[id]) == 0 {
					continue
				}
			case found:
				record.OnServer = sql.NullBool{Bool: true, Valid: true}
				if !exists {
					if err := s.addRemoteMedia(ctx, tx, theirs); err != nil {
						return err
					}
					res.Added++
					row = mediaRecord{Alt: theirs.Alt, Caption: theirs.Caption, AITags: theirs.AITags}
					files[id] = theirs.files()
				} else {
					files[id] = row.fileNames()
				}
				mine, server := row.meta(), theirs.meta()
				for _, f := range mediaFields {
					value, base := *f.value(&server), f.record(&record)
					if own := f.value(&mine); take || f.same(*own, value) || base.Valid && f.same(*own, base.String) {
						*own, *base = value, sql.NullString{String: value, Valid: true}
					}
				}
				if mine != row.meta() {
					if err := writeMediaMeta(ctx, tx, id, mine); err != nil {
						return err
					}
					res.Updated++
				}
			case exists && slices.Contains(in.Hidden, id):
				record.OnServer = sql.NullBool{Bool: true, Valid: true}
			case exists && slices.Contains(in.Deleted, id):
				record.OnServer = sql.NullBool{Bool: false, Valid: true}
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

// lockedMedia は、この PC では消せない画像（公開サーバーにあるか、まだ確かめていないもの）と、その理由（辞書のキー）を返す。設定を反映できる
// PC では空。消しても公開サーバーに残るため、削除のボタンの代わりに理由を出し、受け付けない（カテゴリの lockedCategories と同じ）。
func (s *Server) lockedMedia(ctx context.Context) (map[string]string, error) {
	if !s.siteSettingsReadOnly() {
		return nil, nil
	}
	records, err := loadRemoteMedia(ctx, s.db, nil)
	if err != nil {
		return nil, err
	}
	locked := make(map[string]string, len(records))
	for id, r := range records {
		switch {
		case !r.OnServer.Valid:
			locked[id] = "media_delete_unchecked"
		case r.OnServer.Bool:
			locked[id] = "media_delete_locked"
		}
	}
	return locked, nil
}
