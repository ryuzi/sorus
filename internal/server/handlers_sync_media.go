package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/image"
	"sorus/internal/video"
)

// 公開サーバーが受け取るメディアライブラリの記録（sync_media）。公開サイトのフォトギャラリーは media の行を
// タグで引くため、PC はギャラリーに使う画像の記録とファイルをこの action で送る（handlers_remote_media.go）。
// 動画（MP4・WebM）の記録とファイルも、アップロードと同じ検査（validateSyncImages）で受け取る。
//
// 逆向きに、公開サーバーの記録を PC へ渡す fetch_media（AI アプリが公開サーバーで登録した画像を PC のメディアライブラリに
// 取り込む）と、PC で消した画像を公開サーバーからも消す delete_media もここで扱う。

const (
	// maxSyncMediaItems は sync_media の1回の要求で受け付ける記録の数。画像・動画のファイルは別に maxSyncImages まで。
	maxSyncMediaItems = 200
	// maxSyncMediaFilenameRunes は記録の元のファイル名の最大文字数。
	maxSyncMediaFilenameRunes = 255
	// maxSyncMediaMIMERunes は記録の MIME タイプの最大文字数。
	maxSyncMediaMIMERunes = 100
	// maxSyncMediaDimension は記録の幅・高さとして受け付ける最大値。
	maxSyncMediaDimension = 100000
	// maxSyncMediaTags は sync_media の1回の要求で、タグを外す対象として受け付けるタグの数（TagMediaIDs）。
	maxSyncMediaTags = 100
	// maxSyncMediaTagIDs は TagMediaIDs の1つのタグに並べられる画像 ID の数。これより多いタグは、PC がタグを外す
	// 対象にしない（送らない）。
	maxSyncMediaTagIDs = 5000
)

// syncMedia は sync_media を処理する。記録と画像ファイルをすべて検査してから、画像ファイルを保存し、参照する画像ファイルが
// そろっている記録だけを同じ ID で保存（UPSERT）する。そろっていない記録は保存せず、無いファイル名を Missing で返す
// （記録だけを先に送り、公開サーバーに無いファイルだけを送り直してもらうため。ファイル名は画像ごとの乱数で決まり、
// 同じ名前のファイルの中身は変わらない）。
//
// TagMediaIDs があれば、同じトランザクションで、そのタグが付いているのに一覧に無い画像からタグを外し、その ID を
// Untagged で返す。管理者はすべての画像が対象で、編集者はこのトークンの同期ユーザーが保存した画像が対象。
func (s *Server) syncMedia(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	tagIDs, err := normalizeSyncTagMediaIDs(req.TagMediaIDs)
	if err != nil {
		return err
	}
	items, err := normalizeSyncMedia(req.Media, len(tagIDs) > 0)
	if err != nil {
		return err
	}
	if err := s.validateSyncImages(req.Images); err != nil {
		return err
	}
	// 画像ファイルは記録が参照するものだけを受け付ける（記録の伴わない画像の置き場所にさせない）。
	referenced := map[string]bool{}
	for _, m := range items {
		for _, name := range m.files() {
			referenced[name] = true
		}
	}
	for _, img := range req.Images {
		if !referenced[img.Name] {
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "記録が参照していない画像は送れません: "+img.Name)
		}
	}

	ctx := c.Request().Context()
	userID, err := s.syncUser(ctx, claims)
	if err != nil {
		return err
	}
	_, err = s.saveSyncImages(req.Images)
	if err != nil {
		return err
	}

	res := SyncMediaResponse{Action: SyncActionSyncMedia, Saved: []string{}, Missing: []string{}, Untagged: []string{}}
	var ready []SyncMedia
	for _, m := range items {
		complete := true
		for _, name := range m.files() {
			info, err := os.Stat(filepath.Join(s.cfg.UploadDir, name))
			if err == nil && info.Mode().IsRegular() {
				continue
			}
			if err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("server: sync media: stat %s: %w", name, err)
			}
			complete = false
			if !slices.Contains(res.Missing, name) {
				res.Missing = append(res.Missing, name)
			}
		}
		if complete {
			ready = append(ready, m)
		}
	}

	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, m := range ready {
		path := func(name string) string {
			if name == "" {
				return ""
			}
			return filepath.ToSlash(filepath.Join(s.cfg.UploadDir, name))
		}
		createdAt := m.CreatedAt.UTC().Format(image.TakenAtLayout)
		var takenAt any
		if m.TakenAt != nil {
			takenAt = m.TakenAt.Format(image.TakenAtLayout)
		}
		// uploaded_by は追加したときだけ同期のユーザーにする（更新では元の値を保つ）。
		if _, err := tx.ExecContext(ctx, `INSERT INTO media (id, filename, path_original, path_large, path_medium,
				path_small, width, height, mime_type, uploaded_by, alt, caption, ai_tags, created_at, taken_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET filename = excluded.filename, path_original = excluded.path_original,
				path_large = excluded.path_large, path_medium = excluded.path_medium, path_small = excluded.path_small,
				width = excluded.width, height = excluded.height, mime_type = excluded.mime_type, alt = excluded.alt,
				caption = excluded.caption, ai_tags = excluded.ai_tags, created_at = excluded.created_at,
				taken_at = excluded.taken_at`,
			m.ID, m.Filename, path(m.PathOriginal), path(m.PathLarge), path(m.PathMedium), path(m.PathSmall),
			m.Width, m.Height, m.MimeType, userID, m.Alt, m.Caption, m.AITags, createdAt, takenAt); err != nil {
			return fmt.Errorf("server: sync media: save %s: %w", m.ID, err)
		}
		res.Saved = append(res.Saved, m.ID)
	}
	if res.Untagged, err = removeUnlistedSyncTags(ctx, tx, userID, claims.Role, tagIDs); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("server: sync media: %w", err)
	}
	return c.JSON(http.StatusOK, res)
}

// removeUnlistedSyncTags は tagIDs のタグごとに、一覧に無い画像からそのタグを外し、外した画像の ID を返す（同じ画像は1回だけ）。
// 管理者はバックアップから復元した画像や別の招待で送った画像も対象とする。編集者は userID が保存した画像に限る。
// 画像の記録とファイルは消さない（ほかのタグのギャラリーや、記事の本文の画像として使われていることがあるため）。
func removeUnlistedSyncTags(ctx context.Context, tx *sqlx.Tx, userID string, role auth.Role, tagIDs map[string][]string) ([]string, error) {
	query := `SELECT id, ai_tags FROM media WHERE ` + mediaTagMatchSQL
	args := make([]any, 1, 2) // 最初の引数にはタグごとの検索条件を入れる。
	if role != auth.RoleAdmin {
		query += ` AND uploaded_by = ?`
		args = append(args, userID)
	}
	query += ` ORDER BY rowid`

	untagged := []string{}
	seen := map[string]bool{}
	tags := make([]string, 0, len(tagIDs))
	for tag := range tagIDs {
		tags = append(tags, tag)
	}
	slices.Sort(tags)
	for _, tag := range tags {
		keep := make(map[string]bool, len(tagIDs[tag]))
		for _, id := range tagIDs[tag] {
			keep[id] = true
		}
		var rows []struct {
			ID     string `db:"id"`
			AITags string `db:"ai_tags"`
		}
		args[0] = mediaTagMatchArg(tag)
		if err := tx.SelectContext(ctx, &rows, query, args...); err != nil {
			return nil, fmt.Errorf("server: sync media: list tag %q: %w", tag, err)
		}
		for _, row := range rows {
			if keep[row.ID] {
				continue
			}
			rest := slices.DeleteFunc(strings.Split(normalizeMediaTags(row.AITags), ", "), func(t string) bool { return t == tag })
			if _, err := tx.ExecContext(ctx, `UPDATE media SET ai_tags = ? WHERE id = ?`, strings.Join(rest, ", "), row.ID); err != nil {
				return nil, fmt.Errorf("server: sync media: untag %s: %w", row.ID, err)
			}
			if !seen[row.ID] {
				untagged = append(untagged, row.ID)
				seen[row.ID] = true
			}
		}
	}
	return untagged, nil
}

// validSyncMediaTag はタグを外す対象として受け付けるタグか（normalizeMediaTags で形が変わらない1つのタグで、
// トップページのギャラリーのタグと同じ長さの上限まで・制御文字なし）。
func validSyncMediaTag(tag string) bool {
	return tag != "" && normalizeMediaTags(tag) == tag && utf8.RuneCountInString(tag) <= maxGalleryTagRunes && !hasControl(tag)
}

// normalizeSyncTagMediaIDs は sync_media の TagMediaIDs を検査し、ID の重複を除いて返す。不正なタグ・ID があれば 422 を返す。
func normalizeSyncTagMediaIDs(in map[string][]string) (map[string][]string, error) {
	invalid := func(format string, args ...any) error {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, fmt.Sprintf(format, args...))
	}
	if len(in) > maxSyncMediaTags {
		return nil, invalid("タグを外す対象のタグは1回に%d個まで送れます", maxSyncMediaTags)
	}
	out := make(map[string][]string, len(in))
	for tag, ids := range in {
		if !validSyncMediaTag(tag) {
			return nil, invalid("タグを外す対象のタグが正しくありません: %q", tag)
		}
		if len(ids) > maxSyncMediaTagIDs {
			return nil, invalid("タグ「%s」の画像 ID は%d件まで送れます", tag, maxSyncMediaTagIDs)
		}
		list := make([]string, 0, len(ids))
		seen := make(map[string]bool, len(ids))
		for _, id := range ids {
			if !syncArticleIDPattern.MatchString(id) {
				return nil, invalid("タグ「%s」の画像 ID の形式が正しくありません: %q", tag, id)
			}
			if !seen[id] {
				seen[id] = true
				list = append(list, id)
			}
		}
		out[tag] = list
	}
	return out, nil
}

// validSyncMediaMIME は sync_media の記録の MIME タイプとして受け付けるか（画像の image/…、動画の video/mp4・video/webm）。
func validSyncMediaMIME(mime string) bool {
	if mime == video.MimeMP4 || mime == video.MimeWebM {
		return true
	}
	return strings.HasPrefix(mime, "image/") && utf8.RuneCountInString(mime) <= maxSyncMediaMIMERunes && !hasControl(mime)
}

// normalizeSyncMedia は sync_media の記録を検査し、前後の空白を除き、タグと撮影日時を整える。
// 不正な記録が1件でもあれば、何も保存せずに 422 を返す（400 は古い公開サーバーの「未対応の action」と区別するため使わない）。
// allowEmpty なら記録が無くてもよい（タグを外すだけの要求）。
func normalizeSyncMedia(in []SyncMedia, allowEmpty bool) ([]SyncMedia, error) {
	invalid := func(format string, args ...any) error {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, fmt.Sprintf(format, args...))
	}
	if len(in) == 0 {
		if allowEmpty {
			return nil, nil
		}
		return nil, invalid("media を指定してください")
	}
	if len(in) > maxSyncMediaItems {
		return nil, invalid("画像の記録は1回に%d件まで送れます", maxSyncMediaItems)
	}
	out := make([]SyncMedia, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, m := range in {
		m.ID = strings.TrimSpace(m.ID)
		if !syncArticleIDPattern.MatchString(m.ID) {
			return nil, invalid("画像の記録の ID の形式が正しくありません: %q", m.ID)
		}
		if seen[m.ID] {
			return nil, invalid("同じ ID の画像の記録が重複しています: %s", m.ID)
		}
		seen[m.ID] = true
		m.MimeType = strings.TrimSpace(m.MimeType)
		// 動画の記録は video.Process が生成する名前の1つのファイル、画像の記録は image.Process が生成する名前のファイルを指す。
		namePattern := syncImageNamePattern
		if isVideoMIME(m.MimeType) {
			namePattern = syncVideoNamePattern
		}
		for _, p := range []*string{&m.PathOriginal, &m.PathLarge, &m.PathMedium, &m.PathSmall} {
			*p = strings.TrimSpace(*p)
			if *p != "" && !namePattern.MatchString(*p) {
				return nil, invalid("画像の記録 %s のファイル名が正しくありません: %q", m.ID, *p)
			}
		}
		if len(m.files()) == 0 {
			return nil, invalid("画像の記録 %s に画像のファイル名がありません", m.ID)
		}
		m.Filename = strings.TrimSpace(m.Filename)
		m.Alt = strings.TrimSpace(m.Alt)
		m.Caption = strings.TrimSpace(normalizeNewlines(m.Caption))
		m.AITags = normalizeMediaTags(m.AITags)
		switch {
		case utf8.RuneCountInString(m.Filename) > maxSyncMediaFilenameRunes || hasControl(m.Filename):
			return nil, invalid("画像の記録 %s の元のファイル名が正しくありません", m.ID)
		case !validSyncMediaMIME(m.MimeType):
			return nil, invalid("画像の記録 %s の MIME タイプが正しくありません: %q", m.ID, m.MimeType)
		case m.Width < 0 || m.Height < 0 || m.Width > maxSyncMediaDimension || m.Height > maxSyncMediaDimension:
			return nil, invalid("画像の記録 %s の寸法が正しくありません", m.ID)
		case utf8.RuneCountInString(m.Alt) > maxMediaAltRunes:
			return nil, invalid("画像の記録 %s の代替テキストは%d文字以内にしてください", m.ID, maxMediaAltRunes)
		case utf8.RuneCountInString(m.Caption) > maxMediaCaptionRunes:
			return nil, invalid("画像の記録 %s のキャプションは%d文字以内にしてください", m.ID, maxMediaCaptionRunes)
		case utf8.RuneCountInString(m.AITags) > maxMediaTagsRunes:
			return nil, invalid("画像の記録 %s のタグは%d文字以内にしてください", m.ID, maxMediaTagsRunes)
		}
		if m.CreatedAt.IsZero() {
			m.CreatedAt = time.Now()
		}
		if m.TakenAt != nil {
			if m.TakenAt.IsZero() {
				m.TakenAt = nil
			} else {
				takenAt := m.TakenAt.UTC()
				m.TakenAt = &takenAt
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// canDeleteSyncMedia は delete_media を使える立場か（admin のみ）。PC のメディアライブラリで画像を消せるのも管理者だけで
// （registerMediaRoutes の adminOnly）、公開サーバーの画像を消すのも同じ立場に限る。
func canDeleteSyncMedia(role auth.Role) bool { return role == auth.RoleAdmin }

// fetchedMediaRow は fetch_media で読む media の1行。
type fetchedMediaRow struct {
	ID           string     `db:"id"`
	Filename     string     `db:"filename"`
	PathOriginal string     `db:"path_original"`
	PathLarge    string     `db:"path_large"`
	PathMedium   string     `db:"path_medium"`
	PathSmall    string     `db:"path_small"`
	Width        int        `db:"width"`
	Height       int        `db:"height"`
	MimeType     string     `db:"mime_type"`
	Alt          string     `db:"alt"`
	Caption      string     `db:"caption"`
	AITags       string     `db:"ai_tags"`
	CreatedAt    time.Time  `db:"created_at"`
	TakenAt      *time.Time `db:"taken_at"`
}

// syncMedia は行を同期の記録にする。ファイルの場所は uploads/ 直下のファイル名で、同期の名前の形（画像は
// syncImageNamePattern、動画は syncVideoNamePattern）でないものは空にする（PC はその名前のファイルを取得できないため）。
func (r fetchedMediaRow) syncMedia() SyncMedia {
	pattern := syncImageNamePattern
	if isVideoMIME(r.MimeType) {
		pattern = syncVideoNamePattern
	}
	name := func(p string) string {
		if n, ok := safeUploadName(p); ok && pattern.MatchString(n) {
			return n
		}
		return ""
	}
	return SyncMedia{ID: r.ID, Filename: r.Filename, PathOriginal: name(r.PathOriginal), PathLarge: name(r.PathLarge),
		PathMedium: name(r.PathMedium), PathSmall: name(r.PathSmall), Width: r.Width, Height: r.Height, MimeType: r.MimeType,
		Alt: r.Alt, Caption: r.Caption, AITags: r.AITags, CreatedAt: r.CreatedAt, TakenAt: r.TakenAt}
}

// syncFetchMedia は fetch_media に応える。media の行を保存した順（rowid）に Limit 件（省略・上限は maxSyncMediaItems）
// ずつ、Offset から返す。保存した順にするのは、読んでいる間に増えた記録が最後に付き、ページの境目がずれないようにするため。
// 名前の形の合わないファイルも行は返す（SyncMediaListResponse.Items の数だけ Offset を進めれば、記録を読み飛ばさない）。
//
// 編集者以上はすべての行を受け取る。書き手（writer）が受け取れるのは、次のどれかに当たる行だけ（ほかの人の公開前の記事だけで
// 使われている画像は返さない）:
//   - このトークンで登録した画像（uploaded_by がトークンの同期ユーザー。syncUserID）
//   - 読者に見えている記事（article.VisibleCondition）の本文かアイキャッチで使われている画像（visibleArticleMediaIDs）
//   - タグの付いた画像（公開サイトのギャラリーはタグで画像を選ぶ）
func (s *Server) syncFetchMedia(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	limit := req.Limit
	if limit <= 0 || limit > maxSyncMediaItems {
		limit = maxSyncMediaItems
	}
	offset := max(req.Offset, 0)
	ctx := c.Request().Context()

	where, args := "", []any{}
	if !auth.CanFetchPending(claims.Role) {
		ids, err := s.visibleArticleMediaIDs(ctx, s.now())
		if err != nil {
			return err
		}
		list, err := json.Marshal(ids)
		if err != nil {
			return fmt.Errorf("server: sync fetch media: %w", err)
		}
		where = ` WHERE m.uploaded_by = ? OR TRIM(m.ai_tags) != '' OR m.id IN (SELECT value FROM json_each(?))`
		args = append(args, syncUserID(claims), string(list))
	}
	var total int
	if err := s.db.GetContext(ctx, &total, `SELECT COUNT(*) FROM media m`+where, args...); err != nil {
		return fmt.Errorf("server: sync fetch media: count: %w", err)
	}
	var rows []fetchedMediaRow
	if err := s.db.SelectContext(ctx, &rows, `SELECT m.id, m.filename, m.path_original, m.path_large, m.path_medium,
			m.path_small, m.width, m.height, m.mime_type, m.alt, m.caption, m.ai_tags, m.created_at, m.taken_at
		FROM media m`+where+` ORDER BY m.rowid LIMIT ? OFFSET ?`, append(args, limit, offset)...); err != nil {
		return fmt.Errorf("server: sync fetch media: %w", err)
	}
	res := SyncMediaListResponse{Action: SyncActionFetchMedia, Items: make([]SyncMedia, 0, len(rows)), Total: total}
	for _, r := range rows {
		res.Items = append(res.Items, r.syncMedia())
	}
	res.HasMore = offset+len(rows) < total
	return c.JSON(http.StatusOK, res)
}

// visibleArticleMediaIDs は読者に見えている記事（公開中で、公開日時が now 以前）の本文かアイキャッチで使われている画像・動画の
// 記録の ID を返す（無ければ空配列）。記事が参照するファイルを先に集め（articleFileRefs）、記録のファイル名と照らし合わせる。
func (s *Server) visibleArticleMediaIDs(ctx context.Context, now time.Time) ([]string, error) {
	refs, err := s.articleFileRefs(ctx, article.VisibleCondition, article.StatusPublished, now.UTC())
	if err != nil {
		return nil, err
	}
	ids := []string{}
	if refs.empty() {
		return ids, nil
	}
	var rows []mediaRecord
	if err := s.db.SelectContext(ctx, &rows, `SELECT id, path_original, path_large, path_medium, path_small FROM media`); err != nil {
		return nil, fmt.Errorf("server: sync media refs: %w", err)
	}
	for _, r := range rows {
		if slices.ContainsFunc(r.fileNames(), refs.uses) {
			ids = append(ids, r.ID)
		}
	}
	return ids, nil
}

// syncFileRefs は記事の本文・アイキャッチが参照する uploads/ のファイル。同期の名前の形のファイルだけを数える。
type syncFileRefs struct {
	// images は画像のハッシュ（<ハッシュ>-<サイズ>.webp のハッシュ）。1つのサイズを参照していれば、同じ画像のほかのサイズも
	// 使っているとみなす（公開ページは画面の幅に合わせてサイズを選ぶ）。
	images map[string]bool
	// videos は動画のファイル名。
	videos map[string]bool
}

// empty は参照が1つも無いかを返す。
func (r syncFileRefs) empty() bool { return len(r.images) == 0 && len(r.videos) == 0 }

// uses は uploads/ 直下のファイル name を参照しているかを返す。同期の名前の形でないファイルは false。
func (r syncFileRefs) uses(name string) bool {
	switch {
	case syncImageNamePattern.MatchString(name):
		return r.images[name[:32]]
	case syncVideoNamePattern.MatchString(name):
		return r.videos[name]
	}
	return false
}

// articleFileRefs は where（articles の別名 a）に合う記事の本文とアイキャッチが参照する uploads/ のファイルを返す。
// 記事を1回ずつ読み、参照の形（remoteImageRefPattern・remoteVideoRefPattern）を探す。
func (s *Server) articleFileRefs(ctx context.Context, where string, args ...any) (syncFileRefs, error) {
	refs := syncFileRefs{images: map[string]bool{}, videos: map[string]bool{}}
	rows, err := s.db.QueryContext(ctx, `SELECT COALESCE(a.content_markdown, ''), COALESCE(a.featured_image_url, '')
		FROM articles a WHERE `+where, args...)
	if err != nil {
		return refs, fmt.Errorf("server: article upload refs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var body, featured string
		if err := rows.Scan(&body, &featured); err != nil {
			return refs, fmt.Errorf("server: article upload refs: %w", err)
		}
		text := body + "\n" + featured
		for _, m := range remoteImageRefPattern.FindAllStringSubmatch(text, -1) {
			refs.images[m[1]] = true
		}
		for _, m := range remoteVideoRefPattern.FindAllStringSubmatch(text, -1) {
			refs.videos[m[1]] = true
		}
	}
	if err := rows.Err(); err != nil {
		return refs, fmt.Errorf("server: article upload refs: %w", err)
	}
	return refs, nil
}

// syncDeleteMedia は delete_media に応える。MediaIDs の記録を消し、記録が使っていたファイルを、ほかの記録もゴミ箱にない
// 記事（下書き・校閲待ち・予約中・公開中）も使っていなければ uploads/ から消す。記事が使っているファイルを残すのは、公開中の
// ページや書きかけの記事の画像を壊さないため。同期の名前の形でないファイルは、ほかの用途のものかもしれないため消さない。
// 公開サーバーに無い ID は NotFound で返し、成功として扱う（PC は送り直しても結果が変わらない）。ファイルを消せなくても
// 記録は消えているため、記録して成功として扱う。
func (s *Server) syncDeleteMedia(c echo.Context, req *SyncRequest) error {
	ids, err := normalizeSyncMediaIDs(req.MediaIDs)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	res := SyncDeleteMediaResponse{Action: SyncActionDeleteMedia, Deleted: []string{}, NotFound: []string{}}
	var names []string
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		var m mediaRecord
		err := tx.GetContext(ctx, &m, `DELETE FROM media WHERE id = ?
			RETURNING id, path_original, path_large, path_medium, path_small`, id)
		if errors.Is(err, sql.ErrNoRows) {
			res.NotFound = append(res.NotFound, id)
			continue
		}
		if err != nil {
			return fmt.Errorf("server: sync delete media %s: %w", id, err)
		}
		res.Deleted = append(res.Deleted, id)
		for _, name := range m.fileNames() {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("server: sync delete media: %w", err)
	}
	if len(names) > 0 {
		refs, err := s.articleFileRefs(ctx, `a.status != ?`, article.StatusDeleted)
		if err != nil {
			c.Logger().Errorf("server: sync delete media: keep all files: %v", err)
			return c.JSON(http.StatusOK, res)
		}
		for _, name := range names {
			if !syncImageNamePattern.MatchString(name) && !syncVideoNamePattern.MatchString(name) {
				continue
			}
			if refs.uses(name) || s.mediaFileShared(name) {
				continue
			}
			if err := os.Remove(filepath.Join(s.cfg.UploadDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				c.Logger().Errorf("server: sync delete media: remove %s: %v", name, err)
			}
		}
	}
	return c.JSON(http.StatusOK, res)
}

// normalizeSyncMediaIDs は delete_media の MediaIDs を検査し、前後の空白と重複を除いて要求の順に返す。空・多すぎる・形式の
// 正しくない ID があれば、何も消さずに 422 を返す。
func normalizeSyncMediaIDs(in []string) ([]string, error) {
	invalid := func(format string, args ...any) error {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, fmt.Sprintf(format, args...))
	}
	if len(in) == 0 {
		return nil, invalid("media_ids を指定してください")
	}
	if len(in) > maxSyncMediaItems {
		return nil, invalid("消す画像の記録は1回に%d件まで送れます", maxSyncMediaItems)
	}
	out := make([]string, 0, len(in))
	for _, id := range in {
		id = strings.TrimSpace(id)
		if !syncArticleIDPattern.MatchString(id) {
			return nil, invalid("画像の記録の ID の形式が正しくありません: %q", id)
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}
