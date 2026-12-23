// Package article は記事モデルと CRUD のビジネスロジックを提供する。
// 保存時に Markdown から安全な HTML を生成してキャッシュし、スラッグの一意性を保証する。
package article

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jmoiron/sqlx"
	"golang.org/x/text/unicode/norm"

	"sorus/internal/database"
	"sorus/internal/markdown"
)

// Status は記事の公開状態。articles.status の CHECK 制約と対応する。
type Status string

const (
	StatusDraft  Status = "draft"  // 下書き
	StatusReview Status = "review" // 校閲中（執筆者が申請し、編集者・管理者の確認待ち）
	// StatusScheduled は保存する状態ではなく、予約中の記事（IsScheduled: 公開で、公開日時が未来）を指す仮想の値。
	// 管理画面の一覧の絞り込み（?status=scheduled）と状態の表示（ViewStatus）、MCP の status の指定に使う。
	// articles.status には保存しない（Save は ErrInvalid を返す）。
	StatusScheduled Status = "scheduled"
	StatusPublished Status = "published" // 公開（公開日時を迎えるまでは予約中）
	StatusDeleted   Status = "deleted"   // ゴミ箱（論理削除）
)

// VisibleCondition は読者に見える記事（IsVisible）の WHERE 条件。articles の別名は a、プレースホルダは
// 状態（StatusPublished）・現在時刻の順。日時は保存形式の違いに左右されないよう julianday で比較する。
// 公開ページ・一覧・フィード・静的な書き出し・RAG など、読者に見せるものはすべてこの条件で絞る。
const VisibleCondition = `a.status = ? AND a.published_at IS NOT NULL AND julianday(a.published_at) <= julianday(?)`

// ScheduledCondition は予約中の記事（IsScheduled）の WHERE 条件。別名・プレースホルダは VisibleCondition と同じ。
const ScheduledCondition = `a.status = ? AND a.published_at IS NOT NULL AND julianday(a.published_at) > julianday(?)`

// FoldedTranslationCondition は、管理画面の一覧・件数で日本語の記事の行にまとめて数える英語の翻訳（同じ翻訳グループに
// ゴミ箱にない日本語の記事がある英語の記事）の WHERE 条件。articles の別名は a、プレースホルダは無い。言語で絞らない
// 一覧・ダッシュボードの件数・AI アプリ（MCP）の cms_get_action_items は NOT でこの記事を除き、同じ記事を2件に数えない。
const FoldedTranslationCondition = `a.lang = 'en' AND a.translation_group_id != '' AND EXISTS (
	SELECT 1 FROM articles ja WHERE ja.translation_group_id = a.translation_group_id
	AND (ja.lang = 'ja' OR ja.lang = '' OR ja.lang IS NULL) AND ja.status != 'deleted')`

// IsScheduled は a が予約中か（公開で、公開日時が now より後か）を返す。予約中の記事は公開日時まで読者に見えず、
// 変更できるのは公開中の記事と同じく編集者・管理者だけ。SQL では ScheduledCondition。
func IsScheduled(a *Article, now time.Time) bool {
	return a != nil && a.Status == StatusPublished && a.PublishedAt != nil && a.PublishedAt.After(now)
}

// IsVisible は a が読者に見えるか（公開で、公開日時が now 以前か）を返す。SQL では VisibleCondition。
func IsVisible(a *Article, now time.Time) bool {
	return a != nil && a.Status == StatusPublished && a.PublishedAt != nil && !a.PublishedAt.After(now)
}

// ViewStatus は画面・API に出す a の状態を返す。予約中なら StatusScheduled、それ以外は保存した状態。
func ViewStatus(a *Article, now time.Time) Status {
	if IsScheduled(a, now) {
		return StatusScheduled
	}
	return a.Status
}

// StatusCondition は ViewStatus が st になる記事の WHERE 条件（articles の別名 a）と引数を返す。
// 予約投稿は ScheduledCondition、公開中は予約中を除いた公開記事、それ以外は保存した状態の一致。
func StatusCondition(st Status, now time.Time) (string, []any) {
	switch st {
	case StatusScheduled:
		return ScheduledCondition, []any{StatusPublished, now}
	case StatusPublished:
		return `a.status = ? AND NOT (` + ScheduledCondition + `)`, []any{StatusPublished, StatusPublished, now}
	}
	return `a.status = ?`, []any{st}
}

// Kind は記事の種類。articles.kind の CHECK 制約と対応する。
// ページは記事と同じく執筆・校閲・版の管理・予約公開を行い、公開サイトでの出し方だけが異なる
// （/<slug> で配信し、時系列の一覧・カテゴリ・RSS・関連記事には出さない）。
type Kind string

const (
	KindPost Kind = "post" // 記事（時系列の一覧に出す。/articles/<slug>）
	KindPage Kind = "page" // 固定ページ（研究紹介・メンバーなど。/<slug>）
)

// Valid は k が既知の種類かを返す。空文字は無効（保存時は KindPost とみなす）。
func (k Kind) Valid() bool {
	return k == KindPost || k == KindPage
}

// reservedPageSlugs はページのスラッグに使えない語。公開サイトの固定のパスの先頭部分と重なり、
// /<slug> で配信するとそのパスを隠してしまう。同期 API のパスの先頭部分のように設定で変わる語は
// WithReservedSlugs で Service に加え、Service.IsReservedPageSlug で両方を検査する。
var reservedPageSlugs = map[string]bool{
	"admin": true, "api": true, "api-data": true, "articles": true, "categories": true, "search": true, "static": true,
	"uploads": true, "attachments": true, "og": true, "og-image": true, "feed.xml": true, "sitemap.xml": true,
	"robots.txt": true, "favicon.ico": true, "llms.txt": true, "llms-full.txt": true, "manifest.json": true,
	"sw.js": true, "healthz": true, "en": true,
	// デスクトップモードの開いている画面の接続（server.WindowPath）。
	"sorus-window": true,
	// 取り込んだカスタムテーマのファイル（server.CustomThemeURLPrefix）。
	"custom-themes": true,
	// MCP の OAuth 2.1 のエンドポイント（/oauth/authorize など）と、そのディスカバリー（/.well-known/oauth-*）。
	"oauth": true, ".well-known": true,
}

// IsReservedPageSlug は slug がページのスラッグに使えない固定の予約語か（大文字・小文字を区別しない）を返す。
// 設定で加わる語（WithReservedSlugs）は含まない。保存の可否は Service.IsReservedPageSlug で判定する。
func IsReservedPageSlug(slug string) bool {
	return reservedPageSlugs[strings.ToLower(strings.TrimSpace(slug))]
}

// PathReservedSlug は公開サイトのパス p（例: 同期 API の /hooks/sync）を隠さないよう、ページに使えない
// スラッグとして p の先頭部分（例: hooks）を返す。先頭部分が無ければ空文字を返す。
func PathReservedSlug(p string) string {
	first, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(p), "/"), "/")
	return first
}

// idBytes は記事IDの乱数バイト長。hex で32文字になる。
const idBytes = 16

// fallbackSlug はタイトル・スラッグから有効な文字が得られないときのスラッグ。
const fallbackSlug = "article"

var (
	// ErrNotFound は記事が存在しないことを示す。
	ErrNotFound = errors.New("article: not found")
	// ErrInvalid は保存しようとした記事の内容が不正であることを示す。
	ErrInvalid = errors.New("article: invalid article")
	// ErrExists は Create で指定した ID の記事が既に存在することを示す。
	ErrExists = errors.New("article: already exists")
	// ErrReservedSlug はページのスラッグが予約語（Service.IsReservedPageSlug）であることを示す。
	// Save・Create は ErrInvalid とあわせて包んで返す。
	ErrReservedSlug = errors.New("article: reserved page slug")
	// ErrPublished は読者に見えたことのある記事（公開日時が現在以前）を予約にしようとしたことを示す。
	// 一度公開した記事を見えなくする事故を防ぐ。Save・Create は ErrInvalid とあわせて包んで返す。
	ErrPublished = errors.New("article: already published")
	// ErrNotInTrash はゴミ箱にない（状態が deleted でない）記事を復元・完全削除しようとしたことを示す。
	ErrNotInTrash = errors.New("article: not in trash")
	// ErrInvalidParent は親ページ（ParentID）の指定が不正であることを示す。記事（KindPost）に親を指定した、
	// 親が存在しない・固定ページでない・ゴミ箱にある、自分自身や自分の子孫を親にした（循環）のいずれか。
	// Save・Create は ErrInvalid とあわせて包んで返す。
	ErrInvalidParent = errors.New("article: invalid parent page")
	// ErrHasChildPages は子ページ（ゴミ箱のものを除く）を持つ固定ページを記事（KindPost）に変えようとしたことを示す。
	// 記事は親になれないため、先に子ページを別の親へ移すか親から外す。Save・Create は ErrInvalid とあわせて包んで返す。
	ErrHasChildPages = errors.New("article: page has child pages")
	// ErrRestoreConflict はゴミ箱の記事を戻すと、同じ翻訳グループの同じ言語の記事が2つになることを示す
	// （idx_articles_group_lang はゴミ箱の記事を除いて一意）。
	ErrRestoreConflict = errors.New("article: another article already uses this translation")
	// ErrChanged は条件付き保存で、記事が読み込み時から変わったか、既に存在しないことを示す。
	ErrChanged = errors.New("article: changed since it was read")
)

// TrashRetention はゴミ箱に入れた記事を自動で完全削除するまでの期間（30日）。
const TrashRetention = 30 * 24 * time.Hour

// Article は articles テーブルの1行。
type Article struct {
	ID              string     `db:"id" json:"id"`
	Title           string     `db:"title" json:"title"`
	Slug            string     `db:"slug" json:"slug"`
	ContentMarkdown string     `db:"content_markdown" json:"content_markdown"`
	ContentHTML     string     `db:"content_html" json:"content_html"`
	Excerpt         string     `db:"excerpt" json:"excerpt"`
	FeaturedImage   string     `db:"featured_image_url" json:"featured_image_url"`
	AuthorID        string     `db:"author_id" json:"author_id"`
	LastEditedBy    string     `db:"last_edited_by" json:"last_edited_by"`
	Version         int64      `db:"version" json:"version"`
	CategoryID      int64      `db:"category_id" json:"category_id"`
	Status          Status     `db:"status" json:"status"`
	LockedBy        *string    `db:"locked_by" json:"locked_by"`
	LockedAt        *time.Time `db:"locked_at" json:"locked_at"`
	// PublishedAt は公開日時。公開の記事では、この日時から読者に見える（未来なら予約中）。
	PublishedAt *time.Time `db:"published_at" json:"published_at"`
	CreatedAt   time.Time  `db:"created_at" json:"created_at"`
	UpdatedAt   time.Time  `db:"updated_at" json:"updated_at"`
	// Kind は記事の種類。空なら保存時に KindPost とする。
	Kind Kind `db:"kind" json:"kind"`
	// 以下は論文・学会発表などの学術メタデータ。該当しない記事では空文字。
	DOI            string `db:"doi" json:"doi"`
	JournalName    string `db:"journal_name" json:"journal_name"`
	ConferenceName string `db:"conference_name" json:"conference_name"`
	CoAuthors      string `db:"co_authors" json:"co_authors"`

	// 多言語化・翻訳クラスタ
	Lang               string         `db:"lang" json:"lang"`
	TranslationGroupID string         `db:"translation_group_id" json:"translation_group_id"`
	SourceArticleID    sql.NullString `db:"source_article_id" json:"source_article_id,omitempty"`
	IsOutdated         bool           `db:"is_outdated" json:"is_outdated"`

	// 公開サーバーとの同期状態。Save では書き換えず、全文の同期・SetCheckout・ClearCheckout で更新する。
	// RemoteUpdatedAt は公開サーバー側で最後に更新された日時。
	RemoteUpdatedAt *time.Time `db:"remote_updated_at" json:"remote_updated_at,omitempty"`
	// RemoteFingerprint は、この PC の記事を最後に公開サーバーへ送った・公開サーバーから受け取ったときの同期する項目の印。
	// 空なら同期の記録が無い。
	RemoteFingerprint string `db:"remote_fingerprint" json:"-"`
	// CheckedOutBy・CheckedOutAt は PC の sorus でこの記事を編集中の人（表示名）と、その開始日時。
	CheckedOutBy string     `db:"checked_out_by" json:"checked_out_by,omitempty"`
	CheckedOutAt *time.Time `db:"checked_out_at" json:"checked_out_at,omitempty"`
	// CheckedOutClient は編集中の印を付けた PC の sorus の識別子（remote_client_id）。同じ人・同じトークンを
	// 別の PC で使っていても、どの PC で編集中かを見分ける。
	CheckedOutClient string `db:"checked_out_client" json:"checked_out_client,omitempty"`

	// 固定ページの階層。ParentID は親の固定ページの ID で、最上位のページと記事（post）では空
	// （articles.parent_id は NULL）。親を持てるのは KindPage だけで、親は存在する（ゴミ箱にない）固定ページに限り、
	// 自分自身・自分の子孫は親にできない（Save が検証する）。
	ParentID string `db:"parent_id" json:"parent_id,omitempty"`
	// SortOrder は同じ親の中での並び順（小さいほど先）。同じ値どうしはタイトル・作成日時の順に並べる（ListChildPages）。
	SortOrder int `db:"sort_order" json:"sort_order"`
}

// CheckoutTTL はチェックアウト（PC の sorus での編集中の印）の有効期間。これを過ぎた印は無視する。
const CheckoutTTL = 24 * time.Hour

// IsCheckedOut は now の時点で記事が PC の sorus で編集中（有効なチェックアウトがある）かを返す。
// 印を付けてから CheckoutTTL 以上たったものは、付けたまま終わったとみなして編集中としない。
func (a *Article) IsCheckedOut(now time.Time) bool {
	return a.CheckedOutBy != "" && a.CheckedOutAt != nil && now.Sub(*a.CheckedOutAt) < CheckoutTTL
}

// URL は言語設定と記事種類に応じた公開 URL パスを返す。
// 英語記事（lang == "en"）の場合は /en プレフィックスが付与される。
func (a *Article) URL() string {
	prefix := ""
	if strings.ToLower(strings.TrimSpace(a.Lang)) == "en" {
		prefix = "/en"
	}
	if a.Kind == KindPage {
		return prefix + "/" + url.PathEscape(a.Slug)
	}
	return prefix + "/articles/" + url.PathEscape(a.Slug)
}

// columns は SELECT で取得する articles の列。Article のフィールドと対応する。
// articles.scheduled_at は使っていない（予約は公開日時が未来の公開記事で表す）。
const columns = `id, title, slug, content_markdown, content_html, excerpt, featured_image_url,
	author_id, last_edited_by, version, category_id, status, locked_by, locked_at, published_at, created_at, updated_at,
	doi, journal_name, conference_name, co_authors, kind,
	lang, translation_group_id, source_article_id, is_outdated,
	remote_updated_at, remote_fingerprint, checked_out_by, checked_out_at, checked_out_client,
	COALESCE(parent_id, '') AS parent_id, sort_order`

// Service は記事の CRUD を行う。並行に使用してよい。
type Service struct {
	db *sqlx.DB
	// reserved は固定の予約語に加えてページのスラッグに使えない語（小文字）。
	reserved map[string]bool
	// now は更新日時・公開日時・読者に見えるかの判定に使う時計（WithNow）。並行して呼び出される。
	now func() time.Time
}

// Option は NewService の設定。
type Option func(*Service)

// WithReservedSlugs は words を、固定の予約語に加えてページのスラッグに使えない語にする
// （大文字・小文字を区別しない。空文字は無視する）。同期 API のパスの先頭部分（PathReservedSlug）など、
// サーバーの設定で変わる語に使う。
func WithReservedSlugs(words ...string) Option {
	return func(s *Service) {
		for _, w := range words {
			if w = strings.ToLower(strings.TrimSpace(w)); w != "" {
				if s.reserved == nil {
					s.reserved = map[string]bool{}
				}
				s.reserved[w] = true
			}
		}
	}
}

// WithNow は now を、更新日時・公開日時・読者に見えるかの判定に使う時計にする（サーバーの時計と揃えるため）。
// 並行して呼び出される関数を渡すこと。nil なら time.Now を使う。
func WithNow(now func() time.Time) Option {
	return func(s *Service) {
		if now != nil {
			s.now = now
		}
	}
}

// NewService は db を使う Service を返す。db は database.Migrate 適用済みであること。
// opts を省略すると、ページのスラッグは固定の予約語（IsReservedPageSlug）だけを拒否し、時計は time.Now を使う。
func NewService(db *sqlx.DB, opts ...Option) *Service {
	s := &Service{db: db, now: time.Now}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// IsReservedPageSlug は slug がページのスラッグに使えないか（固定の予約語か、WithReservedSlugs で加えた語か。
// 大文字・小文字を区別しない）を返す。Save・Create と同じ規則で、保存前の検査や公開前の再検査に使う。
func (s *Service) IsReservedPageSlug(slug string) bool {
	return IsReservedPageSlug(slug) || s.reserved[strings.ToLower(strings.TrimSpace(slug))]
}

// Save は記事の新規作成または更新を行う。自動的に Markdown から HTML を生成してキャッシュする。
// スラッグが既存の記事と重複する場合は、自動で連番 (-2, -3) を付与して一意性を確保する。
//
// ID が空なら新しい ID を発行して作成し、ID の記事が存在すれば更新、存在しなければその ID で作成する。
// Slug が空ならタイトルから生成する。Kind が空なら post とし、ページのスラッグが予約語なら
// ErrReservedSlug（ErrInvalid を兼ねる）を返す。Status が空なら draft とし、published で PublishedAt が
// nil なら現在時刻を公開日時とする。予約は published と未来の PublishedAt で表し、StatusScheduled は保存できない。
// published 以外の記事の未来の PublishedAt は、まだ公開していない予定の日時のため消す（予約の取り消し）。
// 読者に見えたことのある記事（保存済みの公開日時が現在以前）を予約にしようとすると ErrPublished（ErrInvalid を兼ねる）を返す。
// ParentID（前後の空白は除く）を持てるのはページだけで、親を変えるときは validateParent の規則で確かめ、不正なら
// ErrInvalidParent（ErrInvalid を兼ねる）を返す。子ページのあるページを記事に変えると ErrHasChildPages を返す。
// 作成時の Version は 1。以後の保存で 1 増やし、AuthorID と CreatedAt は維持する。
// LastEditedBy には呼び出し側が編集者の ID を渡す。作成時に省略した場合は作成者とする。
// 編集ロックの列（locked_by・locked_at）は作成時だけ a の値で入れ、更新では書き換えない。ロックは lock.Locker だけが変え、
// ロックを獲得する前に読んだ記事を保存しても、その間に獲得・解除されたロックを古い値で巻き戻さない。
// 成功すると a に保存後の値（ID、Slug、ContentHTML、日時、保存済みのロックの列など）を反映する。失敗時は a を変更しない。
func (s *Service) Save(a *Article) error {
	return s.save(context.Background(), a, false, false, nil, nil, nil)
}

// SaveIfUnchanged は、保存済みの記事が read（読み込んだときの記事）の版のまま（版番号・状態・更新日時・翻訳の要更新の印が同じ）のときだけ、
// Save と同じく a を保存する。確かめと保存は同じ書き込みトランザクションで行い、違っていたら（記事が無いときも）何も変えずに
// ErrChanged を返す。読み込んだ後に別の要求が記事を公開・保存していたら、古い内容で上書きしないために使う。
// 要更新の印は、原文の保存が翻訳の updated_at を変えずに立てる（MarkTranslationsOutdated）ため版に含め、印が立つ前に読んだ翻訳の
// 保存が、その印を消さないようにする。
// inTx が nil でなければ、同じトランザクションの中で、版を確かめた後・書き込む前に呼ぶ（編集ロックの保持を確かめる
// lock.Locker.RequireHeldIn、書き換える前の版を記録するなど）。
// inTx がエラーを返したら何も書き込まずにそのエラーを返し、書き込みに失敗したら inTx の書いたものも残さない。
func (s *Service) SaveIfUnchanged(a, read *Article, inTx TxHook) error {
	var before BeforeWrite
	if inTx != nil {
		before = func(ctx context.Context, conn *sqlx.Conn, next *Article) error {
			return inTx(ctx, conn, next.UpdatedAt)
		}
	}
	return s.save(context.Background(), a, false, false, read.storedVersion(), before, nil)
}

// TxHook は記事の書き込みと同じ書き込みトランザクション conn（BEGIN IMMEDIATE 済み）の中で呼ぶ処理。now は保存する更新日時。
// コミット・ロールバックは記事の書き込みが行う。
type TxHook func(ctx context.Context, conn *sqlx.Conn, now time.Time) error

// storedVersion は SaveIfUnchanged と SaveTransfer が確かめる読み込み時の値。
type storedVersion struct {
	version   int64
	status    Status
	updatedAt time.Time
	outdated  bool
}

func (a *Article) storedVersion() *storedVersion {
	return &storedVersion{version: a.Version, status: a.Status, updatedAt: a.UpdatedAt, outdated: a.IsOutdated}
}

// Create は ID の記事が存在しない場合に限り、Save と同じく記事を作成する。ID の記事が既にあれば
// 更新せずに ErrExists を返す。存在を確かめてから保存するまでの間に、同じ ID の記事が並行して
// 作成された場合に上書きしないよう、存在の確認と作成を1つの書き込みトランザクションで行う。
func (s *Service) Create(a *Article) error {
	return s.save(context.Background(), a, true, false, nil, nil, nil)
}

// BeforeWrite は SaveTransfer が記事を書き込む直前に、同じトランザクション conn の中で呼ぶ処理。next は書き込む記事（UpdatedAt は保存する
// 更新日時）で、CategoryID を書き換えられる（記事と一緒に届いたカテゴリを同じトランザクションで作るため）。
type BeforeWrite func(ctx context.Context, conn *sqlx.Conn, next *Article) error

// AfterWrite runs on the normalized, saved article before the transaction commits.
type AfterWrite func(context.Context, *sqlx.Conn, *Article) error

// SaveTransfer creates an absent article or replaces read. All hooks share its
// transaction. With exact set, the peer supplies the group and publication date,
// including an empty value or a schedule replacing a previously published copy.
func (s *Service) SaveTransfer(ctx context.Context, a, read *Article, exact bool, before BeforeWrite, after AfterWrite) error {
	var expect *storedVersion
	if read != nil {
		expect = read.storedVersion()
	}
	return s.save(ctx, a, read == nil, exact, expect, before, after)
}

// save は Save・Create・SaveIfUnchanged の本体。createOnly なら既存の記事を更新せずに ErrExists を返す。
// expect が nil でなければ、保存済みの記事がその版でないときに ErrChanged を返す。before は、版を確かめた後・書き込む前に呼ぶ。
func (s *Service) save(ctx context.Context, a *Article, createOnly, exact bool, expect *storedVersion, before BeforeWrite, after AfterWrite) error {
	if a == nil {
		return fmt.Errorf("%w: nil article", ErrInvalid)
	}
	next := *a
	if strings.TrimSpace(next.Title) == "" {
		return fmt.Errorf("%w: empty title", ErrInvalid)
	}
	if next.Status == "" {
		next.Status = StatusDraft
	}
	if next.Status == StatusScheduled {
		return fmt.Errorf("%w: status %q is not stored (use published with a future published_at)", ErrInvalid, next.Status)
	}
	if !next.Status.valid() {
		return fmt.Errorf("%w: unknown status %q", ErrInvalid, next.Status)
	}
	if next.Kind == "" {
		next.Kind = KindPost
	}
	if !next.Kind.Valid() {
		return fmt.Errorf("%w: unknown kind %q", ErrInvalid, next.Kind)
	}
	next.ParentID = strings.TrimSpace(next.ParentID)
	if next.ParentID != "" && next.Kind != KindPage {
		return fmt.Errorf("%w: %w: only pages can have a parent (kind %q)", ErrInvalid, ErrInvalidParent, next.Kind)
	}
	lang := strings.ToLower(strings.TrimSpace(next.Lang))
	if lang == "" {
		lang = "ja"
	}
	if lang != "ja" && lang != "en" {
		return fmt.Errorf("%w: unsupported language %q (must be 'ja' or 'en')", ErrInvalid, next.Lang)
	}
	next.Lang = lang

	rendered, err := markdown.Render(next.ContentMarkdown)
	if err != nil {
		return fmt.Errorf("article: save: %w", err)
	}
	next.ContentHTML = rendered.HTML

	if next.ID == "" {
		if next.ID, err = newID(); err != nil {
			return fmt.Errorf("article: save: %w", err)
		}
	}
	if !exact && strings.TrimSpace(next.TranslationGroupID) == "" {
		next.TranslationGroupID = next.ID
	}
	if next.ParentID == next.ID {
		return fmt.Errorf("%w: %w: a page cannot be its own parent", ErrInvalid, ErrInvalidParent)
	}
	requestedSlug := next.Slug
	base := requestedSlug
	if strings.TrimSpace(base) == "" {
		base = next.Title
	}
	base = normalizeSlug(base)
	if next.Kind == KindPage && s.IsReservedPageSlug(base) {
		return fmt.Errorf("%w: %w: %q", ErrInvalid, ErrReservedSlug, base)
	}

	now := s.now().UTC()
	next.UpdatedAt = now
	if !exact && next.Status == StatusPublished && next.PublishedAt == nil {
		next.PublishedAt = &now
	}
	if !exact && next.Status != StatusPublished && next.PublishedAt != nil && next.PublishedAt.After(now) {
		next.PublishedAt = nil
	}
	next.PublishedAt = utcPtr(next.PublishedAt)
	next.LockedAt = utcPtr(next.LockedAt)

	if err := s.write(ctx, &next, base, requestedSlug, now, createOnly, exact, expect, before, after); err != nil {
		return fmt.Errorf("article: save: %w", err)
	}
	*a = next
	return nil
}

// write はスラッグの決定と INSERT/UPDATE を1つの書き込みトランザクションで行う。
// BEGIN IMMEDIATE で書き込みロックを先に取り、並行保存でのスラッグ競合を防ぐ。
// createOnly なら、記事が既にあれば書き込まずに ErrExists を返す。expect が nil でなければ、保存済みの版が
// expect と違う（記事が無いときも）なら書き込まずに ErrChanged を返す。before は確かめた後・書き込む前に呼ぶ。
func (s *Service) write(ctx context.Context, a *Article, baseSlug, requestedSlug string, now time.Time, createOnly, exact bool, expect *storedVersion, before BeforeWrite, after AfterWrite) error {
	conn, err := s.db.Connx(ctx)
	if err != nil {
		return fmt.Errorf("acquire conn: %w", err)
	}
	defer conn.Close()

	tx, err := database.BeginImmediate(ctx, conn)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback()

	var stored struct {
		Version     int64      `db:"version"`
		CreatedAt   time.Time  `db:"created_at"`
		PublishedAt *time.Time `db:"published_at"`
		Slug        string     `db:"slug"`
		Kind        Kind       `db:"kind"`
		ParentID    string     `db:"parent_id"`
		Status      Status     `db:"status"`
		UpdatedAt   time.Time  `db:"updated_at"`
		IsOutdated  bool       `db:"is_outdated"`
	}
	err = conn.GetContext(ctx, &stored, `SELECT version, created_at, published_at, slug, kind, COALESCE(parent_id, '') AS parent_id, status, updated_at,
		is_outdated FROM articles WHERE id = ?`, a.ID)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("find article: %w", err)
	}
	if exists && createOnly {
		return ErrExists
	}
	if expect != nil && (!exists || stored.Version != expect.version || stored.Status != expect.status || !stored.UpdatedAt.Equal(expect.updatedAt) ||
		stored.IsOutdated != expect.outdated) {
		return ErrChanged
	}
	if !exact && exists && stored.PublishedAt != nil && !stored.PublishedAt.After(now) && IsScheduled(a, now) {
		return fmt.Errorf("%w: %w", ErrInvalid, ErrPublished)
	}
	if exists {
		a.CreatedAt = stored.CreatedAt
		if !createOnly && strings.TrimSpace(requestedSlug) != "" && requestedSlug == stored.Slug {
			baseSlug = stored.Slug
		}
	} else if a.CreatedAt.IsZero() {
		a.CreatedAt = now
	} else {
		a.CreatedAt = a.CreatedAt.UTC()
	}
	if a.Kind == KindPage && s.IsReservedPageSlug(baseSlug) {
		return fmt.Errorf("%w: %w: %q", ErrInvalid, ErrReservedSlug, baseSlug)
	}
	// 親を変えない保存では親を検証し直さない（親をゴミ箱に入れた後も子ページを編集できるようにする）。
	// 循環は親を変える保存でしか生じないため、変えるたびに確かめれば十分。
	if a.ParentID != "" && (!exists || a.ParentID != stored.ParentID) {
		if err := validateParent(ctx, conn, a.ID, a.ParentID); err != nil {
			return err
		}
	}
	if exists && stored.Kind == KindPage && a.Kind != KindPage {
		if err := detachChildrenForKindChange(ctx, conn, a.ID); err != nil {
			return err
		}
	}

	if a.Slug, err = uniqueSlug(ctx, conn, baseSlug, a.ID); err != nil {
		return err
	}

	if !exists && a.LastEditedBy == "" {
		a.LastEditedBy = a.AuthorID
	}
	query := `INSERT INTO articles (id, title, slug, content_markdown, content_html, excerpt, featured_image_url,
			author_id, last_edited_by, version, category_id, status, locked_by, locked_at, published_at, created_at, updated_at,
			doi, journal_name, conference_name, co_authors, kind,
			lang, translation_group_id, source_article_id, is_outdated,
			parent_id, sort_order)
		VALUES (:id, :title, :slug, :content_markdown, :content_html, :excerpt, :featured_image_url,
			:author_id, :last_edited_by, 1, :category_id, :status, :locked_by, :locked_at, :published_at, :created_at, :updated_at,
			:doi, :journal_name, :conference_name, :co_authors, :kind,
			:lang, :translation_group_id, :source_article_id, :is_outdated,
			NULLIF(:parent_id, ''), :sort_order)`
	if exists {
		query = `UPDATE articles SET title = :title, slug = :slug, content_markdown = :content_markdown,
			content_html = :content_html, excerpt = :excerpt, featured_image_url = :featured_image_url,
			last_edited_by = :last_edited_by, version = version + 1, category_id = :category_id, status = :status,
			published_at = :published_at, updated_at = :updated_at,
			doi = :doi, journal_name = :journal_name,
			conference_name = :conference_name, co_authors = :co_authors, kind = :kind,
			lang = :lang, translation_group_id = :translation_group_id,
			source_article_id = :source_article_id, is_outdated = :is_outdated,
			parent_id = NULLIF(:parent_id, ''), sort_order = :sort_order
		WHERE id = :id`
	}
	if before != nil {
		if err := before(ctx, conn, a); err != nil {
			return err
		}
	}
	q, args, err := sqlx.Named(query+" RETURNING author_id, version, locked_by, locked_at", a)
	if err != nil {
		return fmt.Errorf("bind: %w", err)
	}
	if err := conn.QueryRowxContext(ctx, conn.Rebind(q), args...).Scan(&a.AuthorID, &a.Version, &a.LockedBy, &a.LockedAt); err != nil {
		return fmt.Errorf("write: %w", err)
	}

	if after != nil {
		if err := after(ctx, conn, a); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// validateParent は記事 selfID の親を parentID にできるかを確かめる。親は存在する、ゴミ箱にない固定ページに限り、
// selfID 自身と selfID の子孫（親をたどると selfID に着くページ）は親にできない。不正なら ErrInvalidParent
// （ErrInvalid を兼ねる）を返す。write のトランザクションの中で呼び、並行の付け替えで循環ができないようにする。
func validateParent(ctx context.Context, conn *sqlx.Conn, selfID, parentID string) error {
	var parent struct {
		Kind   Kind   `db:"kind"`
		Status Status `db:"status"`
	}
	err := conn.GetContext(ctx, &parent, `SELECT kind, status FROM articles WHERE id = ?`, parentID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %w: parent %q not found", ErrInvalid, ErrInvalidParent, parentID)
	}
	if err != nil {
		return fmt.Errorf("find parent: %w", err)
	}
	if parent.Kind != KindPage {
		return fmt.Errorf("%w: %w: parent %q is not a page (kind %q)", ErrInvalid, ErrInvalidParent, parentID, parent.Kind)
	}
	if parent.Status == StatusDeleted {
		return fmt.Errorf("%w: %w: parent %q is in the trash", ErrInvalid, ErrInvalidParent, parentID)
	}
	// parentID から親をたどり、selfID に着けば循環になる。UNION は同じ ID を2度たどらないため、
	// DB を直接編集して既に循環している階層でも止まる。
	var cycle bool
	err = conn.GetContext(ctx, &cycle, `WITH RECURSIVE ancestors(id) AS (
			SELECT ?
			UNION
			SELECT a.parent_id FROM articles a JOIN ancestors ON a.id = ancestors.id
			WHERE a.parent_id IS NOT NULL AND a.parent_id <> ''
		)
		SELECT EXISTS (SELECT 1 FROM ancestors WHERE id = ?)`, parentID, selfID)
	if err != nil {
		return fmt.Errorf("check parent cycle: %w", err)
	}
	if cycle {
		return fmt.Errorf("%w: %w: parent %q is a descendant of %q", ErrInvalid, ErrInvalidParent, parentID, selfID)
	}
	return nil
}

// detachChildrenForKindChange は固定ページ id を記事に変える前に、子ページを確かめる。ゴミ箱にない子ページがあれば
// ErrHasChildPages（ErrInvalid を兼ねる）を返し、ゴミ箱の子ページだけなら親から外す（戻したときに記事の下に入らない）。
func detachChildrenForKindChange(ctx context.Context, conn *sqlx.Conn, id string) error {
	var n int
	if err := conn.GetContext(ctx, &n, `SELECT COUNT(*) FROM articles WHERE parent_id = ? AND status <> ?`, id, StatusDeleted); err != nil {
		return fmt.Errorf("count child pages: %w", err)
	}
	if n > 0 {
		return fmt.Errorf("%w: %w: %d child page(s)", ErrInvalid, ErrHasChildPages, n)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE articles SET parent_id = NULL, version = version + 1 WHERE parent_id = ?`, id); err != nil {
		return fmt.Errorf("detach trashed child pages: %w", err)
	}
	return nil
}

// uniqueSlug は base が他の記事（論理削除済みを含む）と重複しなければそのまま、
// 重複すれば base-2, base-3, ... のうち最初の空きを返す。selfID の記事自身は重複とみなさない。
func uniqueSlug(ctx context.Context, conn *sqlx.Conn, base, selfID string) (string, error) {
	var taken []string
	err := conn.SelectContext(ctx, &taken, `SELECT slug FROM articles
		WHERE (slug = ? OR slug LIKE ? ESCAPE '\') AND id <> ?`, base, escapeLike(base)+"-%", selfID)
	if err != nil {
		return "", fmt.Errorf("find slugs: %w", err)
	}
	used := make(map[string]bool, len(taken))
	for _, t := range taken {
		used[t] = true
	}
	slug := base
	for n := 2; used[slug]; n++ {
		slug = base + "-" + strconv.Itoa(n)
	}
	return slug, nil
}

// GetByID は ID で記事を取得する。論理削除済みの記事も返す。存在しなければ ErrNotFound を返す。
func (s *Service) GetByID(id string) (*Article, error) {
	return s.getOne(`SELECT `+columns+` FROM articles WHERE id = ?`, id)
}

// GetByIDIn は GetByID と同じく記事を読むが、呼び出し側のトランザクション q（TxHook の conn など）の中で読む。
// 書き込む直前の保存済みの行を、同じトランザクションの中で確かめるときに使う。
func GetByIDIn(ctx context.Context, q sqlx.QueryerContext, id string) (*Article, error) {
	var a Article
	err := sqlx.GetContext(ctx, q, &a, `SELECT `+columns+` FROM articles WHERE id = ?`, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("article: get: %w", err)
	}
	return &a, nil
}

// GetBySlug はスラッグで記事を取得する。状態を問わず返すため、公開ページでは Status を確認すること。
// 存在しなければ ErrNotFound を返す。
func (s *Service) GetBySlug(slug string) (*Article, error) {
	return s.getOne(`SELECT `+columns+` FROM articles WHERE slug = ?`, slug)
}

func (s *Service) getOne(query string, arg string) (*Article, error) {
	var a Article
	err := s.db.Get(&a, query, arg)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("article: get: %w", err)
	}
	return &a, nil
}

// ReassignAuthor は fromUserID の記事・ページ（ゴミ箱を含む）の作成者と、fromUserID が残した版の履歴・内部コメント・
// 添付資料（ほかの人の記事に残したものも含む）を、1つの書き込みトランザクションで toUserID に移す。版の履歴・コメント・
// 添付資料は利用者の削除で連鎖して消える（ON DELETE CASCADE）ため、引き継いだ後に fromUserID を削除しても失わないよう
// すべて移す。記事の最終編集者と更新日時（ゴミ箱の保存期限の起点）は維持する。inTx（nil でもよい）は同じトランザクションの
// 中で最後に呼び、エラーを返せば何も移さない。
func (s *Service) ReassignAuthor(ctx context.Context, fromUserID, toUserID string, inTx TxHook) error {
	conn, err := s.db.Connx(ctx)
	if err != nil {
		return fmt.Errorf("article: reassign author: acquire conn: %w", err)
	}
	defer conn.Close()
	tx, err := database.BeginImmediate(ctx, conn)
	if err != nil {
		return fmt.Errorf("article: reassign author: begin: %w", err)
	}
	defer tx.Rollback()
	for _, q := range []string{
		`UPDATE articles SET author_id = ?, version = version + 1 WHERE author_id = ? AND author_id <> ?`,
		`UPDATE article_revisions SET author_id = ? WHERE author_id = ? AND author_id <> ?`,
		`UPDATE article_comments SET user_id = ? WHERE user_id = ? AND user_id <> ?`,
		`UPDATE attachments SET uploaded_by = ? WHERE uploaded_by = ? AND uploaded_by <> ?`,
	} {
		if _, err := conn.ExecContext(ctx, q, toUserID, fromUserID, toUserID); err != nil {
			return fmt.Errorf("article: reassign author: %w", err)
		}
	}
	if inTx != nil {
		if err := inTx(ctx, conn, s.now().UTC()); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("article: reassign author: commit: %w", err)
	}
	return nil
}

// SoftDelete は記事を論理削除 (status = 'deleted') する。予約中の記事の未来の公開日時は、Save と同じく消す。
// 削除済みの記事に対しても成功する。存在しなければ ErrNotFound を返す。
func (s *Service) SoftDelete(id string) error {
	now := s.now().UTC()
	res, err := s.db.Exec(`UPDATE articles SET status = ?, updated_at = ?, version = version + 1,
			published_at = CASE WHEN julianday(published_at) > julianday(?) THEN NULL ELSE published_at END
		WHERE id = ?`, StatusDeleted, now, now, id)
	if err != nil {
		return fmt.Errorf("article: soft delete: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("article: soft delete: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// PurgeResult は完全削除（HardDelete・EmptyTrash・PurgeExpiredTrash）の結果。
type PurgeResult struct {
	// IDs は完全削除した記事の ID。
	IDs []string
	// AttachmentFiles は削除した記事の添付資料の保存ファイル名（attachments.file_path）。DB の行は記事とともに
	// 消えるため、呼び出し側が添付資料の保存先からファイルを消す。
	AttachmentFiles []string
}

// RestoreFromTrash はゴミ箱の記事 id を下書きに戻す。公開日時は残すが、下書きのため読者には見えない。
// 存在しなければ ErrNotFound、ゴミ箱になければ ErrNotInTrash、同じ翻訳グループの同じ言語の記事が既にあれば
// ErrRestoreConflict を返す。
func (s *Service) RestoreFromTrash(id string) error {
	res, err := s.db.Exec(`UPDATE articles SET status = ?, updated_at = ?, version = version + 1 WHERE id = ? AND status = ?`,
		StatusDraft, s.now().UTC(), id, StatusDeleted)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return fmt.Errorf("article: restore: %w", ErrRestoreConflict)
		}
		return fmt.Errorf("article: restore: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("article: restore: %w", err)
	}
	if n == 0 {
		return s.trashState(id)
	}
	return nil
}

// trashState は記事 id がゴミ箱にない理由（ErrNotFound か ErrNotInTrash）を返す。
func (s *Service) trashState(id string) error {
	var st Status
	err := s.db.Get(&st, `SELECT status FROM articles WHERE id = ?`, id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("article: find status: %w", err)
	}
	if st != StatusDeleted {
		return ErrNotInTrash
	}
	return nil
}

// HardDelete はゴミ箱の記事 id を物理削除する。版の履歴・コメント・添付資料・埋め込み・閲覧数の行は外部キーの
// ON DELETE CASCADE で消え、この記事を翻訳元にしていた記事の source_article_id と、この固定ページを親にしていた
// 子ページの parent_id は NULL にする（子ページは最上位に移る）。
// 添付資料のファイルは消さないため、結果の AttachmentFiles を呼び出し側が消す。
// 存在しなければ ErrNotFound、ゴミ箱になければ ErrNotInTrash を返す（公開中の記事を誤って消さない）。
func (s *Service) HardDelete(id string) (PurgeResult, error) {
	res, err := s.purge(`id = ?`, id)
	if err != nil {
		return PurgeResult{}, fmt.Errorf("article: hard delete: %w", err)
	}
	if len(res.IDs) == 0 {
		if err := s.trashState(id); err != nil {
			return PurgeResult{}, err
		}
		return PurgeResult{}, ErrNotFound
	}
	return res, nil
}

// EmptyTrash はゴミ箱のすべての記事を HardDelete と同じく物理削除する。
func (s *Service) EmptyTrash() (PurgeResult, error) {
	res, err := s.purge(`1 = 1`)
	if err != nil {
		return PurgeResult{}, fmt.Errorf("article: empty trash: %w", err)
	}
	return res, nil
}

// EmptyTrashOf は ids の記事のうち、ゴミ箱にあるものを HardDelete と同じく1つの書き込みトランザクションで物理削除する
// （ゴミ箱に無い記事・無い記事は消さない）。ゴミ箱の画面に並べた記事だけを消すため、呼び出し側が並べた記事の ID を渡す。
func (s *Service) EmptyTrashOf(ids []string) (PurgeResult, error) {
	if len(ids) == 0 {
		return PurgeResult{}, nil
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return PurgeResult{}, fmt.Errorf("article: empty trash: %w", err)
	}
	res, err := s.purge(`id IN (SELECT value FROM json_each(?))`, string(raw))
	if err != nil {
		return PurgeResult{}, fmt.Errorf("article: empty trash: %w", err)
	}
	return res, nil
}

// PurgeExpiredTrash はゴミ箱に入れてから olderThan 以上たった記事を物理削除する。自動削除は TrashRetention を渡す。
func (s *Service) PurgeExpiredTrash(olderThan time.Duration) (PurgeResult, error) {
	return s.PurgeTrashBefore(s.now().UTC().Add(-olderThan))
}

// PurgeTrashBefore は cutoff 以前にゴミ箱に入れた記事を物理削除する。ゴミ箱に入れた日時は、ゴミ箱の記事の
// 更新日時（SoftDelete が更新する。ゴミ箱の記事を保存すると下書きに戻るため、ゴミ箱にある間は変わらない）で表す。更新日時が後から進んでも、削除が
// 遅れるだけで早まることはない。
func (s *Service) PurgeTrashBefore(cutoff time.Time) (PurgeResult, error) {
	res, err := s.purge(`julianday(updated_at) <= julianday(?)`, cutoff.UTC())
	if err != nil {
		return PurgeResult{}, fmt.Errorf("article: purge expired trash: %w", err)
	}
	return res, nil
}

// purge は、ゴミ箱の記事のうち cond（articles の列の WHERE 条件）に当てはまるものを1つの書き込みトランザクションで
// 物理削除する。
func (s *Service) purge(cond string, args ...any) (PurgeResult, error) {
	ctx := context.Background()
	conn, err := s.db.Connx(ctx)
	if err != nil {
		return PurgeResult{}, fmt.Errorf("acquire conn: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return PurgeResult{}, fmt.Errorf("begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	var res PurgeResult
	where := `status = ? AND (` + cond + `)`
	params := append([]any{StatusDeleted}, args...)
	if err := conn.SelectContext(ctx, &res.IDs, `SELECT id FROM articles WHERE `+where+` ORDER BY id`, params...); err != nil {
		return PurgeResult{}, fmt.Errorf("find trash: %w", err)
	}
	if len(res.IDs) == 0 {
		return PurgeResult{}, nil
	}
	sub := `SELECT id FROM articles WHERE ` + where
	if err := conn.SelectContext(ctx, &res.AttachmentFiles,
		`SELECT file_path FROM attachments WHERE article_id IN (`+sub+`) ORDER BY file_path`, params...); err != nil {
		return PurgeResult{}, fmt.Errorf("find attachments: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE articles SET source_article_id = NULL, version = version + 1
		WHERE source_article_id IN (`+sub+`)`, params...); err != nil {
		return PurgeResult{}, fmt.Errorf("detach translations: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE articles SET parent_id = NULL, version = version + 1
		WHERE parent_id IN (`+sub+`)`, params...); err != nil {
		return PurgeResult{}, fmt.Errorf("detach child pages: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM articles WHERE `+where, params...); err != nil {
		return PurgeResult{}, fmt.Errorf("delete: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return PurgeResult{}, fmt.Errorf("commit: %w", err)
	}
	committed = true
	return res, nil
}

// ListPublished は公開日時を迎えた公開記事（kind=post）の一覧を取得する。ページは時系列の一覧に含めない。
// 公開日時の新しい順に、offset 件を飛ばして最大 limit 件を返す。該当がなければ空スライスを返す。
func (s *Service) ListPublished(limit, offset int) ([]*Article, error) {
	if limit <= 0 || offset < 0 {
		return nil, fmt.Errorf("article: list published: invalid limit %d or offset %d", limit, offset)
	}
	articles := []*Article{}
	err := s.db.Select(&articles, `SELECT `+columns+` FROM articles a
		WHERE a.kind = ? AND `+VisibleCondition+`
		ORDER BY julianday(a.published_at) DESC, a.id
		LIMIT ? OFFSET ?`, KindPost, StatusPublished, s.now().UTC(), limit, offset)
	if err != nil {
		return nil, fmt.Errorf("article: list published: %w", err)
	}
	return articles, nil
}

// PageOrder は固定ページの並び順の ORDER BY 句（articles の別名 a）。同じ親の中で sort_order、タイトル、作成日時の順に
// 並べ、最後の id は同じ値どうしの順を決める。ListChildPages・ListVisiblePages と MCP の子ページの一覧が使う。
const PageOrder = `a.sort_order ASC, a.title ASC, julianday(a.created_at) ASC, a.id ASC`

// ListChildPages は parentID を親とする、now の時点で読者に見える固定ページ（VisibleCondition）を
// sort_order・タイトル・作成日時の順に返す。parentID が空なら最上位（親の無い）の固定ページを返す。
// 公開サイトのサイドバー・パンくずに使う。該当がなければ空スライスを返す。
func (s *Service) ListChildPages(ctx context.Context, parentID string, now time.Time) ([]*Article, error) {
	cond, args := `(a.parent_id IS NULL OR a.parent_id = '')`, []any(nil)
	if parentID = strings.TrimSpace(parentID); parentID != "" {
		cond, args = `a.parent_id = ?`, []any{parentID}
	}
	pages := []*Article{}
	err := s.db.SelectContext(ctx, &pages, `SELECT `+columns+` FROM articles a
		WHERE a.kind = ? AND `+cond+` AND `+VisibleCondition+`
		ORDER BY `+PageOrder, append(append([]any{KindPage}, args...), StatusPublished, now.UTC())...)
	if err != nil {
		return nil, fmt.Errorf("article: list child pages: %w", err)
	}
	return pages, nil
}

// ListVisiblePages は now の時点で読者に見えるすべての固定ページを、親子を問わず ListChildPages と同じ順に返す。
// 階層（木）は呼び出し側が ParentID で組み立てる。親が読者に見えない（下書き・ゴミ箱など）ページも含むため、
// 木にするときは親が結果に無いページの扱いを決めること。該当がなければ空スライスを返す。
func (s *Service) ListVisiblePages(ctx context.Context, now time.Time) ([]*Article, error) {
	pages := []*Article{}
	err := s.db.SelectContext(ctx, &pages, `SELECT `+columns+` FROM articles a
		WHERE a.kind = ? AND `+VisibleCondition+`
		ORDER BY `+PageOrder, KindPage, StatusPublished, now.UTC())
	if err != nil {
		return nil, fmt.Errorf("article: list visible pages: %w", err)
	}
	return pages, nil
}

// Translations は同一 translation_group_id を持つすべての言語の記事一覧を取得する（言語コード昇順）。
// 該当する記事がない場合は空スライスを返す。
func (s *Service) Translations(ctx context.Context, groupID string) ([]Article, error) {
	if strings.TrimSpace(groupID) == "" {
		return []Article{}, nil
	}
	var articles []Article
	err := s.db.SelectContext(ctx, &articles, `SELECT `+columns+` FROM articles
		WHERE translation_group_id = ?
		ORDER BY lang ASC, created_at ASC`, groupID)
	if err != nil {
		return nil, fmt.Errorf("article: list translations: %w", err)
	}
	if articles == nil {
		articles = []Article{}
	}
	return articles, nil
}

// Translation は特定の翻訳グループにおける指定言語の翻訳記事を1件取得する。
// 存在しない場合は ErrNotFound を返す。
func (s *Service) Translation(ctx context.Context, groupID string, lang string) (*Article, error) {
	if strings.TrimSpace(groupID) == "" || strings.TrimSpace(lang) == "" {
		return nil, ErrNotFound
	}
	var a Article
	err := s.db.GetContext(ctx, &a, `SELECT `+columns+` FROM articles
		WHERE translation_group_id = ? AND lang = ?
		LIMIT 1`, groupID, lang)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("article: get translation: %w", err)
	}
	return &a, nil
}

// MarkTranslationsOutdated は原文記事が更新された際に、同一グループ内の他の翻訳記事の is_outdated を 1 に更新する。
// exceptID で指定された記事（更新された原文記事自身）は対象外とする。
func (s *Service) MarkTranslationsOutdated(ctx context.Context, groupID string, exceptID string) error {
	return MarkTranslationsOutdatedIn(ctx, s.db, groupID, exceptID)
}

// MarkTranslationsOutdatedIn は MarkTranslationsOutdated と同じく印を付けるが、呼び出し側のトランザクション db（原文の保存に
// 渡す TxHook の conn）の中で行う。原文の保存と印が一体になり、保存の直後に要求が切れても印が立たないことは無い。
func MarkTranslationsOutdatedIn(ctx context.Context, db sqlx.ExecerContext, groupID string, exceptID string) error {
	if strings.TrimSpace(groupID) == "" {
		return nil
	}
	query := `UPDATE articles SET is_outdated = 1, version = version + 1 WHERE translation_group_id = ? AND id <> ? AND is_outdated = 0`
	if _, err := db.ExecContext(ctx, query, groupID, exceptID); err != nil {
		return fmt.Errorf("article: mark translations outdated: %w", err)
	}
	return nil
}

// SourceChanged は、原文 next を保存すると同じグループの翻訳に要更新の印を付けるか（日本語の原文のタイトルか本文が prev から
// 変わったか）を返す。管理画面・AI アプリ・公開サーバーの変更案・公開サーバーからの写しで、同じ規則を使う。
func SourceChanged(prev, next *Article) bool {
	return next.Lang == "ja" && next.TranslationGroupID != "" &&
		(prev.Title != next.Title || prev.ContentMarkdown != next.ContentMarkdown)
}

// ClearOutdated は翻訳が再確認・更新された際に is_outdated を 0 にリセットする。
// 記事が存在しない場合は ErrNotFound を返す。
func (s *Service) ClearOutdated(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE articles SET is_outdated = 0, version = version + 1 WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("article: clear outdated: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("article: clear outdated: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetCheckout は記事に PC の sorus で編集中の印（by が PC clientID の sorus で at から編集中）を付ける。
// clientID は必須とする。updated_at は変えない。記事が存在しない場合は ErrNotFound を返す。
func (s *Service) SetCheckout(ctx context.Context, id, by, clientID string, at time.Time) error {
	by = strings.TrimSpace(by)
	if by == "" {
		return fmt.Errorf("article: set checkout: %w: empty checked_out_by", ErrInvalid)
	}
	if strings.TrimSpace(clientID) == "" {
		return fmt.Errorf("article: set checkout: %w: empty checked_out_client", ErrInvalid)
	}
	return s.updateSyncState(ctx, "set checkout",
		`UPDATE articles SET checked_out_by = ?, checked_out_client = ?, checked_out_at = ? WHERE id = ?`,
		by, strings.TrimSpace(clientID), at.UTC(), id)
}

// ClearCheckout は記事の編集中の印を外す。記事が存在しない場合は ErrNotFound を返す。
func (s *Service) ClearCheckout(ctx context.Context, id string) error {
	return s.updateSyncState(ctx, "clear checkout",
		`UPDATE articles SET checked_out_by = '', checked_out_client = '', checked_out_at = NULL WHERE id = ?`, id)
}

// CheckoutState は記事の編集中の印（編集者の名前・PC の識別子・開始日時）だけを読む。印が無ければ by・client は空で at は nil。
// 記事が存在しない場合は ErrNotFound を返す。
func (s *Service) CheckoutState(ctx context.Context, id string) (by, client string, at *time.Time, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT checked_out_by, checked_out_client, checked_out_at FROM articles WHERE id = ?`, id).Scan(&by, &client, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil, ErrNotFound
	}
	if err != nil {
		return "", "", nil, fmt.Errorf("article: checkout state: %w", err)
	}
	return by, client, at, nil
}

// updateSyncState は同期状態の列を1件更新し、対象の記事が無ければ ErrNotFound を返す。
func (s *Service) updateSyncState(ctx context.Context, op, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("article: %s: %w", op, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("article: %s: %w", op, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// valid は st が articles.status に保存できる状態かを返す。仮想の値 StatusScheduled は含めない。
func (st Status) valid() bool {
	switch st {
	case StatusDraft, StatusReview, StatusPublished, StatusDeleted:
		return true
	}
	return false
}

// NormalizeSlug は normalizeSlug を公開したもの。インポーター等が記事・カテゴリのスラッグを
// 管理画面での保存と同じ規則で生成するために使う。
func NormalizeSlug(s string) string { return normalizeSlug(s) }

// normalizeSlug は s を URL 用のスラッグに変換する。
// 英字は小文字にし、日本語などの Unicode 文字・数字は残す。空白・"-"・"_" の連続は1つの "-" にし、
// その他の記号は除去する。有効な文字が残らなければ fallbackSlug を返す。
// NFD の結合文字（濁点など）が記号として落ちないよう、先に NFC へ正規化する。
func normalizeSlug(s string) string {
	var sb strings.Builder
	pendingDash := false
	for _, r := range strings.ToLower(norm.NFC.String(s)) {
		switch {
		case unicode.IsLetter(r) || unicode.IsNumber(r):
			if pendingDash && sb.Len() > 0 {
				sb.WriteByte('-')
			}
			pendingDash = false
			sb.WriteRune(r)
		case unicode.IsSpace(r) || r == '-' || r == '_':
			pendingDash = true
		}
	}
	if sb.Len() == 0 {
		return fallbackSlug
	}
	return sb.String()
}

// escapeLike は s を LIKE パターン中のリテラルとして扱えるようエスケープする（ESCAPE '\'）。
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// newID は crypto/rand による16バイトの乱数を hex で返す。
func newID() (string, error) {
	b := make([]byte, idBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate article id: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
