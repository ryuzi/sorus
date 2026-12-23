package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/database"
	"sorus/internal/i18n"
	"sorus/internal/image"
	"sorus/internal/markdown"
	"sorus/internal/theme"
	"sorus/internal/video"
)

// ローカル CMS の管理画面から公開サーバーの同期 API を呼ぶ「公開サーバー」の画面と API。
// 公開サーバーの URL・同期 API のパスとケーパビリティ・トークンは settings テーブルに保存し、トークンはブラウザに返さない。
// 参加は招待コード1つで行い（handlers_remote_invite.go）、URL とトークンを直接入力する欄は「詳細設定」に残す。
// ブラウザ（static/js/remote_sync.js）はローカルの /admin/remote/* を呼び、ローカル CMS が公開サーバーへ中継する。

const (
	// remoteSettingURL・remoteSettingSyncPath・remoteSettingToken は公開サーバーの URL、同期 API のパス、
	// トークンを保存する settings のキー。同期 API のパスが空なら DefaultSyncAPIPath を使う。
	remoteSettingURL      = "remote_server_url"
	remoteSettingSyncPath = "remote_sync_path"
	remoteSettingToken    = "remote_token"
	// remoteSettingClientID は、この PC の sorus を公開サーバーに見分けてもらう識別子（16バイトの乱数の16進数）を保存する
	// settings のキー。同じ人・同じ招待のトークンを複数の PC で使っても、編集中の印がどの PC のものかを見分ける。
	remoteSettingClientID = "remote_client_id"

	// remoteTimeout は公開サーバーへの1回の要求の制限時間。画像を含む提出に間に合う長さにする。
	remoteTimeout = 60 * time.Second
	// maxRemoteResponseBytes は公開サーバーの応答として読む上限。fetch_pending は本文を最大200件含む。
	maxRemoteResponseBytes = 64 << 20
	// maxRemoteImageBytes は1回の提出で送る画像の合計バイト数。Base64 で 4/3 倍になっても
	// 公開サーバーのリクエストボディの上限（bodyLimit = 20MB）に収まるようにする。
	maxRemoteImageBytes = 14 << 20
	// maxRemoteVideoBytes は動画を含む1回の要求で送るファイルの合計バイト数（動画1つの上限と同じ）。公開サーバーは同期 API の
	// 本文をこの 4/3 倍（Base64）に JSON の分を足した大きさまで受け取る（server.go の syncLimit）。
	maxRemoteVideoBytes = int(video.DefaultMaxVideoSize)
	// maxRemoteTokenLength は保存を受け付けるトークンの長さ。正規のトークンは数百バイトに収まる。
	maxRemoteTokenLength = 4096
	// remotePingAction は接続テストで送る、公開サーバーに無い action。公開サーバーはトークンを検証してから
	// action を判定するため、400（未対応の action）が返ればトークンが受け入れられたと分かる。
	remotePingAction = "ping"
)

var (
	// remoteImageRefPattern は記事の本文・アイキャッチから参照されているアップロード画像（/uploads/<ハッシュ>-<サイズ>.webp）。
	remoteImageRefPattern = regexp.MustCompile(`/uploads/([0-9a-f]{32})-(?:original|[0-9]{1,5})\.webp`)
	// remoteVideoRefPattern は記事の本文から参照されているアップロード動画（/uploads/<26文字の base32>.mp4・.webm。
	// syncVideoNamePattern の形）。
	remoteVideoRefPattern = regexp.MustCompile(`/uploads/([a-z2-7]{26}\.(?:mp4|webm))\b`)
	// remoteImageVariants は image.Process が1枚の画像から生成するファイルのサイズ名。
	remoteImageVariants = []string{"original", fmt.Sprint(image.WidthLarge), fmt.Sprint(image.WidthMedium), fmt.Sprint(image.WidthSmall)}

	// remoteHTTPClient は公開サーバーを呼ぶ HTTP クライアント。リダイレクトを追うと POST が GET に変わり、
	// 別のホストへトークンを送るおそれもあるため、追わずにエラーとして扱う。
	remoteHTTPClient = &http.Client{
		Timeout:       remoteTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
)

func init() {
	if !slices.Contains(pageNames, "settings_remote") {
		pageNames = append(pageNames, "settings_remote")
	}
}

// registerRemoteRoutes は「公開サーバー」の画面と API を、ログイン済み・CSRF 保護済みの /admin グループに登録する。
func (s *Server) registerRemoteRoutes(authed *echo.Group) {
	// 提出は記事を書く人（ライター・編集者）、校閲待ちの取得・取り込み・公開は編集者、基本設定の反映は管理者。
	// ローカルの権限マトリクス（server.go の routes）と同じ分担にする。接続先の URL とトークンはサイトで1つのため、
	// 設定の画面・保存・招待での参加・接続テストも管理者だけにする（管理者は編集者・ライターの役割も持つ）。
	authorOnly := auth.RequireRole(auth.RoleEditor, auth.RoleWriter)
	editorOnly := auth.RequireRole(auth.RoleEditor)
	adminOnly := auth.RequireRole(auth.RoleAdmin)

	authed.GET("/settings/remote", s.handleRemoteSettings, adminOnly)
	authed.POST("/settings/remote", s.handleRemoteSettingsSave, adminOnly)
	authed.POST("/settings/remote/join", s.handleRemoteJoin, adminOnly)
	authed.POST("/remote/test", s.handleRemoteTest, adminOnly)
	// 招待の発行・一覧・取り消しは、ローカルの管理者が admin のトークンで行う。
	authed.GET("/remote/tokens", s.handleRemoteTokens, adminOnly)
	authed.POST("/remote/invites", s.handleRemoteInvite, adminOnly)
	authed.POST("/remote/tokens/:jti/revoke", s.handleRemoteRevoke, adminOnly)
	authed.POST("/remote/articles/:id/submit", s.handleRemoteSubmit, authorOnly)
	authed.POST("/remote/articles/:id/release-checkout", s.handleRemoteReleaseCheckout, editorOnly)
	// 編集者がこの PC で公開中の記事を公開サーバーへ送り直す（公開サーバーで変わっていたときの違いの画面からも）。
	authed.POST("/remote/articles/:id/publish", s.handleRemotePublishArticle, editorOnly)
	authed.GET("/remote/pending", s.handleRemotePending, editorOnly)
	authed.GET("/remote/published", s.handleRemotePublished, authorOnly)
	// 校閲待ちの一覧・プレビューの画像。公開サーバーが閲覧制限を有効にしていても見られるよう、PC がトークンで取得して返す。
	authed.GET("/remote/uploads/:name", s.handleRemoteUpload, editorOnly)
	authed.POST("/remote/pending/:id/preview", s.handleRemotePreview, editorOnly)
	authed.POST("/remote/pending/:id/import", s.handleRemoteImport, editorOnly)
	authed.POST("/remote/published/:id/import", s.handleRemotePublishedImport, authorOnly)
	// 提出の食い違いで「サーバー版を取り込む」は書き手も使うため、提出と同じ立場（writer, editor）に許す。
	authed.POST("/remote/pending/:id/pull-latest", s.handleRemotePullLatest, authorOnly)
	authed.POST("/remote/pending/:id/proposal", s.handleRemoteResolveProposal, editorOnly, s.requireAIEnabled)
	authed.POST("/remote/pending/:id/publish", s.handleRemotePublish, editorOnly)
	authed.POST("/remote/pending/:id/schedule", s.handleRemoteSchedule, editorOnly)
	authed.POST("/remote/scheduled/:id/unschedule", s.handleRemoteUnschedule, editorOnly)
	authed.POST("/remote/settings/push", s.handleRemoteSettingsPush, adminOnly)
	// 公開中の記事・添付資料・フォトギャラリーの写真の一括同期（handlers_remote_bulk.go）。
	authed.GET("/remote/bulk-sync", s.handleRemoteBulkStatus, adminOnly)
	authed.POST("/remote/bulk-sync", s.handleRemoteBulkStart, adminOnly)
	// 公開サーバー自身の閲覧制限（Basic 認証）の確認・変更は、ローカルの管理者が admin のトークンで行う。
	authed.GET("/remote/site-access", s.handleRemoteSiteAccess, adminOnly)
	authed.POST("/remote/site-access", s.handleRemoteSiteAccessSave, adminOnly)
	// 公開サーバーのメンテナンス表示の確認・切り替えも、ローカルの管理者が admin のトークンで行う。
	authed.GET("/remote/maintenance", s.handleRemoteMaintenance, adminOnly)
	authed.POST("/remote/maintenance", s.handleRemoteMaintenanceSave, adminOnly)
	authed.POST("/remote/maintenance/page", s.handleRemoteMaintenancePage, adminOnly)
	authed.POST("/remote/maintenance/apply", s.handleRemoteMaintenanceApply, adminOnly)
	authed.GET("/remote/maintenance/page/download", s.handleRemoteMaintenancePageDownload, adminOnly)
}

// remoteConfig は保存済みの公開サーバーの接続の設定。
type remoteConfig struct {
	// URL は公開サーバーの URL（例: https://example.com）。画像の取得や公開ページの URL の起点にもする。
	URL string
	// SyncPath は公開サーバーの同期 API のパス（例: /api/sync-<秘匿パス>）。空なら DefaultSyncAPIPath。
	SyncPath string
	Token    string
}

// remoteClientID は、この PC の sorus の識別子（SyncRequest.ClientID）を返す。まだ無ければ 16バイトの乱数で作って
// settings に保存する（同時に呼ばれても、先に保存された値を全員が使う）。読み書きに失敗したら空を返し、
// 公開サーバーは従来どおり名前（sub）だけで見分ける。
func (s *Server) remoteClientID(ctx context.Context) string {
	var id string
	if err := s.db.GetContext(ctx, &id, `SELECT value FROM settings WHERE key = ?`, remoteSettingClientID); err == nil && id != "" {
		return id
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP WHERE settings.value = ''`,
		remoteSettingClientID, hex.EncodeToString(b[:])); err != nil {
		return ""
	}
	if err := s.db.GetContext(ctx, &id, `SELECT value FROM settings WHERE key = ?`, remoteSettingClientID); err != nil {
		return ""
	}
	return id
}

func (s *Server) loadRemoteConfig() remoteConfig {
	return remoteConfig{
		URL:      s.getSetting(remoteSettingURL, ""),
		SyncPath: s.getSetting(remoteSettingSyncPath, ""),
		Token:    s.getSetting(remoteSettingToken, ""),
	}
}

// endpoint は同期 API の完全な URL を返す。
func (c remoteConfig) endpoint() string {
	if c.SyncPath == "" {
		return c.URL + DefaultSyncAPIPath
	}
	return c.URL + c.SyncPath
}

// formURL は設定画面の URL 欄に表示する値。同期 API のパスを含めた完全な URL を表示し、そのまま保存し直せるようにする。
// 同期 API のパスが既定で、URL にもパスが無ければ、入力されたとおり公開サーバーの URL だけを表示する。
func (c remoteConfig) formURL() string {
	if c.URL == "" {
		return ""
	}
	if u, err := url.Parse(c.URL); c.SyncPath == "" && err == nil && u.Path == "" {
		return c.URL
	}
	return c.endpoint()
}

// remoteTokenInfo はトークンに書かれている内容。ローカル CMS は公開サーバーの公開鍵を持たないため署名は検証せず、
// 画面の表示と、送る前の権限の確認にだけ使う（最終的な検証は公開サーバーが行う）。
type remoteTokenInfo struct {
	// ID はトークン ID（jti）。
	ID        string
	Subject   string
	Role      auth.Role
	IssuedAt  time.Time
	ExpiresAt time.Time
	Expired   bool
}

// remotePermissions はトークンのロールで実行できる同期 API の操作。
type remotePermissions struct {
	SubmitDraft    bool `json:"submit_draft"`
	FetchPending   bool `json:"fetch_pending"`
	PublishArticle bool `json:"publish_article"`
	SyncSettings   bool `json:"sync_settings"`
}

func permissionsFor(role auth.Role) remotePermissions {
	return remotePermissions{
		SubmitDraft:    auth.CanSubmitDraft(role),
		FetchPending:   auth.CanFetchPending(role),
		PublishArticle: auth.CanPublish(role),
		SyncSettings:   auth.CanSyncSettings(role),
	}
}

var errRemoteTokenFormat = newLocalizedError("remote_token_format")

// localizedError は利用者に見せる入力の誤り。文言はコードに書かず、辞書（internal/i18n）の key から画面の表示言語で引く
// （errorText）。Error は既定の言語（日本語）の文言を返す（ログやコマンドの出力など、表示言語の無い呼び出し側のため）。
// args に error を渡すと、それも同じ言語の文言（errorText）にして埋め込む。
type localizedError struct {
	key  string
	args []any
}

func newLocalizedError(key string, args ...any) *localizedError {
	return &localizedError{key: key, args: args}
}

func (e *localizedError) Error() string { return e.text(string(i18n.JA)) }

// text は lang の文言を返す。
func (e *localizedError) text(lang string) string {
	args := make([]any, len(e.args))
	for i, a := range e.args {
		if err, ok := a.(error); ok {
			a = errorText(lang, err)
		}
		args[i] = a
	}
	return i18n.Translate(lang, e.key, args...)
}

// errorText は err を、利用者に見せる lang の文言にする。辞書の文言を持つ誤り（localizedError）はその言語で、
// ほかの誤りは err.Error() のまま返す。
func errorText(lang string, err error) string {
	var le *localizedError
	if errors.As(err, &le) {
		return le.text(lang)
	}
	return err.Error()
}

// normalizeRemoteToken は貼り付けたトークンから改行・空白を取り除く。
func normalizeRemoteToken(raw string) string { return strings.Join(strings.Fields(raw), "") }

// parseRemoteToken はトークンの payload を読む。署名は検証しない（remoteTokenInfo を参照）。
func parseRemoteToken(token string, now time.Time) (*remoteTokenInfo, error) {
	if token == "" || len(token) > maxRemoteTokenLength {
		return nil, errRemoteTokenFormat
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return nil, errRemoteTokenFormat
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errRemoteTokenFormat
	}
	var claims auth.Claims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, errRemoteTokenFormat
	}
	switch claims.Role {
	case auth.RoleWriter, auth.RoleEditor, auth.RoleAdmin:
	default:
		return nil, errRemoteTokenFormat
	}
	if strings.TrimSpace(claims.Subject) == "" || claims.ExpiresAt <= 0 || !auth.ValidTokenID(claims.ID) {
		return nil, errRemoteTokenFormat
	}
	info := &remoteTokenInfo{
		ID:        claims.ID,
		Subject:   claims.Subject,
		Role:      claims.Role,
		ExpiresAt: time.Unix(claims.ExpiresAt, 0),
		Expired:   now.Unix() >= claims.ExpiresAt,
	}
	if claims.IssuedAt > 0 {
		info.IssuedAt = time.Unix(claims.IssuedAt, 0)
	}
	return info, nil
}

// normalizeRemoteURL は公開サーバーの URL を検査し、公開サーバーの URL（スキームとホスト）と同期 API のパスに分ける。
// URL にパスがあれば（例: sorus token create が案内する https://example.com/api/sync-<秘匿パス>）、そのパスを
// 同期 API のパスにする。パスが無ければ syncPath は空（DefaultSyncAPIPath を使う）。
// トークンを平文で流さないよう、http:// はこの PC 内（localhost）のサーバーにだけ許す。
func normalizeRemoteURL(raw string) (base, syncPath string, err error) {
	errFormat := newLocalizedError("remote_url_format")
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.Opaque != "" {
		return "", "", errFormat
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", "", newLocalizedError("remote_url_extra_parts")
	}
	switch u.Scheme = strings.ToLower(u.Scheme); u.Scheme {
	case "https":
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return "", "", newLocalizedError("remote_url_http_local_only")
		}
	default:
		return "", "", errFormat
	}
	if p := strings.TrimRight(u.Path, "/"); p != "" {
		if syncPath, err = NormalizeSyncAPIPath(p); err != nil {
			return "", "", newLocalizedError("remote_url_bad_path")
		}
	}
	u.Path, u.RawPath = "", ""
	return u.String(), syncPath, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// remoteError は公開サーバーとの通信の失敗。Status は公開サーバーの HTTP ステータス（接続できなければ 0）。
// Code は失敗の種類を表す安定した結果コード。公開サーバーが応答の code で種類を示したときはその値
// （SyncConflictCode・SyncCheckedOutCode など）、それ以外は PC がステータスから決めた値
// （syncResultCode）。Message は公開サーバーの応答に書かれた理由か、接続の失敗の説明で、
// ログにだけ使い、利用者には見せない。利用者に見せる文言は、この PC の表示言語の辞書から
// Code（remote_error_*）で引く（remoteErrorText・remoteFailure）。
type remoteError struct {
	Status  int
	Message string
	Code    string
	// ServerMessage は Message が公開サーバーの応答に書かれた理由か（ステータスから作った説明でないか）。
	ServerMessage bool
	cause         error
	// header は公開サーバーのエラー応答のヘッダー（429 の Retry-After を読む）。
	header http.Header
	// body は公開サーバーのエラー応答の本文（409 の食い違いの内容を読む。remoteSyncFailure）。
	body []byte
}

// 公開サーバーとの通信の失敗の種類（remoteError.Code）。HTTP 応答が無い接続の失敗は
// 応答の code が無いため、PC がここから付ける。HTTP 応答がある失敗は、公開サーバーが
// 付けた code があればそれを使い、無ければ syncResultCode がステータスから決める。
const (
	// remoteCodeBadURL は公開サーバーの URL が正しくない。
	remoteCodeBadURL = "bad_url"
	// remoteCodeUnreachable は公開サーバーに接続できなかった。
	remoteCodeUnreachable = "unreachable"
	// remoteCodeBadResponse は公開サーバーの応答を受信できなかった。
	remoteCodeBadResponse = "bad_response"
	// remoteCodeTooLargeResp は公開サーバーの応答が大きすぎる。
	remoteCodeTooLargeResp = "too_large_resp"
	// remoteCodeRedirect は公開サーバーの URL が別の URL に転送された。
	remoteCodeRedirect = "redirect"
	// remoteCodeInvalidRequest は要求が正しくない（400）。
	remoteCodeInvalidRequest = "invalid_request"
	// remoteCodeUnauthorized はトークンが認められなかった（401）。
	remoteCodeUnauthorized = "unauthorized"
	// remoteCodeForbidden はトークンに権限が無い（403）。
	remoteCodeForbidden = "forbidden"
	// remoteCodeNotFound は同期 API が見つからない（404・405）。
	remoteCodeNotFound = "not_found"
	// remoteCodeConflictState は公開サーバーで競合が起きた（code の無い 409）。
	remoteCodeConflictState = "conflict_state"
	// remoteCodeTooLarge は送るデータが大きすぎる（413）。
	remoteCodeTooLarge = "too_large"
	// remoteCodeRateLimited は公開サーバーが混み合っている（429）。
	remoteCodeRateLimited = "rate_limited"
	// remoteCodeServerError は公開サーバーでエラーが発生した（そのほかの 500 番台など）。
	remoteCodeServerError = "server_error"
)

// syncResultCode は公開サーバーの HTTP 応答の失敗を、安定した結果コードにする。
// 公開サーバーが応答の code で種類を示したときはそれを使い、無ければステータスから決める。
func syncResultCode(status int, code string) string {
	if code = strings.TrimSpace(code); code != "" {
		return code
	}
	switch {
	case status >= 300 && status < 400:
		return remoteCodeRedirect
	case status == http.StatusBadRequest || status == http.StatusUnprocessableEntity:
		return remoteCodeInvalidRequest
	case status == http.StatusUnauthorized:
		return remoteCodeUnauthorized
	case status == http.StatusForbidden:
		return remoteCodeForbidden
	case status == http.StatusNotFound || status == http.StatusMethodNotAllowed:
		return remoteCodeNotFound
	case status == http.StatusConflict:
		return remoteCodeConflictState
	case status == http.StatusRequestEntityTooLarge:
		return remoteCodeTooLarge
	case status == http.StatusTooManyRequests:
		return remoteCodeRateLimited
	}
	return remoteCodeServerError
}

// remoteErrorText は公開サーバーとの通信の失敗を、lang の言葉で文にする。
// 公開サーバーの応答の文言（サーバーの表示言語）は使わない。
func remoteErrorText(lang string, status int, code string) string {
	if code == "" {
		code = syncResultCode(status, "")
	}
	if code == remoteCodeServerError {
		return i18n.Translate(lang, "remote_error_server", status)
	}
	if key := "remote_error_" + code; i18n.Has(key) {
		return i18n.Translate(lang, key)
	}
	return i18n.Translate(lang, "remote_error_server", status)
}

func (e *remoteError) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("remote sync: %s: %v", e.Message, e.cause)
	}
	return fmt.Sprintf("remote sync: status %d: %s", e.Status, e.Message)
}

func (e *remoteError) Unwrap() error { return e.cause }

// callRemote は req を公開サーバーの同期 API に送り、200 の応答を out に読み込む（out が nil なら読み捨てる）。
// 200 以外は remoteError を返す。
func callRemote(ctx context.Context, cfg remoteConfig, req any, out any) error {
	return callRemoteWith(ctx, remoteHTTPClient, cfg, req, out)
}

// 公開サーバーの受付上限（429 Too Many Requests）に当たったときの送り直し。公開サーバーは接続元の IP アドレスごとに1分あたりの
// 要求の数を数え（syncRequestLimit）、超えると期間が明けるまでの秒数を Retry-After で返す。429 は要求を処理する前に返す
// （前段のプロキシの上限も同じ）ため、待ってから同じ要求を送り直してよい。
//
// 画面の操作から送る要求は、サーバーの WriteTimeout（60秒）の中で応答を返せるよう、短い待ちだけ送り直す（既定）。
// 数百件の記事を送る一括同期と、応答の期限を延ばした記事の公開は withRemotePatience で、期間が明けるまで待って送り直す。
const (
	// remoteRateLimitBackoff は Retry-After が無い・読めないときの最初の待ち時間（送り直すたびに倍にする）。
	remoteRateLimitBackoff = 2 * time.Second
)

// remoteRetryPolicy は 429 のあとに送り直す回数の上限（Retries）と、1回に待つ時間の上限（MaxWait。Retry-After がこれより
// 長い＝認証の失敗が多すぎて締め出された などのときは待たずに失敗とする）。Notify は待つたびに待ち時間を、待ち終えたら 0 を受け取る。
type remoteRetryPolicy struct {
	Retries int
	MaxWait time.Duration
	Notify  func(time.Duration)
}

var (
	// remoteRetryDefault は画面の操作から送る要求の送り直し（短い待ちだけ）。
	remoteRetryDefault = remoteRetryPolicy{Retries: 2, MaxWait: 20 * time.Second}
	// remoteRetryPatient は一括同期・記事の公開の送り直し（公開サーバーの1分の期間が明けるまで待つ）。
	remoteRetryPatient = remoteRetryPolicy{Retries: 6, MaxWait: 2 * time.Minute}
)

// remoteRetrySleep は d だけ待つ。ctx が先に終われば ctx.Err() を返す（テストでは待たずに記録するものに差し替える）。
var remoteRetrySleep = func(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// remoteRetryKey は ctx に入れる送り直しの方針（remoteRetryPolicy）のキー。
type remoteRetryKey struct{}

// withRemotePatience は、公開サーバーの受付上限に当たったら期間が明けるまで待って送り直す ctx を返す。notify（nil 可）は
// 待つたびに待ち時間を、待ち終えたら 0 を受け取る（一括同期は進み具合の画面に「待っています」と出す）。
func withRemotePatience(ctx context.Context, notify func(time.Duration)) context.Context {
	p := remoteRetryPatient
	p.Notify = notify
	return context.WithValue(ctx, remoteRetryKey{}, p)
}

// remoteRetryPolicyFor は ctx の送り直しの方針を返す（無ければ remoteRetryDefault）。
func remoteRetryPolicyFor(ctx context.Context) remoteRetryPolicy {
	if p, ok := ctx.Value(remoteRetryKey{}).(remoteRetryPolicy); ok {
		return p
	}
	return remoteRetryDefault
}

// remoteRetryAfter は 429 の応答の Retry-After（秒数か HTTP の日時）から待つ時間を決める。無い・読めないときは
// attempt（0 から数えた送り直しの回数）に応じて倍々に延ばす。
func remoteRetryAfter(h http.Header, attempt int, now time.Time) time.Duration {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
			return time.Duration(secs) * time.Second
		}
		if t, err := http.ParseTime(v); err == nil {
			if d := t.Sub(now); d > 0 {
				return d
			}
			return 0
		}
	}
	return remoteRateLimitBackoff << attempt
}

// callRemoteWith は callRemote と同じ要求を client で送る（制限時間の違う要求に使う）。公開サーバーが受付上限（429）を
// 返したときは、Retry-After の時間（無ければ倍々に延ばした時間）だけ待って、ctx の方針（remoteRetryPolicyFor）の回数まで送り直す。
func callRemoteWith(ctx context.Context, client *http.Client, cfg remoteConfig, req any, out any) error {
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("server: remote sync: marshal: %w", err)
	}
	policy := remoteRetryPolicyFor(ctx)
	for attempt := 0; ; attempt++ {
		err := sendRemoteOnce(ctx, client, cfg, body, out)
		var re *remoteError
		if !errors.As(err, &re) || re.Status != http.StatusTooManyRequests || attempt >= policy.Retries {
			return err
		}
		wait := remoteRetryAfter(re.header, attempt, time.Now())
		if wait > policy.MaxWait {
			return err
		}
		if policy.Notify != nil {
			policy.Notify(wait)
		}
		serr := remoteRetrySleep(ctx, wait)
		if policy.Notify != nil {
			policy.Notify(0)
		}
		if serr != nil {
			return err
		}
	}
}

// setSyncAppVersion は同期 API の要求のヘッダー h に、この PC の SORUS の版を付ける。公開サーバーは版が違えば何もせずに
// 断る（checkSyncVersion）。
func setSyncAppVersion(h http.Header) {
	h.Set(SyncAppVersionHeader, runningVersion())
}

// sendRemoteOnce は JSON の本文 body を公開サーバーの同期 API に1回送り、200 の応答を out に読み込む。
func sendRemoteOnce(ctx context.Context, client *http.Client, cfg remoteConfig, body []byte, out any) error {
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.endpoint(), bytes.NewReader(body))
	if err != nil {
		return &remoteError{Code: remoteCodeBadURL, Message: "公開サーバーの URL が正しくありません", cause: err}
	}
	hreq.Header.Set(echo.HeaderAuthorization, "Bearer "+cfg.Token)
	hreq.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	hreq.Header.Set(echo.HeaderAccept, echo.MIMEApplicationJSON)
	hreq.Header.Set("User-Agent", "sorus-remote-sync")
	setSyncAppVersion(hreq.Header)
	res, err := client.Do(hreq)
	if err != nil {
		return &remoteError{Code: remoteCodeUnreachable, Message: "公開サーバーに接続できませんでした。URL とインターネット接続を確認してください", cause: err}
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxRemoteResponseBytes+1))
	if err != nil {
		return &remoteError{Status: res.StatusCode, Code: remoteCodeBadResponse, Message: "公開サーバーの応答を受信できませんでした", cause: err}
	}
	if len(data) > maxRemoteResponseBytes {
		return &remoteError{Status: res.StatusCode, Code: remoteCodeTooLargeResp, Message: "公開サーバーの応答が大きすぎます"}
	}
	if res.StatusCode != http.StatusOK {
		msg := remoteServerMessage(data, res.StatusCode)
		if msg == "" {
			msg = http.StatusText(res.StatusCode)
		}
		code := syncResultCode(res.StatusCode, remoteErrorCode(data))
		if res.StatusCode == http.StatusUnauthorized && isBasicChallenge(res.Header) {
			// 公開サーバーの閲覧制限（Basic 認証）は同期 API（そのパスへの POST）にかからない。Basic 認証を求められたのは、
			// 同期 API に届いていない（URL に同期 API のパスが無い・違う）ため。トークンの誤りとは案内しない。
			code = remoteCodeNotFound
		}
		return &remoteError{Status: res.StatusCode, Message: msg, Code: code,
			ServerMessage: res.StatusCode >= 400 && remoteServerMessage(data, res.StatusCode) != "", header: res.Header, body: data}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &remoteError{Status: res.StatusCode, Code: remoteCodeUnreadable, Message: "公開サーバーの応答を読み取れませんでした。URL が SORUS の公開サーバーか確認してください", cause: err}
	}
	return nil
}

// remoteServerMessage は公開サーバーのエラー応答に書かれた理由を返す。無い・Echo 既定の英語の文言だけなら空。
func remoteServerMessage(body []byte, status int) string {
	var e struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &e)
	if msg := strings.TrimSpace(e.Message); msg != "" && msg != http.StatusText(status) {
		return msg
	}
	return ""
}

// remoteErrorCode は公開サーバーのエラー応答（{"code": ...}）からエラーの種類を取り出す。無ければ空。
func remoteErrorCode(body []byte) string {
	var e struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(body, &e)
	return strings.TrimSpace(e.Code)
}

// remoteFailure は err をブラウザへの JSON 応答にする。公開サーバーとの通信の失敗は 502 で返す
// （管理画面自体のセッション切れなどと区別できるよう、公開サーバーの 401・403 をそのまま返さない）。
// 文言はこの PC の表示言語の辞書から結果コード（Code）で引き、公開サーバーの応答の文言
// （サーバーの表示言語）は見せない。
func remoteFailure(c echo.Context, err error) error {
	var re *remoteError
	if !errors.As(err, &re) {
		return err
	}
	if re.cause != nil {
		c.Logger().Warnf("%v", re)
	} else {
		c.Logger().Warnf("remote sync: status %d code %s: %s", re.Status, re.Code, re.Message)
	}
	return remoteGatewayFailure(c, re)
}

func remoteGatewayFailure(c echo.Context, re *remoteError) error {
	lang := string(language(c))
	code := syncResultCode(re.Status, re.Code)
	return c.JSON(http.StatusBadGateway, map[string]any{
		"code": code, "message": remoteErrorText(lang, re.Status, code), "remote_status": re.Status})
}

// remoteStatusFailure は公開サーバーの応答の失敗 re を、そのままのステータスでブラウザへの
// JSON 応答にする（404・409 など、操作ごとの意味を保つ必要があるとき）。文言はこの PC の
// 表示言語の辞書から結果コードで引く。
func remoteStatusFailure(c echo.Context, re *remoteError) error {
	lang := string(language(c))
	code := syncResultCode(re.Status, re.Code)
	return c.JSON(re.Status, map[string]any{
		"code": code, "message": remoteErrorText(lang, re.Status, code), "remote_status": re.Status})
}

// requireRemote は保存済みの設定を返す。未設定・トークンの期限切れ、またはトークンのロールで allowed が
// 許されなければ、公開サーバーに送る前にエラーを返す。文言は lang の言葉にする。
// actionKey は断るときの操作の名前の辞書キー（remote_action_*）。
func (s *Server) requireRemote(lang string, allowed func(auth.Role) bool, actionKey string) (remoteConfig, error) {
	cfg := s.loadRemoteConfig()
	if cfg.URL == "" || cfg.Token == "" {
		return cfg, echo.NewHTTPError(http.StatusConflict, i18n.Translate(lang, "remote_unconfigured"))
	}
	info, err := parseRemoteToken(cfg.Token, s.now())
	if err != nil {
		return cfg, echo.NewHTTPError(http.StatusConflict, i18n.Translate(lang, "remote_token_unreadable"))
	}
	if info.Expired {
		return cfg, echo.NewHTTPError(http.StatusConflict, i18n.Translate(lang, "remote_token_expired"))
	}
	if !allowed(info.Role) {
		return cfg, echo.NewHTTPError(http.StatusForbidden, i18n.Translate(lang, "remote_token_role", info.Role, i18n.Translate(lang, actionKey)))
	}
	return cfg, nil
}

// remoteSyncView はエディタ・ダッシュボードに公開サーバーの部品を出すか。
// CanSubmit は外部ライター向け提出ボタン（partials の remote_sync_submit_button）、
// CanReview は校閲待ち記事の一覧（remote_pending_panel）、CanPublish は直接公開を許可するかを表す。
type remoteSyncView struct {
	CanSubmit  bool
	CanReview  bool
	CanPublish bool
}

// remoteSyncViewFor は保存済みの設定と、ローカルのユーザー user のロールから remoteSyncView を決める。
// 未設定・トークンが読めない・期限切れなら何も表示しない。
func (s *Server) remoteSyncViewFor(user *auth.User) remoteSyncView {
	cfg := s.loadRemoteConfig()
	if user == nil || cfg.URL == "" || cfg.Token == "" {
		return remoteSyncView{}
	}
	info, err := parseRemoteToken(cfg.Token, s.now())
	if err != nil || info.Expired {
		return remoteSyncView{}
	}
	// 編集者・管理者は、編集者以上のトークンなら直接公開を優先し、提出ボタンは出さない。
	canPublish := user.HasRole(auth.RoleEditor) && auth.CanPublish(info.Role)
	return remoteSyncView{
		CanSubmit:  !canPublish && user.HasRole(auth.RoleWriter) && auth.CanSubmitDraft(info.Role),
		CanReview:  user.HasRole(auth.RoleEditor) && auth.CanFetchPending(info.Role),
		CanPublish: canPublish,
	}
}

// remotePublishDeadline は記事を公開サーバーへ公開する操作の、ブラウザへの応答の書き込みの期限。フォトギャラリーの画像・
// 画像の多い記事の分割送信・添付資料（1件ずつ）を待つため、サーバーの WriteTimeout（60秒）より延ばす。
const remotePublishDeadline = 15 * time.Minute

// remotePublishOutcome は記事を公開サーバーへ公開した結果。記事の公開が成功したあとの、添付資料の
// 送信の結果を持つ（送れなくても記事の公開は取り消さない）。PC と公開サーバーは同じ版で動かすため、
// 古い版向けの部分成功の区分は持たない。送れなかったときは AttachmentsErr に理由を入れる。
type remotePublishOutcome struct {
	// Images は送った画像ファイルの数、Requests は記事の公開に使った要求の数（画像が多い記事は分けて送る）。
	Images   int
	Requests int
	// Attachments は添付資料の送信の結果。AttachmentsErr は添付資料を送れなかった理由。
	Attachments    remoteAttachmentResult
	AttachmentsErr error
}

// remoteSendOptions は sendRemoteArticle の選択。
type remoteSendOptions struct {
	// SkipGallery は本文のフォトギャラリーの画像を送らないか（一括同期は、先にまとめて送る）。
	SkipGallery bool
	// Base は公開サーバーへ送る base_updated_at。nil ならこの PC の記事が覚えている公開サーバーの更新日時（RemoteUpdatedAt）を
	// 送る。食い違いの画面で「この PC の内容で上書き」を選んだときだけ、公開サーバーの今の更新日時を渡す。
	Base            *time.Time
	BaseFingerprint string
	// Force はほかの人の編集中の印を引き継ぐか（食い違いの画面・引き継ぎの確認で選んだとき）。
	Force bool
}

// sendRemoteArticle は記事 a を公開サーバーへ直接公開する（publish_article）。本文のフォトギャラリー（:::gallery）の
// 画像の記録とファイルを先に送り、記事の画像が1回の要求に収まらなければ、同じ記事を画像を分けて何回か送る（同じ内容の
// 公開の繰り返しになるだけで、記事の状態は変わらない）。記事を公開できたら、その記事の添付資料（PDF など）を送る。
// どの要求にも base_updated_at（opts.Base か、この PC が最後に送った・取り込んだときの公開サーバーの更新日時）を付け、
// 公開サーバーでその後に記事が変わっていれば、上書きせずに食い違い（409・SyncConflictCode）として返る。分けて送る2回目からは、
// 1回目の応答の更新日時を付ける。
// 記事の公開に失敗したらエラーを返し、添付資料・ギャラリーの画像の失敗は結果（remotePublishOutcome）に入れる。
func (s *Server) sendRemoteArticle(ctx context.Context, cfg remoteConfig, a *article.Article, opts remoteSendOptions, warnf func(string, ...any)) (remotePublishOutcome, error) {
	var out remotePublishOutcome
	if err := s.settleRemoteRestore(ctx, cfg, a); err != nil {
		return out, err
	}
	syncArticle, category, err := s.remoteArticlePayload(ctx, a)
	if err != nil {
		return out, err
	}
	batches, err := s.collectRemoteImageBatches(a)
	if err != nil {
		return out, err
	}
	// 本文のフォトギャラリー（:::gallery）は公開サーバーの media をタグで引くため、公開する前にそのタグの画像の記録と
	// ファイルを送る（handlers_remote_media.go）。PC と公開サーバーは同じ版で動かすため、送れなかったときは
	// 記事の公開ごと失敗とする。
	if tags := galleryTagsIn(a.ContentMarkdown); len(tags) > 0 && !opts.SkipGallery {
		if _, err := s.pushRemoteMedia(ctx, cfg, tags, maxRemoteMediaItems); err != nil {
			return out, err
		}
	}
	if len(batches) == 0 {
		batches = [][]SyncImage{nil}
	}
	// remoteAttachments は公開サーバーにあるこの記事の添付資料の数（最後の publish_article の応答）。
	var remoteAttachments *int
	var res SyncSubmitResponse
	base := opts.Base
	fingerprint := opts.BaseFingerprint
	if base == nil {
		fingerprint = a.RemoteFingerprint
	}
	if base == nil && a.RemoteFingerprint != "" && a.RemoteUpdatedAt != nil && !a.RemoteUpdatedAt.IsZero() {
		t := a.RemoteUpdatedAt.UTC()
		base = &t
	}
	for _, images := range batches {
		req := SyncRequest{Action: SyncActionPublishArticle, ArticleID: a.ID, Article: &syncArticle, Category: category, Images: images,
			BaseUpdatedAt: base, BaseFingerprint: fingerprint, Force: opts.Force, ClientID: s.remoteClientID(ctx)}
		if err := callRemoteWith(ctx, remoteClientFor(images), cfg, req, &res); err != nil {
			return out, err
		}
		next := res.Article.UpdatedAt.UTC()
		base = &next
		fingerprint = res.Fingerprint
		out.Requests++
		out.Images += len(images)
		remoteAttachments = res.Attachments
		if err := s.settleSentCategory(ctx, cfg, a, &syncArticle, res.Category); err != nil {
			return out, err
		}
		if err := s.acceptSend(ctx, a, syncArticle, res); err != nil {
			return out, err
		}
		syncArticle.Slug = a.Slug
	}
	att, err := s.pushRemoteAttachments(ctx, cfg, a, remoteAttachments)
	out.Attachments = att
	if err != nil {
		warnf("remote publish article %s: attachments: %v", a.ID, err)
		out.AttachmentsErr = err
	}
	return out, nil
}

// publishRemoteArticle はローカルで保存・公開した記事を、編集者以上の招待権限で公開サーバーにも公開する
// （添付資料・フォトギャラリーの画像も送る。sendRemoteArticle）。
func (s *Server) publishRemoteArticle(c echo.Context, a *article.Article) (remotePublishOutcome, error) {
	cfg, err := s.requireRemote(string(language(c)), auth.CanPublish, "remote_action_publish")
	if err != nil {
		return remotePublishOutcome{}, err
	}
	if err := http.NewResponseController(c.Response()).SetWriteDeadline(time.Now().Add(remotePublishDeadline)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		c.Logger().Warnf("remote publish: extend write deadline: %v", err)
	}
	// 応答の期限を延ばしたため、公開サーバーの受付上限に当たっても期間が明けるまで待って送り直す。
	return s.sendTrackedRemoteArticle(withRemotePatience(c.Request().Context(), nil), cfg, a, remoteSendOptions{}, c.Logger().Warnf)
}

// remotePublishFlash は記事を公開サーバーへ公開し、結果を知らせる通知のキーを返す（remote_published・
// remote_publish_failed、添付資料だけを送れなかったときは remote_published_attachments_failed）。この PC が最後に送った
// 後に公開サーバーで記事が変わっていたら、上書きせずに remote_publish_conflict（編集画面の「公開サーバーへ送り直す」から
// 違いを確かめて選ぶ）を返す。
func (s *Server) remotePublishFlash(c echo.Context, a *article.Article) string {
	out, err := s.publishRemoteArticle(c, a)
	switch {
	case isRemoteConflict(err):
		return flashRemotePublishConflict
	case err != nil:
		c.Logger().Warnf("remote publish article %s: %v", a.ID, err)
		return "remote_publish_failed"
	case out.AttachmentsErr != nil:
		return "remote_published_attachments_failed"
	}
	return "remote_published"
}

// collectRemoteImageBatches は記事が参照する画像（サイズ違いを含む）を、1回の要求に収まる組（maxSyncImages ファイル・
// 合計 maxRemoteImageBytes まで）に分けて返す。1つの画像のファイル（4サイズ）は同じ組に入れる。1つの画像だけで上限を
// 超えるときは 413 を返す。記事が参照する動画は、画像の組の後に1つずつ別の組にする（1つの動画は maxRemoteVideoBytes まで）。
// ローカルに無い画像・動画は送らない（collectRemoteImages と同じ）。
func (s *Server) collectRemoteImageBatches(a *article.Article) ([][]SyncImage, error) {
	var batches [][]SyncImage
	var cur []SyncImage
	size := 0
	for _, hash := range referencedImageHashes(a.ContentMarkdown + "\n" + a.FeaturedImage) {
		var group []SyncImage
		groupSize := 0
		for _, variant := range remoteImageVariants {
			name := hash + "-" + variant + ".webp"
			data, err := os.ReadFile(filepath.Join(s.cfg.UploadDir, name))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("server: remote publish: read image: %w", err)
			}
			group = append(group, SyncImage{Name: name, Data: data})
			groupSize += len(data)
		}
		if len(group) == 0 {
			continue
		}
		if groupSize > maxRemoteImageBytes {
			return nil, echo.NewHTTPError(http.StatusRequestEntityTooLarge,
				newLocalizedError("remote_image_too_large", maxRemoteImageBytes>>20))
		}
		if len(cur)+len(group) > maxSyncImages || size+groupSize > maxRemoteImageBytes {
			batches = append(batches, cur)
			cur, size = nil, 0
		}
		cur = append(cur, group...)
		size += groupSize
	}
	if len(cur) > 0 {
		batches = append(batches, cur)
	}
	videos, err := s.collectRemoteVideos(a)
	if err != nil {
		return nil, err
	}
	for _, v := range videos {
		batches = append(batches, []SyncImage{v})
	}
	return batches, nil
}

// referencedVideoNames は text が参照するアップロード動画のファイル名を、出現順・重複なしで返す。
func referencedVideoNames(text string) []string {
	var names []string
	for _, m := range remoteVideoRefPattern.FindAllStringSubmatch(text, -1) {
		if !slices.Contains(names, m[1]) {
			names = append(names, m[1])
		}
	}
	return names
}

// collectRemoteVideos は記事の本文が参照する動画を UploadDir から読む。ローカルに無い動画（公開サーバーから取り込んだ記事の
// 動画など）は公開サーバーに既にあるものとして送らない。1つの動画が maxRemoteVideoBytes を超えるときは 413 を返す。
func (s *Server) collectRemoteVideos(a *article.Article) ([]SyncImage, error) {
	var videos []SyncImage
	for _, name := range referencedVideoNames(a.ContentMarkdown + "\n" + a.FeaturedImage) {
		data, err := os.ReadFile(filepath.Join(s.cfg.UploadDir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("server: remote publish: read video: %w", err)
		}
		if len(data) > maxRemoteVideoBytes {
			return nil, echo.NewHTTPError(http.StatusRequestEntityTooLarge,
				newLocalizedError("remote_video_too_large", maxRemoteVideoBytes>>20))
		}
		videos = append(videos, SyncImage{Name: name, Data: data})
	}
	return videos, nil
}

// hasSyncVideo は images に動画のファイルがあるかを返す。
func hasSyncVideo(images []SyncImage) bool {
	return slices.ContainsFunc(images, func(img SyncImage) bool { return syncVideoNamePattern.MatchString(img.Name) })
}

// remoteClientFor は images を送る要求の HTTP クライアントを返す。動画を含む要求は大きいため、添付資料と同じく
// 制限時間を延ばしたクライアント（remoteAttachmentHTTPClient）で送る。
func remoteClientFor(images []SyncImage) *http.Client {
	if hasSyncVideo(images) {
		return remoteAttachmentHTTPClient()
	}
	return remoteHTTPClient
}

// sendRemoteUnpublish は公開サーバーの記事を下書きに戻す。既に下書きか、記事が無ければ成功とする。記事が無いことは
// 同期 API の応答の code（SyncArticleNotFoundCode）でだけ確かめ、同期 API のパスの違いなどの 404 は失敗にする。
// 下書きに戻せたら、公開サーバーの応答を次に送るときの照合の基準にする（acceptUnpublish）。
// 200 の応答でも、取り下げの応答（action）で、この記事（ID）が下書きになったと書かれていなければ、取り下げたとはみなさず
// 読み取れない応答（remoteCodeUnreadable）として失敗にする（空の {}・別の記事の応答を成功にしない）。
func (s *Server) sendRemoteUnpublish(ctx context.Context, cfg remoteConfig, a *article.Article) error {
	var base *time.Time
	if a.RemoteUpdatedAt != nil && !a.RemoteUpdatedAt.IsZero() {
		t := a.RemoteUpdatedAt.UTC()
		base = &t
	}
	var out SyncPublishResponse
	err := callRemote(ctx, cfg, SyncRequest{
		Action:          SyncActionUnpublishArticle,
		ArticleID:       a.ID,
		BaseUpdatedAt:   base,
		BaseFingerprint: a.RemoteFingerprint,
		ClientID:        s.remoteClientID(ctx),
	}, &out)
	if err == nil && (out.Action != SyncActionUnpublishArticle || out.Article.ID != a.ID || out.Article.Status != article.StatusDraft) {
		return &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable,
			Message: fmt.Sprintf("公開サーバーの取り下げの応答が記事 %s のものではありません（action=%q article=%q status=%q）",
				a.ID, out.Action, out.Article.ID, out.Article.Status)}
	}
	if err == nil {
		// 公開サーバーでは下書きに戻せた。基準を記録できなくても取り下げは済んでいるため、ログに残すだけにする（次に送ると食い違いになる）。
		if berr := s.acceptUnpublish(ctx, a, out); berr != nil {
			s.echo.Logger.Warnf("remote unpublish article %s: record baseline: %v", a.ID, berr)
		}
		return nil
	}
	var re *remoteError
	if errors.As(err, &re) {
		if re.Status == http.StatusNotFound && re.Code == SyncArticleNotFoundCode {
			return nil
		}
		// 公開先が既に下書きで、版がこの PC の基準と違う（取り下げた後に基準を記録できなかった・ほかの人が下書きにした）。
		// 目的の状態には達しているため成功とし、基準は進めない（ほかの人の変更は、次に送るときに食い違いとして見せる）。
		if re.Status == http.StatusConflict && re.Code == SyncConflictCode {
			var conflict SyncConflictResponse
			if json.Unmarshal(re.body, &conflict) == nil && conflict.Article.ID == a.ID && conflict.Article.Status == article.StatusDraft {
				return nil
			}
		}
	}
	return err
}

// --- 設定画面 ---

// remoteSettingsData は settings_remote.html に渡すデータ。トークン自体は渡さず、先頭と末尾だけを見せる。
type remoteSettingsData struct {
	// Connected は公開サーバーの接続先とトークンが保存されているか。
	Connected    bool
	URL          string
	HasToken     bool
	TokenPreview string
	Token        *remoteTokenInfo
	TokenError   string
	Permissions  remotePermissions
	// CanPushSettings は基本設定を公開サーバーへ反映できるか（ローカルの管理者で、トークンが admin）。
	CanPushSettings bool
	// PushConfirm は「公開サーバーへ反映する」の確認文（remotePushConfirm。外観テーマ・サイト構成の画面でも使う）。
	PushConfirm string
	// CanReview は校閲待ちの記事を扱えるか（ローカルの編集者）。
	CanReview bool

	// ServerHost は接続先の公開サーバーのホスト名。Role・ExpiryText は保存済みのトークンの立場と有効期限を言葉にしたもの。
	ServerHost string
	Role       remoteRole
	ExpiryText string
	// CanInvite は招待の発行・取り消しができるか（ローカルの管理者で、トークンが admin・期限内）。
	CanInvite bool
	// CanManageSiteAccess は公開サーバーの閲覧制限を確認・変更できるか（ローカルの管理者で、トークンが admin・期限内）。
	CanManageSiteAccess bool
	// CanManageMaintenance は公開サーバーのメンテナンス表示を確認・切り替えできるか（閲覧制限と同じ条件）。
	CanManageMaintenance bool
	// MaintenancePage はこの PC のこのサイトで選んでいるメンテナンス画面（公開サーバーの状態とは別）。
	MaintenancePage *maintenancePageView
	// LocalBasicAuth はこの sorus の「基本設定」に閲覧制限があるか（デスクトップモードでないか。basicAuthApplies）。
	// 公開サーバーの閲覧制限との関係の案内を切り替える（デスクトップモードには、案内する「基本設定」の閲覧制限が無い）。
	LocalBasicAuth bool
	// JoinCode は参加に失敗したときに、貼り付けた招待コードを入力欄に残すための値。
	JoinCode string
	// AdvancedOpen は「詳細設定」を開いて表示するか（詳細設定の保存に失敗したとき）。
	AdvancedOpen bool
	// StaticConfigured は静的サイトの公開先（/admin/publish）を設定済みか。StaticLabel はその公開先の表示名。
	// 公開サーバーに未接続のとき、現在の公開方式（静的サイト）として見せる。
	StaticConfigured bool
	StaticLabel      string
	// CanBulkSync は「公開中の記事・添付ファイルを公開サーバーへ一括同期する」を出すか（ローカルの管理者で、招待が直接公開
	// できる・期限内）。BulkActive はいまの公開方式が公開サーバーか（待機中は押せない）。BulkPlan は送るものの数、
	// BulkStatus は一括同期の状態。
	CanBulkSync bool
	BulkActive  bool
	BulkPlan    remoteBulkPlan
	BulkStatus  remoteBulkStatus
	Summary     publishSummaryView
}

func (s *Server) remoteSettingsData(c echo.Context, cfg remoteConfig) remoteSettingsData {
	d := remoteSettingsData{Connected: cfg.connected(), URL: cfg.formURL(), HasToken: cfg.Token != "", LocalBasicAuth: s.basicAuthApplies()}
	method := s.activePublishMethod()
	var status publishStatus
	if method == publishMethodStatic {
		status = s.currentPublishStatus()
	}
	d.Summary = s.publishSummary(c.Request().Context(), method, status)
	if pub := s.loadPublishConfig(); pub.configured() {
		d.StaticConfigured, d.StaticLabel = true, pub.label()
	}
	user := currentUser(c)
	d.CanReview = user.HasRole(auth.RoleEditor)
	if !d.HasToken {
		return d
	}
	d.TokenPreview = maskToken(cfg.Token)
	// 招待コードが壊れていても、いまの公開方式（#remote-current-method）に接続先を出せるよう先に決める。
	d.ServerHost = remoteServerHost(cfg.URL)
	info, err := parseRemoteToken(cfg.Token, s.now())
	if err != nil {
		d.TokenError = errorText(string(language(c)), err)
		return d
	}
	d.Token = info
	d.Permissions = permissionsFor(info.Role)
	d.CanPushSettings = user.HasRole(auth.RoleAdmin) && d.Permissions.SyncSettings
	if d.CanPushSettings {
		d.PushConfirm = s.remotePushConfirm(c)
	}
	d.Role = roleWordsFor(info.Role, string(language(c)))
	d.ExpiryText = expiryTextFor(info.ExpiresAt, s.now(), string(language(c)))
	d.CanInvite = cfg.URL != "" && user.HasRole(auth.RoleAdmin) && auth.CanManageInvites(info.Role) && !info.Expired
	d.CanManageSiteAccess = cfg.URL != "" && user.HasRole(auth.RoleAdmin) && auth.CanSyncSettings(info.Role) && !info.Expired
	d.CanManageMaintenance = d.CanManageSiteAccess
	if cfg.URL != "" && user.HasRole(auth.RoleAdmin) && auth.CanPublish(info.Role) && !info.Expired {
		d.CanBulkSync = true
		d.BulkActive = s.remotePublishActive()
		d.BulkPlan = s.remoteBulkPlanFor(c.Request().Context())
		d.BulkStatus = translateBulkStatus(string(language(c)), s.remoteBulk.snapshot())
	}
	if d.CanManageMaintenance {
		d.MaintenancePage = s.localMaintenancePageView(c.Request().Context(), language(c))
	}
	return d
}

// maskToken はトークンの先頭6文字と末尾4文字だけを残す。
func maskToken(token string) string {
	if len(token) <= 16 {
		return strings.Repeat("*", 8)
	}
	return token[:6] + "..." + token[len(token)-4:]
}

func (s *Server) handleRemoteSettings(c echo.Context) error {
	return s.render(c, http.StatusOK, "settings_remote", pageTitle(c, "settings_nav_publish"), s.remoteSettingsData(c, s.loadRemoteConfig()))
}

// handleRemoteSettingsSave は URL とトークンを保存する。トークン欄が空なら保存済みのトークンを残し、
// clear_token が指定されれば削除する。入力に誤りがあれば、入力した URL を残して画面を表示し直す。
func (s *Server) handleRemoteSettingsSave(c echo.Context) error {
	cfg := s.loadRemoteConfig()
	rawURL := strings.TrimSpace(c.FormValue("remote_url"))
	rawToken := normalizeRemoteToken(c.FormValue("remote_token"))

	fail := func(msg string) error {
		d := s.remoteSettingsData(c, cfg)
		d.URL = rawURL
		d.AdvancedOpen = true
		return s.renderError(c, http.StatusUnprocessableEntity, "settings_remote", pageTitle(c, "settings_nav_publish"), msg, d)
	}

	next := remoteConfig{Token: cfg.Token}
	if rawURL != "" {
		base, syncPath, err := normalizeRemoteURL(rawURL)
		if err != nil {
			return fail(errorText(string(language(c)), err))
		}
		next.URL, next.SyncPath = base, syncPath
	}
	switch {
	case c.FormValue("clear_token") != "":
		next.Token = ""
	case rawToken != "":
		if _, err := parseRemoteToken(rawToken, s.now()); err != nil {
			return fail(errorText(string(language(c)), err))
		}
		next.Token = rawToken
	}

	// [H-2] URL を空にして保存した場合は、残存トークンも確実に破棄する
	if next.URL == "" {
		next.Token = ""
		next.SyncPath = ""
	}

	// [H-2] 既存設定のトークンが残っている状態で URL が設定・変更される場合（next.URL != cfg.URL）、
	// 新しいトークン（rawToken != ""）の再入力を必須とし、古いトークンを別ホストへ引き継がない
	if next.URL != "" && cfg.Token != "" && next.URL != cfg.URL && rawToken == "" && c.FormValue("clear_token") == "" {
		return fail(localizedMessage(c, "remote_url_changed_token_required"))
	}

	if err := s.saveRemoteConfig(next); err != nil {
		return err
	}
	return c.Redirect(http.StatusSeeOther, "/admin/settings/remote?flash=settings_saved")
}

// saveRemoteConfig は接続の設定を保存する。接続先（URL）が変わったとき（接続をやめたときを含む）は、前の接続先に
// 対して記録していた未反映の設定・記事と、この PC の編集中の印の記録も消し、公開サーバーのカテゴリの記録を初めに戻す。
func (s *Server) saveRemoteConfig(cfg remoteConfig) error {
	s.remoteDirtyMu.Lock()
	defer s.remoteDirtyMu.Unlock()
	changed := s.getSetting(remoteSettingURL, "") != cfg.URL
	tx, err := s.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if changed || cfg.URL == "" {
		if _, err := tx.Exec(`DELETE FROM settings WHERE key IN (?, ?, ?)`, remoteSettingDirty, remoteSettingDirtyArticles, remoteSettingCheckouts); err != nil {
			return err
		}
		if err := resetRemoteCategories(tx, cfg.URL != ""); err != nil {
			return err
		}
	}
	for _, kv := range [][2]string{{remoteSettingURL, cfg.URL}, {remoteSettingSyncPath, cfg.SyncPath}, {remoteSettingToken, cfg.Token}} {
		if _, err := tx.Exec(`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`, kv[0], kv[1]); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if changed {
		s.remoteDestinationRev++
		s.remoteDirtyRev++
	}
	return nil
}

// --- 公開サーバーへ未反映の設定 ---
//
// 公開サーバーに接続しているとき、「公開サーバーへ反映する」（handleRemoteSettingsPush）で送る設定を保存したら、
// どの設定が未反映かを settings の remote_dirty_settings（JSON の配列）に記録する。カテゴリだけは記録せず、公開サーバーの
// カテゴリの記録と比べて決める（remote_categories.go の pendingCategoryChanges）。管理画面の共通バナー
// （layout.html。page.RemoteDirty）がこれを見て、反映のボタンを1つだけ出す。反映が成功したら消す。

const (
	// remoteSettingDirty は公開サーバーへ未反映の設定の種類（remoteDirtyGeneral など）を保存する settings のキー。
	remoteSettingDirty = "remote_dirty_settings"

	// remoteDirtyGeneral は基本設定（サイト名・説明・公開サイトの URL・著作権表示・アクセス解析タグ）。
	remoteDirtyGeneral = "general"
	// remoteDirtyCategory はカテゴリ（名前・スラッグ・説明・削除）。
	remoteDirtyCategory = "category"
	// remoteDirtyTheme は外観のテーマ（独自テーマのファイルを含む）と公開カードの画像表示。
	remoteDirtyTheme = "theme"
	// remoteDirtyStructure はサイト構成（メニュー・トップページ・カード・ギャラリー）。
	remoteDirtyStructure = "structure"
	// remoteDirtyMedia はメディアライブラリの画像のタグ・説明・削除（フォトギャラリーに出る画像）。反映では、トップページの
	// ギャラリーと公開中の記事の :::gallery のタグの画像を送り、外したタグも公開サーバーで外す（handlers_remote_media.go）。
	remoteDirtyMedia = "media"
)

// remoteDirtyKinds は未反映の設定の種類。画面にはこの順で並べる。
var remoteDirtyKinds = []string{remoteDirtyGeneral, remoteDirtyCategory, remoteDirtyTheme, remoteDirtyStructure, remoteDirtyMedia}

// connected は公開サーバーの接続先とトークンが保存されているか。
func (c remoteConfig) connected() bool { return c.URL != "" && c.Token != "" }

// parseRemoteDirty は保存した値を、知っている種類だけ remoteDirtyKinds の順にして返す。
func parseRemoteDirty(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var items []string
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		// 手で書き換えられた値などは、カンマ区切りとしても読む。
		items = strings.Split(raw, ",")
	}
	var out []string
	for _, kind := range remoteDirtyKinds {
		for _, it := range items {
			if strings.TrimSpace(it) == kind {
				out = append(out, kind)
				break
			}
		}
	}
	return out
}

// remoteDirty は公開サーバーへ未反映の設定の種類を返す。
func (s *Server) remoteDirty() []string {
	items := s.recordedRemoteDirty()
	changes, err := s.pendingCategoryChanges(context.Background(), s.loadRemoteConfig())
	if err != nil {
		s.echo.Logger.Warnf("remote: compare categories: %v", err)
	}
	if len(changes) == 0 {
		return items
	}
	return parseRemoteDirty(strings.Join(append(items, remoteDirtyCategory), ","))
}

// recordedRemoteDirty は、保存したときに未反映と記録した設定の種類（カテゴリを除く）を返す。
func (s *Server) recordedRemoteDirty() []string {
	return parseRemoteDirty(s.getSetting(remoteSettingDirty, ""))
}

// saveRemoteDirtyLocked は未反映の設定の種類を保存する（空なら消す）。remoteDirtyMu を持って呼ぶ。
func (s *Server) saveRemoteDirtyLocked(items []string) error {
	if len(items) == 0 {
		_, err := s.db.Exec(`DELETE FROM settings WHERE key = ?`, remoteSettingDirty)
		return err
	}
	b, err := json.Marshal(items)
	if err != nil {
		return err
	}
	return upsertSetting(s.db, remoteSettingDirty, string(b))
}

// markRemoteDirty は kind の設定を保存したことを、公開サーバーへ未反映として記録する。公開サーバーに接続して
// いないときは記録しない（接続したときに古い記録が残らないようにする）。記録に失敗しても保存そのものは成功している
// ため、ログに残すだけにする。
func (s *Server) markRemoteDirty(c echo.Context, kind string) {
	s.recordRemoteDirty(c.Logger(), kind)
}

// recordRemoteDirty は markRemoteDirty の本体。要求の無い呼び出し（MCP のサイト構成の変更など）から使う。
func (s *Server) recordRemoteDirty(logger echo.Logger, kind string) {
	if !s.loadRemoteConfig().connected() {
		return
	}
	s.remoteDirtyMu.Lock()
	defer s.remoteDirtyMu.Unlock()
	s.remoteDirtyRev++
	items := s.recordedRemoteDirty()
	if slices.Contains(items, kind) {
		return
	}
	if err := s.saveRemoteDirtyLocked(parseRemoteDirty(strings.Join(append(items, kind), ","))); err != nil {
		logger.Warnf("remote: record unreflected settings %q: %v", kind, err)
	}
}

// remoteDirtyRevision は未反映の記録の版を返す。反映を始める前に読み、clearRemoteDirty に渡す。
func (s *Server) remoteDirtyRevision() uint64 {
	s.remoteDirtyMu.Lock()
	defer s.remoteDirtyMu.Unlock()
	return s.remoteDirtyRev
}

// clearRemoteDirty は反映できた設定 kinds を未反映の記録から消す。反映を始めた後（rev の後）に別の保存が
// 記録されていれば、その変更は送っていないかもしれないため、何も消さない（バナーは残り、もう一度反映できる）。
func (s *Server) clearRemoteDirty(c echo.Context, rev uint64, kinds ...string) {
	s.remoteDirtyMu.Lock()
	defer s.remoteDirtyMu.Unlock()
	if s.remoteDirtyRev != rev {
		return
	}
	var rest []string
	for _, it := range s.recordedRemoteDirty() {
		if !slices.Contains(kinds, it) {
			rest = append(rest, it)
		}
	}
	if err := s.saveRemoteDirtyLocked(rest); err != nil {
		c.Logger().Warnf("remote: clear unreflected settings: %v", err)
	}
}

// layoutRemoteState は管理画面の共通バナーに出す、公開サーバーへ未反映の設定（p.RemoteDirty）と、反映できるか
// （p.RemoteCanPushSettings。設定画面の CanPushSettings と同じ条件）、反映の確認文（p.RemotePushConfirm）を入れる。
// メディアライブラリの画面では、画面を読み込み直さずにタグを変えても出せるよう、未反映が無くてもバナーを隠して置く
// （p.RemoteBannerStandby。static/js/media.js が出す）。公開サーバーに接続していなければ何も入れない。
func (s *Server) layoutRemoteState(c echo.Context, p *page) {
	cfg := s.loadRemoteConfig()
	if p.User == nil || cfg.URL == "" {
		return
	}
	p.RemoteDirty = s.remoteDirty()
	p.RemoteDirtyArticles = s.activeRemoteDirtyArticles()
	p.RemoteDirtyArticleSummary = summarizeRemoteDirtyArticles(p.Lang, p.RemoteDirtyArticles)
	if !p.User.HasRole(auth.RoleAdmin) {
		return
	}
	if info, err := parseRemoteToken(cfg.Token, s.now()); err == nil && !info.Expired && auth.CanSyncSettings(info.Role) {
		p.RemoteCanPushSettings = true
		p.RemoteBannerStandby = p.AtPath("/admin/media")
		if len(p.RemoteDirty) > 0 || p.RemoteBannerStandby {
			p.RemotePushConfirm = s.remotePushConfirm(c)
		}
		if len(p.RemoteDirtyArticles) > 0 {
			note := p.T("remote_dirty_articles_confirm")
			if p.RemotePushConfirm != "" {
				note = p.RemotePushConfirm + "\n\n" + note
			}
			p.RemotePushConfirm = note
		}
	}
}

// --- 接続テスト ---

// remoteTestResult は接続テストの結果。トークンの内容は署名を検証していない記載どおりの値。
type remoteTestResult struct {
	OK           bool   `json:"ok"`
	Message      string `json:"message"`
	RemoteStatus int    `json:"remote_status"`
	// RemoteCode は公開サーバーとの通信の失敗の種類（remoteError.Code）。Message は
	// この PC の表示言語で引いた文言。
	RemoteCode  string            `json:"remote_code,omitempty"`
	Subject     string            `json:"subject,omitempty"`
	Role        auth.Role         `json:"role,omitempty"`
	ExpiresAt   string            `json:"expires_at,omitempty"`
	Expired     bool              `json:"expired"`
	Permissions remotePermissions `json:"permissions"`
	LatencyMS   int64             `json:"latency_ms"`
}

// handleRemoteTest は公開サーバーに接続し、トークンが受け入れられるかを確かめる。フォームに URL・トークンが
// 入力されていればそれを、無ければ保存済みの値を使う（保存前に試せるようにする）。結果は常に 200 で返す。
func (s *Server) handleRemoteTest(c echo.Context) error {
	cfg := s.loadRemoteConfig()
	urlChanged := false
	if raw := strings.TrimSpace(c.FormValue("remote_url")); raw != "" {
		base, syncPath, err := normalizeRemoteURL(raw)
		if err != nil {
			return c.JSON(http.StatusOK, remoteTestResult{Message: errorText(string(language(c)), err)})
		}
		if base != cfg.URL {
			urlChanged = true
		}
		cfg.URL, cfg.SyncPath = base, syncPath
	}
	rawToken := normalizeRemoteToken(c.FormValue("remote_token"))
	if rawToken != "" {
		cfg.Token = rawToken
	} else if urlChanged && cfg.Token != "" {
		return c.JSON(http.StatusOK, remoteTestResult{Message: localizedMessage(c, "remote_url_changed_token_required")})
	}
	if cfg.URL == "" || cfg.Token == "" {
		return c.JSON(http.StatusOK, remoteTestResult{Message: localizedMessage(c, "remote_test_input_required")})
	}
	info, err := parseRemoteToken(cfg.Token, s.now())
	if err != nil {
		return c.JSON(http.StatusOK, remoteTestResult{Message: errorText(string(language(c)), err)})
	}
	res := remoteTestResult{
		Subject:     info.Subject,
		Role:        info.Role,
		ExpiresAt:   info.ExpiresAt.In(jst).Format("2006/01/02 15:04"),
		Expired:     info.Expired,
		Permissions: permissionsFor(info.Role),
	}
	if info.Expired {
		res.Message = localizedMessage(c, "remote_test_token_expired")
		return c.JSON(http.StatusOK, res)
	}

	start := time.Now()
	status, err := pingRemote(c.Request().Context(), cfg)
	res.LatencyMS = time.Since(start).Milliseconds()
	var re *remoteError
	switch {
	case err == nil:
		res.OK, res.RemoteStatus = true, status
	case errors.As(err, &re):
		// 文言はこの PC の表示言語の辞書から結果コードで引き、公開サーバーの応答の文言は見せない。
		lang := string(language(c))
		code := syncResultCode(re.Status, re.Code)
		res.RemoteStatus, res.Message = re.Status, remoteErrorText(lang, re.Status, code)
		res.RemoteCode = code
		return c.JSON(http.StatusOK, res)
	default:
		return err
	}
	res.Message = localizedMessagef(c, "remote_test_ok", info.Subject, info.Role)
	return c.JSON(http.StatusOK, res)
}

// --- 記事の提出 ---

// handleRemoteSubmit は保存済みの記事と、本文・アイキャッチが参照する画像を公開サーバーへ提出する。
// 公開サーバーでは校閲待ちとして保存され、編集者が承認するまで公開ページには出ない。
// 執筆チーム内では非公開の記事を共有するため、誰の記事でも提出できる。
// revision=1 は、この PC に保存できない公開中の記事を直した書き手の変更案（writerRevision）で、送られた入力（タイトル・抜粋・
// 本文・アイキャッチ）を、この PC の記事を書き換えずに変更案（submit_proposal）として提出する（revisionArticle）。
func (s *Server) handleRemoteSubmit(c echo.Context) error {
	cfg, err := s.requireRemote(string(language(c)), auth.CanSubmitDraft, "remote_action_submit")
	if err != nil {
		return err
	}
	lang := string(language(c))
	a, err := s.articles.GetByID(c.Param("id"))
	if errors.Is(err, article.ErrNotFound) {
		return echo.NewHTTPError(http.StatusNotFound, i18n.Translate(lang, "remote_article_missing"))
	}
	if err != nil {
		return err
	}
	if a.Status == article.StatusDeleted {
		return echo.NewHTTPError(http.StatusConflict, i18n.Translate(lang, "remote_local_unimportable", i18n.Translate(lang, "status_"+string(a.Status))))
	}
	revision := c.FormValue("revision") == "1"
	if revision {
		if a, err = s.revisionArticle(c, a); err != nil {
			return err
		}
	}
	ctx := c.Request().Context()
	w, category, err := s.remoteArticlePayload(ctx, a)
	if err != nil {
		return err
	}
	images, err := s.collectRemoteImages(a)
	if err != nil {
		return err
	}

	action := SyncActionSubmitDraft
	if wantProposal := remoteParams(c)["proposal"] != "" || strings.TrimSpace(c.FormValue("proposal")) != ""; wantProposal {
		if remoteFlag(c, "proposal") || strings.EqualFold(strings.TrimSpace(c.FormValue("proposal")), "true") || strings.TrimSpace(c.FormValue("proposal")) == "1" {
			action = SyncActionSubmitProposal
		}
	}
	if revision {
		// 書き手の変更案は公開サーバーの公開中の記事を書き換えず、編集者に届ける。この PC の記事も書き換えない
		// （変更案の応答は、下の refreshAfterPartial の前に返す）。
		action = SyncActionSubmitProposal
	}
	req := SyncRequest{Action: action, Article: &w, Category: category, Images: images}
	var out SyncSubmitResponse
	if err := s.remoteArticleCall(c, cfg, a, req, &out); err != nil {
		return s.remoteSyncFailure(c, err, a)
	}
	if out.Proposed {
		return c.JSON(http.StatusOK, map[string]any{
			"code":         "remote_proposal_submitted",
			"message":      i18n.Translate(lang, "remote_proposal_submitted"),
			"created":      false,
			"proposed":     true,
			"proposal_id":  out.ProposalID,
			"article":      out.Article,
			"images":       len(out.Images),
			"slug_adopted": false,
			"replaced":     false,
		})
	}
	note := s.refreshAfterPartial(c, cfg, a, out.Article, &w)
	code := "remote_submitted"
	if !out.Created {
		code = "remote_submitted_updated"
	}
	fresh, ferr := s.articles.GetByID(a.ID)
	adopted := false
	// 提出の成功でこの PC の記事は公開サーバーの版で置き換わる（更新日時も状態も変わる）。置き換わったら
	// 編集画面を開き直してもらうため、置き換わったことを応答で伝える。
	replaced := ferr == nil && !fresh.UpdatedAt.Equal(a.UpdatedAt)
	if ferr == nil {
		adopted = note == "" && a.Slug != out.Article.Slug && fresh.Slug == out.Article.Slug && fresh.RemoteFingerprint != ""
	}
	return c.JSON(http.StatusOK, map[string]any{
		"code":         code,
		"message":      i18n.Translate(lang, code) + note,
		"created":      out.Created,
		"article":      out.Article,
		"images":       len(out.Images),
		"slug_adopted": adopted,
		"replaced":     replaced,
	})
}

// revisionArticle は書き手の変更案（handleRemoteSubmit の revision=1）として送る記事を返す。この PC の公開中の記事 a の写しに、
// 編集画面の入力（タイトル・抜粋・本文・アイキャッチ。ほかの欄は変更案の対象にしない）を重ねる。a は書き換えず、保存もしない。
// 変更案を出せるかは、編集画面が「変更案として提出」を出すのと同じ基準（writerRevision。画面に出す状態・公開サーバーへの
// 提出の可否・ほかの人や PC が編集中で閲覧専用か）で決め、出せなければ 409、入力の誤りは 422 で断る。
func (s *Server) revisionArticle(c echo.Context, a *article.Article) (*article.Article, error) {
	user := currentUser(c)
	now := s.now()
	readOnly := a.IsCheckedOut(now) || s.othersLock(c.Request().Context(), a.ID, user.ID) != nil
	if !writerRevision(user, article.ViewStatus(a, now), s.remoteSyncViewFor(user), readOnly) {
		return nil, echo.NewHTTPError(http.StatusConflict, localizedMessage(c, "remote_revision_not_allowed"))
	}
	rev := *a
	rev.Title = strings.TrimSpace(c.FormValue("title"))
	rev.Excerpt = strings.TrimSpace(normalizeNewlines(c.FormValue("excerpt")))
	rev.ContentMarkdown = normalizeNewlines(c.FormValue("content_markdown"))
	if params, _ := c.FormParams(); params.Has("featured_image_url") {
		rev.FeaturedImage = strings.TrimSpace(c.FormValue("featured_image_url"))
	}
	if rev.Title == "" {
		return nil, echo.NewHTTPError(http.StatusUnprocessableEntity, localizedMessage(c, "remote_revision_title_required"))
	}
	if rev.FeaturedImage != a.FeaturedImage && !validFeaturedImageURL(rev.FeaturedImage) {
		return nil, echo.NewHTTPError(http.StatusUnprocessableEntity, localizedMessage(c, "remote_revision_featured_invalid"))
	}
	return &rev, nil
}

// remoteArticleCall は記事を変える同期の要求 req（提出・公開・予約）を公開サーバーへ送り、応答を out に読む。
// req には、この PC の記事 local（nil 可）と公開サーバーの食い違いを確かめる base_updated_at（remoteBaseUpdatedAt）、
// 利用者が選んだ引き継ぎ（force。引き継げるのは公開の権限を持つ人だけ: canTakeoverCheckout）、この PC の ID を足す。送れなければそのエラー（base_updated_at の形式の誤りは 400 の
// echo.HTTPError、ほかは公開サーバーとの通信の失敗）を返し、応答の作り方は呼び出し側が決める（ふつうは remoteSyncFailure）。
func (s *Server) remoteArticleCall(c echo.Context, cfg remoteConfig, local *article.Article, req SyncRequest, out any) error {
	if local != nil {
		// ゴミ箱から戻した記事の公開サーバーの写しがゴミ箱に残っていれば、提出の前に戻す（照合の基準が進むため、要求を作る前に）。
		unlock := s.lockRemoteArticle(local.ID)
		err := s.settleRemoteRestore(c.Request().Context(), cfg, local)
		unlock()
		if err != nil {
			return err
		}
	}
	req, err := s.remoteArticleRequest(c, local, req)
	if err != nil {
		return err
	}
	if hasSyncVideo(req.Images) {
		// 動画を送る提出は時間がかかるため、ブラウザへの応答の期限も記事の公開と同じだけ延ばす。
		if err := http.NewResponseController(c.Response()).SetWriteDeadline(time.Now().Add(remotePublishDeadline)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			c.Logger().Warnf("remote submit: extend write deadline: %v", err)
		}
	}
	return callRemoteWith(c.Request().Context(), remoteClientFor(req.Images), cfg, req, out)
}

func (s *Server) remoteArticleRequest(c echo.Context, local *article.Article, req SyncRequest) (SyncRequest, error) {
	base, err := remoteBaseUpdatedAt(c, local)
	if err != nil {
		return req, err
	}
	ctx := c.Request().Context()
	fp := remoteBaseFingerprint(c, local)
	if fp == "" && local != nil && base != nil && local.RemoteFingerprint != "" && local.RemoteUpdatedAt != nil && local.RemoteUpdatedAt.Equal(*base) {
		fp = local.RemoteFingerprint
	}
	req.BaseFingerprint = fp
	req.BaseUpdatedAt, req.Force, req.ClientID = base, canTakeoverCheckout(c, currentUser(c)), s.remoteClientID(ctx)
	return req, nil
}

// referencedImageHashes は text が参照するアップロード画像のハッシュを、出現順・重複なしで返す。
func referencedImageHashes(text string) []string {
	var hashes []string
	for _, m := range remoteImageRefPattern.FindAllStringSubmatch(text, -1) {
		if !slices.Contains(hashes, m[1]) {
			hashes = append(hashes, m[1])
		}
	}
	return hashes
}

// collectRemoteImages は記事が参照する画像を、サイズ違いのファイルも含めて UploadDir から読み、記事が参照する動画も加える
// （提出は1回の要求で送る）。ローカルに無い画像・動画（公開サーバーから取り込んだ記事のものなど）は公開サーバーに既にある
// ものとして送らない。合計は画像だけなら maxRemoteImageBytes、動画を含むなら maxRemoteVideoBytes まで。
func (s *Server) collectRemoteImages(a *article.Article) ([]SyncImage, error) {
	var images []SyncImage
	total := 0
	tooMany := echo.NewHTTPError(http.StatusRequestEntityTooLarge,
		newLocalizedError("remote_images_too_many", maxSyncImages, maxRemoteImageBytes>>20))
	for _, hash := range referencedImageHashes(a.ContentMarkdown + "\n" + a.FeaturedImage) {
		for _, variant := range remoteImageVariants {
			name := hash + "-" + variant + ".webp"
			data, err := os.ReadFile(filepath.Join(s.cfg.UploadDir, name))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("server: remote submit: read image: %w", err)
			}
			total += len(data)
			if len(images) >= maxSyncImages || total > maxRemoteImageBytes {
				return nil, tooMany
			}
			images = append(images, SyncImage{Name: name, Data: data})
		}
	}
	videos, err := s.collectRemoteVideos(a)
	if err != nil || len(videos) == 0 {
		return images, err
	}
	for _, v := range videos {
		total += len(v.Data)
	}
	if len(images)+len(videos) > maxSyncImages || total > maxRemoteVideoBytes {
		return nil, echo.NewHTTPError(http.StatusRequestEntityTooLarge,
			newLocalizedError("remote_images_too_many", maxSyncImages, maxRemoteVideoBytes>>20))
	}
	return append(images, videos...), nil
}

// --- 校閲待ちの記事 ---

// remotePendingItem は校閲待ちの記事1件の表示用データ。HTML はローカルで Markdown から生成したサニタイズ済みの
// プレビューで、画像は公開サーバーの URL を参照させる。
type remotePendingItem struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Slug  string `json:"slug"`
	// Kind は記事の種類。fetchRemoteQueue で post・page のどちらかと確かめている。
	Kind         article.Kind `json:"kind"`
	Excerpt      string       `json:"excerpt"`
	CategoryName string       `json:"category_name"`
	AuthorName   string       `json:"author_name"`
	UpdatedAt    string       `json:"updated_at"`
	HTML         string       `json:"html"`
	// LocalStatus はローカル CMS に同じ ID の記事があればその状態（取り込み済みか）。無ければ空。
	LocalStatus       article.Status `json:"local_status,omitempty"`
	ServerUpdatedAt   *time.Time     `json:"server_updated_at,omitempty"`
	ServerFingerprint string         `json:"server_fingerprint,omitempty"`
}

// fetchRemoteQueue は公開サーバーの fetch_pending を呼び、校閲待ちと予約中の記事を返す。PC と公開サーバーは
// 同じ版で動かすため、応答の action が違う・必須の一覧（articles・scheduled・drafts・proposals）が欠落している・
// 記事の種類が無効なときは、欠落の一覧を空として扱わず、通常の応答エラー（remoteCodeUnreadable）として止める。
// 空配列 [] は non-nil の空スライスとして読めるため正常に通る（欠落・null だけが nil になり拒否される）。
func fetchRemoteQueue(ctx context.Context, cfg remoteConfig) (*SyncPendingResponse, error) {
	return fetchRemoteQueueFor(ctx, cfg, "")
}

// fetchRemoteQueueFor は fetchRemoteQueue と同じ一覧を、articleID が空でなければその記事だけに絞って返す（その記事が無い・
// この招待では読めない記事なら、どの一覧も空）。
func fetchRemoteQueueFor(ctx context.Context, cfg remoteConfig, articleID string) (*SyncPendingResponse, error) {
	var out SyncPendingResponse
	if err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionFetchPending, ArticleID: articleID}, &out); err != nil {
		return nil, err
	}
	if out.Action != SyncActionFetchPending ||
		out.Articles == nil || out.Scheduled == nil || out.Drafts == nil || out.Proposals == nil {
		return nil, &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable,
			Message: "公開サーバーの応答を読み取れませんでした。URL が SORUS の公開サーバーか確認してください"}
	}
	for _, p := range slices.Concat(out.Articles, out.Drafts, out.Proposals, out.Scheduled) {
		if !p.Kind.Valid() {
			return nil, &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable,
				Message: fmt.Sprintf("公開サーバーの応答を読み取れませんでした（記事 %s の種類がありません）。URL が SORUS の公開サーバーか確認してください", p.ID)}
		}
	}
	return &out, nil
}

// remoteOwnAuthorID は、招待 token で公開サーバーに書いた記事の執筆者 ID（公開サーバーの syncUserID。招待の jti から決まる）を
// 返す。招待が読めなければ空。
func remoteOwnAuthorID(token string, now time.Time) string {
	info, err := parseRemoteToken(token, now)
	if err != nil || info.ID == "" {
		return ""
	}
	return syncUserID(&auth.Claims{ID: info.ID})
}

// fetchOwnRemoteArticles は、この PC の招待で公開サーバーに書いた自分の公開前の記事（下書き・校閲待ち・予約中）と、この PC が
// 編集中の印を持つ記事（ほかの人の記事を引き継いだもの）を、fetch_pending で読んで返す（下書き・校閲待ち・予約中の順）。書き手の
// 招待でも使える（公開サーバーは書き手に自分の記事だけを返す）。編集者以上の招待ではほかの人の記事も返るため、執筆者が自分
// （remoteOwnAuthorID）か、印がこの PC のものの記事に絞る。別の PC や公開サーバーの AI アプリで書いた自分の記事を、この PC の
// 記事一覧に並べるのに使う。読んだ一覧で、この PC の編集中の印の記録も確かめ直す（reconcileRemoteCheckouts）。
func (s *Server) fetchOwnRemoteArticles(ctx context.Context, cfg remoteConfig) ([]SyncPendingArticle, error) {
	me := remoteOwnAuthorID(cfg.Token, s.now())
	if me == "" {
		return nil, errRemoteTokenFormat
	}
	queue, err := fetchRemoteQueue(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := s.dropLocalTrash(ctx, &queue.Drafts, &queue.Articles, &queue.Scheduled, &queue.Proposals); err != nil {
		return nil, err
	}
	clientID := s.remoteClientID(ctx)
	if s.loadRemoteConfig() == cfg {
		s.reconcileRemoteCheckouts(ctx, queue, clientID)
	}
	own := []SyncPendingArticle{}
	for _, p := range slices.Concat(queue.Drafts, queue.Articles, queue.Scheduled) {
		if p.AuthorID == me || clientID != "" && p.CheckedOutClient == clientID {
			own = append(own, p)
		}
	}
	return own, nil
}

// recoverRemoteCheckouts は remote_checkouts を記録する前の版でこの PC が付けた印を補う。
// 共有の招待でも利用者が読める記事に限り、同時にほかの利用者が引き継いだ印も上書きしない。
func (s *Server) recoverRemoteCheckouts(ctx context.Context, cfg remoteConfig, user *auth.User, own []SyncPendingArticle) {
	if len(own) == 0 || s.loadRemoteConfig() != cfg {
		return
	}
	clientID := s.remoteClientID(ctx)
	items, err := remoteCheckoutsIn(ctx, s.db)
	if err != nil || clientID == "" {
		return
	}
	missing := make(map[string]remoteCheckout)
	for i := range own {
		p := &own[i]
		if p.CheckedOutClient != clientID || items[p.ID].UserID != "" || !s.remoteReadableBy(user, cfg, p) {
			continue
		}
		at := s.now()
		if p.CheckedOutAt != nil {
			at = *p.CheckedOutAt
		}
		missing[p.ID] = remoteCheckout{UserID: user.ID, At: at.UTC()}
	}
	if len(missing) == 0 {
		return
	}
	if err := s.editRemoteCheckouts(ctx, func(items map[string]remoteCheckout) {
		for id, co := range missing {
			if items[id].UserID == "" {
				items[id] = co
			}
		}
	}); err != nil {
		s.echo.Logger.Warnf("remote sync: recover checkouts: %v", err)
	}
}

// --- この PC の編集中の印 ---
//
// 公開サーバーの記事にこの PC が付けた編集中の印（チェックアウト。受け取り・「引き継ぐ」・編集画面を開いたとき）を、settings の
// remote_checkouts（JSON のオブジェクト。記事 ID → remoteCheckout）に記録する。公開サーバー接続中の「自分の記事」は、自分が
// 書いた記事と、ここに記録した記事（印を付けた利用者の分）で、公開サーバーにつながらないときも最後に分かった印で同じ記事を並べる。
// ローカルの記事の checked_out_* は、ほかの PC がこの PC の記事に付けた印（IsCheckedOut。付いていると保存を断る）のため使わない。
// 公開サーバーの一覧を読んだら今の印で確かめ直し（別の PC が引き継いだ・提出や公開で外れた印を消す）、「編集を返す」で外したら消す。

// remoteSettingCheckouts は、この PC が公開サーバーで編集中の印を持つ記事の記録を保存する settings のキー。
const remoteSettingCheckouts = "remote_checkouts"

// remoteCheckout は、この PC が公開サーバーの記事に付けた編集中の印1件の記録。
type remoteCheckout struct {
	// UserID は印を付けた（編集を引き継いだ）この PC の利用者。
	UserID string `json:"user_id"`
	// At は印の開始日時。公開サーバーと同じく、期限（article.CheckoutTTL）を過ぎた印は無いものとする。
	At time.Time `json:"at"`
}

// held は、この記録の印が now の時点で有効かを返す。
func (c remoteCheckout) held(now time.Time) bool {
	return now.Sub(c.At) < article.CheckoutTTL
}

// remoteCheckoutsIn は q（トランザクションでもよい）から、この PC の編集中の印の記録を読む。読めない値は記録なしとして扱う。
func remoteCheckoutsIn(ctx context.Context, q sqlx.QueryerContext) (map[string]remoteCheckout, error) {
	var raw string
	err := sqlx.GetContext(ctx, q, &raw, `SELECT value FROM settings WHERE key = ?`, remoteSettingCheckouts)
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]remoteCheckout{}, nil
	}
	if err != nil {
		return nil, err
	}
	items := map[string]remoteCheckout{}
	if json.Unmarshal([]byte(raw), &items) != nil {
		return map[string]remoteCheckout{}, nil
	}
	return items, nil
}

// editRemoteCheckoutsIn は、書き込みトランザクション conn（BEGIN IMMEDIATE 済み）の中で記録を読み、edit で書き換えて保存する。
// 読んでから書くまでを同じトランザクションで行い、同時の書き換えを失わない。空になったら記録を消す。
func editRemoteCheckoutsIn(ctx context.Context, conn *sqlx.Conn, edit func(map[string]remoteCheckout)) error {
	items, err := remoteCheckoutsIn(ctx, conn)
	if err != nil {
		return err
	}
	edit(items)
	if len(items) == 0 {
		_, err = conn.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, remoteSettingCheckouts)
		return err
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`, remoteSettingCheckouts, string(raw))
	return err
}

// editRemoteCheckouts は記録を edit で書き換える（editRemoteCheckoutsIn を自分の書き込みトランザクションで行う）。公開サーバーでの
// 操作は終わっているため、要求が取り消されても書き終える。
func (s *Server) editRemoteCheckouts(ctx context.Context, edit func(map[string]remoteCheckout)) error {
	ctx = context.WithoutCancel(ctx)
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
	if err := editRemoteCheckoutsIn(ctx, conn, edit); err != nil {
		return err
	}
	return tx.Commit()
}

// noteRemoteCheckout は、この PC が公開サーバーの記事 id に編集中の印を持つ（held）かを記録する。持つなら印を付けた利用者 userID と
// 開始日時 at を残し、持たないなら記録を消す。記録は公開サーバーの印の写しで、次に一覧を読んだときにも確かめ直すため、失敗しても
// ログに残すだけにする。
func (s *Server) noteRemoteCheckout(ctx context.Context, id, userID string, held bool, at time.Time) {
	next := remoteCheckout{UserID: userID, At: at.UTC()}
	if items, err := remoteCheckoutsIn(ctx, s.db); err == nil {
		if cur, found := items[id]; found == held && (!held || cur.UserID == next.UserID && cur.At.Equal(next.At)) {
			return // 記録は今のまま。
		}
	}
	err := s.editRemoteCheckouts(ctx, func(items map[string]remoteCheckout) {
		if held {
			items[id] = next
		} else {
			delete(items, id)
		}
	})
	if err != nil {
		s.echo.Logger.Warnf("remote sync: record checkout of article %s: %v", id, err)
	}
}

// heldRemoteCheckouts は、この PC で利用者 userID が編集中の印を持つ（期限内の）記事の ID を返す。
func (s *Server) heldRemoteCheckouts(ctx context.Context, userID string) []string {
	items, err := remoteCheckoutsIn(ctx, s.db)
	if err != nil {
		s.echo.Logger.Warnf("remote sync: read checkouts: %v", err)
		return nil
	}
	now := s.now()
	ids := []string{}
	for id, co := range items {
		if co.UserID == userID && co.held(now) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// reconcileRemoteCheckouts は、公開サーバーから記事を絞らずに読んだ校閲待ち・下書き・予約中などの一覧 queue（fetch_pending）で、
// この PC の編集中の印の記録を確かめ直す。一覧にある記事は、印がこの PC（clientID）のものなら開始日時を公開サーバーの値にし、
// そうでなければ（別の PC が引き継いだ・提出や公開で外れた・期限が切れた）記録を消す。一覧に無い記事は、一覧が上限で切れて
// いなければ（公開された・削除された・この招待では読めなくなった）記録を消す。変わるものが無ければ書き込まない。
func (s *Server) reconcileRemoteCheckouts(ctx context.Context, queue *SyncPendingResponse, clientID string) {
	listed := make(map[string]SyncPendingArticle)
	for _, p := range slices.Concat(queue.Articles, queue.Drafts, queue.Scheduled, queue.Proposals) {
		listed[p.ID] = p
	}
	reconcile := func(items map[string]remoteCheckout) (changed bool) {
		for id, co := range items {
			p, found := listed[id]
			switch {
			case !found && queue.HasMore:
			case !found, clientID == "" || p.CheckedOutClient != clientID:
				delete(items, id)
				changed = true
			case p.CheckedOutAt != nil && !p.CheckedOutAt.UTC().Equal(co.At):
				co.At = p.CheckedOutAt.UTC()
				items[id] = co
				changed = true
			}
		}
		return changed
	}
	items, err := remoteCheckoutsIn(ctx, s.db)
	if err != nil || !reconcile(items) {
		return
	}
	if err := s.editRemoteCheckouts(ctx, func(items map[string]remoteCheckout) { reconcile(items) }); err != nil {
		s.echo.Logger.Warnf("remote sync: reconcile checkouts: %v", err)
	}
}

// handleRemotePending は公開サーバーの校閲待ちの記事を一覧で返す（この PC でゴミ箱へ移した記事は除く。dropLocalTrash）。あわせて、公開サーバーで予約中の記事（scheduled）と、
// 「日時を決めて予約」の選択肢を出すか（schedule、remoteScheduleViewFor）を返す。AI 機能が ON なら、ダッシュボードの
// 「AI からの変更案」の枠の中身を、この PC の案と、いま読んだ公開サーバーの案を合わせて描き直した HTML（ai_proposals_html）も
// 返す（remote_sync.js が枠を差し替える）。読むだけで、どちらの記事も案も変えない。
func (s *Server) handleRemotePending(c echo.Context) error {
	cfg, err := s.requireRemote(string(language(c)), auth.CanFetchPending, "remote_action_fetch")
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	queue, err := fetchRemoteQueue(ctx, cfg)
	if err != nil {
		return remoteFailure(c, err)
	}
	if err := s.dropLocalTrash(ctx, &queue.Articles, &queue.Drafts, &queue.Scheduled, &queue.Proposals); err != nil {
		return err
	}
	items, err := s.buildRemotePendingItems(ctx, cfg, queue.Articles, true)
	if err != nil {
		return err
	}
	lang := language(c)
	out := map[string]any{
		"count":      len(items),
		"articles":   items,
		"has_more":   queue.HasMore,
		"remote_url": cfg.URL,
		"scheduled":  s.remoteScheduledItems(lang, queue.Scheduled),
		"schedule":   s.remoteScheduleViewFor(cfg),
	}
	if s.aiEnabled() {
		d, err := s.proposalDashboardFor(c, remoteProposalNotices(queue))
		if err != nil {
			return err
		}
		if out["ai_proposals_html"], err = s.renderProposalDashboard(c, d); err != nil {
			return err
		}
	}
	return c.JSON(http.StatusOK, out)
}

func (s *Server) buildRemotePendingItems(ctx context.Context, cfg remoteConfig, pending []SyncPendingArticle, includeServerBase bool) ([]remotePendingItem, error) {
	local, err := s.localStatuses(ctx, pending)
	if err != nil {
		return nil, err
	}
	items := make([]remotePendingItem, 0, len(pending))
	for _, p := range pending {
		rendered, err := markdown.Render(p.ContentMarkdown)
		if err != nil {
			return nil, fmt.Errorf("server: remote pending: render %s: %w", p.ID, err)
		}
		item := remotePendingItem{
			ID:           p.ID,
			Title:        p.Title,
			Slug:         p.Slug,
			Kind:         p.Kind,
			Excerpt:      p.Excerpt,
			CategoryName: p.CategoryContent.Name,
			AuthorName:   p.AuthorName,
			UpdatedAt:    p.UpdatedAt.In(jst).Format("2006/01/02 15:04"),
			HTML:         remotePreviewHTML(rendered.HTML, cfg),
			LocalStatus:  local[p.ID],
		}
		if includeServerBase {
			at := p.UpdatedAt.UTC()
			item.ServerUpdatedAt = &at
			item.ServerFingerprint = p.fingerprint()
		}
		items = append(items, item)
	}
	return items, nil
}

func fetchRemotePublished(ctx context.Context, cfg remoteConfig, req SyncRequest) (*SyncPublishedResponse, error) {
	req.Action = SyncActionFetchPublished
	var out SyncPublishedResponse
	if err := callRemote(ctx, cfg, req, &out); err != nil {
		return nil, err
	}
	if out.Action != SyncActionFetchPublished || out.Articles == nil {
		return nil, &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable,
			Message: "公開サーバーの応答を読み取れませんでした。URL が SORUS の公開サーバーか確認してください"}
	}
	for _, p := range out.Articles {
		if !p.Kind.Valid() {
			return nil, &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable,
				Message: fmt.Sprintf("公開サーバーの応答を読み取れませんでした（記事 %s の種類がありません）。URL が SORUS の公開サーバーか確認してください", p.ID)}
		}
	}
	return &out, nil
}

// handleRemotePublished は公開サーバーの公開済み記事一覧を limit・offset・q で取得して返す（この PC でゴミ箱へ移した記事は除く）。
func (s *Server) handleRemotePublished(c echo.Context) error {
	lang := string(language(c))
	cfg, err := s.requireRemote(lang, auth.CanSubmitDraft, "remote_action_fetch")
	if err != nil {
		return err
	}
	limit := defaultPublishedLimit
	if raw := strings.TrimSpace(c.QueryParam("limit")); raw != "" {
		n, perr := strconv.Atoi(raw)
		if perr != nil || n <= 0 {
			return echo.NewHTTPError(http.StatusBadRequest, localizedMessage(c, "remote_limit_invalid"))
		}
		limit = min(n, maxPendingArticles)
	}
	offset := 0
	if raw := strings.TrimSpace(c.QueryParam("offset")); raw != "" {
		n, perr := strconv.Atoi(raw)
		if perr != nil || n < 0 {
			return echo.NewHTTPError(http.StatusBadRequest, localizedMessage(c, "remote_offset_invalid"))
		}
		offset = n
	}
	q := strings.TrimSpace(c.QueryParam("q"))
	ctx := c.Request().Context()
	res, err := fetchRemotePublished(ctx, cfg, SyncRequest{Limit: limit, Offset: offset, Query: q})
	if err != nil {
		return remoteFailure(c, err)
	}
	if err := s.dropLocalTrash(ctx, &res.Articles); err != nil {
		return err
	}
	items, err := s.buildRemotePendingItems(ctx, cfg, res.Articles, true)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string]any{
		"count":      len(items),
		"articles":   items,
		"has_more":   res.HasMore,
		"limit":      limit,
		"offset":     offset,
		"q":          q,
		"remote_url": cfg.URL,
	})
}

// handleRemotePublishedImport は公開サーバーの公開済み記事をこの PC に受け取る（無ければ新規作成、あれば上書き確認後に更新）。
func (s *Server) handleRemotePublishedImport(c echo.Context) error {
	id, err := remotePendingID(c)
	if err != nil {
		return err
	}
	lang := string(language(c))
	cfg, err := s.requireRemote(lang, auth.CanSubmitDraft, "remote_action_pull")
	if err != nil {
		return err
	}
	var out SyncPullArticleResponse
	err = callRemote(c.Request().Context(), cfg, SyncRequest{Action: SyncActionPullArticle, ArticleID: id}, &out)
	var re *remoteError
	switch {
	case errors.As(err, &re) && (re.Status == http.StatusNotFound || re.Status == http.StatusConflict):
		return remoteStatusFailure(c, re)
	case err != nil:
		return remoteFailure(c, err)
	case out.Article.ID != id:
		return echo.NewHTTPError(http.StatusBadGateway, i18n.Translate(lang, "remote_error_unreadable"))
	case !s.remoteReadableBy(currentUser(c), cfg, &out.Article):
		return echo.NewHTTPError(http.StatusForbidden, i18n.Translate(lang, "article_err_edit_other_writer"))
	case out.Article.Status != article.StatusPublished:
		return echo.NewHTTPError(http.StatusConflict, i18n.Translate(lang, "remote_local_unimportable", i18n.Translate(lang, "status_"+string(out.Article.Status))))
	}
	local, err := s.localArticle(id)
	if err != nil {
		return err
	}
	if local != nil {
		if local.Status == article.StatusDeleted {
			return checkLocalImportable(lang, local)
		}
		if local.Status == article.StatusPublished && !currentUser(c).HasRole(auth.RoleEditor) {
			return echo.NewHTTPError(http.StatusForbidden, i18n.Translate(lang, "remote_pull_needs_editor"))
		}
		if !remoteFlag(c, "overwrite") {
			return s.remoteImportConfirmResponse(c, local, &out.Article)
		}
		if handled, oerr := s.checkRemoteOverwriteBase(c, cfg, &out.Article, local); oerr != nil || handled {
			return oerr
		}
	}
	return s.pullPublishedRemote(c, cfg, &out.Article, local)
}

// handleRemoteReleaseCheckout は公開サーバー上の記事の編集中チェックアウトを解除し、ローカル記事の印も外す。
// ほかの人の印を外す（force）のは、管理画面の引き継ぎと同じく公開の権限を持つ人だけ（canTakeoverCheckout）。
func (s *Server) handleRemoteReleaseCheckout(c echo.Context) error {
	id, err := remotePendingID(c)
	if err != nil {
		return err
	}
	lang := string(language(c))
	cfg, err := s.requireRemote(lang, auth.CanFetchPending, "remote_action_fetch")
	if err != nil {
		return err
	}
	local, err := s.localArticle(id)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	var out SyncCheckoutResponse
	err = callRemote(ctx, cfg, SyncRequest{
		Action:    SyncActionReleaseCheckout,
		ArticleID: id,
		Force:     canTakeoverCheckout(c, currentUser(c)),
		ClientID:  s.remoteClientID(ctx),
	}, &out)
	if err != nil {
		var re *remoteError
		if errors.As(err, &re) && re.Status == http.StatusNotFound {
			return remoteStatusFailure(c, re)
		}
		return s.remoteSyncFailure(c, err, local)
	}
	if local != nil {
		if cerr := s.articles.ClearCheckout(ctx, id); cerr != nil && !errors.Is(cerr, article.ErrNotFound) {
			return cerr
		}
	}
	// 印を外した記事は「自分の記事」から外れ、元の執筆者の記事に戻る。
	s.noteRemoteCheckout(ctx, id, "", false, time.Time{})
	return c.JSON(http.StatusOK, map[string]any{
		"code":       "remote_checkout_released",
		"message":    i18n.Translate(lang, "remote_checkout_released"),
		"article_id": out.ArticleID,
		"updated_at": out.UpdatedAt,
	})
}

// dropLocalTrash は公開サーバーの一覧 lists から、この PC でゴミ箱へ移した記事を除く。公開サーバーではゴミ箱へ移した記事は
// 一覧に出ないが、ゴミ箱へ移したことをまだ送れていない間（送り直しを待つ間）も、「届いた原稿」・ダッシュボード・公開済みの一覧・
// 変更案の一覧に戻ってこないようにする（ゴミ箱の記事は、この PC のゴミ箱から戻す）。
func (s *Server) dropLocalTrash(ctx context.Context, lists ...*[]SyncPendingArticle) error {
	var all []SyncPendingArticle
	for _, list := range lists {
		all = append(all, *list...)
	}
	local, err := s.localStatuses(ctx, all)
	if err != nil {
		return err
	}
	// 完全削除後はこの PC に記事の行が無いので、未送信の記録でも判定する。
	dirty := s.remoteDirtyArticles()
	for _, list := range lists {
		*list = slices.DeleteFunc(*list, func(p SyncPendingArticle) bool {
			return local[p.ID] == article.StatusDeleted || dirty[p.ID].pendingRemoval()
		})
	}
	return nil
}

// localStatuses は pending と同じ ID のローカルの記事の状態を返す。
func (s *Server) localStatuses(ctx context.Context, pending []SyncPendingArticle) (map[string]article.Status, error) {
	statuses := make(map[string]article.Status, len(pending))
	if len(pending) == 0 {
		return statuses, nil
	}
	ids := make([]string, len(pending))
	for i, p := range pending {
		ids[i] = p.ID
	}
	q, args, err := sqlx.In(`SELECT id, status FROM articles WHERE id IN (?)`, ids)
	if err != nil {
		return nil, fmt.Errorf("server: remote pending: %w", err)
	}
	var rows []struct {
		ID     string         `db:"id"`
		Status article.Status `db:"status"`
	}
	if err := s.db.SelectContext(ctx, &rows, s.db.Rebind(q), args...); err != nil {
		return nil, fmt.Errorf("server: remote pending: %w", err)
	}
	for _, r := range rows {
		statuses[r.ID] = r.Status
	}
	return statuses, nil
}

// remotePendingID は URL の記事 ID を検査する。公開サーバーと同じ形式だけを受け付ける。
func remotePendingID(c echo.Context) (string, error) {
	id := c.Param("id")
	if !syncArticleIDPattern.MatchString(id) {
		return "", echo.NewHTTPError(http.StatusBadRequest, i18n.Translate(string(language(c)), "remote_sync_article_invalid"))
	}
	return id, nil
}

// findRemotePending は公開サーバーの校閲待ちと作成中の下書きから記事 id を探す。無ければ 404 を返す。
// 下書きの記事は Status が draft（下書きを返さない古い公開サーバーでは校閲待ちだけを探す）。
func (s *Server) findRemotePending(c echo.Context, cfg remoteConfig, id string) (*SyncPendingArticle, error) {
	queue, err := fetchRemoteQueue(c.Request().Context(), cfg)
	if err != nil {
		return nil, remoteFailure(c, err)
	}
	for _, list := range [][]SyncPendingArticle{queue.Articles, queue.Drafts} {
		if i := slices.IndexFunc(list, func(p SyncPendingArticle) bool { return p.ID == id }); i >= 0 {
			return &list[i], nil
		}
	}
	return nil, echo.NewHTTPError(http.StatusNotFound, i18n.Translate(string(language(c)), "remote_pending_missing"))
}

// remotePendingIsDraft は公開サーバーの記事 p が作成中の下書きか（校閲待ちでないか）を返す。
func remotePendingIsDraft(p *SyncPendingArticle) bool { return p.Status == article.StatusDraft }

// overwriteConfirmReason は「届いた原稿」の上書き確認の理由。履歴に残るのはタイトル・本文だけで、
// ほかに違う項目は戻せないことを、食い違いの画面（data-pull-history・data-pull-lost）と同じ文言で伝える。
func overwriteConfirmReason(lang string, textChanged bool, fields []conflictField) string {
	reason := i18n.Translate(lang, "remote_overwrite_confirm")
	if textChanged {
		reason += i18n.Translate(lang, "remote_overwrite_history")
	}
	if len(fields) > 0 {
		names := make([]string, 0, len(fields))
		for _, f := range fields {
			names = append(names, f.Label)
		}
		reason += fmt.Sprintf(i18n.Translate(lang, "remote_overwrite_lost"), strings.Join(names, overwriteFieldSep(lang)))
	}
	return reason
}

// overwriteFieldSep は確認文で違う項目を並べるときの区切り。食い違いの画面（data-list-sep）と同じ。
func overwriteFieldSep(lang string) string {
	if lang == string(i18n.EN) {
		return ", "
	}
	return "、"
}

// handleRemotePreview は公開サーバーの校閲待ちの記事を取り込まずに、「届いた原稿」で見せる形（manuscriptPreview）で
// 返す。ローカルに同じ記事があれば、その差分と上書きの確認を付ける。
// 本文の画像は公開サーバーのものを PC を通して見せる（remotePreviewHTML）。
func (s *Server) handleRemotePreview(c echo.Context) error {
	id, err := remotePendingID(c)
	if err != nil {
		return err
	}
	cfg, err := s.requireRemote(string(language(c)), auth.CanFetchPending, "remote_action_fetch")
	if err != nil {
		return err
	}
	p, err := s.findRemotePending(c, cfg, id)
	if err != nil {
		return err
	}
	previewLang := string(language(c))
	if p.TranslationGroupID != "" && !syncArticleIDPattern.MatchString(p.TranslationGroupID) {
		return echo.NewHTTPError(http.StatusBadRequest, i18n.Translate(previewLang, "remote_sync_article_invalid"))
	}
	if p.SourceArticleID != "" && !syncArticleIDPattern.MatchString(p.SourceArticleID) {
		return echo.NewHTTPError(http.StatusBadRequest, i18n.Translate(previewLang, "remote_sync_article_invalid"))
	}
	existing, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		existing = nil
	} else if err != nil {
		return err
	} else if err := checkLocalImportable(previewLang, existing); err != nil {
		return err
	}
	pv, err := s.buildManuscriptPreview(c, cfg, p, existing)
	if err != nil {
		return err
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, pv)
}

// manuscriptDiffFields は「届いた原稿」のプレビューで、タイトル・本文のほかに違う wire 項目を conflictView と
// 同じ走査で並べる。日時は値で比べてから表示用にする。
func (s *Server) manuscriptDiffFields(c echo.Context, local *article.Article, remote *SyncPendingArticle) ([]conflictField, error) {
	lang := string(language(c))
	l, err := s.remoteSyncArticle(c.Request().Context(), local)
	if err != nil {
		return nil, err
	}
	r := remote.SyncArticle
	var fields []conflictField
	left, right := reflect.ValueOf(l), reflect.ValueOf(r)
	for i := 0; i < left.NumField(); i++ {
		key := left.Type().Field(i).Tag.Get("label")
		if key == "" {
			continue
		}
		lv, rv := left.Field(i).Interface(), right.Field(i).Interface()
		if key == "published" {
			if equalSyncDate(l.PublishedAt, r.PublishedAt) {
				continue
			}
		} else if reflect.DeepEqual(lv, rv) {
			continue
		}
		x, err := s.conflictFieldText(c, lang, key, lv, remote.CategoryContent)
		if err != nil {
			return nil, err
		}
		y, err := s.conflictFieldText(c, lang, key, rv, remote.CategoryContent)
		if err != nil {
			return nil, err
		}
		fields = append(fields, conflictField{Label: i18n.Translate(lang, "remote_conflict_field_"+key), Local: x, Server: y})
	}
	return fields, nil
}

// buildManuscriptPreview は公開サーバーの記事 p を「届いた原稿」のプレビューにする。existing があれば
// 差分（タイトル・本文と wire 項目の Fields）と表示した版を付ける。
func (s *Server) buildManuscriptPreview(c echo.Context, cfg remoteConfig, p *SyncPendingArticle, existing *article.Article) (manuscriptPreview, error) {
	rendered, err := markdown.Render(p.ContentMarkdown)
	if err != nil {
		return manuscriptPreview{}, fmt.Errorf("server: remote preview: %w", err)
	}
	pv := manuscriptPreview{
		Title:             p.Title,
		Kind:              p.Kind,
		Category:          p.CategoryContent.Name,
		AuthorName:        p.AuthorName,
		AuthorNote:        localizedMessage(c, "remote_receive_note_new"),
		CreatedAt:         p.UpdatedAt.In(jst).Format("2006/01/02 15:04"),
		Images:            len(referencedImageHashes(p.ContentMarkdown)),
		HTML:              remotePreviewHTML(rendered.HTML, cfg),
		ServerUpdatedAt:   p.UpdatedAt,
		ServerFingerprint: p.fingerprint(),
	}
	if pv.Kind == "" {
		pv.Kind = article.KindPost
	}
	if existing != nil {
		lang := string(language(c))
		pv.AuthorNote = i18n.Translate(lang, "remote_receive_note_existing")
		fields, ferr := s.manuscriptDiffFields(c, existing, p)
		if ferr != nil {
			return manuscriptPreview{}, ferr
		}
		pv.Existing = existingView(existing, p.Title, p.ContentMarkdown, fields, lang, s.now())
	}
	return pv, nil
}

// handleRemoteImport は公開サーバーの校閲待ちの記事・作成中の下書きを、同じ ID・同じ状態（校閲待ちは校閲待ち、
// 下書きは下書き）の記事としてローカルに取り込み、参照している画像をダウンロードする。ローカルで推敲してから提出し直し、
// 承認して公開できるようにする。取り込む前に公開サーバーの記事にこの PC で編集中の印（checkout）を付け、ほかの人の印が
// あれば何も変えずに 409（code: checked_out、need_force）を返す。force=1（「引き継ぐ」）ならその印を引き継ぐ。
// 取り込んだ版の公開サーバーの更新日時は、次の提出の base_updated_at として記事に残す。
//
// ローカルに同じ記事があれば、内容が一致する場合は同期の記録だけを更新して編集画面を返す。
// 内容が違う場合は、下書き・校閲待ちで他の人が編集中でなく、プレビューで差分を見て overwrite=1
// （「上書きして受け取る」）を送った場合に限り上書きする（変更前はリビジョンに残る）。overwrite=1 が無ければ
// 何も変えずに 409 を返す。画像のダウンロードには時間がかかるため、その後に編集ロックを獲得してから記事の状態を
// 確かめ直して保存する。ローカルに無かった記事は作成だけを行い、ダウンロードの間に同じ ID の記事が作成されていれば
// 上書きせずに 409 を返す。
func (s *Server) handleRemoteImport(c echo.Context) error {
	return s.importRemote(c, remoteFlag(c, "overwrite"))
}

// handleRemotePullLatest は、違いの画面で「サーバー版を取り込む」を選んだときに、公開サーバーの今の記事で
// この PC の記事を置き換える（表示した版が変わっていれば最新の差分を返す）。編集画面からの check=1 は比較だけを行う。
// 書き手（writer のトークン）も使えるよう、記事1件の取得
// （pull_article）で読む。下書き・校閲待ちは取り込みと同じ（overwrite=1 の importRemoteArticle）、公開中・予約中の記事は
// （編集者以上の招待だけが読める）、この PC の記事を公開サーバーの記事全体で置き換える（replaceLocalWithRemote）。公開サーバーの「編集中」の印は編集者以上の操作のため、書き手のトークンでは付けない。
func (s *Server) handleRemotePullLatest(c echo.Context) error {
	id, err := remotePendingID(c)
	if err != nil {
		return err
	}
	cfg, err := s.requireRemote(string(language(c)), auth.CanSubmitDraft, "remote_action_pull")
	if err != nil {
		return err
	}
	check := remoteFlag(c, "check")
	user := currentUser(c)
	ctx := c.Request().Context()
	local, err := s.localArticle(id)
	if err != nil {
		return err
	}
	if check && (local == nil || local.Status == article.StatusDeleted || local.IsCheckedOut(s.now())) {
		return c.NoContent(http.StatusNoContent)
	}
	if local != nil && !requiresPublisher(local.Status) {
		if err := requireArticleAccess(user, local, false); err != nil {
			return err
		}
	}
	if check {
		info, err := s.locker.Check(ctx, id, user.ID)
		if err != nil {
			return err
		}
		if info.IsLocked && !info.IsOwnLock {
			return c.NoContent(http.StatusNoContent)
		}
		ctx = context.WithValue(ctx, remoteRetryKey{}, remoteRetryPolicy{Retries: 0})
	}
	var out SyncPullArticleResponse
	err = callRemote(ctx, cfg, SyncRequest{Action: SyncActionPullArticle, ArticleID: id}, &out)
	var re *remoteError
	lang := string(language(c))
	switch {
	case check && remoteNotReadable(err):
		// 公開サーバーにこの PC が受け取れる記事が無い（この PC だけの記事、書き手には読めないほかの人の公開前の記事）。
		// 確かめる更新は無いため、通信の失敗にせず静かに終える。
		return c.NoContent(http.StatusNoContent)
	case errors.As(err, &re) && (re.Status == http.StatusNotFound || re.Status == http.StatusConflict):
		return remoteStatusFailure(c, re)
	case check && re != nil:
		c.Logger().Debugf("remote update check: %v", re)
		return remoteGatewayFailure(c, re)
	case err != nil:
		return remoteFailure(c, err)
	case out.Article.ID != id:
		return echo.NewHTTPError(http.StatusBadGateway, i18n.Translate(lang, "remote_error_unreadable"))
	case !s.remoteReadableBy(user, cfg, &out.Article):
		// 招待が編集者以上でも、この PC の書き手には、公開サーバーが書き手の招待に断る記事（403）と同じに扱う。
		if check {
			return c.NoContent(http.StatusNoContent)
		}
		return echo.NewHTTPError(http.StatusForbidden, i18n.Translate(lang, "article_err_edit_other_writer"))
	}
	published := out.Article.Status == article.StatusPublished || local != nil && local.Status == article.StatusPublished
	if published && !user.HasRole(auth.RoleEditor) {
		return echo.NewHTTPError(http.StatusForbidden, i18n.Translate(lang, "remote_pull_needs_editor"))
	}
	remoteFingerprint := out.Article.fingerprint()
	if check && local.RemoteFingerprint == remoteFingerprint {
		return c.NoContent(http.StatusNoContent)
	}
	base, err := remoteBaseUpdatedAt(c, nil)
	if err != nil {
		return err
	}
	params := remoteParams(c)
	fingerprint, localVersion := params["base_fingerprint"], params["base_local_version"]
	if check || base == nil || !base.Equal(out.Article.UpdatedAt) || fingerprint != "" && fingerprint != remoteFingerprint ||
		localVersion != "" && (local == nil || localVersion != strconv.FormatInt(local.Version, 10)) {
		diff, err := s.conflictView(c, SyncConflictResponse{Article: out.Article.SyncArticle, Category: out.Article.CategoryContent, ServerUpdatedAt: out.Article.UpdatedAt, ServerAuthorName: out.Article.AuthorName}, local)
		if err != nil {
			return err
		}
		if check && !diff.Changed {
			return c.NoContent(http.StatusNoContent)
		}
		return c.JSON(http.StatusConflict, diff)
	}
	if published {
		return s.pullPublishedRemote(c, cfg, &out.Article, local)
	}
	canFetch := false
	if info, err := parseRemoteToken(cfg.Token, s.now()); err == nil {
		canFetch = auth.CanFetchPending(info.Role)
	}
	return s.importRemoteArticle(c, cfg, &out.Article, true, canFetch, local)
}

// pullPublishedRemote は、公開サーバーで公開中・予約中の記事 p で、この PC の同じ記事を置き換える（食い違いの画面の
// 「サーバー版を取り込む」）。公開中・予約中の記事をこの PC で書き換えるのは公開の操作のため、招待の役割（公開サーバーが
// 確かめる）に加えて、この PC の利用者にも編集者以上を求め、書き手なら 403 を返す。この PC に記事が無ければ 404、ほかの人が
// この PC で編集中・取り込む間に保存されたら 409 を返す。取り込んだら、その記事の添付資料の取り込みをバックグラウンドで始める
// （SyncAttachmentsFromRemote。続けて開く編集画面が終わりを待つ）。
func (s *Server) pullPublishedRemote(c echo.Context, cfg remoteConfig, p *SyncPendingArticle, local *article.Article) error {
	lang := string(language(c))
	if local != nil && local.Status == article.StatusDeleted {
		return echo.NewHTTPError(http.StatusNotFound, i18n.Translate(lang, "remote_pulled_missing"))
	}
	created := local == nil
	if created {
		ctx := c.Request().Context()
		s.downloadRemoteImages(ctx, cfg, p.ContentMarkdown+"\n"+p.imageURL())
		err := s.receiveArticle(ctx, p, nil, currentUser(c).ID, "公開サーバーから取り込み", nil)
		if errors.Is(err, article.ErrExists) || errors.Is(err, article.ErrChanged) {
			return echo.NewHTTPError(http.StatusConflict, i18n.Translate(lang, "remote_pulled_raced"))
		}
		if err != nil {
			return err
		}
		s.reindexArticle(c, p.ID)
		s.trackScheduled(c, p.ID)
	} else {
		err := s.replaceLocalWithRemote(c, cfg, p, local, nil, "公開サーバーから取り込み")
		if errors.Is(err, article.ErrChanged) {
			return echo.NewHTTPError(http.StatusConflict, i18n.Translate(lang, "remote_pulled_raced"))
		}
		if err != nil {
			return err
		}
	}
	s.startRemoteAttachments(cfg, p.ID, currentUser(c).ID, false)
	return c.JSON(http.StatusOK, map[string]any{
		"code":     "remote_pulled",
		"message":  i18n.Translate(lang, "remote_pulled"),
		"created":  created,
		"id":       p.ID,
		"status":   p.Status,
		"edit_url": "/admin/articles/" + url.PathEscape(p.ID) + "/edit",
	})
}

func (s *Server) importRemote(c echo.Context, overwrite bool) error {
	id, err := remotePendingID(c)
	if err != nil {
		return err
	}
	cfg, err := s.requireRemote(string(language(c)), auth.CanFetchPending, "remote_action_fetch")
	if err != nil {
		return err
	}
	p, err := s.findRemotePending(c, cfg, id)
	if err != nil {
		return err
	}
	return s.importRemoteArticle(c, cfg, p, overwrite, true, nil)
}

// verifyRemoteImport は公開サーバーの記事 p をこの PC に取り込めるかを、画像をダウンロードする前に確かめる
// （importRemoteArticle の確認）。取り込めればこの PC の同じ記事 a を返し、無ければ created（a は nil）を返す。
// p の ID などの形式が正しくない、p やこの PC の記事が下書き・校閲待ちでない、ほかの人がローカルで編集中なら断る。
func (s *Server) verifyRemoteImport(c echo.Context, p *SyncPendingArticle) (a *article.Article, created bool, err error) {
	lang := string(language(c))
	if !syncArticleIDPattern.MatchString(p.ID) {
		return nil, false, echo.NewHTTPError(http.StatusBadGateway, i18n.Translate(lang, "remote_sync_article_invalid"))
	}
	if p.Status != "" && p.Status != article.StatusDraft && p.Status != article.StatusReview {
		return nil, false, echo.NewHTTPError(http.StatusConflict, i18n.Translate(lang, "remote_import_unimportable", i18n.Translate(lang, "status_"+string(p.Status))))
	}
	if p.TranslationGroupID != "" && !syncArticleIDPattern.MatchString(p.TranslationGroupID) {
		return nil, false, echo.NewHTTPError(http.StatusBadRequest, i18n.Translate(lang, "remote_sync_article_invalid"))
	}
	if p.SourceArticleID != "" && !syncArticleIDPattern.MatchString(p.SourceArticleID) {
		return nil, false, echo.NewHTTPError(http.StatusBadRequest, i18n.Translate(lang, "remote_sync_article_invalid"))
	}
	a, err = s.articles.GetByID(p.ID)
	if errors.Is(err, article.ErrNotFound) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	if err := checkLocalImportable(lang, a); err != nil {
		return nil, false, err
	}
	info, err := s.locker.Check(c.Request().Context(), p.ID, currentUser(c).ID)
	if err != nil {
		return nil, false, err
	}
	if info.IsLocked && !info.IsOwnLock {
		return nil, false, echo.NewHTTPError(http.StatusConflict, i18n.Translate(lang, "remote_local_locked", info.UserName))
	}
	return a, false, nil
}

func (s *Server) remoteImportConfirmResponse(c echo.Context, a *article.Article, p *SyncPendingArticle) error {
	fields, ferr := s.manuscriptDiffFields(c, a, p)
	if ferr != nil {
		return ferr
	}
	lang := string(language(c))
	textChanged := a.Title != p.Title || a.ContentMarkdown != p.ContentMarkdown
	return c.JSON(http.StatusConflict, map[string]any{
		"code":         "remote_import_confirm",
		"message":      i18n.Translate(lang, "remote_import_confirm", overwriteConfirmReason(lang, textChanged, fields)),
		"need_confirm": true,
	})
}

func (s *Server) checkRemoteOverwriteBase(c echo.Context, cfg remoteConfig, p *SyncPendingArticle, a *article.Article) (bool, error) {
	lang := string(language(c))
	// 上書きは、表示で確かめた版（更新日時と指紋の両方）を必ず送る。版が無ければ画面を開き直してもらう。
	baseStr := strings.TrimSpace(remoteParams(c)["base_updated_at"])
	fp := strings.TrimSpace(remoteParams(c)["base_fingerprint"])
	if baseStr == "" || fp == "" {
		return false, echo.NewHTTPError(http.StatusBadRequest, i18n.Translate(lang, "remote_base_required"))
	}
	base, perr := time.Parse(time.RFC3339Nano, baseStr)
	if perr != nil {
		return false, echo.NewHTTPError(http.StatusBadRequest, i18n.Translate(lang, "remote_base_invalid"))
	}
	if !base.UTC().Equal(p.UpdatedAt) || fp != p.fingerprint() {
		pv, verr := s.buildManuscriptPreview(c, cfg, p, a)
		if verr != nil {
			return false, verr
		}
		return true, c.JSON(http.StatusConflict, map[string]any{
			"code":         "remote_import_stale",
			"message":      i18n.Translate(lang, "remote_import_stale"),
			"need_confirm": true,
			"preview":      pv,
		})
	}
	return false, nil
}

// importRemoteArticle は公開サーバーの記事 p をこの PC に取り込む。checkout なら公開サーバーに編集中の印を付ける。
// 上書きは表示した版（base_updated_at・base_fingerprint）を確かめ、公開サーバーで変わっていれば最新の差分を返す。
// 取り込んだら、その記事の添付資料の取り込みをバックグラウンドで始める（SyncAttachmentsFromRemote）。
func (s *Server) importRemoteArticle(c echo.Context, cfg remoteConfig, p *SyncPendingArticle, overwrite, checkout bool, compared *article.Article) error {
	// 取り込めない記事なら、画像をダウンロードする前に断る。
	a, created, err := s.verifyRemoteImport(c, p)
	if err != nil {
		return err
	}
	lang := string(language(c))
	ctx := c.Request().Context()
	identical := false
	if compared != nil && (created || a.Version != compared.Version) {
		return echo.NewHTTPError(http.StatusConflict, i18n.Translate(lang, "remote_import_changed"))
	}
	if !created && !overwrite {
		local, err := s.remoteSyncArticle(ctx, a)
		if err != nil {
			return err
		}
		identical = local.fingerprint() == p.fingerprint()
		if !identical {
			return s.remoteImportConfirmResponse(c, a, p)
		}
	}
	if !created && overwrite {
		if handled, oerr := s.checkRemoteOverwriteBase(c, cfg, p, a); oerr != nil || handled {
			return oerr
		}
	}
	id := p.ID
	user := currentUser(c)

	// 公開サーバーに「この PC で編集中」の印を付ける。ほかの人が編集中なら、引き継ぐ（force=1。公開の権限を持つ人だけ）まで取り込まない。
	imported := false
	if checkout {
		if err := s.checkoutRemote(ctx, cfg, id, canTakeoverCheckout(c, user)); err != nil {
			return s.remoteSyncFailure(c, err, a)
		}
		defer func() {
			if !imported {
				s.releaseRemoteCheckout(c, cfg, id)
			}
		}()
	}

	var saved, failed int
	if !identical {
		saved, failed = s.downloadRemoteImages(ctx, cfg, p.ContentMarkdown+"\n"+p.imageURL())
	}
	if !created {
		release, err := s.lockForSync(ctx, id, user.ID)
		if err != nil {
			return err
		}
		// 保存はロックの列を書き換えないため、取得したロックは古い値で巻き戻らない（article.Service.Save）。
		defer release()
	}
	if identical {
		err = s.refreshMatchingRemoteReceipt(ctx, p, a, user.ID)
	} else {
		err = s.receiveArticle(ctx, p, a, user.ID, "公開サーバーから取り込み", nil)
	}
	if err != nil {
		if errors.Is(err, article.ErrExists) || errors.Is(err, article.ErrChanged) {
			return echo.NewHTTPError(http.StatusConflict, i18n.Translate(lang, "remote_import_changed"))
		}
		return err
	}
	if !identical {
		s.reindexArticle(c, id)
		s.trackScheduled(c, id)
	}
	imported = true
	if checkout && s.loadRemoteConfig() == cfg {
		// 編集中の印を付けた（引き継いだ）記事は、この利用者の「自分の記事」に並べる。
		s.noteRemoteCheckout(ctx, id, user.ID, true, s.now())
	}
	s.startRemoteAttachments(cfg, id, user.ID, false)

	code := "remote_imported"
	if p.Status == article.StatusDraft {
		code = "remote_imported_draft"
	}
	msg := i18n.Translate(lang, code)
	if failed > 0 {
		msg += i18n.Translate(lang, "remote_import_images_failed", failed)
	}
	return c.JSON(http.StatusOK, map[string]any{
		"code":              code,
		"message":           msg,
		"created":           created,
		"id":                p.ID,
		"status":            p.Status,
		"edit_url":          "/admin/articles/" + url.PathEscape(p.ID) + "/edit",
		"images_saved":      saved,
		"images_failed":     failed,
		"remote_author":     p.AuthorName,
		"remote_updated_at": p.UpdatedAt,
	})
}

// checkLocalImportable は公開サーバーの記事でローカルの記事 a を上書きできるか（下書き・校閲待ちか）を確かめる。
// 文言は lang の言葉にする。
func checkLocalImportable(lang string, a *article.Article) error {
	if a.Status != article.StatusDraft && a.Status != article.StatusReview {
		return echo.NewHTTPError(http.StatusConflict, i18n.Translate(lang, "remote_local_unimportable", i18n.Translate(lang, "status_"+string(a.Status))))
	}
	return nil
}

// downloadRemoteImages は text が参照する画像を、サイズ違いも含めて公開サーバーの /uploads/ からダウンロードし、
// UploadDir に同じ名前で保存する。既にある画像は取得しない。本文が直接参照しているファイルを取得・保存できなかった
// 数を failed に数える（サイズ違いのファイルが無いことはエラーにしない）。
func (s *Server) downloadRemoteImages(ctx context.Context, cfg remoteConfig, text string) (saved, failed int) {
	referenced := remoteImageRefPattern.FindAllString(text, -1)
	if err := os.MkdirAll(s.cfg.UploadDir, 0o755); err != nil {
		return 0, len(referenced)
	}
	attempts := 0
	for _, hash := range referencedImageHashes(text) {
		for _, variant := range remoteImageVariants {
			name := hash + "-" + variant + ".webp"
			dst := filepath.Join(s.cfg.UploadDir, name)
			if _, err := os.Stat(dst); err == nil {
				continue
			}
			isReferenced := slices.Contains(referenced, UploadURLPrefix+name)
			if attempts >= maxSyncImages {
				if isReferenced {
					failed++
				}
				continue
			}
			attempts++
			err := s.downloadRemoteImage(ctx, cfg, name, dst)
			switch {
			case err == nil:
				saved++
			case errors.Is(err, fs.ErrExist):
			case isReferenced:
				failed++
			}
		}
	}
	return saved, failed
}

func (s *Server) downloadRemoteImage(ctx context.Context, cfg remoteConfig, name, dst string) error {
	data, err := s.fetchRemoteImage(ctx, cfg, name)
	if err != nil {
		return err
	}
	return writeFileExclusive(dst, data)
}

// handleRemotePublish は公開サーバーの校閲待ちの記事を承認して公開する。この PC に同じ記事があれば、取り込んだときの
// 公開サーバーの更新日時を base_updated_at として送り、その後に公開サーバーで変わっていれば差分付きの 409 を返す。
func (s *Server) handleRemotePublish(c echo.Context) error {
	id, err := remotePendingID(c)
	if err != nil {
		return err
	}
	cfg, err := s.requireRemote(string(language(c)), auth.CanPublish, "remote_action_publish")
	if err != nil {
		return err
	}
	local, err := s.localArticle(id)
	if err != nil {
		return err
	}
	var out SyncPublishResponse
	req := SyncRequest{Action: SyncActionPublishArticle, ArticleID: id}
	if err := s.sendTrackedRemoteArticleAction(c, cfg, local, req, &out); err != nil {
		return s.remoteSyncFailure(c, err, local)
	}
	lang := string(language(c))
	note := s.refreshAfterPartial(c, cfg, local, out.Article, nil)
	s.rememberRemoteSite(cfg, out.ExternalSite)
	publicURL := ""
	if !s.externalSite() && !out.ExternalSite {
		// 公開サーバーに BaseURL が無いと URL はサイトルートからのパスになるため、設定中の URL を補う。
		publicURL = out.Article.URL
		if strings.HasPrefix(publicURL, "/") {
			publicURL = cfg.URL + publicURL
		}
	}
	return c.JSON(http.StatusOK, map[string]any{
		"code":    "remote_approved",
		"message": i18n.Translate(lang, "remote_approved") + note,
		"article": out.Article,
		"url":     publicURL,
	})
}

// --- 予約公開 ---
//
// 公開サーバーで予約した記事は、公開サーバーに状態「公開」と未来の公開日時として保存され、その時刻から読者に見え始める。
// 公開サーバーは読者が来るたびに時刻で絞るため、この PC の sorus を閉じていても予定どおり公開される。
//
// PC と公開サーバーは同じ版で動かす（同期 API が版を確かめる。checkSyncVersion）ため、予約に対応しているかは
// 問い合わせない。予約の要求が断られたときは通常のエラーとして止め、即時公開（publish_article）に切り替えない。

// remoteScheduleDefaultMargin は日時の入力欄の初期値（次の正時）を、今からこれより近くにしない間隔。
const remoteScheduleDefaultMargin = 5 * time.Minute

// remoteConnectionKey は接続先（同期 API の URL とトークン）を表す鍵。接続先ごとに覚える結果（公開サーバーの読者の数字。
// analytics_remote.go）を、別の公開サーバーやトークンで使い回さないために使う。トークンをそのまま鍵にしないようハッシュにする。
func remoteConnectionKey(cfg remoteConfig) string {
	sum := sha256.Sum256([]byte(cfg.endpoint() + "\n" + cfg.Token))
	return hex.EncodeToString(sum[:])
}

// rememberRemoteSite は、同期応答で確認できた外部表示を記事リンクの抑止にだけ使う。
// 未反映の設定を上書きしたり、ほかの接続で受け取った URL を使ったりしない。
func (s *Server) rememberRemoteSite(cfg remoteConfig, external bool) {
	key := remoteConnectionKey(cfg)
	s.remoteSync.mu.Lock()
	defer s.remoteSync.mu.Unlock()
	if external {
		s.remoteSync.externalSiteKey = key
	} else if s.remoteSync.externalSiteKey == key {
		s.remoteSync.externalSiteKey = ""
	}
}

// externalArticleSite は PC と公開サーバーのどちらかが外部表示なら true。
// 記事ごとの URL 規則は外部サイトが決めるため、SORUS のパスを案内しない。
func (s *Server) externalArticleSite() bool {
	if s.externalSite() {
		return true
	}
	s.remoteSync.mu.Lock()
	key := s.remoteSync.externalSiteKey
	s.remoteSync.mu.Unlock()
	return key != "" && s.remotePublishActive() && key == remoteConnectionKey(s.loadRemoteConfig())
}

// remoteScheduleView は「日時を決めて予約」の選択肢を出すかと、日時の入力欄の値。
type remoteScheduleView struct {
	// Available は予約の選択肢を出すか（トークンに公開の権限がある）。
	Available bool `json:"available"`
	// Default・Min は日時の入力欄（datetime-local、サイトのタイムゾーン Server.timeLocation）の初期値と最小値。初期値は次の正時。
	Default string `json:"default,omitempty"`
	Min     string `json:"min,omitempty"`
}

// remoteScheduleViewFor は接続先 cfg で予約の選択肢を出すかを決める。トークンが読めない・期限切れ・公開の権限が無ければ
// 何も出さない。日時の入力欄の値は、記事の予約と同じくサイトのタイムゾーン（timeLocation）で出す。
func (s *Server) remoteScheduleViewFor(cfg remoteConfig) remoteScheduleView {
	info, err := parseRemoteToken(cfg.Token, s.now())
	if err != nil || info.Expired || !auth.CanPublish(info.Role) {
		return remoteScheduleView{}
	}
	now, loc := s.now(), s.timeLocation()
	return remoteScheduleView{
		Available: true,
		Default:   defaultScheduleAt(now, loc).In(loc).Format(datetimeLocalLayout),
		// 選べる最小の日時は、記事の予約の入力欄と同じ規則（今から MinScheduleLead 以上先。分単位に切り上げ）で決める。
		Min: minScheduleAt(now, loc),
	}
}

// remoteSchedulePicker は「日時を決めて予約」の入力欄（remote_sync_modal.html の remote_schedule_picker）に渡すデータ。
type remoteSchedulePicker struct {
	Page page
	// ID・Title は予約する公開サーバーの記事。空なら、ブラウザ（remote_sync.js）が入力欄を複製して後から入れる。
	ID    string
	Title string
	// Default・Min は日時の入力欄の初期値と最小値（remoteScheduleView）。空ならブラウザが後から入れる。
	Default string
	Min     string
	// Reload は予約できたら画面を読み込み直すか（サーバーで描いた一覧の画面）。
	Reload bool
	// ServerUpdatedAt は一覧取得時の公開サーバーの更新日時（RFC3339Nano）。空ならブラウザが後から入れる。
	ServerUpdatedAt string
}

// SchedulePicker はテンプレートから remote_schedule_picker に渡すデータを作る。
func (p page) SchedulePicker(id, title, def, min string, reload bool, serverUpdatedAt ...time.Time) remoteSchedulePicker {
	var base string
	if len(serverUpdatedAt) > 0 && !serverUpdatedAt[0].IsZero() {
		base = serverUpdatedAt[0].UTC().Format(time.RFC3339Nano)
	}
	return remoteSchedulePicker{Page: p, ID: id, Title: title, Default: def, Min: min, Reload: reload, ServerUpdatedAt: base}
}

// defaultScheduleAt は日時の入力欄の初期値。now から remoteScheduleDefaultMargin 以上先の、サイトのタイムゾーン loc で
// 最も近い正時（UTC との差が時間単位でないタイムゾーンでも、loc の正時にそろえる）。
func defaultScheduleAt(now time.Time, loc *time.Location) time.Time {
	t := now.Add(remoteScheduleDefaultMargin).In(loc)
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), 0, 0, 0, loc).Add(time.Hour).UTC()
}

// scheduleTimeText は予約の日時を、記事の予約と同じサイトのタイムゾーン loc で「11月3日 9:00」（英語では「Nov 3, 9:00」）の
// 形にする。now と年が違えば年も付ける。
func scheduleTimeText(lang i18n.Lang, loc *time.Location, t, now time.Time) string {
	t, now = t.In(loc), now.In(loc)
	if lang == i18n.EN {
		date := fmt.Sprintf("%s %d", t.Month().String()[:3], t.Day())
		if t.Year() != now.Year() {
			date += fmt.Sprintf(", %d", t.Year())
		}
		return fmt.Sprintf("%s, %d:%02d", date, t.Hour(), t.Minute())
	}
	date := fmt.Sprintf("%d月%d日", int(t.Month()), t.Day())
	if t.Year() != now.Year() {
		date = fmt.Sprintf("%d年", t.Year()) + date
	}
	return fmt.Sprintf("%s %d:%02d", date, t.Hour(), t.Minute())
}

// remoteScheduledItem は公開サーバーで予約中の記事1件の表示用データ。
type remoteScheduledItem struct {
	ID           string       `json:"id"`
	Title        string       `json:"title"`
	Kind         article.Kind `json:"kind"`
	AuthorName   string       `json:"author_name"`
	CategoryName string       `json:"category_name"`
	// PublishAt は予約した公開日時。Label は「予約: 11月3日 9:00」の表示。
	PublishAt time.Time `json:"publish_at"`
	Label     string    `json:"label"`
	// UnscheduleConfirm は「予約を取り消す」を押したときの確認の文。
	UnscheduleConfirm string `json:"unschedule_confirm"`
	// ServerUpdatedAt は一覧取得時の公開サーバーの更新日時（unschedule の base_updated_at 用）。
	ServerUpdatedAt *time.Time `json:"server_updated_at,omitempty"`
}

// remoteScheduledItems は fetch_pending の予約中の記事を表示用にする。公開日時はサイトのタイムゾーンで出す。公開日時の無い
// 記事は除き、常に配列（空なら空配列）を返す。
func (s *Server) remoteScheduledItems(lang i18n.Lang, scheduled []SyncPendingArticle) []remoteScheduledItem {
	now, loc := s.now(), s.timeLocation()
	items := make([]remoteScheduledItem, 0, len(scheduled))
	for _, p := range scheduled {
		if p.PublishedAt == nil {
			continue
		}
		var serverUpdatedAt *time.Time
		if !p.UpdatedAt.IsZero() {
			at := p.UpdatedAt.UTC()
			serverUpdatedAt = &at
		}
		items = append(items, remoteScheduledItem{
			ID:                p.ID,
			Title:             p.Title,
			Kind:              p.Kind,
			AuthorName:        p.AuthorName,
			CategoryName:      p.CategoryContent.Name,
			PublishAt:         p.PublishedAt.UTC(),
			Label:             i18n.Translate(string(lang), "remote_scheduled_label", scheduleTimeText(lang, loc, *p.PublishedAt, now)),
			UnscheduleConfirm: i18n.Translate(string(lang), "remote_unschedule_confirm", p.Title),
			ServerUpdatedAt:   serverUpdatedAt,
		})
	}
	return items
}

// handleRemoteSchedule は公開サーバーの校閲待ちの記事を承認し、publish_at（datetime-local、サイトのタイムゾーン）に公開する予約にする。
// 日時は UTC にして schedule_article で送る。断られたときは即時公開（publish_article）に切り替えず、通常のエラーとして止める。
func (s *Server) handleRemoteSchedule(c echo.Context) error {
	id, err := remotePendingID(c)
	if err != nil {
		return err
	}
	cfg, err := s.requireRemote(string(language(c)), auth.CanPublish, "remote_action_schedule")
	if err != nil {
		return err
	}
	lang := string(language(c))
	v := strings.TrimSpace(c.FormValue("publish_at"))
	if v == "" {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, i18n.Translate(lang, "remote_schedule_time_required"))
	}
	// 公開サーバーの予約の入力欄（remote_schedule_picker）は、見出し（remote_schedule_at）・初期値・最小値（remoteScheduleViewFor）・
	// 予約の表示（scheduleTimeText）を記事の予約と同じサイトのタイムゾーン（timeLocation）でそろえているため、ここも同じく読む。
	loc := s.timeLocation()
	publishAt, err := parseDatetimeLocal(v, loc)
	if err != nil {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, i18n.Translate(lang, "remote_schedule_time_invalid"))
	}
	if publishAt.Before(s.now().Add(MinScheduleLead)) {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, i18n.Translate(lang, "remote_schedule_time_past"))
	}
	local, err := s.localArticle(id)
	if err != nil {
		return err
	}
	var out SyncPublishResponse
	err = s.sendTrackedRemoteArticleAction(c, cfg, local, SyncRequest{Action: SyncActionScheduleArticle, ArticleID: id, PublishAt: &publishAt}, &out)
	if err != nil {
		return s.remoteSyncFailure(c, err, local)
	}
	note := s.refreshAfterPartial(c, cfg, local, out.Article, nil)
	when := publishAt
	if out.Article.PublishedAt != nil {
		when = *out.Article.PublishedAt
	}
	now := s.now()
	return c.JSON(http.StatusOK, map[string]any{
		"code":       "remote_scheduled_done",
		"message":    i18n.Translate(lang, "remote_scheduled_done", scheduleTimeText(language(c), loc, when, now)) + note,
		"article":    out.Article,
		"publish_at": when.UTC(),
		"label":      i18n.Translate(lang, "remote_scheduled_label", scheduleTimeText(language(c), loc, when, now)),
	})
}

// handleRemoteUnschedule は公開サーバーで予約中の記事の予約を取り消し、校閲待ちに戻す（unschedule_article）。
// 日時を変えるときは、取り消してから予約し直す。
func (s *Server) handleRemoteUnschedule(c echo.Context) error {
	id, err := remotePendingID(c)
	if err != nil {
		return err
	}
	cfg, err := s.requireRemote(string(language(c)), auth.CanPublish, "remote_action_unschedule")
	if err != nil {
		return err
	}
	local, err := s.localArticle(id)
	if err != nil {
		return err
	}
	var out SyncPublishResponse
	err = s.sendTrackedRemoteArticleAction(c, cfg, local, SyncRequest{Action: SyncActionUnscheduleArticle, ArticleID: id}, &out)
	if err != nil {
		return s.remoteSyncFailure(c, err, local)
	}
	return c.JSON(http.StatusOK, map[string]any{
		"code":    "remote_unscheduled_done",
		"message": i18n.Translate(string(language(c)), "remote_unscheduled_done") + s.refreshAfterPartial(c, cfg, local, out.Article, nil),
		"article": out.Article,
	})
}

// --- 基本設定の反映 ---

// remoteSiteOGImage は公開サーバーへ送る SNS 共有用サムネイル（u は site_og_image の URL）を返す。未設定なら設定を消す
// 指示（Name が空）を返す。このPCの uploads/ に画像のファイルが無い・読めないときはエラーを返す。
func (s *Server) remoteSiteOGImage(u string) (*SyncSiteOGImage, error) {
	if u == "" {
		return &SyncSiteOGImage{}, nil
	}
	name, ok := strings.CutPrefix(u, UploadURLPrefix)
	if !ok || !syncSiteOGImageNamePattern.MatchString(name) {
		return nil, fmt.Errorf("unexpected site_og_image %q", u)
	}
	data, err := os.ReadFile(filepath.Join(s.cfg.UploadDir, name))
	if err != nil {
		return nil, err
	}
	return &SyncSiteOGImage{Name: name, Data: data}, nil
}

// handleRemoteSettingsPush はローカルの基本設定・テーマ・サイト構成（メニュー・トップページ・カード）を
// 公開サーバーへ反映する。カテゴリは、この PC で変えたものだけを送る（remote_categories.go）。ローカルの BaseURL が
// 未設定またはこの PC 内（localhost）を指す場合は、公開サーバーの BaseURL を変えない。PC と公開サーバーは同じ版で動かすため、応答に必要な項目が無いときは部分成功にせず、
// エラーとして止める。
//
// 適用中のテーマが独自テーマなら、テーマのファイルもいっしょに送る（handlers_remote_theme.go）。送る前に失敗したときは
// 何も送らずに伝え、送った後に失敗したときは、何も変わっていないか、反映されたかどうか分からないかを伝える
// （もう一度押せば、このPCの設定とテーマで上書きし直す）。
func (s *Server) handleRemoteSettingsPush(c echo.Context) error {
	lang := string(language(c))
	cfg, err := s.requireRemote(lang, auth.CanSyncSettings, "remote_action_settings")
	if err != nil {
		return err
	}
	items := s.activeRemoteDirtyArticles()
	settings := s.remoteDirty()
	result := &settingsPushResult{status: http.StatusOK}
	if len(settings) > 0 || len(items) == 0 {
		result, err = s.pushRemoteSettings(c, cfg)
		if err != nil && len(items) == 0 {
			return err
		}
		if err != nil {
			c.Logger().Warnf("remote settings push: %v", err)
			result = &settingsPushResult{status: http.StatusInternalServerError, Message: i18n.Translate(lang, "remote_error_local")}
		}
	}
	// カテゴリの反映で、送り直しを待つ記事の照合の基準が進んでいることがある（advanceRemoteBaselines）。
	s.retryRemoteDirtyArticles(c, cfg, s.activeRemoteDirtyArticles())
	result.DirtySettings = s.remoteDirty()
	result.DirtyArticles = summarizeRemoteDirtyArticles(lang, s.activeRemoteDirtyArticles())
	if len(items) > 0 && s.remotePublishActive() {
		note := i18n.Translate(lang, "remote_dirty_articles_done")
		if result.DirtyArticles.Count > 0 {
			note = i18n.Translate(lang, "remote_dirty_articles_pending", result.DirtyArticles.Count)
		}
		result.Message = joinPushNote(lang, result.Message, note)
	}
	return c.JSON(result.status, result)
}

func (s *Server) pushRemoteSettings(c echo.Context, cfg remoteConfig) (*settingsPushResult, error) {
	lang := string(language(c))
	var err error
	// 送る設定を読む前に未反映の記録の版を読み、反映の途中で保存された変更を、完了したときに消さないようにする。
	dirtyRev := s.remoteDirtyRevision()
	str := func(v string) *string { return &v }
	general := s.remoteGeneralSettings()
	settings := &SyncSettings{
		SiteName:          str(general.SiteName),
		SiteNameEn:        str(general.SiteNameEn),
		SiteDescription:   str(general.SiteDescription),
		SiteDescriptionEn: str(general.SiteDescriptionEn),
		Copyright:         str(general.Copyright),
		AnalyticsTag:      str(general.AnalyticsTag),
	}
	// カテゴリは、この PC で変えたものだけを送る。
	known, err := loadRemoteCategories(c.Request().Context(), s.db)
	if err != nil {
		return nil, err
	}
	if settings.CategoryChanges, err = s.pendingCategoryChanges(c.Request().Context(), cfg); err != nil {
		return nil, err
	}
	if general.BaseURL != "" {
		settings.BaseURL = str(general.BaseURL)
	}
	if t := s.getSetting("theme", ""); t != "" {
		settings.Theme = str(t)
	}
	// SNS 共有用サムネイルは画像のファイルといっしょに送る（未設定なら公開サーバーの設定も消し、自動生成の画像に戻す）。
	// このPCに画像のファイルが無ければ、何も送らずに伝える。
	ogImage, err := s.remoteSiteOGImage(general.SiteOGImage)
	if err != nil {
		c.Logger().Warnf("remote settings push: site og image: %v", err)
		return &settingsPushResult{status: http.StatusUnprocessableEntity, NotSent: true,
			Message: joinPushNote(lang, i18n.Translate(lang, "remote_error_local"), i18n.Translate(lang, "remote_push_not_sent"))}, nil
	}
	settings.SiteOGImage = ogImage
	st := s.loadSiteStructure(c.Request().Context())
	menu := st.Menu
	if menu == nil {
		menu = []MenuItem{}
	}
	sections := st.FrontSections
	if sections == nil {
		sections = []FrontSection{}
	}
	footer := st.FooterMenu
	if footer == nil {
		footer = []MenuItem{}
	}
	settings.SiteMenu, settings.FrontPage, settings.FrontSections = &menu, &st.FrontPage, &sections
	settings.SiteFooterMenu = &footer
	cardImages := s.cardImageSettings()
	settings.ShowFrontCardImages, settings.ShowArticleCardImages, settings.ShowRelatedCardImages =
		&cardImages.Front, &cardImages.Article, &cardImages.Related
	// 多言語対応の ON/OFF も送り、公開サーバーの英語ページ（/en 以下）を PC の設定に揃える。保存していない PC では、
	// 英語の記事の有無から決めた今の値（isMultilingualEnabled）を送る。
	multilingual := s.isMultilingualEnabled()
	settings.MultilingualEnabled = &multilingual
	showAuthor := s.getShowAuthor()
	settings.ShowAuthor = &showAuthor
	settings.OGImageDesign = &general.OGImageDesign
	// AI 機能の ON/OFF も送り、PC で OFF にしたら公開サーバーの外部 AI 連携（MCP・OAuth）も止める。「AI・外部連携」で
	// OFF にするときに「許可済みの連携も解除する」を選んでいたら、公開サーバーの連携も取り消してもらう。
	aiOn := general.AIEnabled
	settings.AIEnabled = &aiOn
	revokeMCP := s.remoteRevokeMCPPending()
	settings.RevokeAllMCP = revokeMCP
	// 「ほかのサイトやアプリで使う」の「公開したら知らせる URL」「読者が見るサイト」も、ほかの基本設定と同じく PC の値を送る
	// （空なら公開サーバーでも消す）。公開サーバーは、読者に見える内容が変わるたびにこの URL へ知らせ、「読者が見るサイト」が
	// あれば HTML のページを出さない。
	hook, externalSite := s.getSetting(settingDeployHookURL, ""), s.externalSiteURL()
	settings.DeployHookURL, settings.ExternalSiteURL = &hook, &externalSite

	ctx := c.Request().Context()
	client := remoteHTTPClient
	var pkg *SyncThemePackage
	var themeLabel string
	if settings.Theme != nil {
		var t theme.Theme
		pkg, t, err = s.remoteThemePackage(*settings.Theme)
		themeLabel = t.Label(lang)
		var local *remoteThemeError
		if errors.As(err, &local) {
			return &settingsPushResult{status: http.StatusUnprocessableEntity, NotSent: true,
				Message: joinPushNote(lang, local.text(lang), i18n.Translate(lang, "remote_push_not_sent"))}, nil
		} else if err != nil {
			return nil, err
		}
	}
	if pkg != nil {
		// 独自テーマのファイルを送ると大きな要求を待つため、応答の書き込みの期限を延ばす。
		if err := http.NewResponseController(c.Response()).SetWriteDeadline(time.Now().Add(remoteThemePushDeadline)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			c.Logger().Warnf("remote settings push: extend write deadline: %v", err)
		}
		settings.ThemePackage = pkg
		client = remoteThemeHTTPClient()
	}
	var out SyncSettingsResponse
	if err := callRemoteWith(ctx, client, cfg, SyncRequest{Action: SyncActionSyncSettings, Settings: settings, KnownCategories: knownCategories(known)}, &out); err != nil {
		fail := settingsPushFailure(lang, err, true)
		if fail == nil {
			return nil, err
		}
		var re *remoteError
		if errors.As(err, &re) {
			// 公開サーバーの応答の文言（re.Message）はログにだけ残し、利用者には結果コードの訳を見せる。
			c.Logger().Warnf("%v", re)
		}
		if pkg != nil && fail.RemoteStatus == http.StatusRequestEntityTooLarge {
			fail.Message = joinPushNote(lang, i18n.Translate(lang, "remote_push_theme_too_large", themeLabel),
				i18n.Translate(lang, "remote_push_rejected"))
		}
		return fail, nil
	}
	if out.Action != SyncActionSyncSettings || out.Categories == nil {
		return &settingsPushResult{status: http.StatusBadGateway, OutcomeUnknown: true, RemoteStatus: http.StatusOK,
			Message: joinPushNote(lang, i18n.Translate(lang, "remote_push_unreadable"), i18n.Translate(lang, "remote_push_outcome_unknown"))}, nil
	}
	err = s.inRemoteCategoryTx(ctx, cfg, func(tx *sqlx.Tx) error {
		return settlePushedCategories(ctx, tx, settings.CategoryChanges, *out.Categories)
	})
	if err != nil {
		return nil, fmt.Errorf("server: record pushed categories: %w", err)
	}
	if pkg != nil && (out.ThemePackage == nil || out.ThemePackage.ID != pkg.ID || !strings.EqualFold(out.ThemePackage.SHA256, pkg.SHA256)) {
		// 設定は反映されたが、公開サーバーが送ったテーマのファイルを受け取ったことを確かめられない。
		return &settingsPushResult{status: http.StatusBadGateway, Partial: true, RemoteStatus: http.StatusOK,
			Message: i18n.Translate(lang, "remote_push_theme_unconfirmed", themeLabel)}, nil
	}
	msg := i18n.Translate(lang, "remote_push_done")
	if pkg != nil {
		msg = i18n.Translate(lang, "remote_push_done_theme", themeLabel)
	}
	// PC と公開サーバーは同じ版で動かすため、応答に必要な項目が無いときは部分成功にせず、結果不明の
	// エラーとして止める。
	if out.Settings.SiteMenu == nil || out.Settings.ShowAuthor == nil ||
		out.Settings.OGImageDesign == nil || *out.Settings.OGImageDesign != general.OGImageDesign ||
		out.Settings.SiteFooterMenu == nil || out.Settings.FrontSections == nil ||
		out.Settings.AIEnabled == nil || out.Settings.SiteOGImage != general.SiteOGImage ||
		out.Settings.ExternalSiteURL == nil || *out.Settings.ExternalSiteURL != externalSite ||
		out.Settings.DeployHookSet == nil || *out.Settings.DeployHookSet != (hook != "") {
		return &settingsPushResult{status: http.StatusBadGateway, OutcomeUnknown: true, RemoteStatus: http.StatusOK,
			Message: joinPushNote(lang, i18n.Translate(lang, "remote_push_unreadable"), i18n.Translate(lang, "remote_push_outcome_unknown"))}, nil
	}
	s.rememberRemoteSite(cfg, externalSite != "")
	msg += s.remoteAIResultNote(c, out, aiOn, revokeMCP)
	{
		// フォトギャラリー（トップページのギャラリー・公開中の記事の :::gallery）は公開サーバーの media をタグで引くため、
		// そのタグの画像の記録とファイルも送り、このPCで外したタグは公開サーバーでも外す（handlers_remote_media.go）。
		// 送れなかったときは「フォトギャラリー／メディア」だけを未反映のまま残し、もう一度押せるようにする。
		tags, err := s.remoteGalleryTags(ctx, frontSectionGalleryTags(st.FrontSections))
		if err != nil {
			return nil, err
		}
		if len(tags) > 0 {
			if err := http.NewResponseController(c.Response()).SetWriteDeadline(time.Now().Add(remoteMediaPushDeadline)); err != nil && !errors.Is(err, http.ErrNotSupported) {
				c.Logger().Warnf("remote settings push: extend write deadline: %v", err)
			}
		}
		// 設定反映では、撮影日時の古い写真へのタグ付けも反映するため、タグが付いた画像の記録を全件送る。
		_, err = s.pushRemoteMedia(ctx, cfg, tags, 0)
		if err != nil {
			// 理由は結果コードから lang の言葉で引く（公開サーバーの応答の文言はログにだけ残す）。
			// このPCの読み込みの失敗など remoteError でないときは、このPCのデータの問題として伝える。
			var re *remoteError
			reason := i18n.Translate(lang, "remote_error_local")
			if errors.As(err, &re) {
				reason = remoteErrorText(lang, re.Status, syncResultCode(re.Status, re.Code))
			}
			c.Logger().Warnf("remote settings push: gallery media: %v", err)
			s.clearRemoteDirty(c, dirtyRev, remoteDirtyGeneral, remoteDirtyTheme, remoteDirtyStructure)
			fail := &settingsPushResult{status: http.StatusBadGateway, Partial: true,
				Message: i18n.Translate(lang, "remote_push_gallery_failed", reason)}
			if re != nil {
				fail.RemoteStatus = re.Status
			}
			return fail, nil
		}
	}
	s.clearRemoteDirty(c, dirtyRev, remoteDirtyKinds...)
	return &settingsPushResult{status: http.StatusOK, Message: msg, Settings: &out.Settings, ThemePackage: out.ThemePackage}, nil
}
