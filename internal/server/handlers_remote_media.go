package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/markdown"
)

// フォトギャラリーの画像の反映（sync_media の送信側。受信側は handlers_sync_media.go）。公開サイトのギャラリー（トップページの
// ギャラリー・本文の :::gallery）はタグで media の行を引くため、「公開サーバーへ反映する」と記事の直接公開のときに、
// そのタグの付いたメディアライブラリの画像のうち、公開サーバーに無いものの記録と画像ファイルを送る。説明（代替テキスト・キャプション・
// タグ）の変更は、設定・カテゴリと同じ決まりで、変えた項目だけを送る（media_descriptions.go）。
//
// 逆向きに、公開サーバーのメディアライブラリ（AI アプリが公開サーバーで登録した画像など）をこの PC に取り込み（fetch_media。
// SyncMediaFromRemote）、この PC で消した画像を公開サーバーからも消す（delete_media。sendMediaTombstones）。

const (
	// maxRemoteMediaItems は記事の直接公開で送る画像の記録の上限。タグごとに新しい順に数える
	// （ギャラリーは1つで最大100枚、トップページは最大 maxTopGalleryLimit 枚を新しい順に出す）。
	maxRemoteMediaItems = 300
	// remoteMediaPushDeadline はギャラリーの画像を送る反映の、ブラウザへの応答の書き込みの期限。画像を何回かに分けて
	// 送るため、サーバーの WriteTimeout（60秒）より延ばす。
	remoteMediaPushDeadline = 5 * time.Minute
)

// remoteMediaResult はギャラリーの画像の反映の結果。
type remoteMediaResult struct {
	// Records は公開サーバーにあると確かめた（この反映で登録したものを含む）画像の数。
	Records int
	// Files は公開サーバーに無かったため送った画像ファイルの数。
	Files int
	// Arrived は、この反映で公開サーバーに届いたと分かった画像があるか（前の反映の応答を受け取れず、届いたと知らなかったものを含む）。
	Arrived bool
}

// remoteGalleryTags は、公開サイトのギャラリーが使うタグ（トップページのギャラリーと、公開中の記事の本文の :::gallery）を返す。
func (s *Server) remoteGalleryTags(ctx context.Context) ([]string, error) {
	tags := frontSectionGalleryTags(s.loadSiteStructure(ctx).FrontSections)
	bodies, err := s.galleryArticleBodies(ctx)
	if err != nil {
		return nil, err
	}
	for _, body := range bodies {
		for _, tag := range galleryTagsIn(body) {
			if !slices.Contains(tags, tag) {
				tags = append(tags, tag)
			}
		}
	}
	return tags, nil
}

// galleryBodiesQuery は galleryArticleBodies が読む行。instr の条件は、ほかの記事の本文を読まないための索引（idx_articles_gallery。
// schemaV27）と同じ形にする。
const galleryBodiesQuery = `SELECT a.content_markdown FROM articles a WHERE ` + publishedCondition + `
	AND instr(a.content_markdown, ':::gallery') > 0 ORDER BY a.published_at DESC, a.id`

// galleryArticleBodies は、読者に見える記事・固定ページのうち、:::gallery を使うものの本文を返す。
func (s *Server) galleryArticleBodies(ctx context.Context) ([]string, error) {
	var bodies []string
	if err := s.db.SelectContext(ctx, &bodies, galleryBodiesQuery, article.StatusPublished, s.nowFor(ctx)); err != nil {
		return nil, fmt.Errorf("server: list gallery articles: %w", err)
	}
	return bodies, nil
}

// galleryTagsIn は Markdown の本文が :::gallery で使うタグを、出現順・重複なしで返す。
func galleryTagsIn(text string) []string {
	var tags []string
	for _, g := range markdown.TagGalleries(text) {
		if !slices.Contains(tags, g.Tag) {
			tags = append(tags, g.Tag)
		}
	}
	return tags
}

// taggedAny は、画像のタグ aiTags に tags のどれかがあるか。
func taggedAny(aiTags string, tags []string) bool {
	return slices.ContainsFunc(tags, func(tag string) bool { return mediaTagged(aiTags, tag) })
}

// unsentGalleryMedia は、ギャラリーに要るのに公開サーバーへ届いていない、この PC から送れる画像があるか（ほかの PC で消した画像は数えない）。
// 公開サーバーにあるか確かめていない画像は、説明を変えたものだけを数える（media_descriptions.go の初めの決まり）。
// 管理画面を開くたびに調べるため、本文の解析は、書かれているタグの画像がまだ公開サーバーに無い記事だけにする。
func (s *Server) unsentGalleryMedia(ctx context.Context) (bool, error) {
	var unsent []*mediaRecord
	if err := s.db.SelectContext(ctx, &unsent, `SELECT id, path_original, path_large, path_medium, path_small, ai_tags FROM media m
		WHERE ai_tags != '' AND NOT EXISTS (SELECT 1 FROM remote_media r WHERE r.media_id = m.id
			AND (r.on_server IS NOT NULL OR m.alt IS r.alt AND m.caption IS r.caption AND m.ai_tags IS r.ai_tags))`); err != nil {
		return false, fmt.Errorf("server: remote media: list unsent: %w", err)
	}
	if len(unsent) == 0 {
		return false, nil
	}
	byTag, known := indexMediaTags(unsent), make(map[string]bool)
	sendable := func(tag string) bool {
		found, ok := known[tag]
		if !ok {
			found = slices.ContainsFunc(byTag.with(tag), func(m *mediaRecord) bool {
				_, files := s.sendableMedia(localMediaRow{mediaRecord: *m})
				return len(files) > 0
			})
			known[tag] = found
		}
		return found
	}
	if slices.ContainsFunc(frontSectionGalleryTags(s.loadSiteStructure(ctx).FrontSections), sendable) {
		return true, nil
	}
	bodies, err := s.galleryArticleBodies(ctx)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(bodies, func(body string) bool {
		return slices.ContainsFunc(markdown.WrittenGalleryTags(body), sendable) && slices.ContainsFunc(galleryTagsIn(body), sendable)
	}), nil
}

// localMediaColumns は localMediaRow の列（media の別名は m）。
const localMediaColumns = `id, filename, path_original, path_large, path_medium, path_small, width, height, mime_type, alt, caption,
	ai_tags, created_at, taken_at`

type localMediaRow struct {
	mediaRecord
	TakenAt *time.Time `db:"taken_at"`
}

// sendableMedia は画像 row を公開サーバーへ送る記録にし、画像ファイルのこの PC のパス（送るファイル名をキーにする）とともに返す。
// 公開サーバーが受け取れない名前のファイルと、この PC に無いファイルは記録から外す。
func (s *Server) sendableMedia(row localMediaRow) (SyncMedia, map[string]string) {
	m := SyncMedia{ID: row.ID, Filename: row.Filename, Width: row.Width, Height: row.Height, MimeType: row.MimeType,
		Alt: row.Alt, Caption: row.Caption, AITags: row.AITags, CreatedAt: row.CreatedAt, TakenAt: row.TakenAt}
	files := map[string]string{}
	for _, f := range []struct {
		dst  *string
		path string
	}{{&m.PathOriginal, row.PathOriginal}, {&m.PathLarge, row.PathLarge}, {&m.PathMedium, row.PathMedium}, {&m.PathSmall, row.PathSmall}} {
		name, ok := safeUploadName(f.path)
		if !ok || !syncImageNamePattern.MatchString(name) {
			continue
		}
		local := filepath.Join(s.cfg.UploadDir, name)
		if info, err := os.Stat(local); err != nil || !info.Mode().IsRegular() {
			continue
		}
		*f.dst = name
		files[name] = local
	}
	return m, files
}

// remoteMediaFor は、tags のどれかが付いた画像（タグごとに新しい順に limit 件まで。0 は上限なし）を、公開サーバーへ送る記録にして返す。
// files は画像ファイルのこの PC のパス。画像ファイルが1つも無い画像と、ほかの PC で消した画像は送らない。
func (s *Server) remoteMediaFor(ctx context.Context, tags []string, limit int) (records []SyncMedia, files map[string]string, err error) {
	files = map[string]string{}
	seen := map[string]bool{}
	if limit == 0 {
		limit = -1 // SQLite は負の LIMIT で全件を返す。
	}
	for _, tag := range tags {
		var rows []localMediaRow
		if err := s.db.SelectContext(ctx, &rows, `SELECT `+localMediaColumns+` FROM media m
			WHERE `+mediaTagMatchSQL+` AND id NOT IN (SELECT media_id FROM remote_media WHERE on_server = 0)
			ORDER BY `+mediaSortOrders[mediaSortTakenDesc]+` LIMIT ?`, mediaTagMatchArg(tag), limit); err != nil {
			return nil, nil, fmt.Errorf("server: remote media: list: %w", err)
		}
		for _, row := range rows {
			if seen[row.ID] {
				continue
			}
			seen[row.ID] = true
			m, paths := s.sendableMedia(row)
			if len(paths) > 0 {
				records = append(records, m)
				maps.Copy(files, paths)
			}
		}
	}
	return records, files, nil
}

// pushGallery は、記事の公開と一括同期のときに、tags のギャラリーを公開サーバーにそろえる。この PC で変えた説明のうち、そのギャラリーの
// 画像（タグを外した画像を含む）のものを送ってから、公開サーバーに無い画像を送る。ほかの PC でも変えていた項目は送らずに未反映のまま残し
// （「公開サーバーへ反映する」で選んでもらう）、残したかを conflicted で返す。
func (s *Server) pushGallery(ctx context.Context, cfg remoteConfig, tags []string, limit int, onProgress func(done int)) (conflicted bool, err error) {
	pending, err := s.pendingRemoteChanges(ctx, cfg)
	if err != nil {
		return false, err
	}
	local, err := loadMediaRecords(ctx, s.db, changedMediaIDs(pending.media))
	if err != nil {
		return false, err
	}
	changes := slices.DeleteFunc(pending.media, func(ch SyncSettingChange) bool {
		id, _, _ := parseConflictKey(conflictMedia, ch.Key)
		return !taggedAny(local[id].AITags, tags) && !taggedAny(pending.mediaKnown[id].AITags.String, tags)
	})
	for len(changes) > 0 {
		var out SyncSettingsResponse
		err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionSyncSettings, Settings: &SyncSettings{MediaChanges: changes}, KnownCategories: pending.known}, &out)
		var re *remoteError
		if errors.As(err, &re) {
			left := slices.DeleteFunc(slices.Clone(changes), func(ch SyncSettingChange) bool {
				return slices.ContainsFunc(remoteConflicts(re), func(at SyncConflict) bool { return at.Key == ch.Key })
			})
			if len(left) < len(changes) {
				changes, conflicted = left, true
				continue
			}
		}
		if err != nil {
			return conflicted, err
		}
		if err := s.alignMedia(ctx, cfg, mediaAlignment{SyncMediaState: out.Media, asked: changedMediaIDs(changes), records: pending.mediaKnown,
			sent: settledMedia(changes, out.Received, nil)}, nil); err != nil {
			return conflicted, err
		}
		break
	}
	_, err = s.pushRemoteMedia(ctx, cfg, tags, limit, onProgress)
	return conflicted, err
}

// pushRemoteMedia は、remoteMediaFor の画像のうち公開サーバーに無いものを sync_media で登録する。まず記録だけを送り、公開サーバーに無いと
// 言われた画像ファイルを、その記録とともに何回かに分けて送り直す（画像ファイルがそろっていれば、記録の送信で済む）。すでにある画像の説明は
// 変えない。公開サーバーにあると確かめるたびに、onProgress（nil でもよい）にその累計を渡す。
func (s *Server) pushRemoteMedia(ctx context.Context, cfg remoteConfig, tags []string, limit int, onProgress func(done int)) (remoteMediaResult, error) {
	var result remoteMediaResult
	records, files, err := s.remoteMediaFor(ctx, tags, limit)
	if err != nil {
		return result, err
	}
	send := func(media []SyncMedia, images []SyncImage) (*SyncMediaResponse, error) {
		asked := make([]string, len(media))
		for i, m := range media {
			asked[i] = m.ID
		}
		known, err := loadRemoteMedia(ctx, s.db, asked)
		if err != nil {
			return nil, err
		}
		var out SyncMediaResponse
		if err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionSyncMedia, Media: media, Images: images}, &out); err != nil {
			return nil, err
		}
		if out.Action != SyncActionSyncMedia {
			return nil, &remoteError{Status: http.StatusOK, Message: "公開サーバーの応答を読み取れませんでした。公開サーバーの SORUS を更新してください"}
		}
		var sent []SyncSettingChange
		result.Arrived = result.Arrived || len(out.Saved) > 0 || len(images) > 0
		for _, m := range media {
			if slices.Contains(out.Saved, m.ID) {
				sent = append(sent, remoteMediaRecord{ID: m.ID}.changes(m.meta())...)
			} else if _, ok := known[m.ID]; !ok {
				result.Arrived = result.Arrived || slices.ContainsFunc(out.Items, func(at SyncMedia) bool { return at.ID == m.ID && at.meta() == m.meta() })
			}
		}
		if err := s.alignMedia(ctx, cfg, mediaAlignment{SyncMediaState: out.SyncMediaState, asked: asked, records: known, sent: sent}, nil); err != nil {
			return nil, err
		}
		for _, m := range out.Items {
			if !slices.ContainsFunc(m.files(), func(name string) bool { return slices.Contains(out.Missing, name) }) {
				result.Records++
			}
		}
		if onProgress != nil {
			onProgress(result.Records)
		}
		return &out, nil
	}

	// 1. 記録だけを送る。画像ファイルがそろっている画像はこの時点で登録される。
	missing := map[string]bool{}
	for batch := range slices.Chunk(records, maxSyncMediaItems) {
		out, err := send(batch, nil)
		if err != nil {
			return result, err
		}
		for _, name := range out.Missing {
			missing[name] = true
		}
	}
	if len(missing) == 0 {
		return result, nil
	}

	// 2. 画像ファイルが足りない記録を、無いファイルとともに送り直す。1回の要求は maxSyncImages ファイル・
	// maxRemoteImageBytes バイトまでにし、1つの記録のファイルは同じ要求にまとめる。
	tooLarge := &remoteError{Status: http.StatusRequestEntityTooLarge,
		Message: fmt.Sprintf("フォトギャラリーの画像が大きすぎるため送れません（1枚の画像は合計%dMBまで）", maxRemoteImageBytes>>20)}
	var batch []SyncMedia
	var images []SyncImage
	size := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		out, err := send(batch, images)
		if err != nil {
			return err
		}
		if len(out.Missing) > 0 {
			return &remoteError{Status: http.StatusOK, Message: "公開サーバーにフォトギャラリーの画像を保存できませんでした: " + strings.Join(out.Missing, ", ")}
		}
		result.Files += len(images)
		batch, images, size = nil, nil, 0
		return nil
	}
	sent := map[string]bool{}
	for _, m := range records {
		resend := false
		var need []SyncImage
		needSize := 0
		for _, name := range m.files() {
			if !missing[name] {
				continue
			}
			resend = true
			// 同じ画像ファイルを複数の記録が参照するときは一度だけ送る（前の要求で送ったファイルは公開サーバーにある）。
			if sent[name] {
				continue
			}
			data, err := os.ReadFile(files[name])
			if err != nil {
				return result, fmt.Errorf("server: remote media: read %s: %w", name, err)
			}
			need = append(need, SyncImage{Name: name, Data: data})
			needSize += len(data)
		}
		if !resend {
			continue
		}
		if needSize > maxRemoteImageBytes {
			return result, tooLarge
		}
		if len(images)+len(need) > maxSyncImages || size+needSize > maxRemoteImageBytes || len(batch) >= maxSyncMediaItems {
			if err := flush(); err != nil {
				return result, err
			}
		}
		for _, img := range need {
			images = append(images, img)
			size += len(img.Data)
			sent[img.Name] = true
		}
		batch = append(batch, m)
	}
	if err := flush(); err != nil {
		return result, err
	}
	return result, nil
}

// --- 公開サーバーからの取り込み（fetch_media）と、消した画像の伝達（delete_media） ---

const (
	// remoteMediaViewWait は、画面を開いたときにメディアライブラリの取り込みの終わりを待つ長さ。過ぎたらこの PC にある画像で
	// 描き、取り込みはバックグラウンドで続ける（オフラインでも画面を待たせない）。
	remoteMediaViewWait = 2 * time.Second
	// remoteMediaPullTimeout は1回のメディアライブラリの取り込み（消した画像の送信と一覧の読み込み）の制限時間。
	remoteMediaPullTimeout = 2 * time.Minute
)

// RemoteMediaSyncResult は SyncMediaFromRemote の結果。
type RemoteMediaSyncResult struct {
	// Listed は公開サーバーから読んだ記録の数。
	Listed int
	// Added はこの PC に新しく登録した記録の数。Updated は公開サーバーの代替テキスト・キャプション・タグにそろえた記録の数。
	Added   int
	Updated int
	// Skipped は取り込まなかった記録の数（この PC で消した画像、形の正しくない記録）。
	Skipped int
	// Files はバックグラウンドの取得を始めた画像・動画のファイルの数。
	Files int
	// Deleted は、この PC で消した画像のうち、公開サーバーでも消えたと確かめた数（sendMediaTombstones）。
	Deleted int
}

// SyncMediaFromRemote は公開サーバーのメディアライブラリの記録（fetch_media）を maxSyncMediaItems 件ずつすべて読み、この PC の
// メディアライブラリをそろえる（alignMedia）。取り込んだ画像・動画のファイルのうち、この PC に無いものはバックグラウンドで取得する（小さい
// サイズから。WaitForMediaSync で待てる）。この PC で変えた説明は、「公開サーバーへ反映する」で送る。
//
// 一覧を読む前に、この PC で消して公開サーバーにまだ伝えていない画像を delete_media で送る（管理者の招待のときだけ。送れなければ
// 次の取り込みで送り直す）。公開サーバーとの自動同期をしない設定（remoteSyncConfig）なら何もしない。一覧を読めなければエラーを
// 返す（読めたページまでは取り込んだまま。次の取り込みで続きから揃う）。
func (s *Server) SyncMediaFromRemote(ctx context.Context) (RemoteMediaSyncResult, error) {
	var res RemoteMediaSyncResult
	cfg, info, ok := s.remoteSyncConfig(auth.CanSubmitDraft)
	if !ok {
		return res, nil
	}
	if canDeleteSyncMedia(info.Role) {
		n, err := s.sendMediaTombstones(ctx, cfg)
		res.Deleted = n
		if err != nil {
			s.echo.Logger.Warnf("remote media: delete on the publish server: %v", err)
		}
	}
	records, err := loadRemoteMedia(ctx, s.db, nil)
	if err != nil {
		return res, err
	}
	listed := make(map[string]bool)
	for offset := 0; ; {
		page, err := fetchRemoteMedia(ctx, cfg, SyncRequest{Limit: maxSyncMediaItems, Offset: offset})
		if err != nil {
			return res, err
		}
		res.Listed += len(page.Items)
		for _, m := range page.Items {
			listed[m.ID] = true
		}
		if err := s.alignMedia(ctx, cfg, mediaAlignment{SyncMediaState: page.SyncMediaState, records: records}, &res); err != nil {
			return res, err
		}
		if !page.HasMore {
			return res, s.checkUnlistedMedia(ctx, cfg, listed, &res)
		}
		offset += len(page.Items)
	}
}

func fetchRemoteMedia(ctx context.Context, cfg remoteConfig, req SyncRequest) (SyncMediaListResponse, error) {
	var page SyncMediaListResponse
	req.Action = SyncActionFetchMedia
	err := callRemote(ctx, cfg, req, &page)
	if err == nil && (page.Action != SyncActionFetchMedia || len(page.Items) > maxSyncMediaItems || page.HasMore && len(page.Items) == 0) {
		err = &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable,
			Message: "公開サーバーのメディアライブラリの一覧を読み取れませんでした。公開サーバーの SORUS を更新してください"}
	}
	return page, err
}

// checkUnlistedMedia は、記録があるのに一覧 listed に無い画像について、ほかの PC が消したのか、この招待では受け取れないだけなのか、公開
// サーバーに無い（一度も送っていない・前のバックアップに戻したなど。ギャラリーに要れば送る）のかを尋ねる。
func (s *Server) checkUnlistedMedia(ctx context.Context, cfg remoteConfig, listed map[string]bool, res *RemoteMediaSyncResult) error {
	records, err := loadRemoteMedia(ctx, s.db, nil)
	if err != nil {
		return err
	}
	var ids []string
	for id := range records {
		if !listed[id] && syncArticleIDPattern.MatchString(id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for batch := range slices.Chunk(ids, maxSyncMediaItems) {
		out, err := fetchRemoteMedia(ctx, cfg, SyncRequest{MediaIDs: batch})
		if err != nil {
			return err
		}
		if err := s.alignMedia(ctx, cfg, mediaAlignment{SyncMediaState: out.SyncMediaState, asked: batch, records: records}, res); err != nil {
			return err
		}
	}
	return nil
}

// remoteMediaFetchOrder は記録のファイル names のうち公開サーバーから取得できる名前（同期の名前の形の画像・動画）を、
// 一覧に出す小さいサイズから順に並べて返す（サムネイルを先にそろえる）。
func remoteMediaFetchOrder(names []string) []string {
	var out []string
	for _, name := range slices.Backward(names) {
		if syncMediaFileName(name) {
			out = append(out, name)
		}
	}
	return out
}

// sendMediaTombstones は、この PC で消して公開サーバーで消えたとまだ確かめていない画像（media_tombstones の remote_deleted_at が
// NULL）を、delete_media で maxSyncMediaItems 件ずつ公開サーバーから消す。消した・もともと無かったと確かめた画像に日時を
// 記録し、その数を返す。送れなければ記録を残したまま（次の同期で送り直す）エラーを返す。公開サーバーが受け取れない形の ID は、
// 公開サーバーにも無い（sync_media が断る）ため、送らずに確かめたことにする。
func (s *Server) sendMediaTombstones(ctx context.Context, cfg remoteConfig) (int, error) {
	unreadable := &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable,
		Message: "公開サーバーの応答を読み取れませんでした。公開サーバーの SORUS を更新してください"}
	settledTotal := 0
	for {
		var ids []string
		if err := s.db.SelectContext(ctx, &ids, `SELECT media_id FROM media_tombstones WHERE remote_deleted_at IS NULL
			ORDER BY deleted_at, media_id LIMIT ?`, maxSyncMediaItems); err != nil {
			return settledTotal, fmt.Errorf("server: remote media: list tombstones: %w", err)
		}
		if len(ids) == 0 {
			return settledTotal, nil
		}
		var send, settled []string
		for _, id := range ids {
			if syncArticleIDPattern.MatchString(id) {
				send = append(send, id)
			} else {
				settled = append(settled, id)
			}
		}
		if len(send) > 0 {
			var out SyncDeleteMediaResponse
			if err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionDeleteMedia, MediaIDs: send}, &out); err != nil {
				return settledTotal, err
			}
			if out.Action != SyncActionDeleteMedia {
				return settledTotal, unreadable
			}
			for _, id := range slices.Concat(out.Deleted, out.NotFound) {
				if slices.Contains(send, id) && !slices.Contains(settled, id) {
					settled = append(settled, id)
				}
			}
		}
		if len(settled) == 0 {
			// 何も確かめられない応答。同じ ID を送り続けない。
			return settledTotal, unreadable
		}
		raw, err := json.Marshal(settled)
		if err != nil {
			return settledTotal, err
		}
		err = s.inRemoteTx(ctx, cfg, func(tx *sqlx.Conn) error {
			r, err := tx.ExecContext(ctx, `UPDATE media_tombstones SET remote_deleted_at = CURRENT_TIMESTAMP
				WHERE remote_deleted_at IS NULL AND media_id IN (SELECT value FROM json_each(?))`, string(raw))
			if err != nil {
				return err
			}
			n, _ := r.RowsAffected()
			settledTotal += int(n)
			return nil
		})
		if err != nil {
			return settledTotal, fmt.Errorf("server: remote media: settle tombstones: %w", err)
		}
		if len(settled) < len(ids) {
			// 確かめられなかった ID が残ったときは、次の同期で送り直す（同じページを読み続けない）。
			return settledTotal, nil
		}
	}
}

// startRemoteMediaPull は、メディアライブラリの取り込み（SyncMediaFromRemote）をバックグラウンドで始める（startRemotePull）。
func (s *Server) startRemoteMediaPull() <-chan struct{} {
	return s.startRemotePull(remoteJobMediaPull, func() <-chan struct{} {
		done, _ := s.startRemoteJob(remoteJobMediaPull, false, func() {
			ctx, cancel := context.WithTimeout(context.Background(), remoteMediaPullTimeout)
			defer cancel()
			if _, err := s.SyncMediaFromRemote(ctx); err != nil {
				s.echo.Logger.Warnf("remote media: receive the media library: %v", err)
			}
		})
		return done
	})
}

// refreshRemoteMedia は、メディアライブラリの画面・メディアピッカーを開いたときに、公開サーバーの新しい画像を取り込む。終わりを
// remoteMediaViewWait まで待ち、間に合わなければこの PC にある画像で描く。
func (s *Server) refreshRemoteMedia(ctx context.Context) {
	waitRemotePull(ctx, s.startRemoteMediaPull(), remoteMediaViewWait)
}

// remoteMediaPulling はメディアライブラリの取り込みが動いているかを返す（画面は終わったころに読み直す）。
func (s *Server) remoteMediaPulling() bool { return s.remoteJobRunning(remoteJobMediaPull) }

// startRemoteMediaDelete は、管理者の招待で公開サーバーと自動同期しているとき、この PC で消した画像を公開サーバーからも消す送信
// （sendMediaTombstones）をバックグラウンドで始める。送れなければ、次のメディアライブラリの取り込みで送り直す。
func (s *Server) startRemoteMediaDelete() {
	cfg, _, ok := s.remoteSyncConfig(canDeleteSyncMedia)
	if !ok {
		return
	}
	s.startRemoteJob(remoteJobMediaDelete, true, func() {
		ctx, cancel := context.WithTimeout(context.Background(), remoteMediaPullTimeout)
		defer cancel()
		if _, err := s.sendMediaTombstones(ctx, cfg); err != nil {
			s.echo.Logger.Warnf("remote media: delete on the publish server: %v", err)
		}
	})
}

// downloadRemoteVideo は公開サーバーの動画 /uploads/name を同期 API のトークンで取得し、アップロードと同じ検査
// （validateSyncVideo）を通ったものだけを dst に保存する（先に保存されていれば fs.ErrExist）。公開サーバーに無ければ
// errRemoteImageNotFound を返す。
func (s *Server) downloadRemoteVideo(ctx context.Context, cfg remoteConfig, name, dst string) error {
	if !syncVideoNamePattern.MatchString(name) {
		return fmt.Errorf("remote video: invalid name: %w", errRemoteImageNotFound)
	}
	data, err := getRemoteFile(ctx, cfg, UploadURLPrefix+name, s.cfg.MaxVideoUploadSize)
	if err != nil {
		return fmt.Errorf("remote video %s: %w", name, err)
	}
	if err := s.validateSyncVideo(name, data); err != nil {
		return fmt.Errorf("remote video %s: %w", name, err)
	}
	return writeFileExclusive(dst, data)
}

// downloadRemoteMediaFile は公開サーバーのメディアライブラリの記録 mediaID のファイル name を、同期 API のトークンで
// 同期のメディアのファイルの取得（<同期 API のパス>/media/<ID>/<ファイル名>。handleSyncMediaFile）から取得し、アップロードと
// 同じ検査（画像は validateSyncImages、動画は validateSyncVideo）を通ったものだけを dst に保存する（先に保存されていれば
// fs.ErrExist）。公開サーバーが閲覧制限・メンテナンス表示を有効にしていても、書き手のトークンで fetch_media が返した記録の
// ファイルを取得できる（/uploads/ は校閲する立場のトークンでしか開けない）。公開サーバーに無ければ errRemoteImageNotFound を返す。
func (s *Server) downloadRemoteMediaFile(ctx context.Context, cfg remoteConfig, mediaID, name, dst string) error {
	isVideo := syncVideoNamePattern.MatchString(name)
	if !syncArticleIDPattern.MatchString(mediaID) || !syncMediaFileName(name) {
		return fmt.Errorf("remote media: invalid name: %w", errRemoteImageNotFound)
	}
	limit := s.cfg.MaxUploadSize
	if isVideo {
		limit = s.cfg.MaxVideoUploadSize
	}
	data, err := getRemoteURL(ctx, cfg, syncMediaFileURLPath(cfg.endpoint(), mediaID, name), limit)
	if err == nil && isVideo {
		err = s.validateSyncVideo(name, data)
	} else if err == nil {
		err = s.validateSyncImages([]SyncImage{{Name: name, Data: data}})
	}
	if err != nil {
		return fmt.Errorf("remote media %s: %w", name, err)
	}
	return writeFileExclusive(dst, data)
}

// getRemoteFile は公開サーバーのファイル urlPath（/uploads/… や /attachments/<ID>/download）を同期 API のトークンで取得し、
// 中身を返す（getRemoteURL）。公開サーバーが閲覧制限を有効にしていても、閲覧用のパスワードの代わりにトークンで取得できる
// （syncTokenReadsUpload）。
func getRemoteFile(ctx context.Context, cfg remoteConfig, urlPath string, max int64) ([]byte, error) {
	return getRemoteURL(ctx, cfg, cfg.URL+urlPath, max)
}

// getRemoteURL は公開サーバーの URL rawURL のファイルを同期 API のトークンで取得し、中身を返す。max バイトを超えるものは断り、
// 公開サーバーに無ければ（404）errRemoteImageNotFound を返す。リダイレクトは追わず（トークンを設定した公開サーバーにだけ送る）、
// 大きなファイルのため制限時間を延ばした HTTP クライアントで取得する。エラーには URL・トークンを入れない。
func getRemoteURL(ctx context.Context, cfg remoteConfig, rawURL string, max int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, errors.New("invalid server URL")
	}
	req.Header.Set("User-Agent", "sorus-remote-sync")
	req.Header.Set(echo.HeaderAuthorization, "Bearer "+cfg.Token)
	res, err := remoteAttachmentHTTPClient().Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, err
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusNotFound:
		return nil, errRemoteImageNotFound
	case res.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("status %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, max+1))
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("larger than %d bytes", max)
	}
	return data, nil
}
