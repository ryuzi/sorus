package server

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/i18n"
	"sorus/internal/mcp"
)

// 「AI からの変更案」の一覧。AI アプリ（MCP）から公開中・予約中・校閲待ちの記事などに届いた変更案（mcp.Proposal）に
// 気づけるよう、ダッシュボードに件数と記事への入口を、記事一覧に印と絞り込み（?proposals=1）を出す。この PC の案の差分の確認と
// 反映は、今までどおり編集画面（#article-proposal）で行う。公開サーバーに届いた案は、ダッシュボードの公開サーバーの一覧を
// 読んだとき（GET /admin/remote/pending）に件数に加え、「届いた原稿」の差分の画面へ案内する（remote_proposals.go）。

// maxDashboardProposals はダッシュボードに並べる変更案の数。超えた分は件数だけを出し、この PC の案は記事一覧の絞り込みへ、
// 公開サーバーの案は「届いた原稿」へ案内する。
const maxDashboardProposals = 10

// proposalExistsCond は記事（articles a）に確認待ちの変更案があるかの SQL の式。引数は mcp.ProposalKeyPrefix。
const proposalExistsCond = `EXISTS (SELECT 1 FROM settings st WHERE st.key = ? || a.id)`

// proposalNotice はダッシュボードに出す、確認待ちの変更案1件。
type proposalNotice struct {
	ArticleID  string
	ProposalID string
	Title      string
	// ProposedBy は提案した人（分からなければ空）、Connection はどの AI 接続から出したか（分からなければ空）。
	ProposedBy string
	Connection string
	// Remote は公開サーバーに届いた案か（「届いた原稿」の差分の画面で反映する）。
	Remote    bool
	CreatedAt time.Time
	// URL は差分を確かめる画面（この PC の案は編集画面、公開サーバーの案は「届いた原稿」の差分の画面）。
	URL string
}

// proposalNotices はダッシュボードに出す変更案のすべてを新しい順に返す。この PC の案（ゴミ箱の記事の案と、読めない案は
// 数えない）に、いまつないでいる公開サーバーから読んだ案 remote を加える。同じ記事の同じ案は1件に数える（同じ記事でも、
// この PC の案と公開サーバーの案は別に数える）。
func (s *Server) proposalNotices(c echo.Context, remote []proposalNotice) ([]proposalNotice, error) {
	var rows []struct {
		ID    string `db:"id"`
		Title string `db:"title"`
		Value string `db:"value"`
	}
	if err := s.db.SelectContext(c.Request().Context(), &rows, `SELECT a.id, a.title, st.value
		FROM articles a JOIN settings st ON st.key = ? || a.id
		WHERE a.status != ?`, mcp.ProposalKeyPrefix, article.StatusDeleted); err != nil {
		return nil, err
	}
	out := make([]proposalNotice, 0, len(rows)+len(remote))
	var ids []string
	for _, r := range rows {
		var p mcp.Proposal
		if err := json.Unmarshal([]byte(r.Value), &p); err != nil || p.ID == "" || p.ArticleID != r.ID {
			continue
		}
		out = append(out, proposalNotice{ArticleID: r.ID, ProposalID: p.ID, Title: r.Title, ProposedBy: p.ProposedBy,
			Connection: p.Connection, CreatedAt: p.CreatedAt, URL: "/admin/articles/" + url.PathEscape(r.ID) + "/edit" + proposalEditAnchor})
		ids = append(ids, p.ProposedBy)
	}
	if len(ids) > 0 {
		names, err := s.userNames(c, ids)
		if err != nil {
			return nil, err
		}
		for i := range out {
			out[i].ProposedBy = names[out[i].ProposedBy]
		}
	}
	for _, r := range remote {
		if !slices.ContainsFunc(out, func(n proposalNotice) bool { return n.ArticleID == r.ArticleID && n.ProposalID == r.ProposalID }) {
			out = append(out, r)
		}
	}
	slices.SortStableFunc(out, func(a, b proposalNotice) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ArticleID, b.ArticleID)
	})
	return out, nil
}

// proposalEditAnchor は編集画面で変更案の確認を開く位置（templates/admin/article_edit.html）。
const proposalEditAnchor = "#article-proposal"

// proposalDashboard はダッシュボードの「AI からの変更案」（templates/admin/partials/ai_proposals.html の ai_proposals_section）。
type proposalDashboard struct {
	// Lang は表示言語（部品の中で T と {{$ja := ne .Lang "en"}} に使う）。
	Lang  string
	Items []proposalNotice
	Total int
	// More は Items に入らなかった件数。MoreRemote はそのうち公開サーバーの案の数（「届いた原稿」へ案内する）。
	More       int
	MoreRemote int
}

// T は表示言語の辞書から文を引く（部品の中で {{.T "..."}} として使う）。
func (d proposalDashboard) T(key string, args ...any) string {
	return i18n.Translate(d.Lang, key, args...)
}

// proposalDashboardFor はダッシュボードの「AI からの変更案」を、この PC の案と公開サーバーの案 remote から作る。
func (s *Server) proposalDashboardFor(c echo.Context, remote []proposalNotice) (proposalDashboard, error) {
	all, err := s.proposalNotices(c, remote)
	if err != nil {
		return proposalDashboard{}, err
	}
	d := proposalDashboard{Lang: string(language(c)), Items: all[:min(len(all), maxDashboardProposals)], Total: len(all)}
	for _, n := range all[len(d.Items):] {
		d.More++
		if n.Remote {
			d.MoreRemote++
		}
	}
	return d, nil
}

// renderProposalDashboard は「AI からの変更案」の枠の中身（ai_proposals_section）を HTML にする。案が無ければ空。
func (s *Server) renderProposalDashboard(c echo.Context, d proposalDashboard) (string, error) {
	var b strings.Builder
	if err := s.echo.Renderer.Render(&b, "ai_proposals_section", d, c); err != nil {
		return "", fmt.Errorf("server: render ai proposals: %w", err)
	}
	return b.String(), nil
}

// countProposals は確認待ちの変更案がある、ゴミ箱にない記事の数を返す（記事一覧の「変更案あり」に出す）。
func (s *Server) countProposals(c echo.Context) (int, error) {
	var n int
	err := s.db.GetContext(c.Request().Context(), &n, `SELECT COUNT(*) FROM articles a WHERE a.status != ? AND `+proposalExistsCond,
		article.StatusDeleted, mcp.ProposalKeyPrefix)
	return n, err
}
