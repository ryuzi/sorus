package server

import (
	"context"
	"errors"
	"net/http"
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
//     （この PC に案の写しや通知を残さない）。AI 機能が OFF の PC では、どちらにも案を出さず、差分の画面と反映・破棄も断る。
//   - 「差分を見て反映」の画面は fetch_proposal で案を1件読み、公開サーバーの今の記事との差分（翻訳の案なら原文の状態も）を
//     見せる。フォームには案の ID と記事の版を添える（JavaScript を使わなくても CSRF トークン付きのフォームで反映・破棄できる）。
//   - 反映（resolve_proposal の accept）は、公開サーバーが案の ID と記事の版を記事の書き込みと同じトランザクションで確かめる。
//     その後に記事か案（翻訳の案なら原文）が変わっていれば何も変えずに断るため、この PC は案を残したまま最新の差分を見せ直す。
//   - 反映できたら、この PC の同じ記事は項目ごとに混ぜない。最後に公開サーバーへ送った・受け取ったときから変わっていなければ
//     （同期する項目の印。article.Article.UnsentToRemote）、公開サーバーの記事全体で置き換える（replaceLocalWithRemote）。
//     変わっていれば（記録が無いときも）何も変えず、次にこの記事を送るときの食い違いの画面（base_updated_at の 409）で、
//     どちらを残すかを選んでもらう。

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
	flash := flashRemoteProposalApplied
	switch s.applyAcceptedToLocal(c, cfg, before, &out.Article) {
	case localUpdated:
		flash = flashRemoteProposalAppliedLocal
	case localUnsent:
		flash = flashRemoteProposalLocalUnsent
	case localFailed:
		flash = flashRemoteProposalLocalFailed
	}
	return c.Redirect(http.StatusSeeOther, "/admin/manuscripts?flash="+flash)
}

// remoteProposalFailure は公開サーバーの案の反映・破棄の失敗 err を、通知付きの移動にする。差分を見せた後に記事か案が
// 変わっていた（409）なら最新の差分の画面へ、案がもう無い（404）なら「届いた原稿」へ、公開サーバーが古ければ更新の案内を
// 添えて「届いた原稿」へ、ほかの PC で編集中なら差分の画面へ（そのわけを添えて）、それ以外（つながらないなど）は差分の画面へ戻す。
func (s *Server) remoteProposalFailure(c echo.Context, id string, err error) error {
	var re *remoteError
	isRemote := errors.As(err, &re)
	switch {
	case errors.Is(err, errRemoteServerOld):
		return c.Redirect(http.StatusSeeOther, "/admin/manuscripts?flash="+flashRemoteProposalServerOld)
	case isRemote && re.Status == http.StatusConflict && re.Code == SyncCheckedOutCode:
		return c.Redirect(http.StatusSeeOther, manuscriptProposalURL(id)+"?flash="+flashRemoteProposalCheckedOut)
	case isRemote && re.Status == http.StatusConflict:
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
	// localUpdated は、この PC の同じ記事を公開サーバーの記事全体で置き換えた。
	localUpdated
	// localUnsent は、この PC の同じ記事に公開サーバーへ送っていない変更がある（か、ほかの人がこの PC で編集中の）ため、
	// 何も変えなかった。次にこの記事を送るときに、食い違いの画面で選んでもらう。
	localUnsent
	// localFailed は、この PC の同じ記事を置き換えられなかった（読み書きの失敗）。何も変えていない。
	localFailed
)

// errLocalUnsent は、この PC の記事が最後に公開サーバーへ送った・受け取ったときから変わっている（記録が無いときも）ため、
// 置き換えなかったことを示す。
var errLocalUnsent = errors.New("server: the PC copy has edits not sent to the publish server")

// applyAcceptedToLocal は、公開サーバーで変更案を反映した結果 after（公開サーバーがその書き込みで保存した記事）を、この PC の
// 同じ記事に写す。before は反映する前の公開サーバーの記事（差分を見せた版。版のメモに AI 接続の名前を残すのに使う）。この PC の
// 記事が、最後に公開サーバーへ送った・受け取ったときから変わっていない（article.Article.UnsentToRemote が false）ときだけ、
// 公開サーバーの記事全体で置き換える（replaceLocalWithRemote。記録者は反映した人）。変わっている（送った・受け取った記録が
// 無い記事も含む）・この PC でほかの人が編集中なら何も変えない（localUnsent）。公開サーバーの反映は済んでいるため、この PC 側の
// 失敗はログに残して localFailed とする。
func (s *Server) applyAcceptedToLocal(c echo.Context, cfg remoteConfig, before, after *SyncPendingArticle) int {
	local, err := s.articles.GetByID(after.ID)
	switch {
	case errors.Is(err, article.ErrNotFound) || (err == nil && local.Status == article.StatusDeleted):
		return localNone
	case err != nil:
		c.Logger().Warnf("remote resolve proposal %s: load local article: %v", after.ID, err)
		return localFailed
	}
	unchanged := func(cur *article.Article) error {
		if cur.UnsentToRemote() {
			return errLocalUnsent
		}
		return nil
	}
	if err := unchanged(local); err != nil {
		return localResult(c, after.ID, err)
	}
	comment := proposalComment("公開サーバーで反映", &mcp.Proposal{Connection: before.PendingProposal.Connection})
	return localResult(c, after.ID, s.replaceLocalWithRemote(c, cfg, after, unchanged, comment))
}

// localResult は、この PC の記事を置き換えた結果 err を applyAcceptedToLocal の結果にする。
func localResult(c echo.Context, id string, err error) int {
	var he *echo.HTTPError
	switch {
	case err == nil:
		return localUpdated
	case errors.Is(err, errLocalUnsent), errors.Is(err, article.ErrChanged),
		errors.As(err, &he) && he.Code == http.StatusConflict:
		// 送っていない変更がある・確かめた後に保存された・この PC でほかの人が編集中。
		return localUnsent
	}
	c.Logger().Warnf("remote resolve proposal %s: update local article: %v", id, err)
	return localFailed
}

// replaceLocalWithRemote は、この PC の記事 p.ID を公開サーバーの記事 p 全体（タイトル・スラッグ・抜粋・本文・カテゴリー・
// 種類・言語・翻訳のグループと原文・アイキャッチ・親ページと並び順・公開日時（予約）・要更新の印）で置き換え、p の更新日時を
// 受け取った版の印とともに次の base_updated_at として残す（MarkSynced。公開サーバーの変更案の反映と、食い違いの画面の
// 「サーバー版を取り込む」で共通）。この PC での状態（公開中・校閲待ちなど）は変えない。本文・アイキャッチの画像を先に
// ダウンロードし、ロックを取ってから読み直した記事に check（nil 可）が通ったときだけ、1つの書き込みトランザクションで、置き換える
// 前の版と後の版（メモ comment、記録者は操作した人）を残し、日本語の原文のタイトルか本文が変われば同じグループの翻訳に要更新の印を付ける。ほかの人がこの PC で編集中なら 409、
// 読んだ後に保存されていれば article.ErrChanged を返し、何も変えない。
func (s *Server) replaceLocalWithRemote(c echo.Context, cfg remoteConfig, p *SyncPendingArticle, check func(*article.Article) error, comment string) error {
	ctx := c.Request().Context()
	user := currentUser(c)
	s.downloadRemoteImages(ctx, cfg, p.ContentMarkdown+"\n"+p.FeaturedImage)
	release, err := s.lockForSync(ctx, p.ID, user.ID)
	if err != nil {
		return err
	}
	defer release()
	local, err := s.articles.GetByID(p.ID)
	if err != nil {
		return err
	}
	if check != nil {
		if err := check(local); err != nil {
			return err
		}
	}
	next := *local
	if err := s.copyRemoteFields(ctx, &next, p); err != nil {
		return err
	}
	if err := s.applySyncHierarchy(ctx, &next, p.ParentID, p.SortOrder); err != nil {
		return err
	}
	next.FeaturedImage, next.PublishedAt, next.IsOutdated = p.FeaturedImage, p.PublishedAt, p.IsOutdated
	remoteUpdatedAt := p.UpdatedAt.UTC()
	err = s.articles.SaveIfUnchanged(&next, local, func(ctx context.Context, conn *sqlx.Conn, now time.Time) error {
		if _, _, err := revision.SnapshotIn(ctx, conn, now, local, user.ID, "公開サーバーの版に置き換える前の版"); err != nil {
			return err
		}
		if _, err := revision.RecordIn(ctx, conn, now, &next, user.ID, comment); err != nil {
			return err
		}
		if article.SourceChanged(local, &next) {
			return article.MarkTranslationsOutdatedIn(ctx, conn, next.TranslationGroupID, next.ID)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// 受け取った版（保存後の値）の印を、公開サーバーの更新日時とともに次の base_updated_at として残す。記録の前にこの PC で
	// 保存されても、印は受け取った版を表すため、その変更は送っていない変更として残る。
	if err := s.articles.MarkSynced(ctx, &next, remoteUpdatedAt); err != nil {
		c.Logger().Warnf("remote sync: remember the received version of article %s: %v", next.ID, err)
	}
	s.reindexArticle(c, next.ID)
	s.trackScheduled(c, next.ID)
	return nil
}
