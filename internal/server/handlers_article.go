package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/ai"
	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/database"
	"sorus/internal/i18n"
	"sorus/internal/lock"
	"sorus/internal/markdown"
	"sorus/internal/mcp"
	"sorus/internal/revision"
	"sorus/internal/scheduler"
)

// articlesPerPage は記事一覧の1ページあたりの件数。
const articlesPerPage = 20

// listTabs は記事一覧のタブの並び。予約投稿（article.StatusScheduled）は保存する状態ではなく、公開日時が未来の
// 公開記事のタブ（article.StatusCondition）。
var listTabs = []article.Status{article.StatusDraft, article.StatusReview, article.StatusScheduled,
	article.StatusPublished, article.StatusDeleted}

// listKinds は記事一覧の「記事 / ページ」の切り替えの並び。
var listKinds = []article.Kind{article.KindPost, article.KindPage}

// 記事フォームの action（押されたボタン）。
const (
	// actionDraft は下書きとして保存する（公開中・予約中の記事は下書きに戻す）。
	actionDraft = "draft"
	// actionSave は状態を変えずに保存する（校閲待ち・予約投稿のまま本文を直す）。
	actionSave = "save"
	// actionReview は保存して校閲を申請する。
	actionReview = "review"
	// actionPublish は保存して公開する。編集者・管理者のみ。
	actionPublish = "publish"
)

// doiPattern は DOI（10.<登録者コード>/<接尾辞>）。
var doiPattern = regexp.MustCompile(`^10\.\d{4,9}/\S+$`)

// maxMetaRunes は学術メタデータの各項目の最大文字数。
const maxMetaRunes = 500

type category struct {
	ID   int64  `db:"id"`
	Name string `db:"name"`
}

// articleRow は記事一覧の1行。
type articleRow struct {
	ID    string `db:"id"`
	Title string `db:"title"`
	Slug  string `db:"slug"`
	// Status は画面に出す状態（article.ViewStatus）。予約中の記事は scheduled。
	Status     article.Status `db:"status"`
	AuthorName string         `db:"author_name"`
	UpdatedAt  time.Time      `db:"-"`
	// PublishedAt は公開日時。予約投稿では公開予定日時。
	PublishedAt     *time.Time      `db:"-"`
	ListUpdatedAt   articleListDate `db:"updated_at"`
	ListPublishedAt articleListDate `db:"published_at"`
	// LockedBy は有効なロックの保持者の表示名。ロックが無ければ空。
	LockedBy string `db:"locked_by_name"`
	// Views は直近 analyticsDays 日の閲覧数（選んだ出どころの数字。listData.ShowViews が false なら使わない）。
	Views int64 `db:"-"`
	// Kind は記事の種類。公開ページの確認リンク（/articles/<slug> か /<slug>）に使う。
	Kind article.Kind `db:"kind"`
	// 多言語ステータス
	Lang                  string `db:"lang"`
	TranslationGroupID    string `db:"translation_group_id"`
	SourceArticleID       string `db:"source_article_id"`
	IsOutdated            bool   `db:"is_outdated"`
	HasEnTranslation      bool   `db:"-"`
	EnArticleID           string `db:"-"`
	EnTranslationOutdated bool   `db:"-"`
	// DatePrimary・DateNote は「日付」の列に出す文（setRowDates）。公開中は公開日時と、公開後に日をまたいで直したときの
	// 更新日（DateNote）、予約中は公開予定日時、下書き・校閲待ち・ゴミ箱は更新日時。
	DatePrimary string `db:"-"`
	DateNote    string `db:"-"`
	// HasProposal は AI アプリからの確認待ちの変更案があるか（handlers_proposal_inbox.go）。
	HasProposal bool `db:"has_proposal"`
	// AuthorID・ProposalID・CanDiscardProposal は ?proposals=1 の一括破棄で各行の権限・案の版を確かめるために使う。
	AuthorID           string `db:"author_id"`
	ProposalID         string `db:"-"`
	CanDiscardProposal bool   `db:"-"`
	RemoteOnly         bool   `db:"-"`
	RemoteStatusKey    string `db:"-"`
	PublicURL          string `db:"-"`
}

type articleViewData struct {
	Article     *article.Article
	AuthorName  string
	Status      article.Status
	ContentHTML template.HTML
	CanEdit     bool
	PublicURL   string
}

type listTab struct {
	Status article.Status
	Label  string
	Count  int
	Active bool
}

// kindTab は記事一覧の「記事 / ページ」の切り替えの1つ。Count は表示中の状態のタブの件数。
type kindTab struct {
	Kind   article.Kind
	Count  int
	Active bool
}

// otherKindLink は空の一覧から、もう一方の種類の一覧へ件数付きで案内するリンク。
type otherKindLink struct {
	Kind  article.Kind
	Count int
	URL   string
}

// listData は article_list.html に渡すデータ。
type listData struct {
	// Kind は表示中の種類（記事 / ページ）。
	Kind     article.Kind
	KindTabs []kindTab
	Status   article.Status
	Tabs     []listTab
	Rows     []articleRow
	Page     int
	PrevPage int
	NextPage int
	// CanPublish は公開中・予約中の記事もゴミ箱へ移せる（編集者・管理者である）か。
	CanPublish bool
	// Lang は言語フィルター（"" = すべて, "ja", "en"）。
	Lang string
	// Query は検索クエリ（タイトル・スラッグの絞り込み）。
	Query string
	// MultilingualEnabled は多言語対応を有効にしているか。OFF なら言語の絞り込み・言語バッジを出さない。
	MultilingualEnabled bool
	// DeletedTitle は「ゴミ箱へ」で移したばかりの記事のタイトル（?deleted=<記事 ID>）。空ならお知らせを出さない。
	// クエリの任意の文字列を画面に出さないよう、ID で引いてゴミ箱にある記事のときだけ入れる。
	DeletedTitle string
	// TrashTotal はゴミ箱の記事とページの合計（「ゴミ箱を空にする」の対象）。ゴミ箱のタブでだけ数える。
	TrashTotal int
	// ShowViews は閲覧数の列を出すか（読者の数字を出せるとき）。ViewsDays はその期間、ViewsSource は出どころの1行の
	// i18n キー、ViewsNotice は外部の出どころから取得できなかった理由の i18n キー（無ければ空。analyticsView）。
	ShowViews   bool
	ViewsDays   int
	ViewsSource string
	ViewsNotice string
	// TrashNotice はゴミ箱の操作の結果を伝える文（?trash=restored|purged|emptied）。無ければ空。
	TrashNotice string
	// Sort は並び順（listSorts のどれか）。空ならタブごとの既定の並び順。
	Sort string
	// Sorts は並び順の選択肢。
	Sorts []sortOption
	// ProposalsOnly は AI アプリからの確認待ちの変更案がある記事だけに絞っているか（?proposals=1。AI 機能が ON のときだけ）。
	// ProposalTotal は変更案がある記事・ページの数（0 で絞っていなければ「変更案あり」を出さない）。
	ProposalsOnly bool
	ProposalTotal int
	// OtherTabs は表示中のタブが空のときに案内する、記事のあるほかのタブ（ゴミ箱を除く。タブの並び順）。
	OtherTabs []listTab
	// KindTotal は表示中の種類の、ゴミ箱以外の記事の数（0 なら「まだ記事がありません」と書き始め方を案内する）。
	KindTotal int
	// OtherKind は表示中の種類が空のときに案内する、記事やページがあるもう一方の種類。
	OtherKind *otherKindLink
	// ProposalRows は表示中の行のうち確認待ちの変更案がある行の数、ProposalBulkCount はそのうちログイン中のユーザーが
	// 破棄できる（mcp.CanDiscardProposal）行の数。ShowProposalBulk は ?proposals=1 で、破棄できる行が1件以上あるか
	// （まとめて破棄する欄と選択の欄を出す）。FirstProposalURL はログイン中のユーザーが編集画面で差分を確かめて反映・破棄できる
	// 最初の変更案の URL（無ければ空）。ProposalBulkNotice・ProposalBulkError はまとめての破棄の結果のお知らせ。
	ProposalRows       int
	ShowProposalBulk   bool
	ProposalBulkCount  int
	FirstProposalURL   string
	ProposalBulkNotice string
	ProposalBulkError  string
	RemoteConnected    bool
	AllPublished       bool
	RemoteListOffline  bool
	ExternalSite       bool
}

// defaultListStatus は状態（?status=）を指定せずに記事一覧を開いたときのタブを返す。下書き・公開中などに決め打ちせず、
// 記事のある最初のタブ（タブの並び順。ゴミ箱は選ばない）にする。どのタブにも無ければ下書き。
func defaultListStatus(counts map[article.Status]int) article.Status {
	for _, st := range listTabs {
		if st != article.StatusDeleted && counts[st] > 0 {
			return st
		}
	}
	return article.StatusDraft
}

// sortOption は記事一覧の並び順の選択肢の1つ。
type sortOption struct {
	Value  string
	Label  string
	Active bool
}

// sortQuery は記事一覧の URL に付ける並び順のクエリ（既定の並び順なら空）。テンプレートのリンクは html/template が
// クエリをエスケープするため、"{{if .Data.Sort}}&sort=…{{end}}" と書く。
func sortQuery(sort string) string {
	if sort == "" {
		return ""
	}
	return "&sort=" + sort
}

// listSorts は記事一覧で選べる並び順（?sort=）。"" はタブごとの既定（公開中は公開日の新しい順、予約中は公開予定の近い順、
// ほかは更新日時の新しい順）。
var listSorts = []string{"", "published_desc", "updated_desc", "updated_asc", "title_asc"}

// validSort は sort が選べる並び順ならそのまま、そうでなければ既定（""）を返す。
func validSort(sort string) string {
	if slices.Contains(listSorts, sort) {
		return sort
	}
	return ""
}

// listOrder は記事一覧の ORDER BY 句。既定の公開中の並びは公開サイトの記事一覧（公開日の新しい順）と同じにする。
func listOrder(status article.Status, sort string) string {
	switch sort {
	case "published_desc":
		return `julianday(COALESCE(a.published_at, a.updated_at)) DESC, a.id`
	case "updated_desc":
		return `julianday(a.updated_at) DESC, a.id`
	case "updated_asc":
		return `julianday(a.updated_at) ASC, a.id`
	case "title_asc":
		return `a.title COLLATE NOCASE ASC, a.id`
	}
	switch status {
	case article.StatusPublished:
		return `julianday(a.published_at) DESC, a.id`
	case article.StatusScheduled:
		return `julianday(a.published_at) ASC, a.id`
	}
	return `julianday(a.updated_at) DESC, a.id`
}

// setRowDates は各行の「日付」の列の文を、画面の言語 lang（"en" なら英語）で入れる。日時はサイトのタイムゾーン loc
// （Server.timeLocation。予約の入力欄と同じ）で出す。
func setRowDates(rows []articleRow, lang string, loc *time.Location) {
	label := func(key string) string { return i18n.Translate(lang, key) }
	for i := range rows {
		r := &rows[i]
		r.DatePrimary, r.DateNote = "", ""
		switch r.Status {
		case article.StatusPublished, article.StatusScheduled:
			if r.PublishedAt == nil || r.PublishedAt.IsZero() {
				r.DatePrimary = label("article_list_updated") + r.UpdatedAt.In(loc).Format(displayTimeLayout)
				continue
			}
			if r.Status == article.StatusScheduled {
				r.DatePrimary = label("article_list_scheduled") + r.PublishedAt.In(loc).Format(displayTimeLayout)
				continue
			}
			r.DatePrimary = label("article_list_published") + r.PublishedAt.In(loc).Format(displayTimeLayout)
			if r.UpdatedAt.Sub(*r.PublishedAt) > 24*time.Hour {
				r.DateNote = label("article_list_updated") + r.UpdatedAt.In(loc).Format("2006/01/02")
			}
		default:
			if !r.UpdatedAt.IsZero() {
				r.DatePrimary = label("article_list_updated") + r.UpdatedAt.In(loc).Format(displayTimeLayout)
			}
		}
	}
}

// IsTrash はゴミ箱のタブを表示しているかを返す。
func (d listData) IsTrash() bool { return d.Status == article.StatusDeleted }

// trashNotices はゴミ箱の操作の後に一覧で伝える文の翻訳キー。クエリの任意文字列を画面に出さないよう、
// ?trash=<key> のキーだけを受け付ける。
var trashNotices = map[string]string{
	"restored": "trash_restored",
	"purged":   "trash_purged",
	"emptied":  "trash_emptied",
}

// kindQuery は記事一覧の URL に付ける種類のクエリ（記事なら空）。既存の記事一覧の URL は変えない。
func kindQuery(kind article.Kind) string {
	if kind == article.KindPage {
		return "&kind=page"
	}
	return ""
}

// articleForm は編集フォームの入力値。
type articleForm struct {
	ID              string
	Title           string
	Slug            string
	Kind            article.Kind // 種類の欄が無い送信では空で、保存済みの種類を変えない
	CategoryID      int64
	Excerpt         string
	ContentMarkdown string
	ReviewNote      string
	// Status は画面に出す状態（article.ViewStatus）。予約中の記事は scheduled。
	Status    article.Status
	UpdatedAt time.Time
	Version   int64
	// PublishedAt は公開日時（予約投稿では公開予定日時）。WasPublished は読者に見えたことがある（公開日時が過去の）記事か。
	// 一度公開した記事は予約にできないため、承認の欄に予約日時を出さない。
	PublishedAt  *time.Time
	WasPublished bool
	// 学術メタデータ（論文・学会発表）。
	DOI, JournalName, ConferenceName, CoAuthors string
	// FeaturedImage はアイキャッチ画像の URL。HasFeaturedImage はフォームに入力欄があったか
	// （欄の無い送信では既存のアイキャッチを消さない）。
	FeaturedImage    string
	HasFeaturedImage bool
	// PublishAt は「公開する」の「日時を決めて予約」で入力した予約日時（datetime-local の値、サイトのタイムゾーン）。空なら今すぐ公開する。
	// 入力の不備で編集画面を出し直すときは、入力欄を開いたまま値を残す。
	PublishAt string

	// 多言語・翻訳フィールド
	Lang               string
	TranslationGroupID string
	SourceArticleID    string
	IsOutdated         bool

	// 固定ページの階層。ParentID は親ページの ID（空なら最上位）、SortOrder は同じ親の中の並び順（入力のままの文字列。
	// applyForm が整数として確かめる）。HasHierarchy はフォームに親ページの欄があったか（欄の無い送信・記事の編集では
	// 保存済みの親・並び順を変えない）。
	ParentID     string
	SortOrder    string
	HasHierarchy bool
}

// HasAcademicMeta は学術メタデータが1つでも入力されているか。編集画面で入力欄を開いておくために使う。
func (f articleForm) HasAcademicMeta() bool {
	return f.DOI != "" || f.JournalName != "" || f.ConferenceName != "" || f.CoAuthors != ""
}

// IsPage はページ（kind = page）の編集か。ページではカテゴリの欄を隠す。
func (f articleForm) IsPage() bool { return f.Kind == article.KindPage }

// editData は article_edit.html に渡すデータ。
type editData struct {
	IsNew           bool
	Form            articleForm
	SavedDraftToken string
	Categories      []category
	// UploadPolicy は画像・動画の欄で、選んだその場で知らせる条件（mediaUploadPolicy。メディアライブラリと同じ）。
	UploadPolicy mediaUploadPolicy
	// Lock は他のユーザーが保持している有効なロック。nil なら自分が編集できる。
	Lock *lock.LockInfo
	// CanForceUnlock は Lock を強制解除できる（管理者である）か。
	CanForceUnlock bool
	// CheckedOut・CheckedOutBy・CheckedOutAt は PC の sorus で編集中の印があるときの表示情報。
	CheckedOut   bool
	CheckedOutBy string
	CheckedOutAt string
	// Conflict は、開いた後にほかの人・端末が記事を更新していた（保存の競合）ため、送った入力を最新版の状態・版で出し直した画面か
	// （conflictData）。表示中の本文は保存されていない入力で、承認・差し戻しの対象（保存済みの最新版）と違うため、承認・差し戻しを
	// 押せなくする。最新版を開き直すか、表示中の内容を保存すれば押せる。
	Conflict bool
	Preview  previewData
	// HeartbeatSeconds はロックのハートビート間隔（秒）。
	HeartbeatSeconds int
	// AIConfigured は AI 執筆アシスタントが使えるか。false ならツールバーのボタンは設定ガイドを表示する。
	AIConfigured bool
	// AITranslateConfigured は自由指示の無い翻訳に使う AI（設定の「翻訳に使う AI」、無ければメイン）が使えるか。メインが未設定でも
	// 翻訳専用の AI（DeepL など）だけ設定してあれば、「AI で直す」の翻訳はできる。
	AITranslateConfigured bool
	// AIProvider は AI アシスタントのプロバイダー名。AIGuide は未設定のときの設定ガイド。
	AIProvider, AIGuide string
	// AIConfiguredProviders は AI モーダルで切り替えられる、使える AI（先頭がメインのプロバイダー）。選んだものの Value を
	// /admin/ai/* の provider に送る。AIProviderKind はメインのプロバイダーの種類（AIConfiguredProviders の先頭の Value）。
	AIConfiguredProviders []aiProviderChoice
	AIProviderKind        string

	// CanPublish は公開・承認・差し戻し・予約ができる（編集者・管理者である）か。
	CanPublish bool
	// Locked は公開中・予約中（article.IsScheduled）の記事で、執筆者には保存できないか。
	Locked bool
	// Revision は、この PC に保存できない公開中の記事（Locked）を、公開サーバーへ提出できる書き手が開いた画面か
	// （writerRevision）。タイトル・抜粋・本文・アイキャッチを直し、この PC の記事を書き換えずに変更案として提出する。
	Revision bool
	// TimeZone は予約の入力欄の日時と、公開日時・公開予定日時の表示に使うタイムゾーンの略称（Server.timeLocation）。
	// PublishedAtText は公開日時（予約中は公開予定日時）をそのタイムゾーンで表した文（無ければ空）。
	TimeZone        string
	PublishedAtText string
	// URLPrefixPost・URLPrefixPage は「URL の末尾」（スラッグ）の前に付く、記事・固定ページの公開 URL（公開サイトの URL が
	// 分かれば本番の URL、分からなければこの PC の相対パス）。入力欄の下の URL の見本に使う。
	URLPrefixPost, URLPrefixPage string
	// Attachments は記事の添付資料、Comments は内部の申し送りコメント。
	Attachments attachmentListData
	Comments    commentListData
	// MinScheduleAt は予約日時の入力欄の最小値（datetime-local 形式、サイトのタイムゾーン）。
	MinScheduleAt string
	// RemoteSync は公開サーバー連携で表示・実行できる操作。
	RemoteSync        remoteSyncView
	RemoteOpenStatus  AutoReceiveStatus
	RemoteOpenDiff    *remoteConflictView
	RemoteProposalURL string
	RemoteTakeover    bool
	DraftSyncNotice   string

	// 多言語編集・左右スプリットビュー
	SourceArticle *article.Article
	ShowSplitView bool
	IsOutdated    bool

	// Proposal は AI アプリ（MCP）から届いた、確認待ちの変更案（handlers_proposal.go）。編集できるときだけ出す。
	// ProposalWaiting は案があるが、他の人が編集中・公開の権限が無いなどでこの画面からは確かめられないとき。
	Proposal        *proposalView
	ProposalWaiting bool
	// SavedBy は今のタイトル・本文を保存した人（分からなければ空）。AI翻訳で編集欄を置き換える前の確認に出す。
	SavedBy string
	// Translator は管理画面の表示言語（Lang）と {{.T}}・{{.THtml}}。editData を受け取るパーシャル（版履歴・AI・SNS のモーダル）が使う。
	i18n.Translator
	// MultilingualEnabled は多言語対応を有効にしているか。OFF なら翻訳ボタン・英語版の作成・言語バッジを出さない。
	MultilingualEnabled bool
	// ParentPages は固定ページの編集で「親ページ」の欄に出す候補（ゴミ箱にない固定ページを階層の順に。自分自身と
	// 自分の子孫は除く）。固定ページの編集のときだけ renderEditPage が埋める。
	ParentPages []parentPageOption
	// Views は公開中の記事の、直近の閲覧数の1行。公開中でないとき・読者の数字を出せないときは nil。
	Views *articleViewsLine
}

// articleViewsLine は編集画面に出す「直近 Days 日で Count 回読まれています」と、数字の出どころ（i18n キー）。Notice は
// 外部の出どころから取得できなかった理由の i18n キー（無ければ空。ダッシュボード・記事一覧と同じ）。
type articleViewsLine struct {
	Count       int64
	Days        int
	SourceLabel string
	Notice      string
}

// parentPageOption は「親ページ」の欄の選択肢1つ。
type parentPageOption struct {
	ID string
	// Label は階層の深さだけ字下げしたタイトル。
	Label string
	// Status は保存した状態（下書き・校閲待ちなどを見分けて添える）。Missing は選択中の親が候補に無い（ゴミ箱にある・
	// 別の言語の）ページであることを示す。
	Status   article.Status
	Missing  bool
	Selected bool
}

// ReadOnly は他のユーザーまたは他 PC が編集中で、閲覧専用で表示するか。
func (d editData) ReadOnly() bool {
	return d.Lock != nil || d.CheckedOut || d.RemoteOpenStatus == AutoReceiveProposalPending ||
		d.RemoteOpenStatus == AutoReceiveConflict || d.RemoteOpenStatus == AutoReceiveOffline
}

// EditableFields はタイトル・抜粋・本文・アイキャッチの欄を直せるか。ほかの人・PC が編集中のときと、保存も変更案の提出も
// できない公開中・予約中の記事（Locked で Revision でない）では直せない（直しても届け先が無いため）。
func (d editData) EditableFields() bool { return !d.ReadOnly() && (!d.Locked || d.Revision) }

// CanCheckRemoteUpdate は、開いている記事をこの PC で取り込める編集画面かを返す。
func (d editData) CanCheckRemoteUpdate() bool {
	if d.RemoteOpenStatus == AutoReceiveConflict {
		return d.RemoteOpenDiff != nil && !d.Locked
	}
	return d.Form.ID != "" && d.Form.Status != article.StatusDeleted && !d.ReadOnly() && !d.Locked && !d.Conflict &&
		(d.RemoteSync.CanSubmit || d.RemoteSync.CanPublish)
}

// CanReviewProposal は変更案の差分を見て反映・破棄できるか。ほかの人・PC が編集中のときと、保存できない公開中・予約中の
// 記事（Locked）では、案があることだけを伝える（ProposalWaiting）。
func (d editData) CanReviewProposal() bool { return !d.ReadOnly() && !d.Locked }

// setAccess は、user がこの画面で公開できるか・保存できない記事か・変更案の画面か（CanPublish・RemoteSync・Locked・Revision）を
// 決める。ReadOnly（Lock・CheckedOut）を入れたあとに呼ぶ。編集画面（renderEditPage）と候補の差分（editAccess）で同じ規則にする。
func (d *editData) setAccess(user *auth.User, rs remoteSyncView) {
	d.CanPublish = canPublish(user)
	d.RemoteSync = rs
	// 公開中・予約中の記事は、公開の権限が無ければ作成者本人でも保存させない（保存は requireArticleAccess が 403 で断る）。
	// 公開サーバーへ提出できる書き手は、公開中の記事を変更案として提出できる（Revision）。
	d.Locked = !d.CanPublish && requiresPublisher(d.Form.Status)
	d.Revision = !d.IsNew && writerRevision(user, d.Form.Status, d.RemoteSync, d.ReadOnly())
}

// writerRevision は、公開の権限の無い書き手 user が、画面に出す状態 st の記事を、この PC に保存せずに変更案として
// 公開サーバーへ提出するか（公開中の記事で、公開サーバーへ提出でき、ほかの人・PC が編集中でない（readOnly でない）とき）を
// 返す。この PC の公開中の記事の行は、作成者本人でも公開の権限が無ければ書き換えない（requireArticleAccess）。予約中の記事は
// 変更案の対象にしない。編集画面の「変更案として提出」（editData.Revision）と、その提出を受け付ける handleRemoteSubmit
// （revisionArticle）は、どちらもこの基準で決める（画面に出した操作だけを受け付け、出さない操作は受け付けない）。
func writerRevision(user *auth.User, st article.Status, rs remoteSyncView, readOnly bool) bool {
	return !readOnly && !canPublish(user) && st == article.StatusPublished && rs.CanSubmit
}

// remoteSubmitButton は partials/remote_sync_modal.html の "remote_sync_submit_button"・
// "remote_conflict_dialog" に渡すデータ。ArticleID が空（保存前の新しい記事）のときは、提出ボタンを「保存して提出」
// （下書きとして保存してから提出する）にし、競合のダイアログは出さない。
type remoteSubmitButton struct {
	ArticleID string
	// Translator は管理画面の表示言語（Lang）と {{.T}}・{{.THtml}}。
	i18n.Translator
}

// RemoteSubmitButton は公開サーバーへの提出ボタンに渡すデータを返す。
func (d editData) RemoteSubmitButton() remoteSubmitButton {
	return remoteSubmitButton{ArticleID: d.Form.ID, Translator: d.Translator}
}

// previewData は partials/preview.html に渡すデータ。HTML は markdown.Render でサニタイズ済み。
type previewData struct {
	HTML     template.HTML
	Headings []markdown.Heading
	// Translator は管理画面の表示言語（Lang。「目次」などの見出しに使う）と {{.T}}・{{.THtml}}。
	i18n.Translator
}

type listQueryOpts struct {
	RawKind       string
	RawStatus     string
	Page          int
	Lang          string
	Query         string
	Sort          string
	ProposalsOnly bool
	AllPublished  bool
}

func listQueryOptsFromQuery(c echo.Context, aiEnabled bool) listQueryOpts {
	pageNum, err := strconv.Atoi(c.QueryParam("page"))
	if err != nil || pageNum < 1 {
		pageNum = 1
	}
	lang := strings.TrimSpace(c.QueryParam("lang"))
	if lang != "ja" && lang != "en" {
		lang = ""
	}
	return listQueryOpts{
		RawKind:       c.QueryParam("kind"),
		RawStatus:     c.QueryParam("status"),
		Page:          pageNum,
		Lang:          lang,
		Query:         strings.TrimSpace(c.QueryParam("q")),
		Sort:          validSort(c.QueryParam("sort")),
		ProposalsOnly: aiEnabled && c.QueryParam("proposals") == "1",
		AllPublished:  c.QueryParam("scope") == "published",
	}
}

func listQueryOptsFromReturnForm(c echo.Context, aiEnabled bool) listQueryOpts {
	lang := strings.TrimSpace(c.FormValue("return_lang"))
	if lang != "ja" && lang != "en" {
		lang = ""
	}
	return listQueryOpts{
		RawKind:       c.FormValue("return_kind"),
		RawStatus:     c.FormValue("return_status"),
		Page:          1,
		Lang:          lang,
		Query:         strings.TrimSpace(c.FormValue("return_q")),
		Sort:          validSort(c.FormValue("return_sort")),
		ProposalsOnly: aiEnabled,
	}
}

// handleArticleList は種類（?kind=post|page、既定は記事）と状態ごとのタブで記事一覧を返す。状態を指定しなければ、
// 記事のある最初のタブを開く（defaultListStatus）。開いたタブが空なら、記事のあるほかのタブを件数とリンクで案内する。
func (s *Server) handleArticleList(c echo.Context) error {
	uiLang := string(language(c))
	opts := listQueryOptsFromQuery(c, s.aiEnabled())
	data, err := s.buildArticleListData(c, opts)
	if err != nil {
		return err
	}
	if data.DeletedTitle != "" && c.QueryParam("flash") == "deleted" {
		// 一覧の上のお知らせが同じことを伝えるので、トースト通知は重ねて出さない（公開先からの取り下げの結果は出す）。
		return s.renderPage(c, http.StatusOK, "article_list", pageTitle(c, "articles"), data, "", false)
	}
	if c.QueryParam("flash") == "proposals_discarded_bulk" {
		msg := i18n.Translate(uiLang, "proposals_discarded_bulk")
		if n, err := strconv.Atoi(c.QueryParam("discarded")); err == nil && n > 0 {
			msg = proposalBulkDiscardedMessage(uiLang, n)
		}
		// 一覧の上のお知らせが結果を伝えるので、トースト通知は重ねて出さない。
		data.ProposalBulkNotice = msg
		return s.renderPage(c, http.StatusOK, "article_list", pageTitle(c, "articles"), data, "", false)
	}
	return s.render(c, http.StatusOK, "article_list", pageTitle(c, "articles"), data)
}

const articleListSyncTimeout = 4 * time.Second

// The public catalog keeps the server's author IDs alongside the summary fields.
// A mirrored article's local author ID only identifies who received it.
type articleRemoteSummary struct {
	ID, Title, Slug, AuthorID, AuthorName, Lang, TranslationGroupID, SourceArticleID string
	Kind                                                                             article.Kind
	Status                                                                           article.Status
	UpdatedAt                                                                        time.Time
	PublishedAt                                                                      *time.Time
	IsOutdated                                                                       bool
	Fingerprint, CheckedOutBy, CheckedOutClient                                      string
}

func summarizeRemoteArticle(p *SyncPendingArticle) articleRemoteSummary {
	return articleRemoteSummary{
		ID: p.ID, Title: p.Title, Slug: p.Slug, Kind: p.Kind, Status: p.Status,
		UpdatedAt: p.UpdatedAt, PublishedAt: p.PublishedAt, AuthorID: p.AuthorID, AuthorName: p.AuthorName,
		Lang: p.Lang, TranslationGroupID: p.TranslationGroupID, SourceArticleID: p.SourceArticleID, IsOutdated: p.IsOutdated,
		Fingerprint: p.fingerprint(), CheckedOutBy: p.CheckedOutBy, CheckedOutClient: p.CheckedOutClient,
	}
}

type articleListRemote struct {
	connected, offline bool
	source             articleListSource
	articles           map[string]articleRemoteSummary
	clientID, url      string
}

// ownArticleSource は user の「自分の記事」の行の出どころを、公開サーバーに問い合わせずに返す。ダッシュボードの件数と
// 「ゴミ箱を空にする」の対象を、記事一覧と同じ範囲（この PC の自分の記事と、この PC で自分が編集中の印を持つ記事）にするために
// 使う。公開サーバーにだけある自分の記事（まだこの PC で受け取っていない下書き・校閲待ち・予約中）は含まない（公開サーバーに
// つながらないときの記事一覧と同じ。ゴミ箱には並ばない）。公開サーバーに接続していなければ、記事一覧と同じくこの PC のすべての記事。
func (s *Server) ownArticleSource(ctx context.Context, user *auth.User) articleListSource {
	cfg, _, ok := s.remoteSyncConfig(auth.CanSubmitDraft)
	if !ok || !user.HasRole(auth.RoleWriter, auth.RoleEditor) {
		return articleListSource{}
	}
	return makeArticleListSource(nil, nil, user.ID, remoteOwnAuthorID(cfg.Token, s.now()), s.heldRemoteCheckouts(ctx, user.ID), false, false)
}

// refreshArticleList は、公開サーバーに接続している書き手・編集者の記事一覧（opts）の行の出どころを、公開サーバーの今の一覧から
// 作る（公開一覧はこの PC に写す）。「自分の記事」は、自分が書いた記事と、この PC で自分が編集中の印を持つ記事
// （heldRemoteCheckouts。公開サーバーにつながらないときは最後に分かった印）。接続していなければ nil（この PC のすべての記事を並べる）。
func (s *Server) refreshArticleList(ctx context.Context, user *auth.User, opts listQueryOpts) *articleListRemote {
	cfg, _, ok := s.remoteSyncConfig(auth.CanSubmitDraft)
	if !ok || !user.HasRole(auth.RoleWriter, auth.RoleEditor) {
		return nil
	}
	// 公開サーバーへの問い合わせだけを articleListSyncTimeout で打ち切る。この PC の DB を読む処理（heldRemoteCheckouts）には、
	// 打ち切った後も使える親の parent を渡す。
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, articleListSyncTimeout)
	defer cancel()
	ctx = context.WithValue(ctx, remoteRetryKey{}, remoteRetryPolicy{Retries: 0})
	type pendingResult struct {
		articles []articleRemoteSummary
		err      error
	}
	// 裏の処理には、自分のチャネルを引数で渡す。待つ側は、受け取り終えた・時間切れになったチャネルの変数を nil にするため、変数を共有すると
	// 競合し、nil に送った処理が終わらなくなる。
	publishedCh := make(chan RemotePublishedSyncResult, 1)
	ownCh := make(chan pendingResult, 1)
	go func(done chan<- RemotePublishedSyncResult) {
		published, err := s.SyncPublishedFromRemote(ctx, user)
		if err != nil {
			s.echo.Logger.Debugf("article list: mirror published articles: %v", err)
		}
		done <- published
	}(publishedCh)
	go func(done chan<- pendingResult) {
		s.RetryRemoteDraftSyncs(ctx)
		if opts.AllPublished {
			// 「公開済みの全記事」は公開一覧だけで描く。自分の公開前の記事（本文をまとめて返す fetch_pending）は読まない。
			done <- pendingResult{}
			return
		}
		own, err := s.fetchOwnRemoteArticles(ctx, cfg)
		r := pendingResult{err: err}
		for i := range own {
			if syncArticleIDPattern.MatchString(own[i].ID) {
				r.articles = append(r.articles, summarizeRemoteArticle(&own[i]))
			}
		}
		done <- r
	}(ownCh)

	var published RemotePublishedSyncResult
	own := pendingResult{err: context.DeadlineExceeded}
	for publishedCh != nil || ownCh != nil {
		select {
		case published = <-publishedCh:
			publishedCh = nil
		case own = <-ownCh:
			ownCh = nil
		case <-ctx.Done():
			publishedCh, ownCh = nil, nil
		}
	}
	if s.loadRemoteConfig() != cfg {
		return nil
	}
	publishedArticles := make([]articleRemoteSummary, 0, len(published.articles))
	for _, p := range published.articles {
		publishedArticles = append(publishedArticles, summarizeRemoteArticle(p))
	}
	remote := &articleListRemote{
		connected: true, offline: (!published.fetched && !published.Busy) || (!opts.AllPublished && own.err != nil),
		articles: make(map[string]articleRemoteSummary), url: cfg.URL,
		clientID: s.getSetting(remoteSettingClientID, ""),
	}
	remote.source = makeArticleListSource(publishedArticles, own.articles, user.ID, remoteOwnAuthorID(cfg.Token, s.now()),
		s.heldRemoteCheckouts(parent, user.ID), opts.AllPublished, published.fetched)
	for _, p := range slices.Concat(own.articles, publishedArticles) {
		remote.articles[p.ID] = p
	}
	return remote
}

func (s *Server) setArticleSyncBadges(ctx context.Context, rows []articleRow, remote articleListRemote) {
	dirty := s.remoteDirtyArticles()
	for i := range rows {
		row := &rows[i]
		p, found := remote.articles[row.ID]
		local, err := s.localArticle(row.ID)
		row.RemoteOnly = err == nil && local == nil
		if row.Status == article.StatusDeleted {
			continue
		}
		item := dirty[row.ID]
		if item.ID != "" && item.Op != remoteArticleSaveDraft {
			continue // Existing publication and withdrawal statuses have manual actions.
		}
		switch {
		case p.CheckedOutBy != "" && (p.CheckedOutClient == "" || p.CheckedOutClient != remote.clientID), remoteEditing(item.ErrorCode):
			row.RemoteStatusKey = "article_sync_elsewhere"
		case row.RemoteOnly:
			row.RemoteStatusKey = "article_sync_on_server"
		case item.Conflict(), local != nil && found && p.Fingerprint != local.RemoteFingerprint:
			row.RemoteStatusKey = "article_sync_newer"
		case item.ID != "", local != nil && local.RemoteFingerprint != "" && errors.Is(s.checkSynced(ctx, local), errLocalUnsent):
			row.RemoteStatusKey = "article_sync_pending"
		case local != nil && found && local.RemoteFingerprint != "" && !remote.offline:
			row.RemoteStatusKey = "article_sync_current"
		}
	}
}

// SyncBadge は、記事一覧の行 row に出す同期の状態の文言のキーを返す（出すものが無ければ空）。公開サーバーに届いていない公開中・予約中の
// 記事は、バナーの件数（RemoteDirtyArticles）と同じ判定で「サーバー未反映」にする。
func (p page) SyncBadge(row articleRow) string {
	item, unsent := p.RemoteDirtyArticles[row.ID]
	switch row.RemoteStatusKey {
	case "", "article_sync_current", "article_sync_pending":
		if unsent && (row.RemoteStatusKey == "" || !item.automatic()) {
			return "remote_dirty_article_badge"
		}
	}
	return row.RemoteStatusKey
}

// buildArticleListData は記事一覧の画面のデータを作る。公開サーバーに接続していれば、行・件数・ゴミ箱・変更案の数を、どれも
// 同じ「自分の記事」（refreshArticleList）から数える。
func (s *Server) buildArticleListData(c echo.Context, opts listQueryOpts) (listData, error) {
	var scope articleListRemote
	if remote := s.refreshArticleList(c.Request().Context(), currentUser(c), opts); remote != nil {
		scope = *remote
	}
	allPublished := scope.connected && opts.AllPublished
	kind := article.Kind(opts.RawKind)
	if !kind.Valid() {
		kind = article.KindPost
	}
	rawStatus := opts.RawStatus
	status := article.Status(rawStatus)
	switch status {
	case article.StatusDraft, article.StatusReview, article.StatusScheduled, article.StatusPublished, article.StatusDeleted:
	default:
		status = article.StatusDraft
	}
	pageNum := opts.Page
	if pageNum < 1 {
		pageNum = 1
	}
	currentLang := opts.Lang
	searchQuery := opts.Query
	sort := opts.Sort
	uiLang := string(language(c))
	proposalsOnly := opts.ProposalsOnly
	if allPublished {
		status, rawStatus, proposalsOnly = article.StatusPublished, string(article.StatusPublished), false
	}

	now := s.now().UTC()
	counts, err := s.countByStatus(kind, now, currentLang, searchQuery, proposalsOnly, scope.source)
	if err != nil {
		return listData{}, err
	}
	kindCounts, err := s.countByKind(now, currentLang, searchQuery, proposalsOnly, scope.source)
	if err != nil {
		return listData{}, err
	}
	// 「変更案あり」で開いたときは、種類を指定していなければ、案がある最初の種類を開く。
	if proposalsOnly && opts.RawKind == "" && kindCounts[kind] == 0 {
		for _, k := range listKinds {
			if kindCounts[k] > 0 {
				kind = k
				if counts, err = s.countByStatus(kind, now, currentLang, searchQuery, proposalsOnly, scope.source); err != nil {
					return listData{}, err
				}
				break
			}
		}
	}
	if rawStatus == "" {
		if scope.connected && !proposalsOnly {
			status = ""
		} else {
			status = defaultListStatus(counts)
		}
	}
	rows, err := s.listArticles(kind, status, now, articlesPerPage+1, (pageNum-1)*articlesPerPage, currentLang, searchQuery, sort, proposalsOnly, scope.source)
	if err != nil {
		return listData{}, err
	}
	setRowDates(rows, uiLang, s.timeLocation())
	if scope.connected {
		s.setArticleSyncBadges(c.Request().Context(), rows, scope)
	}
	views, av, err := s.articleViews(c.Request().Context(), analyticsDays)
	if err != nil {
		return listData{}, err
	}
	external := s.externalArticleSite()
	for i := range rows {
		row := &rows[i]
		row.Views = views[row.ID]
		if row.Status != article.StatusPublished || external {
			continue
		}
		if p, found := scope.articles[row.ID]; found && p.Status == article.StatusPublished {
			row.PublicURL = scope.url + articlePublicPath(p.Kind, p.Slug, p.Lang)
		} else {
			row.PublicURL = articlePublicPath(row.Kind, row.Slug, row.Lang)
		}
	}

	data := listData{
		ExternalSite: external,
		ShowViews:    av.Measurable(),
		ViewsDays:    av.Days,
		ViewsSource:  av.SourceLabel,
		ViewsNotice:  av.Notice,
		Kind:         kind,
		KindTotal:    kindCounts[kind],
		Status:       status,
		Rows:         rows,
		Page:         pageNum,
		CanPublish:   canPublish(currentUser(c)),
		Lang:         currentLang,
		Query:        searchQuery,
		Sort:         sort,

		MultilingualEnabled: s.isMultilingualEnabled(),
		ProposalsOnly:       proposalsOnly,
		RemoteConnected:     scope.connected,
		AllPublished:        allPublished,
		RemoteListOffline:   scope.offline,
	}
	if s.aiEnabled() {
		if data.ProposalTotal, err = s.countProposals(c, scope.source); err != nil {
			return listData{}, err
		}
	}
	for _, v := range listSorts {
		key := "sort_default"
		if v != "" {
			key = "sort_" + v
		}
		data.Sorts = append(data.Sorts, sortOption{Value: v, Label: i18n.Translate(uiLang, key), Active: v == sort})
	}
	for _, k := range listKinds {
		data.KindTabs = append(data.KindTabs, kindTab{Kind: k, Count: kindCounts[k], Active: k == kind})
	}
	if data.KindTotal == 0 && !proposalsOnly && status != article.StatusDeleted {
		otherKind := article.KindPage
		if kind == article.KindPage {
			otherKind = article.KindPost
		}
		if count := kindCounts[otherKind]; count > 0 {
			params := url.Values{"kind": {string(otherKind)}}
			if allPublished {
				params.Set("scope", "published")
			}
			if currentLang != "" {
				params.Set("lang", currentLang)
			}
			if searchQuery != "" {
				params.Set("q", searchQuery)
			}
			if sort != "" {
				params.Set("sort", sort)
			}
			dest := url.URL{Path: "/admin/articles", RawQuery: params.Encode()}
			data.OtherKind = &otherKindLink{Kind: otherKind, Count: count, URL: dest.String()}
		}
	}
	if len(rows) > articlesPerPage {
		data.Rows = rows[:articlesPerPage]
		data.NextPage = pageNum + 1
	}
	if pageNum > 1 {
		data.PrevPage = pageNum - 1
	}
	if s.aiEnabled() {
		proposalRows, bulkCount, firstURL, err := s.populateRowProposals(c.Request().Context(), currentUser(c), data.Rows)
		if err != nil {
			return listData{}, err
		}
		data.ProposalRows, data.ProposalBulkCount, data.FirstProposalURL = proposalRows, bulkCount, firstURL
		data.ShowProposalBulk = proposalsOnly && bulkCount > 0
	}
	if scope.connected && !allPublished {
		data.Tabs = append(data.Tabs, listTab{Count: data.KindTotal, Active: status == ""})
	}
	for _, st := range listTabs {
		tab := listTab{Status: st, Label: statusLabel(st), Count: counts[st], Active: st == status}
		data.Tabs = append(data.Tabs, tab)
		if !tab.Active && tab.Count > 0 && st != article.StatusDeleted {
			data.OtherTabs = append(data.OtherTabs, tab)
		}
	}
	if status == article.StatusDeleted {
		trash, err := s.trashArticleIDs(c.Request().Context(), scope.source)
		if err != nil {
			return listData{}, err
		}
		data.TrashTotal = len(trash)
		if key, ok := trashNotices[c.QueryParam("trash")]; ok {
			data.TrashNotice = i18n.Translate(uiLang, key)
		}
	}
	if id := c.QueryParam("deleted"); id != "" {
		if a, err := s.articles.GetByID(id); err == nil && a.Status == article.StatusDeleted {
			data.DeletedTitle = a.Title
		}
	}
	return data, nil
}

// handleArticleNew は新規記事の編集画面を返す。?kind=page ならページとして書き始める。保存前の記事にはロックを取らない。
func (s *Server) handleArticleNew(c echo.Context) error {
	cats, err := s.listCategories()
	if err != nil {
		return err
	}
	data := editData{IsNew: true, Form: articleForm{Status: article.StatusDraft, Kind: article.KindPost, Lang: "ja"}}
	if len(cats) > 0 {
		data.Form.CategoryID = cats[0].ID
	}
	if article.Kind(c.QueryParam("kind")) == article.KindPage {
		data.Form.Kind = article.KindPage
		// ページはカテゴリを表示しないため、既定のカテゴリ（未分類）に入れる。
		if data.Form.CategoryID, err = s.defaultCategoryID(); err != nil {
			return err
		}
	}

	sourceID := strings.TrimSpace(c.QueryParam("source_article_id"))
	targetLang := strings.TrimSpace(c.QueryParam("lang"))
	if sourceID != "" {
		src, err := s.articles.GetByID(sourceID)
		if err == nil && src != nil {
			if targetLang == "" {
				targetLang = "en"
			}
			data.Form.Lang = targetLang
			data.Form.SourceArticleID = src.ID
			groupID := src.TranslationGroupID
			if groupID == "" {
				groupID = src.ID
			}
			data.Form.TranslationGroupID = groupID
			data.Form.CategoryID = src.CategoryID
			data.Form.FeaturedImage = src.FeaturedImage
			data.Form.HasFeaturedImage = src.FeaturedImage != ""
			data.Form.Kind = src.Kind
			data.SourceArticle = src
			data.ShowSplitView = true
		}
	}

	return s.renderEdit(c, http.StatusOK, data)
}

// handleArticleView は記事を読み取り専用で表示する。主に記事を編集できない管理者が中身を確かめるために使う。
// 執筆チーム内では非公開の記事を共有するため、ログインしている人なら誰の記事でも開ける。
func (s *Server) handleArticleView(c echo.Context) error {
	a, err := s.articles.GetByID(c.Param("id"))
	if errors.Is(err, article.ErrNotFound) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	canEdit := currentUser(c).HasRole(auth.RoleEditor, auth.RoleWriter)
	var authorName string
	if err := s.db.Get(&authorName, `SELECT COALESCE(NULLIF(display_name, ''), username, '') FROM users WHERE id = ?`, a.AuthorID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	status := article.ViewStatus(a, s.now())
	publicURL := ""
	if status == article.StatusPublished && !s.externalArticleSite() {
		publicURL = a.URL()
	}
	data := articleViewData{
		Article: a, AuthorName: authorName, Status: status, ContentHTML: template.HTML(a.ContentHTML),
		CanEdit: canEdit, PublicURL: publicURL,
	}
	return s.render(c, http.StatusOK, "article_view", a.Title, data)
}

// handleArticleCreate は新規記事を作成し、その編集画面へリダイレクトする。
func (s *Server) handleArticleCreate(c echo.Context) error {
	form := readArticleForm(c)
	token := c.FormValue("draft_token")
	user := currentUser(c)
	a := &article.Article{AuthorID: user.ID, LastEditedBy: user.ID}
	action := c.FormValue("action")
	if msg, err := s.applyForm(c, a, form, action, user); err != nil {
		return err
	} else if msg != "" {
		return s.renderFormError(c, http.StatusUnprocessableEntity, editData{IsNew: true, Form: form}, msg)
	}
	if err := s.articles.Save(a); err != nil {
		return s.saveError(c, editData{IsNew: true, Form: form}, err)
	}

	if a.Lang == "en" {
		// 保存で要更新の印を消したら、呼び出し側の a にも写す（同期の基準は remote_fingerprint のまま変えない）。
		if s.articles.ClearOutdated(c.Request().Context(), a.ID) == nil {
			a.IsOutdated = false
		}
	} else if a.Lang == "ja" && a.TranslationGroupID != "" && a.TranslationGroupID != a.ID {
		_ = s.articles.MarkTranslationsOutdated(c.Request().Context(), a.TranslationGroupID, a.ID)
	}

	s.reindexArticle(c, a.ID)
	s.trackScheduled(c, a.ID)
	createComment := "作成"
	if action == actionReview || action == actionPublish {
		createComment = revisionComment(a, action, createComment, s.now())
	}
	s.snapshot(c, a, createComment)
	if a.Status == article.StatusReview {
		s.addSystemComment(c, a.ID, reviewRequestComment(form.ReviewNote))
		return c.Redirect(http.StatusSeeOther, reviewRedirect(a.Kind, token))
	}
	flash := "created"
	switch article.ViewStatus(a, s.now()) {
	case article.StatusScheduled:
		// 予約も公開サーバーへ届ける（この PC を閉じていても、その時刻に公開される）。
		flash = "scheduled"
		if s.canRemotePublish(user) {
			flash = s.remotePublishFlash(c, a)
		}
	case article.StatusPublished:
		// 今すぐ公開した記事は、記事公開時の自動反映の設定に従ってサイトに反映し、その旨を知らせる。
		if key := s.reflectAfterPublish(); key != "" {
			flash = key
		}
		// いまの公開方式が公開サーバーのときだけ送る（静的サイトへの自動反映と両方へ送らない。publish_method.go）。
		if s.canRemotePublish(user) {
			flash = s.remotePublishFlash(c, a)
		}
	}
	return c.Redirect(http.StatusSeeOther, articleEditRedirect(a.ID, flash, token))
}

// requireArticleAccess は記事の変更・編集権限を確かめる。編集者・管理者は全員の記事を操作でき、
// 執筆者は自分の下書き・校閲待ちのみ操作可能。公開中・予約中の記事は GET の編集画面のみ閲覧専用で許可し、
// 更新系の操作は 403 で拒否する（作成者本人でも、公開の権限が無ければ読者に見える記事を直接書き換えない。
// 校閲を経ない内容が公開記事に入らないようにするため）。
func requireArticleAccess(user *auth.User, a *article.Article, allowPublishedReadOnly bool) error {
	if user.HasRole(auth.RoleEditor) {
		return nil
	}
	if requiresPublisher(a.Status) {
		if allowPublishedReadOnly {
			return nil
		}
		return echo.NewHTTPError(http.StatusForbidden, newLocalizedError("article_err_edit_published_only"))
	}
	if a.AuthorID != user.ID {
		return echo.NewHTTPError(http.StatusForbidden, newLocalizedError("article_err_edit_other_writer"))
	}
	return nil
}

// canTakeoverCheckout は要求が force（ほかの人の編集中の印を引き継ぐ）を求め、user にその権限があるかを返す。
// 引き継げるのは公開の権限を持つ人（canPublish: 編集者・管理者）だけで、管理画面の保存・申請・削除・復元と、公開サーバーへの
// 要求（提出・取り込み・編集中の印の解除）で同じ規則にする。権限の無い人の force は無視し、編集中の印を理由に断る。
// 値はフォームでも JSON でもよい（remoteFlag）。
func canTakeoverCheckout(c echo.Context, user *auth.User) bool {
	return canPublish(user) && remoteFlag(c, "force")
}

func (s *Server) checkoutView(a *article.Article) (checkedOut bool, by, at string) {
	if a == nil || !a.IsCheckedOut(s.now()) {
		return false, "", ""
	}
	if a.CheckedOutAt != nil {
		at = a.CheckedOutAt.In(s.timeLocation()).Format(displayTimeLayout)
	}
	return true, a.CheckedOutBy, at
}

func checkedOutErrorMessage(by, op string) *localizedError {
	key := "article_err_checked_out_save"
	switch op {
	case "削除":
		key = "article_err_checked_out_delete"
	case "復元":
		key = "article_err_checked_out_restore"
	case "校閲申請":
		key = "article_err_checked_out_submit"
	case "差し戻し":
		key = "article_err_checked_out_reject"
	case "承認":
		key = "article_err_checked_out_approve"
	}
	return newLocalizedError(key, by)
}

// baseVersionMatches は、送られた base_version（編集画面を開いたときの記事の版）が保存済みの記事 a の版と同じかを返す。
// 送られていない・形式が正しくないときも違うとみなす（どの版を見て操作したか分からない要求で上書きしない）。
// 編集画面の保存・校閲申請・承認・差し戻しのフォームは、どれも base_version を送る。
func baseVersionMatches(c echo.Context, a *article.Article) bool {
	v, err := strconv.ParseInt(strings.TrimSpace(c.FormValue("base_version")), 10, 64)
	return err == nil && v > 0 && v == a.Version
}

func clearCheckoutInTx(ctx context.Context, conn *sqlx.Conn, id string) error {
	if _, err := conn.ExecContext(ctx,
		`UPDATE articles SET checked_out_by = '', checked_out_client = '', checked_out_at = NULL WHERE id = ?`, id); err != nil {
		return err
	}
	return nil
}

// checkedOutError は、記事を書き込むトランザクションの中で、ほかの PC の有効な編集中の印（チェックアウト）を見つけたことを示す。
type checkedOutError struct{ by string }

func (e *checkedOutError) Error() string { return "article is checked out by " + e.by }

// writeGuard は、管理画面で記事を書き込む操作（保存・校閲申請・承認・差し戻し）の書き込みトランザクションの中で、
// 版を確かめた後・書き込む直前に確かめる article.TxHook を返す。読んでから書き込むまでの間に変わりうることを、
// 書き込みと同じトランザクションで確かめ直す。
//  1. userID が記事 id の有効な編集ロックを保持している（無ければ lock.ErrNotLockHolder）。
//  2. ほかの PC の有効なチェックアウトが無い（あれば *checkedOutError）。force（canTakeoverCheckout）なら印を外し、
//     cleared が nil でなければ *cleared を true にする。
//  3. extra（nil でもよい）。
func (s *Server) writeGuard(id, userID string, force bool, cleared *bool, extra article.TxHook) article.TxHook {
	return func(ctx context.Context, conn *sqlx.Conn, now time.Time) error {
		if err := s.locker.RequireHeldIn(ctx, conn, id, userID); err != nil {
			return err
		}
		cur, err := article.GetByIDIn(ctx, conn, id)
		if err != nil {
			return err
		}
		if cur.IsCheckedOut(s.now()) {
			if !force {
				return &checkedOutError{by: cur.CheckedOutBy}
			}
			if err := clearCheckoutInTx(ctx, conn, id); err != nil {
				return err
			}
			if cleared != nil {
				*cleared = true
			}
		}
		if extra != nil {
			return extra(ctx, conn, now)
		}
		return nil
	}
}

// softDeleteIfUnchanged は記事 read を、保存済みの記事が read の版のまま（版番号・状態が同じ）なら、guard（writeGuard）を確かめた
// 同じ書き込みトランザクションでゴミ箱へ移す（article.Service.SoftDelete と同じ書き換え。予約中の未来の公開日時は消す）。
// 読んだ後に記事が変わっていた（無くなったときも）なら article.ErrChanged、guard が断ればそのエラーを返し、どちらも何も変えない。
// 記事を読んでからゴミ箱へ移すまでの間に、編集ロックを失った・ほかの PC が編集中にした・公開された記事を、古い読み取りのまま
// 消さないために使う。
func (s *Server) softDeleteIfUnchanged(ctx context.Context, read *article.Article, guard article.TxHook) error {
	conn, err := s.db.Connx(ctx)
	if err != nil {
		return fmt.Errorf("server: soft delete: acquire conn: %w", err)
	}
	defer conn.Close()
	tx, err := database.BeginImmediate(ctx, conn)
	if err != nil {
		return fmt.Errorf("server: soft delete: begin: %w", err)
	}
	defer tx.Rollback()
	cur, err := article.GetByIDIn(ctx, conn, read.ID)
	if errors.Is(err, article.ErrNotFound) {
		return article.ErrChanged
	}
	if err != nil {
		return err
	}
	if cur.Version != read.Version || cur.Status != read.Status {
		return article.ErrChanged
	}
	now := s.now().UTC()
	if guard != nil {
		if err := guard(ctx, conn, now); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, `UPDATE articles SET status = ?, updated_at = ?, version = version + 1,
			published_at = CASE WHEN julianday(published_at) > julianday(?) THEN NULL ELSE published_at END
		WHERE id = ?`, article.StatusDeleted, now, now, read.ID); err != nil {
		return fmt.Errorf("server: soft delete: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("server: soft delete: commit: %w", err)
	}
	return nil
}

// lockLostKey は、書き込むトランザクションの中で編集ロックを保持していなかった（失効した・解除された・他の人が獲得した）ときの
// 文の辞書のキー。
const lockLostKey = "article_err_lock_lost_save"

// changedKey は、編集画面を開いた後にほかの人・端末が記事を更新していたため保存しなかったときの文の辞書のキー。
const changedKey = "article_err_changed_elsewhere"

// conflictData は、編集画面を開いた後にほかの人・端末が記事を更新していた（保存の競合）ときに、送った入力 form を保存済みの
// 最新の記事 latest の状態・版で出し直す編集画面のデータ。表示中の本文は保存されていないため、保存済みの最新版に対して行う
// 承認・差し戻しは押せなくする（Conflict）。
func (s *Server) conflictData(form articleForm, latest *article.Article) editData {
	d := editData{Form: withStoredState(form, latest, s.now()), Conflict: true}
	d.CheckedOut, d.CheckedOutBy, d.CheckedOutAt = s.checkoutView(latest)
	return d
}

// othersLock は記事 id の、他の人が保持している有効なロックを返す（無ければ nil）。エラー画面を閲覧専用で出すかの判断に使う。
func (s *Server) othersLock(ctx context.Context, id, userID string) *lock.LockInfo {
	if info, err := s.locker.Check(ctx, id, userID); err == nil && info.IsLocked && !info.IsOwnLock {
		return info
	}
	return nil
}

// handleArticleEdit は記事の編集画面を返す。ロックを獲得できれば編集可能、
// 他のユーザーまたは PC が編集中なら警告バナー付きの閲覧専用モードで表示する。
func (s *Server) handleArticleEdit(c echo.Context) error {
	id := c.Param("id")
	user := currentUser(c)
	ctx := c.Request().Context()

	a, err := s.localArticle(id)
	if err != nil {
		return err
	}
	if a != nil {
		if err := requireArticleAccess(user, a, true); err != nil {
			return err
		}
	}

	data := editData{SavedDraftToken: c.QueryParam("saved_draft_token")}
	receiveTimeout := 12 * time.Second
	if a != nil {
		receiveTimeout = 4 * time.Second
	}
	receiveCtx, cancel := context.WithTimeout(ctx, receiveTimeout)
	res, receiveErr := s.AutoReceiveForEdit(receiveCtx, id, user)
	cancel()
	if receiveErr != nil {
		c.Logger().Warnf("article edit: receive %s: %v", id, receiveErr)
	}
	s.noteEditCheckout(ctx, id, user, res)
	// Reload the stored article after receiving it, including a concurrent import.
	if res.Status != AutoReceiveSkipped || res.Server != nil {
		if a, err = s.localArticle(id); err != nil {
			return err
		}
	}
	if err := s.noteEditState(ctx, a, user, res); err != nil {
		c.Logger().Warnf("article edit: %v", err)
	}
	if a == nil && res.Server == nil {
		if receiveErr != nil {
			return echo.NewHTTPError(http.StatusBadGateway, localizedMessage(c, "article_sync_open_failed"))
		}
		return echo.ErrNotFound
	}
	if a != nil {
		if err := requireArticleAccess(user, a, true); err != nil {
			return err
		}
		data.Form = formFromArticle(a, s.now())
	} else {
		p := res.Server
		data.Form = articleForm{ID: p.ID, Title: p.Title, Slug: p.Slug, ContentMarkdown: p.ContentMarkdown, Excerpt: p.Excerpt,
			Kind: p.Kind, Lang: p.Lang, PublishedAt: p.PublishedAt,
			Status: article.ViewStatus(&article.Article{Status: p.Status, PublishedAt: p.PublishedAt}, s.now())}
	}
	switch res.Status {
	case AutoReceiveConflict:
		data.RemoteOpenStatus = res.Status
		if a != nil && res.Server != nil {
			p := res.Server
			diff, err := s.conflictView(c, SyncConflictResponse{Article: p.SyncArticle, Category: p.CategoryContent, ServerUpdatedAt: p.UpdatedAt, ServerAuthorName: p.AuthorName}, a)
			if err != nil {
				return err
			}
			data.RemoteOpenDiff = &diff
		}
	case AutoReceiveCheckedOut:
		data.RemoteOpenStatus = res.Status
		data.CheckedOut, data.CheckedOutBy = true, res.CheckedOutBy
		if p := res.Server; p != nil {
			if p.CheckedOutAt != nil {
				data.CheckedOutAt = p.CheckedOutAt.In(s.timeLocation()).Format(displayTimeLayout)
			}
			data.RemoteTakeover = s.remoteSyncViewFor(user).CanReview && !requiresPublisher(p.Status)
		}
	case AutoReceiveProposalPending:
		data.RemoteOpenStatus = res.Status
		if s.aiEnabled() && s.remoteSyncViewFor(user).CanReview {
			data.RemoteProposalURL = manuscriptProposalURL(id)
		}
	}
	if a == nil && !data.ReadOnly() {
		data.RemoteOpenStatus = AutoReceiveOffline
	}
	if checkedOut, by, at := s.checkoutView(a); checkedOut && !data.CheckedOut {
		data.CheckedOut = true
		data.CheckedOutBy = by
		data.CheckedOutAt = at
	}
	if a == nil {
		return s.renderEdit(c, http.StatusOK, data)
	}
	if data.ReadOnly() {
		data.Lock = s.othersLock(ctx, id, user.ID)
	} else if requireArticleAccess(user, a, false) != nil {
		// 書き込めない人（公開中・予約中の記事を開いた公開の権限の無い執筆者）は閲覧専用（renderEditPage の Locked）。
		// 開いただけで編集ロックを獲得すると、編集者が保存できなくなるため獲得せず、ほかの人のロックを表示するだけにする。
		data.Lock = s.othersLock(ctx, id, user.ID)
	} else {
		info, err := s.locker.Acquire(ctx, id, user.ID)
		if errors.Is(err, lock.ErrArticleNotFound) {
			return echo.ErrNotFound
		}
		if err != nil && !errors.Is(err, lock.ErrAlreadyLocked) {
			return err
		}
		if info != nil && !info.IsOwnLock {
			data.Lock = info
		}
	}
	switch c.QueryParam("flash") {
	case "article_sync_draft_sent", "article_sync_draft_local", "article_sync_draft_retry", "article_sync_draft_proposed":
		data.DraftSyncNotice = c.QueryParam("flash")
	}
	// ゴミ箱の記事の送れなかった同期は、公開サーバーでもゴミ箱へ移すこと（保存の知らせは出さない）。
	if item := s.activeRemoteDirtyArticles()[id]; item.Op == remoteArticleSaveDraft && item.Queued() && a.Status != article.StatusDeleted {
		data.DraftSyncNotice = "article_sync_draft_retry"
	}

	// 多言語編集（原文・スプリットビュー・要更新）の解決
	if a.Lang == "en" || a.IsOutdated || (a.SourceArticleID.Valid && a.SourceArticleID.String != "") {
		var src *article.Article
		if a.SourceArticleID.Valid && a.SourceArticleID.String != "" {
			src, _ = s.articles.GetByID(a.SourceArticleID.String)
		}
		if src == nil && a.TranslationGroupID != "" {
			src, _ = s.articles.Translation(c.Request().Context(), a.TranslationGroupID, "ja")
		}
		if src != nil {
			data.SourceArticle = src
			data.ShowSplitView = true
		}
		data.IsOutdated = a.IsOutdated
	}

	return s.renderEdit(c, http.StatusOK, data)
}

// noteEditState は、公開中・予約中の記事 a の編集画面を開いて受け取り res を確かめたら、送れなかった記録（remoteDirtyArticle）を、そのとき
// 分かった公開サーバーの今の状態に合わせる。送って断られたときと同じ記録なので、どの画面のバナーも、利用者が選ぶまで送れない記事として扱う。
//
//   - 食い違っている: 食い違いにする。
//   - 食い違いを記録した記事・送るもの（unsentArticles）のある記事が、公開サーバーから無くなっている: 削除されたことにする。
//   - 食い違いも削除も無くなった・送るものが無い: 記録を消す。
//   - それ以外（ほかの人が編集中・確かめられなかった・ほかの理由で送れなかった）と、取り下げなど、ほかの操作の記録: 変えない。
//
// つないだ公開サーバーを確かめ終えるまで（alignedWith）は、別の公開サーバーと比べたかもしれないので、何も変えない。
func (s *Server) noteEditState(ctx context.Context, a *article.Article, user *auth.User, res *AutoReceiveResult) error {
	if a == nil || a.Status != article.StatusPublished || !s.remotePublishActive() || !s.remoteSenderFor(user, res.cfg).Content {
		return nil
	}
	destination, ok := s.remoteDestination(res.cfg)
	old, recorded := s.remoteDirtyArticles()[a.ID]
	if !ok || !s.alignedWith(res.cfg) || recorded && !old.automatic() && (old.Op != remoteArticlePublish || old.RemoteAction != "") {
		return nil
	}
	list, err := s.unsentArticles(ctx)
	if err != nil {
		return err
	}
	unsent := slices.ContainsFunc(list, func(item remoteDirtyArticle) bool { return item.ID == a.ID })
	var state error // 記録する状態。nil なら記録を消す。
	switch {
	case res.Status == AutoReceiveConflict:
		state = &remoteError{Status: http.StatusConflict, Code: SyncConflictCode}
	case res.Missing && (old.Conflict() || !recorded && unsent && a.RemoteFingerprint != ""):
		state = &remoteError{Status: http.StatusNotFound, Code: SyncArticleNotFoundCode}
	case res.Status == AutoReceiveOK && (!unsent || old.Deleted() || old.Conflict()):
	default:
		return nil
	}
	s.recordRemoteArticleResult(destination, remoteDirtyArticle{ID: a.ID, Title: a.Title, Op: remoteArticlePublish}, state)
	return nil
}

// noteEditCheckout は、編集画面を開いたときの受け取り res で分かった公開サーバーの編集中の印を、この PC の記録（noteRemoteCheckout）
// に写す。この PC がいま印を付けたなら、開いた利用者 user の「自分の記事」に並べる。この PC がもともと印を持っていた記事は、
// 引き継いだ利用者の記事のまま（開いただけでは引き継がない）。ほかの PC の印か印が無ければ記録を消す。公開サーバーの記事を
// 読めなかったときは何も変えない。
func (s *Server) noteEditCheckout(ctx context.Context, id string, user *auth.User, res *AutoReceiveResult) {
	if res == nil || res.Server == nil {
		return
	}
	p, mine := res.Server, s.remoteClientID(ctx)
	switch {
	case res.Status == AutoReceiveOK && res.CheckedOut:
		holder, at := user.ID, s.now()
		if p.CheckedOutClient == mine && p.CheckedOutAt != nil {
			at = *p.CheckedOutAt
			if items, err := remoteCheckoutsIn(ctx, s.db); err == nil {
				if cur, found := items[id]; found && cur.held(s.now()) {
					holder = cur.UserID
				}
			}
		}
		s.noteRemoteCheckout(ctx, res.cfg, id, holder, true, at)
	case p.CheckedOutClient != mine:
		s.noteRemoteCheckout(ctx, res.cfg, id, "", false, time.Time{})
	}
}

// handleArticleSave は記事を保存し、action に応じて公開や校閲申請も行う。
// 保存前にロックを獲得（自分のロックなら延長）し、他のユーザーが編集中なら 409 で拒否する。
func (s *Server) handleArticleSave(c echo.Context) error {
	id := c.Param("id")
	token := c.FormValue("draft_token")
	action := c.FormValue("action")
	user := currentUser(c)
	ctx := c.Request().Context()
	form := readArticleForm(c)
	form.ID = id
	force := canTakeoverCheckout(c, user)

	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := requireArticleAccess(user, a, action == actionReview); err != nil {
		return err
	}
	if action == actionReview {
		// 申請できない状態の記事では、編集ロックを取る前に操作を断る。
		if _, err := nextStatus(a.Status, action, user); err != nil {
			return err
		}
	}
	if checkedOut, by, at := s.checkoutView(a); checkedOut && !force {
		return s.renderFormError(c, http.StatusConflict, editData{
			Form:         withStoredState(form, a, s.now()),
			CheckedOut:   true,
			CheckedOutBy: by,
			CheckedOutAt: at,
		}, checkedOutErrorMessage(by, "保存").text(string(language(c))))
	}

	info, err := s.locker.Acquire(ctx, id, user.ID)
	if errors.Is(err, lock.ErrArticleNotFound) {
		return echo.ErrNotFound
	}
	if errors.Is(err, lock.ErrAlreadyLocked) {
		// 入力内容を失わないよう、送信された値を閲覧専用で表示し直す。
		return s.renderFormError(c, http.StatusConflict, editData{Form: withStoredState(form, a, s.now()), Lock: info},
			i18n.Translate(string(language(c)), "article_err_editing_save_failed", info.UserName))
	}
	if err != nil {
		return err
	}

	// ロック獲得後に読み直し、版情報を最新にする（ロックの列は Save が書き換えない）。
	a, err = s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := requireArticleAccess(user, a, action == actionReview); err != nil {
		return err
	}
	if checkedOut, by, at := s.checkoutView(a); checkedOut && !force {
		return s.renderFormError(c, http.StatusConflict, editData{
			Form:         withStoredState(form, a, s.now()),
			CheckedOut:   true,
			CheckedOutBy: by,
			CheckedOutAt: at,
		}, checkedOutErrorMessage(by, "保存").text(string(language(c))))
	}
	read := *a
	if !baseVersionMatches(c, &read) {
		return s.renderFormError(c, http.StatusConflict, s.conflictData(form, &read), localizedMessage(c, changedKey))
	}
	if base, parseErr := strconv.ParseInt(c.FormValue("base_updated_at"), 10, 64); parseErr == nil && base != 0 && base != read.UpdatedAt.Unix() {
		return s.renderFormError(c, http.StatusConflict, s.conflictData(form, &read), localizedMessage(c, changedKey))
	}
	// AI アプリの変更案を編集欄に反映して保存するときは、確かめた案と記事の内容が変わっていないかを確かめる。
	// AI 機能が OFF なら変更案は扱わず、ふだんの保存にする（案は確定も削除もしない）。
	var proposal proposalConfirmation
	if s.aiEnabled() {
		var msg string
		if proposal, msg, err = s.confirmedProposal(c, a); err != nil {
			return err
		}
		if msg != "" {
			return s.renderFormError(c, http.StatusConflict, editData{Form: withStoredState(form, &read, s.now())}, msg)
		}
	}
	before := article.ViewStatus(a, s.now())
	if msg, err := s.applyForm(c, a, form, action, user); err != nil {
		return err
	} else if msg != "" {
		// applyForm は不備を見つけると a を変えずに返すため、a は保存済みの記事のまま。
		return s.renderFormError(c, http.StatusUnprocessableEntity, editData{Form: withStoredState(form, &read, s.now())}, msg)
	}

	a.LastEditedBy = user.ID
	// 原文が変わる前に作られた（または原文を確かめられない）翻訳の案を反映したときは、要更新のままにする。
	// それ以外の保存で英語版または要更新の印が付いていたときは、同じトランザクションで要更新の印を外す。
	if proposal.KeepOutdated {
		a.IsOutdated = true
	} else if a.Lang == "en" || a.IsOutdated {
		a.IsOutdated = false
	}

	// 編集ロック・チェックアウトは、書き込みと同じトランザクションで確かめ直す（writeGuard）。
	clearedCheckout := false
	commit := func() error {
		return s.articles.SaveIfUnchanged(a, &read, s.writeGuard(id, user.ID, force, &clearedCheckout, s.contentWriteHooks(&read, a, user)))
	}
	var takeDownFlash string
	if a.Status != article.StatusPublished &&
		(before == article.StatusPublished || before == article.StatusScheduled && s.remoteTakeDownRequired()) {
		// 公開先との照合には、フォームを反映する前の記事を使う。公開サーバーに予約した記事も、公開サーバーから先に取り消す（静的サイトの
		// 予約は、まだ反映していないため、この PC の記事を変えるだけでよい）。
		takeDownFlash, err = s.takeDown(ctx, string(language(c)), &read, a.Status, commit)
	} else {
		err = commit()
	}
	if err != nil {
		var co *checkedOutError
		var td *takeDownRemoteError
		switch {
		case errors.As(err, &td):
			return s.renderFormError(c, http.StatusBadGateway, editData{Form: withStoredState(form, &read, s.now())}, td.Message)
		case errors.Is(err, article.ErrChanged):
			latest, getErr := s.articles.GetByID(id)
			if errors.Is(getErr, article.ErrNotFound) {
				return echo.ErrNotFound
			}
			if getErr != nil {
				return getErr
			}
			return s.renderFormError(c, http.StatusConflict, s.conflictData(form, latest), localizedMessage(c, changedKey))
		case errors.Is(err, lock.ErrNotLockHolder):
			return s.renderFormError(c, http.StatusConflict,
				editData{Form: withStoredState(form, &read, s.now()), Lock: s.othersLock(ctx, id, user.ID)}, localizedMessage(c, lockLostKey))
		case errors.As(err, &co):
			return s.renderFormError(c, http.StatusConflict, editData{
				Form:         withStoredState(form, &read, s.now()),
				CheckedOut:   true,
				CheckedOutBy: co.by,
			}, checkedOutErrorMessage(co.by, "保存").text(string(language(c))))
		}
		return s.saveError(c, editData{Form: withStoredState(form, &read, s.now())}, err)
	}
	if clearedCheckout {
		a.CheckedOutBy, a.CheckedOutClient, a.CheckedOutAt = "", "", nil
	}

	s.reindexArticle(c, a.ID)
	s.trackScheduled(c, a.ID)
	if read.Status == article.StatusDeleted {
		// ゴミ箱の記事は保存するとゴミ箱から出る。公開サーバーの写しもゴミ箱から戻してから、下書きの同期・公開に進む。
		s.restoreRemoteFromTrash(ctx, a.ID)
	}
	comment := revisionComment(a, action, "保存", s.now())
	// 版番号はメモ用。元の版が残っているかどうかにかかわらず保存する。
	if num, err := strconv.Atoi(c.FormValue("revision_from")); err == nil && num > 0 {
		verb := "保存"
		if action == actionPublish {
			verb = "公開"
		}
		comment = fmt.Sprintf("第%d版をもとに%s", num, verb)
	}
	s.snapshot(c, a, proposalComment(comment, proposal.Proposal))
	if s.aiEnabled() {
		s.finishProposal(c, a.ID, proposal.ID)
	}
	if action == actionReview {
		s.addSystemComment(c, a.ID, reviewRequestComment(form.ReviewNote))
		// 校閲者がすぐに開けるよう、申請が成功したらロックを解放する。
		_ = s.locker.Release(context.WithoutCancel(ctx), a.ID, user.ID)
		return c.Redirect(http.StatusSeeOther, reviewRedirect(a.Kind, token))
	}
	if takeDownFlash != "" {
		return c.Redirect(http.StatusSeeOther, articleEditRedirect(a.ID, takeDownFlash, token))
	}

	flash := "saved"
	switch article.ViewStatus(a, s.now()) {
	case article.StatusPublished:
		// 下書き・校閲待ちから公開した記事も、公開中のまま直した記事も、記事公開時の自動反映の設定に従ってサイトに反映する。
		flash = "published"
		if key := s.reflectAfterPublish(); key != "" {
			flash = key
		}
		// いまの公開方式が公開サーバーのときだけ送る（静的サイトへの自動反映と両方へ送らない。publish_method.go）。
		if s.canRemotePublish(user) {
			flash = s.remotePublishFlash(c, a)
		}
	case article.StatusScheduled:
		// 「日時を決めて予約」は予約した日時を知らせる。予約を保ったままの保存は「保存しました」のまま。公開サーバーにも、予約した
		// 記事の今の内容を届ける。
		if action == actionPublish {
			flash = "scheduled"
		}
		if s.canRemotePublish(user) {
			flash = s.remotePublishFlash(c, a)
		}
	case article.StatusDraft:
		if _, _, ok := s.remoteSyncConfig(auth.CanSubmitDraft); ok {
			syncCtx, cancel := remoteSyncContext(ctx, remoteQuickSyncTimeout)
			res, err := s.SyncLocalDraftToRemote(syncCtx, id)
			cancel()
			switch {
			case err != nil:
				c.Logger().Warnf("article save: sync draft %s: %v", id, err)
				flash = "article_sync_draft_local"
				if item := s.remoteDirtyArticles()[id]; item.Op == remoteArticleSaveDraft && item.Queued() {
					flash = "article_sync_draft_retry"
				}
			case res.Proposed:
				flash = "article_sync_draft_proposed"
			case res.Sent:
				flash = "article_sync_draft_sent"
			}
			if res.SlugAdopted {
				// The edit URL uses the stable ID. The redirected editor reads the adopted slug and version.
				s.reindexArticle(c, id)
			}
		}
	}
	return c.Redirect(http.StatusSeeOther, articleEditRedirect(a.ID, flash, token))
}

// takeDownRemoteError は、公開サーバーで記事を下書きに戻せなかったため、PC の記事を変えずに止めたこと。Message は利用者に見せる文
// （記事が公開中のままであることと、その理由）。
type takeDownRemoteError struct{ Message string }

func (e *takeDownRemoteError) Error() string { return e.Message }

// takeDown は記事 a の公開・予約を、公開先から先にやめる。どの公開先を変えるかは、記事を公開するときと同じく、いま使う公開方式で決める
// （publish_method.go）。公開サーバーへ公開している（remoteTakeDownRequired）なら、まず公開サーバーで下書きに戻し（target が
// ゴミ箱ならゴミ箱へ移し）、できなければ commit を呼ばずに takeDownRemoteError（文は lang の言葉）を返す。できたら commit で PC の
// 記事を変える（下書き・ゴミ箱）。
// 静的サイトなら commit のあとに公開したときと同じ規則でサイトへ反映し、その知らせのキーを返す。待機中の公開先には触れない。
func (s *Server) takeDown(ctx context.Context, lang string, a *article.Article, target article.Status, commit func() error) (flash string, err error) {
	if s.remoteTakeDownRequired() {
		scheduled := article.IsScheduled(a, s.now())
		defer s.lockRemoteArticle(a.ID)()
		cfg, err := s.requireRemote(lang, auth.CanPublish, "remote_action_unpublish")
		destination, track := s.remoteDestination(cfg)
		item := remoteDirtyArticle{ID: a.ID, Title: a.Title, Op: remoteArticleUnpublish, TargetStatus: target, LocalVersion: a.Version,
			Base: a.RemoteUpdatedAt, Fingerprint: a.RemoteFingerprint}
		if err == nil {
			current, readErr := s.articles.GetByID(a.ID)
			if readErr != nil {
				return "", readErr
			}
			if current.Version != a.Version {
				return "", article.ErrChanged
			}
			a.RemoteUpdatedAt, a.RemoteFingerprint = current.RemoteUpdatedAt, current.RemoteFingerprint
			if target == article.StatusDeleted {
				// ゴミ箱へ移すときは、公開サーバーでもゴミ箱へ移す（下書きとして残さない）。
				item.Base, item.Fingerprint = current.RemoteUpdatedAt, current.RemoteFingerprint
				err = s.sendRemoteDelete(ctx, cfg, item, false)
			} else {
				err = s.sendRemoteUnpublish(ctx, cfg, a)
			}
		}
		if err != nil {
			if track {
				s.recordRemoteArticleResult(destination, item, err)
			}
			s.echo.Logger.Warnf("remote unpublish article %s: %v", a.ID, err)
			key := "article_err_take_down_remote"
			if scheduled {
				key = "article_err_unschedule_remote"
			}
			return "", &takeDownRemoteError{Message: i18n.Translate(lang, key, takeDownReason(lang, err))}
		}
		err = commit()
		if track {
			s.recordRemoteArticleResult(destination, item, err)
		}
		if err != nil {
			return "", err
		}
		if scheduled && target == article.StatusDraft {
			return flashRemoteUnscheduled, nil
		}
		return "remote_unpublished", nil
	}
	if err := commit(); err != nil {
		return "", err
	}
	switch s.reflectAfterPublish() {
	case flashPublishedReflecting:
		return "unpublished_reflecting", nil
	case flashPublishedManual:
		return "unpublished_manual", nil
	}
	return "unpublished", nil
}

// takeDownReason は公開サーバーで取り下げられなかった理由 err を、利用者が次にすること（接続・招待・URL の確かめ方）の分かる
// lang の文にする。公開サーバーの応答は結果コードの訳（remoteErrorText）、送る前に断った理由（未設定・招待の期限切れ・読めない
// 招待。requireRemote）はその文のままにする。
func takeDownReason(lang string, err error) string {
	var re *remoteError
	if errors.As(err, &re) {
		return remoteErrorText(lang, re.Status, syncResultCode(re.Status, re.Code))
	}
	var he *echo.HTTPError
	if errors.As(err, &he) {
		if msg, ok := he.Message.(string); ok && msg != "" {
			return msg
		}
	}
	return i18n.Translate(lang, "remote_error_unreachable")
}

// contentWriteHooks は保存前の版と翻訳の要更新の印を、記事と同じトランザクションで書く。
func (s *Server) contentWriteHooks(read, next *article.Article, user *auth.User) article.TxHook {
	return func(ctx context.Context, conn *sqlx.Conn, now time.Time) error {
		if _, _, err := revision.SnapshotIn(ctx, conn, now, read, user.ID, "保存前の自動保存"); err != nil {
			return err
		}
		if article.SourceChanged(read, next) {
			return article.MarkTranslationsOutdatedIn(ctx, conn, next.TranslationGroupID, next.ID)
		}
		return nil
	}
}

func reviewRedirect(kind article.Kind, token string) string {
	redirect := "/admin/articles?status=review" + kindQuery(kind) + "&flash=submitted"
	if token != "" {
		redirect += "&saved_draft_token=" + url.QueryEscape(token)
	}
	return redirect
}

// scheduledNotice は予約したあとの通知（「2026/11/03 09:00 に公開するよう予約しました」）。日時は予約の入力欄と同じ
// サイトのタイムゾーン（Server.timeLocation）で出す。公開サーバーにも予約が届いた（flash が flashRemoteScheduled）なら、この PC を閉じていても
// 公開されることを伝える。予約の知らせでなければ空を返す。予約した後に開く編集画面と、承認の fetch の応答で使う。
func (s *Server) scheduledNotice(c echo.Context, flash string, at time.Time) string {
	key, ok := map[string]string{"scheduled": "scheduled_at", flashRemoteScheduled: "remote_scheduled_done"}[flash]
	if !ok {
		return ""
	}
	return i18n.Translate(string(language(c)), key, at.In(s.timeLocation()).Format(displayTimeLayout))
}

func articleEditRedirect(id, flash, token string) string {
	query := url.Values{"flash": {flash}}
	if token != "" {
		query.Set("saved_draft_token", token)
	}
	return "/admin/articles/" + id + "/edit?" + query.Encode()
}

// trackScheduled は記事 ids の今の状態を、予約だった記事の集合（scheduler.Track）に写す。予約にした記事を覚え、
// 下書き・校閲待ちに戻した・ゴミ箱に移した・「今すぐ公開」にした記事は忘れる。公開日時を迎えたあとに保存し直した
// 予約は覚えたままにする（反映に成功するまで PendingScheduledReflects が数える）。記事の保存は終わっているため、
// 失敗してもログに残すだけにする（予約中の記事は公開日時で数え、集合は scheduler が確かめるたびに合わせ直す）。
func (s *Server) trackScheduled(c echo.Context, ids ...string) {
	ctx := context.WithoutCancel(c.Request().Context())
	if err := scheduler.Track(ctx, s.db, s.now(), ids...); err != nil {
		c.Logger().Warnf("scheduler: track scheduled articles %v: %v", ids, err)
	}
}

// revisionComment は保存した記事 a のリビジョンに付けるメモを決める。「公開する」で予約にした記事は「予約公開」、
// それ以外は snapshotComment で action から決める。
func revisionComment(a *article.Article, action, fallback string, now time.Time) string {
	if action == actionPublish && article.IsScheduled(a, now) {
		return "予約公開"
	}
	return snapshotComment(action, fallback)
}

// snapshotComment はリビジョンに付けるメモを action から決める。
func snapshotComment(action, fallback string) string {
	switch action {
	case actionPublish:
		return "公開"
	case actionReview:
		return "校閲申請"
	case actionDraft:
		return "下書き保存"
	}
	return fallback
}

// snapshot は保存した記事のリビジョンを記録する。保存自体は成功しているため、失敗してもログに残すだけにする。
func (s *Server) snapshot(c echo.Context, a *article.Article, comment string) {
	if _, _, err := s.revisions.SaveSnapshot(c.Request().Context(), a, currentUser(c).ID, comment); err != nil {
		c.Logger().Warnf("revision: snapshot article %s: %v", a.ID, err)
	}
}

// handleArticleDelete は記事を論理削除（ゴミ箱へ移動）する。他のユーザーが編集中なら 409 で拒否する。公開サーバーと同期して
// いれば、公開サーバーでもゴミ箱へ移す（takeDown・trashRemoteDraft）。
func (s *Server) handleArticleDelete(c echo.Context) error {
	id := c.Param("id")
	user := currentUser(c)
	ctx := c.Request().Context()
	force := canTakeoverCheckout(c, user)

	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	if requiresPublisher(a.Status) && !canPublish(user) {
		return echo.NewHTTPError(http.StatusForbidden, newLocalizedError("article_err_trash_published_only"))
	}
	if err := requireArticleAccess(user, a, false); err != nil {
		return err
	}
	if checkedOut, by, _ := s.checkoutView(a); checkedOut && !force {
		return echo.NewHTTPError(http.StatusConflict, checkedOutErrorMessage(by, "削除"))
	}

	// 削除前に確実にロックを獲得（他者が編集中なら 409 で拒否）
	info, err := s.locker.Acquire(ctx, id, user.ID)
	if errors.Is(err, lock.ErrArticleNotFound) {
		return echo.ErrNotFound
	}
	if errors.Is(err, lock.ErrAlreadyLocked) {
		return echo.NewHTTPError(http.StatusConflict, i18n.Translate(string(language(c)), "article_err_editing_delete_failed", info.UserName))
	}
	if err != nil {
		return err
	}
	defer func() {
		_ = s.locker.Release(context.WithoutCancel(ctx), id, user.ID)
	}()

	// 公開中・予約中の記事をゴミ箱へ移すことは公開の取り下げにあたるため、編集者・管理者に限る。
	a, err = s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	if requiresPublisher(a.Status) && !canPublish(user) {
		return echo.NewHTTPError(http.StatusForbidden, newLocalizedError("article_err_trash_published_only"))
	}
	if err := requireArticleAccess(user, a, false); err != nil {
		return err
	}
	if checkedOut, by, _ := s.checkoutView(a); checkedOut && !force {
		return echo.NewHTTPError(http.StatusConflict, checkedOutErrorMessage(by, "削除"))
	}

	// 編集ロック・チェックアウト・読んだときの版（状態）は、ゴミ箱へ移すのと同じトランザクションで確かめ直す。force なら
	// ほかの PC の編集中の印も同じトランザクションで外す（writeGuard）。断ったときは記事を変えない。
	commit := func() error {
		return s.softDeleteIfUnchanged(ctx, a, s.writeGuard(id, user.ID, force, nil, nil))
	}
	// 公開サーバーと同期しているなら、公開サーバーでもゴミ箱へ移す（公開中・予約中は公開先から先に。下書き・校閲待ちは、
	// つながらなければあとで送り直す）。
	var flash string
	switch article.ViewStatus(a, s.now()) {
	case article.StatusPublished, article.StatusScheduled:
		flash, err = s.takeDown(ctx, string(language(c)), a, article.StatusDeleted, commit)
	default:
		flash, err = s.trashRemoteDraft(ctx, a, force, !canPublish(user), commit)
	}
	if err != nil {
		var co *checkedOutError
		var td *takeDownRemoteError
		var refused *trashRemoteRefusedError
		switch {
		case errors.As(err, &td):
			return echo.NewHTTPError(http.StatusBadGateway, td.Message)
		case errors.As(err, &refused):
			return echo.NewHTTPError(http.StatusConflict, refused.message(string(language(c))))
		case errors.Is(err, article.ErrChanged):
			return echo.NewHTTPError(http.StatusConflict, newLocalizedError("article_err_delete_changed"))
		case errors.Is(err, lock.ErrNotLockHolder):
			return echo.NewHTTPError(http.StatusConflict, newLocalizedError("article_err_delete_lock_lost"))
		case errors.As(err, &co):
			return echo.NewHTTPError(http.StatusConflict, checkedOutErrorMessage(co.by, "削除"))
		}
		return err
	}
	s.reindexArticle(c, id)
	s.trackScheduled(c, id)
	return c.Redirect(http.StatusSeeOther, articleDeleteReturnURL(c, a.Kind)+"&flash="+flash+"&deleted="+url.QueryEscape(a.ID))
}

// articleDeleteReturnURL は「ゴミ箱へ」のあとに戻る記事一覧の URL（末尾にクエリを足せる形）を返す。
// 一覧の削除フォームは表示中のタブ（return_status）・言語（return_lang）・検索語（return_q）を送るので、その一覧へ戻す。
// 送らない画面（編集画面など）からは、移した先が分かるようゴミ箱の一覧を開く。
func articleDeleteReturnURL(c echo.Context, kind article.Kind) string {
	st := article.Status(c.FormValue("return_status"))
	if !slices.Contains(listTabs, st) {
		st = article.StatusDeleted
	}
	// 一覧のほかのリンクと同じく status・kind の順に並べる（url.Values.Encode はキーの順に並べ替えるため使わない）。
	u := "/admin/articles?status=" + string(st) + kindQuery(kind)
	if lang := c.FormValue("return_lang"); lang == "ja" || lang == "en" {
		u += "&lang=" + lang
	}
	if q := strings.TrimSpace(c.FormValue("return_q")); q != "" {
		u += "&q=" + url.QueryEscape(q)
	}
	return u + sortQuery(validSort(c.FormValue("return_sort")))
}

// trashListURL はゴミ箱のタブの URL。notice はゴミ箱の操作の結果（trashNotices のキー）。
func trashListURL(kind article.Kind, notice string) string {
	return "/admin/articles?status=deleted" + kindQuery(kind) + "&trash=" + notice
}

// handleArticleRestore はゴミ箱の記事を下書きに戻す。下書きのため読者には見えず、公開し直すには編集画面から公開する。
// 公開サーバーと同期していれば、公開サーバーでもゴミ箱から戻す（syncRestoredArticle）。
func (s *Server) handleArticleRestore(c echo.Context) error {
	id := c.Param("id")
	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := requireArticleAccess(currentUser(c), a, false); err != nil {
		return err
	}
	switch err := s.articles.RestoreFromTrash(id); {
	case errors.Is(err, article.ErrNotFound):
		return echo.ErrNotFound
	case errors.Is(err, article.ErrNotInTrash):
		return echo.NewHTTPError(http.StatusConflict, i18n.Translate(string(language(c)), "trash_not_in_trash"))
	case errors.Is(err, article.ErrRestoreConflict):
		return echo.NewHTTPError(http.StatusConflict, i18n.Translate(string(language(c)), "trash_restore_conflict"))
	case err != nil:
		return err
	}
	s.reindexArticle(c, id)
	s.syncRestoredArticle(c.Request().Context(), a)
	return c.Redirect(http.StatusSeeOther, trashListURL(a.Kind, "restored"))
}

// syncRestoredArticle は、ゴミ箱から下書きに戻した記事を公開サーバーでもゴミ箱から戻し（restoreRemoteFromTrash）、この PC の
// 下書きが公開サーバーの写しと違えば（写しが無ければ）下書きとして同期する。公開サーバーで戻せなければ、送れなかった記録に任せる
// （内容も、写しを戻してから送り直す）。
func (s *Server) syncRestoredArticle(ctx context.Context, trashed *article.Article) {
	if _, _, ok := s.remoteSyncConfig(auth.CanSubmitDraft); !ok || !s.hasRemoteCopy(trashed) {
		return
	}
	id := trashed.ID
	s.restoreRemoteFromTrash(ctx, id)
	if _, pending := s.remoteDirtyArticles()[id]; pending {
		return
	}
	a, err := s.localArticle(id)
	if err != nil || a == nil || a.Status != article.StatusDraft {
		return
	}
	if s.checkSynced(ctx, a) == nil {
		return
	}
	syncCtx, cancel := remoteSyncContext(ctx, remoteQuickSyncTimeout)
	defer cancel()
	if _, err := s.SyncLocalDraftToRemote(syncCtx, id); err != nil {
		s.echo.Logger.Warnf("restore: sync draft %s: %v", id, err)
	}
}

// handleArticlePurge はゴミ箱の記事を完全に削除する（版の履歴・コメント・添付資料も消え、元に戻せない）。
// 他のユーザーが編集画面で開いている記事は消さない。
func (s *Server) handleArticlePurge(c echo.Context) error {
	id := c.Param("id")
	user := currentUser(c)
	info, err := s.locker.Check(c.Request().Context(), id, user.ID)
	if errors.Is(err, lock.ErrArticleNotFound) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	if info.IsLocked && !info.IsOwnLock {
		return echo.NewHTTPError(http.StatusConflict, i18n.Translate(string(language(c)), "article_err_editing_delete_failed", info.UserName))
	}
	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	res, err := s.purgeLocalTrash(c.Request().Context(), []string{id}, func() (article.PurgeResult, error) {
		return s.articles.HardDelete(id)
	})
	switch {
	case errors.Is(err, article.ErrNotFound):
		return echo.ErrNotFound
	case errors.Is(err, article.ErrNotInTrash):
		return echo.NewHTTPError(http.StatusConflict, i18n.Translate(string(language(c)), "trash_not_in_trash"))
	case err != nil:
		return err
	}
	s.afterPurge(c.Logger(), res)
	s.discardRemoteCopies(c.Request().Context(), res.IDs)
	return c.Redirect(http.StatusSeeOther, trashListURL(a.Kind, "purged"))
}

// handleTrashEmpty はゴミ箱の記事とページ（ゴミ箱のタブに並ぶもの。公開サーバー接続中は「自分の記事」のゴミ箱）を完全に削除する。
// 確認で見せた件数（TrashTotal）と同じ記事だけを消し、ゴミ箱のタブに並ばない記事は消さない。
func (s *Server) handleTrashEmpty(c echo.Context) error {
	ctx := c.Request().Context()
	ids, err := s.trashArticleIDs(ctx, s.ownArticleSource(ctx, currentUser(c)))
	if err != nil {
		return err
	}
	res, err := s.purgeLocalTrash(ctx, ids, func() (article.PurgeResult, error) {
		return s.articles.EmptyTrashOf(ids)
	})
	if err != nil {
		return err
	}
	s.afterPurge(c.Logger(), res)
	s.discardRemoteCopies(ctx, res.IDs)
	return c.Redirect(http.StatusSeeOther, trashListURL(article.Kind(c.FormValue("kind")), "emptied"))
}

// afterPurge は完全に削除した記事の、DB の外の後片付けをする。添付資料のファイルを消し、検索インデックスから外す。
// 管理画面からの完全削除と、スケジューラによる30日後の自動削除で共通。
func (s *Server) afterPurge(logger echo.Logger, res article.PurgeResult) {
	for _, name := range res.AttachmentFiles {
		p, ok := s.attachmentPath(name)
		if !ok {
			continue
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			logger.Warnf("attachment: remove %s: %v", p, err)
		}
	}
	for _, id := range res.IDs {
		s.reindex(logger, id)
	}
}

// handlePreview は本文 Markdown をサニタイズ済み HTML と目次に変換したパーシャルを返す。
func (s *Server) handlePreview(c echo.Context) error {
	p, err := s.renderPreview(c.FormValue("content_markdown"))
	if err != nil {
		return err
	}
	p.Lang = string(language(c))
	return c.Render(http.StatusOK, "preview", p)
}

func renderPreview(src string) (previewData, error) {
	res, err := markdown.Render(src)
	if err != nil {
		return previewData{}, err
	}
	// markdown.Render の HTML は Bluemonday でサニタイズ済みのため、エスケープせずに埋め込める。
	return previewData{HTML: template.HTML(res.HTML), Headings: res.Headings}, nil
}

func (s *Server) renderPreview(src string) (previewData, error) {
	res, err := markdown.RenderWithGalleryQuery(src, s.galleryQueryResolver())
	if err != nil {
		return previewData{}, err
	}
	return previewData{HTML: template.HTML(res.HTML), Headings: res.Headings}, nil
}

// renderEdit は data に不足している共通の値（カテゴリ・プレビュー等）を埋めて編集画面を返す。
func (s *Server) renderEdit(c echo.Context, code int, data editData) error {
	return s.renderEditPage(c, code, data, "")
}

// renderFormError は errMsg をエラー通知として表示した編集画面を返す。
func (s *Server) renderFormError(c echo.Context, code int, data editData, errMsg string) error {
	return s.renderEditPage(c, code, data, errMsg)
}

func (s *Server) renderEditPage(c echo.Context, code int, data editData, errMsg string) error {
	cats, err := s.listCategories()
	if err != nil {
		return err
	}
	data.Categories = cats
	if data.Preview, err = s.renderPreview(data.Form.ContentMarkdown); err != nil {
		return err
	}
	data.HeartbeatSeconds = int(HeartbeatInterval / time.Second)
	data.Translator = i18n.Translator{Lang: string(language(c))}
	data.Preview.Translator = data.Translator
	user := currentUser(c)
	data.CanForceUnlock = data.Lock != nil && user.HasRole(auth.RoleEditor, auth.RoleAdmin)
	data.MultilingualEnabled = s.isMultilingualEnabled()
	data.UploadPolicy = s.mediaUploadPolicy()
	data.setAccess(user, s.remoteSyncViewFor(user))
	loc := s.timeLocation()
	data.MinScheduleAt = minScheduleAt(s.now(), loc)
	data.TimeZone = s.now().In(loc).Format("MST")
	if at := data.Form.PublishedAt; at != nil && !at.IsZero() {
		data.PublishedAtText = at.In(loc).Format(displayTimeLayout)
	}
	if data.Form.IsPage() {
		if data.ParentPages, err = s.parentPageOptions(c.Request().Context(), data.Form); err != nil {
			return err
		}
	}
	if !data.IsNew {
		if data.Form.Status == article.StatusPublished && data.Form.ID != "" {
			views, av, err := s.articleViews(c.Request().Context(), analyticsDays)
			if err != nil {
				return err
			}
			if av.Measurable() {
				data.Views = &articleViewsLine{Count: views[data.Form.ID], Days: av.Days, SourceLabel: av.SourceLabel, Notice: av.Notice}
			}
		}
		if data.Attachments, err = s.attachmentList(c, data.Form.ID); err != nil {
			return err
		}
		data.Attachments.CanEdit = !data.ReadOnly() && !data.Locked && (data.CanPublish || !requiresPublisher(data.Form.Status))
		if data.Comments, err = s.commentList(c, data.Form.ID); err != nil {
			return err
		}
		if s.aiEnabled() {
			if err := s.loadProposalState(c, &data); err != nil {
				return err
			}
		}
	}
	// 外部サイトでの URL 規則は分からないため、識別名だけを見本にする。
	if !s.externalArticleSite() {
		origin := s.publicSiteOrigin()
		data.URLPrefixPost = origin + strings.TrimSuffix(articlePublicPath(article.KindPost, "-", data.Form.Lang), "-")
		data.URLPrefixPage = origin + strings.TrimSuffix(articlePublicPath(article.KindPage, "-", data.Form.Lang), "-")
	}
	provider := s.aiProvider()
	data.AIProvider = provider.Name()
	data.AIConfigured = ai.IsConfigured(provider)
	data.AITranslateConfigured = s.aiTranslateConfigured()
	if !data.AIConfigured {
		data.AIGuide = s.aiSetupGuide()
	}
	data.AIConfiguredProviders = s.aiConfiguredProviders()
	saved, hasSaved := s.loadAIConfig()
	data.AIProviderKind = mainAIKind(saved, hasSaved)

	title := pageTitle(c, "article_edit_title")
	switch {
	case data.IsNew && data.Form.IsPage():
		title = i18n.Translate(string(language(c)), "page_new_title")
	case data.IsNew:
		title = pageTitle(c, "new_article")
	case data.Form.IsPage():
		title = i18n.Translate(string(language(c)), "page_edit_title")
	}
	if errMsg != "" {
		return s.renderError(c, code, "article_edit", title, errMsg, data)
	}
	// 予約した直後は、予約中の記事の公開予定日時を通知に入れる。開くまでに予約でなくなっていれば日時を付けない既定の通知を出す。
	if data.Form.Status == article.StatusScheduled && data.Form.PublishedAt != nil {
		if notice := s.scheduledNotice(c, c.QueryParam("flash"), *data.Form.PublishedAt); notice != "" {
			return s.renderPage(c, code, "article_edit", title, data, notice, false)
		}
	}
	return s.render(c, code, "article_edit", title, data)
}

// saveError は Save の失敗を、入力の不備なら 422 の編集画面、それ以外は内部エラーとして返す。
func (s *Server) saveError(c echo.Context, data editData, err error) error {
	if errors.Is(err, article.ErrReservedSlug) {
		return s.renderFormError(c, http.StatusUnprocessableEntity, data, reservedSlugMessage(c, data.Form))
	}
	if errors.Is(err, article.ErrInvalidParent) {
		return s.renderFormError(c, http.StatusUnprocessableEntity, data, localizedMessage(c, "article_err_invalid_parent"))
	}
	if errors.Is(err, article.ErrHasChildPages) {
		return s.renderFormError(c, http.StatusUnprocessableEntity, data, localizedMessage(c, "article_err_has_child_pages"))
	}
	if errors.Is(err, article.ErrInvalid) {
		return s.renderFormError(c, http.StatusUnprocessableEntity, data, localizedMessage(c, "article_err_form_check_input"))
	}
	return err
}

// applyForm はフォームの値と action（押されたボタン）による状態の変更を a に反映する。
// 入力に不備があれば、a を変えずに利用者向けのメッセージを返す。action=publish に予約日時（form.PublishAt）があれば、
// 承認して公開と同じ規則（parsePublishAt・refusesSchedule）で検査し、その日時を公開日時とする予約投稿にする。権限の無い操作（執筆者による公開・公開中の記事の変更）は
// 403 の HTTP エラーを返す。種類（記事 / ページ）の変更も他の変更と同じ権限の検査に従う
// （公開中・予約中の記事の種類を変えられるのは公開の権限を持つ人だけ）。
func (s *Server) applyForm(c echo.Context, a *article.Article, form articleForm, action string, user *auth.User) (string, error) {
	next, err := nextStatus(a.Status, action, user)
	if err != nil {
		return "", err
	}
	if action == actionReview && utf8.RuneCountInString(form.ReviewNote) > maxCommentRunes {
		return fmt.Sprintf("申請メモは%d文字以内で入力してください", maxCommentRunes), nil
	}
	now := s.now().UTC()
	var scheduledAt *time.Time
	if action == actionPublish {
		var msg string
		if scheduledAt, msg = parsePublishAt(form.PublishAt, now, s.timeLocation()); msg != "" {
			return msg, nil
		}
		if refusesSchedule(a, scheduledAt, now) {
			return localizedMessage(c, "article_err_schedule_once_published"), nil
		}
	}
	if msg, err := s.applyFormFields(c, a, form); msg != "" || err != nil {
		return msg, err
	}
	a.Status = next
	switch {
	case scheduledAt != nil:
		// 「日時を決めて予約」: 状態は公開のまま、公開日時を予約した日時にする（予約投稿）。
		a.PublishedAt = scheduledAt
	case action == actionPublish && a.PublishedAt != nil && a.PublishedAt.After(now):
		// 「今すぐ公開」: 予約中の記事を公開するときは、公開予定日時ではなく今を公開日時にする。予約を取り消した記事
		// （下書き・校閲待ちに戻した記事）の未来の公開日時は article.Service.Save が消す。
		a.PublishedAt = &now
	}
	return "", nil
}

// applyFormFields はフォームの欄（タイトル・種類・スラッグ・学術メタデータ・アイキャッチ・階層・カテゴリ・本文・言語・
// 翻訳）を検査して a に書き写す。状態・公開日時には触れない。保存（applyForm）と「公開デザインで確認」
// （handleDesignPreviewCreate）が同じ規則で使い、DB は読むだけ。入力に不備があれば a を変えずに利用者向けの
// メッセージを返す。
func (s *Server) applyFormFields(c echo.Context, a *article.Article, form articleForm) (string, error) {
	if strings.TrimSpace(form.Title) == "" {
		return localizedMessage(c, "article_err_title_required"), nil
	}
	kind := a.Kind
	if form.Kind != "" {
		if !form.Kind.Valid() {
			return i18n.Translate(string(language(c)), "kind_invalid"), nil
		}
		kind = form.Kind
	}
	if kind == "" {
		kind = article.KindPost
	}
	if kind == article.KindPage && s.articles.IsReservedPageSlug(pageSlugOf(form)) {
		return reservedSlugMessage(c, form), nil
	}
	if msg := validateAcademicMeta(c, &form); msg != "" {
		return msg, nil
	}
	// 変更していない既存の値（取り込んだ記事など）は検査しない。
	if form.HasFeaturedImage && form.FeaturedImage != a.FeaturedImage && !validFeaturedImageURL(form.FeaturedImage) {
		return localizedMessage(c, "article_err_featured_image_invalid"), nil
	}
	sortOrder := a.SortOrder
	if kind == article.KindPage && form.HasHierarchy {
		if v := strings.TrimSpace(form.SortOrder); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < -maxSortOrder || n > maxSortOrder {
				return i18n.Translate(string(language(c)), "article_err_sort_order", maxSortOrder, maxSortOrder), nil
			}
			sortOrder = n
		} else {
			sortOrder = 0
		}
		if form.ParentID != "" && form.ParentID == a.ID {
			return localizedMessage(c, "article_err_self_parent"), nil
		}
	}
	ok, err := s.categoryExists(form.CategoryID)
	if err != nil {
		return "", err
	}
	if !ok && kind == article.KindPage {
		// ページはカテゴリを表示しないため、欄の無い送信では既定のカテゴリ（未分類）に入れる。
		if form.CategoryID, err = s.defaultCategoryID(); err != nil {
			return "", err
		}
		ok = form.CategoryID != 0
	}
	if !ok {
		return localizedMessage(c, "article_err_category_required"), nil
	}
	a.Kind = kind
	// 親を持てるのは固定ページだけ。記事に変えるときは親から外す（子ページを持つページは article.Service.Save が断る）。
	switch {
	case kind != article.KindPage:
		a.ParentID = ""
	case form.HasHierarchy:
		a.ParentID = form.ParentID
		a.SortOrder = sortOrder
	}
	a.Title = form.Title
	a.Slug = form.Slug
	a.CategoryID = form.CategoryID
	a.Excerpt = form.Excerpt
	a.ContentMarkdown = form.ContentMarkdown
	a.DOI = form.DOI
	a.JournalName = form.JournalName
	a.ConferenceName = form.ConferenceName
	a.CoAuthors = form.CoAuthors
	if form.HasFeaturedImage {
		a.FeaturedImage = form.FeaturedImage
	}
	if form.Lang != "" {
		a.Lang = form.Lang
	} else if a.Lang == "" {
		a.Lang = "ja"
	}
	if form.TranslationGroupID != "" {
		a.TranslationGroupID = form.TranslationGroupID
	}
	if form.SourceArticleID != "" {
		a.SourceArticleID = sql.NullString{String: form.SourceArticleID, Valid: true}
	}
	return "", nil
}

// pageSlugOf はフォームの値から保存されるスラッグ（空ならタイトルから作る）を返す。article.Service.Save と同じ規則。
func pageSlugOf(form articleForm) string {
	if strings.TrimSpace(form.Slug) != "" {
		return article.NormalizeSlug(form.Slug)
	}
	return article.NormalizeSlug(form.Title)
}

// reservedPage は a が使えないスラッグ（article.Service.IsReservedPageSlug）のページかを返す。
// 予約語の設定を変える前に保存したページを、公開する前に再検査するために使う。
func (s *Server) reservedPage(a *article.Article) bool {
	return a.Kind == article.KindPage && s.articles.IsReservedPageSlug(a.Slug)
}

// reservedSlugMessage はページに使えないスラッグを保存しようとしたときの、利用者向けのエラー文。
func reservedSlugMessage(c echo.Context, form articleForm) string {
	return i18n.Translate(string(language(c)), "reserved_page_slug", pageSlugOf(form))
}

// nextStatus は現在の状態 cur の記事を action で保存したときの状態を返す。
//
// 権限マトリクス: 公開（publish）と、公開中・予約中の記事の変更は編集者・管理者だけが行える。
// 執筆者は下書きの保存と校閲申請ができ、校閲待ちの記事は「保存」で校閲待ちのまま直すか、
// 「下書き保存」で申請を取り下げられる。ゴミ箱の記事を保存すると下書きに戻る。
func nextStatus(cur article.Status, action string, user *auth.User) (article.Status, error) {
	if action == actionReview {
		switch cur {
		case "", article.StatusDraft, article.StatusDeleted:
			return article.StatusReview, nil
		default:
			return "", echo.NewHTTPError(http.StatusConflict, "下書き・ゴミ箱の記事から校閲を申請できます。")
		}
	}
	if action == actionPublish || requiresPublisher(cur) {
		if !canPublish(user) {
			if action == actionPublish {
				return "", echo.NewHTTPError(http.StatusForbidden, newLocalizedError("article_err_publish_only"))
			}
			return "", echo.NewHTTPError(http.StatusForbidden, newLocalizedError("article_err_edit_published_only"))
		}
	}
	switch action {
	case actionPublish:
		return article.StatusPublished, nil
	case actionSave:
		if cur == "" || cur == article.StatusDeleted {
			return article.StatusDraft, nil
		}
		return cur, nil
	}
	return article.StatusDraft, nil
}

// canPublish は user が公開・承認・差し戻しをできる（編集者である）かを返す。
// 管理者は編集者の役割も持つため公開できる（auth.User.HasRole）。ライターは公開できない。
func canPublish(user *auth.User) bool {
	return user.HasRole(auth.RoleEditor)
}

// requiresPublisher は st の記事の変更に編集者・管理者の権限が要るか（読者に見える・見える予定か）を返す。
// st は保存した状態（予約中の記事は published）でも、画面に出す状態（article.ViewStatus の scheduled）でもよい。
func requiresPublisher(st article.Status) bool {
	return st == article.StatusPublished || st == article.StatusScheduled
}

// validateAcademicMeta は学術メタデータを検証・正規化する。DOI は https://doi.org/ などの前置きを除いて保存する。
func validateAcademicMeta(c echo.Context, f *articleForm) string {
	for _, v := range []string{f.DOI, f.JournalName, f.ConferenceName, f.CoAuthors} {
		if len([]rune(v)) > maxMetaRunes {
			return i18n.Translate(string(language(c)), "article_err_academic_meta_long", maxMetaRunes)
		}
	}
	for _, prefix := range []string{"https://doi.org/", "http://doi.org/", "https://dx.doi.org/", "http://dx.doi.org/", "doi:"} {
		if len(f.DOI) >= len(prefix) && strings.EqualFold(f.DOI[:len(prefix)], prefix) {
			f.DOI = strings.TrimSpace(f.DOI[len(prefix):])
			break
		}
	}
	if f.DOI != "" && !doiPattern.MatchString(f.DOI) {
		return i18n.Translate(string(language(c)), "article_err_doi_format")
	}
	return ""
}

func readArticleForm(c echo.Context) articleForm {
	catID, _ := strconv.ParseInt(c.FormValue("category_id"), 10, 64)
	params, _ := c.FormParams()
	_, hasFeatured := params["featured_image_url"]
	_, hasHierarchy := params["parent_id"]
	return articleForm{
		ParentID:           strings.TrimSpace(c.FormValue("parent_id")),
		SortOrder:          strings.TrimSpace(c.FormValue("sort_order")),
		HasHierarchy:       hasHierarchy,
		FeaturedImage:      strings.TrimSpace(c.FormValue("featured_image_url")),
		HasFeaturedImage:   hasFeatured,
		Title:              strings.TrimSpace(c.FormValue("title")),
		Slug:               strings.TrimSpace(c.FormValue("slug")),
		Kind:               article.Kind(strings.TrimSpace(c.FormValue("kind"))),
		CategoryID:         catID,
		Excerpt:            strings.TrimSpace(c.FormValue("excerpt")),
		ContentMarkdown:    normalizeNewlines(c.FormValue("content_markdown")),
		ReviewNote:         strings.TrimSpace(normalizeNewlines(c.FormValue("note"))),
		Status:             article.StatusDraft,
		DOI:                strings.TrimSpace(c.FormValue("doi")),
		JournalName:        strings.TrimSpace(c.FormValue("journal_name")),
		ConferenceName:     strings.TrimSpace(c.FormValue("conference_name")),
		CoAuthors:          strings.TrimSpace(normalizeNewlines(c.FormValue("co_authors"))),
		PublishAt:          strings.TrimSpace(c.FormValue("publish_at")),
		Lang:               strings.TrimSpace(c.FormValue("lang")),
		TranslationGroupID: strings.TrimSpace(c.FormValue("translation_group_id")),
		SourceArticleID:    strings.TrimSpace(c.FormValue("source_article_id")),
	}
}

// withStoredState は入力 form に、保存済みの記事 a の状態（状態・公開日時・最終更新）を写す。入力の不備で編集画面を
// 出し直すとき、ボタンと予約の欄を保存済みの記事に合わせる（一度公開した記事に予約の欄を出さない）。
func withStoredState(form articleForm, a *article.Article, now time.Time) articleForm {
	stored := formFromArticle(a, now)
	form.Status, form.UpdatedAt, form.Version, form.PublishedAt, form.WasPublished = stored.Status, stored.UpdatedAt, stored.Version, stored.PublishedAt, stored.WasPublished
	form.Lang, form.TranslationGroupID, form.SourceArticleID, form.IsOutdated = stored.Lang, stored.TranslationGroupID, stored.SourceArticleID, stored.IsOutdated
	// 種類の欄・親ページの欄が無い（閲覧専用・公開中で無効にした）送信では、保存済みの種類・階層で出し直す。
	if form.Kind == "" {
		form.Kind = stored.Kind
	}
	if !form.HasHierarchy {
		form.ParentID, form.SortOrder = stored.ParentID, stored.SortOrder
	}
	return form
}

func formFromArticle(a *article.Article, now time.Time) articleForm {
	return articleForm{
		ID:                 a.ID,
		Title:              a.Title,
		Slug:               a.Slug,
		Kind:               a.Kind,
		CategoryID:         a.CategoryID,
		Excerpt:            a.Excerpt,
		ContentMarkdown:    a.ContentMarkdown,
		Status:             article.ViewStatus(a, now),
		UpdatedAt:          a.UpdatedAt,
		Version:            a.Version,
		PublishedAt:        a.PublishedAt,
		WasPublished:       a.PublishedAt != nil && !a.PublishedAt.After(now),
		DOI:                a.DOI,
		JournalName:        a.JournalName,
		ConferenceName:     a.ConferenceName,
		CoAuthors:          a.CoAuthors,
		FeaturedImage:      a.FeaturedImage,
		Lang:               a.Lang,
		TranslationGroupID: a.TranslationGroupID,
		SourceArticleID:    a.SourceArticleID.String,
		IsOutdated:         a.IsOutdated,
		ParentID:           a.ParentID,
		SortOrder:          strconv.Itoa(a.SortOrder),
	}
}

// validFeaturedImageURL はアイキャッチ画像の URL として、空・サイト内の絶対パス・http(s) の URL だけを受け付ける。
func validFeaturedImageURL(u string) bool {
	if u == "" {
		return true
	}
	if strings.ContainsAny(u, " \t\r\n\"'<>`") {
		return false
	}
	if strings.HasPrefix(u, "/") {
		return !strings.HasPrefix(u, "//") && !strings.HasPrefix(u, "/\\")
	}
	p, err := url.Parse(u)
	return err == nil && (p.Scheme == "http" || p.Scheme == "https") && p.Host != ""
}

// normalizeNewlines はブラウザが textarea から送る CRLF を LF に揃える。
func normalizeNewlines(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

func (s *Server) listCategories() ([]category, error) {
	cats := []category{}
	if err := s.db.Select(&cats, `SELECT id, name FROM categories ORDER BY id`); err != nil {
		return nil, err
	}
	return cats, nil
}

// defaultCategoryID はページに入れる既定のカテゴリ（未分類。無ければ最初のカテゴリ）の ID を返す。カテゴリが無ければ 0。
func (s *Server) defaultCategoryID() (int64, error) {
	id, err := defaultCategoryID(context.Background(), s.db)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

func (s *Server) categoryExists(id int64) (bool, error) {
	var n int
	if err := s.db.Get(&n, `SELECT COUNT(*) FROM categories WHERE id = ?`, id); err != nil {
		return false, err
	}
	return n > 0, nil
}

// countByStatus は種類 kind の記事の、画面に出す状態（article.ViewStatus）ごとの件数を返す。kind が空なら記事・ページを
// 合わせて数える。予約中の記事は公開中ではなく予約投稿（article.StatusScheduled）に数える。
// proposalsOnly なら AI アプリからの確認待ちの変更案がある記事だけを数える。
func (s *Server) countByStatus(kind article.Kind, now time.Time, lang string, query string, proposalsOnly bool, sources ...articleListSource) (map[article.Status]int, error) {
	var rows []struct {
		Status article.Status `db:"status"`
		Count  int            `db:"n"`
	}
	source := getArticleListSource(sources)
	langCond := articleListLangCond(source, lang)
	qCond, qArgs := articleSearchCond(query)
	pCond, pArgs := articleProposalCond(proposalsOnly)
	args := []any{article.StatusPublished, now, article.StatusScheduled, kind, kind}
	args = append(args, qArgs...)
	args = append(args, pArgs...)
	if err := s.db.Select(&rows, source.cte+`SELECT CASE WHEN `+article.ScheduledCondition+` THEN ? ELSE a.status END AS status, COUNT(*) AS n
		FROM `+source.table+` a WHERE (? = '' OR a.kind = ?)`+langCond+qCond+pCond+` GROUP BY 1`,
		slices.Concat(source.args, args)...); err != nil {
		return nil, err
	}
	counts := make(map[article.Status]int, len(rows))
	for _, r := range rows {
		counts[r.Status] = r.Count
	}
	return counts, nil
}

// articleListSource supplies the same rows to the counts, filters and paginated
// results. The connected view joins before pagination so a remote draft occupies
// exactly one place in both the tab counts and the article list.
type articleListSource struct {
	cte, table string
	args       []any
}

// Dates from stored articles are native SQLite dates. A connected list also
// includes dates from the server catalog, which SQLite returns as text.
type articleListDate struct{ sql.NullTime }

func (d *articleListDate) Scan(value any) error {
	if raw, ok := value.(string); ok {
		at, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return err
		}
		value = at
	}
	return d.NullTime.Scan(value)
}

func getArticleListSource(sources []articleListSource) articleListSource {
	if len(sources) > 0 && sources[0].table != "" {
		return sources[0]
	}
	return articleListSource{table: "articles"}
}

// makeArticleListSource は公開サーバー接続中の記事一覧の行の出どころを作る。「自分の記事」は、公開サーバーでの執筆者が自分
// （remoteUser）の記事と、この PC で自分（localUser）が編集中の印を持つ記事 held（ほかの人の記事・ページを引き継いだもの）。
func makeArticleListSource(published, own []articleRemoteSummary, localUser, remoteUser string, held []string, allPublished, publishedFetched bool) articleListSource {
	articles := published
	if !allPublished {
		articles = slices.Concat(published, own)
	}
	// Each remote ID is unique in a snapshot. The article may move between the
	// two queues during refresh. Prefer the current published listing in that case.
	byID := make(map[string]articleRemoteSummary, len(articles))
	for _, p := range slices.Backward(articles) {
		byID[p.ID] = p
	}
	raw, _ := json.Marshal(byID) // article summaries contain only JSON values
	cte := `WITH remote_articles AS MATERIALIZED (
		SELECT key AS id, value ->> '$.Title' AS title, value ->> '$.Slug' AS slug,
			value ->> '$.Status' AS status, value ->> '$.Kind' AS kind,
			value ->> '$.UpdatedAt' AS updated_at, value ->> '$.PublishedAt' AS published_at,
			value ->> '$.AuthorID' AS remote_author_id, value ->> '$.AuthorName' AS remote_author_name,
			value ->> '$.Lang' AS lang, value ->> '$.TranslationGroupID' AS translation_group_id,
			value ->> '$.SourceArticleID' AS source_article_id, value ->> '$.IsOutdated' AS is_outdated
		FROM json_each(?)
	), listed_articles AS (
		SELECT r.id, r.title, r.slug, r.status, r.kind, r.updated_at, r.published_at,
			COALESCE(l.author_id, '') AS author_id, l.locked_by, l.locked_at,
			r.lang, r.translation_group_id, r.source_article_id, r.is_outdated, r.remote_author_name
		FROM remote_articles r LEFT JOIN articles l ON l.id = r.id`
	args := []any{string(raw)}
	// A local article's server author is the catalog's author, else the one recorded
	// when it was received. Articles only sent from this PC have none recorded yet
	// (receiving records it); those belong to their local author. An article checked
	// out here by the user is theirs while the checkout lasts, whoever wrote it.
	switch {
	case allPublished && !publishedFetched:
		// Offline, list the published articles known to be on the server: received
		// ones and ones sent from this PC.
		cte += ` UNION ALL
		SELECT l.id, l.title, l.slug, l.status, l.kind, l.updated_at, l.published_at,
			CASE WHEN l.remote_author_id IN (?, '') THEN l.author_id ELSE '' END, l.locked_by, l.locked_at,
			l.lang, l.translation_group_id, l.source_article_id, l.is_outdated, ''
		FROM articles l WHERE l.status = 'published' AND l.remote_updated_at IS NOT NULL`
		args = append(args, remoteUser)
	case !allPublished:
		if held == nil {
			held = []string{}
		}
		rawHeld, _ := json.Marshal(held) // article IDs
		cte += ` WHERE (r.remote_author_id = ? OR r.id IN (SELECT value FROM json_each(?))) AND l.id IS NULL
		UNION ALL
		SELECT l.id, l.title, l.slug, l.status, l.kind, l.updated_at, l.published_at,
			l.author_id, l.locked_by, l.locked_at, l.lang, l.translation_group_id, l.source_article_id,
			l.is_outdated, r.remote_author_name
		FROM articles l LEFT JOIN remote_articles r ON r.id = l.id
		WHERE l.id IN (SELECT value FROM json_each(?))
			OR (l.author_id = ? OR l.status = 'published')
			AND (COALESCE(NULLIF(r.remote_author_id, ''), l.remote_author_id) = ?
				OR COALESCE(NULLIF(r.remote_author_id, ''), l.remote_author_id) = '' AND l.author_id = ?)`
		args = append(args, remoteUser, string(rawHeld), string(rawHeld), localUser, remoteUser, localUser)
	}
	return articleListSource{cte: cte + `) `, table: "listed_articles", args: args}
}

func articleListLangCond(source articleListSource, lang string) string {
	switch lang {
	case "en":
		return " AND a.lang = 'en'"
	case "ja":
		return " AND (a.lang = 'ja' OR a.lang = '' OR a.lang IS NULL)"
	default:
		folded := strings.Replace(article.FoldedTranslationCondition, "FROM articles ja", "FROM "+source.table+" ja", 1)
		return " AND NOT (" + folded + ")"
	}
}

// articleSearchCond は記事一覧の検索語 query で、タイトルかスラッグに query を含む記事（articles a）に絞る
// 「 AND ...」の条件と引数を返す。query が空なら条件は空。
func articleSearchCond(query string) (string, []any) {
	if query == "" {
		return "", nil
	}
	like := "%" + query + "%"
	return " AND (a.title LIKE ? OR a.slug LIKE ?)", []any{like, like}
}

// articleProposalCond は記事一覧の「変更案あり」で、AI アプリからの確認待ちの変更案がある記事（articles a）に絞る
// 「 AND ...」の条件と引数を返す。絞らなければ条件は空。
func articleProposalCond(proposalsOnly bool) (string, []any) {
	if !proposalsOnly {
		return "", nil
	}
	return " AND " + mcp.ProposalExistsCond, []any{mcp.ProposalKeyPrefix}
}

// countByKind は記事の種類ごとの総件数を返す（ゴミ箱以外の総件数）。
func (s *Server) countByKind(now time.Time, lang string, query string, proposalsOnly bool, source articleListSource) (map[article.Kind]int, error) {
	var rows []struct {
		Kind  article.Kind `db:"kind"`
		Count int          `db:"n"`
	}
	source = getArticleListSource([]articleListSource{source})
	langCond := articleListLangCond(source, lang)
	qCond, qArgs := articleSearchCond(query)
	pCond, pArgs := articleProposalCond(proposalsOnly)
	args := append([]any{article.StatusDeleted}, qArgs...)
	args = append(args, pArgs...)
	if err := s.db.Select(&rows, source.cte+`SELECT a.kind, COUNT(*) AS n FROM `+source.table+` a WHERE a.status != ?`+langCond+qCond+pCond+` GROUP BY a.kind`, slices.Concat(source.args, args)...); err != nil {
		return nil, err
	}
	counts := make(map[article.Kind]int, len(rows))
	for _, r := range rows {
		counts[r.Kind] = r.Count
	}
	return counts, nil
}

// trashArticleIDs は行の出どころ source（空ならこの PC のすべての記事）のゴミ箱の記事とページの ID を返す（言語・検索で絞らない）。
// ゴミ箱のタブの件数（TrashTotal）と「ゴミ箱を空にする」の対象に使う。
func (s *Server) trashArticleIDs(ctx context.Context, source articleListSource) ([]string, error) {
	source = getArticleListSource([]articleListSource{source})
	ids := []string{}
	err := s.db.SelectContext(ctx, &ids, source.cte+`SELECT a.id FROM `+source.table+` a WHERE a.status = ? ORDER BY a.id`,
		slices.Concat(source.args, []any{article.StatusDeleted})...)
	return ids, err
}

// listArticles は種類 kind・画面に出す状態 status の記事を並び順 sort（listOrder）で返す。作成者名と、有効なロックの保持者名、
// 確認待ちの変更案があるかを含む。proposalsOnly なら変更案がある記事だけを返す。
func (s *Server) listArticles(kind article.Kind, status article.Status, now time.Time, limit, offset int, lang string, query string, sort string, proposalsOnly bool, sources ...articleListSource) ([]articleRow, error) {
	lockedSince := now.UTC().Add(-s.cfg.LockTTL)
	rows := []articleRow{}
	order := listOrder(status, sort)
	cond, condArgs := article.StatusCondition(status, now)
	if status == "" {
		cond, condArgs = `a.status != ?`, []any{article.StatusDeleted}
	}
	source := getArticleListSource(sources)
	langCond := articleListLangCond(source, lang)
	qCond, qArgs := articleSearchCond(query)
	pCond, pArgs := articleProposalCond(proposalsOnly)
	args := append([]any{lockedSince, mcp.ProposalKeyPrefix}, condArgs...)
	args = append(args, kind)
	args = append(args, qArgs...)
	args = append(args, pArgs...)
	args = append(args, limit, offset)
	author := `COALESCE(NULLIF(au.display_name, ''), au.username, '')`
	dates := `a.updated_at, a.published_at`
	if source.cte != "" {
		author = `COALESCE(NULLIF(a.remote_author_name, ''), NULLIF(au.display_name, ''), au.username, '')`
		dates = `strftime('%Y-%m-%dT%H:%M:%fZ', a.updated_at) AS updated_at,
			strftime('%Y-%m-%dT%H:%M:%fZ', a.published_at) AS published_at`
	}
	err := s.db.Select(&rows, source.cte+`SELECT a.id, a.title, a.slug, a.status, a.kind, `+dates+`, a.author_id,
			`+author+` AS author_name,
			CASE WHEN a.locked_at IS NOT NULL AND julianday(a.locked_at) > julianday(?)
				THEN COALESCE(NULLIF(lu.display_name, ''), lu.username, '') ELSE '' END AS locked_by_name,
			COALESCE(NULLIF(a.lang, ''), 'ja') AS lang,
			COALESCE(NULLIF(a.translation_group_id, ''), a.id) AS translation_group_id,
			COALESCE(a.source_article_id, '') AS source_article_id,
			a.is_outdated, `+mcp.ProposalExistsCond+` AS has_proposal
		FROM `+source.table+` a
		LEFT JOIN users au ON au.id = a.author_id
		LEFT JOIN users lu ON lu.id = a.locked_by
		WHERE `+cond+` AND a.kind = ?`+langCond+qCond+pCond+`
		ORDER BY `+order+`
		LIMIT ? OFFSET ?`, slices.Concat(source.args, args)...)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		r := &rows[i]
		r.UpdatedAt = r.ListUpdatedAt.Time
		if r.ListPublishedAt.Valid {
			r.PublishedAt = &r.ListPublishedAt.Time
		}
		r.Status = article.ViewStatus(&article.Article{Status: r.Status, PublishedAt: r.PublishedAt}, now)
	}

	if len(rows) > 0 {
		groupIDs := make([]string, 0, len(rows))
		for _, r := range rows {
			if r.TranslationGroupID != "" {
				groupIDs = append(groupIDs, r.TranslationGroupID)
			}
		}
		if len(groupIDs) > 0 {
			query, qargs, err := sqlx.In(`SELECT id, lang, translation_group_id, is_outdated FROM `+source.table+` WHERE translation_group_id IN (?) AND status != ?`, groupIDs, article.StatusDeleted)
			if err == nil {
				var peers []struct {
					ID                 string `db:"id"`
					Lang               string `db:"lang"`
					TranslationGroupID string `db:"translation_group_id"`
					IsOutdated         bool   `db:"is_outdated"`
				}
				if err := s.db.Select(&peers, source.cte+query, slices.Concat(source.args, qargs)...); err == nil {
					type peerInfo struct {
						ID       string
						Outdated bool
					}
					peerMap := make(map[string]map[string]peerInfo)
					for _, p := range peers {
						pl := p.Lang
						if pl == "" {
							pl = "ja"
						}
						if peerMap[p.TranslationGroupID] == nil {
							peerMap[p.TranslationGroupID] = make(map[string]peerInfo)
						}
						peerMap[p.TranslationGroupID][pl] = peerInfo{ID: p.ID, Outdated: p.IsOutdated}
					}
					for i := range rows {
						gid := rows[i].TranslationGroupID
						if rows[i].Lang == "ja" {
							if en, ok := peerMap[gid]["en"]; ok {
								rows[i].HasEnTranslation = true
								rows[i].EnArticleID = en.ID
								rows[i].EnTranslationOutdated = en.Outdated
							}
						}
					}
				}
			}
		}
	}

	return rows, nil
}

// handleArticleTranslate は原文記事（タイトル・抜粋・本文）を全文翻訳し、確認画面に並べる欄ごとの変更（fields）を返す。
// 本文の一部の翻訳・推敲は /admin/ai/edit で行う。
func (s *Server) handleArticleTranslate(c echo.Context) error {
	var req struct {
		SourceArticleID string `json:"source_article_id" form:"source_article_id"`
		TargetLang      string `json:"target_lang" form:"target_lang"`
		Provider        string `json:"provider" form:"provider"`
		Instruction     string `json:"instruction" form:"instruction"`
		UseRAG          bool   `json:"use_rag" form:"use_rag"`
		// Current* は翻訳先の編集欄に今入っている内容。確認画面の差分（fields[].before）にする。
		CurrentTitle    string `json:"current_title" form:"current_title"`
		CurrentExcerpt  string `json:"current_excerpt" form:"current_excerpt"`
		CurrentMarkdown string `json:"current_markdown" form:"current_markdown"`
	}
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, newLocalizedError("translate_err_missing_source"))
	}
	if req.SourceArticleID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, newLocalizedError("translate_err_missing_source"))
	}
	if req.TargetLang == "" {
		req.TargetLang = ai.LangEnglish
	}
	src, err := s.articles.GetByID(req.SourceArticleID)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, newLocalizedError("translate_err_source_not_found"))
	}

	instruction := strings.TrimSpace(normalizeNewlines(req.Instruction))
	body := normalizeNewlines(src.ContentMarkdown)
	call, err := s.prepareAI(c, aiRequest{
		Kind:           req.Provider,
		PlainTranslate: instruction == "",
		Text:           body,
		AllowEmpty:     true,
		UseRAG:         req.UseRAG,
		ArticleID:      src.ID,
	})
	if call == nil {
		return err
	}
	defer call.Cancel()

	srcLang := src.Lang
	if srcLang == "" {
		srcLang = ai.LangJapanese
	}
	opts := s.translateOptions(instruction)
	fields := make([]translateField, 0, 3)
	for _, f := range []struct{ name, source, current, failKey string }{
		{"title", src.Title, req.CurrentTitle, "translate_err_title_failed"},
		{"excerpt", src.Excerpt, req.CurrentExcerpt, "translate_err_excerpt_failed"},
		{"body", body, req.CurrentMarkdown, "translate_err_body_failed"},
	} {
		var after string
		if f.source != "" {
			after, err = call.Provider.Translate(call.Ctx, f.source, srcLang, req.TargetLang, opts)
			if err != nil {
				if errors.Is(err, ai.ErrNotConfigured) {
					return s.aiErrorFor(c, call.Provider, err)
				}
				c.Logger().Warnf("translate: %s: %s: %v", f.name, call.Provider.Name(), err)
				code, message := aiErrorStatus(err)
				return echo.NewHTTPError(code, newLocalizedError(f.failKey, message))
			}
		}
		fields = append(fields, newTranslateField(f.name, normalizeNewlines(f.current), normalizeNewlines(after)))
	}
	return c.JSON(http.StatusOK, translateResponse{
		Configured: true, Provider: call.Provider.Name(), RAGUsed: call.RAGUsed, Fields: fields,
	})
}

// translateResponse は全文翻訳（/admin/articles/translate）の JSON レスポンス。
type translateResponse struct {
	Configured bool             `json:"configured"`
	Provider   string           `json:"provider"`
	RAGUsed    bool             `json:"rag_used"`
	Fields     []translateField `json:"fields"`
}

// translateField は確認画面に並べる1欄（title・excerpt・body）の変更。Before は編集欄の今の内容、After は翻訳。
// DiffHTML は ai.RenderDiffHTML でエスケープ済み。
type translateField struct {
	Field    string `json:"field"`
	Before   string `json:"before"`
	After    string `json:"after"`
	DiffHTML string `json:"diff_html"`
	Changed  bool   `json:"changed"`
}

func newTranslateField(name, before, after string) translateField {
	diffs := ai.Diff(before, after)
	return translateField{Field: name, Before: before, After: after, DiffHTML: ai.RenderDiffHTML(diffs), Changed: ai.HasChanges(diffs)}
}
