package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gen2brain/webp"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/image"
	"sorus/internal/lock"
	"sorus/internal/mcp"
	"sorus/internal/revision"
	"sorus/internal/social"
	"sorus/internal/theme"
	"sorus/internal/video"
)

const (
	// maxSyncImages は submit_draft の1回の要求で受け付ける画像・動画のファイルの数。1枚の画像は原寸と3サイズの4ファイル、
	// 1つの動画は1ファイルになる。
	maxSyncImages = 64
	// maxPendingArticles は fetch_pending / fetch_published が1回に返す記事数の上限。
	maxPendingArticles = 200
	// defaultPublishedLimit は fetch_published で limit を省略したときの既定件数。
	defaultPublishedLimit = 50
	// maxSettingRunes は基本設定（解析タグ以外）の各項目の最大文字数。
	maxSettingRunes = 1000
	// maxAnalyticsTagRunes は解析タグの最大文字数。
	maxAnalyticsTagRunes = 10000
	// maxSyncDisplayNameRunes は同期で作成するユーザーの表示名（トークンの sub）の最大文字数。
	maxSyncDisplayNameRunes = 100

	// syncUserIDPrefix は同期で作成するユーザーの ID・ユーザー名の接頭辞。
	syncUserIDPrefix = "sync-"
	// unusablePasswordHash は同期で作成するユーザーのパスワードハッシュ。bcrypt の形式ではないため、
	// どのパスワードとも一致せず、管理画面にはログインできない。
	unusablePasswordHash = "!"
)

var (
	// syncImageNamePattern は転送を受け付ける画像のファイル名。image.Process が生成する
	// <32桁の16進数>-original.webp と <32桁の16進数>-<横幅>.webp だけを許し、パスの区切りや別の拡張子を拒否する。
	syncImageNamePattern = regexp.MustCompile(`^[0-9a-f]{32}-(?:original|[0-9]{1,5})\.webp$`)
	// syncVideoNamePattern は転送を受け付ける動画のファイル名。video.Process が生成する <26文字の小文字の base32>.mp4・.webm
	// だけを許す。
	syncVideoNamePattern = regexp.MustCompile(`^[a-z2-7]{26}\.(?:mp4|webm)$`)
	// syncSiteOGImageNamePattern は sync_settings で受け付ける SNS 共有用サムネイルのファイル名（siteOGImageName）。
	syncSiteOGImageNamePattern = regexp.MustCompile(`^site-og-[0-9a-f]{16}\.webp$`)
	// syncArticleIDPattern は提出で指定できる記事 ID。
	syncArticleIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// syncPermissions はアクションごとに、実行できるロールかを判定する。
var syncPermissions = map[string]func(auth.Role) bool{
	SyncActionSubmitDraft:    auth.CanSubmitDraft,
	SyncActionSaveDraft:      auth.CanSubmitDraft,
	SyncActionPublishArticle: auth.CanPublish,
	SyncActionSyncSettings:   auth.CanSyncSettings,
	SyncActionFetchSettings:  auth.CanSubmitDraft,
	SyncActionIssueInvite:    auth.CanManageInvites,
	SyncActionListTokens:     auth.CanManageInvites,
	SyncActionRevokeToken:    auth.CanManageInvites,
	// 予約と予約の取り消しは、公開と同じ立場（editor, admin）に限る。
	SyncActionScheduleArticle:   auth.CanPublish,
	SyncActionUnscheduleArticle: auth.CanPublish,
	SyncActionUnpublishArticle:  auth.CanPublish,
	// ゴミ箱への移動とゴミ箱からの復元は、提出できる立場（writer, editor, admin）ならできる。書き手が扱えるのは自分の公開前の
	// 記事だけで、公開中・予約中の記事をゴミ箱へ移すには公開の権限が要る（checkSyncTrashAccess）。完全な削除は元に戻せないため、
	// PC のゴミ箱の「完全に削除」と同じく公開の立場（editor, admin）に限る。
	SyncActionDeleteArticle:  auth.CanSubmitDraft,
	SyncActionRestoreArticle: auth.CanSubmitDraft,
	SyncActionPurgeArticle:   auth.CanPublish,
	// 公開サーバー自身の閲覧制限（Basic 認証）の確認と変更は、基本設定と同じく管理者だけ。
	SyncActionGetSiteAccess: auth.CanSyncSettings,
	SyncActionSetSiteAccess: auth.CanSyncSettings,
	// 公開サーバーのメンテナンス表示の確認と切り替えも、基本設定と同じく管理者だけ。
	SyncActionGetMaintenance: auth.CanSyncSettings,
	SyncActionSetMaintenance: auth.CanSyncSettings,
	// フォトギャラリーに使う画像の記録の追加・更新（handlers_sync_media.go）は公開サイトをすぐに変えるため、公開と同じ立場に限る。
	SyncActionSyncMedia: auth.CanPublish,
	// 記事の添付資料（PDF など）の受け取り（handlers_sync_attachments.go）も、公開サイトの記事をすぐに変えるため公開と同じ立場に限る。
	SyncActionSyncAttachments: auth.CanPublish,
	// メディアライブラリの記録と記事の添付資料の一覧の読み出し（PC への取り込み）は、提出できる立場ならできる。書き手が受け取れる
	// のは、自分が登録した画像・自分の記事・読者に見えている記事に関わるものだけ（handlers_sync_media.go・
	// handlers_sync_attachments.go が絞る）。
	SyncActionFetchMedia:       auth.CanSubmitDraft,
	SyncActionFetchAttachments: auth.CanSubmitDraft,
	// 公開サーバーの画像の削除は、PC のメディアライブラリでの削除と同じく管理者だけ。
	SyncActionDeleteMedia: canDeleteSyncMedia,
	// 公開サーバーの MCP 連携（handlers_sync_mcp.go）は、有効な招待ならどのロールでも、招待のロールの権限で扱える。
	SyncActionMCPInfo:           canUseSyncMCP,
	SyncActionMCPIssueToken:     canUseSyncMCP,
	SyncActionMCPRevokeToken:    canUseSyncMCP,
	SyncActionMCPRevokeOAuthApp: canUseSyncMCP,
	SyncActionMCPIssueLoginCode: canUseSyncMCP,
	// 変更案の中身の読み出しと取り込みは、ほかの人の公開前の記事も本文ごと受け取れる立場（editor, admin）に限る。
	SyncActionResolveProposal: auth.CanFetchPending,
	SyncActionFetchProposal:   auth.CanFetchPending,
	// 公開前の記事の一覧・記事1件の取り込み・編集中の印・公開済み一覧・変更案の提出は、提出できる立場（writer, editor, admin）なら
	// できる。書き手が扱えるのは自分の記事と読者に見えている公開済みの記事だけ（checkSyncArticleAccess。fetch_pending は自分の
	// 記事だけを返す）。公開済み・予約中記事への writer の変更は Proposal として保存する。
	SyncActionFetchPending:    auth.CanSubmitDraft,
	SyncActionCheckout:        auth.CanSubmitDraft,
	SyncActionReleaseCheckout: auth.CanSubmitDraft,
	SyncActionPullArticle:     auth.CanSubmitDraft,
	SyncActionFetchPublished:  auth.CanSubmitDraft,
	SyncActionSubmitProposal:  auth.CanSubmitDraft,
	// 公開サーバーが数えた読者の数字の読み出し（handlers_sync_analytics.go）は、公開を決める立場（editor, admin）に限る。
	// PC の sorus も同じ判定で、数字を読めない招待かを送る前に確かめる（analytics_remote.go）。
	SyncActionAnalyticsReport: auth.CanPublish,
}

// RegisterSyncAPI は pubKey で署名を検証する同期 API（POST Config.SyncAPIPath）を登録する。
// 管理画面の Cookie セッション・CSRF の外に置き、ケーパビリティ・トークン（Authorization: Bearer）で
// 認証・認可する。pubKey が Ed25519 の公開鍵の長さでなければ auth.ErrInvalidKey を返す。
func (s *Server) RegisterSyncAPI(pubKey ed25519.PublicKey) error {
	if len(pubKey) != ed25519.PublicKeySize {
		return fmt.Errorf("server: sync api: %w", auth.ErrInvalidKey)
	}
	// 呼び出し側が鍵のスライスを書き換えても検証に影響しないよう複製する。
	key := slices.Clone(pubKey)
	s.setSyncPublicKey(key)
	s.echo.POST(s.cfg.SyncAPIPath, s.syncHandler(key))
	return nil
}

// setSyncPublicKey は同期 API のトークンを検証する公開鍵を覚える。
func (s *Server) setSyncPublicKey(pub ed25519.PublicKey) {
	key := slices.Clone(pub)
	s.syncKey.Store(&key)
}

// syncPublicKey は同期 API のトークンを検証する公開鍵を返す。同期 API を登録していなければ nil。
func (s *Server) syncPublicKey() ed25519.PublicKey {
	if p := s.syncKey.Load(); p != nil {
		return *p
	}
	return nil
}

// syncErrorHandler は同期 API の失敗を、理由の種類（code）を付けた JSON で返す。
// PC と公開サーバーは同じ版のため（syncHandler が確かめる）、PC は応答の文言（このサーバーの表示言語）を見せず、
// code から自らの表示言語で文を作る。code の無い応答にはステータスから決めた値を付ける。
func (s *Server) syncErrorHandler(he *echo.HTTPError, c echo.Context) error {
	if m, ok := he.Message.(map[string]any); ok {
		out := make(map[string]any, len(m)+1)
		for k, v := range m {
			out[k] = v
		}
		if _, ok := out["code"]; !ok {
			out["code"] = syncResultCode(he.Code, "")
		}
		return c.JSON(he.Code, out)
	}
	msg, _ := he.Message.(string)
	if msg == "" {
		msg = http.StatusText(he.Code)
	}
	return c.JSON(he.Code, map[string]any{"message": msg, "code": syncResultCode(he.Code, "")})
}

// syncHandler は同期 API のハンドラを返す。トークンが無い・無効・期限切れ・取り消し済みなら 401、
// PC の SORUS の版がこの公開サーバーと違えば 412（SyncVersionMismatchCode）、ロールにアクションの権限が無ければ 403 を返す。
// トークンと版の確かめはボディを読む前に行う。
//
// 大量の試行を抑えるため、接続元の IP アドレスごとに要求の数（syncRequestLimit）と認証の失敗の数
// （syncAuthFailureLimit）を数え、超えたら期間が明けるまで 429 と Retry-After を返す（トークンの検証より前に判定する）。
func (s *Server) syncHandler(pubKey ed25519.PublicKey) echo.HandlerFunc {
	requests := newSyncRateLimiter(syncRequestLimit, syncRequestWindow)
	failures := newSyncRateLimiter(syncAuthFailureLimit, syncAuthFailureWindow)
	return func(c echo.Context) error {
		// 認証済みの応答には記事の本文や設定が含まれるため、途中のキャッシュに残させない。
		c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
		ip := s.syncClientIP(c)
		now := time.Now()
		if wait := failures.blocked(ip, now); wait > 0 {
			return syncTooManyRequests(c, wait)
		}
		if wait := requests.hit(ip, now); wait > 0 {
			return syncTooManyRequests(c, wait)
		}
		claims, err := s.verifySyncToken(c, pubKey)
		if err != nil {
			var he *echo.HTTPError
			if errors.As(err, &he) && he.Code == http.StatusUnauthorized {
				failures.hit(ip, now)
			}
			return err
		}
		// 版はトークンを確かめた後に比べ、この公開サーバーの版は認証できた相手にだけ知らせる。
		if err := checkSyncVersion(c); err != nil {
			return err
		}
		// 無効にされた同期ユーザーは、読み取り・管理を含むすべての action を処理に入る前に断る。
		if err := s.checkSyncUserActive(c.Request().Context(), claims); err != nil {
			return err
		}
		// 有効なトークンの要求に限り、本文（画像・独自テーマのファイルで十数 MB になる）を読み終えて応答するまでの
		// 期限を延ばす（サーバーの ReadTimeout・WriteTimeout は、認証の前の低速な接続の占有を防ぐためのもの）。
		extendSyncDeadlines(c)
		req, err := decodeSyncRequest(c)
		if err != nil {
			return err
		}
		allowed, ok := syncPermissions[req.Action]
		if !ok {
			return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("未対応の action です: %q", req.Action))
		}
		if !allowed(claims.Role) {
			return echo.NewHTTPError(http.StatusForbidden, fmt.Sprintf("このトークン（%s）には %s の権限がありません", claims.Role, req.Action))
		}
		// 別の PC の編集中の印を引き継ぐ（force）のは公開できる立場（editor, admin）だけ。書き手が force を付けても無視し、
		// checkSyncCheckout はふつうの確認をする。
		req.Force = req.Force && auth.CanPublish(claims.Role)
		if err := followDeletedCategory(c.Request().Context(), s.db, req); err != nil {
			return err
		}
		switch req.Action {
		case SyncActionSubmitDraft:
			return s.syncSubmitDraft(c, claims, req)
		case SyncActionSaveDraft:
			return s.syncSaveDraft(c, claims, req)
		case SyncActionFetchPending:
			return s.syncFetchPending(c, claims, req)
		case SyncActionPublishArticle:
			return s.syncPublishArticle(c, claims, req)
		case SyncActionScheduleArticle:
			return s.syncScheduleArticle(c, claims, req)
		case SyncActionUnscheduleArticle:
			return s.syncUnscheduleArticle(c, claims, req)
		case SyncActionUnpublishArticle:
			return s.syncUnpublishArticle(c, claims, req)
		case SyncActionDeleteArticle:
			return s.syncDeleteArticle(c, claims, req)
		case SyncActionRestoreArticle:
			return s.syncRestoreArticle(c, claims, req)
		case SyncActionPurgeArticle:
			return s.syncPurgeArticle(c, claims, req)
		case SyncActionIssueInvite:
			return s.syncIssueInvite(c, claims, req)
		case SyncActionListTokens:
			return s.syncListTokens(c, claims)
		case SyncActionRevokeToken:
			return s.syncRevokeToken(c, claims, req)
		case SyncActionGetSiteAccess:
			return s.syncGetSiteAccess(c)
		case SyncActionSetSiteAccess:
			return s.syncSetSiteAccess(c, req)
		case SyncActionGetMaintenance:
			return s.syncGetMaintenance(c)
		case SyncActionSetMaintenance:
			return s.syncSetMaintenance(c, req)
		case SyncActionSyncMedia:
			return s.syncMedia(c, claims, req)
		case SyncActionSyncAttachments:
			if err := s.syncAttachments(c, claims, req); err != nil {
				return err
			}
			// 添付資料は記事の公開（publish_article）のあとに送られてくる。送るのに時間がかかり、公開で待ち始めた知らせが
			// 先に出ていても、読者に見える記事の資料が変わったことを知らせ直す（待っている知らせとは1回にまとめる）。
			s.scheduleSiteChangedHookFor(req.ArticleID)
			return nil
		case SyncActionFetchMedia:
			return s.syncFetchMedia(c, claims, req)
		case SyncActionDeleteMedia:
			return s.syncDeleteMedia(c, req)
		case SyncActionFetchAttachments:
			return s.syncFetchAttachments(c, claims, req)
		case SyncActionMCPInfo, SyncActionMCPIssueToken, SyncActionMCPRevokeToken, SyncActionMCPRevokeOAuthApp, SyncActionMCPIssueLoginCode:
			return s.syncMCP(c, claims, req)
		case SyncActionCheckout:
			return s.syncCheckout(c, claims, req)
		case SyncActionReleaseCheckout:
			return s.syncReleaseCheckout(c, claims, req)
		case SyncActionResolveProposal:
			return s.syncResolveProposal(c, claims, req)
		case SyncActionFetchProposal:
			return s.syncFetchProposal(c, req)
		case SyncActionPullArticle:
			return s.syncPullArticle(c, claims, req)
		case SyncActionFetchPublished:
			return s.syncFetchPublished(c, claims, req)
		case SyncActionSubmitProposal:
			return s.syncStageProposal(c, claims, req, SyncActionSubmitProposal)
		case SyncActionAnalyticsReport:
			return s.syncAnalyticsReport(c, req)
		case SyncActionFetchSettings:
			return s.syncFetchSettings(c, claims, req)
		default: // SyncActionSyncSettings（syncPermissions に無い action は上で拒否している）
			return s.syncSettings(c, req)
		}
	}
}

// syncVersionsMatch は PC の SORUS の版 pc と、公開サーバーの版 server が同じ版かを返す。版は前後の空白を除いた文字列が
// 完全に一致するときだけ同じとみなし、新しい・古いの大小や互換の範囲は考えない。
//   - リリースのビルド（タグ名。例: v1.2.3）同士は、タグ名が同じときだけ同じ（v1.2.3 と v1.2.4 は違う版）。
//   - 開発中のビルド（go run や通常の go build。"dev"）同士は同じとみなす（手元の開発・試験で PC と公開サーバーを動かす）。
//   - 開発中のビルドとリリースのビルドは違う版。
//   - 版の無い要求（版を送らない古い PC）は、どの版とも違う。
func syncVersionsMatch(pc, server string) bool {
	pc = strings.TrimSpace(pc)
	return pc != "" && pc == strings.TrimSpace(server)
}

// checkSyncVersion は要求に付いた PC の SORUS の版（SyncAppVersionHeader）を、この公開サーバーの版と比べる。応答には
// この公開サーバーの版を付ける。違えば何もせずに 412 と SyncVersionMismatchCode を返す（PC は code から更新を案内する）。
func checkSyncVersion(c echo.Context) error {
	server := runningVersion()
	c.Response().Header().Set(SyncAppVersionHeader, server)
	pc := c.Request().Header.Get(SyncAppVersionHeader)
	if syncVersionsMatch(pc, server) {
		return nil
	}
	return echo.NewHTTPError(http.StatusPreconditionFailed, map[string]any{
		"code":    SyncVersionMismatchCode,
		"message": fmt.Sprintf("PC の SORUS（%q）と公開サーバーの SORUS（%q）の版が違います。両方を最新版に更新してください", pc, server),
	})
}

// 同期 API のレート制限。PC の sorus は操作のたびに数回ずつ呼ぶだけのため、通常の利用では届かない値にする。
const (
	// syncRequestLimit・syncRequestWindow は、1つの IP アドレスから syncRequestWindow の間に受け付ける要求の数。
	syncRequestLimit  = 600
	syncRequestWindow = time.Minute
	// syncAuthFailureLimit・syncAuthFailureWindow は、1つの IP アドレスに許す認証の失敗（401）の数。超えると
	// 期間が明けるまで、正しいトークンの要求も含めて受け付けない（トークンの総当たりを抑える）。
	syncAuthFailureLimit  = 30
	syncAuthFailureWindow = 10 * time.Minute
	// syncRateMaxClients は覚えておく IP アドレスの数の上限。超えたら期間の明けたものを捨てる。
	syncRateMaxClients = 10000
)

// syncRateLimiter は IP アドレスごとに、固定の期間（window）の中の回数を数える。並行に使用してよい。
type syncRateLimiter struct {
	limit  int
	window time.Duration

	mu      sync.Mutex
	clients map[string]*syncRateWindow
}

// syncRateWindow は1つの IP アドレスの、start から window の間の回数。
type syncRateWindow struct {
	start time.Time
	count int
}

func newSyncRateLimiter(limit int, window time.Duration) *syncRateLimiter {
	return &syncRateLimiter{limit: limit, window: window, clients: map[string]*syncRateWindow{}}
}

// current は ip の now の時点の期間を返す。期間が明けていれば新しい期間にする。l.mu を持って呼ぶこと。
func (l *syncRateLimiter) current(ip string, now time.Time) *syncRateWindow {
	w, ok := l.clients[ip]
	if ok && now.Sub(w.start) < l.window {
		return w
	}
	if !ok && len(l.clients) >= syncRateMaxClients {
		for k, old := range l.clients {
			if now.Sub(old.start) >= l.window {
				delete(l.clients, k)
			}
		}
	}
	w = &syncRateWindow{start: now}
	l.clients[ip] = w
	return w
}

// hit は ip の回数を1つ増やす。上限を超えたら、期間が明けるまでの時間を返す（超えていなければ 0）。
func (l *syncRateLimiter) hit(ip string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	w := l.current(ip, now)
	w.count++
	if w.count > l.limit {
		return w.start.Add(l.window).Sub(now)
	}
	return 0
}

// blocked は ip の回数が上限に達していれば、期間が明けるまでの時間を返す（達していなければ 0）。回数は増やさない。
func (l *syncRateLimiter) blocked(ip string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	w, ok := l.clients[ip]
	if !ok || now.Sub(w.start) >= l.window || w.count < l.limit {
		return 0
	}
	return w.start.Add(l.window).Sub(now)
}

// syncClientIP はレート制限に使う接続元の IP アドレスを返す。echo の IPExtractor（newIPExtractor）に従い、
// TrustedProxies を指定していなければ接続元のアドレスを使う（偽装できる X-Forwarded-For は信じない）。
func (s *Server) syncClientIP(c echo.Context) string {
	return c.RealIP()
}

// syncTooManyRequests は Retry-After（秒）を付けた 429 を返す。
func syncTooManyRequests(c echo.Context, wait time.Duration) error {
	secs := int((wait + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	c.Response().Header().Set("Retry-After", strconv.Itoa(secs))
	return echo.NewHTTPError(http.StatusTooManyRequests, "要求が多すぎます。しばらく待ってから、もう一度試してください")
}

// syncTransferTimeout は有効なトークンの同期 API の要求で、本文の読み込みと応答の書き込みに許す時間。PC が独自テーマを
// 送るときの制限時間（remoteThemePushTimeout）と同じにする。
const syncTransferTimeout = remoteThemePushTimeout

// extendSyncDeadlines はこの要求の読み書きの期限を syncTransferTimeout 後まで延ばす。
func extendSyncDeadlines(c echo.Context) {
	rc := http.NewResponseController(c.Response())
	deadline := time.Now().Add(syncTransferTimeout)
	if err := rc.SetReadDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		c.Logger().Warnf("sync api: extend read deadline: %v", err)
	}
	if err := rc.SetWriteDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		c.Logger().Warnf("sync api: extend write deadline: %v", err)
	}
}

// verifySyncToken は Authorization ヘッダーの Bearer トークンを検証し、Claims を返す。
// 署名・有効期限に加えて、取り消し済みのトークン（checkSyncTokenRecord）も拒否する。
// 失敗時は WWW-Authenticate ヘッダー（RFC 6750）を付けた 401 を返す。
func (s *Server) verifySyncToken(c echo.Context, pubKey ed25519.PublicKey) (*auth.Claims, error) {
	header := c.Request().Header.Get(echo.HeaderAuthorization)
	if header == "" {
		return nil, syncUnauthorized(c, "", remoteCodeUnauthorized, "Authorization ヘッダーに Bearer トークンを指定してください")
	}
	scheme, token, ok := strings.Cut(header, " ")
	token = strings.TrimSpace(token)
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return nil, syncUnauthorized(c, "invalid_request", remoteCodeInvalidRequest, "Authorization ヘッダーに Bearer トークンを指定してください")
	}
	claims, err := auth.VerifyToken(pubKey, token)
	switch {
	case errors.Is(err, auth.ErrTokenExpired):
		return nil, syncUnauthorized(c, "invalid_token", "token_expired", "トークンの有効期限が切れています")
	case errors.Is(err, auth.ErrMalformedToken), errors.Is(err, auth.ErrInvalidSignature):
		return nil, syncUnauthorized(c, "invalid_token", remoteCodeUnauthorized, "トークンが無効です")
	case err != nil:
		return nil, fmt.Errorf("server: sync api: verify token: %w", err)
	}
	if err := s.checkSyncTokenRecord(c, claims); err != nil {
		return nil, err
	}
	return claims, nil
}

// syncArticleNotFound は、要求の記事が公開サーバーに無い（またはゴミ箱にある）ときの 404。応答の code（SyncArticleNotFoundCode）で、
// 同期 API のパスの違いなどの 404 と区別できるようにする。
func syncArticleNotFound() *echo.HTTPError {
	return echo.NewHTTPError(http.StatusNotFound, map[string]any{"message": "記事が見つかりません", "code": SyncArticleNotFoundCode})
}

// checkSyncArticleAccess は、トークンの立場で記事 a を扱える（本文を読む・編集中の印を付ける・提出で更新する・変更案を出す）かを
// 確かめる。ほかの人の公開前の記事も扱えるのは校閲する立場（editor, admin。auth.CanFetchPending）だけで、書き手（writer）が
// 扱えるのは自分の記事（author_id がトークンの同期ユーザー。syncUser と同じ ID）と、読者に見えている公開済みの記事（予約中を除く）
// だけ。ほかの人の下書き・校閲待ち・予約中の記事は、本文・編集中の印・編集ロック・食い違いの応答のどれにも触れさせず 403 で断る。
func checkSyncArticleAccess(claims *auth.Claims, a *article.Article, now time.Time) error {
	if auth.CanFetchPending(claims.Role) || a.AuthorID == syncUserID(claims) || article.IsVisible(a, now) {
		return nil
	}
	return echo.NewHTTPError(http.StatusForbidden, "ほかの人の公開前の記事は扱えません")
}

// syncAccessibleArticle は記事 id を読み、トークンの立場で扱えるか（checkSyncArticleAccess）を確かめて返す。
// 記事が無ければ 404、書き手がほかの人の公開前の記事を指せば 403 を返す。
func (s *Server) syncAccessibleArticle(c echo.Context, claims *auth.Claims, id string) (*article.Article, error) {
	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return nil, syncArticleNotFound()
	} else if err != nil {
		return nil, err
	}
	if err := checkSyncArticleAccess(claims, a, s.now()); err != nil {
		return nil, err
	}
	return a, nil
}

// syncUnauthorized は 401 を返す。challenge が空でなければ WWW-Authenticate に error 属性として載せる。
// 応答には理由の種類（resultCode）も付け、PC が自らの表示言語で文を作れるようにする。
func syncUnauthorized(c echo.Context, challenge, resultCode, msg string) error {
	challengeHeader := "Bearer"
	if challenge != "" {
		challengeHeader += ` error="` + challenge + `"`
	}
	c.Response().Header().Set(echo.HeaderWWWAuthenticate, challengeHeader)
	return echo.NewHTTPError(http.StatusUnauthorized, map[string]any{"message": msg, "code": resultCode})
}

// decodeSyncRequest は application/json のリクエストボディを SyncRequest として読む。
func decodeSyncRequest(c echo.Context) (*SyncRequest, error) {
	mediaType, _, _ := mime.ParseMediaType(c.Request().Header.Get(echo.HeaderContentType))
	if mediaType != echo.MIMEApplicationJSON {
		return nil, echo.NewHTTPError(http.StatusUnsupportedMediaType, "Content-Type に application/json を指定してください")
	}
	var req SyncRequest
	dec := json.NewDecoder(c.Request().Body)
	err := dec.Decode(&req)
	if err == nil {
		// 1つの JSON 値の後に続くデータは、壊れた要求として扱う。
		if _, terr := dec.Token(); terr != io.EOF {
			err = errors.New("trailing data after json value")
		}
	}
	if err != nil {
		// ボディの上限超過（BodyLimit ミドルウェアの 413）はそのまま返す。
		var he *echo.HTTPError
		if errors.As(err, &he) {
			return nil, he
		}
		return nil, echo.NewHTTPError(http.StatusBadRequest, "リクエストの JSON を読み取れません")
	}
	req.Action = strings.TrimSpace(req.Action)
	return &req, nil
}

// syncSubmitDraft は記事と添付画像を受け取り、記事を校閲待ちとして保存する。公開ページには反映しない。
// 送られた記事の状態（SyncArticle.Status。PC の記事の状態）は見ず、いつも校閲待ちにする（下書きのまま預けるのは save_draft）。
//
// 記事 ID を指定すると同じ ID で保存し、既存の記事なら更新する。更新できるのは下書き・校閲待ちの記事だけで
// （公開中・予約中の記事を校閲待ちに戻すと公開の取り下げになるため）、編集者以上は誰の記事でも、書き手は自分の記事だけを
// 更新できる（ほかの人の公開前の記事は 403。checkSyncArticleAccess）。書き手が公開中・予約中の記事に送ったものは変更案になる。
// 既存の記事は編集ロックを獲得してから更新する。新しい記事は作成だけを行い、存在の確認から作成までの間に
// 同じ ID の記事が作成されていれば、その記事を上書きせずに 409 を返す。
// 画像は記事より先に検査し、記事を保存できなかったときは、この要求で新しく保存した画像を削除する
// （同時に作成された記事との競合で保存できなかった場合は、その記事が同じ画像を参照しうるため残す）。
func (s *Server) syncSubmitDraft(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	return s.syncSaveRemoteArticle(c, claims, req, false, SyncActionSubmitDraft)
}

// syncSaveDraft は記事と添付画像を受け取り、記事を下書きとして保存する（PC の下書き保存の自動同期）。校閲は頼まず、公開ページにも
// 反映しない。検査・権限・編集ロック・版の確かめ・変更案への切り替えは submit_draft と同じで、違うのは保存する状態と、次の2つ。
// 応答の Fingerprint に保存した記事の印を入れる（PC は応答の更新日時とともに、次に送るときの照合の基準にする）。送った PC の
// 編集中の印（チェックアウト）は外さない（PC では書き続けている）。校閲待ちの記事に送れば下書きに戻る（PC で下書きとして保存し直した）。
func (s *Server) syncSaveDraft(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	return s.syncSaveRemoteArticle(c, claims, req, false, SyncActionSaveDraft)
}

type parsedSyncPayload struct {
	in            *SyncArticle
	id            string
	title         string
	kind          article.Kind
	featuredImage *string
}

// parseSyncArticlePayload validates common SyncRequest.Article fields and attached images.
func (s *Server) parseSyncArticlePayload(req *SyncRequest) (parsedSyncPayload, error) {
	in := req.Article
	if in == nil {
		return parsedSyncPayload{}, echo.NewHTTPError(http.StatusBadRequest, "article を指定してください")
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return parsedSyncPayload{}, echo.NewHTTPError(http.StatusUnprocessableEntity, "タイトルを入力してください")
	}
	id := strings.TrimSpace(in.ID)
	if id != "" && !syncArticleIDPattern.MatchString(id) {
		return parsedSyncPayload{}, echo.NewHTTPError(http.StatusBadRequest, "記事 ID の形式が正しくありません")
	}
	kind := article.Kind(strings.TrimSpace(string(in.Kind)))
	if kind != "" && !kind.Valid() {
		return parsedSyncPayload{}, echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("未対応の kind です: %q（post か page を指定してください）", in.Kind))
	}
	var featuredImage *string
	if in.FeaturedImageURL != nil {
		u := strings.TrimSpace(*in.FeaturedImageURL)
		if !validFeaturedImageURL(u) {
			return parsedSyncPayload{}, echo.NewHTTPError(http.StatusUnprocessableEntity, "featured_image_url の形式が正しくありません（/ で始まるパスか http(s) の URL を指定してください）")
		}
		featuredImage = &u
	}
	if err := s.validateSyncImages(req.Images); err != nil {
		return parsedSyncPayload{}, err
	}
	return parsedSyncPayload{in: in, id: id, title: title, kind: kind, featuredImage: featuredImage}, nil
}

func (s *Server) syncSaveRemoteArticle(c echo.Context, claims *auth.Claims, req *SyncRequest, publish bool, responseAction string) error {
	p, err := s.parseSyncArticlePayload(req)
	if err != nil {
		return err
	}
	in, title, id, kind, featuredImage := p.in, p.title, p.id, p.kind, p.featuredImage

	ctx := c.Request().Context()
	userID, err := s.syncUser(ctx, claims)
	if err != nil {
		return err
	}

	var existing *article.Article
	if id != "" {
		existing, err = s.articles.GetByID(id)
		if errors.Is(err, article.ErrNotFound) {
			existing = nil
		} else if err != nil {
			return err
		}
	}
	a := &article.Article{ID: id, AuthorID: userID, LastEditedBy: userID}
	var read *article.Article
	expectedFP := req.BaseFingerprint
	if existing != nil {
		// 書き手がほかの人の公開前の記事を指したら、編集ロック・変更案・食い違いの応答（今の本文を返す）より前に断る。
		if err := checkSyncArticleAccess(claims, existing, s.now()); err != nil {
			return err
		}
		if !publish && existing.Status == article.StatusPublished && !auth.CanPublish(claims.Role) {
			return s.syncStageProposal(c, claims, req, responseAction)
		}
		if err := checkSyncEditable(existing, publish); err != nil {
			return err
		}
		release, err := s.lockForSync(ctx, id, userID)
		if err != nil {
			return err
		}
		defer release()
		// ロックの獲得までに状態が変わっていないか、保存する locked_by・locked_at とともに読み直して確かめる。
		if a, err = s.articles.GetByID(id); err != nil {
			return err
		}
		if err := checkSyncArticleAccess(claims, a, s.now()); err != nil {
			return err
		}
		if err := checkSyncEditable(a, publish); err != nil {
			return err
		}
		if err := checkSyncCheckout(a, syncActorName(claims), req.ClientID, req.Force, s.now()); err != nil {
			return err
		}
		stored, serr := storedSyncArticle(ctx, s.db, a.ID)
		if serr != nil {
			return serr
		}
		readFP := stored.fingerprint()
		// 公開サーバーにある記事は、PC が最後に送った・取り込んだときの版（base_updated_at と base_fingerprint）を確かめる。版が無い
		// （PC が公開サーバーのこの記事を知らない）か、その後に変わっていれば、上書きせずに今の内容を返して PC で選んでもらう。
		// ただし全文送信で版が無く、送られた記事の指紋が保存済みと一致すれば（失うものが無い）、競合にせず受理する。
		if req.BaseUpdatedAt == nil || !a.UpdatedAt.Equal(*req.BaseUpdatedAt) {
			if publish && in.Status != "" && req.BaseUpdatedAt == nil {
				if in.fingerprint() != "" && readFP != "" && in.fingerprint() == readFP &&
					(req.BaseFingerprint == "" || req.BaseFingerprint == readFP) {
					// Accept the identical full send so the PC can create its baseline.
				} else {
					return s.syncConflict(c, a)
				}
			} else {
				return s.syncConflict(c, a)
			}
		} else if req.BaseFingerprint != "" && req.BaseFingerprint != readFP {
			return s.syncConflict(c, a)
		}
		if expectedFP == "" {
			expectedFP = readFP
		}
		original := *a
		read = &original
		a.LastEditedBy = userID
	}

	full := publish && in.Status != ""
	if full {
		if in.Status != article.StatusPublished {
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "公開する記事の状態を確認してください")
		}
		if in.PublishedAt == nil {
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "公開日時を指定してください")
		}
		// 公開済みの記事を未来日時で予約に戻さない（PC の受信側 exact はそのまま）。
		if existing != nil {
			now := s.now().UTC()
			if article.IsVisible(a, now) && in.PublishedAt.After(now) {
				return echo.NewHTTPError(http.StatusUnprocessableEntity, "この記事はすでに公開中のため、予約にできません")
			}
		}
		if err := s.applyWire(ctx, a, *in); err != nil {
			return err
		}
	} else {
		a.Title = title
		// 翻訳の要更新の印は、送られた値をそのまま残す（提出で消さない。取り込みで PC にも戻る）。
		a.IsOutdated = in.IsOutdated
		// 更新でスラッグを省略した場合は、タイトルから作り直さず現在のスラッグを保つ。
		if slug := strings.TrimSpace(in.Slug); slug != "" || existing == nil {
			a.Slug = slug
		}
		// 種類を省略した場合は、新しい記事は post（article.Service.Save の既定）、更新では現在の種類を保つ。
		if kind != "" {
			a.Kind = kind
		}
		if a.Kind == article.KindPage {
			slug := a.Slug
			if slug == "" {
				slug = a.Title
			}
			// 管理画面と同じく、予約語と同期 API のパスの先頭部分を拒否する（画像を保存する前に断る）。
			if slug = article.NormalizeSlug(slug); s.articles.IsReservedPageSlug(slug) {
				return echo.NewHTTPError(http.StatusUnprocessableEntity, i18n.Translate(string(i18n.JA), "reserved_page_slug", slug))
			}
		}
		a.ContentMarkdown = normalizeNewlines(in.ContentMarkdown)
		a.Excerpt = strings.TrimSpace(normalizeNewlines(in.Excerpt))
		// アイキャッチを送らない古いローカル CMS からの更新では今の値を保ち、空文字なら外す。
		if featuredImage != nil {
			a.FeaturedImage = *featuredImage
		}
		if lang := strings.TrimSpace(in.Lang); lang != "" {
			a.Lang = lang
		}
		if groupID := strings.TrimSpace(in.TranslationGroupID); groupID != "" {
			if !syncArticleIDPattern.MatchString(groupID) {
				return echo.NewHTTPError(http.StatusBadRequest, "translation_group_id の形式が正しくありません")
			}
			a.TranslationGroupID = groupID
		}
		if sourceID := strings.TrimSpace(in.SourceArticleID); sourceID != "" {
			if !syncArticleIDPattern.MatchString(sourceID) {
				return echo.NewHTTPError(http.StatusBadRequest, "source_article_id の形式が正しくありません")
			}
			a.SourceArticleID = sql.NullString{String: sourceID, Valid: true}
		}
		if err := s.applySyncHierarchy(ctx, a, in.ParentID, in.SortOrder); err != nil {
			return err
		}
		if publish {
			a.Status = article.StatusPublished
			now := time.Now().UTC()
			if a.PublishedAt == nil || a.PublishedAt.After(now) {
				a.PublishedAt = &now
			}
			// PC での公開日時が過去なら、その日時にそろえる（一括同期で送った古い記事が新着として並ばないように）。
			// 未来の日時は即時公開の要求として扱わず（予約は schedule_article を使う）、今までどおりにする。
			if in.PublishedAt != nil && !in.PublishedAt.IsZero() && !in.PublishedAt.After(now) {
				t := in.PublishedAt.UTC()
				a.PublishedAt = &t
			}
		} else if responseAction == SyncActionSaveDraft {
			// 下書きの同期（PC の下書き保存）は、校閲を頼まずに下書きのまま預ける。
			a.Status = article.StatusDraft
		} else {
			a.Status = article.StatusReview
		}
	}
	if syncBeforeArticleWrite != nil {
		syncBeforeArticleWrite(a.ID)
	}
	// 画像は DB の書き込みロックを取る前に保存する（最大 64MiB の書き込み中にほかの保存を待たせない）。
	// 共有されうるため失敗しても消さない。版の照合はトランザクションの中で行う。
	urls, err := s.saveSyncImages(req.Images)
	if err != nil {
		return err
	}
	var fingerprint string
	before := func(ctx context.Context, conn *sqlx.Conn, saving *article.Article) error {
		// 記事のカテゴリは、記事の保存と同じトランザクションで決める（無ければ、一緒に届いた内容で作る）。カテゴリの指定が無ければ、
		// 更新では今のカテゴリを保ち、新しい記事では未分類にする。
		placeCategory := func() error {
			var err error
			if in.Category != "" {
				saving.CategoryID, err = syncArticleCategory(ctx, conn, in.Category, req.Category)
			} else if read == nil {
				saving.CategoryID, err = defaultCategoryID(ctx, conn)
			}
			return err
		}
		if read == nil {
			return placeCategory()
		}
		// 版を確かめてから書き込むまで（画像の保存中など）に、編集ロックが強制解除・失効した、ほかの人が獲得したなら書き込まない。
		if err := s.locker.RequireHeldIn(ctx, conn, a.ID, userID); err != nil {
			return err
		}
		cur, err := storedSyncArticle(ctx, conn, a.ID)
		if err != nil {
			return err
		}
		if expectedFP == "" || expectedFP != cur.fingerprint() {
			return article.ErrChanged
		}
		if err := checkSyncCheckout(&article.Article{CheckedOutBy: cur.CheckedOutBy, CheckedOutClient: cur.CheckedOutClient, CheckedOutAt: cur.CheckedOutAt}, syncActorName(claims), req.ClientID, req.Force, saving.UpdatedAt); err != nil {
			return err
		}
		return placeCategory()
	}
	after := func(ctx context.Context, conn *sqlx.Conn, stored *article.Article) error {
		comment := "同期で提出"
		switch {
		case publish:
			comment = "同期で直接公開"
		case responseAction == SyncActionSaveDraft:
			comment = "同期で下書きを保存"
		}
		if _, _, err := revision.SnapshotIn(ctx, conn, stored.UpdatedAt, stored, userID, comment); err != nil {
			return err
		}
		switch {
		case full:
			p, err := storedSyncArticle(ctx, conn, stored.ID)
			if err != nil {
				return err
			}
			expected := *in
			expected.Slug, expected.Category = p.Slug, p.Category
			fingerprint = p.fingerprint()
			if fingerprint == "" || fingerprint != expected.fingerprint() {
				return echo.NewHTTPError(http.StatusUnprocessableEntity, "記事を同じ内容で保存できませんでした。カテゴリーや公開日時を確認してください")
			}
		case responseAction == SyncActionSaveDraft:
			// 下書きの同期は、保存した記事の印を返し、PC が次に送るときの照合の基準にする（送った内容と違えば、公開サーバーが
			// 保存できなかった項目がある。PC は記事を書き換えず、基準だけをこの版にする）。
			p, err := storedSyncArticle(ctx, conn, stored.ID)
			if err != nil {
				return err
			}
			fingerprint = p.fingerprint()
		}
		return nil
	}
	if err := s.articles.SaveTransfer(ctx, a, read, full, before, after); err != nil {
		var he *echo.HTTPError
		switch {
		case errors.Is(err, article.ErrChanged):
			// 版を確かめてから書き込むまで（画像の保存中など）に、別の保存（変更案の採用など）が入った。今の版を返して PC で選んでもらう。
			cur, gerr := s.articles.GetByID(a.ID)
			if gerr != nil {
				return gerr
			}
			return s.syncConflict(c, cur)
		case errors.Is(err, lock.ErrNotLockHolder):
			// 書き込みの直前に編集ロックを失っていた。記事は変えておらず、PC の内容はそのまま残る。
			if info, cerr := s.locker.Check(ctx, a.ID, userID); cerr == nil && info.IsLocked && !info.IsOwnLock {
				return echo.NewHTTPError(http.StatusConflict, info.UserName+"さんが編集中のため変更できません")
			}
			return echo.NewHTTPError(http.StatusConflict, syncLockLostMessage)
		case errors.As(err, &he):
			// 書き込みの直前に、ほかの PC が編集中の印を付けた（SaveTransfer の before での確認）。
			return he
		}
		if errors.Is(err, article.ErrExists) {
			// 同時に作成した提出が、この要求で保存した画像を同じ内容の保存済みの画像として参照しているため削除しない。
			return echo.NewHTTPError(http.StatusConflict, "同じ記事 ID の記事が同時に作成されました。もう一度提出してください")
		}
		if errors.Is(err, article.ErrInvalidParent) || errors.Is(err, article.ErrHasChildPages) {
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "固定ページの親子関係が正しくないため保存できませんでした（自分の子ページを親にした・子ページのある固定ページを記事にした など）")
		}
		if errors.Is(err, article.ErrInvalid) {
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "記事を保存できませんでした。入力内容を確認してください")
		}
		return err
	}
	s.reindexArticle(c, a.ID)
	// 提出・公開で PC での編集は終わるため、編集中の印を外す。下書きの同期は PC で書き続けている途中のため、印を残す
	// （外すと、書いている間にほかの PC が開いて編集を始められてしまう）。
	if responseAction != SyncActionSaveDraft {
		s.clearSyncCheckout(c, a)
	}
	if publish {
		s.trackScheduled(c, a.ID)
		if article.IsVisible(a, s.now()) {
			s.scheduleSiteChangedHook()
		}
	}

	ref, err := s.syncArticleRef(ctx, a)
	if err != nil {
		return err
	}
	var category SyncCategory
	if err := s.db.GetContext(ctx, &category, `SELECT `+categoryColumns+` FROM categories WHERE id = ?`, a.CategoryID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("server: sync article: category: %w", err)
	}
	out := SyncSubmitResponse{
		Category:    &category,
		Fingerprint: fingerprint,
		Action:      responseAction,
		Created:     existing == nil,
		Article:     ref,
		Images:      urls,
	}
	if publish {
		// PC が添付資料の無い記事の sync_attachments を省けるよう、公開サーバーにあるこの記事の添付資料の数を返す。
		var n int
		if err := s.db.GetContext(ctx, &n, `SELECT COUNT(*) FROM attachments WHERE article_id = ?`, a.ID); err != nil {
			return fmt.Errorf("server: sync publish: count attachments: %w", err)
		}
		out.Attachments = &n
	}
	return c.JSON(http.StatusOK, out)
}

// checkSyncEditable は提出で既存の記事 a を更新できるかを確かめる。執筆チーム内では非公開の記事を共有するため、
// 誰が提出した記事でも更新できる（公開中の記事を直接公開で更新できるのは、公開の権限を持つトークンだけ）。
func checkSyncEditable(a *article.Article, publish bool) error {
	if a.Status != article.StatusDraft && a.Status != article.StatusReview && !(publish && a.Status == article.StatusPublished) {
		return echo.NewHTTPError(http.StatusConflict,
			"更新できるのは下書き・校閲待ちの記事だけです（現在: "+statusLabel(a.Status)+"）")
	}
	return nil
}

// validateSyncImages は転送された画像・動画を保存する前にすべて検査する。画像のファイル名は image.Process が生成する形式で、
// 中身は寸法の上限内の WebP でなければならない。動画のファイル名は video.Process が生成する形式（syncVideoNamePattern）で、
// 中身は拡張子と同じ形式の MP4・WebM でなければならない（validateSyncVideo）。
func (s *Server) validateSyncImages(images []SyncImage) error {
	if len(images) > maxSyncImages {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, fmt.Sprintf("画像・動画は1回に%d件まで転送できます", maxSyncImages))
	}
	seen := make(map[string]bool, len(images))
	for _, img := range images {
		isVideo := syncVideoNamePattern.MatchString(img.Name)
		if !isVideo && !syncImageNamePattern.MatchString(img.Name) {
			return echo.NewHTTPError(http.StatusUnprocessableEntity, fmt.Sprintf("画像・動画のファイル名が正しくありません: %q", img.Name))
		}
		if seen[img.Name] {
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "同じ名前の画像・動画が重複しています: "+img.Name)
		}
		seen[img.Name] = true
		validate := s.validateSyncWebP
		if isVideo {
			validate = s.validateSyncVideo
		}
		if err := validate(img.Name, img.Data); err != nil {
			return err
		}
	}
	return nil
}

// validateSyncVideo は転送された動画 name の中身 data が、上限（Config.MaxVideoUploadSize）以下で、拡張子と同じ形式の
// 壊れていない MP4・WebM か、管理画面のアップロードと同じ検査（video.Process）で確かめる。検査に使った写しは残さない。
func (s *Server) validateSyncVideo(name string, data []byte) error {
	if int64(len(data)) > s.cfg.MaxVideoUploadSize {
		return s.mediaUploadError(video.ErrFileTooLarge)
	}
	dir, err := os.MkdirTemp("", "sorus-sync-video-*")
	if err != nil {
		return fmt.Errorf("server: sync video: %w", err)
	}
	defer os.RemoveAll(dir)
	if _, err := video.Process(bytes.NewReader(data), name, video.ProcessOptions{
		MaxUploadSize: s.cfg.MaxVideoUploadSize,
		OutputDir:     dir,
	}); err != nil {
		var he *echo.HTTPError
		if errors.As(s.mediaUploadError(err), &he) {
			return he
		}
		return fmt.Errorf("server: sync video %s: %w", name, err)
	}
	return nil
}

// validateSyncWebP は転送された画像 name の中身 data が、上限（Config.MaxUploadSize）以下の、壊れていない、画素数が上限
// （image.MaxPixels）以下の WebP か確かめる。
func (s *Server) validateSyncWebP(name string, data []byte) error {
	if int64(len(data)) > s.cfg.MaxUploadSize {
		return uploadError(image.ErrFileTooLarge)
	}
	if image.DetectMIME(data) != image.MimeWebP {
		return echo.NewHTTPError(http.StatusUnsupportedMediaType, "WebP の画像だけを転送できます: "+name)
	}
	cfg, err := webp.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "画像が壊れているため読み込めません: "+name)
	}
	if int64(cfg.Width)*int64(cfg.Height) > image.MaxPixels {
		return uploadError(image.ErrTooManyPixels)
	}
	return nil
}

// validateSyncSiteOGImage は sync_settings の SNS 共有用サムネイル img を検査する。名前が空（設定を消す）なら中身を
// 付けてはいけない。名前があれば siteOGImageName の形で、中身はその名前の元になった内容（SHA-256 が名前と合う）の
// WebP でなければならない（別の画像で同じ名前のファイルを上書きさせない）。
func (s *Server) validateSyncSiteOGImage(img *SyncSiteOGImage) error {
	if img.Name == "" {
		if len(img.Data) > 0 {
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "SNS 共有用サムネイルを消すときは画像を付けないでください")
		}
		return nil
	}
	if !syncSiteOGImageNamePattern.MatchString(img.Name) {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, fmt.Sprintf("SNS 共有用サムネイルのファイル名が正しくありません: %q", img.Name))
	}
	if err := s.validateSyncWebP(img.Name, img.Data); err != nil {
		return err
	}
	if siteOGImageName(img.Data) != img.Name {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "SNS 共有用サムネイルのファイル名と内容が一致しません: "+img.Name)
	}
	return nil
}

// saveSyncSiteOGImage は検査済みの SNS 共有用サムネイル img を UploadDir に置き、この要求で新しく置いたファイルなら
// その URL を返す（設定を確定できなかったときに消す）。同じ名前のファイルがあれば、内容が同じならそのまま使う。
func (s *Server) saveSyncSiteOGImage(img *SyncSiteOGImage) (created string, err error) {
	dst := filepath.Join(s.cfg.UploadDir, img.Name)
	err = writeFileExclusive(dst, img.Data)
	if errors.Is(err, fs.ErrExist) {
		current, err := os.ReadFile(dst)
		if err != nil {
			return "", err
		}
		if !bytes.Equal(current, img.Data) {
			return "", echo.NewHTTPError(http.StatusConflict, "同じ名前の別の画像が既に保存されています: "+img.Name)
		}
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return UploadURLPrefix + img.Name, nil
}

// Published files are shared by articles and the media library. Once linked,
// a file can be referenced by a different transaction and must stay in place.
func (s *Server) saveSyncImages(images []SyncImage) ([]string, error) {
	urls := make([]string, 0, len(images))
	for _, img := range images {
		dst := filepath.Join(s.cfg.UploadDir, img.Name)
		err := writeFileExclusive(dst, img.Data)
		if errors.Is(err, fs.ErrExist) {
			current, err := os.ReadFile(dst)
			if err != nil {
				return nil, err
			}
			if !bytes.Equal(current, img.Data) {
				return nil, echo.NewHTTPError(http.StatusConflict, "同じ名前の別の画像が既に保存されています: "+img.Name)
			}
		} else if err != nil {
			return nil, err
		}
		urls = append(urls, UploadURLPrefix+img.Name)
	}
	return urls, nil
}

// writeFileExclusive は data を一時ファイルに書き切ってから dst にハードリンクする。dst が既にあれば
// fs.ErrExist を返し、既存のファイルを上書きしない。書きかけのファイルを dst の名前で公開しない。
func writeFileExclusive(dst string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".sync-*.tmp")
	if err != nil {
		return fmt.Errorf("server: sync image: create temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // リンク後も一時ファイルの名前だけを消す。
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("server: sync image: write: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("server: sync image: write: %w", err)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return fmt.Errorf("server: sync image: chmod: %w", err)
	}
	if err := os.Link(tmpName, dst); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fs.ErrExist
		}
		return fmt.Errorf("server: sync image: link: %w", err)
	}
	return nil
}

// syncPendingSelect は fetch_pending で返す記事の列と結合。WHERE 以降は呼び出し側が付ける。
const syncPendingSelect = `SELECT a.id, a.title, a.slug, a.content_markdown,
		a.excerpt, a.featured_image_url, a.is_outdated, a.status, a.kind, a.author_id, a.created_at, a.updated_at, a.published_at,
		COALESCE(c.uid, '') AS category_uid, COALESCE(c.uid, '') AS "category_content.uid",
		COALESCE(c.slug, '') AS "category_content.slug", COALESCE(c.name, '') AS "category_content.name",
		COALESCE(c.description, '') AS "category_content.description", COALESCE(c.name_en, '') AS "category_content.name_en",
		COALESCE(c.description_en, '') AS "category_content.description_en",
		COALESCE(NULLIF(u.display_name, ''), u.username, '') AS author_name,
		COALESCE(NULLIF(a.lang, ''), 'ja') AS lang,
		COALESCE(a.translation_group_id, '') AS translation_group_id,
		COALESCE(a.source_article_id, '') AS source_article_id,
		COALESCE(a.parent_id, '') AS parent_id, a.sort_order,
		COALESCE(a.checked_out_by, '') AS checked_out_by, a.checked_out_at,
		COALESCE(a.checked_out_client, '') AS checked_out_client
	FROM articles a
	LEFT JOIN categories c ON c.id = a.category_id
	LEFT JOIN users u ON u.id = a.author_id
	`

// syncFetchPending は校閲待ちの記事を本文とともに、更新日時の古い順（校閲を待っている順）に返す。
// あわせて予約中の記事（公開で、公開日時が未来）を公開日時の早い順に Scheduled で返す。予約中の記事は
// Articles には入れない（予約を知らない古いローカル CMS が、校閲待ちとして公開の操作を出さないように）。
// 下書きの記事は更新日時の古い順に Drafts で返す。どの記事にも、有効な編集中の印（チェックアウト）と AI アプリからの
// 確認待ちの変更案の概要を添える（案の中身は fetch_proposal で1件ずつ）。変更案がある公開中の記事（予約中を除く）は
// 更新日時の古い順に Proposals で返す（記事の本文も空にする）。
//
// 校閲する立場（editor, admin）にはすべての記事を返す。書き手（writer）には、4つの一覧のどれにも自分の記事（author_id が
// トークンの同期ユーザー）だけを入れ、ほかの人の公開前の記事とほかの人の記事に届いた変更案は返さない（別の PC や公開サーバーの
// AI アプリで書いた自分の下書き・提出した記事を、どの PC でも続きから書けるようにする）。
//
// article_id を付けると、4つの一覧をその記事だけに絞る（PC が記事を開くときに、その記事の変更案の有無だけを確かめる。ほかの
// 記事の本文をまとめて返さない）。書き手の絞り込みはそのまま当てはめ、ほかの人の公開前の記事なら、どの一覧も空で返す。
func (s *Server) syncFetchPending(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	ctx := c.Request().Context()
	now := s.now()
	var only string
	if req.ArticleID != "" {
		id, err := syncArticleIDFrom(req)
		if err != nil {
			return err
		}
		only = id
	}
	// selectPending は where・order の記事を上限より1件多く読む。書き手なら自分の記事に、article_id があればその記事に絞る。
	selectPending := func(dst *[]SyncPendingArticle, where, order string, args ...any) error {
		if !auth.CanFetchPending(claims.Role) {
			where += ` AND a.author_id = ?`
			args = append(args, syncUserID(claims))
		}
		if only != "" {
			where += ` AND a.id = ?`
			args = append(args, only)
		}
		return s.db.SelectContext(ctx, dst, syncPendingSelect+`WHERE `+where+`
		ORDER BY `+order+`
		LIMIT ?`, append(args, maxPendingArticles+1)...)
	}
	articles := []SyncPendingArticle{}
	if err := selectPending(&articles, `a.status = ?`, `julianday(a.updated_at), a.id`, article.StatusReview); err != nil {
		return fmt.Errorf("server: sync fetch pending: %w", err)
	}
	scheduled := []SyncPendingArticle{}
	if err := selectPending(&scheduled, article.ScheduledCondition, `julianday(a.published_at), a.id`, article.StatusPublished, now.UTC()); err != nil {
		return fmt.Errorf("server: sync fetch pending: scheduled: %w", err)
	}
	drafts := []SyncPendingArticle{}
	if err := selectPending(&drafts, `a.status = ?`, `julianday(a.updated_at), a.id`, article.StatusDraft); err != nil {
		return fmt.Errorf("server: sync fetch pending: drafts: %w", err)
	}
	proposals := []SyncPendingArticle{}
	liveCond, liveArgs := article.StatusCondition(article.StatusPublished, now.UTC())
	if err := selectPending(&proposals, liveCond+` AND EXISTS (SELECT 1 FROM settings st WHERE st.key = ? || a.id)`,
		`julianday(a.updated_at), a.id`, append(liveArgs, mcp.ProposalKeyPrefix)...); err != nil {
		return fmt.Errorf("server: sync fetch pending: proposals: %w", err)
	}
	hasMore := false
	for _, list := range []*[]SyncPendingArticle{&articles, &scheduled, &drafts, &proposals} {
		if len(*list) > maxPendingArticles {
			*list = (*list)[:maxPendingArticles]
			hasMore = true
		}
	}
	for _, list := range [][]SyncPendingArticle{articles, scheduled, drafts, proposals} {
		for i := range list {
			if err := s.decorateSyncPending(c, &list[i], now); err != nil {
				return err
			}
		}
	}
	// 変更案はどの一覧でも概要だけを添える（中身は fetch_proposal で1件ずつ返す）。読めない案（LoadProposal が無いものとして
	// 扱う）しか無い記事は Proposals から外し、Proposals の記事の本文も空にする。
	for _, list := range [][]SyncPendingArticle{articles, scheduled, drafts} {
		for i := range list {
			list[i].PendingProposal.dropContents()
		}
	}
	live := proposals[:0]
	for _, p := range proposals {
		if p.PendingProposal != nil {
			p.ContentMarkdown = ""
			p.PendingProposal.dropContents()
			live = append(live, p)
		}
	}
	return c.JSON(http.StatusOK, SyncPendingResponse{Action: SyncActionFetchPending, Articles: articles, Scheduled: scheduled,
		Drafts: drafts, Proposals: live, HasMore: hasMore})
}

// syncFetchPublished は公開中（予約中を除く）の記事を limit・offset・q で絞り込んで返す。
func (s *Server) syncFetchPublished(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	limit := req.Limit
	if limit <= 0 {
		limit = defaultPublishedLimit
	} else if limit > maxPendingArticles {
		limit = maxPendingArticles
	}
	offset := max(req.Offset, 0)
	now := s.now().UTC()
	where, args := article.StatusCondition(article.StatusPublished, now)
	if q := strings.TrimSpace(req.Query); q != "" {
		escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q)
		like := "%" + escaped + "%"
		where += ` AND (a.title LIKE ? ESCAPE '\' OR a.slug LIKE ? ESCAPE '\')`
		args = append(args, like, like)
	}
	args = append(args, limit+1, offset)
	articles := []SyncPendingArticle{}
	err := s.db.SelectContext(c.Request().Context(), &articles, syncPendingSelect+`WHERE `+where+`
		ORDER BY julianday(COALESCE(a.published_at, a.updated_at)) DESC, julianday(a.updated_at) DESC, a.id
		LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return fmt.Errorf("server: sync fetch published: %w", err)
	}
	hasMore := len(articles) > limit
	if hasMore {
		articles = articles[:limit]
	}
	for i := range articles {
		if err := s.decorateSyncPending(c, &articles[i], now); err != nil {
			return err
		}
		articles[i].PendingProposal.dropContents()
	}
	out := SyncPublishedResponse{
		ExternalSite: s.externalSite(),
		Action:       SyncActionFetchPublished,
		Articles:     articles,
		HasMore:      hasMore,
	}
	if offset == 0 {
		if out.Categories, err = s.syncCategoriesFor(c, claims, req); err != nil {
			return err
		}
	}
	return c.JSON(http.StatusOK, out)
}

// syncCategoriesFor は、招待 claims の PC に返すカテゴリの今の状態を読む。記事の印は、その PC が読める記事のものだけを返す。
func (s *Server) syncCategoriesFor(c echo.Context, claims *auth.Claims, req *SyncRequest) (*SyncCategories, error) {
	now := s.now()
	return syncCategories(c.Request().Context(), s.db, req.KnownCategories, func(p *SyncPendingArticle) bool {
		return checkSyncArticleAccess(claims, &article.Article{Status: p.Status, PublishedAt: p.PublishedAt, AuthorID: p.AuthorID}, now) == nil
	})
}

// syncStageProposal は公開中・予約中（または校閲待ち）の記事に対する変更案を mcp.Proposal として保存する。
// 公開サーバーの本番記事は書き換えず、編集者が「変更案」一覧で差分を確認して採用・公開できるようにする。
//
// 案にできるのは、差分の画面に出るタイトル・抜粋・本文・アイキャッチ画像だけ（スラッグ・カテゴリ・種類・言語・翻訳グループ・
// 原文の記事は、送られても案に入れない）。保存は AI アプリ（MCP）と共通の規則（mcp.SaveProposalIn）で、同じ人が同期で出した
// 前の案だけを置き換え、ほかのユーザーの案や、同じ人でも AI アプリから出した案があれば、黙って置き換えずに 409 を返す。
// 案の提出は編集中の印（チェックアウト）を確かめず、外しもしない。書き手がほかの人の公開前の記事（校閲待ち・予約中）に出せば、
// 編集ロックを取る前に 403 で断る（checkSyncArticleAccess）。
func (s *Server) syncStageProposal(c echo.Context, claims *auth.Claims, req *SyncRequest, responseAction string) error {
	p, err := s.parseSyncArticlePayload(req)
	if err != nil {
		return err
	}
	in, title, id, featuredImage := p.in, p.title, p.id, p.featuredImage
	if id == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "article_id を指定してください")
	}

	ctx := c.Request().Context()
	// 書き手がほかの人の公開前の記事を指したら、編集ロックを取る前に断る（ロックの後にも読み直して確かめる）。
	if _, err := s.syncAccessibleArticle(c, claims, id); err != nil {
		return err
	}
	userID, err := s.syncUser(ctx, claims)
	if err != nil {
		return err
	}

	release, err := s.lockForSync(ctx, id, userID)
	if err != nil {
		return err
	}
	defer release()

	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) || (err == nil && a.Status == article.StatusDeleted) {
		return syncArticleNotFound()
	} else if err != nil {
		return err
	}
	if err := checkSyncArticleAccess(claims, a, s.now()); err != nil {
		return err
	}
	if a.Status != article.StatusPublished && a.Status != article.StatusReview {
		return echo.NewHTTPError(http.StatusConflict, "変更案を提出できるのは公開中・予約中・校閲待ちの記事だけです（現在: "+statusLabel(article.ViewStatus(a, s.now()))+"）")
	}
	stored, err := storedSyncArticle(ctx, s.db, a.ID)
	if err != nil {
		return err
	}
	readFP := stored.fingerprint()
	if req.BaseUpdatedAt == nil || !a.UpdatedAt.Equal(*req.BaseUpdatedAt) {
		return s.syncConflict(c, a)
	}
	if req.BaseFingerprint != "" && req.BaseFingerprint != readFP {
		return s.syncConflict(c, a)
	}
	expectedFP := req.BaseFingerprint
	if expectedFP == "" {
		expectedFP = readFP
	}

	if syncBeforeArticleWrite != nil {
		syncBeforeArticleWrite(a.ID)
	}
	urls, err := s.saveSyncImages(req.Images)
	if err != nil {
		return err
	}

	md := normalizeNewlines(in.ContentMarkdown)
	excerpt := strings.TrimSpace(normalizeNewlines(in.Excerpt))
	changes := mcp.ProposalChanges{}
	if title != a.Title {
		changes.Title = &title
	}
	if md != a.ContentMarkdown {
		changes.ContentMarkdown = &md
	}
	if excerpt != a.Excerpt {
		changes.Excerpt = &excerpt
	}
	if featuredImage != nil && *featuredImage != a.FeaturedImage {
		changes.FeaturedImage = featuredImage
	}
	if changes.Empty() {
		changes.Title = &title
	}

	prop := mcp.Proposal{
		ArticleID:  a.ID,
		Kind:       mcp.ProposalEdit,
		ProposedBy: userID,
		Channel:    mcp.ProposalChannelSync,
		CreatedAt:  s.now().UTC().Truncate(time.Second),
		Changes:    changes,
	}

	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("server: sync stage proposal: %w", err)
	}
	defer tx.Rollback()
	cur, err := storedSyncArticle(ctx, tx, a.ID)
	if err != nil {
		return err
	}
	if expectedFP == "" || expectedFP != cur.fingerprint() {
		_ = tx.Rollback()
		curArt, gerr := s.articles.GetByID(a.ID)
		if gerr != nil {
			return gerr
		}
		return s.syncConflict(c, curArt)
	}
	if _, err := mcp.SaveProposalIn(ctx, tx, &prop); errors.Is(err, mcp.ErrProposalPending) {
		return syncProposalPending()
	} else if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("server: sync commit proposal: %w", err)
	}

	ref, err := s.syncArticleRef(ctx, a)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, SyncSubmitResponse{
		Action:     responseAction,
		Created:    false,
		Proposed:   true,
		ProposalID: prop.ID,
		Article:    ref,
		Images:     urls,
	})
}

// syncProposalPending は、記事に別の人（ほかのユーザーや AI アプリ）の確認待ちの変更案があるときの 409（mcp.ErrProposalPending）。
// 案は黙って置き換えず、編集者が先に確かめて採用・破棄してから、もう一度出してもらう。
func syncProposalPending() error {
	return echo.NewHTTPError(http.StatusConflict, map[string]any{
		"message": "この記事には、別の人や AI アプリからの確認待ちの変更案があります。編集者が確認して採用・破棄した後に、もう一度出してください",
		"code":    "proposal_pending",
	})
}

// syncPullArticle は記事 article_id 1件を、本文と、公開サーバーにある参照画像のファイル名とともに返す（PC の食い違いの画面の
// 「サーバー版を取り込む」）。編集者以上はどの記事も、書き手は自分の記事と公開中（予約中を除く）の記事だけを読め、ほかの人の
// 公開前の記事は 403 で断る（checkSyncArticleAccess）。書き手の招待でも使うため、確認待ちの変更案は添えない（案は編集者以上が
// fetch_proposal で読む）。記事が無ければ（削除済みを含む）404 を返す。
func (s *Server) syncPullArticle(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	id, err := syncArticleIDFrom(req)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	var p SyncPendingArticle
	err = s.db.GetContext(ctx, &p, syncPendingSelect+`WHERE a.id = ?`, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && p.Status == article.StatusDeleted) {
		return syncArticleNotFound()
	} else if err != nil {
		return fmt.Errorf("server: sync pull article: %w", err)
	}
	now := s.now()
	if err := checkSyncArticleAccess(claims, &article.Article{Status: p.Status, PublishedAt: p.PublishedAt, AuthorID: p.AuthorID}, now); err != nil {
		return err
	}
	if !(&article.Article{CheckedOutBy: p.CheckedOutBy, CheckedOutAt: p.CheckedOutAt}).IsCheckedOut(now) {
		p.CheckedOutBy, p.CheckedOutClient, p.CheckedOutAt = "", "", nil
	}
	images := []string{}
	for _, hash := range referencedImageHashes(p.ContentMarkdown + "\n" + p.imageURL()) {
		for _, variant := range remoteImageVariants {
			name := hash + "-" + variant + ".webp"
			if _, err := os.Stat(filepath.Join(s.cfg.UploadDir, name)); err == nil {
				images = append(images, name)
			}
		}
	}
	return c.JSON(http.StatusOK, SyncPullArticleResponse{Action: SyncActionPullArticle, Article: p, Images: images, ExternalSite: s.externalSite()})
}

// syncPublishArticle は校閲待ちの記事を公開する。article と images がある場合は内容も更新してから直接公開する。
// 記事が無ければ 404、校閲待ちでなければ 409、他のユーザーが管理画面で編集中なら 409 を返す。
func (s *Server) syncPublishArticle(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	if req.Article != nil {
		return s.syncSaveRemoteArticle(c, claims, req, true, SyncActionPublishArticle)
	}
	id, err := syncArticleIDFrom(req)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	userID, err := s.syncUser(ctx, claims)
	if err != nil {
		return err
	}
	release, err := s.lockForSync(ctx, id, userID)
	if err != nil {
		return err
	}
	defer release()

	// handleApprovePublish と同じく、使えないスラッグのページは状態を変える前に断る。
	if a, err := s.articles.GetByID(id); err == nil && s.reservedPage(a) {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, i18n.Translate(string(i18n.JA), "reserved_page_slug", a.Slug))
	} else if err != nil && !errors.Is(err, article.ErrNotFound) {
		return err
	} else if err == nil {
		if stop, err := s.verifySyncPartialPreconditions(c, claims, a, req, s.now()); stop {
			return err
		}
	}

	now := time.Now().UTC()
	// 一度公開した記事を再承認した場合は、最初の公開日時を保つ（handleApprovePublish と同じ扱い）。
	res, err := s.db.ExecContext(ctx, `UPDATE articles SET status = ?, published_at = COALESCE(published_at, ?),
			scheduled_at = NULL, updated_at = ?, last_edited_by = ?, version = version + 1 WHERE id = ? AND status = ?`,
		article.StatusPublished, now, now, userID, id, article.StatusReview)
	if err != nil {
		return fmt.Errorf("server: sync publish: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("server: sync publish: %w", err)
	}
	a, err := s.articles.GetByID(id)
	if err != nil {
		return err
	}
	if n == 0 {
		return echo.NewHTTPError(http.StatusConflict, "校閲待ちの記事ではありません（現在: "+statusLabel(a.Status)+"）")
	}
	s.reindexArticle(c, id)
	s.trackScheduled(c, id)
	s.clearSyncCheckout(c, a)
	s.syncSnapshot(c, a, userID, "同期で承認・公開")
	if article.IsVisible(a, s.now()) {
		s.scheduleSiteChangedHook()
	}

	ref, err := s.syncArticleRef(ctx, a)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, SyncPublishResponse{Action: SyncActionPublishArticle, Article: ref, ExternalSite: s.externalSite()})
}

// verifySyncPartialPreconditions checks active checkout, required BaseUpdatedAt, and optional BaseFingerprint.
// It returns stop=true when the caller must stop (either an error is returned or a conflict response was already written).
func (s *Server) verifySyncPartialPreconditions(c echo.Context, claims *auth.Claims, a *article.Article, req *SyncRequest, now time.Time) (bool, error) {
	if err := checkSyncCheckout(a, syncActorName(claims), req.ClientID, req.Force, now); err != nil {
		return true, err
	}
	if req.BaseUpdatedAt == nil || !a.UpdatedAt.Equal(*req.BaseUpdatedAt) {
		return true, s.syncConflict(c, a)
	}
	if req.BaseFingerprint != "" {
		stored, serr := storedSyncArticle(c.Request().Context(), s.db, a.ID)
		if serr != nil {
			return true, serr
		}
		if req.BaseFingerprint != stored.fingerprint() {
			return true, s.syncConflict(c, a)
		}
	}
	return false, nil
}

// syncArticleIDFrom は article_id を検査して返す。空なら 400、形式が正しくなければ 400 を返す。
func syncArticleIDFrom(req *SyncRequest) (string, error) {
	id := strings.TrimSpace(req.ArticleID)
	if id == "" {
		return "", echo.NewHTTPError(http.StatusBadRequest, "article_id を指定してください")
	}
	if !syncArticleIDPattern.MatchString(id) {
		return "", echo.NewHTTPError(http.StatusBadRequest, "記事 ID の形式が正しくありません")
	}
	return id, nil
}

// syncScheduleArticle は校閲待ちの記事 article_id を、公開日時 publish_at に読者に見え始める予約にし
// （状態は公開、公開日時は publish_at）、検索インデックスに反映する（検索は公開日時で絞るため、時刻まで出ない）。
// 公開サーバーは公開日時を保存するだけで、時刻が来ても何も書き換えない。読者向けのページ・一覧・RSS・
// サイトマップ・検索は、読むたびに公開日時と今の時刻で絞る（article.VisibleCondition）。
//
// publish_at が無ければ 400、今から MinScheduleLead 以上先でなければ 422 を返す。記事が無ければ 404、
// 他のユーザーが編集中なら 409 を返す。読者に見えている記事や、一度公開した記事（公開日時が過去）は、
// 予約にすると見えなくなるため 422 で断る（D9）。それ以外で校閲待ちでなければ 409 を返す。
func (s *Server) syncScheduleArticle(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	id, err := syncArticleIDFrom(req)
	if err != nil {
		return err
	}
	if req.PublishAt == nil || req.PublishAt.IsZero() {
		return echo.NewHTTPError(http.StatusBadRequest, "publish_at を指定してください")
	}
	publishAt := req.PublishAt.UTC()
	if now := s.now().UTC(); publishAt.Before(now.Add(MinScheduleLead)) {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "予約の日時には、今から1分以上先の日時を指定してください")
	}
	ctx := c.Request().Context()
	userID, err := s.syncUser(ctx, claims)
	if err != nil {
		return err
	}
	release, err := s.lockForSync(ctx, id, userID)
	if err != nil {
		return err
	}
	defer release()

	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return syncArticleNotFound()
	} else if err != nil {
		return err
	}
	// ロックの獲得を待つ間に時刻が進むため、読み直した記事と同じ時刻で判定する。
	now := s.now().UTC()
	switch {
	case article.IsVisible(a, now):
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "この記事はすでに公開中のため、予約にできません")
	case a.Status == article.StatusReview && a.PublishedAt != nil && !a.PublishedAt.After(now):
		return echo.NewHTTPError(http.StatusUnprocessableEntity,
			"一度公開した記事は予約にできません。予約せずに公開してください（最初の公開日時のまま公開します）")
	case a.Status != article.StatusReview:
		return echo.NewHTTPError(http.StatusConflict, "校閲待ちの記事ではありません（現在: "+statusLabel(article.ViewStatus(a, now))+"）")
	case s.reservedPage(a):
		// publish_article と同じく、使えないスラッグのページは状態を変える前に断る。
		return echo.NewHTTPError(http.StatusUnprocessableEntity, i18n.Translate(string(i18n.JA), "reserved_page_slug", a.Slug))
	}
	if stop, err := s.verifySyncPartialPreconditions(c, claims, a, req, now); stop {
		return err
	}

	// 条件を UPDATE にも書き、確かめてから書き込むまでの間に状態や公開日時が変わっていれば書き込まない。
	res, err := s.db.ExecContext(ctx, `UPDATE articles SET status = ?, published_at = ?, scheduled_at = NULL, updated_at = ?, last_edited_by = ?, version = version + 1
			WHERE id = ? AND status = ? AND (published_at IS NULL OR julianday(published_at) > julianday(?))`,
		article.StatusPublished, publishAt, now, userID, id, article.StatusReview, now)
	if err != nil {
		return fmt.Errorf("server: sync schedule: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("server: sync schedule: %w", err)
	}
	if a, err = s.articles.GetByID(id); err != nil {
		return err
	}
	if n == 0 {
		return echo.NewHTTPError(http.StatusConflict, "校閲待ちの記事ではありません（現在: "+statusLabel(article.ViewStatus(a, now))+"）")
	}
	s.reindexArticle(c, id)
	s.trackScheduled(c, id)
	s.clearSyncCheckout(c, a)
	s.syncSnapshot(c, a, userID, "同期で承認・予約")

	ref, err := s.syncArticleRef(ctx, a)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, SyncPublishResponse{Action: SyncActionScheduleArticle, Article: ref})
}

// syncUnscheduleArticle は予約中の記事 article_id を校閲待ちに戻し、公開日時を消す。予約中の記事の公開日時は
// 未来で、一度公開した記事は予約にできない（syncScheduleArticle・article.Service.Save）ため、予約中の記事は
// 読者に見えたことが無く、消してよい（再び承認すると、そのときの日時が公開日時になる）。
// 記事が無ければ 404、他のユーザーが編集中なら 409、予約中でなければ（公開日時を過ぎて公開された記事を含む）409 を返す。
func (s *Server) syncUnscheduleArticle(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	id, err := syncArticleIDFrom(req)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	userID, err := s.syncUser(ctx, claims)
	if err != nil {
		return err
	}
	release, err := s.lockForSync(ctx, id, userID)
	if err != nil {
		return err
	}
	defer release()

	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return syncArticleNotFound()
	} else if err != nil {
		return err
	}
	now := s.now().UTC()
	if stop, err := s.verifySyncPartialPreconditions(c, claims, a, req, now); stop {
		return err
	}

	// 公開日時を過ぎて読者に見え始めた記事は、取り消すと見えなくなるため戻さない（条件は article.ScheduledCondition）。
	res, err := s.db.ExecContext(ctx, `UPDATE articles SET status = ?, published_at = NULL, scheduled_at = NULL, updated_at = ?, last_edited_by = ?, version = version + 1
			WHERE id IN (SELECT a.id FROM articles a WHERE a.id = ? AND `+article.ScheduledCondition+`)`,
		article.StatusReview, now, userID, id, article.StatusPublished, now)
	if err != nil {
		return fmt.Errorf("server: sync unschedule: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("server: sync unschedule: %w", err)
	}
	a, err = s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return syncArticleNotFound()
	} else if err != nil {
		return err
	}
	if n == 0 {
		if article.IsVisible(a, now) {
			return echo.NewHTTPError(http.StatusConflict, "予約の時刻を過ぎ、すでに公開されています。予約は取り消せません")
		}
		return echo.NewHTTPError(http.StatusConflict, "予約中の記事ではありません（現在: "+statusLabel(article.ViewStatus(a, now))+"）")
	}
	s.reindexArticle(c, id)
	s.trackScheduled(c, id)
	s.syncSnapshot(c, a, userID, "同期で予約を取り消し")

	ref, err := s.syncArticleRef(ctx, a)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, SyncPublishResponse{Action: SyncActionUnscheduleArticle, Article: ref})
}

// syncUnpublishArticle は公開先の記事を下書きに戻す。公開日時が過去なら初回公開日時として保持し、
// 未来なら予約を取り消すため消す。記事が無く、他のユーザーが編集中または更新競合なら 404/409 を返す。
func (s *Server) syncUnpublishArticle(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	id, err := syncArticleIDFrom(req)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	userID, err := s.syncUser(ctx, claims)
	if err != nil {
		return err
	}
	release, err := s.lockForSync(ctx, id, userID)
	if err != nil {
		return err
	}
	defer release()

	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) || (err == nil && a.Status == article.StatusDeleted) {
		return syncArticleNotFound()
	} else if err != nil {
		return err
	}
	now := s.now().UTC()
	if stop, err := s.verifySyncPartialPreconditions(c, claims, a, req, now); stop {
		return err
	}
	// 読者に見えていた記事を下書きに戻したときだけ、ほかのサイトに知らせる（予約中の記事は見えていない）。
	wasVisible := article.IsVisible(a, now)

	// ゴミ箱の記事を下書きに戻さないよう、書き込みでも状態を確かめる（確かめた後にゴミ箱へ移された場合も含む）。
	res, err := s.db.ExecContext(ctx, `UPDATE articles SET status = ?,
		published_at = CASE WHEN published_at IS NOT NULL AND julianday(published_at) > julianday(?) THEN NULL ELSE published_at END,
		scheduled_at = NULL, updated_at = ?, last_edited_by = ?, version = version + 1 WHERE id = ? AND status <> ?`,
		article.StatusDraft, now, now, userID, id, article.StatusDeleted)
	if err != nil {
		return fmt.Errorf("server: sync unpublish: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("server: sync unpublish: %w", err)
	} else if n == 0 {
		return syncArticleNotFound()
	}
	a, err = s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return syncArticleNotFound()
	} else if err != nil {
		return err
	}
	s.reindexArticle(c, id)
	s.trackScheduled(c, id)
	s.syncSnapshot(c, a, userID, "同期で下書きに戻す")
	if wasVisible {
		s.scheduleSiteChangedHook()
	}
	ref, err := s.syncArticleRef(ctx, a)
	if err != nil {
		return err
	}
	// 下書きに戻した後の印を返し、PC が次に送るときの照合の基準にできるようにする（ロックを持ったまま読む）。
	stored, err := storedSyncArticle(ctx, s.db, id)
	if err != nil {
		return fmt.Errorf("server: sync unpublish: %w", err)
	}
	return c.JSON(http.StatusOK, SyncPublishResponse{Action: SyncActionUnpublishArticle, Article: ref, Fingerprint: stored.fingerprint()})
}

// checkSyncTrashAccess は、トークンの立場で記事 a をゴミ箱へ移せるかを確かめる。編集者以上はどの記事も、書き手は自分の公開前の
// 記事だけを移せる（ほかの人の公開前の記事は 403）。公開中・予約中の記事は読者に見えている（見え始める）ため、公開の権限が
// 要る（403）。
func checkSyncTrashAccess(claims *auth.Claims, a *article.Article, now time.Time) error {
	if err := checkSyncArticleAccess(claims, a, now); err != nil {
		return err
	}
	if a.Status == article.StatusPublished && !auth.CanPublish(claims.Role) {
		return echo.NewHTTPError(http.StatusForbidden, "公開中・予約中の記事をゴミ箱へ移すには、公開の権限が必要です")
	}
	return nil
}

// syncDeleteArticle は記事 article_id を公開サーバーのゴミ箱へ移す（SyncActionDeleteArticle）。予約中の未来の公開日時と
// 編集中の印は消し（PC の article.SoftDelete と同じ）、検索・予約の記録を更新する。読者に見えていた記事なら、ほかのサイトに
// 知らせる。記事が無い・すでにゴミ箱にあるときは何も変えずに成功を返す。
func (s *Server) syncDeleteArticle(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	id, err := syncArticleIDFrom(req)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	res := SyncTrashResponse{Action: SyncActionDeleteArticle, ArticleID: id}
	a, done, err := s.syncDeleteTarget(ctx, s.db, claims, id)
	if done || err != nil {
		return syncTrashReply(c, res, a, err)
	}
	userID, err := s.syncUser(ctx, claims)
	if err != nil {
		return err
	}
	release, err := s.lockForSync(ctx, id, userID)
	if err != nil {
		return err
	}
	defer release()
	if syncBeforeArticleWrite != nil {
		syncBeforeArticleWrite(id)
	}
	// 同じ招待の別の PC も同じ編集ロックを持てる。書き込みと同じトランザクションで権限・印・版を確かめる。
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if a, done, err = s.syncDeleteTarget(ctx, tx, claims, id); done || err != nil {
		return syncTrashReply(c, res, a, err)
	}
	if err := s.locker.RequireHeldIn(ctx, tx, id, userID); err != nil {
		if errors.Is(err, lock.ErrNotLockHolder) {
			return echo.NewHTTPError(http.StatusConflict, syncLockLostMessage)
		}
		return err
	}
	now := s.now().UTC()
	if err := checkSyncCheckout(a, syncActorName(claims), req.ClientID, req.Force, now); err != nil {
		return err
	}
	stored, err := storedSyncArticle(ctx, tx, id)
	if err != nil {
		return err
	}
	if req.UnpublishedOnly && requiresPublisher(a.Status) || req.BaseUpdatedAt == nil || !stored.UpdatedAt.Equal(*req.BaseUpdatedAt) ||
		req.BaseFingerprint == "" || req.BaseFingerprint != stored.fingerprint() {
		_ = tx.Rollback()
		return syncConflictReply(c, stored)
	}
	// 読者に見えていた記事をゴミ箱へ移したときだけ、ほかのサイトに知らせる（予約中の記事は見えていない）。
	wasVisible := article.IsVisible(a, now)
	if _, err := tx.ExecContext(ctx, `UPDATE articles SET status = ?,
		published_at = CASE WHEN published_at IS NOT NULL AND julianday(published_at) > julianday(?) THEN NULL ELSE published_at END,
		scheduled_at = NULL, checked_out_by = '', checked_out_client = '', checked_out_at = NULL,
		updated_at = ?, last_edited_by = ?, version = version + 1 WHERE id = ? AND status <> ?`,
		article.StatusDeleted, now, now, userID, id, article.StatusDeleted); err != nil {
		return fmt.Errorf("server: sync delete article: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.reindexArticle(c, id)
	s.trackScheduled(c, id)
	if wasVisible {
		s.scheduleSiteChangedHook()
	}
	res.Changed, res.Status = true, article.StatusDeleted
	return c.JSON(http.StatusOK, res)
}

// syncRestoreArticle は公開サーバーのゴミ箱の記事 article_id を下書きに戻す（SyncActionRestoreArticle）。記事が無ければ 404、
// 同じ翻訳グループの同じ言語の記事がゴミ箱の外にあれば 409（SyncRestoreConflictCode）を返す。ゴミ箱に無ければ何も変えずに
// 今の状態を返す。どちらも、応答には記事の更新日時と同期する項目の印を添える。
func (s *Server) syncRestoreArticle(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	id, err := syncArticleIDFrom(req)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return syncArticleNotFound()
	} else if err != nil {
		return err
	}
	// ゴミ箱の記事は読者に見えないため、書き手が戻せるのは自分の記事だけ（ゴミ箱に無い記事は今の状態を返すだけ）。
	if err := checkSyncArticleAccess(claims, a, s.now()); err != nil {
		return err
	}
	userID, err := s.syncUser(ctx, claims)
	if err != nil {
		return err
	}
	release, err := s.lockForSync(ctx, id, userID)
	if err != nil {
		return err
	}
	defer release()
	changed := false
	err = s.articles.RestoreFromTrash(id)
	switch {
	case err == nil:
		changed = true
		if _, err := s.db.ExecContext(ctx, `UPDATE articles SET last_edited_by = ? WHERE id = ?`, userID, id); err != nil {
			return fmt.Errorf("server: sync restore article: %w", err)
		}
		s.reindexArticle(c, id)
	case errors.Is(err, article.ErrNotFound):
		return syncArticleNotFound()
	case errors.Is(err, article.ErrRestoreConflict):
		return echo.NewHTTPError(http.StatusConflict, map[string]any{
			"message": "同じ記事の同じ言語の版がゴミ箱の外にあるため、ゴミ箱から戻せません",
			"code":    SyncRestoreConflictCode,
		})
	case !errors.Is(err, article.ErrNotInTrash):
		return err
	}
	a, err = s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return syncArticleNotFound()
	} else if err != nil {
		return err
	}
	// 戻した後（ゴミ箱に無かったときは今）の印を返し、PC が次に送るときの照合の基準にできるようにする（ロックを持ったまま読む）。
	stored, err := storedSyncArticle(ctx, s.db, id)
	if err != nil {
		return fmt.Errorf("server: sync restore article: %w", err)
	}
	return c.JSON(http.StatusOK, SyncTrashResponse{Action: SyncActionRestoreArticle, ArticleID: id, Changed: changed,
		Status: a.Status, UpdatedAt: &a.UpdatedAt, Fingerprint: stored.fingerprint()})
}

// syncPurgeArticle は公開サーバーのゴミ箱の記事 article_id を完全に削除する（SyncActionPurgeArticle）。版の履歴・コメント・
// 添付資料も消える（PC の「完全に削除」と同じ afterPurge）。記事が無ければ何も変えずに成功を返し、ゴミ箱に無ければ 409 で断る。
// ほかの人が公開サーバーの管理画面で開いている（編集ロック）記事も 409 で断る（PC の「完全に削除」と同じ）。
func (s *Server) syncPurgeArticle(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	id, err := syncArticleIDFrom(req)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	res := SyncTrashResponse{Action: SyncActionPurgeArticle, ArticleID: id}
	a, err := s.articles.GetByID(id)
	switch {
	case errors.Is(err, article.ErrNotFound):
		return c.JSON(http.StatusOK, res)
	case err != nil:
		return err
	case a.Status != article.StatusDeleted:
		return echo.NewHTTPError(http.StatusConflict, "ゴミ箱に無い記事は完全に削除できません")
	}
	userID, err := s.syncUser(ctx, claims)
	if err != nil {
		return err
	}
	release, err := s.lockForSync(ctx, id, userID)
	if err != nil {
		return err
	}
	defer release()
	purged, err := s.articles.HardDelete(id)
	switch {
	case errors.Is(err, article.ErrNotFound):
		return c.JSON(http.StatusOK, res)
	case errors.Is(err, article.ErrNotInTrash):
		return echo.NewHTTPError(http.StatusConflict, "ゴミ箱に無い記事は完全に削除できません")
	case err != nil:
		return err
	}
	s.afterPurge(c.Logger(), purged)
	res.Changed = true
	return c.JSON(http.StatusOK, res)
}

// syncDeleteTarget は delete_article の対象の記事 id を読み、トークンの立場で扱えるか（checkSyncTrashAccess）を確かめる。
// 記事が無いか、すでにゴミ箱にあれば done を返す（何も変えずに成功を返す）。
func (s *Server) syncDeleteTarget(ctx context.Context, q sqlx.QueryerContext, claims *auth.Claims, id string) (*article.Article, bool, error) {
	a, err := article.GetByIDIn(ctx, q, id)
	if errors.Is(err, article.ErrNotFound) {
		return nil, true, nil
	} else if err != nil {
		return nil, true, err
	}
	if err := checkSyncTrashAccess(claims, a, s.now()); err != nil {
		return nil, true, err
	}
	return a, a.Status == article.StatusDeleted, nil
}

// syncTrashReply は syncDeleteTarget で終わった要求に答える。err があればそれを、無ければ今の状態（記事 a が無ければ空）を返す。
func syncTrashReply(c echo.Context, res SyncTrashResponse, a *article.Article, err error) error {
	if err != nil {
		return err
	}
	if a != nil {
		res.Status = a.Status
	}
	return c.JSON(http.StatusOK, res)
}

// syncFetchSettings は公開サイトの表示に使う基本設定と、すべてのカテゴリを返す。
//
// 「公開したら知らせる URL」は秘密の値のため、設定を反映できる立場（管理者）のトークンにだけ返す（管理者の PC が参加したときに
// 取り込み、次の「公開サーバーへ反映する」で消してしまわないようにする）。
func (s *Server) syncFetchSettings(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	siteName := s.getSetting("site_name", "")
	siteNameEn := s.getSetting("site_name_en", s.getSiteNameEn())
	siteDescription := s.getSetting("site_description", s.getSiteDescription())
	siteDescriptionEn := s.getSetting("site_description_en", "")
	copyright := s.getSetting("copyright", "")
	analyticsTag := s.getSetting("analytics_tag", "")
	baseURL := s.getSetting("base_url", s.getBaseURL())
	multilingual := s.isMultilingualEnabled()
	showAuthor := s.getShowAuthor()
	ogDesign := s.ogImageDesign()
	externalSite := s.externalSiteURL()
	settings := &SyncSettings{
		SiteName:            &siteName,
		SiteNameEn:          &siteNameEn,
		SiteDescription:     &siteDescription,
		SiteDescriptionEn:   &siteDescriptionEn,
		Copyright:           &copyright,
		AnalyticsTag:        &analyticsTag,
		BaseURL:             &baseURL,
		MultilingualEnabled: &multilingual,
		ShowAuthor:          &showAuthor,
		OGImageDesign:       &ogDesign,
		ExternalSiteURL:     &externalSite,
	}
	if auth.CanSyncSettings(claims.Role) {
		hook := s.getSetting(settingDeployHookURL, "")
		settings.DeployHookURL = &hook
	}
	categories, err := s.syncCategoriesFor(c, claims, req)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, SyncFetchSettingsResponse{Action: SyncActionFetchSettings, Settings: settings, Categories: *categories})
}

// syncSettings は基本設定のうち指定された項目を検査して保存し、サーバーのメモリ上の設定にも反映する。
// 管理画面の「基本設定」と同じ settings のキーを使う。サイト構成（メニュー・トップページ・カード）は
// 指定された項目だけを保存済みの値に重ね、管理画面の「サイト構成」と同じ検査をしてから保存する。
// どれかの項目が不正なら、何も保存せずに 422 を返す。
//
// ThemePackage（独自テーマのファイル）が付いていれば、テーマを作業ディレクトリに展開・検証し（不正なら 422）、
// 設定を書き込むトランザクションの中で配置してカタログを読み直してから確定する。確定に失敗したら配置したテーマを
// 元に戻す（themeMu の中で行い、ほかの取り込み・反映と重ならない）。元に戻せなかったとき・途中でプロセスが
// 止まったときは、テーマのファイルだけが無いか新しい版になることがある。元のデータは PC にあるため、PC から
// もう一度反映して揃える（自動の復旧はしない）。
func (s *Server) syncSettings(c echo.Context, req *SyncRequest) error {
	in := req.Settings
	if in == nil {
		return echo.NewHTTPError(http.StatusBadRequest, "settings を指定してください")
	}
	if in.ThemePackage != nil && in.Theme == nil {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "独自テーマのファイル（theme_package）を送るときは theme も指定してください")
	}
	ctx := c.Request().Context()
	type update struct{ key, value string }
	var updates []update
	texts := []struct {
		key, label string
		value      *string
		limit      int
	}{
		{"site_name", "サイト名", in.SiteName, maxSettingRunes},
		{"site_name_en", "サイト名（英語）", in.SiteNameEn, maxSettingRunes},
		{"site_description", "サイトの説明", in.SiteDescription, maxSettingRunes},
		{"site_description_en", "サイトの説明（英語）", in.SiteDescriptionEn, maxSettingRunes},
		{"copyright", "著作権表記", in.Copyright, maxSettingRunes},
		{"analytics_tag", "解析タグ", in.AnalyticsTag, maxAnalyticsTagRunes},
	}
	for _, t := range texts {
		if t.value == nil {
			continue
		}
		value := strings.TrimSpace(normalizeNewlines(*t.value))
		if utf8.RuneCountInString(value) > t.limit {
			return echo.NewHTTPError(http.StatusUnprocessableEntity, fmt.Sprintf("%sは%d文字以内で指定してください", t.label, t.limit))
		}
		// 管理画面の保存と同じく、空のサイト名は既定のサイト名にする。
		if t.key == "site_name" && value == "" {
			value = DefaultSiteName
		}
		updates = append(updates, update{t.key, value})
	}
	// publicURL は保存後の公開サイトの URL（「読者が見るサイト」の検査に使う）。
	publicURL := s.getSetting("base_url", s.getBaseURL())
	if in.BaseURL != nil {
		baseURL, err := normalizeSyncBaseURL(*in.BaseURL)
		if err != nil {
			return err
		}
		// 「読者が見るサイト」も送られた要求は、下で保存後の組み合わせを確かめる。
		if in.ExternalSiteURL == nil && s.isReaderSite(baseURL) {
			return echo.NewHTTPError(http.StatusUnprocessableEntity, s.readerSiteMessage(string(language(c))))
		}
		publicURL = baseURL
		updates = append(updates, update{"base_url", baseURL})
	}
	for _, b := range []struct {
		key   string
		value *bool
	}{
		{settingShowFrontCardImages, in.ShowFrontCardImages},
		{settingShowArticleCardImages, in.ShowArticleCardImages},
		{settingShowRelatedCardImages, in.ShowRelatedCardImages},
	} {
		if b.value != nil {
			updates = append(updates, update{b.key, formatSettingBool(*b.value)})
		}
	}
	// 多言語対応の ON/OFF は、管理画面の基本設定の保存と同じ形（"1"・"0"）で保存する。
	if in.MultilingualEnabled != nil {
		flag := "0"
		if *in.MultilingualEnabled {
			flag = "1"
		}
		updates = append(updates, update{settingMultilingualEnabled, flag})
	}
	if in.ShowAuthor != nil {
		// 管理画面の基本設定の保存と同じ形（"1" / "0"）で保存する。
		updates = append(updates, update{settingShowAuthor, formatShowAuthor(*in.ShowAuthor)})
	}
	if in.OGImageDesign != nil {
		// 管理画面の基本設定の保存と同じく、知らない値は既定のデザインにして保存する。
		updates = append(updates, update{settingOGImageDesign, social.NormalizeDesign(*in.OGImageDesign)})
	}
	// AI 機能の ON/OFF（handlers_ai_switch.go）も、基本設定の保存と同じ形で保存する。環境変数 SORUS_AI=off は保存した値より
	// 優先するため、保存しても公開サーバーでは OFF のまま（応答の AIForcedOff で PC に伝える）。
	if in.AIEnabled != nil {
		updates = append(updates, update{settingAIEnabled, formatAIEnabled(*in.AIEnabled)})
	}
	// 「公開したら知らせる URL」「読者が見るサイト」は、PC の「ほかのサイトやアプリで使う」の保存と同じ検査をする（空は消す）。
	if in.DeployHookURL != nil {
		hook := ""
		if strings.TrimSpace(*in.DeployHookURL) != "" {
			var err error
			if hook, err = normalizeDeployHookURL(*in.DeployHookURL); err != nil {
				return echo.NewHTTPError(http.StatusUnprocessableEntity, localizedMessage(c, deployHookErrorKey(err)))
			}
		}
		updates = append(updates, update{settingDeployHookURL, hook})
	}
	if in.ExternalSiteURL != nil {
		site := ""
		if strings.TrimSpace(*in.ExternalSiteURL) != "" {
			var err error
			if site, err = s.checkExternalSiteURL(c, *in.ExternalSiteURL, publicURL); err != nil {
				return echo.NewHTTPError(http.StatusUnprocessableEntity, localizedMessage(c, externalSiteErrorKey(err)))
			}
		}
		updates = append(updates, update{settingExternalSiteURL, site})
	}
	if in.SiteOGImage != nil {
		if err := s.validateSyncSiteOGImage(in.SiteOGImage); err != nil {
			return err
		}
	}
	if err := validateCategoryChanges(in.CategoryChanges); err != nil {
		return err
	}
	hasStructure := in.SiteMenu != nil || in.SiteFooterMenu != nil || in.FrontPage != nil || in.FrontSections != nil
	if len(updates) == 0 && !hasStructure && in.Theme == nil && !in.RevokeAllMCP && in.SiteOGImage == nil && len(in.CategoryChanges) == 0 {
		return echo.NewHTTPError(http.StatusBadRequest, "更新する設定を指定してください")
	}
	// 送られたサイト構成の項目 sent を、保存済みの st に重ねる。
	var sent SiteStructure
	if in.SiteMenu != nil {
		sent.Menu = *in.SiteMenu
	}
	if in.SiteFooterMenu != nil {
		sent.FooterMenu = *in.SiteFooterMenu
	}
	if in.FrontPage != nil {
		sent.FrontPage = strings.TrimSpace(*in.FrontPage)
	}
	if in.FrontSections != nil {
		sent.FrontSections = slices.Clone(*in.FrontSections)
		for i := range sent.FrontSections {
			sent.FrontSections[i].trim()
		}
	}
	overlay := func(st SiteStructure) SiteStructure {
		if in.SiteMenu != nil {
			st.Menu = sent.Menu
		}
		if in.SiteFooterMenu != nil {
			st.FooterMenu = sent.FooterMenu
		}
		if in.FrontPage != nil {
			st.FrontPage = sent.FrontPage
		}
		if in.FrontSections != nil {
			st.FrontSections = sent.FrontSections
		}
		return st
	}
	if hasStructure {
		// 基本設定を書き込む前に検査し、サイト構成が不正なら基本設定も変えない。
		if err := validateSiteStructure(overlay(s.loadSiteStructure(ctx))); err != nil {
			return syncStructureError(err)
		}
	}

	// テーマは最後に検査する（ほかの項目が不正なら、独自テーマのファイルを展開しない）。
	var staged *theme.StagedTheme
	if in.Theme != nil {
		s.themeMu.Lock()
		defer s.themeMu.Unlock()
		if in.ThemePackage != nil {
			var err error
			if staged, err = s.stageSyncTheme(c, *in.Theme, in.ThemePackage); err != nil {
				return err
			}
			defer staged.Close()
			updates = append(updates, update{"theme", staged.Theme.ID})
		} else {
			t, ok := s.themeCatalog().Get(*in.Theme)
			if !ok {
				return echo.NewHTTPError(http.StatusUnprocessableEntity,
					fmt.Sprintf("公開サーバーの SORUS にテーマ「%s」がありません。公開サーバーの SORUS を更新してください", strings.TrimSpace(*in.Theme)))
			}
			updates = append(updates, update{"theme", t.ID})
		}
	}

	// SNS 共有用サムネイルの画像は、設定を書き込む前に置く。設定を確定できなければ、この要求で置いたファイルを消す。
	oldOGImage := s.getSetting(settingSiteOGImage, "")
	var newOGImage, createdOGImage string
	if in.SiteOGImage != nil && in.SiteOGImage.Name != "" {
		newOGImage = UploadURLPrefix + in.SiteOGImage.Name
		var err error
		if createdOGImage, err = s.saveSyncSiteOGImage(in.SiteOGImage); err != nil {
			return err
		}
	}
	committed := false
	defer func() {
		if !committed {
			s.removeSiteOGImage(createdOGImage)
		}
	}()

	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, u := range updates {
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`, u.key, u.value); err != nil {
			return fmt.Errorf("server: sync settings: %w", err)
		}
	}
	if in.SiteOGImage != nil {
		if newOGImage == "" {
			_, err = tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, settingSiteOGImage)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
				ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`, settingSiteOGImage, newOGImage)
		}
		if err != nil {
			return fmt.Errorf("server: sync settings: site og image: %w", err)
		}
	}
	// カテゴリをサイト構成より先に変え、保存済みの構成と送られた構成の両方が、変えた後のスラッグを指すようにする。
	categories, renames, err := applyCategoryChanges(ctx, tx, in.CategoryChanges)
	if err != nil {
		return err
	}
	if _, err := renameStructureCategories(ctx, tx, renames); err != nil {
		return fmt.Errorf("server: sync settings: %w", err)
	}
	if hasStructure {
		slugs, err := sentCategorySlugs(ctx, tx, req.KnownCategories, in.CategoryChanges, categories)
		if err != nil {
			return fmt.Errorf("server: sync settings: %w", err)
		}
		sent.renameCategories(slugs)
		if err := s.saveSiteStructureTx(ctx, tx, overlay(readSiteStructure(ctx, tx))); err != nil {
			return syncStructureError(err)
		}
	}
	var revokedTokens, revokedApps int
	if in.RevokeAllMCP {
		if revokedTokens, revokedApps, err = revokeAllMCPAccess(ctx, tx, s.now()); err != nil {
			return fmt.Errorf("server: sync settings: %w", err)
		}
	}
	if staged != nil {
		if err := s.commitSyncTheme(c, staged); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		if staged != nil {
			c.Logger().Errorf("sync settings: commit: %v", err)
			return s.rollbackSyncTheme(c, staged)
		}
		return fmt.Errorf("server: sync settings: %w", err)
	}
	committed = true
	if in.SiteOGImage != nil && oldOGImage != newOGImage {
		s.removeSiteOGImage(oldOGImage)
	}

	// サーバーメモリ上の設定値も更新する（handleGeneralSettingsSave と同じく、空の BaseURL では上書きしない）。
	for _, u := range updates {
		switch u.key {
		case "site_name":
			s.setSiteName(u.value)
		case "site_name_en":
			s.setSiteNameEn(u.value)
		case "site_description":
			s.setSiteDescription(u.value)
		case "base_url":
			if u.value != "" {
				s.setBaseURL(u.value)
			}
		case settingShowAuthor:
			s.setShowAuthor(u.value == "1")
		}
	}

	current, err := syncCategories(ctx, s.db, req.KnownCategories, nil)
	if err != nil {
		return err
	}
	saved := s.loadSiteStructure(ctx)
	if saved.Menu == nil {
		saved.Menu = []MenuItem{}
	}
	// フッターのサイトマップは、子項目とサイトマップを知っていることを伝えるため、空でも空の配列で返す。
	footer := saved.FooterMenu
	if footer == nil {
		footer = []MenuItem{}
	}
	if saved.FrontSections == nil {
		saved.FrontSections = []FrontSection{}
	}
	multilingual := s.isMultilingualEnabled()
	showAuthor := s.getShowAuthor()
	ogDesign := s.ogImageDesign()
	aiOn := s.aiEnabled()
	if in.RevokeAllMCP {
		c.Logger().Infof("sync api: revoked %d MCP tokens and %d OAuth app connections", revokedTokens, revokedApps)
	}
	var themeResult *SyncThemePackageResult
	if staged != nil {
		themeResult = &SyncThemePackageResult{ID: staged.Theme.ID, SHA256: syncThemeDigest(in.ThemePackage.Archive)}
	}
	externalSite := s.externalSiteURL()
	hookSet := s.getSetting(settingDeployHookURL, "") != ""
	// 公開サイトの表示（サイト名・テーマ・メニューなど）が変わったことを、ほかのサイトに知らせる。
	s.scheduleSiteChangedHook()
	return c.JSON(http.StatusOK, SyncSettingsResponse{
		Action:           SyncActionSyncSettings,
		ThemePackage:     themeResult,
		Categories:       current,
		RevokedMCPTokens: revokedTokens,
		RevokedOAuthApps: revokedApps,
		Settings: SyncSettingsValues{
			SiteName:          s.getSetting("site_name", s.getSiteName()),
			SiteNameEn:        s.getSetting("site_name_en", s.getSiteNameEn()),
			SiteDescription:   s.getSetting("site_description", s.getSiteDescription()),
			SiteDescriptionEn: s.getSetting("site_description_en", ""),
			BaseURL:           s.getSetting("base_url", s.getBaseURL()),
			Copyright:         s.getSetting("copyright", ""),
			AnalyticsTag:      s.getSetting("analytics_tag", ""),
			Theme:             s.themeCatalog().Resolve(s.getSetting("theme", theme.Default)).ID,
			SiteOGImage:       s.getSetting(settingSiteOGImage, ""),
			SiteMenu:          saved.Menu,
			SiteFooterMenu:    &footer,
			FrontPage:         saved.FrontPage,
			FrontSections:     saved.FrontSections,
			// 多言語対応の ON/OFF は、保存した値（無ければ英語の記事の有無から決めた値）を返す。
			MultilingualEnabled: &multilingual,
			ShowAuthor:          &showAuthor,
			OGImageDesign:       &ogDesign,
			// AI 機能は、環境変数の強制 OFF を含めた公開サーバーの実際の状態を返す。
			AIEnabled:       &aiOn,
			AIForcedOff:     s.aiEnvForcedOff(),
			ExternalSiteURL: &externalSite,
			DeployHookSet:   &hookSet,
		},
	})
}

// syncStructureError はサイト構成の検証エラーを 422 にする。それ以外（DB のエラーなど）は内部エラーとして包む。
func syncStructureError(err error) error {
	var se *siteStructureError
	if errors.As(err, &se) {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "サイト構成: "+se.Error())
	}
	return fmt.Errorf("server: sync settings: structure: %w", err)
}

// normalizeSyncBaseURL は BaseURL を検査し、末尾の / を除いて返す。空文字は設定の解除として受け付ける。
// http・https の絶対 URL で、ユーザー情報・クエリ・フラグメントを含まないものだけを許す。
func normalizeSyncBaseURL(raw string) (string, error) {
	v := strings.TrimRight(strings.TrimSpace(raw), "/")
	if v == "" {
		return "", nil
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || utf8.RuneCountInString(v) > maxSettingRunes {
		return "", echo.NewHTTPError(http.StatusUnprocessableEntity, "BaseURL には https://example.com の形式の URL を指定してください")
	}
	return v, nil
}

// syncUser はトークンの jti（claims.ID）に基づく固有のユーザー ID を返す。
// 招待の名前文字列ではなくトークンの一意な jti を利用者ID（sync-tok-<jti>）に結びつけ、
// 名前は表示用（display_name）としてのみ保持する。
// 公開サーバーには管理画面のログインが無いため、作成するユーザーはログインできない（unusablePasswordHash）。
// 記事の執筆者（author_id）と編集ロックの保持者に使う。無効にされたユーザー（is_active = 0）なら 403 を返す。
func (s *Server) syncUser(ctx context.Context, claims *auth.Claims) (string, error) {
	sub := strings.TrimSpace(claims.Subject)
	displayName := sub
	if r := []rune(displayName); len(r) > maxSyncDisplayNameRunes {
		displayName = string(r[:maxSyncDisplayNameRunes])
	}

	userID := syncUserID(claims)

	var id string
	err := s.db.GetContext(ctx, &id, `SELECT id FROM users WHERE id = ? AND is_active = 1`, userID)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("server: sync user: %w", err)
	}

	// 並行する要求が同じユーザーを先に作成した場合は、そのユーザーを使う。
	if _, err := s.db.ExecContext(ctx, `INSERT INTO users (id, username, display_name, password_hash, role, created_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (id) DO UPDATE SET display_name = excluded.display_name`,
		userID, userID, displayName, unusablePasswordHash, claims.Role, time.Now().UTC()); err != nil {
		return "", fmt.Errorf("server: sync user: create: %w", err)
	}
	// 無効にされたユーザー（is_active = 0）は、ここで見つからない。同期 API を使わせない。
	err = s.db.GetContext(ctx, &id, `SELECT id FROM users WHERE id = ? AND is_active = 1`, userID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errSyncUserInactive()
	}
	if err != nil {
		return "", fmt.Errorf("server: sync user: create %s: %w", userID, err)
	}
	return id, nil
}

// syncUserID はトークンの jti に結びつく同期ユーザーの ID を返す。
func syncUserID(claims *auth.Claims) string {
	return syncUserIDPrefix + "tok-" + claims.ID
}

func errSyncUserInactive() error {
	return echo.NewHTTPError(http.StatusForbidden, "このトークンのユーザーは無効にされています")
}

// checkSyncUserActive は、トークンの同期ユーザーが既にあって無効にされている（is_active = 0）なら 403 を返す。
// まだ作られていない（初めて使う）トークンは通す（書き込む操作の syncUser が作る）。
func (s *Server) checkSyncUserActive(ctx context.Context, claims *auth.Claims) error {
	var active bool
	err := s.db.GetContext(ctx, &active, `SELECT is_active FROM users WHERE id = ?`, syncUserID(claims))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("server: sync user active: %w", err)
	case !active:
		return errSyncUserInactive()
	}
	return nil
}

// syncLockLostMessage は、同期の保存が書き込みの直前に編集ロックを失っていた（強制解除・失効）ため、記事を変えなかったときの文。
const syncLockLostMessage = "編集ロックが失効または解除されたため保存できませんでした。もう一度送ってください"

// lockForSync は記事 id の編集ロックを userID で獲得し、操作の後に呼ぶ解放関数を返す。
// 記事が無ければ 404、他のユーザーが管理画面で編集中なら 409 を返す。操作の前から userID がロックを
// 持っていた場合は、解放関数を呼んでもロックを残す。
func (s *Server) lockForSync(ctx context.Context, id, userID string) (func(), error) {
	held := false
	if pre, err := s.locker.Check(ctx, id, userID); err == nil {
		held = pre.IsLocked && pre.IsOwnLock
	}
	info, err := s.locker.Acquire(ctx, id, userID)
	switch {
	case errors.Is(err, lock.ErrArticleNotFound):
		return nil, syncArticleNotFound()
	case errors.Is(err, lock.ErrAlreadyLocked):
		return nil, echo.NewHTTPError(http.StatusConflict, info.UserName+"さんが編集中のため変更できません")
	case err != nil:
		return nil, err
	}
	return func() {
		if !held {
			// 要求が中断されてもロックを残さないよう、キャンセルされない context で解放する。
			_ = s.locker.Release(context.WithoutCancel(ctx), id, userID)
		}
	}, nil
}

// syncSnapshot は記事のリビジョンを userID の操作として記録する。保存自体は成功しているため、
// 失敗してもログに残すだけにする。
func (s *Server) syncSnapshot(c echo.Context, a *article.Article, userID, comment string) {
	if _, _, err := s.revisions.SaveSnapshot(c.Request().Context(), a, userID, comment); err != nil {
		c.Logger().Warnf("revision: snapshot article %s: %v", a.ID, err)
	}
}

// syncArticleRef は記事 a の公開サーバー上の状態を応答用にまとめる。
func (s *Server) syncArticleRef(ctx context.Context, a *article.Article) (SyncArticleRef, error) {
	var category string
	err := s.db.GetContext(ctx, &category, `SELECT slug FROM categories WHERE id = ?`, a.CategoryID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return SyncArticleRef{}, fmt.Errorf("server: sync article: %w", err)
	}
	return SyncArticleRef{
		ID:          a.ID,
		Slug:        a.Slug,
		Status:      a.Status,
		Kind:        a.Kind,
		Category:    category,
		URL:         s.getBaseURL() + a.URL(),
		UpdatedAt:   a.UpdatedAt,
		PublishedAt: a.PublishedAt,
	}, nil
}

// syncActorName は同期 API の要求を出した人の名前（トークンの sub。syncUser が表示名にする値と同じ）を返す。
// 編集中の印（article.Article.CheckedOutBy）にはこの名前を残す。
func syncActorName(claims *auth.Claims) string {
	name := strings.TrimSpace(claims.Subject)
	if r := []rune(name); len(r) > maxSyncDisplayNameRunes {
		name = string(r[:maxSyncDisplayNameRunes])
	}
	return name
}

// checkSyncCheckout は、記事 a にほかの PC の有効な編集中の印があれば 409 を返す。force なら確かめない。
// 印を付けた PC は識別子（clientID、SyncRequest.ClientID）で見分ける。同じ人・同じトークンでも、別の PC の印なら断る。
// 識別子が同じときだけ通す。識別子の無い要求は、印のある記事を通さない。
func checkSyncCheckout(a *article.Article, actor, clientID string, force bool, now time.Time) error {
	if force || !a.IsCheckedOut(now) {
		return nil
	}
	clientID = strings.TrimSpace(clientID)
	if clientID != "" && a.CheckedOutClient == clientID {
		return nil
	}
	msg := a.CheckedOutBy + "さんが PC で編集中のため変更できません"
	if a.CheckedOutBy == actor {
		msg = a.CheckedOutBy + "さんが別の PC で編集中のため変更できません"
	}
	// PC が「引き継ぐ」（force）を出せるよう、理由の種類（code）と編集中の人を添える。
	return echo.NewHTTPError(http.StatusConflict, map[string]any{
		"message":        msg,
		"code":           SyncCheckedOutCode,
		"checked_out_by": a.CheckedOutBy,
	})
}

// syncBeforeArticleWrite はテストだけが設定する。同期で記事を読み、書き込みのトランザクションを始める直前に呼ぶ。
var syncBeforeArticleWrite func(id string)

// syncConflict returns the complete snapshot and its version in one read.
func (s *Server) syncConflict(c echo.Context, a *article.Article) error {
	p, err := storedSyncArticle(c.Request().Context(), s.db, a.ID)
	if err != nil {
		return err
	}
	return syncConflictReply(c, p)
}

func syncConflictReply(c echo.Context, p *SyncPendingArticle) error {
	return c.JSON(http.StatusConflict, SyncConflictResponse{
		Code: SyncConflictCode, Message: "公開サーバーの記事が変わりました。内容を確認してください",
		Article: p.SyncArticle, Category: p.CategoryContent, ServerUpdatedAt: p.UpdatedAt, ServerAuthorName: p.AuthorName,
	})
}

// clearSyncCheckout は提出・公開・予約を終えた記事 a の編集中の印を外す。操作は終わっているため、失敗してもログに残すだけにする。
func (s *Server) clearSyncCheckout(c echo.Context, a *article.Article) {
	if a.CheckedOutBy == "" && a.CheckedOutAt == nil {
		return
	}
	if err := s.articles.ClearCheckout(c.Request().Context(), a.ID); err != nil {
		c.Logger().Warnf("sync: clear checkout of article %s: %v", a.ID, err)
		return
	}
	a.CheckedOutBy, a.CheckedOutClient, a.CheckedOutAt = "", "", nil
}

// decorateSyncPending は fetch_pending で返す記事 p から期限の切れた編集中の印を外し、確認待ちの変更案を添える。
func (s *Server) decorateSyncPending(c echo.Context, p *SyncPendingArticle, now time.Time) error {
	if !(&article.Article{CheckedOutBy: p.CheckedOutBy, CheckedOutAt: p.CheckedOutAt}).IsCheckedOut(now) {
		p.CheckedOutBy, p.CheckedOutClient, p.CheckedOutAt = "", "", nil
	}
	cur := article.Article{ID: p.ID, Title: p.Title, Excerpt: p.Excerpt, ContentMarkdown: p.ContentMarkdown,
		SourceArticleID: sql.NullString{String: p.SourceArticleID, Valid: p.SourceArticleID != ""}}
	summary, err := s.syncProposalSummary(c, &cur)
	if err != nil {
		return err
	}
	p.PendingProposal = summary
	return nil
}

// syncProposalSummary は記事 cur に届いている変更案を、cur に重ねた後のタイトル・抜粋・本文・アイキャッチ画像とともに返す。無ければ nil。
func (s *Server) syncProposalSummary(c echo.Context, cur *article.Article) (*SyncProposalSummary, error) {
	p, err := mcp.LoadProposal(c.Request().Context(), s.db, cur.ID)
	if err != nil || p == nil {
		return nil, err
	}
	names, err := s.userNames(c, []string{p.ProposedBy})
	if err != nil {
		return nil, err
	}
	by := names[p.ProposedBy]
	if by == "" {
		by = unknownSaver
	}
	next := p.Changes.Apply(*cur)
	out := &SyncProposalSummary{
		ID: p.ID, Kind: p.Kind, ProposedBy: by, CreatedAt: p.CreatedAt, Connection: p.Connection,
		HasTitle: p.Changes.Title != nil, HasExcerpt: p.Changes.Excerpt != nil, HasContent: p.Changes.ContentMarkdown != nil,
	}
	if out.HasTitle {
		out.Title = next.Title
	}
	if out.HasExcerpt {
		out.Excerpt = next.Excerpt
	}
	if out.HasContent {
		out.ContentMarkdown = next.ContentMarkdown
	}
	if p.Changes.FeaturedImage != nil {
		out.HasFeaturedImage, out.FeaturedImage = true, next.FeaturedImage
	}
	// 翻訳の案は、差分の画面で原文の状態（変わった・確かめられない）を見せ、その印を記事の版に含める。
	if ps := s.checkProposalSource(c, p, cur); ps != nil {
		out.SourceStatus, out.SourceNote, out.sourceSeen = ps.Status, ps.Note(string(language(c))), ps.Seen
		if ps.Source != nil {
			out.SourceTitle = ps.Source.Title
		}
	}
	return out, nil
}

// syncCheckout は記事 article_id に、要求を出した人が PC の sorus で編集中の印を付ける（付け直すと開始日時を今にする）。
// 記事が無ければ 404、書き手がほかの人の公開前の記事に付けようとすれば編集ロックを取る前に 403（checkSyncArticleAccess）、
// ほかの人の有効な印があれば force を付けない限り 409、ほかの人が編集ロックを持っていれば 409 を返す。
// 印を付けても記事の更新日時は変えない（PC は応答の updated_at を、次の提出の base_updated_at に使う）。
func (s *Server) syncCheckout(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	id, err := syncArticleIDFrom(req)
	if err != nil {
		return err
	}
	actor := syncActorName(claims)
	if actor == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "このトークンには名前（sub）が無いため、編集中の印を付けられません")
	}
	ctx := c.Request().Context()
	if _, err := s.syncAccessibleArticle(c, claims, id); err != nil {
		return err
	}
	userID, err := s.syncUser(ctx, claims)
	if err != nil {
		return err
	}
	release, err := s.lockForSync(ctx, id, userID)
	if err != nil {
		return err
	}
	defer release()
	// ロックの獲得までに状態が変わっていないか読み直して確かめる。
	a, err := s.syncAccessibleArticle(c, claims, id)
	if err != nil {
		return err
	}
	if strings.TrimSpace(req.ClientID) == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "client_id を指定してください")
	}
	now := s.now().UTC()
	if err := checkSyncCheckout(a, actor, req.ClientID, req.Force, now); err != nil {
		return err
	}
	if err := s.articles.SetCheckout(ctx, id, actor, req.ClientID, now); err != nil {
		return fmt.Errorf("server: sync checkout: %w", err)
	}
	if a, err = s.articles.GetByID(id); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, SyncCheckoutResponse{Action: SyncActionCheckout, ArticleID: id,
		CheckedOutBy: a.CheckedOutBy, CheckedOutAt: a.CheckedOutAt, CheckedOutClient: a.CheckedOutClient, UpdatedAt: a.UpdatedAt})
}

// syncReleaseCheckout は記事 article_id の編集中の印を外す。印が無い・期限が切れていても成功とする。
// 記事が無ければ 404、書き手がほかの人の公開前の記事の印を外そうとすれば編集ロックを取る前に 403（checkSyncArticleAccess）、
// ほかの人が編集ロックを持っていれば 409、ほかの人の有効な印は force を付けない限り外さずに 409 を返す。印を確かめて外すのは
// syncCheckout・提出・公開と同じく編集ロックの中で行い、ほかの操作が印を確かめてから書き込むまでの間に外さない。
func (s *Server) syncReleaseCheckout(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	id, err := syncArticleIDFrom(req)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	if _, err := s.syncAccessibleArticle(c, claims, id); err != nil {
		return err
	}
	userID, err := s.syncUser(ctx, claims)
	if err != nil {
		return err
	}
	release, err := s.lockForSync(ctx, id, userID)
	if err != nil {
		return err
	}
	defer release()
	// ロックの獲得までに印や状態が変わっていないか読み直して確かめる。
	a, err := s.syncAccessibleArticle(c, claims, id)
	if err != nil {
		return err
	}
	if err := checkSyncCheckout(a, syncActorName(claims), req.ClientID, req.Force, s.now()); err != nil {
		return err
	}
	if err := s.articles.ClearCheckout(ctx, id); errors.Is(err, article.ErrNotFound) {
		return syncArticleNotFound()
	} else if err != nil {
		return fmt.Errorf("server: sync release checkout: %w", err)
	}
	return c.JSON(http.StatusOK, SyncCheckoutResponse{Action: SyncActionReleaseCheckout, ArticleID: id, UpdatedAt: a.UpdatedAt})
}
