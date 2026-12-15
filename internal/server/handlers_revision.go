package server

import (
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/ai"
	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/revision"
)

// revisionRow はリビジョン一覧の1行。
type revisionRow struct {
	Num        int
	CreatedAt  time.Time
	AuthorName string
	Comment    string
	Title      string
	// Chars は本文の文字数、CharDelta は1つ前の版からの文字数の増減。最古の版では 0。
	Chars, CharDelta int
	// IsCurrent は今の記事（保存してある内容）とタイトル・本文が同じ版か。
	IsCurrent bool
}

// revisionListData は partials/revision_modal.html の "revision_list" に渡すデータ。
type revisionListData struct {
	ArticleID string
	Revisions []revisionRow
	// Translator は管理画面の表示言語（Lang）と {{.T}}・{{.THtml}}。
	i18n.Translator
}

// handleRevisionList は記事のリビジョン履歴（新しい順）のパーシャルを返す。
func (s *Server) handleRevisionList(c echo.Context) error {
	id := c.Param("id")
	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	revs, err := s.revisions.ListRevisions(c.Request().Context(), id)
	if err != nil {
		return err
	}
	names, err := s.userNames(c, revisionAuthors(revs))
	if err != nil {
		return err
	}

	data := revisionListData{ArticleID: id, Revisions: make([]revisionRow, len(revs)), Translator: i18n.Translator{Lang: string(language(c))}}
	for i, r := range revs {
		row := revisionRow{
			Num:        r.RevisionNum,
			CreatedAt:  r.CreatedAt,
			AuthorName: names[r.AuthorID],
			Comment:    r.Comment,
			Title:      r.Title,
			Chars:      utf8.RuneCountInString(r.ContentMarkdown),
			IsCurrent:  r.Title == a.Title && r.ContentMarkdown == a.ContentMarkdown,
		}
		if i+1 < len(revs) {
			row.CharDelta = row.Chars - utf8.RuneCountInString(revs[i+1].ContentMarkdown)
		}
		data.Revisions[i] = row
	}
	return c.Render(http.StatusOK, "revision_list", data)
}

// revisionDiffData は partials/revision_modal.html の "revision_diff" に渡すデータ。差分は編集欄の今の値（旧）から
// 第 Num 版（新）への変化（候補の差分 candidateDiffData）。
type revisionDiffData struct {
	// Translator は管理画面の表示言語（Lang）と {{.T}}・{{.THtml}}。
	i18n.Translator
	Num        int
	CreatedAt  time.Time
	AuthorName string
	Comment    string
	Diff       candidateDiffData
	// CanApply は「編集欄に反映」を出すか（編集欄と違い、編集画面で入力欄を直せる。editData.EditableFields）。
	CanApply bool
}

// handleRevisionDiff は、送られた編集欄のタイトル・本文を第 :num 版に変えたときの差分のパーシャルを返す
// （赤の取り消し線 = 編集欄から消える、緑の下線 = 入る。article-lifecycle-ux.md §3.2）。版の値は隠しの欄に入れて返し、
// 「編集欄に反映」はその値を編集欄に入れるだけで、記事は保存の操作でだけ変わる。閲覧専用の人も差分は見られる。
func (s *Server) handleRevisionDiff(c echo.Context) error {
	a, rev, err := s.articleRevision(c)
	if err != nil {
		return err
	}
	user := currentUser(c)
	if err := requireArticleAccess(user, a, true); err != nil {
		return err
	}
	names, err := s.userNames(c, []string{rev.AuthorID})
	if err != nil {
		return err
	}
	form := readArticleForm(c)
	data := revisionDiffData{
		Translator: i18n.Translator{Lang: string(language(c))},
		Num:        rev.RevisionNum,
		CreatedAt:  rev.CreatedAt,
		AuthorName: names[rev.AuthorID],
		Comment:    rev.Comment,
		Diff: renderCandidateDiff(c, "revision", []candidateField{
			{Name: "title", LabelKey: "label_title", From: form.Title, To: rev.Title},
			{Name: "content_markdown", LabelKey: "revision_modal_body", From: form.ContentMarkdown, To: rev.ContentMarkdown, Body: true},
		}),
	}
	data.CanApply = data.Diff.Changed && s.editAccess(c, user, a).EditableFields()
	return c.Render(http.StatusOK, "revision_diff", data)
}

// candidateField は候補の差分の1欄。From は編集欄の今の値、To は「編集欄に反映」で入る値。
type candidateField struct {
	// Name は編集欄の name（title・excerpt・content_markdown）。LabelKey は見出しの辞書のキー。
	Name, LabelKey string
	From, To       string
	// Body は本文の欄か（等幅で表示し、長ければ枠の中でスクロールする）。
	Body bool
}

// candidateDiffField は partials/candidate_diff.html に出す1欄。Diff は ai.RenderDiffHTML でエスケープ済み。
type candidateDiffField struct {
	Name, LabelKey string
	Diff           template.HTML
	Value          string
	Body           bool
}

// candidateDiffData は partials/candidate_diff.html の "candidate_diff" に渡すデータ。版の履歴と変更案の差分で共通。
type candidateDiffData struct {
	// Translator は管理画面の表示言語（Lang）と {{.T}}・{{.THtml}}。
	i18n.Translator
	// IDPrefix は欄の差分の要素の id の頭（revision・proposal）。
	IDPrefix string
	Fields   []candidateDiffField
	// Changed はどれかの欄で編集欄と違うか。違わなければ「編集欄と同じです」を出す（欄が無ければ何も出さない）。
	Changed bool
}

// renderCandidateDiff は、候補（版・変更案）を編集欄に入れたときに編集欄で変わる内容を、欄ごとの差分にする
// （article-lifecycle-ux.md §5.2）。差分の向きはいつも「今の編集欄 → 反映したあと」で、「AI で直す」と同じ。
func renderCandidateDiff(c echo.Context, prefix string, fields []candidateField) candidateDiffData {
	data := candidateDiffData{Translator: i18n.Translator{Lang: string(language(c))}, IDPrefix: prefix}
	for _, f := range fields {
		diff := ai.Diff(f.From, f.To)
		data.Changed = data.Changed || ai.HasChanges(diff)
		// RenderDiffHTML はテキストをすべてエスケープし、<ins>/<del> だけを出力する。
		data.Fields = append(data.Fields, candidateDiffField{Name: f.Name, LabelKey: f.LabelKey,
			Diff: template.HTML(ai.RenderDiffHTML(diff)), Value: f.To, Body: f.Body})
	}
	return data
}

// editAccess は、user が記事 a の編集画面を開いたときと同じ規則で、入力欄の扱い（editData の ReadOnly・Locked・Revision・
// EditableFields）を決める。候補の差分で「編集欄に反映」を出すかに使う。編集ロックは取らず、ほかの人の有効なロックだけを見る。
func (s *Server) editAccess(c echo.Context, user *auth.User, a *article.Article) editData {
	d := editData{Form: formFromArticle(a, s.now())}
	d.CheckedOut, d.CheckedOutBy, d.CheckedOutAt = s.checkoutView(a)
	d.Lock = s.othersLock(c.Request().Context(), a.ID, user.ID)
	d.setAccess(user, s.remoteSyncViewFor(user))
	return d
}

// articleRevision はパスの :id の記事と :num 番目のリビジョンを返す。どちらかが無ければ 404 を返す。
func (s *Server) articleRevision(c echo.Context) (*article.Article, *revision.Revision, error) {
	id := c.Param("id")
	num, err := strconv.Atoi(c.Param("num"))
	if err != nil || num < 1 {
		return nil, nil, echo.ErrNotFound
	}
	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return nil, nil, echo.ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	rev, err := s.revisions.GetRevision(c.Request().Context(), id, num)
	if errors.Is(err, revision.ErrNotFound) {
		return nil, nil, echo.ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	return a, rev, nil
}

func revisionAuthors(revs []*revision.Revision) []string {
	ids := make([]string, 0, len(revs))
	for _, r := range revs {
		ids = append(ids, r.AuthorID)
	}
	return ids
}

// userNames は ids のユーザーの表示名（無ければユーザー名）を ID ごとに返す。
func (s *Server) userNames(c echo.Context, ids []string) (map[string]string, error) {
	names := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return names, nil
	}
	q, args, err := sqlx.In(`SELECT id, COALESCE(NULLIF(display_name, ''), username) AS name FROM users WHERE id IN (?)`, ids)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ID   string `db:"id"`
		Name string `db:"name"`
	}
	if err := s.db.SelectContext(c.Request().Context(), &rows, s.db.Rebind(q), args...); err != nil {
		return nil, fmt.Errorf("server: user names: %w", err)
	}
	for _, r := range rows {
		names[r.ID] = r.Name
	}
	return names, nil
}
