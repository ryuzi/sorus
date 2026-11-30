package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
	"sorus/internal/revision"
)

// 公開サーバーの AI アプリ（MCP）が公開サーバーの記事に出した変更案は、PC の「届いた原稿」で差分を確かめ、公開サーバーの記事に
// 直接反映・破棄する（この PC の記事に案を写して編集画面で反映する方法は取らない）。流れは1つだけ。
//
//   - 一覧（「届いた原稿」と、ダッシュボードの「AI からの変更案」）は fetch_pending の概要だけで作る。開くだけ（GET）では
//     どちらの案も記事も変えない。ダッシュボードの件数は、いまつないでいる公開サーバーの案だけを、開くたびに読み直して数える
//     （この PC に案の写しや通知を残さない）。
//   - 「差分を見て反映」の画面は fetch_proposal で案を1件読み、公開サーバーの今の記事との差分を見せる。フォームには案の ID と
//     記事の版を添える（JavaScript を使わなくても CSRF トークン付きのフォームで反映・破棄できる）。
//   - 反映（resolve_proposal の accept）は、公開サーバーが案の ID と記事の版を記事の書き込みと同じトランザクションで確かめる。
//     その後に記事か案が変わっていれば何も変えずに断るため、この PC は案を残したまま最新の差分を見せ直す。
//   - 反映できたら、この PC にある同じ記事にも写す（applyAcceptedToLocal）。この PC の記事に公開サーバーへ送っていない変更が
//     あれば書き換えず、公開サーバーの内容を版の履歴に残して「版の履歴」へ案内する。
//
// PC と公開サーバーは同じ版の SORUS を使う。公開サーバーが古く fetch_proposal を知らなければ、別の方法には切り替えず、
// 公開サーバーの更新を案内する（errRemoteServerOld）。

// errRemoteServerOld は、公開サーバーの SORUS が古く、変更案を1件ずつ読めない（fetch_proposal を知らない）ことを示す。
var errRemoteServerOld = errors.New("server: the publish server does not support fetch_proposal")

// remoteProposalFor は公開サーバーの記事 id を、届いている変更案の中身（PendingProposal）と版とともに返す。案が無ければ
// （記事が無いときも）nil。公開サーバーが fetch_proposal を知らなければ errRemoteServerOld。
func (s *Server) remoteProposalFor(ctx context.Context, cfg remoteConfig, id string) (*SyncPendingArticle, error) {
	var out SyncProposalResponse
	err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionFetchProposal, ArticleID: id}, &out)
	var re *remoteError
	switch {
	case err == nil:
		if out.Article.ID != id || out.Article.PendingProposal == nil {
			return nil, nil
		}
		return &out.Article, nil
	case errors.As(err, &re) && re.Status == http.StatusNotFound:
		return nil, nil
	case errors.As(err, &re) && re.Status == http.StatusBadRequest:
		return nil, errRemoteServerOld
	}
	return nil, err
}

// remoteProposalNotices は公開サーバーの一覧 queue に届いている変更案を、ダッシュボードの「AI からの変更案」の形で返す
// （差分の画面へ案内する）。同じ記事・同じ案は1件にする。
func remoteProposalNotices(queue *SyncPendingResponse) []proposalNotice {
	var out []proposalNotice
	for _, list := range [][]SyncPendingArticle{queue.Articles, queue.Drafts, queue.Scheduled, queue.Proposals} {
		for _, p := range list {
			pp := p.PendingProposal
			if pp == nil || slices.ContainsFunc(out, func(n proposalNotice) bool { return n.ArticleID == p.ID && n.ProposalID == pp.ID }) {
				continue
			}
			out = append(out, proposalNotice{ArticleID: p.ID, ProposalID: pp.ID, Title: p.Title, ProposedBy: pp.ProposedBy,
				Connection: pp.Connection, Remote: true, CreatedAt: pp.CreatedAt, URL: manuscriptProposalURL(p.ID)})
		}
	}
	return out
}

// handleRemoteResolveProposal は公開サーバーの記事に届いている AI アプリからの変更案を、proposal_action（accept・discard）に
// 従って取り込むか破棄する（resolve_proposal。差分の画面のフォームから POST する）。proposal_id は差分を見せた案の ID、
// base_version は差分を見せたときの記事の版で、その後に案か記事が変わっていれば公開サーバーは何も変えない（最新の差分の画面へ
// 戻す）。反映できたら、この PC の同じ記事にも写す（applyAcceptedToLocal）。結果は通知付きの移動で知らせる。
func (s *Server) handleRemoteResolveProposal(c echo.Context) error {
	id, err := remotePendingID(c)
	if err != nil {
		return err
	}
	cfg, err := s.requireRemote(auth.CanFetchPending, "変更案の確認")
	if err != nil {
		return err
	}
	params := remoteParams(c)
	action := strings.TrimSpace(params["proposal_action"])
	if action != SyncProposalAccept && action != SyncProposalDiscard {
		return echo.NewHTTPError(http.StatusBadRequest, "proposal_action には accept か discard を指定してください")
	}
	ctx := c.Request().Context()
	req := SyncRequest{Action: SyncActionResolveProposal, ArticleID: id, ProposalAction: action,
		ProposalID: strings.TrimSpace(params["proposal_id"]), Force: remoteFlag(c, "force"), ClientID: s.remoteClientID(ctx)}
	var before *SyncPendingArticle
	if action == SyncProposalAccept {
		req.BaseVersion = strings.TrimSpace(params["base_version"])
		// この PC の同じ記事と比べるため、反映する前の公開サーバーの記事（差分を見せた版）を読む。
		if before, err = s.remoteProposalFor(ctx, cfg, id); err != nil {
			return s.remoteProposalFailure(c, id, err)
		}
		switch {
		case before == nil:
			return c.Redirect(http.StatusSeeOther, "/admin/manuscripts?flash="+flashRemoteProposalGone)
		case before.PendingProposal.ID != req.ProposalID || before.Version != req.BaseVersion:
			return c.Redirect(http.StatusSeeOther, manuscriptProposalURL(id)+"?flash="+flashRemoteProposalStale)
		}
	}
	var out SyncResolveProposalResponse
	if err := callRemote(ctx, cfg, req, &out); err != nil {
		return s.remoteProposalFailure(c, id, err)
	}
	if action == SyncProposalDiscard {
		return c.Redirect(http.StatusSeeOther, "/admin/manuscripts?flash="+flashRemoteProposalDiscarded)
	}
	switch s.applyAcceptedToLocal(c, cfg, before, &out.Article) {
	case localUpdated:
		return c.Redirect(http.StatusSeeOther, "/admin/manuscripts?flash="+flashRemoteProposalAppliedLocal)
	case localKept:
		return c.Redirect(http.StatusSeeOther, "/admin/articles/"+url.PathEscape(id)+"/edit?flash="+flashRemoteProposalLocalKept+"#revisions")
	}
	return c.Redirect(http.StatusSeeOther, "/admin/manuscripts?flash="+flashRemoteProposalApplied)
}

// remoteProposalFailure は公開サーバーの案の反映・破棄の失敗 err を、通知付きの移動にする。差分を見せた後に記事か案が
// 変わっていた（409）なら最新の差分の画面へ、案がもう無い（404）なら「届いた原稿」へ、公開サーバーが古ければ更新の案内を
// 添えて「届いた原稿」へ、それ以外（つながらない・ほかの PC で編集中など）は差分の画面へ戻す。
func (s *Server) remoteProposalFailure(c echo.Context, id string, err error) error {
	var re *remoteError
	isRemote := errors.As(err, &re)
	switch {
	case errors.Is(err, errRemoteServerOld):
		return c.Redirect(http.StatusSeeOther, "/admin/manuscripts?flash="+flashRemoteProposalServerOld)
	case isRemote && re.Status == http.StatusConflict && re.Code != SyncCheckedOutCode:
		return c.Redirect(http.StatusSeeOther, manuscriptProposalURL(id)+"?flash="+flashRemoteProposalStale)
	case isRemote && re.Status == http.StatusNotFound:
		return c.Redirect(http.StatusSeeOther, "/admin/manuscripts?flash="+flashRemoteProposalGone)
	}
	c.Logger().Warnf("remote resolve proposal %s: %v", id, err)
	return c.Redirect(http.StatusSeeOther, manuscriptProposalURL(id)+"?flash="+flashRemoteProposalFailed)
}

// applyAcceptedToLocal の結果。
const (
	// localNone は、この PC に同じ記事が無い（ゴミ箱を含む）。
	localNone = iota
	// localUpdated は、この PC の同じ記事も公開サーバーと同じ内容にした。
	localUpdated
	// localKept は、この PC の同じ記事を書き換えず、公開サーバーの内容を版の履歴に残した。
	localKept
)

// applyAcceptedToLocal は、公開サーバーで変更案を反映した結果 after を、この PC の同じ記事に写す。before は反映する前の
// 公開サーバーの記事（差分を見せた版）。この PC の記事のタイトル・スラッグ・抜粋・本文が before と同じ（公開サーバーへ送って
// いない変更が無い）ときだけ、取り込みと同じ項目（copyRemoteFields）を after の値にし、公開サーバーとそろった版として残す
// （公開日時と状態は変えない）。送っていない変更がある・ほかの人が編集中・書き換える前に保存されたときは記事を書き換えず、
// after を版の履歴に残す（編集画面の「版の履歴」で今の内容と見比べ、必要ならその版に戻せる）。版のメモには AI 接続の名前を、
// 記録者には反映した人を残す。公開サーバーの反映は済んでいるため、この PC 側の失敗はログに残して localKept とする。
func (s *Server) applyAcceptedToLocal(c echo.Context, cfg remoteConfig, before, after *SyncPendingArticle) int {
	ctx := c.Request().Context()
	local, err := s.articles.GetByID(after.ID)
	if err != nil || local.Status == article.StatusDeleted {
		if err != nil && !errors.Is(err, article.ErrNotFound) {
			c.Logger().Warnf("remote resolve proposal %s: load local article: %v", after.ID, err)
		}
		return localNone
	}
	user := currentUser(c)
	source := &mcp.Proposal{Connection: before.PendingProposal.Connection}
	keep := func() int {
		if _, _, err := s.revisions.SaveSnapshot(ctx, &article.Article{ID: local.ID, Title: after.Title, ContentMarkdown: after.ContentMarkdown},
			user.ID, proposalComment("公開サーバーで反映した版・この PC の記事には未反映", source)); err != nil {
			c.Logger().Warnf("remote resolve proposal %s: keep the publish server version: %v", local.ID, err)
		}
		return localKept
	}
	if !sameRemoteText(local, before) {
		return keep()
	}
	// 本文に新しく入った公開サーバーの画像を、この PC にも置く（取り込みと同じ。あるものは読み直さない）。
	s.downloadRemoteImages(ctx, cfg, after.ContentMarkdown)
	release, err := s.lockForSync(ctx, local.ID, user.ID)
	if err != nil {
		return keep()
	}
	defer release()
	if local, err = s.articles.GetByID(after.ID); err != nil || !sameRemoteText(local, before) {
		return keep()
	}
	next := *local
	if err := s.copyRemoteFields(ctx, &next, after); err != nil {
		c.Logger().Warnf("remote resolve proposal %s: copy fields: %v", local.ID, err)
		return keep()
	}
	err = s.articles.SaveIfUnchanged(&next, local, func(ctx context.Context, conn *sqlx.Conn, now time.Time) error {
		if _, _, err := revision.SnapshotIn(ctx, conn, now, local, user.ID, "変更案を反映する前の版"); err != nil {
			return err
		}
		_, _, err := revision.SnapshotIn(ctx, conn, now, &next, user.ID, proposalComment("公開サーバーで反映", source))
		return err
	})
	if err != nil {
		c.Logger().Warnf("remote resolve proposal %s: update local article: %v", local.ID, err)
		return keep()
	}
	s.reindexArticle(c, local.ID)
	s.trackScheduled(c, local.ID)
	// 公開サーバーとそろった版として残す（次の提出で食い違いにしない）。
	if err := s.articles.SetRemoteUpdatedAt(ctx, local.ID, after.UpdatedAt); err != nil {
		c.Logger().Warnf("remote resolve proposal %s: remember remote updated_at: %v", local.ID, err)
	}
	return localUpdated
}

// sameRemoteText は、この PC の記事 a のタイトル・スラッグ・抜粋・本文が公開サーバーの記事 p と同じかを返す。
func sameRemoteText(a *article.Article, p *SyncPendingArticle) bool {
	return a.Title == p.Title && a.Slug == p.Slug && a.Excerpt == p.Excerpt && a.ContentMarkdown == p.ContentMarkdown
}
