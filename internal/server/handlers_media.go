package server

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/image"
	"sorus/internal/video"
)

// videoExtensions はメディアのアップロードで動画として扱う拡張子。MP4・WebM はそのまま保存し、ほかは ffmpeg で
// MP4 に変換する（internal/video）。ほかの拡張子は画像として扱う（internal/image）。
var videoExtensions = []string{".mp4", ".webm", ".mov", ".m4v", ".mkv", ".avi"}

func init() {
	// /uploads/ の動画を拡張子どおりの Content-Type で配信する（Go の既定の表には無く、OS の設定に頼らない）。
	for ext, typ := range map[string]string{".mp4": video.MimeMP4, ".webm": video.MimeWebM} {
		if err := mime.AddExtensionType(ext, typ); err != nil {
			panic(err)
		}
	}
}

// directVideoExtensions は変換せずにそのまま保存する動画の拡張子。videoExtensions のほか（MOV・M4V・MKV・AVI）は
// ffmpeg で MP4 に変換してから保存する。
var directVideoExtensions = []string{".mp4", ".webm"}

// isVideoFilename は name を動画としてアップロードするか（拡張子が videoExtensions のどれか）を返す。
func isVideoFilename(name string) bool {
	return slices.Contains(videoExtensions, strings.ToLower(filepath.Ext(name)))
}

// needsVideoTranscode は name が、保存する前に ffmpeg で MP4 に変換する動画（MOV・M4V・MKV・AVI）かを返す。
func needsVideoTranscode(name string) bool {
	return isVideoFilename(name) && !slices.Contains(directVideoExtensions, strings.ToLower(filepath.Ext(name)))
}

// mediaUploadPolicy は、メディアのアップロードで、選んだその場で（送る前に）利用者に知らせる条件。メディアライブラリと
// 記事の編集画面のファイルの欄（media.html・article_edit.html の data-needs-mp4・data-cloudflare-max-bytes・
// data-cloudflare-warning）に出し、media.js・editor.js が選んだファイルを送る前に確かめる。管理画面のアップロード
// （handleMediaUpload）も同じ条件で確かめる。
type mediaUploadPolicy struct {
	// CanTranscode はこのパソコンに ffmpeg があり、MOV などの動画を MP4 に変換して受け付けられるか。false なら、
	// MP4 に変換してから選ぶよう案内し、送らない（media_err_video_needs_mp4）。
	CanTranscode bool
	// CloudflareMaxBytes は公開先が Cloudflare（Pages・Workers）のとき、そこへ置ける1ファイルの上限
	// （video.CloudflareMaxFileSize）。ほかの公開先では 0。これより大きい動画は、公開できないことを知らせたうえで受け付ける。
	CloudflareMaxBytes int64
}

// CloudflareMaxMB は CloudflareMaxBytes を MB で返す（注意の文に出す）。
func (p mediaUploadPolicy) CloudflareMaxMB() int64 { return p.CloudflareMaxBytes >> 20 }

// ffmpegCheck は video.HasFFmpeg の結果を PATH ごとに ffmpegCheckTTL のあいだ覚えておく（hasFFmpegCached）。
var ffmpegCheck struct {
	sync.Mutex
	path    string
	ok      bool
	checked time.Time
}

// ffmpegCheckTTL は ffmpeg の有無を覚えておく長さ。ffmpeg を入れたあとは、これだけ待てば再起動しなくても画面に出る。
const ffmpegCheckTTL = time.Minute

// hasFFmpegCached は、このパソコンに ffmpeg があるかを、少しのあいだ覚えた結果で返す。編集画面・メディアライブラリを
// 開くたびに PATH のフォルダを一つずつ探さない（Windows のフォルダを多く含む WSL の PATH などでは遅い）。PATH が
// 変わったら探し直す。動画を変換するかどうかの判断（アップロード）は、覚えた結果でなく、その場で確かめる。
func hasFFmpegCached() bool {
	path := os.Getenv("PATH")
	ffmpegCheck.Lock()
	defer ffmpegCheck.Unlock()
	if ffmpegCheck.checked.IsZero() || ffmpegCheck.path != path || time.Since(ffmpegCheck.checked) > ffmpegCheckTTL {
		ffmpegCheck.path, ffmpegCheck.ok, ffmpegCheck.checked = path, video.HasFFmpeg(), time.Now()
	}
	return ffmpegCheck.ok
}

// mediaUploadPolicy は今の環境（ffmpeg の有無）と公開先の設定から、アップロードで知らせる条件を返す。
func (s *Server) mediaUploadPolicy() mediaUploadPolicy {
	p := mediaUploadPolicy{CanTranscode: hasFFmpegCached()}
	if isCloudflareKind(s.getSetting(publishSettingKind, "")) {
		p.CloudflareMaxBytes = video.CloudflareMaxFileSize
	}
	return p
}

// cloudflareWarning は、保存した動画（size バイト）が公開先の Cloudflare に置けない大きさのとき、表示言語 lang で
// アップロードの完了と公開時の制限を伝える。置けるとき・公開先が Cloudflare でないときは空。
func (p mediaUploadPolicy) cloudflareWarning(lang string, size int64) string {
	if p.CloudflareMaxBytes <= 0 || size <= p.CloudflareMaxBytes {
		return ""
	}
	notice := i18n.Translate(lang, "media_warn_cloudflare_too_large", p.CloudflareMaxMB())
	return i18n.Translate(lang, "media_warn_cloudflare_upload_complete", notice)
}

// isVideoMIME は media の mime_type が動画（video/mp4・video/webm）かを返す。
func isVideoMIME(mimeType string) bool {
	return strings.HasPrefix(mimeType, "video/")
}

// mediaResponse は画像・動画のアップロード API の JSON レスポンス。URL はサイトルートからのパス。
// 動画は1つのファイルだけなので、URL・OriginalURL・LargeURL・MediumURL・SmallURL はどれも同じ動画の URL で、
// Width・Height は 0。
type mediaResponse struct {
	ID          string `json:"id"`
	URL         string `json:"url"`
	OriginalURL string `json:"original_url"`
	LargeURL    string `json:"large_url"`
	MediumURL   string `json:"medium_url"`
	SmallURL    string `json:"small_url"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	MimeType    string `json:"mime_type"`
	Alt         string `json:"alt"`
	Caption     string `json:"caption"`
	// Markdown はエディタのカーソル位置にそのまま挿入できる画像構文（動画も同じ構文で、公開ページでは <video> になる）。
	Markdown string `json:"markdown"`
	// HTML は画像なら srcset 付きのレスポンシブな <img> タグ、動画なら公開ページと同じ <figure class="video-figure"> の
	// <video>（代替テキストを <figcaption> にする）。
	HTML string `json:"html"`
	// Transcoded は MOV などの動画を MP4 に変換して保存したか（動画だけ）。
	Transcoded bool `json:"transcoded,omitempty"`
	// Size は保存した動画ファイルのバイト数（動画だけ）。
	Size int64 `json:"size,omitempty"`
	// Warning は保存はしたが知らせておくこと（公開先の Cloudflare に置けない大きさの動画: mediaUploadPolicy.cloudflareWarning）。
	// MP4・WebM は画面が選んだときに知らせるが、MOV などは変換した後の大きさで決まるため、この結果で知らせる。
	Warning string `json:"warning,omitempty"`
}

// markdownAltReplacer は代替テキストから Markdown の画像構文を壊す文字を除く。
var markdownAltReplacer = strings.NewReplacer("[", "", "]", "", "\\", "", "\r", "", "\n", " ")

// handleMediaUpload は multipart の file フィールドの画像を検査・WebP 変換して（動画は検査して、MOV などは MP4 に
// 変換して）保存し、エディタに挿入する Markdown と HTML を返す。任意の alt・caption はメディアライブラリの
// 代替テキスト・キャプションとして保存する。上限は画像が Config.MaxUploadSize、動画が Config.MaxVideoUploadSize。
func (s *Server) handleMediaUpload(c echo.Context) error {
	fh, err := c.FormFile("file")
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, newLocalizedError("media_err_select_file"))
	}
	meta, invalid := readMediaMeta(c)
	if invalid != nil {
		return echo.NewHTTPError(http.StatusBadRequest, invalid)
	}
	isVideo := isVideoFilename(fh.Filename)
	switch {
	case isVideo && fh.Size > s.cfg.MaxVideoUploadSize:
		return s.mediaUploadError(video.ErrFileTooLarge)
	case !isVideo && fh.Size > s.cfg.MaxUploadSize:
		return s.mediaUploadError(image.ErrFileTooLarge)
	case needsVideoTranscode(fh.Filename) && !video.HasFFmpeg():
		// 変換に使う ffmpeg が無い。動画を読み込む前に、MP4 に変換してから選ぶよう案内する（画面の案内と同じ文）。
		return s.mediaUploadError(video.ErrFFmpegUnavailable)
	}
	f, err := fh.Open()
	if err != nil {
		return err
	}
	defer f.Close()

	id, stored, err := s.storeMedia(f, fh.Filename, currentUser(c).ID, meta)
	if err != nil {
		return s.mediaUploadError(err)
	}
	s.markMediaDirty(c, meta.AITags)

	alt := meta.Alt
	if alt == "" {
		alt = strings.TrimSpace(markdownAltReplacer.Replace(strings.TrimSuffix(fh.Filename, filepath.Ext(fh.Filename))))
	}
	if v := stored.Video; v != nil {
		u := uploadURL(v.Path)
		return c.JSON(http.StatusOK, mediaResponse{
			ID:          id,
			URL:         u,
			OriginalURL: u,
			LargeURL:    u,
			MediumURL:   u,
			SmallURL:    u,
			MimeType:    v.MimeType,
			Alt:         alt,
			Caption:     meta.Caption,
			Markdown:    mediaMarkdown(alt, fh.Filename, meta.Caption, u),
			HTML:        renderVideoFigure(u, alt),
			Transcoded:  v.Transcoded,
			Size:        v.Size,
			Warning:     s.mediaUploadPolicy().cloudflareWarning(string(language(c)), v.Size),
		})
	}
	img := stored.Image
	// 保存先ディレクトリに依らず、配信 URL（/uploads/<ファイル名>）を返す。
	public := &image.ProcessedImage{
		OriginalPath: uploadURL(img.OriginalPath),
		LargePath:    uploadURL(img.LargePath),
		MediumPath:   uploadURL(img.MediumPath),
		SmallPath:    uploadURL(img.SmallPath),
		Width:        img.Width,
		Height:       img.Height,
		MimeType:     img.MimeType,
	}
	return c.JSON(http.StatusOK, mediaResponse{
		ID:          id,
		URL:         public.LargePath,
		OriginalURL: public.OriginalPath,
		LargeURL:    public.LargePath,
		MediumURL:   public.MediumPath,
		SmallURL:    public.SmallPath,
		Width:       img.Width,
		Height:      img.Height,
		MimeType:    img.MimeType,
		Alt:         alt,
		Caption:     meta.Caption,
		Markdown:    mediaMarkdown(alt, fh.Filename, meta.Caption, public.LargePath),
		HTML:        image.RenderResponsiveImg(public, alt, ""),
	})
}

// renderVideoFigure は動画 src を、公開ページで Markdown の動画（internal/markdown/video.go）が描くのと同じ
// <figure class="video-figure"> にする。公開ページと同じく、代替テキスト alt を <figcaption> に入れる（空なら入れない）。
func renderVideoFigure(src, alt string) string {
	var b strings.Builder
	b.WriteString(`<figure class="video-figure"><video controls playsinline preload="metadata" src="`)
	b.WriteString(html.EscapeString(src))
	b.WriteString(`"></video>`)
	if alt = strings.TrimSpace(alt); alt != "" {
		b.WriteString("<figcaption>" + html.EscapeString(alt) + "</figcaption>")
	}
	b.WriteString("</figure>")
	return b.String()
}

// storedMedia は storeMedia が保存したメディア1件。画像なら Image、動画なら Video だけが入る。
type storedMedia struct {
	Image *image.ProcessedImage
	Video *video.ProcessedVideo
}

// storeMedia は r のメディアを保存し、メディアライブラリに登録する。拡張子が動画（isVideoFilename）なら storeVideo、
// それ以外は画像として検査・WebP 変換する。管理画面のアップロードと MCP の cms_upload_media（mcp_bridge.go）が
// 同じ検査・変換・登録を使う。上限は画像が Config.MaxUploadSize、動画が Config.MaxVideoUploadSize。
// 検査で断るときは image・video のエラー（uploadError で利用者向けの文にする）を返す。
func (s *Server) storeMedia(r io.Reader, filename, userID string, meta mediaMeta) (string, storedMedia, error) {
	if isVideoFilename(filename) {
		id, v, err := s.storeVideo(r, filename, userID, meta)
		return id, storedMedia{Video: v}, err
	}
	id, img, err := s.storeImage(r, filename, userID, meta)
	return id, storedMedia{Image: img}, err
}

// storeImage は r の画像を検査・WebP 変換してアップロード先に保存し、メディアライブラリに登録する。
func (s *Server) storeImage(r io.Reader, filename, userID string, meta mediaMeta) (string, *image.ProcessedImage, error) {
	img, err := image.Process(r, filename, image.ProcessOptions{
		MaxUploadSize: s.cfg.MaxUploadSize,
		OutputDir:     s.cfg.UploadDir,
	})
	if err != nil {
		return "", nil, err
	}
	id, err := newMediaID()
	if err != nil {
		removeProcessed(img)
		return "", nil, err
	}
	_, err = s.db.Exec(`INSERT INTO media (id, filename, path_original, path_large, path_medium, path_small,
			width, height, mime_type, uploaded_by, alt, caption, ai_tags, taken_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, filename, img.OriginalPath, img.LargePath, img.MediumPath, img.SmallPath,
		img.Width, img.Height, img.MimeType, userID, meta.Alt, meta.Caption, meta.AITags, image.TakenAtValue(img.TakenAt, time.Now()))
	if err != nil {
		removeProcessed(img)
		return "", nil, fmt.Errorf("server: save media: %w", err)
	}
	// タグの無い画像はどのフォトギャラリーにも出ないため、公開サーバーへの未反映としては記録しない（タグを付けたときに
	// 記録する。handlers_dam.go の markMediaDirty）。タグ付きで登録した画像は呼び出し側が記録する。
	return id, img, nil
}

// storeVideo は r の動画のコンテナを検査して（MOV・M4V・MKV・AVI は ffmpeg で MP4 に変換して）アップロード先に保存し、
// メディアライブラリに登録する。動画は1つのファイルだけなので、原寸と各サイズのパスにはどれも同じファイルを入れ、
// 寸法は 0 にする。撮影日時は読まず、登録した日時を使う。
func (s *Server) storeVideo(r io.Reader, filename, userID string, meta mediaMeta) (string, *video.ProcessedVideo, error) {
	v, err := video.Process(r, filename, video.ProcessOptions{
		MaxUploadSize: s.cfg.MaxVideoUploadSize,
		OutputDir:     s.cfg.UploadDir,
	})
	if err != nil {
		return "", nil, err
	}
	id, err := newMediaID()
	if err != nil {
		os.Remove(filepath.FromSlash(v.Path))
		return "", nil, err
	}
	_, err = s.db.Exec(`INSERT INTO media (id, filename, path_original, path_large, path_medium, path_small,
			width, height, mime_type, uploaded_by, alt, caption, ai_tags, taken_at)
		VALUES (?, ?, ?, ?, ?, ?, 0, 0, ?, ?, ?, ?, ?, ?)`,
		id, filename, v.Path, v.Path, v.Path, v.Path, v.MimeType, userID, meta.Alt, meta.Caption, meta.AITags,
		image.TakenAtValue(time.Time{}, time.Now()))
	if err != nil {
		os.Remove(filepath.FromSlash(v.Path))
		return "", nil, fmt.Errorf("server: save media: %w", err)
	}
	return id, v, nil
}

// mediaUploadError はメディアのアップロード（handleMediaUpload）で断った理由を利用者向けの HTTP エラーにする。
// 画像・動画のどちらでもない形式は両方の形式を案内し、動画の上限はこのサーバーの設定（Config.MaxVideoUploadSize）で示す。
// ほかは uploadError と同じ。
func (s *Server) mediaUploadError(err error) error {
	switch {
	case errors.Is(err, image.ErrUnsupportedType):
		return echo.NewHTTPError(http.StatusUnsupportedMediaType, newLocalizedError("media_err_media_types"))
	case errors.Is(err, video.ErrFileTooLarge):
		return echo.NewHTTPError(http.StatusRequestEntityTooLarge, newLocalizedError("media_err_video_too_large", s.cfg.MaxVideoUploadSize>>20))
	}
	return uploadError(err)
}

// uploadError は image.Process・video.Process のエラーを利用者向けの HTTP エラーに変換する。
func uploadError(err error) error {
	switch {
	case errors.Is(err, image.ErrFileTooLarge):
		return echo.NewHTTPError(http.StatusRequestEntityTooLarge, newLocalizedError("media_err_too_large"))
	case errors.Is(err, image.ErrUnsupportedType):
		return echo.NewHTTPError(http.StatusUnsupportedMediaType, newLocalizedError("media_err_image_types"))
	case errors.Is(err, image.ErrMIMEMismatch):
		return echo.NewHTTPError(http.StatusUnsupportedMediaType, newLocalizedError("media_err_mime_mismatch"))
	case errors.Is(err, image.ErrCorruptImage):
		return echo.NewHTTPError(http.StatusUnprocessableEntity, newLocalizedError("media_err_corrupt"))
	case errors.Is(err, image.ErrTooManyPixels):
		return echo.NewHTTPError(http.StatusUnprocessableEntity, newLocalizedError("media_err_too_many_pixels"))
	case errors.Is(err, video.ErrFileTooLarge):
		return echo.NewHTTPError(http.StatusRequestEntityTooLarge, newLocalizedError("media_err_video_too_large", video.DefaultMaxVideoSize>>20))
	case errors.Is(err, video.ErrUnsupportedType):
		return echo.NewHTTPError(http.StatusUnsupportedMediaType, newLocalizedError("media_err_media_types"))
	case errors.Is(err, video.ErrMIMEMismatch):
		return echo.NewHTTPError(http.StatusUnsupportedMediaType, newLocalizedError("media_err_mime_mismatch"))
	case errors.Is(err, video.ErrCorruptVideo):
		return echo.NewHTTPError(http.StatusUnprocessableEntity, newLocalizedError("media_err_video_corrupt"))
	case errors.Is(err, video.ErrFFmpegUnavailable):
		// MP4・WebM 以外の動画は変換が要るが、このパソコンに ffmpeg が無い。利用者が自分で MP4 に書き出す方法を案内する。
		return echo.NewHTTPError(http.StatusUnprocessableEntity, newLocalizedError("media_err_video_needs_mp4"))
	case errors.Is(err, video.ErrTranscodeFailed):
		return echo.NewHTTPError(http.StatusUnprocessableEntity, newLocalizedError("media_err_video_transcode_failed"))
	}
	return err
}

// uploadURL は保存パスを UploadURLPrefix 配下の URL に変換する。
func uploadURL(p string) string {
	return UploadURLPrefix + path.Base(p)
}

func removeProcessed(img *image.ProcessedImage) {
	for _, p := range []string{img.OriginalPath, img.LargePath, img.MediumPath, img.SmallPath} {
		os.Remove(filepath.FromSlash(p))
	}
}

func newMediaID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("server: generate media id: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// MediaUsedArticle は画像を使用している記事の情報。PublicURL は公開ページのパス（articlePublicPath。種類・言語に応じる）、
// 外部表示中なら空。リンクが無いときは権限のある人だけ保存済みの記事をプレビューできる。
type MediaUsedArticle struct {
	ID        string         `json:"id" db:"id"`
	Title     string         `json:"title" db:"title"`
	Slug      string         `json:"slug" db:"slug"`
	Status    article.Status `json:"status" db:"status"`
	Kind      article.Kind   `json:"kind" db:"kind"`
	Lang      string         `json:"lang" db:"lang"`
	PublicURL string         `json:"public_url" db:"-"`
	// Published は読者に見えている（公開中で、予約の日時を過ぎた）記事か。予約中の記事はプレビューで開く。
	Published   bool       `json:"published" db:"-"`
	PublishedAt *time.Time `json:"-" db:"published_at"`
	// AsFeatured はアイキャッチに、InBody は本文に、この画像のファイルを使っているか（両方のこともある）。
	AsFeatured bool   `json:"as_featured" db:"as_featured"`
	InBody     bool   `json:"in_body" db:"in_body"`
	AuthorID   string `json:"-" db:"author_id"`
	// CanOpen は要求した利用者が編集画面（と「公開デザインで確認」）を開ける記事か（requireArticleAccess と同じ規則）。
	// 開けない記事はタイトル・「編集」をリンクにしない（押して 403 にしない）。handleMediaArticlesAPI が埋める。
	CanOpen bool `json:"can_open" db:"-"`
}

// MediaUsageResponse は画像詳細・使用中記事一覧 API のレスポンス。
type MediaUsageResponse struct {
	MediaID  string             `json:"media_id"`
	Count    int                `json:"count"`
	Articles []MediaUsedArticle `json:"articles"`
}

// mediaUsageArticles は m のファイルを本文またはアイキャッチで参照している記事の一覧を返す。
// ゴミ箱（status = 'deleted'）の記事は除外する。執筆チーム内では非公開の記事を共有するため、誰の記事でも並べる。
func (s *Server) mediaUsageArticles(m mediaRecord) ([]MediaUsedArticle, error) {
	names := m.fileNames()
	if len(names) == 0 {
		return []MediaUsedArticle{}, nil
	}
	// 本文・アイキャッチのどちらで使っているかを、ファイル名ごとの条件の OR で求める（mediaUsageCount と同じ条件）。
	featured, body, condArgs := mediaUsageCond(names)
	args := slices.Concat(condArgs, condArgs, condArgs, condArgs)
	var articles []MediaUsedArticle
	err := s.db.Select(&articles, `SELECT id, title, slug, status, kind, author_id, COALESCE(NULLIF(lang, ''), 'ja') AS lang, published_at,
		`+featured+` AS as_featured, `+body+` AS in_body
		FROM articles WHERE (`+featured+` OR `+body+`) AND status != 'deleted' ORDER BY updated_at DESC`, args...)
	if err != nil {
		return nil, err
	}
	if articles == nil {
		articles = []MediaUsedArticle{}
	}
	// 読者に見えるか（予約中でないか）は、公開サイトと同じ時計（s.now）で決める。
	now := s.now()
	external := s.externalArticleSite()
	for i := range articles {
		a := &articles[i]
		if !external {
			a.PublicURL = articlePublicPath(a.Kind, a.Slug, a.Lang)
		}
		a.Published = a.Status == article.StatusPublished && (a.PublishedAt == nil || !a.PublishedAt.After(now))
	}
	return articles, nil
}

// handleMediaArticlesAPI は画像を使用している記事の一覧（ID, Title, Slug）を JSON で返す。
func (s *Server) handleMediaArticlesAPI(c echo.Context) error {
	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid media id")
	}
	m, err := s.getMedia(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return echo.NewHTTPError(http.StatusNotFound, "media not found")
		}
		return err
	}
	articles, err := s.mediaUsageArticles(m)
	if err != nil {
		return err
	}
	// 編集画面とプレビューは、記事ごとの権限に加えて authorOnly を通る必要がある。
	if user := currentUser(c); user.HasRole(auth.RoleEditor, auth.RoleWriter) {
		for i := range articles {
			a := &articles[i]
			a.CanOpen = requireArticleAccess(user, &article.Article{Status: a.Status, AuthorID: a.AuthorID}, true) == nil
		}
	}
	return c.JSON(http.StatusOK, MediaUsageResponse{
		MediaID:  id,
		Count:    len(articles),
		Articles: articles,
	})
}
