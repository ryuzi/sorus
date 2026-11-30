package server

import (
	"cmp"
	"encoding/json"
	"net/url"
	"slices"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/mcp"
)

// 「AI からの変更案」の一覧。AI アプリ（MCP）から公開中・予約中・校閲待ちの記事などに届いた変更案（mcp.Proposal。公開サーバーから
// 写した案を含む。remote_proposals.go）に気づけるよう、ダッシュボードに件数と記事への入口を、記事一覧に印と絞り込み
// （?proposals=1）を出す。差分の確認と反映は、今までどおり編集画面（#article-proposal）で行う。

// maxDashboardProposals はダッシュボードに並べる変更案の数。超えた分は件数だけを出し、記事一覧の絞り込みへ案内する。
const maxDashboardProposals = 10

// proposalExistsCond は記事（articles a）に確認待ちの変更案があるかの SQL の式。引数は mcp.ProposalKeyPrefix。
const proposalExistsCond = `EXISTS (SELECT 1 FROM settings st WHERE st.key = ? || a.id)`

// proposalNotice はダッシュボードに出す、確認待ちの変更案1件。
type proposalNotice struct {
	ArticleID string
	Title     string
	// ProposedBy は提案した人（分からなければ空）、Connection はどの AI 接続から出したか（分からなければ空）。
	ProposedBy string
	Connection string
	// Remote は公開サーバーに届いた案を写したものか。
	Remote    bool
	CreatedAt time.Time
	// URL は差分を確かめる編集画面。
	URL string
}

// proposalNotices はダッシュボードに出す変更案の一覧（新しい順に最大 maxDashboardProposals 件）と、全部の件数を返す。
// ゴミ箱の記事の案と、読めない案は数えない。この PC に写していない公開サーバーの案も入れる。
func (s *Server) proposalNotices(c echo.Context) ([]proposalNotice, int, error) {
	var rows []struct {
		ID    string `db:"id"`
		Title string `db:"title"`
		Value string `db:"value"`
	}
	if err := s.db.SelectContext(c.Request().Context(), &rows, `SELECT a.id, a.title, st.value
		FROM articles a JOIN settings st ON st.key = ? || a.id
		WHERE a.status != ?`, mcp.ProposalKeyPrefix, article.StatusDeleted); err != nil {
		return nil, 0, err
	}
	out := make([]proposalNotice, 0, len(rows))
	var ids []string
	byUser := map[int]string{}
	for _, r := range rows {
		var p mcp.Proposal
		if err := json.Unmarshal([]byte(r.Value), &p); err != nil || p.ID == "" || p.ArticleID != r.ID {
			continue
		}
		n := proposalNotice{ArticleID: r.ID, Title: r.Title, ProposedBy: p.ProposedByName, Connection: p.Connection,
			Remote: p.Remote, CreatedAt: p.CreatedAt, URL: "/admin/articles/" + url.PathEscape(r.ID) + "/edit" + proposalEditAnchor}
		if !p.Remote && p.ProposedBy != "" {
			byUser[len(out)] = p.ProposedBy
			ids = append(ids, p.ProposedBy)
		}
		out = append(out, n)
	}
	if len(ids) > 0 {
		names, err := s.userNames(c, ids)
		if err != nil {
			return nil, 0, err
		}
		for i, id := range byUser {
			out[i].ProposedBy = names[id]
		}
	}
	// この PC に写していない公開サーバーの案（この PC に無い記事・予約中の記事など。remote_proposals.go）も数え、
	// 「届いた原稿」の差分の画面へ案内する。最後に公開サーバーを読み直したときの一覧で、「届いた原稿」を見られる人にだけ出す。
	if s.remoteSyncViewFor(currentUser(c)).CanReview {
		remote, err := s.remoteProposalNotices(c.Request().Context())
		if err != nil {
			return nil, 0, err
		}
		for _, r := range remote {
			if slices.ContainsFunc(out, func(n proposalNotice) bool { return n.ArticleID == r.ArticleID }) {
				continue
			}
			out = append(out, proposalNotice{ArticleID: r.ArticleID, Title: r.Title, ProposedBy: r.ProposedBy,
				Connection: r.Connection, Remote: true, CreatedAt: r.CreatedAt, URL: manuscriptProposalURL(r.ArticleID)})
		}
	}
	slices.SortStableFunc(out, func(a, b proposalNotice) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ArticleID, b.ArticleID)
	})
	total := len(out)
	if len(out) > maxDashboardProposals {
		out = out[:maxDashboardProposals]
	}
	return out, total, nil
}

// proposalEditAnchor は編集画面で変更案の確認を開く位置（templates/admin/article_edit.html）。
const proposalEditAnchor = "#article-proposal"

// proposalDashboard はダッシュボードの「AI からの変更案」（templates/admin/dashboard.html の ai_proposals）。
type proposalDashboard struct {
	Items []proposalNotice
	Total int
	// More は Items に入らなかった件数。
	More int
}

// countProposals は確認待ちの変更案がある、ゴミ箱にない記事の数を返す（記事一覧の「変更案あり」に出す）。
func (s *Server) countProposals(c echo.Context) (int, error) {
	var n int
	err := s.db.GetContext(c.Request().Context(), &n, `SELECT COUNT(*) FROM articles a WHERE a.status != ? AND `+proposalExistsCond,
		article.StatusDeleted, mcp.ProposalKeyPrefix)
	return n, err
}
