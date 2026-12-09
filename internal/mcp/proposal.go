package mcp

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/revision"
)

// 変更案（Proposal）は、AI アプリ（MCP）から読者に見えている（見える予定の・校閲中の）記事の文章や、既存の翻訳を
// 置き換えようとしたときに、記事を変えずに預かっておく案。AI アプリの自動承認では人が確かめたことを保証できないため、
// 案は sorus の編集画面で人が差分を確かめ、編集欄に反映してから普段どおり保存したときにだけ記事に入る（internal/server）。
// 下書きは読者に見えず版の履歴で戻せるため、cms_save_draft はそのまま保存する（案にしない）。
//
// 案は settings テーブルに記事ごとに1件だけ置く（キー ProposalKeyPrefix + 記事 ID、値は Proposal の JSON）。
// 案は AI アプリ（MCP）と、公開サーバーへの PC の SORUS の同期（internal/server）の2つの経路から届く。どちらも SaveProposalIn で
// 保存し、同じ人が同じ経路で出した前の案だけを置き換える（ほかの人や別の経路の確認待ちの案は黙って置き換えずに断る）。
// 案には公開前の本文が含まれるため、公開サイト・静的出力・公開サーバーとの同期・ログには出さない（settings は決まったキーだけを
// 読み書きする）。

// ProposalKeyPrefix は変更案を置く settings のキーの接頭辞。
const ProposalKeyPrefix = "article_proposal:"

// 変更案を出した経路（Proposal.Channel）。
const (
	// ProposalChannelMCP は AI アプリ（MCP）から出した案。
	ProposalChannelMCP = "mcp"
	// ProposalChannelSync は PC の SORUS から公開サーバーへの同期（submit_proposal など）で出した案。
	ProposalChannelSync = "sync"
)

// ErrProposalPending は、記事にほかの人か別の経路の確認待ちの変更案があるため、新しい案を保存しなかったことを示す。
var ErrProposalPending = errors.New("mcp: another pending proposal exists for the article")

// errProposalChanged は、変更案を反映するトランザクション中に案が置き換わったか消えたことを表す。
var errProposalChanged = errors.New("mcp: proposal changed or removed")

// ProposalExistsCond は記事（articles の別名 a）に有効な確認待ちの変更案があるかを判定する SQL の式。引数は ProposalKeyPrefix。
// 有効かの判定は parseProposal と同じ（JSON として読め、案の ID があり、記事 ID が一致する）。管理画面の一覧・件数と
// AI アプリ（MCP）の絞り込みで共通に使う。
const ProposalExistsCond = `EXISTS (
	SELECT 1 FROM settings st
	WHERE st.key = ? || a.id
	  AND CASE WHEN json_valid(st.value)
	    THEN COALESCE(json_extract(st.value, '$.id'), '') <> '' AND COALESCE(json_extract(st.value, '$.article_id'), '') = a.id
	    ELSE 0 END = 1
)`

// 変更案の種類。
const (
	// ProposalEdit は cms_save_draft による公開中・予約中・校閲待ちの記事のタイトル・本文・抜粋の変更。
	ProposalEdit = "edit"
	// ProposalTranslation は cms_create_translation による既存の翻訳の置き換え。
	ProposalTranslation = "translation"
	// ProposalTranslationSync は cms_sync_translation による原文に合わせた再翻訳。
	ProposalTranslationSync = "translation_sync"
)

// Proposal は記事 ArticleID への変更案。Changes には AI アプリが指定した項目のうち、案を作ったときの記事と
// 違っていたものだけを入れる。反映するときは、その時点の記事に Changes を重ねる（指定していない項目を
// 案を作ったときの古い値に戻さない）。
type Proposal struct {
	ID         string    `json:"id"`
	ArticleID  string    `json:"article_id"`
	Kind       string    `json:"kind"`
	ProposedBy string    `json:"proposed_by"`
	CreatedAt  time.Time `json:"created_at"`
	// SourceArticleID は翻訳の案で使った原文の記事 ID。
	SourceArticleID string `json:"source_article_id,omitempty"`
	// SourceBase は翻訳の案で訳した原文の印（SourceFingerprint）。案を作った後に原文が変わったかを、
	// 反映する前に sorus の画面で確かめるのに使う。
	SourceBase string `json:"source_base,omitempty"`
	// SourceLang は翻訳の案で訳した原文の言語。これが無い案は、言語を含めずに印を作っていた古い案
	// （原文の言語が変わったかを確かめられない）。
	SourceLang string          `json:"source_lang,omitempty"`
	Changes    ProposalChanges `json:"changes"`
	// Connection は案を出した AI 接続の名前（API トークンの名前か OAuth で許可したアプリの名前。分からなければ空）。
	Connection string `json:"connection,omitempty"`
	// Channel は案を出した経路（ProposalChannelMCP・ProposalChannelSync）。経路を記録していなかった旧版の案では空で、
	// どの経路の新しい案でも置き換えない。
	Channel string `json:"channel,omitempty"`
}

// IsTranslation は案が原文を訳した翻訳の案（cms_create_translation・cms_sync_translation）かを返す。
func (p *Proposal) IsTranslation() bool {
	return p.Kind == ProposalTranslation || p.Kind == ProposalTranslationSync
}

// SourceFingerprint は翻訳で訳す原文（記事 ID・言語・タイトル・本文）の印を返す。翻訳の案を作るときに訳した原文の印を残し、
// 反映する前に今の原文の印と比べる（同じ秒の変更も見分けられるよう、内容そのものから作る）。
func SourceFingerprint(src *article.Article) string {
	h := sha256.New()
	for _, v := range []string{src.ID, src.Lang, src.Title, src.ContentMarkdown} {
		h.Write([]byte(v))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ProposalChanges は変更案で変える項目。nil の項目は変えない。
type ProposalChanges struct {
	Title              *string       `json:"title,omitempty"`
	ContentMarkdown    *string       `json:"content_markdown,omitempty"`
	Excerpt            *string       `json:"excerpt,omitempty"`
	Slug               *string       `json:"slug,omitempty"`
	CategoryID         *int64        `json:"category_id,omitempty"`
	Kind               *article.Kind `json:"kind,omitempty"`
	Lang               *string       `json:"lang,omitempty"`
	TranslationGroupID *string       `json:"translation_group_id,omitempty"`
	SourceArticleID    *string       `json:"source_article_id,omitempty"`
	// FeaturedImage はアイキャッチ画像の URL（空文字なら外す）。cms_save_draft の featured_image_url。
	FeaturedImage *string `json:"featured_image_url,omitempty"`
}

// ReplacesContent は案が記事の文章（タイトル・本文・抜粋）を変えるかを返す。
func (c ProposalChanges) ReplacesContent() bool {
	return c.Title != nil || c.ContentMarkdown != nil || c.Excerpt != nil
}

// NonContentFields は案が含む、記事へ重ねない項目（Apply の対象外。スラッグ・カテゴリ・種類・言語・翻訳グループ・原文の記事）の
// 名前（MCP の引数名）を返す。ふつうの案には入らないが、古い案や外から置かれた案に入っていることがある。
func (c ProposalChanges) NonContentFields() []string {
	var out []string
	add := func(ok bool, name string) {
		if ok {
			out = append(out, name)
		}
	}
	add(c.Slug != nil, "slug")
	add(c.CategoryID != nil, "category_id")
	add(c.Kind != nil, "kind")
	add(c.Lang != nil, "lang")
	add(c.TranslationGroupID != nil, "translation_group_id")
	add(c.SourceArticleID != nil, "source_article_id")
	return out
}

// Empty は変える項目が1つも無いかを返す。
func (c ProposalChanges) Empty() bool {
	return !c.ReplacesContent() && c.Slug == nil && c.CategoryID == nil && c.Kind == nil &&
		c.Lang == nil && c.TranslationGroupID == nil && c.SourceArticleID == nil && c.FeaturedImage == nil
}

// Fields は変える項目の名前（MCP の引数名）を返す。
func (c ProposalChanges) Fields() []string {
	var out []string
	add := func(ok bool, name string) {
		if ok {
			out = append(out, name)
		}
	}
	add(c.Title != nil, "title")
	add(c.ContentMarkdown != nil, "content_markdown")
	add(c.Excerpt != nil, "excerpt")
	add(c.Slug != nil, "slug")
	add(c.CategoryID != nil, "category_id")
	add(c.Kind != nil, "kind")
	add(c.Lang != nil, "lang")
	add(c.TranslationGroupID != nil, "translation_group_id")
	add(c.SourceArticleID != nil, "source_article_id")
	add(c.FeaturedImage != nil, "featured_image_url")
	return out
}

// Apply は a に案を重ねた記事を返す（a は変えない）。重ねるのはタイトル・本文・抜粋・アイキャッチ画像の4項目だけで、
// カテゴリ・URL・種類・言語・翻訳グループ・原文の記事（CategoryID・Slug・Kind・Lang・TranslationGroupID・SourceArticleID）は、
// 案に入っていても公開中の記事へ反映しない（それらを変える案は作らない。古い案や外から置かれた案でも変わらない）。
func (c ProposalChanges) Apply(a article.Article) article.Article {
	if c.Title != nil {
		a.Title = *c.Title
	}
	if c.ContentMarkdown != nil {
		a.ContentMarkdown = *c.ContentMarkdown
	}
	if c.Excerpt != nil {
		a.Excerpt = *c.Excerpt
	}
	if c.FeaturedImage != nil {
		a.FeaturedImage = *c.FeaturedImage
	}
	return a
}

// parseProposal は settings の JSON から記事 articleID の変更案を読み込む。読めない・一致しない値は false。
func parseProposal(articleID, raw string) (*Proposal, bool) {
	var p Proposal
	if err := json.Unmarshal([]byte(raw), &p); err != nil || p.ID == "" || p.ArticleID != articleID {
		return nil, false
	}
	return &p, true
}

// LoadProposal は記事 articleID の変更案を返す。案が無ければ nil, nil を返す。
func LoadProposal(ctx context.Context, db sqlx.QueryerContext, articleID string) (*Proposal, error) {
	var raw string
	err := sqlx.GetContext(ctx, db, &raw, `SELECT value FROM settings WHERE key = ?`, ProposalKeyPrefix+articleID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("mcp: load proposal: %w", err)
	}
	p, ok := parseProposal(articleID, raw)
	if !ok {
		// 読めない値は案が無いものとして扱う（中身はログに出さない）。
		return nil, nil
	}
	return p, nil
}

// LoadProposals は記事 articleIDs の有効な確認待ちの変更案を、記事 ID ごとに1回のクエリで返す。案が無い記事と読めない値の記事は
// 含めない（LoadProposal と同じ扱い）。
func LoadProposals(ctx context.Context, db sqlx.QueryerContext, articleIDs []string) (map[string]*Proposal, error) {
	out := map[string]*Proposal{}
	if len(articleIDs) == 0 {
		return out, nil
	}
	keys := make([]string, 0, len(articleIDs))
	for _, id := range articleIDs {
		keys = append(keys, ProposalKeyPrefix+id)
	}
	query, args, err := sqlx.In(`SELECT key, value FROM settings WHERE key IN (?)`, keys)
	if err != nil {
		return nil, fmt.Errorf("mcp: load proposals: %w", err)
	}
	var rows []struct {
		Key   string `db:"key"`
		Value string `db:"value"`
	}
	if err := sqlx.SelectContext(ctx, db, &rows, query, args...); err != nil {
		return nil, fmt.Errorf("mcp: load proposals: %w", err)
	}
	for _, r := range rows {
		id := strings.TrimPrefix(r.Key, ProposalKeyPrefix)
		if p, ok := parseProposal(id, r.Value); ok {
			out[id] = p
		}
	}
	return out, nil
}

// ProposalRecord はゴミ箱にない記事に付いている確認待ちの変更案と、その記事の一覧に出す項目。
type ProposalRecord struct {
	ArticleID string
	Slug      string
	Title     string
	// Status は記事の画面に出す状態（予約中なら article.StatusScheduled。article.ViewStatus）。
	Status   article.Status
	Proposal *Proposal
}

// ListLiveProposals はゴミ箱にない記事に付いている有効な確認待ちの変更案を新しい順（同じ時刻なら記事 ID 順）に返す。now は記事の
// 状態（予約中か）を決める時刻。管理画面のダッシュボードと AI アプリ（MCP）の cms_list_proposals・cms_get_action_items で共通に使い、
// 同じ数を出す。
func ListLiveProposals(ctx context.Context, db sqlx.QueryerContext, now time.Time) ([]ProposalRecord, error) {
	var rows []struct {
		ID          string         `db:"id"`
		Slug        string         `db:"slug"`
		Title       string         `db:"title"`
		Status      article.Status `db:"status"`
		PublishedAt *time.Time     `db:"published_at"`
		Value       string         `db:"value"`
	}
	if err := sqlx.SelectContext(ctx, db, &rows, `SELECT a.id, a.slug, a.title, a.status, a.published_at, st.value
		FROM articles a JOIN settings st ON st.key = ? || a.id
		WHERE a.status <> ?`, ProposalKeyPrefix, article.StatusDeleted); err != nil {
		return nil, fmt.Errorf("mcp: list proposals: %w", err)
	}
	out := make([]ProposalRecord, 0, len(rows))
	for _, r := range rows {
		p, ok := parseProposal(r.ID, r.Value)
		if !ok {
			continue
		}
		out = append(out, ProposalRecord{
			ArticleID: r.ID, Slug: r.Slug, Title: r.Title, Proposal: p,
			Status: article.ViewStatus(&article.Article{Status: r.Status, PublishedAt: r.PublishedAt}, now),
		})
	}
	slices.SortStableFunc(out, func(a, b ProposalRecord) int {
		if c := b.Proposal.CreatedAt.Compare(a.Proposal.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ArticleID, b.ArticleID)
	})
	return out, nil
}

// attachPendingProposals は一覧 rows の各記事に確認待ちの変更案があるかを 1 回のクエリで調べて設定する。案の有無は公開前の
// 情報のため、執筆チーム（inTeam）の user にだけ返し、それ以外（読者）には調べずに false のままにする。
func (s *Server) attachPendingProposals(ctx context.Context, user *auth.User, rows []articleRow) error {
	if len(rows) == 0 || !inTeam(user) {
		return nil
	}
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	has, err := LoadProposals(ctx, s.db, ids)
	if err != nil {
		return err
	}
	for i := range rows {
		rows[i].HasPendingProposal = has[rows[i].ID] != nil
	}
	return nil
}

// resolveUserNames はユーザー ID 一覧の表示名をまとめて取得する（見つからない・空なら "不明"）。
func (s *Server) resolveUserNames(ctx context.Context, userIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(userIDs))
	unique := make([]string, 0, len(userIDs))
	for _, id := range userIDs {
		if id == "" {
			continue
		}
		if _, ok := out[id]; !ok {
			out[id] = "不明"
			unique = append(unique, id)
		}
	}
	if len(unique) == 0 {
		return out, nil
	}
	query, args, err := sqlx.In(`SELECT id, COALESCE(NULLIF(display_name, ''), username, '') AS name FROM users WHERE id IN (?)`, unique)
	if err != nil {
		return nil, fmt.Errorf("mcp: user names: %w", err)
	}
	var rows []struct {
		ID   string `db:"id"`
		Name string `db:"name"`
	}
	if err := s.db.SelectContext(ctx, &rows, s.db.Rebind(query), args...); err != nil {
		return nil, fmt.Errorf("mcp: user names: %w", err)
	}
	for _, r := range rows {
		if r.Name != "" {
			out[r.ID] = r.Name
		}
	}
	return out, nil
}

// DeleteProposal は記事 articleID の変更案が proposalID のときだけ消し、消したかを返す。確認した後に新しい案に
// 置き換わっていれば消さない（新しい案はもう一度確かめてもらう）。
func DeleteProposal(ctx context.Context, db sqlx.ExecerContext, articleID, proposalID string) (bool, error) {
	if proposalID == "" {
		return false, nil
	}
	res, err := db.ExecContext(ctx, `DELETE FROM settings WHERE key = ? AND json_extract(value, '$.id') = ?`,
		ProposalKeyPrefix+articleID, proposalID)
	if err != nil {
		return false, fmt.Errorf("mcp: delete proposal: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mcp: delete proposal: %w", err)
	}
	return n > 0, nil
}

// DeleteLiveProposal は DeleteProposal と同じく案を消すが、記事がゴミ箱に無いときだけ消す（ゴミ箱の記事の案は、記事を戻したときに
// 確かめられるよう残す）。消したかを返す。
func DeleteLiveProposal(ctx context.Context, db sqlx.ExecerContext, articleID, proposalID string) (bool, error) {
	if proposalID == "" {
		return false, nil
	}
	res, err := db.ExecContext(ctx, `DELETE FROM settings WHERE key = ? AND json_extract(value, '$.id') = ?
		AND EXISTS (SELECT 1 FROM articles WHERE id = ? AND status <> ?)`,
		ProposalKeyPrefix+articleID, proposalID, articleID, article.StatusDeleted)
	if err != nil {
		return false, fmt.Errorf("mcp: delete proposal: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mcp: delete proposal: %w", err)
	}
	return n > 0, nil
}

// CanDiscardProposal は user が記事 a の変更案 p を破棄できるかを返す。管理画面の1件の破棄（編集画面）・まとめての破棄
// （記事一覧）と AI アプリ（MCP）の cms_discard_proposal で共通の規則にする。編集者・管理者はすべての案を、執筆者は自分が出した案
// （どの経路でも）と、自分で保存できる記事（自分の下書き・校閲待ち。管理画面の requireArticleAccess と同じ）の案を破棄できる。
// ゴミ箱の記事の案は誰も破棄しない（記事を戻したときに確かめられるよう残す。DeleteLiveProposal）。読者は破棄できない。
func CanDiscardProposal(user *auth.User, a *article.Article, p *Proposal) bool {
	if user == nil || a == nil || p == nil || a.Status == article.StatusDeleted {
		return false
	}
	if user.HasRole(auth.RoleEditor) {
		return true
	}
	if !user.HasRole(auth.RoleWriter) {
		return false
	}
	if p.ProposedBy != "" && p.ProposedBy == user.ID {
		return true
	}
	return a.AuthorID == user.ID && (a.Status == article.StatusDraft || a.Status == article.StatusReview)
}

// SaveProposalIn は p を記事 p.ArticleID の変更案として tx の中で保存し、前の案を置き換えたかを返す。AI アプリ（MCP）と
// 同期（internal/server）で共通の保存規則で、案が無ければ置き、前の案があれば、出した人（ProposedBy）と経路（Channel）が
// どちらも同じときだけ置き換える。ほかの人の案・別の経路の案・経路の記録が無い旧版の案は置き換えずに ErrProposalPending を返す
// （確かめた後に届いた案も、条件付きの書き込みで置き換えない）。p.ID はここで決める。p.CreatedAt は呼び出し側がサーバーの時計で
// 決めて渡す（空なら保存しない）。
func SaveProposalIn(ctx context.Context, tx sqlx.ExtContext, p *Proposal) (replaced bool, err error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return false, fmt.Errorf("mcp: proposal id: %w", err)
	}
	p.ID = hex.EncodeToString(b)
	if p.CreatedAt.IsZero() {
		return false, errors.New("mcp: save proposal: created_at is required")
	}
	value, err := json.Marshal(p)
	if err != nil {
		return false, fmt.Errorf("mcp: encode proposal: %w", err)
	}
	key := ProposalKeyPrefix + p.ArticleID
	prev, err := LoadProposal(ctx, tx, p.ArticleID)
	if err != nil {
		return false, err
	}
	var res sql.Result
	switch {
	case prev == nil:
		res, err = tx.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(key) DO NOTHING`, key, string(value))
	case prev.ProposedBy == p.ProposedBy && prev.Channel != "" && prev.Channel == p.Channel:
		res, err = tx.ExecContext(ctx, `UPDATE settings SET value = ?, updated_at = CURRENT_TIMESTAMP
			WHERE key = ? AND json_extract(value, '$.id') = ?`, string(value), key, prev.ID)
	default:
		return false, ErrProposalPending
	}
	if err != nil {
		return false, fmt.Errorf("mcp: save proposal: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return false, fmt.Errorf("mcp: save proposal: %w", err)
	} else if n == 0 {
		return false, ErrProposalPending
	}
	return prev != nil, nil
}

// saveProposal は p を AI アプリ（MCP）の変更案として SaveProposalIn で保存し、前の案を置き換えたかを返す。
func saveProposal(ctx context.Context, db *sqlx.DB, p *Proposal) (replaced bool, err error) {
	p.Channel = ProposalChannelMCP
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("mcp: save proposal: %w", err)
	}
	defer tx.Rollback()
	if replaced, err = SaveProposalIn(ctx, tx, p); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("mcp: save proposal: %w", err)
	}
	return replaced, nil
}

// proposalSummary は MCP の結果に返す変更案の概要。本文などの中身は返さない。
type proposalSummary struct {
	ID            string    `json:"id"`
	Kind          string    `json:"kind"`
	ProposedBy    string    `json:"proposed_by"`
	CreatedAt     time.Time `json:"created_at"`
	ChangedFields []string  `json:"changed_fields"`
	// ReplacedPrevious は同じ記事の前の案を置き換えたか（stageProposal の結果だけ）。
	ReplacedPrevious bool `json:"replaced_previous,omitempty"`
	// ConfirmPath・ConfirmURL は人が差分を確かめる sorus の編集画面。管理画面の無い公開サーバー（PublicOnly）では空。
	ConfirmPath string `json:"confirm_path,omitempty"`
	ConfirmURL  string `json:"confirm_url,omitempty"`
}

// proposalAnchor は編集画面で変更案の確認を開く位置（templates/admin/article_edit.html）。
const proposalAnchor = "#article-proposal"

// summarize は p の概要を返す。
func (s *Server) summarize(ctx context.Context, p *Proposal) (*proposalSummary, error) {
	names, err := s.resolveUserNames(ctx, []string{p.ProposedBy})
	if err != nil {
		return nil, err
	}
	name := names[p.ProposedBy]
	if name == "" {
		name = "不明"
	}
	summary := &proposalSummary{
		ID: p.ID, Kind: p.Kind, ProposedBy: name, CreatedAt: p.CreatedAt, ChangedFields: p.Changes.Fields(),
	}
	if path, url := s.editLinks(p.ArticleID); path != "" {
		summary.ConfirmPath, summary.ConfirmURL = path+proposalAnchor, url+proposalAnchor
	}
	return summary, nil
}

// pendingProposal は記事 id の確認待ちの変更案の概要を返す。無ければ nil。
func (s *Server) pendingProposal(ctx context.Context, id string) (*proposalSummary, error) {
	p, err := LoadProposal(ctx, s.db, id)
	if err != nil || p == nil {
		return nil, err
	}
	return s.summarize(ctx, p)
}

// stageProposal は記事 a への変更 changes を、記事を変えずに変更案として預ける。他のユーザーが編集中なら預からない。
// ほかの人の案や、同期など別の経路の確認待ちの案があれば置き換えずに断る（SaveProposalIn）。
// 翻訳の案なら、訳した原文 src（AI に渡した時点の原文）とその印を残す。翻訳でなければ src は nil。
func (s *Server) stageProposal(ctx context.Context, user *auth.User, a *article.Article, kind string, src *article.Article, changes ProposalChanges) (*proposalSummary, error) {
	if err := s.checkNotLockedByOther(ctx, user, a.ID); err != nil {
		return nil, err
	}
	// 呼び出し側が読んだ後に PC の sorus で編集中になっていることがあるため、案を預ける直前に読み直して確かめる。
	if err := s.recheckNotCheckedOut(ctx, a.ID); err != nil {
		return nil, err
	}
	p := &Proposal{ArticleID: a.ID, Kind: kind, ProposedBy: user.ID, Changes: changes, Connection: connectionName(ctx),
		CreatedAt: s.now().UTC().Truncate(time.Second)}
	if src != nil {
		p.SourceArticleID, p.SourceBase, p.SourceLang = src.ID, SourceFingerprint(src), src.Lang
	}
	replaced, err := saveProposal(ctx, s.db, p)
	if errors.Is(err, ErrProposalPending) {
		return nil, toolErrorf("この記事には、ほかの人の、または PC の SORUS から同期で出した確認待ちの変更案があるため、この案は預かっていません。" +
			"編集者がその案を確かめて反映・破棄した後に、もう一度送ってください")
	}
	if err != nil {
		return nil, err
	}
	noteArticle(ctx, a.ID)
	summary, err := s.summarize(ctx, p)
	if err != nil {
		return nil, err
	}
	summary.ReplacedPrevious = replaced
	return summary, nil
}

// replacingLead は既存の翻訳を置き換える変更案（cms_create_translation・cms_sync_translation）の説明の書き出し。
const replacingLead = "既存の記事の内容を置き換える変更のため、記事はまだ変えていません。変更案として預かりました。"

// proposalMessage は変更案を預かったときに AI エージェントへ返す説明。lead はなぜ案にしたかの書き出し。
// 管理画面の無い公開サーバー（PublicOnly）では confirm_url を返さないため、PC の sorus の「届いた原稿」へ案内する。
// 管理者が cms_apply_proposal をオンにしていれば、利用者が確かめた上で AI アプリから反映できることも伝える（proposalReviewNote と同じ）。
func (s *Server) proposalMessage(ctx context.Context, lead string, p *proposalSummary) string {
	msg := lead + s.proposalReviewNote(s.applyProposalOffered(ctx))
	if p.ReplacedPrevious {
		msg += "この記事にあった、同じ人が AI アプリから出した前の変更案は、この案に置き換えました。"
	} else {
		msg += "同じ人が AI アプリから同じ記事に新しい案を送ると、この案は置き換わります。"
	}
	return msg
}

// applyProposalOffered は cms_apply_proposal（読者に見える状態を変える道具）を AI アプリに出しているかを返す。
func (s *Server) applyProposalOffered(ctx context.Context) bool {
	return offered(applyProposalTool, s.enabledReaderActions(ctx))
}

// 翻訳の変更案が訳した原文と、今の原文との関係（ProposalSource.Status）。
const (
	// ProposalSourceCurrent は案を作ったときから原文が変わっていないこと。
	ProposalSourceCurrent = "current"
	// ProposalSourceChanged は案を作った後に原文が変わった（または別の原文から作られた）こと。
	ProposalSourceChanged = "changed"
	// ProposalSourceUnknown はどの原文から作られたかを確かめられないこと（変わっていないとは扱わない）。
	ProposalSourceUnknown = "unknown"
)

// ProposalSource は翻訳の変更案が訳した原文と、今の原文との関係。
type ProposalSource struct {
	Status string
	// Note は変わった・確かめられない理由（利用者に見せる）。今の原文と同じなら空。
	Note string
	// SourceArticleID は案の原文の記事 ID（案に記録が無ければ、今の翻訳の原文）。
	SourceArticleID string
	// Source は今の原文の記事。読めなければ nil。
	Source *article.Article
	// Seen は今の原文の印（SourceFingerprint）。原文を読めなければ空。
	Seen string
}

// CheckProposalSource は翻訳の変更案 p が訳した原文と、記事 cur の今の原文とを比べる。管理画面の編集画面と AI アプリ（MCP）の
// cms_get_proposal・cms_apply_proposal で共通の判定。get は記事を ID で読む関数。記録が無い・原文が見つからない・読めないときは
// 確かめられない（ProposalSourceUnknown）とし、読めなかったときはその理由を err に返す（ps も返すので、呼び出し側は記録だけする）。
// 翻訳の案でなければ nil, nil を返す。
func CheckProposalSource(get func(id string) (*article.Article, error), p *Proposal, cur *article.Article) (ps *ProposalSource, err error) {
	if !p.IsTranslation() {
		return nil, nil
	}
	sourceID := p.SourceArticleID
	if sourceID == "" && cur.SourceArticleID.Valid {
		sourceID = cur.SourceArticleID.String
	}
	unknown := func(note string) *ProposalSource {
		return &ProposalSource{Status: ProposalSourceUnknown, Note: note, SourceArticleID: sourceID}
	}
	if p.SourceArticleID == "" {
		return unknown("この案がどの原文から作られたかの記録がありません"), nil
	}
	src, err := get(p.SourceArticleID)
	if errors.Is(err, article.ErrNotFound) {
		return unknown("原文の記事が見つかりません"), nil
	}
	if err != nil {
		return unknown("原文の記事を読み込めませんでした"), fmt.Errorf("mcp: load source of article %s: %w", cur.ID, err)
	}
	ps = &ProposalSource{Status: ProposalSourceCurrent, SourceArticleID: sourceID, Source: src, Seen: SourceFingerprint(src)}
	switch {
	case cur.SourceArticleID.Valid && cur.SourceArticleID.String != "" && cur.SourceArticleID.String != src.ID:
		ps.Status, ps.Note = ProposalSourceChanged, "この案は、今この翻訳の原文になっている記事とは別の記事「"+src.Title+"」から作られています"
	case p.SourceBase == "":
		ps.Status, ps.Note = ProposalSourceUnknown, "案を作ったときの原文の版の記録がありません"
	case p.SourceLang == "":
		// 言語を含めずに印を作っていた古い案。言語が変わったかを確かめられない。
		ps.Status, ps.Note = ProposalSourceUnknown, "案を作ったときの原文の言語の記録がありません"
	case p.SourceLang != src.Lang:
		ps.Status, ps.Note = ProposalSourceChanged, "この案を作った後に、原文「"+src.Title+"」の言語が変更されています（"+p.SourceLang+" → "+src.Lang+"）"
	case p.SourceBase != ps.Seen:
		ps.Status, ps.Note = ProposalSourceChanged, "この案を作った後に、原文「"+src.Title+"」が変更されています"
	}
	return ps, nil
}

// checkProposalSource は CheckProposalSource を記事のリポジトリで行い、原文を読めなかった理由はログに残す。
func (s *Server) checkProposalSource(p *Proposal, cur *article.Article) *ProposalSource {
	ps, err := CheckProposalSource(s.articles.GetByID, p, cur)
	if err != nil {
		s.logger.Printf("%v", err)
	}
	return ps
}

// applyProposalTool は変更案を AI アプリから反映する道具の名前（読者に見える状態を変える道具。既定でオフ）。
const applyProposalTool = "cms_apply_proposal"

// proposalTools は確認・対応が必要な項目と変更案の受信箱（一覧・詳細・破棄・反映）のツールを返す。
func (s *Server) proposalTools() []*tool {
	return []*tool{
		{
			info: toolInfo{
				Name:  "cms_get_action_items",
				Title: "対応が必要な項目の集計",
				Description: "管理画面ダッシュボードの「確認・対応が必要な項目」と同じ数え方の件数（下書き・校閲待ち・予約投稿・確認待ちの変更案・サイト反映待ちの有無）と、その合計（total_action_items）を返します。" +
					"件数はダッシュボードと同じく記事と固定ページを合わせて数え、日本語の記事がある英語の翻訳は日本語の記事にまとめて1件に数えます。" +
					"要更新の翻訳の数（outdated_translation_count）は参考に返しますが、合計には含めません。サイト反映待ち（publish_pending）は、ダッシュボードと同じく管理者の接続にだけ返します（ほかは常に false）。" +
					"次に何を対応すべきかを素早く把握したいときに使ってください。執筆者・編集者・管理者が使えます。",
				InputSchema: objectSchema(map[string]any{}),
				Annotations: &toolAnnotations{Title: "対応が必要な項目の集計", ReadOnlyHint: true, IdempotentHint: true},
			},
			run: s.toolGetActionItems,
		},
		{
			info: toolInfo{
				Name:  "cms_list_proposals",
				Title: "確認待ちの変更案一覧",
				Description: "確認待ちの変更案（AI アプリの提案や PC からの同期提案）を新しい順にページング付きで一覧します。ゴミ箱の記事の案は含めません。" +
					"対象記事の ID・スラッグ・タイトル・状態・変更案の ID（proposal_id）・提案の種類・提案者・経路（channel）・接続名・変更項目（changed_fields）・作成日時・確認 URL（confirm_url）を返します。" +
					"差分や変更案の全文は cms_get_proposal で取得してください。執筆者・編集者・管理者が使えます。",
				InputSchema: objectSchema(map[string]any{
					"limit":  integerProp(fmt.Sprintf("返す件数（既定 %d、最大 %d）", defaultListLimit, maxListLimit), 1, maxListLimit),
					"offset": integerProp("先頭から飛ばす件数（ページング用）", 0, 0),
				}),
				Annotations: &toolAnnotations{Title: "確認待ちの変更案一覧", ReadOnlyHint: true, IdempotentHint: true},
			},
			run: s.toolListProposals,
		},
		{
			info: toolInfo{
				Name:  "cms_get_proposal",
				Title: "変更案の詳細取得",
				Description: "指定した記事の確認待ちの変更案と現在の記事内容を合わせて取得します。" +
					"変更案の ID（proposal_id）・タイトル・本文・抜粋・アイキャッチ画像と、現在の記事のタイトル・本文・抜粋、翻訳案の場合は原文記事の状態（source_status: current/changed/unknown）を返すため、差分の要約や比較に使えます。" +
					"ゴミ箱の記事の案は扱えません（記事を戻してから確かめます）。執筆者・編集者・管理者が使えます。",
				InputSchema: objectSchema(map[string]any{
					"article_id": stringProp("記事の ID"),
				}, "article_id"),
				Annotations: &toolAnnotations{Title: "変更案の詳細取得", ReadOnlyHint: true, IdempotentHint: true},
			},
			run: s.toolGetProposal,
		},
		{
			info: toolInfo{
				Name:  "cms_discard_proposal",
				Title: "変更案の破棄",
				Description: "記事の確認待ちの変更案を破棄します（記事本文・状態・公開内容は変更しません）。" +
					"cms_get_proposal か cms_list_proposals で確かめた案の proposal_id を必ず指定してください。その案が新しい案に置き換わっていたら破棄しません。" +
					"編集者・管理者はすべての変更案を、執筆者は自分が出した変更案と、自分の下書き・校閲待ちの記事の変更案を破棄できます（管理画面と同じ規則）。ゴミ箱の記事の案は破棄できません。",
				InputSchema: objectSchema(map[string]any{
					"article_id":  stringProp("変更案を破棄する記事の ID"),
					"proposal_id": stringProp("確認した変更案の ID（最新の案と一致するときだけ破棄）"),
				}, "article_id", "proposal_id"),
				Annotations: &toolAnnotations{Title: "変更案の破棄", DestructiveHint: true},
			},
			run: s.toolDiscardProposal,
		},
		{
			info: toolInfo{
				Name:  applyProposalTool,
				Title: "変更案の反映",
				Description: "記事の確認待ちの変更案（タイトル・本文・抜粋・アイキャッチ画像）を記事へ反映し、変更案を削除します。利用者が差分を確かめて反映を頼んだときに使ってください。" +
					"cms_get_proposal で確かめた案の proposal_id を必ず指定してください。その案が新しい案に置き換わっていたら反映しません。" +
					"記事の状態（published・scheduled・review・draft）やスラッグ・カテゴリは維持し、公開中の記事を反映したときは静的サイト反映待ちとして更新され、リビジョン履歴も記録されます。" +
					"スラッグ・カテゴリ・種類・言語など文章以外の項目を含む案は反映せずに断ります（SORUS の編集画面で人が確かめてください）。ゴミ箱の記事の案は反映できません。" +
					"編集者・管理者のみ実行できます。" + readerActionNote,
				InputSchema: objectSchema(map[string]any{
					"article_id":  stringProp("変更案を反映する記事の ID"),
					"proposal_id": stringProp("確認した変更案の ID（最新の案と一致するときだけ反映）"),
				}, "article_id", "proposal_id"),
				Annotations: &toolAnnotations{Title: "変更案の反映"},
			},
			run: s.toolApplyProposal,
		},
	}
}

type actionItemsResult struct {
	DraftCount           int `json:"draft_count"`
	ReviewCount          int `json:"review_count"`
	ScheduledCount       int `json:"scheduled_count"`
	PendingProposalCount int `json:"pending_proposal_count"`
	// OutdatedTranslationCount は要更新の翻訳の数（参考。ダッシュボードの項目に無いため TotalActionItems に含めない）。
	OutdatedTranslationCount int `json:"outdated_translation_count"`
	// PublishPending は静的サイトへの未反映の変更があるか。ダッシュボードと同じく管理者にだけ返す。
	PublishPending   bool `json:"publish_pending"`
	TotalActionItems int  `json:"total_action_items"`
}

// toolGetActionItems はダッシュボード（internal/server の handleDashboard）の「確認・対応が必要な項目」と同じ数え方で件数を返す。
// 下書き・校閲待ち・予約投稿は記事と固定ページを合わせ、日本語の記事にまとめる英語の翻訳を除いて数える
// （article.FoldedTranslationCondition。管理画面の countByStatus と同じ）。
func (s *Server) toolGetActionItems(ctx context.Context, user *auth.User, raw json.RawMessage) (any, error) {
	if err := teamOnly(user, "確認・対応が必要な項目を見る権限がありません（執筆者・編集者・管理者のみ）"); err != nil {
		return nil, err
	}
	var args struct{}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	now := s.now().UTC()
	var statusRows []struct {
		Status article.Status `db:"status"`
		Count  int            `db:"n"`
	}
	err := s.db.SelectContext(ctx, &statusRows, `SELECT CASE WHEN `+article.ScheduledCondition+` THEN ? ELSE a.status END AS status, COUNT(*) AS n
		FROM articles a
		WHERE a.status IN (?, ?, ?) AND NOT (`+article.FoldedTranslationCondition+`)
		GROUP BY 1`,
		article.StatusPublished, now, article.StatusScheduled, article.StatusDraft, article.StatusReview, article.StatusPublished)
	if err != nil {
		return nil, fmt.Errorf("mcp: count action item statuses: %w", err)
	}
	var res actionItemsResult
	for _, r := range statusRows {
		switch r.Status {
		case article.StatusDraft:
			res.DraftCount = r.Count
		case article.StatusReview:
			res.ReviewCount = r.Count
		case article.StatusScheduled:
			res.ScheduledCount = r.Count
		}
	}
	if err := s.db.GetContext(ctx, &res.OutdatedTranslationCount,
		`SELECT COUNT(*) FROM articles WHERE status <> ? AND is_outdated = 1`, article.StatusDeleted); err != nil {
		return nil, fmt.Errorf("mcp: count outdated translations: %w", err)
	}
	proposals, err := ListLiveProposals(ctx, s.db, now)
	if err != nil {
		return nil, err
	}
	res.PendingProposalCount = len(proposals)
	if user.HasRole(auth.RoleAdmin) && !s.cfg.PublicOnly && s.cfg.PublishPending != nil {
		if res.PublishPending, err = s.cfg.PublishPending(ctx); err != nil {
			return nil, err
		}
	}
	res.TotalActionItems = res.DraftCount + res.ReviewCount + res.ScheduledCount + res.PendingProposalCount
	if res.PublishPending {
		res.TotalActionItems++
	}
	return res, nil
}

type listProposalsArgs struct {
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

type proposalListItem struct {
	ArticleID     string         `json:"article_id"`
	ProposalID    string         `json:"proposal_id"`
	Slug          string         `json:"slug"`
	Title         string         `json:"title"`
	ArticleStatus article.Status `json:"article_status"`
	Kind          string         `json:"kind"`
	ProposedBy    string         `json:"proposed_by"`
	Channel       string         `json:"channel"`
	Connection    string         `json:"connection"`
	ChangedFields []string       `json:"changed_fields"`
	CreatedAt     time.Time      `json:"created_at"`
	ConfirmURL    string         `json:"confirm_url,omitempty"`
}

type listProposalsResult struct {
	Proposals  []proposalListItem `json:"proposals"`
	Total      int                `json:"total"`
	Limit      int                `json:"limit"`
	Offset     int                `json:"offset"`
	NextOffset *int               `json:"next_offset,omitempty"`
}

func (s *Server) toolListProposals(ctx context.Context, user *auth.User, raw json.RawMessage) (any, error) {
	if err := teamOnly(user, "確認待ちの変更案を一覧する権限がありません（執筆者・編集者・管理者のみ）"); err != nil {
		return nil, err
	}
	var args listProposalsArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.Limit == 0 {
		args.Limit = defaultListLimit
	}
	if args.Limit < 1 || args.Limit > maxListLimit || args.Offset < 0 {
		return nil, toolErrorf("limit は 1〜%d、offset は 0 以上で指定してください", maxListLimit)
	}
	records, err := ListLiveProposals(ctx, s.db, s.now())
	if err != nil {
		return nil, err
	}
	total := len(records)
	res := listProposalsResult{
		Proposals: []proposalListItem{},
		Total:     total,
		Limit:     args.Limit,
		Offset:    args.Offset,
	}
	if args.Offset >= total {
		return res, nil
	}
	end := min(args.Offset+args.Limit, total)
	page := records[args.Offset:end]
	userIDs := make([]string, len(page))
	for i, rec := range page {
		userIDs[i] = rec.Proposal.ProposedBy
	}
	names, err := s.resolveUserNames(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	for _, rec := range page {
		p := rec.Proposal
		author := names[p.ProposedBy]
		if author == "" {
			author = "不明"
		}
		var confirmURL string
		if _, url := s.editLinks(rec.ArticleID); url != "" {
			confirmURL = url + proposalAnchor
		}
		changedFields := p.Changes.Fields()
		if changedFields == nil {
			changedFields = []string{}
		}
		res.Proposals = append(res.Proposals, proposalListItem{
			ArticleID:     rec.ArticleID,
			ProposalID:    p.ID,
			Slug:          rec.Slug,
			Title:         rec.Title,
			ArticleStatus: rec.Status,
			Kind:          p.Kind,
			ProposedBy:    author,
			Channel:       p.Channel,
			Connection:    p.Connection,
			ChangedFields: changedFields,
			CreatedAt:     p.CreatedAt,
			ConfirmURL:    confirmURL,
		})
	}
	if next := args.Offset + len(res.Proposals); next < total {
		res.NextOffset = &next
	}
	return res, nil
}

type getProposalArgs struct {
	ArticleID string `json:"article_id"`
}

type getProposalResult struct {
	ArticleID                string         `json:"article_id"`
	ArticleStatus            article.Status `json:"article_status"`
	ProposalID               string         `json:"proposal_id"`
	Kind                     string         `json:"kind"`
	ProposedBy               string         `json:"proposed_by"`
	Channel                  string         `json:"channel"`
	Connection               string         `json:"connection,omitempty"`
	CreatedAt                time.Time      `json:"created_at"`
	ChangedFields            []string       `json:"changed_fields"`
	ProposedTitle            *string        `json:"proposed_title,omitempty"`
	ProposedContentMarkdown  *string        `json:"proposed_content_markdown,omitempty"`
	ProposedExcerpt          *string        `json:"proposed_excerpt,omitempty"`
	ProposedFeaturedImageURL *string        `json:"proposed_featured_image_url,omitempty"`
	CurrentTitle             string         `json:"current_title"`
	CurrentContentMarkdown   string         `json:"current_content_markdown"`
	CurrentExcerpt           string         `json:"current_excerpt"`
	CurrentFeaturedImageURL  string         `json:"current_featured_image_url,omitempty"`
	SourceArticleID          string         `json:"source_article_id,omitempty"`
	SourceStatus             string         `json:"source_status,omitempty"`
	SourceNote               string         `json:"source_note,omitempty"`
	ConfirmURL               string         `json:"confirm_url,omitempty"`
}

// errTrashedProposal は、ゴミ箱の記事の変更案を扱おうとしたときに返す案内。ゴミ箱の記事の案は、記事を戻したときに確かめられるよう
// 残す（DeleteLiveProposal・cms_list_proposals・管理画面のまとめての破棄と同じ扱い）。
func errTrashedProposal(action string) error {
	return toolErrorf("ゴミ箱の記事の変更案は%sできません。記事をゴミ箱から戻してから確かめてください", action)
}

func (s *Server) toolGetProposal(ctx context.Context, user *auth.User, raw json.RawMessage) (any, error) {
	if err := teamOnly(user, "変更案の内容を見る権限がありません（執筆者・編集者・管理者のみ）"); err != nil {
		return nil, err
	}
	var args getProposalArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(args.ArticleID)
	if id == "" {
		return nil, toolErrorf("article_id を指定してください")
	}
	a, err := s.loadArticle(user, id, "")
	if err != nil {
		return nil, err
	}
	if a.Status == article.StatusDeleted {
		return nil, errTrashedProposal("表示")
	}
	p, err := LoadProposal(ctx, s.db, a.ID)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, toolErrorf("記事 %q に確認待ちの変更案はありません", a.ID)
	}
	names, err := s.resolveUserNames(ctx, []string{p.ProposedBy})
	if err != nil {
		return nil, err
	}
	author := names[p.ProposedBy]
	if author == "" {
		author = "不明"
	}
	changedFields := p.Changes.Fields()
	if changedFields == nil {
		changedFields = []string{}
	}
	res := getProposalResult{
		ArticleID:                a.ID,
		ArticleStatus:            article.ViewStatus(a, s.now()),
		ProposalID:               p.ID,
		Kind:                     p.Kind,
		ProposedBy:               author,
		Channel:                  p.Channel,
		Connection:               p.Connection,
		CreatedAt:                p.CreatedAt,
		ChangedFields:            changedFields,
		ProposedTitle:            p.Changes.Title,
		ProposedContentMarkdown:  p.Changes.ContentMarkdown,
		ProposedExcerpt:          p.Changes.Excerpt,
		ProposedFeaturedImageURL: p.Changes.FeaturedImage,
		CurrentTitle:             a.Title,
		CurrentContentMarkdown:   a.ContentMarkdown,
		CurrentExcerpt:           a.Excerpt,
		CurrentFeaturedImageURL:  a.FeaturedImage,
	}
	if ps := s.checkProposalSource(p, a); ps != nil {
		res.SourceArticleID = ps.SourceArticleID
		res.SourceStatus = ps.Status
		res.SourceNote = ps.Note
	} else if a.SourceArticleID.Valid {
		res.SourceArticleID = a.SourceArticleID.String
	}
	if _, url := s.editLinks(a.ID); url != "" {
		res.ConfirmURL = url + proposalAnchor
	}
	return res, nil
}

type proposalActionArgs struct {
	ArticleID  string `json:"article_id"`
	ProposalID string `json:"proposal_id"`
}

// readProposalActionArgs は cms_discard_proposal・cms_apply_proposal の引数を読む。どちらも確かめた案を proposal_id で
// 指定させ、確かめていない新しい案を破棄・反映しない。
func readProposalActionArgs(raw json.RawMessage) (articleID, proposalID string, err error) {
	var args proposalActionArgs
	if err := decodeArgs(raw, &args); err != nil {
		return "", "", err
	}
	articleID = strings.TrimSpace(args.ArticleID)
	if articleID == "" {
		return "", "", toolErrorf("article_id を指定してください")
	}
	proposalID = strings.TrimSpace(args.ProposalID)
	if proposalID == "" {
		return "", "", toolErrorf("proposal_id を指定してください（cms_get_proposal か cms_list_proposals で確かめた変更案の ID）")
	}
	return articleID, proposalID, nil
}

// errStaleProposal は、確かめた案（proposal_id）が今の案と違うときに返す案内。
func errStaleProposal(wantID string) error {
	return toolErrorf("指定された変更案（proposal_id: %s）は、新しい案に置き換わったか、すでに破棄されています。cms_get_proposal で最新の案を確認してください", wantID)
}

type discardProposalResult struct {
	ArticleID  string `json:"article_id"`
	ProposalID string `json:"proposal_id"`
	Message    string `json:"message"`
}

func (s *Server) toolDiscardProposal(ctx context.Context, user *auth.User, raw json.RawMessage) (any, error) {
	if err := teamOnly(user, "変更案を破棄する権限がありません"); err != nil {
		return nil, err
	}
	id, wantID, err := readProposalActionArgs(raw)
	if err != nil {
		return nil, err
	}
	a, err := s.loadArticle(user, id, "")
	if err != nil {
		return nil, err
	}
	if a.Status == article.StatusDeleted {
		return nil, errTrashedProposal("破棄")
	}
	release, err := s.lockForWrite(ctx, user, a.ID)
	if err != nil {
		return nil, err
	}
	defer release(false)

	// ロックを取る前に読んだ後で、ゴミ箱に移された・作成者が変わったことがあるため読み直す。
	if a, err = s.loadArticle(user, id, ""); err != nil {
		return nil, err
	}
	if a.Status == article.StatusDeleted {
		return nil, errTrashedProposal("破棄")
	}
	p, err := LoadProposal(ctx, s.db, a.ID)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, toolErrorf("記事 %q に確認待ちの変更案はありません", a.ID)
	}
	if !CanDiscardProposal(user, a, p) {
		return nil, toolErrorf("この変更案を破棄する権限がありません。執筆者が破棄できるのは、自分が出した変更案と、自分の下書き・校閲待ちの記事の変更案だけです（ほかは編集者・管理者が破棄します）")
	}
	if p.ID != wantID {
		return nil, errStaleProposal(wantID)
	}
	ok, err := DeleteLiveProposal(ctx, s.db, a.ID, p.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, toolErrorf("変更案が更新または破棄されたため処理できませんでした。cms_get_proposal で最新の案を確認してください")
	}
	noteArticle(ctx, a.ID)
	return discardProposalResult{
		ArticleID:  a.ID,
		ProposalID: p.ID,
		Message:    "変更案を破棄しました（記事の内容は変わっていません）",
	}, nil
}

type applyProposalResult struct {
	Article       articleRow `json:"article"`
	ProposalID    string     `json:"proposal_id"`
	AppliedKind   string     `json:"applied_kind"`
	SourceWarning string     `json:"source_warning,omitempty"`
	EditPath      string     `json:"edit_path,omitempty"`
	EditURL       string     `json:"edit_url,omitempty"`
	Message       string     `json:"message"`
}

func applyProposalComment(ctx context.Context, p *Proposal) string {
	comment := "変更案を反映"
	if p.Connection != "" {
		comment += "（提案: " + p.Connection + "）"
	}
	return comment + via(ctx)
}

func (s *Server) toolApplyProposal(ctx context.Context, user *auth.User, raw json.RawMessage) (any, error) {
	if err := publisherOnly(user, "変更案を記事に反映する権限がありません（編集者・管理者のみ）"); err != nil {
		return nil, err
	}
	id, wantID, err := readProposalActionArgs(raw)
	if err != nil {
		return nil, err
	}
	a, err := s.loadArticle(user, id, "")
	if err != nil {
		return nil, err
	}
	if a.Status == article.StatusDeleted {
		return nil, toolErrorf("ゴミ箱の記事には変更案を反映できません")
	}
	release, err := s.lockForWrite(ctx, user, a.ID)
	if err != nil {
		return nil, err
	}
	defer release(false)

	a, err = s.loadArticle(user, id, "")
	if err != nil {
		return nil, err
	}
	if a.Status == article.StatusDeleted {
		return nil, toolErrorf("ゴミ箱の記事には変更案を反映できません")
	}
	p, err := LoadProposal(ctx, s.db, a.ID)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, toolErrorf("記事 %q に確認待ちの変更案はありません", a.ID)
	}
	if p.ID != wantID {
		return nil, errStaleProposal(wantID)
	}
	// 文章以外の項目（スラッグ・カテゴリなど）は Apply で重ねないため、黙って落とさずに断り、人が編集画面で確かめるよう案内する。
	if fields := p.Changes.NonContentFields(); len(fields) > 0 {
		_, url := s.editLinks(a.ID)
		return nil, toolErrorf("この変更案には、AI アプリから反映できない項目（%s）が含まれているため、反映しませんでした。"+
			"反映できるのはタイトル・本文・抜粋・アイキャッチ画像だけです。利用者に、SORUS の編集画面（%s）で差分を確かめてもらってください",
			strings.Join(fields, "・"), url+proposalAnchor)
	}

	before := *a
	next := p.Changes.Apply(*a)
	if p.Changes.Title != nil {
		title, err := validateTitle(next.Title)
		if err != nil {
			return nil, err
		}
		next.Title = title
	}
	if p.Changes.ContentMarkdown != nil {
		next.ContentMarkdown = normalizeNewlines(next.ContentMarkdown)
	}
	if p.Changes.Excerpt != nil {
		next.Excerpt = normalizeExcerpt(next.Excerpt)
	}
	if p.Changes.FeaturedImage != nil {
		next.FeaturedImage = strings.TrimSpace(next.FeaturedImage)
		if next.FeaturedImage != before.FeaturedImage {
			if err := s.checkFeaturedImage(ctx, next.FeaturedImage); err != nil {
				return nil, err
			}
		}
	}
	next.LastEditedBy = user.ID

	var sourceWarning string
	ps := s.checkProposalSource(p, &before)
	switch {
	case ps != nil && ps.Status != ProposalSourceCurrent:
		next.IsOutdated = true
		sourceWarning = ps.Note
	case p.IsTranslation():
		next.IsOutdated = false
	case before.Title != next.Title || before.ContentMarkdown != next.ContentMarkdown:
		next.IsOutdated = false
	}

	inTx := func(txCtx context.Context, conn *sqlx.Conn, now time.Time) error {
		ok, err := DeleteLiveProposal(txCtx, conn, before.ID, p.ID)
		if err != nil {
			return err
		}
		if !ok {
			return errProposalChanged
		}
		if _, _, err := revision.SnapshotIn(txCtx, conn, now, &before, user.ID, "変更案を反映する前の版"); err != nil {
			return err
		}
		if _, err := revision.RecordIn(txCtx, conn, now, &next, user.ID, applyProposalComment(ctx, p)); err != nil {
			return err
		}
		if article.SourceChanged(&before, &next) {
			return article.MarkTranslationsOutdatedIn(txCtx, conn, next.TranslationGroupID, next.ID)
		}
		return nil
	}

	if err := s.saveArticleIfUnchanged(&next, &before, inTx, "変更案を反映"); err != nil {
		if errors.Is(err, errProposalChanged) {
			return nil, toolErrorf("変更案が更新または破棄されたため反映しませんでした。cms_get_proposal で最新の案を確認してください")
		}
		return nil, err
	}
	s.changed(ctx, next.ID)
	if article.ViewStatus(&next, s.now()) == article.StatusPublished && s.cfg.OnArticlePublished != nil {
		s.cfg.OnArticlePublished()
	}

	row, err := s.articleRowByID(ctx, user, next.ID)
	if err != nil {
		return nil, err
	}
	editPath, editURL := s.editLinks(next.ID)
	msg := "変更案を記事に反映しました"
	if sourceWarning != "" {
		msg += "（注意: " + sourceWarning + "）"
	}
	return applyProposalResult{
		Article:       row,
		ProposalID:    p.ID,
		AppliedKind:   p.Kind,
		SourceWarning: sourceWarning,
		EditPath:      editPath,
		EditURL:       editURL,
		Message:       msg,
	}, nil
}
