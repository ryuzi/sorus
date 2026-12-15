package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/lock"
	"sorus/internal/mcp"
)

// AI アプリ（MCP）から既存の記事の内容を置き換えようとすると、記事は変えずに変更案（mcp.Proposal）として預かる。
// 編集画面では、その案と今の保存内容との差分（誰がいつ保存した内容を、誰の案でどう変えるか）を見せ、
// 「編集欄に反映」で編集欄に入れたあと、いつもの保存ボタンで保存したときにだけ記事に入る。保存のときは、
// 確かめた案がまだ同じ案か（proposal_id）、確かめたときから記事が変わっていないか（proposal_base）を確かめ、
// どちらかが違えば保存せずにもう一度確かめてもらう（新しい案は消さない）。
//
// 翻訳の案は、訳した原文の印（mcp.Proposal.SourceBase）を今の原文と比べる。案を作った後に原文が変わっていたら、
// または確かめられなければ（記録が無い・原文が見つからない・読めない）、反映する前に警告し、反映するかは利用者に任せる。
// 反映して保存しても要更新の印は外さない（古い原文の翻訳を最新として扱わない）。差分を出したときから原文が変わったら
// （proposal_source）、保存せずにもう一度確かめてもらう。

const (
	// proposalIDField・proposalBaseField は、編集欄に反映した変更案と、そのときの記事の内容の印を保存のフォームで送る欄。
	proposalIDField   = "proposal_id"
	proposalBaseField = "proposal_base"
	// proposalSourceField は、差分を出したときの今の原文の印（翻訳の案だけ。原文を確かめられなければ空）を送る欄。
	proposalSourceField = "proposal_source"
	// unknownSaver は変更案を出した人が分からないときに出す名前（推測しない）。保存した人が不明のときは SavedBy を空にする。
	unknownSaver = "不明"
)

func init() {
	registerFlash("proposal_discarded", "proposals_discarded_bulk")
}

// checkProposalSource は翻訳の案 p が訳した原文と、記事 cur の今の原文とを比べる（mcp.CheckProposalSource。AI アプリの
// cms_get_proposal・cms_apply_proposal と同じ判定）。原文を読めなかった理由は記録だけする。翻訳の案でなければ nil を返す。
func (s *Server) checkProposalSource(c echo.Context, p *mcp.Proposal, cur *article.Article) *mcp.ProposalSource {
	ps, err := mcp.CheckProposalSource(s.articles.GetByID, p, cur)
	if err != nil {
		c.Logger().Warnf("proposal: %v", err)
	}
	return ps
}

// proposalFieldChange は変更案で変わるタイトル・本文・抜粋以外の項目（スラッグなど）。
type proposalFieldChange struct {
	Label, From, To string
}

// proposalView は編集画面に出す変更案（templates/admin/article_edit.html の「AIアプリからの変更案」）。
type proposalView struct {
	ID         string
	KindLabel  string
	ProposedBy string
	CreatedAt  time.Time
	// SourceTitle は翻訳の案で使った原文のタイトル（分からなければ空）。
	SourceTitle string
	// SourceStatus・SourceNote・SourceUpdatedAt は翻訳の案が訳した原文と今の原文との関係（翻訳の案でなければ空）。
	SourceStatus    string
	SourceNote      string
	SourceUpdatedAt time.Time
	// SourceSeen は差分を作ったときの今の原文の印。反映した後の保存で照らし合わせる。
	SourceSeen string
	// Base は差分を作ったときの記事の内容の印（articleFingerprint）。反映した後の保存で照らし合わせる。
	Base string
	// SavedBy・SavedAt は今のタイトル・本文を保存した人（分からなければ空）と記事の最終更新日時。
	SavedBy string
	SavedAt time.Time

	// HasText は、タイトル・抜粋・本文のどれかを変える案か。差分はダイアログを開くたびに、編集欄の値と比べて作る
	// （handleProposalDiff）。
	HasText bool
	Others  []proposalFieldChange
	// HasFeaturedImage はアイキャッチ画像を変える案か。FeaturedImageFrom は今の画像、FeaturedImage は案の画像（空なら外す）。
	HasFeaturedImage                 bool
	FeaturedImageFrom, FeaturedImage string

	// 以下は「編集欄に反映」で編集欄に入れる、タイトル・抜粋・本文のほかの値（タイトル・抜粋・本文の値は差分と一緒に返す）。
	// Has* が false・値が空の欄は変えない。
	HasSlug            bool
	Slug               string
	CategoryID         int64
	Kind               string
	Lang               string
	TranslationGroupID string
	SourceArticleID    string
}

// proposalKindLabel は変更案の種類を、画面の言語 lang で利用者に見せる名前にする。
func proposalKindLabel(lang, kind string) string {
	switch kind {
	case mcp.ProposalTranslation:
		return i18n.Translate(lang, "proposal_kind_translation")
	case mcp.ProposalTranslationSync:
		return i18n.Translate(lang, "proposal_kind_translation_sync")
	}
	return i18n.Translate(lang, "proposal_kind_proposal")
}

// articleFingerprint は記事の内容（変更案が置き換える項目と状態）の印を返す。秒単位の更新日時では
// 同じ秒の変更を見分けられないため、内容そのものから作る。
func articleFingerprint(a *article.Article) string {
	h := sha256.New()
	published := ""
	if a.PublishedAt != nil {
		published = a.PublishedAt.UTC().Format(time.RFC3339Nano)
	}
	for _, v := range []string{
		a.Title, a.ContentMarkdown, a.Excerpt, a.Slug, strconv.FormatInt(a.CategoryID, 10), string(a.Kind),
		string(a.Status), published, a.Lang, a.TranslationGroupID, a.SourceArticleID.String, a.FeaturedImage,
	} {
		h.Write([]byte(v))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// SavedByKnown は SavedBy が実在の人の名前か。保存した人が分からないときは SavedBy が空（savedByName）なので、
// テンプレートは名前の文言ではなく「不明」の文言を言語ごとの辞書から出す。
func (d editData) SavedByKnown() bool { return d.SavedBy != "" }

// SavedByKnown は SavedBy が実在の人の名前か（空なら不明）。
func (v proposalView) SavedByKnown() bool { return v.SavedBy != "" }

// savedByName は記事 a の今のタイトル・本文を保存した人の名前を返す。最新の版（リビジョン）が今の内容と同じなら
// その版を記録した人、違えば（版を残さずに変わった記事など）推測せず空（不明）とする。
func (s *Server) savedByName(c echo.Context, a *article.Article) (string, error) {
	revs, err := s.revisions.ListRevisions(c.Request().Context(), a.ID)
	if err != nil {
		return "", err
	}
	if len(revs) == 0 || revs[0].Title != a.Title || revs[0].ContentMarkdown != a.ContentMarkdown {
		return "", nil
	}
	names, err := s.userNames(c, []string{revs[0].AuthorID})
	if err != nil {
		return "", err
	}
	return names[revs[0].AuthorID], nil
}

// proposalViewFor は記事 id の変更案を、編集画面に出す形にして返す。案が無ければ nil。タイトル・抜粋・本文の差分は
// ここでは作らず、ダイアログを開くたびに編集欄の値と比べて作る（handleProposalDiff）。
func (s *Server) proposalViewFor(c echo.Context, id string) (*proposalView, error) {
	ctx := c.Request().Context()
	p, err := mcp.LoadProposal(ctx, s.db, id)
	if err != nil || p == nil {
		return nil, err
	}
	cur, err := s.articles.GetByID(id)
	if err != nil {
		return nil, err
	}
	next := p.Changes.Apply(*cur)
	names, err := s.userNames(c, []string{p.ProposedBy})
	if err != nil {
		return nil, err
	}
	v := &proposalView{
		ID: p.ID, KindLabel: proposalKindLabel(string(language(c)), p.Kind), ProposedBy: names[p.ProposedBy], CreatedAt: p.CreatedAt,
		Base: articleFingerprint(cur), SavedAt: cur.UpdatedAt,
		HasText: p.Changes.Title != nil || p.Changes.Excerpt != nil || p.Changes.ContentMarkdown != nil,
	}
	if v.ProposedBy == "" {
		v.ProposedBy = unknownSaver
	}
	if v.SavedBy, err = s.savedByName(c, cur); err != nil {
		return nil, err
	}
	if ps := s.checkProposalSource(c, p, cur); ps != nil {
		v.SourceStatus, v.SourceNote, v.SourceSeen = ps.Status, ps.Note(string(language(c))), ps.Seen
		if ps.Source != nil {
			v.SourceTitle, v.SourceUpdatedAt = ps.Source.Title, ps.Source.UpdatedAt
		}
	}
	ch := p.Changes
	if ch.FeaturedImage != nil {
		v.HasFeaturedImage, v.FeaturedImageFrom, v.FeaturedImage = true, cur.FeaturedImage, next.FeaturedImage
	}
	if ch.Slug != nil {
		v.HasSlug, v.Slug = true, next.Slug
		v.Others = append(v.Others, proposalFieldChange{"スラッグ", cur.Slug, orEmpty(next.Slug, "（タイトルから作り直す）")})
	}
	if ch.CategoryID != nil {
		v.CategoryID = next.CategoryID
		v.Others = append(v.Others, proposalFieldChange{"カテゴリ", s.categoryName(cur.CategoryID), s.categoryName(next.CategoryID)})
	}
	if ch.Kind != nil {
		v.Kind = string(next.Kind)
		v.Others = append(v.Others, proposalFieldChange{"種類", kindName(cur.Kind), kindName(next.Kind)})
	}
	if ch.Lang != nil {
		v.Lang = next.Lang
		v.Others = append(v.Others, proposalFieldChange{"言語", cur.Lang, next.Lang})
	}
	if ch.TranslationGroupID != nil {
		v.TranslationGroupID = next.TranslationGroupID
		v.Others = append(v.Others, proposalFieldChange{"翻訳グループ", cur.TranslationGroupID, next.TranslationGroupID})
	}
	if ch.SourceArticleID != nil {
		v.SourceArticleID = next.SourceArticleID.String
		v.Others = append(v.Others, proposalFieldChange{"翻訳元の記事", cur.SourceArticleID.String, next.SourceArticleID.String})
	}
	return v, nil
}

func orEmpty(v, empty string) string {
	if strings.TrimSpace(v) == "" {
		return empty
	}
	return v
}

func kindName(k article.Kind) string {
	if k == article.KindPage {
		return "固定ページ"
	}
	return "記事"
}

// categoryName はカテゴリ id の名前を返す。無ければ ID を返す。
func (s *Server) categoryName(id int64) string {
	var name string
	if err := s.db.Get(&name, `SELECT name FROM categories WHERE id = ?`, id); err != nil || name == "" {
		return strconv.FormatInt(id, 10)
	}
	return name
}

// proposalConfirmation は保存のフォームが編集欄に反映した変更案。ID が空ならふだんの保存。
type proposalConfirmation struct {
	ID string
	// Proposal は確かめた変更案（ID が空なら nil）。版のメモ（proposalComment）に AI 接続の名前を残すのに使う。
	Proposal *mcp.Proposal
	// KeepOutdated は、翻訳の案を作った後に原文が変わっていた（または確かめられなかった）ため、保存しても
	// 要更新の印を外さない（立てる）か。
	KeepOutdated bool
	// SourceCurrent は、今の原文から作られた翻訳の案か（反映すれば要更新の印を外せる）。
	SourceCurrent bool
}

// confirmedProposal は、保存のフォームが編集欄に反映した変更案（proposal_id）を送ってきたとき、その案が今も同じ案で、
// 確かめたときから記事 a（ロックを獲得して読み直した記事）と、翻訳の案なら原文が変わっていないかを確かめる。違えば
// 保存せずに見せる文を msg に返す。案を送っていなければ空の ID を返す（ふだんの保存）。
func (s *Server) confirmedProposal(c echo.Context, a *article.Article) (conf proposalConfirmation, msg string, err error) {
	id := strings.TrimSpace(c.FormValue(proposalIDField))
	if id == "" {
		return conf, "", nil
	}
	p, err := mcp.LoadProposal(c.Request().Context(), s.db, a.ID)
	if err != nil {
		return conf, "", err
	}
	if p == nil || p.ID != id {
		return conf, "確かめた変更案は、その後に届いた新しい案に置き換わったか、破棄されました。保存していません。今の案の差分を確かめてから、もう一度反映してください", nil
	}
	if c.FormValue(proposalBaseField) != articleFingerprint(a) {
		return conf, "差分を確かめた後に、記事が変更されました。保存していません。もう一度差分を確かめてから反映してください", nil
	}
	if ps := s.checkProposalSource(c, p, a); ps != nil {
		if c.FormValue(proposalSourceField) != ps.Seen {
			if ps.Seen == "" {
				return conf, "差分を確かめた後に、原文の記事を確かめられなくなりました。保存していません。もう一度差分と原文の状態を確かめてから、反映するか判断してください", nil
			}
			return conf, "差分を確かめた後に、原文の記事が変更されました。保存していません。原文の変更を確かめてから、もう一度反映するか判断してください", nil
		}
		conf.SourceCurrent = ps.Status == mcp.ProposalSourceCurrent
		conf.KeepOutdated = !conf.SourceCurrent
	}
	conf.ID, conf.Proposal = id, p
	return conf, "", nil
}

// finishProposal は変更案を反映した保存のあと、その案を消す。保存は終わっているため、失敗してもログに残すだけにする。
// 確かめた後に新しい案が届いていれば消さない（confirmedProposal で弾くが、念のため案の ID で消す）。
func (s *Server) finishProposal(c echo.Context, articleID, proposalID string) {
	if proposalID == "" {
		return
	}
	if _, err := mcp.DeleteProposal(c.Request().Context(), s.db, articleID, proposalID); err != nil {
		c.Logger().Warnf("proposal: delete for article %s: %v", articleID, err)
	}
}

// proposalComment は変更案 p を反映して保存したときの版のメモ（p が nil ならふだんの保存の comment のまま）。AI アプリの
// 直接の保存（E5）と同じく、どの AI 接続の案かを残す（案を消した後も版の履歴から提案元が分かるように）。保存した人は
// 版の記録者（反映した人）として別に残る。
func proposalComment(comment string, p *mcp.Proposal) string {
	if p == nil {
		return comment
	}
	if p.Connection != "" {
		return comment + "（AIアプリの変更案を反映: " + p.Connection + "）"
	}
	return comment + "（AIアプリの変更案を反映）"
}

// proposalTextFields は、変更案 p が変えるタイトル・抜粋・本文を、編集欄の値 form から案の値（記事 cur に当てた値）への
// 候補の差分の欄にする。案が変えない欄は含めない。
func proposalTextFields(p *mcp.Proposal, cur *article.Article, form articleForm) []candidateField {
	next := p.Changes.Apply(*cur)
	var fields []candidateField
	if p.Changes.Title != nil {
		fields = append(fields, candidateField{Name: "title", LabelKey: "col_title", From: form.Title, To: next.Title})
	}
	if p.Changes.Excerpt != nil {
		fields = append(fields, candidateField{Name: "excerpt", LabelKey: "offline_draft_field_excerpt", From: form.Excerpt, To: next.Excerpt})
	}
	if p.Changes.ContentMarkdown != nil {
		fields = append(fields, candidateField{Name: "content_markdown", LabelKey: "offline_draft_field_body",
			From: form.ContentMarkdown, To: next.ContentMarkdown, Body: true})
	}
	return fields
}

// handleProposalDiff は、送られた編集欄のタイトル・抜粋・本文を今の変更案の値に変えたときの差分のパーシャルを返す
// （article-lifecycle-ux.md §3.3）。案の値は隠しの欄に入れて返す。ダイアログを開くたびに呼ばれるため、差分はいつも
// 開いた時点の編集欄と比べたものになる。差分を見られるのは、編集画面で案を確かめられる人だけ（editData.CanReviewProposal）。
// ダイアログの案（proposal_id）が新しい案に置き換わった・破棄されたときは、違う案の値を返さずに 409 にする。
func (s *Server) handleProposalDiff(c echo.Context) error {
	id := c.Param("id")
	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	user := currentUser(c)
	if err := requireArticleAccess(user, a, true); err != nil {
		return err
	}
	if !s.editAccess(c, user, a).CanReviewProposal() {
		return echo.NewHTTPError(http.StatusForbidden)
	}
	p, err := mcp.LoadProposal(c.Request().Context(), s.db, id)
	if err != nil {
		return err
	}
	if p == nil || p.ID != strings.TrimSpace(c.FormValue(proposalIDField)) {
		return echo.NewHTTPError(http.StatusConflict, newLocalizedError("proposal_diff_stale"))
	}
	return c.Render(http.StatusOK, "candidate_diff", renderCandidateDiff(c, "proposal", proposalTextFields(p, a, readArticleForm(c))))
}

// handleProposalDiscard は記事の変更案を破棄する。記事は変えない。他の人が編集中なら 409、破棄する権限が無ければ 403
// （mcp.CanDiscardProposal。まとめての破棄・AI アプリの cms_discard_proposal と同じ規則）。確かめた案が新しい案に置き換わって
// いれば、新しい案を消さずに 409 を返す。ゴミ箱の記事の案は破棄しない（記事を戻したときに確かめられるよう残す）。
func (s *Server) handleProposalDiscard(c echo.Context) (err error) {
	id := c.Param("id")
	user := currentUser(c)
	info, release, err := s.lockForAction(c, id)
	if errors.Is(err, lock.ErrAlreadyLocked) {
		return s.workflowError(c, id, http.StatusConflict, info.UserName+"さんが編集中のため、変更案を破棄できません")
	}
	if err != nil {
		return err
	}
	defer func() { release(err) }()
	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	p, err := mcp.LoadProposal(ctx, s.db, id)
	if err != nil {
		return err
	}
	const stale = "破棄しようとした変更案は、新しい案に置き換わったか、すでに破棄されています。今の案を確かめてください"
	if a.Status == article.StatusDeleted {
		return s.workflowError(c, id, http.StatusConflict, "ゴミ箱の記事の変更案は破棄できません。記事をゴミ箱から戻してから確かめてください")
	}
	if p == nil {
		return s.workflowError(c, id, http.StatusConflict, stale)
	}
	if !mcp.CanDiscardProposal(user, a, p) {
		return echo.NewHTTPError(http.StatusForbidden, newLocalizedError("proposal_err_discard_forbidden"))
	}
	if p.ID != strings.TrimSpace(c.FormValue(proposalIDField)) {
		return s.workflowError(c, id, http.StatusConflict, stale)
	}
	ok, err := mcp.DeleteLiveProposal(ctx, s.db, id, p.ID)
	if err != nil {
		return fmt.Errorf("server: discard proposal: %w", err)
	}
	if !ok {
		return s.workflowError(c, id, http.StatusConflict, stale)
	}
	return c.Redirect(http.StatusSeeOther, "/admin/articles/"+id+"/edit?flash=proposal_discarded")
}

// populateRowProposals は一覧に表示する行の変更案 ID と破棄できるか（mcp.CanDiscardProposal）を埋め、変更案のある行の数・
// 破棄できる行の数と、user が編集画面で差分を確かめて反映・破棄できる最初の変更案の URL（無ければ空）を返す。
func (s *Server) populateRowProposals(ctx context.Context, user *auth.User, rows []articleRow) (proposalRows, discardable int, firstURL string, err error) {
	if !s.aiEnabled() || len(rows) == 0 {
		return 0, 0, "", nil
	}
	var ids []string
	for _, r := range rows {
		if r.HasProposal {
			ids = append(ids, r.ID)
		}
	}
	byArticle, err := mcp.LoadProposals(ctx, s.db, ids)
	if err != nil {
		return 0, 0, "", fmt.Errorf("server: load row proposals: %w", err)
	}
	for i := range rows {
		p := byArticle[rows[i].ID]
		if p == nil {
			continue
		}
		proposalRows++
		rows[i].ProposalID = p.ID
		// 一覧の状態は画面に出す状態（予約中は scheduled）。保存した状態に戻して、記事の保存の権限と同じ規則で判定する。
		a := &article.Article{ID: rows[i].ID, AuthorID: rows[i].AuthorID, Status: rows[i].Status}
		if a.Status == article.StatusScheduled {
			a.Status = article.StatusPublished
		}
		if mcp.CanDiscardProposal(user, a, p) {
			rows[i].CanDiscardProposal = true
			discardable++
		}
		// 編集画面で差分を出して反映・破棄できるのは、その記事を保存できる人だけ（ほかの人には「確認待ち」とだけ出る）。
		if firstURL == "" && requireArticleAccess(user, a, false) == nil {
			firstURL = proposalEditURL(rows[i].ID)
		}
	}
	return proposalRows, discardable, firstURL, nil
}

func proposalBulkDiscardedMessage(lang string, n int) string {
	if n == 1 {
		return i18n.Translate(lang, "proposals_discarded_bulk_one")
	}
	return i18n.Translate(lang, "proposals_discarded_bulk_count", n)
}

func proposalBulkReturnURL(c echo.Context, discarded int) string {
	kind := article.Kind(c.FormValue("return_kind"))
	if !kind.Valid() {
		kind = article.KindPost
	}
	u := "/admin/articles?proposals=1" + kindQuery(kind)
	if st := article.Status(c.FormValue("return_status")); slices.Contains(listTabs, st) {
		u += "&status=" + string(st)
	}
	if lang := strings.TrimSpace(c.FormValue("return_lang")); lang == "ja" || lang == "en" {
		u += "&lang=" + lang
	}
	if q := strings.TrimSpace(c.FormValue("return_q")); q != "" {
		u += "&q=" + url.QueryEscape(q)
	}
	u += sortQuery(validSort(c.FormValue("return_sort")))
	return u + "&flash=proposals_discarded_bulk&discarded=" + strconv.Itoa(discarded)
}

// proposalBulkError は、まとめての破棄を1件も行わずに断るときの応答。非同期の要求（isAsync）には JSON のエラーを、フォームの
// 送信（JavaScript が無くても使える）には元の一覧を、msg を一覧の上のお知らせにして code で描き直す（トーストは重ねない）。
func (s *Server) proposalBulkError(c echo.Context, code int, msg string) error {
	if isAsync(c) {
		return echo.NewHTTPError(code, msg)
	}
	data, err := s.buildArticleListData(c, listQueryOptsFromReturnForm(c, s.aiEnabled()))
	if err != nil {
		return err
	}
	data.ProposalBulkError = msg
	return s.renderPage(c, code, "article_list", pageTitle(c, "articles"), data, "", false)
}

// handleProposalDiscardBulk は ?proposals=1 で選択した変更案をまとめて破棄する。記事そのものは変更しない。
// 選択が空か1ページの行数（articlesPerPage）を超えれば 422、破棄する権限が無い案（mcp.CanDiscardProposal）が含まれていれば 403、
// 他の人が編集中か、案が置き換わった・記事がゴミ箱に移っていれば 409 を返し、1件も破棄しない。
func (s *Server) handleProposalDiscardBulk(c echo.Context) error {
	ctx := c.Request().Context()
	user := currentUser(c)
	params, err := c.FormParams()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid form")
	}
	rawIDs := params["article_ids"]
	seen := make(map[string]bool, len(rawIDs))
	articleIDs := make([]string, 0, len(rawIDs))
	for _, raw := range rawIDs {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		articleIDs = append(articleIDs, id)
	}
	switch {
	case len(articleIDs) == 0:
		return s.proposalBulkError(c, http.StatusUnprocessableEntity, localizedMessage(c, "proposal_bulk_none_selected"))
	case len(articleIDs) > articlesPerPage:
		// 一覧の1ページに出る行より多くは選べない（画面で確かめていない案をまとめて消さない）。
		return s.proposalBulkError(c, http.StatusUnprocessableEntity, localizedMessagef(c, "proposal_bulk_too_many", articlesPerPage))
	}
	// 記事 ID の順にロックを取り、取ったロックの中で記事と案を読み直して確かめる（ロックを取る前の確認はしない）。
	slices.Sort(articleIDs)

	type bulkTarget struct {
		articleID  string
		proposalID string
	}
	targets := make([]bulkTarget, 0, len(articleIDs))
	var releases []func()
	defer func() {
		for _, rel := range releases {
			rel()
		}
	}()
	for _, id := range articleIDs {
		held := false
		if pre, err := s.locker.Check(ctx, id, user.ID); err == nil {
			held = pre.IsLocked && pre.IsOwnLock
		}
		info, err := s.locker.Acquire(ctx, id, user.ID)
		if errors.Is(err, lock.ErrArticleNotFound) {
			return echo.ErrNotFound
		}
		if errors.Is(err, lock.ErrAlreadyLocked) {
			return s.proposalBulkError(c, http.StatusConflict, localizedMessagef(c, "proposal_bulk_locked", info.UserName))
		}
		if err != nil {
			return err
		}
		if !held {
			lockArticleID := id
			releases = append(releases, func() {
				_ = s.locker.Release(context.WithoutCancel(ctx), lockArticleID, user.ID)
			})
		}

		a, err := s.articles.GetByID(id)
		if errors.Is(err, article.ErrNotFound) {
			return echo.ErrNotFound
		}
		if err != nil {
			return err
		}
		p, err := mcp.LoadProposal(ctx, s.db, id)
		if err != nil {
			return err
		}
		if p == nil || a.Status == article.StatusDeleted {
			return s.proposalBulkError(c, http.StatusConflict, localizedMessage(c, "proposal_bulk_stale"))
		}
		if !mcp.CanDiscardProposal(user, a, p) {
			return s.proposalBulkError(c, http.StatusForbidden, localizedMessage(c, "proposal_bulk_forbidden"))
		}
		if exp := strings.TrimSpace(c.FormValue("proposal_id_" + id)); exp != "" && p.ID != exp {
			return s.proposalBulkError(c, http.StatusConflict, localizedMessage(c, "proposal_bulk_stale"))
		}
		targets = append(targets, bulkTarget{articleID: id, proposalID: p.ID})
	}

	// すべてを1つのトランザクションで消す（1件でも消せなければ何も消さない）。断るときは、一覧を描き直す前に取り消す。
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("server: bulk discard proposals: begin: %w", err)
	}
	defer tx.Rollback()
	for _, tg := range targets {
		ok, err := mcp.DeleteLiveProposal(ctx, tx, tg.articleID, tg.proposalID)
		if err != nil {
			return fmt.Errorf("server: bulk discard proposal %s: %w", tg.articleID, err)
		}
		if !ok {
			_ = tx.Rollback()
			return s.proposalBulkError(c, http.StatusConflict, localizedMessage(c, "proposal_bulk_stale"))
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("server: bulk discard proposals: commit: %w", err)
	}

	auditPairs := make([]string, 0, len(targets))
	for _, tg := range targets {
		auditPairs = append(auditPairs, tg.articleID+":"+tg.proposalID)
	}
	c.Logger().Infof("proposals: bulk discarded %d proposal(s) by user %s (%s): %s",
		len(targets), user.ID, user.Username, strings.Join(auditPairs, ","))
	return c.Redirect(http.StatusSeeOther, proposalBulkReturnURL(c, len(targets)))
}

// loadProposalState は編集画面に出す、変更案と今の保存内容を保存した人を data に入れる。
func (s *Server) loadProposalState(c echo.Context, data *editData) error {
	a, err := s.articles.GetByID(data.Form.ID)
	if errors.Is(err, article.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if data.SavedBy, err = s.savedByName(c, a); err != nil {
		return err
	}
	if !data.CanReviewProposal() {
		p, err := mcp.LoadProposal(c.Request().Context(), s.db, a.ID)
		if err != nil {
			return err
		}
		data.ProposalWaiting = p != nil
		return nil
	}
	data.Proposal, err = s.proposalViewFor(c, a.ID)
	return err
}
