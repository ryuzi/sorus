package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
	"sorus/internal/revision"
)

// 公開サーバーの同期 API のうち、AI アプリ（MCP）が公開サーバーの記事に出した変更案を PC の「届いた原稿」で扱うもの。
//
//   - fetch_pending は案の概要だけを一覧に添える（公開中の記事の Proposals では本文も案の中身も返さない）。
//   - fetch_proposal は記事1件と案の中身と記事の版（syncArticleVersion）を返す。読むだけ。
//   - resolve_proposal は案を記事に取り込むか破棄する。取り込みは、確かめた案の ID と差分を見せたときの記事の版を、記事の
//     書き込みと同じ1つのトランザクションで確かめ、案で変える項目だけを書き換え、案を消し、版の履歴（反映した人と AI 接続の
//     名前）を残す。どれかが違えば何も変えない。

// errProposalGone は、確かめた変更案が書き込みのトランザクションの中で見つからなかった（ほかの要求が先に反映・破棄した）ことを示す。
var errProposalGone = errors.New("server: proposal already resolved")

// syncArticleVersion は記事の版を返す。保存のたびに変わる更新日時（秒未満を含む）と、差分に出すタイトル・抜粋・本文から作る
// （時計の粗い環境で同じ時刻に2回保存されても、中身が違えば違う版になる）。PC は比べるだけで、中身は読まない。
func syncArticleVersion(updatedAt time.Time, title, excerpt, content string) string {
	h := sha256.New()
	for _, v := range []string{updatedAt.UTC().Format(time.RFC3339Nano), title, excerpt, content} {
		h.Write([]byte(v))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// syncProposalArticle は記事 id を fetch_proposal・resolve_proposal の応答の形（有効な編集中の印・確認待ちの変更案・版を添える）で
// 返す。ゴミ箱の記事と無い記事は nil。
func (s *Server) syncProposalArticle(c echo.Context, id string) (*SyncPendingArticle, error) {
	out := []SyncPendingArticle{}
	if err := s.db.SelectContext(c.Request().Context(), &out, syncPendingSelect+`WHERE a.id = ? AND a.status != ?`,
		id, article.StatusDeleted); err != nil {
		return nil, fmt.Errorf("server: sync proposal article: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	p := &out[0]
	if err := s.decorateSyncPending(c, p, clockNow()); err != nil {
		return nil, err
	}
	p.Version = syncArticleVersion(p.UpdatedAt, p.Title, p.Excerpt, p.ContentMarkdown)
	return p, nil
}

// syncFetchProposal は記事 article_id 1件を、本文・届いている変更案の中身・記事の版とともに返す（読むだけ）。記事か案が無ければ 404。
func (s *Server) syncFetchProposal(c echo.Context, req *SyncRequest) error {
	id, err := syncArticleIDFrom(req)
	if err != nil {
		return err
	}
	p, err := s.syncProposalArticle(c, id)
	if err != nil {
		return err
	}
	if p == nil {
		return echo.NewHTTPError(http.StatusNotFound, "記事が見つかりません")
	}
	if p.PendingProposal == nil {
		return syncNoProposal()
	}
	return c.JSON(http.StatusOK, SyncProposalResponse{Action: SyncActionFetchProposal, Article: *p})
}

// dropContents は一覧に添える変更案から中身（案を重ねた後のタイトル・抜粋・本文）を除き、概要だけにする。p が nil なら何もしない。
func (p *SyncProposalSummary) dropContents() {
	if p != nil {
		p.Title, p.Excerpt, p.ContentMarkdown = "", "", ""
	}
}

// syncNoProposal は、記事に確認待ちの変更案が無い（ほかの PC で反映・破棄された）ときの 404。
func syncNoProposal() error {
	return echo.NewHTTPError(http.StatusNotFound, "この記事に確認待ちの変更案はありません")
}

// syncProposalReplaced は、確かめた変更案が新しい案に置き換わっていたときの 409。
func syncProposalReplaced() error {
	return echo.NewHTTPError(http.StatusConflict, "確かめた変更案は、その後に届いた新しい案に置き換わりました。今の案を確かめてください")
}

// syncResolveProposal は記事 article_id に届いている AI アプリからの変更案を、proposal_action に従って記事に取り込む
// （accept）か、記事を変えずに破棄する（discard）。取り込みは acceptSyncProposal、破棄は案の ID を条件にした1回の削除で行う
// （破棄は記事を変えないため、記事の版は確かめない）。
//
// proposal_action が不正なら 400、proposal_id（取り込みでは base_version も）が無ければ 400（PC の更新を案内する）、記事や案が無ければ（先に反映・破棄されていても）404、proposal_id の案が新しい案に置き換わって
// いれば 409、base_version の後に記事が変わっていれば 409（SyncConflictCode。今の記事を添える）、ほかの人の編集中の印・
// 編集ロックがあれば 409 を返し、どれも何も変えない。応答の Article は操作した後の記事。
func (s *Server) syncResolveProposal(c echo.Context, claims *auth.Claims, req *SyncRequest) error {
	id, err := syncArticleIDFrom(req)
	if err != nil {
		return err
	}
	action := strings.TrimSpace(req.ProposalAction)
	if action != SyncProposalAccept && action != SyncProposalDiscard {
		return echo.NewHTTPError(http.StatusBadRequest,
			fmt.Sprintf("proposal_action には %s か %s を指定してください（指定: %q）", SyncProposalAccept, SyncProposalDiscard, req.ProposalAction))
	}
	base := strings.TrimSpace(req.BaseVersion)
	want := strings.TrimSpace(req.ProposalID)
	if want == "" || (action == SyncProposalAccept && base == "") {
		return echo.NewHTTPError(http.StatusBadRequest, "PC の SORUS が古いため、変更案を確かめられません。PC の SORUS を更新してください")
	}
	ctx := c.Request().Context()
	userID, err := s.syncUser(ctx, claims)
	if err != nil {
		return err
	}
	release, err := s.lockForSync(ctx, id, userID)
	if err != nil {
		return err
	}
	defer release()
	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return echo.NewHTTPError(http.StatusNotFound, "記事が見つかりません")
	} else if err != nil {
		return err
	}
	if err := checkSyncCheckout(a, syncActorName(claims), req.ClientID, req.Force, clockNow()); err != nil {
		return err
	}
	p, err := mcp.LoadProposal(ctx, s.db, id)
	if err != nil {
		return err
	}
	if p == nil {
		return syncNoProposal()
	}
	if want != p.ID {
		return syncProposalReplaced()
	}

	if action == SyncProposalAccept {
		if base != syncArticleVersion(a.UpdatedAt, a.Title, a.Excerpt, a.ContentMarkdown) {
			return s.syncConflict(c, a)
		}
		err = s.acceptSyncProposal(c, a, p, userID)
	} else {
		var ok bool
		if ok, err = mcp.DeleteProposal(ctx, s.db, id, p.ID); err == nil && !ok {
			err = errProposalGone
		}
	}
	switch {
	case errors.Is(err, errProposalGone):
		return syncNoProposal()
	case errors.Is(err, article.ErrChanged):
		// 読んでから書き込むまでの間に、記事が保存された（同じ招待の別の要求が先に反映したなど）。
		return s.syncProposalRaced(c, id, p.ID)
	case errors.Is(err, article.ErrInvalid):
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "変更案を取り込めませんでした。案の内容を確認してください")
	case err != nil:
		return fmt.Errorf("server: sync resolve proposal: %w", err)
	}

	out, err := s.syncProposalArticle(c, id)
	if err != nil {
		return err
	}
	if out == nil {
		return echo.NewHTTPError(http.StatusNotFound, "記事が見つかりません")
	}
	return c.JSON(http.StatusOK, SyncResolveProposalResponse{Action: SyncActionResolveProposal, ProposalAction: action, Article: *out})
}

// acceptSyncProposal は記事 a（ロックの中で読んだ記事）に変更案 p を取り込む。記事が a の版のまま（article.SaveIfUnchanged）で、
// 案が p の ID のまま残っているときだけ、同じ書き込みトランザクションで、案で変える項目だけを書き換え、案を消し、書き換える前と
// 後の版を残す（後の版のメモに AI 接続の名前、記録者に反映した人 userID）。違えば何も変えずに article.ErrChanged か
// errProposalGone を返す。公開日時と状態は変えない（予約中の記事は予約のまま）。翻訳の案で原文が変わっていた（確かめられない）
// ときは要更新の印を残す。
func (s *Server) acceptSyncProposal(c echo.Context, a *article.Article, p *mcp.Proposal, userID string) error {
	keepOutdated := false
	if ps := s.checkProposalSource(c, p, a); ps != nil {
		keepOutdated = ps.Status != sourceCurrent
	}
	next := p.Changes.Apply(*a)
	switch {
	case keepOutdated:
		next.IsOutdated = true
	case p.IsTranslation():
		next.IsOutdated = false
	}
	err := s.articles.SaveIfUnchanged(&next, a, func(ctx context.Context, conn *sqlx.Conn, now time.Time) error {
		ok, err := mcp.DeleteProposal(ctx, conn, a.ID, p.ID)
		if err != nil {
			return err
		}
		if !ok {
			return errProposalGone
		}
		if _, _, err := revision.SnapshotIn(ctx, conn, now, a, userID, "変更案を反映する前の版"); err != nil {
			return err
		}
		_, _, err = revision.SnapshotIn(ctx, conn, now, &next, userID, proposalComment("同期で変更案を取り込み", p))
		return err
	})
	if err != nil {
		return err
	}
	if next.Lang == "ja" && next.TranslationGroupID != "" && (a.Title != next.Title || a.ContentMarkdown != next.ContentMarkdown) {
		if err := s.articles.MarkTranslationsOutdated(c.Request().Context(), next.TranslationGroupID, next.ID); err != nil {
			c.Logger().Warnf("sync resolve proposal %s: mark translations outdated: %v", a.ID, err)
		}
	}
	s.reindexArticle(c, a.ID)
	s.trackScheduled(c, a.ID)
	return nil
}

// syncProposalRaced は、変更案を取り込む前に記事が保存されていたときの応答を返す。案が先に反映・破棄されていれば 404、
// 案が残っていれば（記事だけが変わった）今の記事を添えた 409（SyncConflictCode）。どちらも PC は案を残して最新の差分を見せる。
func (s *Server) syncProposalRaced(c echo.Context, id, proposalID string) error {
	p, err := mcp.LoadProposal(c.Request().Context(), s.db, id)
	if err != nil {
		return err
	}
	if p == nil || p.ID != proposalID {
		return syncNoProposal()
	}
	a, err := s.articles.GetByID(id)
	if err != nil {
		return err
	}
	return s.syncConflict(c, a)
}
