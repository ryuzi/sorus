package server

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
)

// DefaultSyncAPIPath は Config.SyncAPIPath を省略したときの、ローカル CMS と公開サーバーがコンテンツを
// やり取りする同期 API のパス。誰でも推測できるため、公開サーバーでは NewSyncAPIPath で生成した秘匿パスを使う。
const DefaultSyncAPIPath = "/api/sync"

const (
	// secretSyncAPIPathPrefix は NewSyncAPIPath が生成するパスの接頭辞。
	secretSyncAPIPathPrefix = DefaultSyncAPIPath + "-"
	// secretSyncAPIPathBytes は NewSyncAPIPath が生成するパスの乱数部分のバイト数（16進数で32桁）。
	secretSyncAPIPathBytes = 16
	// maxSyncAPIPathLength は同期 API のパスの最大長。
	maxSyncAPIPathLength = 200
)

// syncAPIPathPattern は同期 API のパスに使える形。URL の非予約文字だけの区間を / でつなぐ。
// Echo のルート記法（:param・*）や空の区間（//）を含むパスは拒否する。
var syncAPIPathPattern = regexp.MustCompile(`^(?:/[A-Za-z0-9._~-]+)+$`)

// reservedSyncAPIPathPrefixes は同期 API のパスに使えない、既存の機能が使うパス。
// /admin は公開専用モードで PublicGuardMiddleware が 404 にするため、同期 API に届かない。
var reservedSyncAPIPathPrefixes = []string{
	"/admin", "/static", strings.TrimSuffix(UploadURLPrefix, "/"), strings.TrimSuffix(AttachmentURLPrefix, "/"),
	strings.TrimSuffix(OGImageURLPrefix, "/"), mcp.DefaultBasePath,
}

// ErrInvalidSyncAPIPath は同期 API のパスの形式が正しくないことを示す。
var ErrInvalidSyncAPIPath = errors.New("invalid sync api path")

// NewSyncAPIPath は第三者に推測できない同期 API のパス（/api/sync-<32桁の16進数>）を生成する。
func NewSyncAPIPath() (string, error) {
	buf := make([]byte, secretSyncAPIPathBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("server: generate sync api path: %w", err)
	}
	return secretSyncAPIPathPrefix + hex.EncodeToString(buf), nil
}

// NormalizeSyncAPIPath は同期 API のパスを検査し、前後の空白と末尾の / を除き、先頭の / を補った形にする。
// 形式が正しくなければ ErrInvalidSyncAPIPath を包んだエラーを返す。
func NormalizeSyncAPIPath(raw string) (string, error) {
	p := strings.TrimRight(strings.TrimSpace(raw), "/")
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if p == "/" || len(p) > maxSyncAPIPathLength || !syncAPIPathPattern.MatchString(p) || path.Clean(p) != p {
		return "", fmt.Errorf("%w %q: use a path such as %s<random hex> (letters, digits and . _ ~ - only)",
			ErrInvalidSyncAPIPath, raw, secretSyncAPIPathPrefix)
	}
	for _, reserved := range reservedSyncAPIPathPrefixes {
		if p == reserved || strings.HasPrefix(p, reserved+"/") {
			return "", fmt.Errorf("%w %q: %s is used by another feature", ErrInvalidSyncAPIPath, raw, reserved)
		}
	}
	return p, nil
}

// 同期 API のアクション。SyncRequest.Action に指定する。
const (
	// SyncActionSubmitDraft は記事と添付画像を提出し、校閲待ちとして保存する（writer, editor, admin）。書き手が更新できるのは
	// 自分の記事だけで、公開中・予約中の記事に送ったものは変更案になる。
	SyncActionSubmitDraft = "submit_draft"
	// SyncActionSaveDraft は記事と添付画像を送り、下書きとして保存する（writer, editor, admin）。PC の下書き保存を公開サーバーへ
	// 自動で同期し、別の PC や公開サーバーの AI アプリでも続きを書けるようにする。状態のほかは SyncActionSubmitDraft と同じ。
	SyncActionSaveDraft = "save_draft"
	// SyncActionFetchPending は公開前の記事（校閲待ち・予約中・下書き）の一覧を本文とともに返す（writer, editor, admin）。
	// AI アプリからの確認待ちの変更案がある公開中の記事も、SyncPendingResponse.Proposals で返す。変更案はどの一覧でも
	// 概要だけを添える（中身は SyncActionFetchProposal で1件ずつ返す）。書き手には、どの一覧にも自分の記事だけを返す。
	// ArticleID を付けると、どの一覧もその記事だけに絞る（PC が記事を開くときに、変更案の有無を1件だけ確かめる）。
	SyncActionFetchPending = "fetch_pending"
	// SyncActionPublishArticle は校閲待ちの記事を公開する（editor, admin）。Article・Images を付けると記事更新と公開を一度に行う。
	SyncActionPublishArticle = "publish_article"
	// SyncActionSyncSettings は基本設定を更新する（admin のみ）。
	SyncActionSyncSettings = "sync_settings"
	// SyncActionFetchSettings は公開サイトの基本設定を返す（writer, editor, admin）。
	SyncActionFetchSettings = "fetch_settings"
	// SyncActionIssueInvite は新しいトークンを発行し、招待コードにして返す（admin のみ）。
	SyncActionIssueInvite = "issue_invite"
	// SyncActionListTokens は公開サーバーが記録している発行済みのトークンの一覧を返す（admin のみ）。
	SyncActionListTokens = "list_tokens"
	// SyncActionRevokeToken は発行済みのトークンを取り消す（admin のみ）。
	SyncActionRevokeToken = "revoke_token"
	// SyncActionScheduleArticle は校閲待ちの記事を、公開日時（PublishAt）を決めて予約する（editor, admin）。
	// 予約した記事は状態を公開、公開日時を PublishAt として保存し、その時刻から読者に見え始める（article.IsScheduled）。
	SyncActionScheduleArticle = "schedule_article"
	// SyncActionUnscheduleArticle は予約中の記事を校閲待ちに戻す（editor, admin）。日時を変えるときは、
	// 取り消してから予約し直す。
	SyncActionUnscheduleArticle = "unschedule_article"
	// SyncActionUnpublishArticle は公開中・予約中の記事を下書きに戻す（editor, admin）。
	SyncActionUnpublishArticle = "unpublish_article"
	// SyncActionGetSiteAccess は公開サーバー自身の閲覧制限（Basic 認証）の状態を返す（admin のみ）。
	// パスワードとそのハッシュは返さず、設定済みかだけを返す。
	SyncActionGetSiteAccess = "get_site_access"
	// SyncActionSetSiteAccess は公開サーバー自身の閲覧制限を変更する（admin のみ）。SiteAccess を指定する。
	// PC の閲覧制限とは別の設定で、sync_settings（基本設定の反映）では変わらない。
	SyncActionSetSiteAccess = "set_site_access"
	// SyncActionGetMaintenance は公開サーバーのメンテナンス表示の状態を返す（admin のみ）。
	SyncActionGetMaintenance = "get_maintenance"
	// SyncActionSetMaintenance は公開サーバーのメンテナンス表示を始める・終える（admin のみ）。Maintenance を指定する。
	// 始めるときは選択中の画面（Maintenance.Page）もいっしょに送り、ON と画面を一体で反映する。画面だけを送ると、
	// 表示中の画面を更新し、ON/OFF は変えない。sync_settings（テーマを含む基本設定の反映）や set_site_access
	// では変わらない。応答に page が無ければ読み取れない（結果不明）として扱う。
	SyncActionSetMaintenance = "set_maintenance"
	// SyncActionSyncMedia はメディアライブラリの画像の記録（media の行）と画像ファイルを受け取り、同じ ID で保存する
	// （追加・更新。editor, admin）。公開サイトのフォトギャラリー（トップページのギャラリー・本文の :::gallery）は
	// タグで media を引くため、記事の添付画像の転送だけでは表示されない。Media を指定し、公開サーバーに無い画像
	// ファイルだけを Images に付ける（応答の Missing を見て送り直す）。
	SyncActionSyncMedia = "sync_media"
	// SyncActionSyncAttachments は記事の添付資料（PDF など）の記録（attachments の行）とファイルを受け取り、同じ ID で
	// 保存する（追加・更新。editor, admin。handlers_sync_attachments.go）。ArticleID の記事が公開サーバーに無ければ 404。
	// Attachments にはその記事の添付資料をすべて並べ、ファイルの中身（Data）は公開サーバーに無いものだけを付ける（応答の
	// Missing を見て1件ずつ送り直す）。PruneAttachments を付けると、一覧に無い添付資料を公開サーバーから消す（PC で削除した
	// 資料を公開サイトから取り下げる）。
	SyncActionSyncAttachments = "sync_attachments"
	// SyncActionFetchMedia は公開サーバーのメディアライブラリの画像・動画の記録（media の行）を Limit・Offset で1ページずつ
	// 返す（writer, editor, admin。handlers_sync_media.go）。公開サーバーの AI アプリ（MCP）が登録した画像を PC のメディア
	// ライブラリに取り込むために使う。編集者以上はすべての記録を、書き手は自分のトークンで登録した記録・読者に見えている記事の
	// 本文かアイキャッチで使われている記録・タグの付いた記録（公開サイトのギャラリーに出る）だけを受け取る（ほかの人の公開前の
	// 記事だけで使われている画像は返さない）。画像ファイルは /uploads/<名前> から取得する。
	SyncActionFetchMedia = "fetch_media"
	// SyncActionDeleteMedia は MediaIDs の画像・動画の記録を公開サーバーから消す（admin のみ。handlers_sync_media.go）。
	// PC のメディアライブラリで消した画像を、公開サーバーからも消す。ファイルは、ほかの記録やゴミ箱にない記事が使っていなければ
	// 消す。公開サーバーに無い ID は消し済みとして扱い、同じ要求を何度送っても結果は変わらない。
	SyncActionDeleteMedia = "delete_media"
	// SyncActionFetchAttachments は記事 ArticleID の添付資料（PDF など）の記録の一覧を返す（writer, editor, admin。
	// handlers_sync_attachments.go）。ファイルの中身は返さず、PC は /attachments/<ID>/download を同期 API のトークン
	// （Authorization: Bearer）で取得する。書き手が読めるのは自分の記事と読者に見えている記事の添付資料だけで、ほかの人の
	// 公開前の記事は 403、記事が無ければ（ゴミ箱を含む）404 を返す。
	SyncActionFetchAttachments = "fetch_attachments"
	// SyncActionCheckout は記事 ArticleID に、PC の sorus で編集中の印（チェックアウト）を付ける（writer, editor, admin。
	// 書き手は自分の記事と公開中の記事だけ）。印は article.CheckoutTTL の間有効で、その間はほかの人の提出・公開・予約を 409 で断る
	// （Force で上書きできるのは editor, admin だけ）。ほかの人の有効な印があれば、Force を付けない限り 409 を返す。
	SyncActionCheckout = "checkout"
	// SyncActionReleaseCheckout は記事 ArticleID の編集中の印を外す（writer, editor, admin。書き手は自分の記事と公開中の記事だけ）。
	SyncActionReleaseCheckout = "release_checkout"
	// SyncActionResolveProposal は記事 ArticleID に届いている AI アプリからの変更案（mcp.Proposal）を、ProposalAction
	// （SyncProposalAccept・SyncProposalDiscard）に従って記事に取り込むか破棄する（editor, admin）。ProposalID（確かめた案）は
	// 必須で、案が新しい案に置き換わっていれば 409 で断る。取り込みは BaseVersion（差分を見せたときの記事の版）も必須で、
	// その後に記事が変わっていれば何も変えずに 409（SyncConflictCode）で断る。どちらかが無ければ 400（要求が正しくない）。
	SyncActionResolveProposal = "resolve_proposal"
	// SyncActionFetchProposal は記事 ArticleID 1件を、届いている変更案の中身（PendingProposal）と記事の版（Version）とともに
	// 返す（editor, admin）。読むだけで、何も変えない。PC はこれで差分を作り、反映するときに Version を BaseVersion に付ける。
	// 記事か案が無ければ 404 を返す。
	SyncActionFetchProposal = "fetch_proposal"
	// SyncActionPullArticle は記事 ArticleID 1件を本文と添付画像のファイル名とともに返す（writer, editor, admin）。
	// PC の sorus で続きを書くために取り込む。編集者以上はどの記事も、書き手は自分の記事と公開中（予約中を除く）の記事だけを
	// 読め、ほかの人の公開前の記事は 403、削除済みの記事は 404 を返す。
	SyncActionPullArticle = "pull_article"
	// SyncActionFetchPublished は公開済み記事の一覧を limit・offset・q で絞り込んで返す（writer, editor, admin）。
	SyncActionFetchPublished = "fetch_published"
	// SyncActionSubmitProposal は公開済み・予約中の記事（または校閲待ち）に対する変更案（mcp.Proposal）を登録する
	// （writer, editor, admin）。公開サーバーの記事本体は書き換えず、編集者の変更案一覧へ追加する。
	SyncActionSubmitProposal = "submit_proposal"
	// SyncActionDeleteArticle は記事 ArticleID を公開サーバーのゴミ箱へ移す（状態を deleted にする。writer, editor, admin）。
	// PC で記事・固定ページをゴミ箱へ移したことを公開サーバーにも反映し、読者・「届いた原稿」・公開済み一覧から外す。予約中の
	// 未来の公開日時と編集中の印は消す。書き手が移せるのは自分の公開前の記事だけで、ほかの人の公開前の記事は 403、公開中・
	// 予約中の記事は公開の権限が要る（403）。ほかの PC の有効な編集中の印があれば、Force（editor, admin）を付けない限り 409
	// （SyncCheckedOutCode）で断る。記事が無い・すでにゴミ箱にあるときは何も変えずに成功を返す（SyncTrashResponse.Changed が
	// false）。ゴミ箱の外の既存記事は BaseUpdatedAt と BaseFingerprint が両方とも一致しなければ 409（SyncConflictCode）。
	SyncActionDeleteArticle = "delete_article"
	// SyncActionRestoreArticle は公開サーバーのゴミ箱の記事 ArticleID を下書きに戻す（writer, editor, admin。書き手は自分の記事
	// だけ）。応答の UpdatedAt・Fingerprint を、PC は次に送るときの照合の基準にする。記事が無ければ 404（SyncArticleNotFoundCode）、
	// 同じ翻訳グループの同じ言語の記事がゴミ箱の外にあれば 409（SyncRestoreConflictCode）を返す。ゴミ箱に無ければ何も変えずに
	// 今の状態を返す（Changed が false）。
	SyncActionRestoreArticle = "restore_article"
	// SyncActionPurgeArticle は公開サーバーのゴミ箱の記事 ArticleID を完全に削除する（editor, admin）。記事が無ければ何も変えずに
	// 成功を返し（Changed が false）、ゴミ箱に無ければ 409 で断る（公開中・下書きの記事を誤って消さない）。
	SyncActionPurgeArticle = "purge_article"
	// SyncActionAnalyticsReport は公開サーバーが数えた読者の数字（直近 Days 日の analytics.Report と記事ごとの閲覧数）を
	// 返す（editor, admin。handlers_sync_analytics.go）。読み取りだけで、何も変えない。訪問者ごとの記録は返さない。
	// 公開サーバーが読者の数字を数えていなければ 503 を返す。
	SyncActionAnalyticsReport = "analytics_report"
)

// resolve_proposal の ProposalAction。
const (
	// SyncProposalAccept は変更案を記事に取り込み、案を消す。
	SyncProposalAccept = "accept"
	// SyncProposalDiscard は記事を変えずに変更案を消す。
	SyncProposalDiscard = "discard"
)

// SyncConflictCode は、記事が PC で最後に取得したときから公開サーバーで変わっていたため保存しなかった 409 の応答の Code。
const SyncConflictCode = "conflict"

// SyncArticleNotFoundCode は、要求の記事が公開サーバーに無い（またはゴミ箱にある）ときの 404 の応答の code。同期 API のパスの違い・
// 前段のサーバーの設定違いなどの 404 にはこの code が付かないため、PC は「記事が無い」ことをこの code でだけ確かめる
// （公開をやめるときに、記事が無ければ取り下げ済みとする）。
const SyncArticleNotFoundCode = "article_not_found"

// SyncRestoreConflictCode は、同じ翻訳グループの同じ言語の記事がゴミ箱の外にあるため、restore_article でゴミ箱の記事を戻せなかった
// 409 の応答の code。
const SyncRestoreConflictCode = "restore_conflict"

// SyncCheckedOutCode は、ほかの人の編集中の印（チェックアウト）があるため断った 409 の応答の code。応答の checked_out_by に
// 編集中の人を入れる。PC は Force を付けて送り直せば引き継げる。
const SyncCheckedOutCode = "checked_out"

// SyncCategoryInvalidCode は、送られたカテゴリを公開サーバーで使えないため、何も変えなかった 422 の応答の code。応答の category に
// カテゴリの名前、reasons に理由（i18n のキー category_err_*）を入れ、PC は自分の表示言語で伝える。
const SyncCategoryInvalidCode = "category_invalid"

// 同期 API の版の確かめ。PC と公開サーバーは同じ版の SORUS で動かすため、機能ごとに対応を確かめる問い合わせや
// 古い版向けの分岐は持たず、版をこの1か所で確かめる。PC はすべての要求に自分の版を SyncAppVersionHeader で付け、
// 公開サーバーはトークンを確かめた直後に自分の版と比べ（syncVersionsMatch）、違えば何もせずに 412 と
// SyncVersionMismatchCode で断る。公開サーバーは認証できた要求への応答に、自分の版を同じヘッダーで付ける。
const (
	// SyncAppVersionHeader は同期 API の要求・応答に付ける、送った側の SORUS の版（internal/version.Version）のヘッダー。
	SyncAppVersionHeader = "Sorus-App-Version"
	// SyncVersionMismatchCode は PC と公開サーバーの版が違うため断った 412 の応答の code。PC はこの code から
	// 「両方を最新版に更新して」と案内する（remote_error_version_mismatch）。
	SyncVersionMismatchCode = "version_mismatch"
)

// MinScheduleLead は予約の公開日時に指定できる、今からの最短の間隔。これより近い日時の予約は断る。
const MinScheduleLead = time.Minute

// SyncRequest は同期 API（POST Config.SyncAPIPath）のリクエストボディ（application/json）。
// Action ごとに使う項目が異なり、使わない項目は無視する。
type SyncRequest struct {
	Action string `json:"action"`
	// Article は submit_draft で提出する記事。publish_article に付けると記事を更新して直接公開する。
	Article *SyncArticle `json:"article,omitempty"`
	// Category は Article のカテゴリ（Article.Category）の内容。公開サーバーにまだ無いカテゴリなら、この内容で作る。
	Category *SyncCategory `json:"category,omitempty"`
	// KnownCategories は fetch_settings・fetch_published・sync_settings で、PC が知っているすべてのカテゴリの ID と、PC での今の
	// スラッグ（PC に無くなったものは空）。公開サーバーは、そのうち消したものを SyncCategories.Deleted で知らせる。sync_settings では、
	// サイト構成が指す PC のスラッグを公開サーバーのスラッグに直すのにも使う（ほかの PC の改名をまだ知らない PC が、リンクを
	// 戻さないように）。
	KnownCategories map[string]string `json:"known_categories,omitempty"`
	// Images は submit_draft・publish_article で記事とともに保存する添付画像。sync_media では Media の記録が参照する
	// 画像ファイルのうち、公開サーバーに無いもの。
	Images []SyncImage `json:"images,omitempty"`
	// ArticleID は publish_article で公開・更新する記事、schedule_article で予約する記事、
	// unschedule_article で予約を取り消す記事の ID。fetch_pending では一覧を絞る記事の ID。fetch_attachments では
	// 添付資料の一覧を読む記事の ID。
	ArticleID string `json:"article_id,omitempty"`
	// PublishAt は schedule_article で予約する公開日時（RFC 3339、ローカル CMS は UTC で送る）。
	// 今から MinScheduleLead 以上先でなければならない。
	PublishAt *time.Time `json:"publish_at,omitempty"`
	// Settings は sync_settings で更新する基本設定。
	Settings *SyncSettings `json:"settings,omitempty"`
	// Role・Subject・TTLDays は issue_invite で発行するトークンのロール・名前（sub）・有効日数（1〜3650、0 なら90日）。
	Role    string `json:"role,omitempty"`
	Subject string `json:"sub,omitempty"`
	TTLDays int    `json:"ttl_days,omitempty"`
	// JTI は revoke_token で取り消すトークンの ID。
	JTI string `json:"jti,omitempty"`
	// ConfirmSelf は revoke_token で、この要求に使っているトークン自体を取り消すことを確認済みか。
	ConfirmSelf bool `json:"confirm_self,omitempty"`
	// SiteAccess は set_site_access で保存する閲覧制限の設定。
	SiteAccess *SyncSiteAccessUpdate `json:"site_access,omitempty"`
	// Maintenance は set_maintenance で指定するメンテナンス表示の状態。
	Maintenance *SyncMaintenanceUpdate `json:"maintenance,omitempty"`
	// MCP は MCP 連携の操作（mcp_issue_token・mcp_revoke_token・mcp_revoke_oauth_app）の内容（handlers_sync_mcp.go）。
	MCP *SyncMCPRequest `json:"mcp,omitempty"`
	// Media は sync_media で保存するメディアライブラリの画像の記録（maxSyncMediaItems 件まで）。画像ファイルは Images に付ける。
	Media []SyncMedia `json:"media,omitempty"`
	// TagMediaIDs は sync_media で「いまこのタグが付いている PC の画像」をタグごとに示す（タグ → PC の画像 ID の
	// すべて）。公開サーバーは、そのタグが付いているのに一覧に無い画像からタグを外す。管理者のトークンではすべての
	// 画像を対象とし、編集者のトークンではそのトークンで登録した画像を対象とする。画像の記録とファイルは保持する。
	// Media と同じ要求で送るか、タグを外すだけなら Media を空にして送る。知らない古い公開サーバーは無視する
	// （応答の Untagged が無い）。
	TagMediaIDs map[string][]string `json:"tag_media_ids,omitempty"`
	// MediaIDs は delete_media で消す画像・動画の記録の ID（maxSyncMediaItems 件まで）。
	MediaIDs []string `json:"media_ids,omitempty"`
	// Attachments は sync_attachments で保存する、ArticleID の記事の添付資料（maxAttachmentsPerArticle 件まで）。
	Attachments []SyncAttachment `json:"attachments,omitempty"`
	// PruneAttachments は sync_attachments で、Attachments をその記事の添付資料のすべてとして扱い、一覧に無い添付資料を
	// 公開サーバーから消すか。ファイルの中身だけを送り直す要求では付けない。
	PruneAttachments bool `json:"prune_attachments,omitempty"`
	// BaseUpdatedAt は submit_draft・publish_article（Article 付きと承認）・schedule_article で、PC が最後に送った・取得したときの
	// 公開サーバーの記事の更新日時。公開サーバーの今の更新日時と等しくなければ、その後にほかの人が変えたものとして保存せず、
	// SyncConflictResponse（409）を返す。記事の内容を送る submit_draft・publish_article（Article 付き）では、公開サーバーに記事が
	// あるのに省略しても 409（PC が公開サーバーのこの記事を知らない）。省略は「公開サーバーにまだ無い記事」を送るときだけ。
	BaseFingerprint string     `json:"base_fingerprint,omitempty"`
	BaseUpdatedAt   *time.Time `json:"base_updated_at,omitempty"`
	// UnpublishedOnly は delete_article を下書き・校閲待ちだけに限る。共有の編集者招待でも、PC の書き手による
	// 削除やその送り直しで公開中・予約中の記事を取り下げない。
	UnpublishedOnly bool `json:"unpublished_only,omitempty"`
	// Force は、ほかの人の編集中の印（チェックアウト）があっても提出・公開・予約・チェックアウトを行うか。
	// BaseUpdatedAt の食い違いは Force では無視しない（上書きするときは、食い違いの応答の今の更新日時を BaseUpdatedAt に送る）。
	Force bool `json:"force,omitempty"`
	// ClientID は要求を出した PC の sorus の識別子（PC ごとに一度だけ作って保存する remote_client_id）。同じ人・同じ
	// トークンを複数の PC で使っていても、checkout で付けた編集中の印がどの PC のものかを見分ける。checkout・
	// release_checkout・submit_draft・publish_article・schedule_article・resolve_proposal で送る。checkout では必須とする。
	ClientID string `json:"client_id,omitempty"`
	// ProposalAction は resolve_proposal で行う操作（SyncProposalAccept・SyncProposalDiscard）。
	ProposalAction string `json:"proposal_action,omitempty"`
	// ProposalID は resolve_proposal で確かめた変更案の ID（必須）。
	ProposalID string `json:"proposal_id,omitempty"`
	// BaseVersion は resolve_proposal の accept で、差分を見せたときの記事の版（fetch_proposal の Article.Version。必須）。
	// 公開サーバーは案の ID とこの版を、記事の書き込みと同じトランザクションで確かめ、違えば何も変えずに 409 を返す。
	BaseVersion string `json:"base_version,omitempty"`
	// Days は analytics_report で読む期間（今日を含む直近の日数）。1〜MaxSyncAnalyticsDays に収め、省略（0）なら30日。
	Days int `json:"days,omitempty"`
	// Limit・Offset・Query は fetch_published のページングと検索語。Limit・Offset は fetch_media のページングにも使う。
	Limit  int    `json:"limit,omitempty"`
	Offset int    `json:"offset,omitempty"`
	Query  string `json:"q,omitempty"`
}

// SyncAttachment は sync_attachments で送る添付資料1件の記録（attachments の行）。公開サーバーは同じ ID で保存し、
// 保存するファイル名（ID + 拡張子）と MIME タイプは Filename の拡張子から自分で決める（PC の保存先のパスは送らない）。
// fetch_attachments の応答でも、公開サーバーの添付資料1件をこの形で返す（保存先のパスは返さない）。
type SyncAttachment struct {
	// ID は PC の添付資料の ID（32桁の16進数）。公開サイトのダウンロード URL（/attachments/<ID>/download）にも使う。
	ID string `json:"id"`
	// ArticleID・MimeType は fetch_attachments の応答だけに入れる、添付先の記事の ID と、公開サーバーが拡張子から決めた
	// MIME タイプ。sync_attachments では送らない（公開サーバーは要求の ArticleID と Filename の拡張子から決める）。
	ArticleID string `json:"article_id,omitempty"`
	MimeType  string `json:"mime_type,omitempty"`
	// Filename はダウンロードさせるときのファイル名（表示用）。拡張子は添付を許可した形式でなければならない。
	Filename string `json:"filename"`
	// Size はファイルのバイト数、SHA256 はファイルの SHA-256（小文字の16進数）。公開サーバーは自分のファイルと比べ、
	// 同じなら中身を受け取らずに記録だけを保存する。PC にファイルが無いときは SHA256 を空にする（公開サーバーにファイルが
	// あれば記録だけを保存し、無ければ Missing として返す）。
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
	// CreatedAt は PC で添付した日時（一覧の並び順に使う）。
	CreatedAt time.Time `json:"created_at"`
	// Data はファイルの中身（JSON では標準の Base64 文字列）。公開サーバーに無いと言われたものだけを付ける。
	Data []byte `json:"data,omitempty"`
}

// SyncAttachmentsResponse は sync_attachments の応答。
type SyncAttachmentsResponse struct {
	Action string `json:"action"`
	// Saved は保存（追加・更新）した記録の ID。要求の順で、無ければ空配列。
	Saved []string `json:"saved"`
	// Missing はファイルが公開サーバーに無い（または中身が違う）ため保存できなかった記録の ID。PC はファイルの中身を
	// Data に付けて送り直す。無ければ空配列。
	Missing []string `json:"missing"`
	// Removed は PruneAttachments に従って公開サーバーから消した添付資料の ID。無ければ空配列。
	Removed []string `json:"removed"`
}

// SyncMedia は sync_media で送るメディアライブラリの画像1件の記録（media の行）。公開サイトのフォトギャラリーに使う。
// ファイルの場所は PC の保存先を含めず、uploads/ 直下のファイル名（syncImageNamePattern の形）だけを送る。
// 公開サーバーは自分のアップロード先のパスにして保存する。
type SyncMedia struct {
	// ID は PC のメディアライブラリの画像 ID。公開サーバーでも同じ ID で保存し、同じ ID の再送は更新になる。
	ID string `json:"id"`
	// Filename はアップロードしたときの元のファイル名（表示用）。
	Filename string `json:"filename"`
	// PathOriginal・PathLarge・PathMedium・PathSmall は原寸と各サイズの画像のファイル名。無いサイズは空。
	PathOriginal string `json:"path_original,omitempty"`
	PathLarge    string `json:"path_large,omitempty"`
	PathMedium   string `json:"path_medium,omitempty"`
	PathSmall    string `json:"path_small,omitempty"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	MimeType     string `json:"mime_type"`
	Alt          string `json:"alt"`
	Caption      string `json:"caption"`
	// AITags は画像のタグ（「, 」区切り）。公開サーバーのギャラリーはこのタグで画像を選ぶ。
	AITags string `json:"ai_tags"`
	// CreatedAt は PC で画像を登録した日時。撮影日時が無い画像の並び順に使う。
	CreatedAt time.Time `json:"created_at"`
	// TakenAt はギャラリーの並び順に優先して使う撮影日時。未設定なら省略し、同期先では NULL を保存する。
	TakenAt *time.Time `json:"taken_at,omitempty"`
}

// files は記録が参照する画像のファイル名（空・重複を除く）を返す。
func (m SyncMedia) files() []string {
	var names []string
	for _, n := range []string{m.PathOriginal, m.PathLarge, m.PathMedium, m.PathSmall} {
		if n != "" && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	return names
}

// SyncMediaResponse は sync_media の応答。
type SyncMediaResponse struct {
	Action string `json:"action"`
	// Saved は保存（追加・更新）した記録の ID。要求の順で、無ければ空配列。
	Saved []string `json:"saved"`
	// Missing は公開サーバーに無いため記録を保存できなかった画像のファイル名。PC はこのファイルを Images に付けて、
	// その記録を送り直す。無ければ空配列。
	Missing []string `json:"missing"`
	// Untagged は TagMediaIDs に従ってタグを外した画像の ID。無ければ空配列。TagMediaIDs を知らない古い公開サーバーの
	// 応答には無い（nil）ため、PC はタグを外したことを反映できなかったと判断できる。
	Untagged []string `json:"untagged"`
}

// SyncMediaListResponse は fetch_media の応答。Items は登録の古い順（公開サーバーに保存した順）の1ページ分で、ファイルの
// 場所は sync_media と同じく uploads/ 直下のファイル名だけ（無ければ空配列）。Total はトークンの立場で受け取れる記録の
// 総数、HasMore はこのページの後にも記録があるか（PC は Offset を Items の数だけ進めて続きを読む）。
type SyncMediaListResponse struct {
	Action  string      `json:"action"`
	Items   []SyncMedia `json:"items"`
	Total   int         `json:"total"`
	HasMore bool        `json:"has_more"`
}

// SyncDeleteMediaResponse は delete_media の応答。Deleted はこの要求で消した記録の ID、NotFound は公開サーバーに
// 無かった（消し済みの）ID。どちらも要求の順で、無ければ空配列。PC はどちらの ID も公開サーバーから消えたものとして扱う。
type SyncDeleteMediaResponse struct {
	Action   string   `json:"action"`
	Deleted  []string `json:"deleted"`
	NotFound []string `json:"not_found"`
}

// SyncAttachmentListResponse は fetch_attachments の応答。Attachments は記事 ArticleID の添付資料（添付した日時の古い順。
// 無ければ空配列）で、ファイルの中身（Data）と SHA256 は付けない。
type SyncAttachmentListResponse struct {
	Action      string           `json:"action"`
	ArticleID   string           `json:"article_id"`
	Attachments []SyncAttachment `json:"attachments"`
}

// SyncMaintenanceUpdate は set_maintenance で指定する、公開サーバーのメンテナンス表示の状態。
type SyncMaintenanceUpdate struct {
	// Enabled はメンテナンス表示を始める（true）か終える（false）か。切り替え（反転）ではなく状態を指定する。
	// 画面だけを更新するときは省略する（表示中でなければ何も変えずに断る。ON/OFF は変えない）。
	// Enabled も Page も無ければ 400（何も変えない）。
	Enabled *bool `json:"enabled"`
	// Page は訪問者に出す画面。始める（オフからオン）ときだけ反映し、すでにオンなら無視する（画面の更新は
	// Enabled を付けずに Page だけを送る）。オフにする要求では無視する。
	Page *SyncMaintenancePage `json:"page,omitempty"`
}

const (
	// SyncMaintenancePageCustom はエンジニアが用意した単一 HTML を表示する。
	SyncMaintenancePageCustom = "custom"
	// SyncMaintenancePageDefault は組み込みの標準画面を表示する。
	SyncMaintenancePageDefault = "default"
)

// SyncMaintenancePage は set_maintenance で送る、訪問者に出す画面。
type SyncMaintenancePage struct {
	// Kind は custom（HTML を使う）か default（標準画面）。必須。
	Kind string `json:"kind"`
	// Name は custom のとき、元のファイル名（表示用。パスには使わない）。
	Name string `json:"name,omitempty"`
	// HTML は custom のときの UTF-8 の単一 HTML。標準画面のときは空。
	HTML string `json:"html,omitempty"`
}

// SyncMaintenancePageInfo は get_maintenance・set_maintenance の応答に付ける、保存済みの画面の識別。
// HTML 本文は返さない。この項目が無い応答は読み取れない。
type SyncMaintenancePageInfo struct {
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
	// SHA256 は保存した HTML の SHA-256（小文字の 16 進）。標準画面のときは空。
	SHA256 string `json:"sha256,omitempty"`
	// UpdatedAt は画面を最後に保存した日時（UTC）。一度も保存していなければ無い。
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// SyncMaintenanceResponse は get_maintenance・set_maintenance の応答。公開サーバーのメンテナンス表示の状態を表す。
type SyncMaintenanceResponse struct {
	Action string `json:"action"`
	// Enabled は公開サーバーがいまメンテナンス表示をしているか（公開サイトの訪問者に 503 を返しているか）。
	// 公開サーバーの DB に保存した設定で、再起動しても続く。
	Enabled bool `json:"enabled"`
	// ChangedAt はメンテナンス表示を最後に始めた・終えた日時（UTC）。一度も切り替えていなければ無い。
	ChangedAt *time.Time `json:"changed_at,omitempty"`
	// Changed は set_maintenance で ON/OFF が変わったか（すでにその状態だったなら false）。
	Changed bool `json:"changed"`
	// Page は保存済みの画面。対応している公開サーバーは必ず付ける（標準画面でも kind=default）。
	Page *SyncMaintenancePageInfo `json:"page,omitempty"`
	// PageChanged は set_maintenance で保存済みの画面が変わったか。get_maintenance では常に false。
	PageChanged bool `json:"page_changed"`
}

// SyncSiteAccessUpdate は set_site_access で保存する、公開サーバー自身の閲覧制限（Basic 認証）の設定。
// 検査の規則は管理画面の「基本設定」と同じ（validateBasicAuthInput）。
type SyncSiteAccessUpdate struct {
	// Enabled は閲覧制限を有効にするか。有効にするときは User と、Password または保存済みのパスワードが要る。
	Enabled bool `json:"enabled"`
	// User は閲覧用のユーザー名（前後の空白は除く）。
	User string `json:"user"`
	// Password は新しい閲覧用のパスワード。空なら保存済みのパスワードを使い続ける。公開サーバーは bcrypt の
	// ハッシュだけを保存し、応答・ログには出さない。
	Password string `json:"password,omitempty"`
	// ExpectedRevision は変更の前提にした設定の版（get_site_access の応答の Revision）。必須。保存済みの版と
	// 違えば（ほかの PC が先に変更していれば）何も変えずに 409 を返す。
	ExpectedRevision *string `json:"expected_revision"`
}

// SyncArticle contains the article fields transferred between installations.
// Category is the ID shared by all installations (SyncCategory.UID), so renaming a category does not change
// the fingerprint. A scheduled article has status published and a future date.
type SyncArticle struct {
	ID                 string         `db:"id" json:"id,omitempty"`
	Title              string         `db:"title" json:"title"`
	ContentMarkdown    string         `db:"content_markdown" json:"content_markdown"`
	Excerpt            string         `db:"excerpt" json:"excerpt" label:"excerpt"`
	Category           string         `db:"category_uid" json:"category,omitempty" label:"category"`
	Slug               string         `db:"slug" json:"slug,omitempty" label:"slug"`
	FeaturedImageURL   *string        `db:"featured_image_url" json:"featured_image_url,omitempty" label:"featured"`
	Status             article.Status `db:"status" json:"status,omitempty" label:"status"`
	PublishedAt        *time.Time     `db:"published_at" json:"published_at,omitempty" label:"published"`
	Kind               article.Kind   `db:"kind" json:"kind,omitempty" label:"kind"`
	Lang               string         `db:"lang" json:"lang,omitempty" label:"lang"`
	ParentID           *string        `db:"parent_id" json:"parent_id,omitempty" label:"parent"`
	SortOrder          *int           `db:"sort_order" json:"sort_order,omitempty" label:"order"`
	TranslationGroupID string         `db:"translation_group_id" json:"translation_group_id,omitempty" label:"group"`
	SourceArticleID    string         `db:"source_article_id" json:"source_article_id,omitempty" label:"source"`
	IsOutdated         bool           `db:"is_outdated" json:"is_outdated" label:"outdated"`
}

// SyncCategory は PC と公開サーバーの間で送り合うカテゴリの内容（記事の送信と受け取り、設定の反映、全カテゴリの取り込みで同じ形）。
// NameEn・DescriptionEn は英語ページに出す値で、空なら日本語の値を出す（localized）。
type SyncCategory struct {
	// UID は PC と公開サーバーで共通の、変わらない ID（categories.uid）。同じカテゴリかどうかはこれで決める。
	UID           string `db:"uid" json:"id"`
	Slug          string `db:"slug" json:"slug"`
	Name          string `db:"name" json:"name"`
	Description   string `db:"description" json:"description"`
	NameEn        string `db:"name_en" json:"name_en"`
	DescriptionEn string `db:"description_en" json:"description_en"`
}

// SyncCategoryChange は sync_settings で送るカテゴリの変更1件（反映した後の内容）。
type SyncCategoryChange struct {
	SyncCategory
	// Base は PC が覚えている、変える前の公開サーバーの内容。公開サーバーは Base と違う項目だけを変える（ほかの PC が変えた項目を
	// 古い値に戻さない）。空なら、公開サーバーにまだ無いカテゴリ。
	Base SyncCategory `json:"base"`
	// Deleted は UID のカテゴリを消すか（記事は未分類へ移す）。ほかの項目は使わない。
	Deleted bool `json:"deleted,omitempty"`
}

// SyncCategories は公開サーバーのカテゴリの今の状態。PC は、参加・定期の同期・反映のどれでも、これに自分のカテゴリを揃える。
type SyncCategories struct {
	// All は公開サーバーのすべてのカテゴリ。
	All []SyncCategory `json:"all"`
	// Deleted は要求の KnownCategories のうち、公開サーバーで消したカテゴリの ID。All にも Deleted にも無いものは、公開サーバーを
	// 前のバックアップに戻した・作り直したために無くなったカテゴリ。
	Deleted []string `json:"deleted,omitempty"`
	// Moved は、Deleted のカテゴリの消去で未分類へ移った記事の印の、前と後。
	Moved []SyncFingerprintChange `json:"moved,omitempty"`
}

// SyncFingerprintChange は、カテゴリの消去で未分類へ移ったために変わった記事1件の印（SyncArticle.fingerprint）。PC は、照合の基準が
// From の記事だけを To に進める（記事の中身が変わったのではないため）。
type SyncFingerprintChange struct {
	ID   string `json:"id"`
	From string `json:"from"`
	To   string `json:"to"`
}

// SyncImage は submit_draft・publish_article・sync_media で転送する画像・動画のファイル1件。
type SyncImage struct {
	// Name はローカル CMS の uploads/ でのファイル名（例: <32桁の16進数>-1200.webp、<26文字の base32>.mp4）。
	// 公開サーバーにも同じ名前で保存する。
	Name string `json:"name"`
	// Data は WebP（画像）か MP4・WebM（動画）のファイルの中身。JSON では標準の Base64 文字列で表す。
	Data []byte `json:"data"`
}

// SyncSettings は sync_settings で更新する基本設定・カテゴリ・サイト構成。nil の項目は変更しない。
type SyncSettings struct {
	SiteName        *string `json:"site_name,omitempty"`
	SiteDescription *string `json:"site_description,omitempty"`
	// SiteNameEn と SiteDescriptionEn は英語ページのサイト名と説明。空文字なら英語ページでも日本語の値を出す。
	SiteNameEn        *string `json:"site_name_en,omitempty"`
	SiteDescriptionEn *string `json:"site_description_en,omitempty"`
	BaseURL           *string `json:"base_url,omitempty"`
	Copyright         *string `json:"copyright,omitempty"`
	AnalyticsTag      *string `json:"analytics_tag,omitempty"`
	Theme             *string `json:"theme,omitempty"`
	// SiteMenu はナビゲーションメニュー。空の配列はメニューを空にする。項目の Children（ドロップダウンの子項目）と
	// 種類 group（見出しのみ）も送る。子項目を知らない古い公開サーバーは Children を捨て、group は未知の種類として
	// 断る（422）。
	SiteMenu *[]MenuItem `json:"site_menu,omitempty"`
	// SiteFooterMenu はフッターのサイトマップ（最上位の項目が列の見出し、Children が列のリンク）。空の配列はサイトマップを
	// 出さなくする。知らない古い公開サーバーは無視する（応答の SyncSettingsValues.SiteFooterMenu が nil）。
	SiteFooterMenu *[]MenuItem `json:"site_footer_menu,omitempty"`
	// FrontPage はトップに出すページのスラッグ。空文字は解除（トップは記事の一覧）。
	FrontPage     *string         `json:"front_page,omitempty"`
	FrontSections *[]FrontSection `json:"front_sections,omitempty"`
	// ShowFrontCardImages・ShowArticleCardImages・ShowRelatedCardImages は公開カード3種の
	// アイキャッチ画像を表示するか（テーマ設定画面の「公開カードのアイキャッチ画像表示」）。
	ShowFrontCardImages   *bool `json:"show_front_card_images,omitempty"`
	ShowArticleCardImages *bool `json:"show_article_card_images,omitempty"`
	ShowRelatedCardImages *bool `json:"show_related_card_images,omitempty"`
	// MultilingualEnabled は多言語対応（/en 以下の英語ページ・言語切り替え・hreflang）を有効にするか（基本設定の
	// multilingual_enabled）。知らない古い公開サーバーはこの項目を無視する（応答の Settings.MultilingualEnabled が nil）。
	MultilingualEnabled *bool `json:"multilingual_enabled,omitempty"`
	// ShowAuthor は記事や一覧に執筆者名を表示するか（基本設定の「記事や一覧に執筆者名を表示する」）。
	// 知らない古い公開サーバーはこの項目を無視する（応答の SyncSettingsValues.ShowAuthor が nil になる）。
	ShowAuthor *bool `json:"show_author,omitempty"`
	// OGImageDesign は自動生成の OGP 画像のデザイン（基本設定の og_image_design。"clean"・"editorial"・"rich"）。
	// 知らない値は "clean" として保存する。知らない古い公開サーバーはこの項目を無視する（応答の
	// SyncSettingsValues.OGImageDesign が nil になる）。
	OGImageDesign *string `json:"og_image_design,omitempty"`
	// AIEnabled は AI 機能を使うか（PC の基本設定・「AI・外部連携」の ai_enabled）。公開サーバーは自分の settings の
	// ai_enabled に保存し、OFF なら外部の AI アプリとの連携（MCP・OAuth・同期 API の mcp_*）を無いものとして 404 にする。
	// 公開サーバーの環境変数 SORUS_AI=off は、この値より優先する（応答の SyncSettingsValues.AIForcedOff）。知らない古い
	// 公開サーバーは無視する（応答の SyncSettingsValues.AIEnabled が nil になり、PC は反映されなかったと分かる）。
	AIEnabled *bool `json:"ai_enabled,omitempty"`
	// RevokeAllMCP は公開サーバーで発行済みの MCP の API トークンと、OAuth 2.1 で許可した AI アプリの連携をすべて
	// 取り消すか（「AI・外部連携」を OFF にするときの「許可済みの連携も解除する」）。AIEnabled といっしょに送る。
	RevokeAllMCP bool `json:"revoke_all_mcp,omitempty"`
	// SiteOGImage は SNS 共有用サムネイル（基本設定の site_og_image。トップページ・一覧などの og:image）。nil なら変えない。
	// 公開サーバーは画像を検査して uploads/ に置き、設定を同じ URL（/uploads/<Name>）にする。Name が空なら設定を消して
	// 自動生成の画像（/og-image/site.png）に戻す。前の画像のファイルは消す。
	SiteOGImage *SyncSiteOGImage `json:"site_og_image,omitempty"`
	// ThemePackage は Theme に指定した独自テーマのファイル。付けると公開サーバーはテーマを受け取って配置し
	// （同じ ID のテーマは置き換える）、設定とともに適用する。ID は Theme と同じでなければならない。
	// 公開サーバーは受け取ったテーマを応答の ThemePackage で返し、PC はそれで受け取られたことを確かめる。
	ThemePackage *SyncThemePackage `json:"theme_package,omitempty"`
	// DeployHookURL は「公開したら知らせる URL」（https の URL。handlers_publish_hooks.go）。空文字は消す。公開サーバーは、
	// 読者に見える内容が変わるたびにこの URL へ知らせる。秘密の値のため、fetch_settings では設定を反映できる立場（管理者）の
	// トークンにだけ返し、sync_settings の応答には URL を返さない（SyncSettingsValues.DeployHookSet）。
	DeployHookURL *string `json:"deploy_hook_url,omitempty"`
	// ExternalSiteURL は「読者が見るサイト」の URL。空文字は消す。入っていれば、公開サーバーは HTML のページ・フィードなどを
	// 出さず、記事データ（/api-data/*）とファイルだけを出す（外部表示モード。server.go の readerSite）。
	ExternalSiteURL *string `json:"external_site_url,omitempty"`
	// CategoryChanges はこの PC で変えたカテゴリだけ（公開サーバーのカテゴリを丸ごと置き換えない）。消去・変更・追加を、ほかの設定と
	// 同じトランザクションで行う。どれかが使えなければ何も変えずに 422（SyncCategoryInvalidCode）を返す。
	CategoryChanges []SyncCategoryChange `json:"category_changes,omitempty"`
}

// SyncSiteOGImage は sync_settings で送る SNS 共有用サムネイル。
type SyncSiteOGImage struct {
	// Name は PC の uploads/ でのファイル名（site-og-<Data の SHA-256 の先頭8バイトの16進数>.webp）。空なら設定を消す。
	Name string `json:"name"`
	// Data は WebP ファイルの中身（JSON では標準の Base64 文字列）。Name が空なら付けない。
	Data []byte `json:"data,omitempty"`
}

// SyncThemePackage は sync_settings で送る独自テーマ1つ。PC で取り込んだテーマのうち、公開サーバーが使うファイル
// （theme.json と、配信するテーマのファイル）だけを Zip にしたもの。公開サーバーはテーマの取り込みと同じ検査
// （上限・危険なパス・シンボリックリンク・theme.json と theme.css の検証）を通してから配置する。
type SyncThemePackage struct {
	// ID はテーマ ID。公開サーバーでも同じ ID で配置する（Zip の中の名前からは決めない）。
	ID string `json:"id"`
	// Archive は Zip の中身（theme.MaxArchiveSize まで）。JSON では標準の Base64 文字列で表す。
	Archive []byte `json:"archive"`
	// SHA256 は Archive の SHA-256（16進数の小文字）。公開サーバーは一致を確かめ、受け取ったものを応答で返す。
	SHA256 string `json:"sha256"`
}

// SyncThemePackageResult は sync_settings で受け取って配置した独自テーマ。ThemePackage を送らなかった要求の応答には無い
// （読んだ側では nil になる）。
type SyncThemePackageResult struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
}

// SyncArticleRef は提出・公開した記事の公開サーバー上の状態。
type SyncArticleRef struct {
	ID       string         `json:"id"`
	Slug     string         `json:"slug"`
	Status   article.Status `json:"status"`
	Kind     article.Kind   `json:"kind"`
	Category string         `json:"category"`
	// URL は公開ページの URL。BaseURL が未設定ならサイトルートからのパス。
	URL         string     `json:"url"`
	UpdatedAt   time.Time  `json:"updated_at"`
	PublishedAt *time.Time `json:"published_at,omitempty"`
}

// SyncSubmitResponse は submit_draft の応答。
type SyncSubmitResponse struct {
	Fingerprint string         `json:"fingerprint,omitempty"`
	Action      string         `json:"action"`
	Created     bool           `json:"created"`
	Proposed    bool           `json:"proposed,omitempty"`
	ProposalID  string         `json:"proposal_id,omitempty"`
	Article     SyncArticleRef `json:"article"`
	// Category は公開サーバーが保存した記事を入れたカテゴリ。送ったカテゴリが消えていれば未分類で、PC の記事も同じカテゴリにする
	// （変更案の応答には無い）。
	Category *SyncCategory `json:"category,omitempty"`
	// Images は保存した（または同じ内容で保存済みだった）画像の配信 URL。
	Images []string `json:"images"`
	// Attachments は公開サーバーにあるその記事の添付資料の数（publish_article の応答だけ）。PC の記事にも公開サーバーにも
	// 添付資料が無ければ、PC は sync_attachments を送らない（数百件の一括同期で要求の数を半分にする）。無い（古い公開サーバー）
	// ときは数が分からないため、今までどおり送る。
	Attachments *int `json:"attachments,omitempty"`
}

// SyncPendingArticle は fetch_pending が返す校閲待ちの記事、または予約中の記事1件。
type SyncPendingArticle struct {
	SyncArticle
	// CategoryContent は記事のカテゴリ（Category）の内容。受け取る PC は、まだ知らないカテゴリならこの内容で作る。
	CategoryContent SyncCategory `db:"category_content" json:"category_content"`
	AuthorID        string       `db:"author_id" json:"author_id"`
	AuthorName      string       `db:"author_name" json:"author_name"`
	CreatedAt       time.Time    `db:"created_at" json:"created_at"`
	UpdatedAt       time.Time    `db:"updated_at" json:"updated_at"`
	// CheckedOutBy・CheckedOutAt は PC の sorus でこの記事を編集中の人と、その開始日時（有効な印があるときだけ）。
	CheckedOutBy string     `db:"checked_out_by" json:"checked_out_by,omitempty"`
	CheckedOutAt *time.Time `db:"checked_out_at" json:"checked_out_at,omitempty"`
	// CheckedOutClient は編集中の印を付けた PC の sorus の識別子（SyncRequest.ClientID）。
	// PC は自分の識別子と比べ、「この PC で編集中」と「別の PC で編集中」を見分ける。
	CheckedOutClient string `db:"checked_out_client" json:"checked_out_client,omitempty"`
	// PendingProposal はこの記事に届いている、AI アプリからの確認待ちの変更案（無ければ無い）。
	PendingProposal *SyncProposalSummary `db:"-" json:"pending_proposal,omitempty"`
	// Version は記事の版（保存のたびに変わる値。syncArticleVersion）。fetch_proposal・resolve_proposal の応答だけに入れる。
	Version string `db:"-" json:"version,omitempty"`
}

// SyncProposalSummary は fetch_pending・fetch_proposal で記事に添える、AI アプリからの確認待ちの変更案。Has* が false の項目は
// 案で変えない。Title・Excerpt・ContentMarkdown・FeaturedImage は案を今の記事に重ねた後の値（fetch_pending では空にし、
// 中身は fetch_proposal で1件ずつ返す）。HasFeaturedImage が true で FeaturedImage が空なら画像を外す。
type SyncProposalSummary struct {
	ID               string    `json:"id"`
	Kind             string    `json:"kind"`
	ProposedBy       string    `json:"proposed_by"`
	CreatedAt        time.Time `json:"created_at"`
	Title            string    `json:"title,omitempty"`
	Excerpt          string    `json:"excerpt,omitempty"`
	ContentMarkdown  string    `json:"content_markdown,omitempty"`
	HasTitle         bool      `json:"has_title"`
	HasExcerpt       bool      `json:"has_excerpt"`
	HasContent       bool      `json:"has_content"`
	HasFeaturedImage bool      `json:"has_featured_image,omitempty"`
	FeaturedImage    string    `json:"featured_image,omitempty"`
	// Connection は案を出した AI 接続の名前（トークンの名前か OAuth で許可したアプリの名前）。分からなければ無い。
	Connection string `json:"connection,omitempty"`
	// SourceStatus・SourceNote・SourceTitle は翻訳の案が訳した原文と今の原文との関係（checkProposalSource。current・
	// changed・unknown と、変わった・確かめられない理由、原文のタイトル）。翻訳の案でなければ無い。
	SourceStatus string `json:"source_status,omitempty"`
	SourceNote   string `json:"source_note,omitempty"`
	SourceTitle  string `json:"source_title,omitempty"`
	// sourceSeen は今の原文の印（mcp.SourceFingerprint。原文を読めなければ空）。記事の版に含め、差分を見せた後に原文が
	// 変わったら反映しない。応答には出さない。
	sourceSeen string
}

// SyncConflictResponse は、PC が最後に取得したとき（SyncRequest.BaseUpdatedAt）から公開サーバーの記事が変わっていたため
// 保存しなかったときの 409 の応答。Code は SyncConflictCode。Server* は公開サーバーの今の記事。
type SyncConflictResponse struct {
	Code    string      `json:"code"`
	Message string      `json:"message"`
	Article SyncArticle `json:"article"`
	// Category は Article のカテゴリの内容。PC がまだ知らないカテゴリも、違いの画面に名前で出す。
	Category         SyncCategory `json:"category"`
	ServerUpdatedAt  time.Time    `json:"server_updated_at"`
	ServerAuthorName string       `json:"server_author_name"`
}

// SyncCheckoutResponse は checkout・release_checkout の応答。CheckedOutBy・CheckedOutAt は操作した後の印（外したら無い）。
type SyncCheckoutResponse struct {
	Action       string     `json:"action"`
	ArticleID    string     `json:"article_id"`
	CheckedOutBy string     `json:"checked_out_by,omitempty"`
	CheckedOutAt *time.Time `json:"checked_out_at,omitempty"`
	// CheckedOutClient は印を付けた PC の sorus の識別子（SyncRequest.ClientID）。
	CheckedOutClient string    `json:"checked_out_client,omitempty"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// SyncResolveProposalResponse は resolve_proposal の応答。Article は操作した後の記事（破棄では変わらない）。
type SyncResolveProposalResponse struct {
	Action         string             `json:"action"`
	ProposalAction string             `json:"proposal_action"`
	Article        SyncPendingArticle `json:"article"`
}

// SyncProposalResponse は fetch_proposal の応答。Article は記事（本文・版と、変更案の中身を添えた PendingProposal）。
type SyncProposalResponse struct {
	Action  string             `json:"action"`
	Article SyncPendingArticle `json:"article"`
}

// SyncPullArticleResponse は pull_article の応答。Article は記事（有効な編集中の印と確認待ちの変更案を添える）、
// Images は記事の本文・アイキャッチが参照する画像のうち、公開サーバーの uploads/ にあるファイル名（サイズ違いを含む。
// 無ければ空配列）。PC は /uploads/<名前> から取得する。
type SyncPullArticleResponse struct {
	ExternalSite bool               `json:"external_site,omitempty"`
	Action       string             `json:"action"`
	Article      SyncPendingArticle `json:"article"`
	Images       []string           `json:"images"`
}

// SyncPendingResponse は fetch_pending の応答。Articles は更新日時の古い順で、該当が無ければ空配列。
// 4つの一覧（articles・scheduled・drafts・proposals）は必ず送り、空でも [] として出力する（省略しない）。
// PC 側は欠落（JSON フィールド無し・null）を応答エラーとして拒否する。
type SyncPendingResponse struct {
	Action   string               `json:"action"`
	Articles []SyncPendingArticle `json:"articles"`
	// Scheduled は予約中の記事（状態が公開で、公開日時が未来）。公開日時の早い順で、該当が無ければ空配列。
	// 校閲待ちとは別の項目にする。同じ版の公開サーバーは必ず送る（空でも [] を送り、省略しない）。
	Scheduled []SyncPendingArticle `json:"scheduled"`
	// Drafts は下書きの記事（更新日時の古い順）。公開サーバーで書かれた下書きを PC で続きから書けるようにする。
	// 同じ版の公開サーバーは必ず送り、該当が無ければ空配列（[] を送り、省略しない。欠落は PC 側で応答エラーにする）。
	Drafts []SyncPendingArticle `json:"drafts"`
	// Proposals は AI アプリからの確認待ちの変更案（PendingProposal）がある公開中の記事（更新日時の古い順）。一覧に載せるのは
	// 概要だけで、記事の本文と案の中身は空にする（PC は「差分を見て反映」で fetch_proposal を呼んで1件ずつ読む）。
	Proposals []SyncPendingArticle `json:"proposals"`
	// HasMore はいずれかの一覧が上限件数（200件）を超えて切り詰められたか。
	HasMore bool `json:"has_more"`
}

// SyncPublishedResponse は fetch_published の応答。公開済み記事の一覧と次ページの有無を返す。
type SyncPublishedResponse struct {
	// ExternalSite は公開サーバーが読者向け HTML を配信しないことを知らせる。記事の同期内容には含めない。
	ExternalSite bool                 `json:"external_site,omitempty"`
	Action       string               `json:"action"`
	Articles     []SyncPendingArticle `json:"articles"`
	HasMore      bool                 `json:"has_more"`
	// Categories は公開サーバーのカテゴリ（最初のページだけ）。
	Categories *SyncCategories `json:"categories,omitempty"`
}

// SyncPublishResponse は publish_article・schedule_article・unschedule_article・unpublish_article の応答。Article は操作した後の記事。
type SyncPublishResponse struct {
	// ExternalSite は校閲承認時、Article.URL を読者向けのリンクに使えないことを知らせる。
	ExternalSite bool           `json:"external_site,omitempty"`
	Action       string         `json:"action"`
	Article      SyncArticleRef `json:"article"`
	// Fingerprint は unpublish_article で下書きに戻した後の、同期する項目の印（SyncSubmitResponse.Fingerprint と同じもの）。
	// PC は Article.UpdatedAt とともに、次に送るときの照合の基準にする（自分の取り下げを食い違いと見なさない）。
	Fingerprint string `json:"fingerprint,omitempty"`
}

// SyncTrashResponse は delete_article・restore_article・purge_article の応答。
type SyncTrashResponse struct {
	Action    string `json:"action"`
	ArticleID string `json:"article_id"`
	// Changed は、この要求で公開サーバーの記事を変えたか。false は、記事がすでに求めた状態だった（ゴミ箱にあった・ゴミ箱に
	// 無かった・記事が無かった）こと。
	Changed bool `json:"changed"`
	// Status は操作の後の記事の状態。記事が無い（完全に削除した）ときは空。
	Status article.Status `json:"status,omitempty"`
	// UpdatedAt と Fingerprint は、restore_article の後の記事の更新日時と同期する項目の印（SyncSubmitResponse.Fingerprint と
	// 同じもの）。PC はこの PC の記事と印が同じときだけ、次に送るときの照合の基準にする。
	UpdatedAt   *time.Time `json:"updated_at,omitempty"`
	Fingerprint string     `json:"fingerprint,omitempty"`
}

// MaxSyncAnalyticsDays は analytics_report で読める期間（日）の上限。日別の詳細は90日だけ残し、レポートは前の期間も
// 含めて days*2 日さかのぼって読むため、その半分にする。
const MaxSyncAnalyticsDays = 45

// SyncAnalyticsTotals は期間の閲覧数（PV）と訪問者数（analytics.Totals）。
type SyncAnalyticsTotals struct {
	Views    int64 `json:"views"`
	Visitors int64 `json:"visitors"`
}

// SyncAnalyticsDay は1日分の閲覧数と訪問者数（analytics.DailyPoint）。Date は公開サーバーのタイムゾーンの暦日（"2006-01-02"）。
type SyncAnalyticsDay struct {
	Date     string `json:"date"`
	Views    int64  `json:"views"`
	Visitors int64  `json:"visitors"`
}

// SyncAnalyticsPage はよく読まれているページの1件（analytics.PageViews）。記事は公開サーバーの記事 ID とスラッグを持ち、
// PC はスラッグで自分の記事と照合する（PC と公開サーバーで記事 ID は違う）。Path は公開サーバーでの公開 URL のパス
// （PC に同じスラッグの記事が無いときに出す）。
type SyncAnalyticsPage struct {
	ArticleID string `json:"article_id"`
	Slug      string `json:"slug"`
	Path      string `json:"path"`
	Title     string `json:"title"`
	Views     int64  `json:"views"`
}

// SyncAnalyticsReferrer は流入元のドメインごとの閲覧数（analytics.ReferrerViews）。Host が空なら直接。
type SyncAnalyticsReferrer struct {
	Host  string `json:"host"`
	Views int64  `json:"views"`
}

// SyncAnalyticsArticle は記事ごとの直近 Days 日の閲覧数。ID は公開サーバーの記事 ID。
type SyncAnalyticsArticle struct {
	ID    string `json:"id"`
	Slug  string `json:"slug"`
	Views int64  `json:"views"`
}

// SyncAnalyticsReportResponse は analytics_report の応答。公開サーバーが数えた数字を、管理画面に出す範囲
// （analytics.Report と同じ項目）だけで返す。Period は今日を含む直近 Days 日、PrevPeriod はその前の Days 日。
// Daily はちょうど Days 日分（古い順）。TopPages・Referrers は閲覧数の多い順に最大 analytics.TopLimit 件。
// Articles は直近 Days 日に読まれた記事（ゴミ箱の記事を除く。閲覧数の多い順）。
type SyncAnalyticsReportResponse struct {
	ExternalSite bool                    `json:"external_site,omitempty"`
	Action       string                  `json:"action"`
	Days         int                     `json:"days"`
	Today        SyncAnalyticsTotals     `json:"today"`
	Yesterday    SyncAnalyticsTotals     `json:"yesterday"`
	Period       SyncAnalyticsTotals     `json:"period"`
	PrevPeriod   SyncAnalyticsTotals     `json:"prev_period"`
	Daily        []SyncAnalyticsDay      `json:"daily"`
	TopPages     []SyncAnalyticsPage     `json:"top_pages"`
	Referrers    []SyncAnalyticsReferrer `json:"referrers"`
	Articles     []SyncAnalyticsArticle  `json:"articles"`
	// DayEndsIn は集計に使った公開サーバーの日（サイトのタイムゾーンの今日。Daily の最後の日付）が終わるまでの秒数（1秒
	// 未満は切り捨て）。PC は読んだ数字をこれより長く覚えない（公開サーバーの日付が変わったら読み直す）。0 なら覚えない。
	// 公開サーバーはいつも返す（0 でも送る）。PC は無い・null の応答を読めない応答とする（ポインタはそれを見分けるため）。
	DayEndsIn *int64 `json:"day_ends_in"`
}

// SyncSiteAccessResponse は get_site_access・set_site_access の応答。公開サーバー自身の閲覧制限の状態を表す。
// パスワードとハッシュは含まない。
type SyncSiteAccessResponse struct {
	Action string `json:"action"`
	// Enabled・User は保存済みの設定。PasswordSet は閲覧用のパスワードを設定済みか。
	Enabled     bool   `json:"enabled"`
	User        string `json:"user"`
	PasswordSet bool   `json:"password_set"`
	// Active は公開サーバーが実際に公開サイトでパスワードを求めているか（サーバーのメモリ上の設定）。
	Active bool `json:"active"`
	// Revision は設定の版。set_site_access の ExpectedRevision に渡す。一度も変えていなければ空。
	Revision string `json:"revision"`
	// SiteURL は公開サーバーに設定されたサイトの URL（BaseURL）。未設定なら空。PC が外部から保護を確かめる先に使う。
	// PC は公開サーバーの応答として扱い、インターネットに公開されたアドレスにだけ接続する。
	SiteURL string `json:"site_url"`
	// CheckPaths は、PC がトップページに加えてパスワードなしで開いてみる公開サイトのパス（"/" から始まる）。
	// CDN などが閲覧制限を有効にする前の応答を保存していそうな、フィード・最新の記事・公開中の画像を並べる。
	CheckPaths []string `json:"check_paths,omitempty"`
	// Changed は set_site_access で設定が変わったか（同じ内容の保存なら false）。
	Changed bool `json:"changed"`
	// InsecureTransport は、この要求が公開サーバーの sorus に TLS で直接届いていないか。true なら、同じ接続では
	// set_site_access を受け付けない（site_access_insecure）。PC は保存のフォームを使えなくし、理由を表示する。
	// 前段のプロキシで TLS を終える構成や、平文の http で接続したときに true になる。
	InsecureTransport bool `json:"insecure_transport,omitempty"`
}

// SyncSettingsValues は更新後の基本設定とサイト構成。
type SyncSettingsValues struct {
	SiteName          string `json:"site_name"`
	SiteNameEn        string `json:"site_name_en"`
	SiteDescription   string `json:"site_description"`
	SiteDescriptionEn string `json:"site_description_en"`
	BaseURL           string `json:"base_url"`
	Copyright         string `json:"copyright"`
	AnalyticsTag      string `json:"analytics_tag"`
	Theme             string `json:"theme"`
	// SiteOGImage は反映後の SNS 共有用サムネイルの URL（/uploads/site-og-*.webp）。未設定（自動生成の画像）なら空。
	SiteOGImage string `json:"site_og_image"`
	// SiteMenu は空でも空の配列で返す。
	SiteMenu []MenuItem `json:"site_menu"`
	// SiteFooterMenu は反映後のフッターのサイトマップ（空でも空の配列）。メニューの子項目とフッターのサイトマップを
	// 知らない古い公開サーバーの応答には無い（nil）。
	SiteFooterMenu *[]MenuItem    `json:"site_footer_menu,omitempty"`
	FrontPage      string         `json:"front_page"`
	FrontSections  []FrontSection `json:"front_sections"`
	// MultilingualEnabled は反映後の多言語対応の ON/OFF。多言語対応の設定を知らない古い公開サーバーの応答には無い（nil）。
	MultilingualEnabled *bool `json:"multilingual_enabled,omitempty"`
	// ShowAuthor は記事や一覧に執筆者名を表示するか。この項目を知らない古い公開サーバーの応答には無く、
	// 読んだ側では nil になる。
	ShowAuthor *bool `json:"show_author,omitempty"`
	// OGImageDesign は反映後の自動生成の OGP 画像のデザイン。この項目を知らない古い公開サーバーの応答には無い（nil）。
	OGImageDesign *string `json:"og_image_design,omitempty"`
	// AIEnabled は反映後に公開サーバーで AI 機能（外部の AI アプリとの連携を含む）が使えるか（環境変数の強制 OFF を
	// 含めた実際の状態）。AI 機能の同期を知らない古い公開サーバーの応答には無い（nil）。AIForcedOff は公開サーバーの
	// 環境変数 SORUS_AI=off で OFF に固定されているか（PC で ON にしても公開サーバーでは OFF のまま）。
	AIEnabled   *bool `json:"ai_enabled,omitempty"`
	AIForcedOff bool  `json:"ai_forced_off,omitempty"`
	// ExternalSiteURL は反映後の「読者が見るサイト」（未設定なら空文字）。DeployHookSet は反映後に「公開したら知らせる URL」が
	// 保存されているか（URL そのものは返さない）。PC はどちらも送った値と同じかを確かめる。
	ExternalSiteURL *string `json:"external_site_url,omitempty"`
	DeployHookSet   *bool   `json:"deploy_hook_set,omitempty"`
}

// SyncSettingsResponse は sync_settings の応答。
type SyncSettingsResponse struct {
	Action   string             `json:"action"`
	Settings SyncSettingsValues `json:"settings"`
	// RevokedMCPTokens・RevokedOAuthApps は RevokeAllMCP で取り消した API トークンと AI アプリの連携の数。
	RevokedMCPTokens int `json:"revoked_mcp_tokens,omitempty"`
	RevokedOAuthApps int `json:"revoked_oauth_apps,omitempty"`
	// ThemePackage は要求の ThemePackage を受け取って配置したテーマ。付けなかった要求の応答には無い。
	ThemePackage *SyncThemePackageResult `json:"theme_package,omitempty"`
	// Categories は、要求の CategoryChanges を適用した後の公開サーバーのカテゴリ。
	Categories *SyncCategories `json:"categories"`
}

// SyncFetchSettingsResponse は fetch_settings の応答。Settings には公開サイトの基本設定だけを含める。
type SyncFetchSettingsResponse struct {
	Action     string         `json:"action"`
	Settings   *SyncSettings  `json:"settings"`
	Categories SyncCategories `json:"categories"`
}

// SyncIssueInviteResponse は issue_invite の応答。InviteCode は発行したトークンと同期 API の URL を束ねた招待コードで、
// この応答でしか受け取れない（公開サーバーはトークン自体を保存しない）。
type SyncIssueInviteResponse struct {
	Action     string    `json:"action"`
	InviteCode string    `json:"invite_code"`
	JTI        string    `json:"jti"`
	Subject    string    `json:"sub"`
	Role       auth.Role `json:"role"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// 発行の経路（SyncTokenRecord.IssuedVia）。
const (
	// TokenIssuedViaCLI は公開サーバーで sorus token create を実行して発行したトークン。
	TokenIssuedViaCLI = "cli"
	// TokenIssuedViaAPI は同期 API の issue_invite で発行したトークン。
	TokenIssuedViaAPI = "api"
	// TokenIssuedViaSeen は発行の記録が無く、初めて使われたときに記録したトークン。
	TokenIssuedViaSeen = "seen"
)

// SyncTokenRecord は公開サーバーが記録している発行済みのトークン1件。トークン自体は含まない。
type SyncTokenRecord struct {
	JTI       string     `db:"jti" json:"jti"`
	Subject   string     `db:"subject" json:"sub"`
	Role      auth.Role  `db:"role" json:"role"`
	IssuedAt  time.Time  `db:"issued_at" json:"issued_at"`
	ExpiresAt time.Time  `db:"expires_at" json:"expires_at"`
	RevokedAt *time.Time `db:"revoked_at" json:"revoked_at,omitempty"`
	// IssuedVia は発行の経路（TokenIssuedViaCLI・TokenIssuedViaAPI・TokenIssuedViaSeen）。
	IssuedVia string `db:"issued_via" json:"issued_via"`
	// IssuedBy は issue_invite で発行した管理者のトークンの sub。それ以外の経路では空。
	IssuedBy string `db:"issued_by" json:"issued_by"`
	// Current はこの要求に使ったトークンか。
	Current bool `db:"-" json:"current"`
}

// SyncListTokensResponse は list_tokens の応答。Tokens は発行日時の新しい順で、該当が無ければ空配列。
// CurrentJTI はこの要求に使ったトークンの ID。
type SyncListTokensResponse struct {
	Action     string            `json:"action"`
	Tokens     []SyncTokenRecord `json:"tokens"`
	CurrentJTI string            `json:"current_jti"`
}

// SyncRevokeTokenResponse は revoke_token の応答。Token は取り消した後の記録。
type SyncRevokeTokenResponse struct {
	Action string          `json:"action"`
	Token  SyncTokenRecord `json:"token"`
}

// 招待コード。同期 API の URL とトークンを1つの文字列に束ね、
// 参加する人が「公開サーバー」の画面に貼るだけで接続できるようにする。
// 形式は InviteCodePrefix に続けて、JSON {"v":1,"url":"<同期 API の URL>","token":"<トークン>"} の
// パディングなしの Base64URL。

// InviteJoinHint は招待コードを受け取った人への案内。画面・エラーの文言・sorus token create・
// deploy/install-server.sh で同じ言い方にする（メニューの名前は i18n の remote_sync）。
const InviteJoinHint = "SORUS の「設定」→「公開先」で「公開サーバーに接続する」を開き、招待コードを貼り付けてください"

// InviteCodePrefix は招待コードの先頭に付ける文字列。
const InviteCodePrefix = "sorus-invite:"

// inviteCodeVersion は招待コードの形式の版。
const inviteCodeVersion = 1

// maxInviteCodeLength は読み取りを受け付ける招待コードの長さ。正規の招待コードは1KB 程度に収まる。
const maxInviteCodeLength = 8192

// ErrInvalidInviteCode は招待コードの形式が正しくないことを示す。画面には表示言語の文言（errorText）で見せる。
var ErrInvalidInviteCode error = newLocalizedError("remote_invite_code_invalid", InviteCodePrefix)

// InviteCode は招待コードの中身。
type InviteCode struct {
	V int `json:"v"`
	// URL は同期 API の完全な URL（例: https://media.example.jp/api/sync-<秘匿パス>）。
	URL   string `json:"url"`
	Token string `json:"token"`
}

// EncodeInviteCode は同期 API の URL syncURL とトークン token から招待コードを作る。読み取り（DecodeInviteCode）と
// 同じ検査をし、参加できない招待コード（http:// の公開サーバーなど）は作らずにエラーを返す。
func EncodeInviteCode(syncURL, token string) (string, error) {
	inv := InviteCode{V: inviteCodeVersion, URL: strings.TrimSpace(syncURL), Token: strings.TrimSpace(token)}
	if err := inv.validate(); err != nil {
		return "", err
	}
	data, err := json.Marshal(inv)
	if err != nil {
		return "", fmt.Errorf("server: invite code: %w", err)
	}
	return InviteCodePrefix + base64.RawURLEncoding.EncodeToString(data), nil
}

// DecodeInviteCode は招待コードを読み、中身を検査して返す。前後の空白・改行と、メールなどで途中に入った改行は無視する。
// 形式・版・URL（https、http はこの PC 内のサーバーだけ）・トークンの形式のどれかが正しくなければエラーを返す。
func DecodeInviteCode(raw string) (*InviteCode, error) {
	s := strings.Join(strings.Fields(raw), "")
	if len(s) > maxInviteCodeLength {
		return nil, ErrInvalidInviteCode
	}
	body, ok := strings.CutPrefix(s, InviteCodePrefix)
	if !ok {
		return nil, ErrInvalidInviteCode
	}
	data, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return nil, ErrInvalidInviteCode
	}
	var inv InviteCode
	if err := json.Unmarshal(data, &inv); err != nil {
		return nil, ErrInvalidInviteCode
	}
	if inv.V != inviteCodeVersion {
		return nil, newLocalizedError("remote_invite_code_newer")
	}
	if err := inv.validate(); err != nil {
		return nil, err
	}
	return &inv, nil
}

// validate は招待コードの URL とトークンを、公開サーバーの設定と同じ規則（normalizeRemoteURL・parseRemoteToken）で検査する。
func (inv InviteCode) validate() error {
	if _, _, err := normalizeRemoteURL(inv.URL); err != nil {
		return newLocalizedError("remote_invite_code_bad_url", err)
	}
	// ここでは形式だけを確かめる（有効期限は、参加するとき handleRemoteJoin が確かめる）。
	if _, err := parseRemoteToken(inv.Token, time.Time{}); err != nil {
		return ErrInvalidInviteCode
	}
	return nil
}
