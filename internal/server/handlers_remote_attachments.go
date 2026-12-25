package server

// 記事の添付資料（PDF など）の送信（sync_attachments の送信側。受信側は handlers_sync_attachments.go）。記事を公開サーバーへ
// 公開したあとに、その記事の添付資料の記録をすべて送り、公開サーバーに無いと言われたファイルを1件ずつ送る。PC で削除した
// 添付資料は、公開サーバーからも消してもらう（RemovedAttachments）。
//
// どちらの向きでも、公開サーバーが「この記事から消した」と返した資料だけを、この PC からも消す（dropDeletedAttachments）。
//
// 逆向きに、公開サーバーの AI アプリが記事に添えた添付資料を、記事を取り込むときにこの PC へ取り込む（fetch_attachments と
// /attachments/<ID>/download。SyncAttachmentsFromRemote。docs/specs/media-sync-ux.md §2.1）。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
)

const (
	// remoteAttachmentTimeout は添付資料1件を送る・取得する要求の制限時間。30MB の PDF を遅い回線で送っても間に合う長さにする。
	remoteAttachmentTimeout = 5 * time.Minute
	// remoteAttachmentsJobTimeout は記事1件の添付資料の取り込み（一覧の読み込みと、無いファイルの取得）の制限時間。
	remoteAttachmentsJobTimeout = 15 * time.Minute
	// remoteSettingSharedAttachments は、公開サーバーとこの PC の両方にあると確かめた添付資料の ID を記事ごとに覚える settings の
	// キー（JSON の {記事 ID: [添付資料 ID]}）。公開サーバーから取り込んだ資料・この PC から送った資料を覚えておき、この PC で
	// 消した資料を、消したことを公開サーバーへ送る前に取り込み直さない。この PC の添付資料が、最後にそろえたときから変わったかも、この
	// 記録と比べて決める（unsentArticles）。公開サーバーからもこの PC からも消えた資料は忘れる。
	remoteSettingSharedAttachments = "remote_shared_attachments"
)

// remoteLocalAttachment は送る添付資料1件と、この PC のファイルのパス（無ければ空）。
type remoteLocalAttachment struct {
	SyncAttachment
	local string
}

// localAttachmentsFor は記事 articleID の添付資料を、送る記録にして返す。ファイルが PC に無い資料は SHA-256 を空にする。
func (s *Server) localAttachmentsFor(ctx context.Context, articleID string) ([]remoteLocalAttachment, error) {
	var rows []attachmentView
	if err := s.db.SelectContext(ctx, &rows, `SELECT `+attachmentColumns+` FROM attachments
		WHERE article_id = ? ORDER BY created_at, id`, articleID); err != nil {
		return nil, fmt.Errorf("server: remote attachments: list: %w", err)
	}
	out := make([]remoteLocalAttachment, 0, len(rows))
	for _, r := range rows {
		if !syncAttachmentIDPattern.MatchString(r.ID) {
			continue
		}
		a := remoteLocalAttachment{SyncAttachment: SyncAttachment{ID: r.ID, Filename: r.Filename, Size: r.FileSize, CreatedAt: r.CreatedAt}}
		if p, ok := s.attachmentPath(r.FilePath); ok {
			if sum, size, err := fileSHA256(p); err == nil {
				a.SHA256, a.Size, a.local = sum, size, p
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("server: remote attachments: read %s: %w", r.ID, err)
			}
		}
		out = append(out, a)
	}
	return out, nil
}

// pushRemoteAttachments は記事 a の添付資料を公開サーバーへ送る。記事は公開サーバーにすでにある（publish_article の後）こと。
// remoteCount は公開サーバーにあるその記事の添付資料の数（publish_article の応答。分からなければ nil）。この PC にも
// 公開サーバーにも添付資料が無ければ、消すものも送るものも無いため要求を送らない（多くの記事を続けて送るときの要求の数を減らす）。
// 公開サーバーから消してもらうのは、前にそろえた記録（sharedRemoteAttachments）にあり、この PC で消した資料だけ。この PC がまだ知らない
// 資料（ほかの PC・AI アプリが足したもの）は、次に取り込む（SyncAttachmentsFromRemote）。ほかで消されていた資料は、この PC からも消す。
// PC と公開サーバーは同じ版で動かすため、断られたときは成功とせず、エラーを返す。
func (s *Server) pushRemoteAttachments(ctx context.Context, cfg remoteConfig, a *article.Article, remoteCount *int) error {
	local, err := s.localAttachmentsFor(ctx, a.ID)
	if err != nil {
		return err
	}
	removed := slices.DeleteFunc(s.sharedRemoteAttachments(a.ID), func(id string) bool {
		return slices.ContainsFunc(local, func(l remoteLocalAttachment) bool { return l.ID == id })
	})
	if len(local) == 0 && len(removed) == 0 && remoteCount != nil && *remoteCount == 0 {
		return nil
	}
	client := remoteHTTPClient
	send := func(items []SyncAttachment, removed []string) (*SyncAttachmentsResponse, error) {
		var out SyncAttachmentsResponse
		err := callRemoteWith(ctx, client, cfg, SyncRequest{Action: SyncActionSyncAttachments, ArticleID: a.ID,
			Attachments: items, RemovedAttachments: removed}, &out)
		if err != nil {
			return nil, err
		}
		if out.Action != SyncActionSyncAttachments {
			return nil, &remoteError{Status: http.StatusOK, Message: "公開サーバーの応答を読み取れませんでした。公開サーバーの SORUS を更新してください"}
		}
		if err := s.dropDeletedAttachments(ctx, cfg, a.ID, out.Removed); err != nil {
			return nil, err
		}
		local = slices.DeleteFunc(local, func(l remoteLocalAttachment) bool { return slices.Contains(out.Removed, l.ID) })
		return &out, nil
	}

	// 1. 記録だけを送る（PC で消した資料は公開サーバーからも消してもらう）。
	records := make([]SyncAttachment, len(local))
	for i, l := range local {
		records[i] = l.SyncAttachment
	}
	out, err := send(records, removed)
	if err != nil {
		return err
	}
	// 送り終えたら、この PC に残る添付資料はすべて公開サーバーにもある。消した資料は公開サーバーにも無いので、記録から外す。
	shared := func() {
		ids := make([]string, len(local))
		for i, l := range local {
			ids[i] = l.ID
		}
		if err := s.recordSharedRemoteAttachments(ctx, cfg, a.ID, ids); err != nil {
			s.echo.Logger.Warnf("remote attachments: remember the sent attachments of article %s: %v", a.ID, err)
		}
	}
	if len(out.Missing) == 0 {
		shared()
		return nil
	}

	// 2. 公開サーバーに無いファイルを、1件ずつ中身を付けて送る。
	client = remoteAttachmentHTTPClient()
	for _, id := range out.Missing {
		i := slices.IndexFunc(local, func(l remoteLocalAttachment) bool { return l.ID == id })
		if i < 0 {
			continue
		}
		item := local[i]
		if item.local == "" {
			return &remoteError{Status: http.StatusOK,
				Message: fmt.Sprintf("添付資料「%s」のファイルがこの PC に見つからないため、公開サーバーへ送れませんでした。記事の編集画面で添付し直してください", item.Filename)}
		}
		data, err := os.ReadFile(item.local)
		if err != nil {
			return fmt.Errorf("server: remote attachments: read %s: %w", item.ID, err)
		}
		rec := item.SyncAttachment
		rec.Data, rec.Size, rec.SHA256 = data, int64(len(data)), sha256Hex(data)
		res, err := send([]SyncAttachment{rec}, nil)
		if err != nil {
			var re *remoteError
			if errors.As(err, &re) && re.Status == http.StatusRequestEntityTooLarge {
				re.Message = fmt.Sprintf("添付資料「%s」が大きすぎて、公開サーバーが受け取れませんでした（公開サーバーの SORUS を更新するか、前段のプロキシの要求の上限を 50MB 以上にしてください）", item.Filename)
			}
			return err
		}
		if len(res.Saved) != 1 && !slices.Contains(res.Removed, item.ID) { // 送る間に消された資料は、届かなくてよい。
			return &remoteError{Status: http.StatusOK, Message: fmt.Sprintf("公開サーバーに添付資料「%s」を保存できませんでした", item.Filename)}
		}
	}
	shared()
	return nil
}

// remoteAttachmentHTTPClient は添付資料のファイルを送る HTTP クライアント（制限時間を延ばす）。
func remoteAttachmentHTTPClient() *http.Client {
	c := *remoteHTTPClient
	c.Timeout = remoteAttachmentTimeout
	return &c
}

// --- 公開サーバーからの取り込み（fetch_attachments） ---

// RemoteAttachmentSyncResult は SyncAttachmentsFromRemote の結果。
type RemoteAttachmentSyncResult struct {
	// Listed は公開サーバーにあるその記事の添付資料の数。
	Listed int
	// Received はこの PC に取り込んだ添付資料の ID。
	Received []string
	// Failed は取り込めなかった添付資料の数（次に取り込むときにもう一度試す）。
	Failed int
}

// startRemoteAttachments は記事 articleID の添付資料の取り込み（SyncAttachmentsFromRemote）をバックグラウンドで始め、終わったときに
// 閉じる channel を返す。同じ記事の取り込みが動いていれば、新しく始めずにその channel を返す（started は false）。userID はこの PC で
// 取り込む利用者（添付資料の登録者）。pooled なら画像の取得と同じ待ち行列に並べ（一括の同期）、そうでなければ（開いた画面が
// 終わりを待つ）すぐに動かす。ID の形の正しくない記事は取り込まない（nil を返す）。
func (s *Server) startRemoteAttachments(cfg remoteConfig, articleID, userID string, pooled bool) (<-chan struct{}, bool) {
	if !syncArticleIDPattern.MatchString(articleID) {
		return nil, false
	}
	return s.startRemoteJob(remoteAttachmentsJobKey(articleID), pooled, remoteAttachmentsJobTimeout, func(ctx context.Context) error {
		_, err := s.SyncAttachmentsFromRemote(ctx, cfg, articleID, userID)
		return err
	})
}

// dropDeletedAttachments は、公開サーバーが「記事 articleID から消した」と返した添付資料 ids を、この PC の一覧とファイルからも消す。
// 公開サーバーの一覧に無いだけの資料は、作り直した・前のバックアップに戻した公開サーバーにまだ届いていないだけかもしれないため、消さない。
func (s *Server) dropDeletedAttachments(ctx context.Context, cfg remoteConfig, articleID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return s.whileConnected(cfg, func() error {
		for _, id := range ids {
			if _, err := s.removeAttachment(ctx, s.echo.Logger, articleID, id, nil); err != nil {
				return fmt.Errorf("server: remote attachments: remove %s: %w", id, err)
			}
		}
		return nil
	})
}

// SyncAttachmentsFromRemote は公開サーバーの記事 articleID の添付資料の一覧（fetch_attachments）を読み、この PC に無い資料の
// ファイルを /attachments/<ID>/download から同期 API のトークンで取得して、同じ ID で AttachmentDir と attachments に保存する
// （公開サーバーの AI アプリが cms_add_attachment で添えた資料を、この PC の記事の添付資料の一覧に出す）。
//
//   - この PC で消した資料は取り込み直さない。公開サーバーとこの PC の両方にあると確かめた資料（取り込んだ資料・送った資料）を
//     記事ごとに覚えておき（remoteSettingSharedAttachments）、覚えている資料がこの PC に無ければ、消したものとして扱う。
//   - 公開サーバーがこの記事から消した資料は、この PC からも消す（dropDeletedAttachments）。件数の上限に空きができるよう、取り込む前に消す。
//   - ファイルは管理画面の添付と同じ検査（拡張子・中身の形式・実行ファイルやマクロの拒否・大きさと件数の上限）を通ったものだけを
//     保存する。
//   - 登録者は userID（この PC の利用者）。その利用者がこの PC にいなければ、記事の執筆者にする（attachments.uploaded_by は
//     この PC の利用者でなければならない）。
//
// この PC に記事が無いとき、公開サーバーにその記事が無い・この招待で読めない（404・403）ときは何もしない。一覧を読めなければ
// エラーを返す。取り込めなかった資料はログに残して数え、次に呼んだときにもう一度取り込む。
func (s *Server) SyncAttachmentsFromRemote(ctx context.Context, cfg remoteConfig, articleID, userID string) (RemoteAttachmentSyncResult, error) {
	var res RemoteAttachmentSyncResult
	var exists bool
	if err := s.db.GetContext(ctx, &exists, `SELECT EXISTS (SELECT 1 FROM articles WHERE id = ?)`, articleID); err != nil || !exists {
		return res, err
	}
	var out SyncAttachmentListResponse
	err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionFetchAttachments, ArticleID: articleID}, &out)
	if remoteNotReadable(err) {
		return res, nil
	}
	if err != nil {
		return res, err
	}
	if out.Action != SyncActionFetchAttachments || out.ArticleID != articleID || len(out.Attachments) > maxAttachmentsPerArticle {
		return res, &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable,
			Message: "公開サーバーの添付資料の一覧を読み取れませんでした。公開サーバーの SORUS を更新してください"}
	}
	res.Listed = len(out.Attachments)
	if err := s.dropDeletedAttachments(ctx, cfg, articleID, out.Removed); err != nil {
		return res, err
	}

	ids := make([]string, 0, len(out.Attachments))
	for _, a := range out.Attachments {
		if syncAttachmentIDPattern.MatchString(a.ID) {
			ids = append(ids, a.ID)
		}
	}
	rawIDs, err := json.Marshal(ids)
	if err != nil {
		return res, err
	}
	var present []string
	if err := s.db.SelectContext(ctx, &present, `SELECT id FROM attachments WHERE article_id = ? OR id IN (SELECT value FROM json_each(?))`,
		articleID, string(rawIDs)); err != nil {
		return res, fmt.Errorf("server: remote attachments: %w", err)
	}
	shared := s.sharedRemoteAttachments(articleID)
	var keep []string
	for _, id := range shared {
		// 公開サーバーの一覧に無いだけの資料も、この PC では変えていないため、覚えたままにする（この PC で足した資料と取り違えない）。
		if slices.Contains(present, id) {
			keep = append(keep, id)
		}
	}
	for _, id := range ids {
		if slices.Contains(present, id) || slices.Contains(shared, id) {
			keep = append(keep, id) // この PC にある資料と、この PC で消した資料は取り込まない。
		}
	}
	for _, a := range out.Attachments {
		if !syncAttachmentIDPattern.MatchString(a.ID) || slices.Contains(keep, a.ID) {
			continue
		}
		if err := s.receiveRemoteAttachment(ctx, cfg, articleID, userID, a); err != nil {
			if ctx.Err() != nil {
				return res, err
			}
			s.echo.Logger.Warnf("remote sync: attachment %s of article %s: %v", a.ID, articleID, err)
			res.Failed++
			continue
		}
		res.Received = append(res.Received, a.ID)
		keep = append(keep, a.ID)
		// 1件ごとに記録し、途中で止まっても、受け取った資料をこの PC で足したものと取り違えない。
		if err := s.recordSharedRemoteAttachments(ctx, cfg, articleID, keep); err != nil {
			return res, err
		}
	}
	if err := s.recordSharedRemoteAttachments(ctx, cfg, articleID, keep); err != nil {
		return res, err
	}
	return res, nil
}

// receiveRemoteAttachment は公開サーバーの添付資料 a のファイルを取得して検査し、記事 articleID の添付資料として同じ ID で
// 保存する（SyncAttachmentsFromRemote）。保存するファイル名（ID + 拡張子）と MIME タイプは、管理画面の添付と同じく
// ファイル名の拡張子から決める。
func (s *Server) receiveRemoteAttachment(ctx context.Context, cfg remoteConfig, articleID, userID string, a SyncAttachment) error {
	filename := sanitizeFilename(a.Filename)
	ext := strings.ToLower(path.Ext(filename))
	typ, ok := attachmentTypes[ext]
	if filename == "" || !ok {
		return errAttachmentType
	}
	if a.Size < 0 || a.Size > s.cfg.MaxAttachmentSize {
		return errAttachmentTooLarge
	}
	stored := a.ID + ext
	dst, ok := s.attachmentPath(stored)
	if !ok {
		return errAttachmentType
	}
	data, err := getRemoteFile(ctx, cfg, AttachmentURLPrefix+a.ID+"/download", s.cfg.MaxAttachmentSize)
	if err != nil {
		return err
	}
	if err := inspectAttachment(bytesFile{bytes.NewReader(data)}, int64(len(data)), typ); err != nil {
		return err
	}
	if err := os.MkdirAll(s.cfg.AttachmentDir, 0o750); err != nil {
		return err
	}
	created := a.CreatedAt.UTC()
	if a.CreatedAt.IsZero() {
		created = time.Now().UTC()
	}

	err = s.inRemoteTx(ctx, cfg, func(tx *sqlx.Conn) error {
		var count int
		if err := tx.GetContext(ctx, &count, `SELECT COUNT(*) FROM attachments WHERE article_id = ?`, articleID); err != nil {
			return err
		}
		if count >= maxAttachmentsPerArticle {
			return errTooManyAttachments
		}
		r, err := tx.ExecContext(ctx, `INSERT INTO attachments (id, article_id, filename, file_path, file_size, mime_type, uploaded_by, created_at)
			SELECT ?, a.id, ?, ?, ?, ?, COALESCE((SELECT u.id FROM users u WHERE u.id = ?), a.author_id), ?
			FROM articles a WHERE a.id = ?
			ON CONFLICT(id) DO NOTHING`, a.ID, filename, stored, len(data), typ.MIME, userID, created, articleID)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			// 記事が消えたか、同じ ID の資料が先に保存された。
			var saved bool
			if err := tx.GetContext(ctx, &saved, `SELECT EXISTS (SELECT 1 FROM attachments WHERE id = ?)`, a.ID); err != nil {
				return err
			}
			if !saved {
				return article.ErrNotFound
			}
			return nil
		}
		// ファイルは、記録を書けた取り込みだけが置く。同じ資料の取り込みが重なっても、保存できなかった方は、もう一方のファイルに触らない。
		_, err = writeAttachmentFile(dst, bytes.NewReader(data), s.cfg.MaxAttachmentSize)
		return err
	})
	if err != nil {
		return fmt.Errorf("server: remote attachments: save: %w", err)
	}
	return nil
}

// sharedRemoteAttachments は記事 articleID について、公開サーバーとこの PC の両方にあると確かめた添付資料の ID を返す
// （remoteSettingSharedAttachments）。記録が無い・読めなければ nil。
func (s *Server) sharedRemoteAttachments(articleID string) []string {
	return s.loadSharedRemoteAttachments()[articleID]
}

// loadSharedRemoteAttachments は remoteSettingSharedAttachments の記録をすべて読む。読めない記録は無いものとする。
func (s *Server) loadSharedRemoteAttachments() map[string][]string {
	var all map[string][]string
	if raw := s.getSetting(remoteSettingSharedAttachments, ""); raw != "" {
		_ = json.Unmarshal([]byte(raw), &all)
	}
	return all
}

// recordSharedRemoteAttachments は記事 articleID の、公開サーバーとこの PC の両方にあると確かめた添付資料の ID を ids にする
// （空なら記事の記録を消す）。記録が変わるときは、この PC に無くなった記事の記録もいっしょに消す。
func (s *Server) recordSharedRemoteAttachments(ctx context.Context, cfg remoteConfig, articleID string, ids []string) error {
	ids = slices.Sorted(slices.Values(ids))
	ids = slices.Compact(ids)
	return s.whileConnected(cfg, func() error {
		all := s.loadSharedRemoteAttachments()
		if slices.Equal(slices.Sorted(slices.Values(all[articleID])), ids) {
			return nil
		}
		if all == nil {
			all = map[string][]string{}
		}
		if len(ids) == 0 {
			delete(all, articleID)
		} else {
			all[articleID] = ids
		}
		keys := make([]string, 0, len(all))
		for id := range all {
			keys = append(keys, id)
		}
		rawKeys, err := json.Marshal(keys)
		if err != nil {
			return err
		}
		var live []string
		if err := s.db.SelectContext(ctx, &live, `SELECT id FROM articles WHERE id IN (SELECT value FROM json_each(?))`, string(rawKeys)); err != nil {
			return fmt.Errorf("server: remote attachments: %w", err)
		}
		for id := range all {
			if !slices.Contains(live, id) {
				delete(all, id)
			}
		}
		if len(all) == 0 {
			_, err := s.db.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, remoteSettingSharedAttachments)
			return err
		}
		raw, err := json.Marshal(all)
		if err != nil {
			return err
		}
		return upsertSetting(s.db, remoteSettingSharedAttachments, string(raw))
	})
}
