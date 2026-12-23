package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"sorus/internal/image"
	"sorus/internal/markdown"
)

// フォトギャラリーの画像の反映（sync_media の送信側。受信側は handlers_sync_media.go）。公開サイトのギャラリー（トップページの
// ギャラリー・本文の :::gallery）はタグで media の行を引くため、「公開サーバーへ反映する」と記事の直接公開のときに、
// そのタグの付いたメディアライブラリの画像の記録と画像ファイルを公開サーバーへ送る。
//
// 逆向きに、公開サーバーのメディアライブラリ（AI アプリが公開サーバーで登録した画像など）をこの PC に取り込み（fetch_media。
// SyncMediaFromRemote）、この PC で消した画像を公開サーバーからも消す（delete_media。sendMediaTombstones）。
//
// この PC で変えた説明（代替テキスト・キャプション・タグ。local_dirty_meta）は、読者に見えるかで送り方を分ける:
//   - タグの付いた画像はフォトギャラリーに出るため、「公開サーバーへ反映する」（pushRemoteMedia・sendChangedMediaMeta）と記事の直接公開の
//     ときに送る。
//   - タグの無い画像（この PC でも公開サーバーでも）は読者に見えないため、メディアライブラリの取り込みのときに送る
//     （sendRemoteMediaMeta）。
//
// docs/specs/media-sync-ux.md §2.1。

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
	// Records は公開サーバーに保存した（または同じ内容で保存済みだった）記録の数。
	Records int
	// Files は公開サーバーに無かったため送った画像ファイルの数。
	Files int
	// Untagged は公開サーバーで、このPCでタグを外した（または削除した）ためにタグを外した画像の数。
	Untagged int
}

// remoteGalleryTags は設定反映・一括同期で画像を送るギャラリーのタグを返す。トップページのフォトギャラリーの
// タグ frontTags を先頭に、公開中の記事の本文の :::gallery のタグを続ける（重複なし・maxSyncMediaTags 個まで）。
// 記事の :::gallery も公開サーバーの media をタグで引くため、メディアライブラリでタグを変えたことを、記事を公開し直さずに
// 反映できるようにする。
func (s *Server) remoteGalleryTags(ctx context.Context, frontTags []string) ([]string, error) {
	tags := slices.Clone(frontTags)
	var bodies []string
	if err := s.db.SelectContext(ctx, &bodies, `SELECT a.content_markdown FROM articles a WHERE `+publishedCondition+`
			AND instr(a.content_markdown, ':::gallery') > 0 ORDER BY a.published_at DESC, a.id`,
		article.StatusPublished, s.now().UTC()); err != nil {
		return nil, fmt.Errorf("server: remote media: list gallery articles: %w", err)
	}
	for _, body := range bodies {
		for _, tag := range galleryTagsIn(body) {
			if len(tags) >= maxSyncMediaTags {
				return tags, nil
			}
			if !slices.Contains(tags, tag) {
				tags = append(tags, tag)
			}
		}
	}
	return tags, nil
}

// remoteTagMediaIDs は tags のタグごとに、いまそのタグが付いているメディアライブラリの画像の ID をすべて返す
// （sync_media の TagMediaIDs）。公開サーバーはこの一覧に無い画像からタグを外すため、送る記録の上限（maxRemoteMediaItems）
// や画像ファイルの有無にかかわらず全部を並べる。公開サーバーが受け取れない形のタグ、画像が maxSyncMediaTagIDs 枚を
// 超えるタグは、タグを外す対象にしない（一覧に含めない）。
func (s *Server) remoteTagMediaIDs(ctx context.Context, tags []string) (map[string][]string, error) {
	out := map[string][]string{}
	for _, tag := range tags {
		if !validSyncMediaTag(tag) || len(out) >= maxSyncMediaTags {
			continue
		}
		if _, done := out[tag]; done {
			continue
		}
		var ids []string
		if err := s.db.SelectContext(ctx, &ids, `SELECT id FROM media m
			WHERE `+mediaTagMatchSQL+`
			ORDER BY `+mediaSortOrders[mediaSortTakenDesc]+` LIMIT ?`, mediaTagMatchArg(tag), maxSyncMediaTagIDs+1); err != nil {
			return nil, fmt.Errorf("server: remote media: ids of %q: %w", tag, err)
		}
		if len(ids) > maxSyncMediaTagIDs {
			continue
		}
		// 公開サーバーが受け取れない形の ID の画像は、公開サーバーにも無い（normalizeSyncMedia が断る）。
		out[tag] = slices.DeleteFunc(ids, func(id string) bool { return !syncArticleIDPattern.MatchString(id) })
	}
	return out, nil
}

// galleryTagsIn は Markdown の本文が :::gallery で使うタグを、出現順・重複なしで返す。公開サイトと同じパーサーで
// 読むため、コードブロックの中の記法などは含まない。
func galleryTagsIn(text string) []string {
	var tags []string
	_, _ = markdown.RenderWithGalleryQuery(text, func(q markdown.GalleryQuery) ([]markdown.GalleryImage, error) {
		if tag := strings.TrimSpace(q.Tag); tag != "" && !slices.Contains(tags, tag) {
			tags = append(tags, tag)
		}
		return nil, nil
	})
	return tags
}

// remoteMediaFor は tags のどれかが付いたメディアライブラリの画像を、公開サーバーへ送る記録にして返す。
// タグごとに最新 limit 件まで取得する（0 は上限なし）。files は画像ファイルのローカルのパス（送るファイル名をキーにする）。
// 公開サーバーが受け取れない名前のファイルと、ローカルに無いファイルは記録から外し、画像ファイルが1つも残らない記録は送らない。
func (s *Server) remoteMediaFor(ctx context.Context, tags []string, limit int) (records []SyncMedia, files map[string]string, err error) {
	files = map[string]string{}
	seen := map[string]bool{}
	queryLimit := limit
	if limit == 0 {
		queryLimit = -1 // SQLite は負の LIMIT で全件を返す。
	}
	for _, tag := range tags {
		var rows []struct {
			mediaRecord
			TakenAt *time.Time `db:"taken_at"`
		}
		if err := s.db.SelectContext(ctx, &rows, `SELECT id, filename, path_original, path_large, path_medium, path_small,
				width, height, mime_type, alt, caption, ai_tags, created_at, taken_at FROM media m
			WHERE `+mediaTagMatchSQL+`
			ORDER BY `+mediaSortOrders[mediaSortTakenDesc]+` LIMIT ?`, mediaTagMatchArg(tag), queryLimit); err != nil {
			return nil, nil, fmt.Errorf("server: remote media: list %q: %w", tag, err)
		}
		for _, row := range rows {
			if seen[row.ID] {
				continue
			}
			seen[row.ID] = true
			m := SyncMedia{ID: row.ID, Filename: row.Filename, Width: row.Width, Height: row.Height, MimeType: row.MimeType,
				Alt: row.Alt, Caption: row.Caption, AITags: row.AITags, CreatedAt: row.CreatedAt, TakenAt: row.TakenAt}
			paths := map[string]string{}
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
				paths[name] = local
			}
			if len(paths) == 0 {
				continue
			}
			records = append(records, m)
			for name, local := range paths {
				files[name] = local
			}
		}
	}
	return records, files, nil
}

// pushRemoteMedia は tags のどれかが付いた画像の記録と画像ファイルを公開サーバーへ sync_media で送る。まず記録だけを送り、
// 公開サーバーに無いと言われた画像ファイルを、その記録とともに何回かに分けて送り直す（画像ファイルがそろっていれば、
// 記録の送信で済む）。最初の要求には、タグごとのいまの画像の一覧（TagMediaIDs）も付け、このPCでタグを
// 外した画像・削除した画像から、公開サーバーでもそのタグを外してもらう（タグの付いた画像が1枚も無くなったタグも送る）。
// 公開サーバーが保存した記録からは、送っていない説明の変更の印（local_dirty_meta）を外す（clearMediaMetaDirty）。
// PC と公開サーバーは同じ版で動かすため、応答が読めない・断られたときはエラーを返す。
func (s *Server) pushRemoteMedia(ctx context.Context, cfg remoteConfig, tags []string, limit int) (remoteMediaResult, error) {
	return s.pushRemoteMediaWithProgress(ctx, cfg, tags, limit, nil)
}

// pushRemoteMediaWithProgress は、各バッチの応答を受け取るたびに onProgress に保存済みの記録の累計を渡す。
func (s *Server) pushRemoteMediaWithProgress(ctx context.Context, cfg remoteConfig, tags []string, limit int, onProgress func(saved int)) (remoteMediaResult, error) {
	var result remoteMediaResult
	records, files, err := s.remoteMediaFor(ctx, tags, limit)
	if err != nil {
		return result, err
	}
	tagIDs, err := s.remoteTagMediaIDs(ctx, tags)
	if err != nil || (len(records) == 0 && len(tagIDs) == 0) {
		return result, err
	}
	send := func(media []SyncMedia, images []SyncImage, tagIDs map[string][]string) (*SyncMediaResponse, error) {
		var out SyncMediaResponse
		err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionSyncMedia, Media: media, Images: images, TagMediaIDs: tagIDs}, &out)
		if err != nil {
			return nil, err
		}
		if out.Action != SyncActionSyncMedia {
			return nil, &remoteError{Status: http.StatusOK, Message: "公開サーバーの応答を読み取れませんでした。公開サーバーの SORUS を更新してください"}
		}
		s.clearMediaMetaDirty(ctx, cfg, media, out.Saved)
		result.Records += len(out.Saved)
		if onProgress != nil {
			onProgress(result.Records)
		}
		return &out, nil
	}

	// 1. 記録だけを送る。画像ファイルがそろっている記録はこの時点で保存される。タグを外す一覧は最初の要求にだけ付ける
	// （送る記録が無くても、タグを外すために1回は送る）。
	missing := map[string]bool{}
	for start := 0; start == 0 || start < len(records); start += maxSyncMediaItems {
		var ids map[string][]string
		if start == 0 && len(tagIDs) > 0 {
			ids = tagIDs
		}
		out, err := send(records[start:min(start+maxSyncMediaItems, len(records))], nil, ids)
		if err != nil {
			return result, err
		}
		for _, name := range out.Missing {
			missing[name] = true
		}
		if ids != nil {
			if out.Untagged == nil {
				return result, &remoteError{Status: http.StatusOK, Message: "公開サーバーの応答を読み取れませんでした。公開サーバーの SORUS を更新してください"}
			}
			result.Untagged = len(out.Untagged)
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
		out, err := send(batch, images, nil)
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

// clearMediaMetaDirty は、sync_media で送った記録 sent のうち公開サーバーが保存したもの（saved）から、送っていない説明の
// 変更の印（local_dirty_meta）を外す。送った後にこの PC で代替テキスト・キャプション・タグが変わった記録は、まだ送っていない
// 変更があるため印を残す。外せなくてもログに残すだけにする（次に送ったときに外す）。
func (s *Server) clearMediaMetaDirty(ctx context.Context, cfg remoteConfig, sent []SyncMedia, saved []string) {
	var done []SyncMedia
	for _, m := range sent {
		if slices.Contains(saved, m.ID) {
			done = append(done, m)
		}
	}
	if len(done) == 0 {
		return
	}
	raw, err := json.Marshal(done)
	if err == nil {
		err = s.inRemoteTx(ctx, cfg, func(tx *sqlx.Conn) error {
			_, err := tx.ExecContext(ctx, `UPDATE media AS m SET local_dirty_meta = 0 FROM json_each(?) j
				WHERE m.id = json_extract(j.value, '$.id') AND m.local_dirty_meta != 0
					AND m.alt IS json_extract(j.value, '$.alt') AND m.caption IS json_extract(j.value, '$.caption')
					AND m.ai_tags IS json_extract(j.value, '$.ai_tags')`, string(raw))
			return err
		})
	}
	if err != nil {
		s.echo.Logger.Warnf("remote media: clear unsent descriptions: %v", err)
	}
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
	// Sent は、この PC で変えたタグの無い画像の説明を送り、公開サーバーが保存した記録の数（sendRemoteMediaMeta）。
	Sent int
}

// SyncMediaFromRemote は公開サーバーのメディアライブラリの記録（fetch_media）を maxSyncMediaItems 件ずつすべて読み、この PC の
// メディアライブラリに取り込む。
//
//   - この PC に無い記録は登録する（登録した人は分からないため空）。この PC で消した画像（media_tombstones）は登録しない。
//   - この PC にある記録は、この PC に公開サーバーへ送っていない説明の変更（local_dirty_meta）が無ければ、公開サーバーの
//     代替テキスト・キャプション・タグにそろえる。送っていない変更があれば、この PC の説明を残す。ファイルの場所などは変えない。
//   - 送っていない変更のある記録のうち、この PC でも公開サーバーでもタグの無いもの（フォトギャラリーに出ない）は、この PC の
//     説明を公開サーバーへ送り、保存されたら印を外す（sendRemoteMediaMeta。sync_media を使える編集者・管理者の招待のときだけ）。
//     タグの付いた画像の説明は読者に見えるため、「公開サーバーへ反映する」で送る（pushRemoteMedia・sendChangedMediaMeta）。
//   - 取り込んだ記録の画像・動画のファイルのうち、この PC に無いものはバックグラウンドで取得する（小さいサイズから。
//     WaitForMediaSync で待てる）。
//
// 一覧を読む前に、この PC で消して公開サーバーにまだ伝えていない画像を delete_media で送る（管理者の招待のときだけ。送れなければ
// 次の取り込みで送り直す）。公開サーバーとの自動同期をしない設定（remoteSyncConfig）なら何もしない。一覧を読めなければエラーを
// 返す（読めたページまでは取り込んだまま。記録は追加・更新だけなので、次の取り込みで続きから揃う）。
func (s *Server) SyncMediaFromRemote(ctx context.Context) (RemoteMediaSyncResult, error) {
	var res RemoteMediaSyncResult
	cfg, info, ok := s.remoteSyncConfig(auth.CanSubmitDraft)
	if !ok {
		return res, nil
	}
	// 説明を送れるのは sync_media を使える立場（editor, admin）だけ。書き手の招待では、この PC の説明を残すだけにする。
	sendMeta := syncPermissions[SyncActionSyncMedia](info.Role)
	if canDeleteSyncMedia(info.Role) {
		n, err := s.sendMediaTombstones(ctx, cfg)
		res.Deleted = n
		if err != nil {
			s.echo.Logger.Warnf("remote media: delete on the publish server: %v", err)
		}
	}
	unreadable := &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable,
		Message: "公開サーバーのメディアライブラリの一覧を読み取れませんでした。公開サーバーの SORUS を更新してください"}
	for offset := 0; ; {
		var page SyncMediaListResponse
		if err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionFetchMedia, Limit: maxSyncMediaItems, Offset: offset}, &page); err != nil {
			return res, err
		}
		if page.Action != SyncActionFetchMedia || len(page.Items) > maxSyncMediaItems || (page.HasMore && len(page.Items) == 0) {
			return res, unreadable
		}
		if err := s.receiveRemoteMediaPage(ctx, cfg, page.Items, sendMeta, &res); err != nil {
			return res, err
		}
		if !page.HasMore {
			return res, nil
		}
		offset += len(page.Items)
	}
}

// receiveRemoteMediaPage は fetch_media の1ページ items をこの PC のメディアライブラリに取り込み、結果を res に足す
// （SyncMediaFromRemote）。墓標・既にある記録の確かめと書き込みを1つの書き込みトランザクションで行い、その間に消された画像を
// 登録し直さない。書き込んだ後に、記録の画像・動画のファイルのうちこの PC に無いものを取得の待ち行列に入れる。sendMeta なら、
// 送っていない説明の変更のある記録のうち、この PC でも公開サーバーでもタグの無いものの説明を公開サーバーへ送る
// （sendRemoteMediaMeta）。
func (s *Server) receiveRemoteMediaPage(ctx context.Context, cfg remoteConfig, items []SyncMedia, sendMeta bool, res *RemoteMediaSyncResult) error {
	res.Listed += len(items)
	valid := make([]SyncMedia, 0, len(items))
	ids := make([]string, 0, len(items))
	for _, m := range items {
		// 公開サーバーが sync_media で受け付けるのと同じ形の記録だけを取り込む（ファイル名の無い記録・長すぎる説明などは読み飛ばす）。
		norm, err := normalizeSyncMedia([]SyncMedia{m}, false)
		if err != nil || slices.Contains(ids, norm[0].ID) {
			res.Skipped++
			continue
		}
		valid = append(valid, norm[0])
		ids = append(ids, norm[0].ID)
	}
	if len(valid) == 0 {
		return nil
	}
	rawIDs, err := json.Marshal(ids)
	if err != nil {
		return err
	}

	// unsent は公開サーバーへ送る説明: 公開サーバーの記録（ファイルの場所などは公開サーバーのまま）に、この PC の説明を入れたもの。
	var unsent []SyncMedia
	// files は記録の ID ごとの、取得するファイル（同期のメディアのファイルの取得は記録の ID で境界を確かめる）。
	type mediaFiles struct {
		id    string
		names []string
	}
	var files []mediaFiles
	err = s.inRemoteTx(ctx, cfg, func(tx *sqlx.Conn) error {
		var tombstoned []string
		if err := tx.SelectContext(ctx, &tombstoned, `SELECT media_id FROM media_tombstones
			WHERE media_id IN (SELECT value FROM json_each(?))`, string(rawIDs)); err != nil {
			return fmt.Errorf("tombstones: %w", err)
		}
		type localRecord struct {
			mediaRecord
			Dirty bool `db:"local_dirty_meta"`
		}
		var rows []localRecord
		if err := tx.SelectContext(ctx, &rows, `SELECT id, path_original, path_large, path_medium, path_small, alt, caption, ai_tags,
				local_dirty_meta FROM media WHERE id IN (SELECT value FROM json_each(?))`, string(rawIDs)); err != nil {
			return fmt.Errorf("existing: %w", err)
		}
		existing := make(map[string]localRecord, len(rows))
		for _, r := range rows {
			existing[r.ID] = r
		}
		for _, m := range valid {
			if slices.Contains(tombstoned, m.ID) {
				// この PC で消した画像。公開サーバーから消せていなくても登録し直さない。
				res.Skipped++
				continue
			}
			if local, ok := existing[m.ID]; ok {
				r, err := tx.ExecContext(ctx, `UPDATE media SET alt = ?, caption = ?, ai_tags = ?
					WHERE id = ? AND local_dirty_meta = 0 AND (alt IS NOT ? OR caption IS NOT ? OR ai_tags IS NOT ?)`,
					m.Alt, m.Caption, m.AITags, m.ID, m.Alt, m.Caption, m.AITags)
				if err != nil {
					return fmt.Errorf("update %s: %w", m.ID, err)
				}
				if n, _ := r.RowsAffected(); n > 0 {
					res.Updated++
				}
				// 送っていない説明は、どちらでもタグが無ければ（読者に見えなければ）送る。公開サーバーが受け取れない説明は送らない。
				if sendMeta && local.Dirty && m.AITags == "" && strings.TrimSpace(local.AITags) == "" {
					meta := m
					meta.Alt, meta.Caption, meta.AITags = local.Alt, local.Caption, local.AITags
					if _, err := normalizeSyncMedia([]SyncMedia{meta}, false); err == nil {
						unsent = append(unsent, meta)
					}
				}
				files = append(files, mediaFiles{m.ID, remoteMediaFetchOrder(local.fileNames())})
				continue
			}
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
			if _, err := tx.ExecContext(ctx, `INSERT INTO media (id, filename, path_original, path_large, path_medium,
					path_small, width, height, mime_type, uploaded_by, alt, caption, ai_tags, created_at, taken_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?, ?, ?)`,
				m.ID, m.Filename, path(m.PathOriginal), path(m.PathLarge), path(m.PathMedium), path(m.PathSmall),
				m.Width, m.Height, m.MimeType, m.Alt, m.Caption, m.AITags, m.CreatedAt.UTC().Format(image.TakenAtLayout), takenAt); err != nil {
				return fmt.Errorf("add %s: %w", m.ID, err)
			}
			res.Added++
			files = append(files, mediaFiles{m.ID, remoteMediaFetchOrder(m.files())})
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("server: remote media: %w", err)
	}
	for _, f := range files {
		res.Files += s.enqueueRemoteFiles(cfg, f.id, f.names)
	}
	if len(unsent) > 0 {
		sent, err := s.sendRemoteMediaMeta(ctx, cfg, unsent)
		res.Sent += sent
		if err != nil {
			s.echo.Logger.Warnf("remote media: send descriptions: %v", err) // 印が残り、次の取り込みで送り直す。
		}
	}
	return nil
}

// sendRemoteMediaMeta は、この PC で変えて公開サーバーへ送っていない説明を、記録 media（maxSyncMediaItems 件まで）として sync_media で
// 送り、公開サーバーが保存した記録から印を外して（clearMediaMetaDirty）、その数を返す。ファイルは送らない（公開サーバーにあるファイルを
// そのまま使い、そろっていない記録は保存されずに印が残る）。
func (s *Server) sendRemoteMediaMeta(ctx context.Context, cfg remoteConfig, media []SyncMedia) (int, error) {
	var out SyncMediaResponse
	if err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionSyncMedia, Media: media}, &out); err != nil {
		return 0, err
	}
	if out.Action != SyncActionSyncMedia {
		return 0, &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable}
	}
	s.clearMediaMetaDirty(ctx, cfg, media, out.Saved)
	return len(out.Saved), nil
}

// sendChangedMediaMeta は、この PC で変えて公開サーバーへ送っていない説明・タグ（local_dirty_meta）をすべて送る。ギャラリーのタグが付いた
// 画像は先に pushRemoteMedia が送るため、残るのはタグを外した画像など。公開サーバーは、編集者の招待では、一覧（TagMediaIDs）に無い画像の
// うち自分が入れたものからしかタグを外さないため、この PC で変えた画像を1つずつ伝える。公開サーバーに無い画像は、保存もファイルの送信も
// しない（使っていない画像を公開しない）。
func (s *Server) sendChangedMediaMeta(ctx context.Context, cfg remoteConfig) error {
	var rows []struct {
		mediaRecord
		TakenAt *time.Time `db:"taken_at"`
	}
	if err := s.db.SelectContext(ctx, &rows, `SELECT id, filename, path_original, path_large, path_medium, path_small,
			width, height, mime_type, alt, caption, ai_tags, created_at, taken_at FROM media WHERE local_dirty_meta != 0 ORDER BY id`); err != nil {
		return fmt.Errorf("server: remote media: list changed descriptions: %w", err)
	}
	var changed []SyncMedia
	for _, row := range rows {
		m := SyncMedia{ID: row.ID, Filename: row.Filename, Width: row.Width, Height: row.Height, MimeType: row.MimeType,
			Alt: row.Alt, Caption: row.Caption, AITags: row.AITags, CreatedAt: row.CreatedAt, TakenAt: row.TakenAt}
		for _, f := range []struct {
			dst  *string
			path string
		}{{&m.PathOriginal, row.PathOriginal}, {&m.PathLarge, row.PathLarge}, {&m.PathMedium, row.PathMedium}, {&m.PathSmall, row.PathSmall}} {
			if name, ok := safeUploadName(f.path); ok && syncMediaFileName(name) {
				*f.dst = name
			}
		}
		if _, err := normalizeSyncMedia([]SyncMedia{m}, false); err == nil { // 公開サーバーが受け取れない記録は、公開サーバーにも無い。
			changed = append(changed, m)
		}
	}
	for batch := range slices.Chunk(changed, maxSyncMediaItems) {
		if _, err := s.sendRemoteMediaMeta(ctx, cfg, batch); err != nil {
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
		if len(ids) < maxSyncMediaItems || len(settled) < len(ids) {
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
