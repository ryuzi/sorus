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
//   - fetch_proposal は記事1件と案の中身と記事の版（syncArticleVersion）を返す。翻訳の案には原文の状態（変わった・確かめられない）を
//     添える。読むだけ。
//   - resolve_proposal は案を記事に取り込むか破棄する。取り込みは、記事の書き込みと同じ1つのトランザクションの中で、保存済みの行から
//     記事の版を計算し直して差分を見せたときの版と比べ、ほかの PC の編集中の印を確かめ、案の ID を条件に案を消し、案で変える項目だけを
//     書き換え、版の履歴（反映した人と AI 接続の名前）と翻訳の要更新の印を残す。どれかが違えば何も変えない。応答はそのトランザクションで
//     書いた記事。

// errProposalGone は、確かめた変更案が書き込みのトランザクションの中で見つからなかった（ほかの要求が先に反映・破棄した、
// 新しい案に置き換わった、記事がゴミ箱に移った）ことを示す。
var errProposalGone = errors.New("server: proposal already resolved")

// syncArticleVersion は記事の版を返す。保存のたびに変わる更新日時（秒未満を含む）と、差分に出すタイトル・抜粋・本文、翻訳の案なら
// 今の原文の印 source（mcp.SourceFingerprint。無ければ空）から作る（時計の粗い環境で同じ時刻に2回保存されても、中身が違えば
// 違う版になる。差分を見せた後に原文が変わっても違う版になる）。PC は比べるだけで、中身は読まない。
func syncArticleVersion(updatedAt time.Time, title, excerpt, content, source string) string {
	h := sha256.New()
	for _, v := range []string{updatedAt.UTC().Format(time.RFC3339Nano), title, excerpt, content, source} {
		h.Write([]byte(v))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// syncProposalArticle は記事 id を fetch_proposal・resolve_proposal（破棄）の応答の形（有効な編集中の印・確認待ちの変更案・版を
// 添える）で返す。ゴミ箱の記事と無い記事は nil。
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
	source := ""
	if p.PendingProposal != nil {
		source = p.PendingProposal.sourceSeen
	}
	p.Version = syncArticleVersion(p.UpdatedAt, p.Title, p.Excerpt, p.ContentMarkdown, source)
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
// （accept）か、記事を変えずに破棄する（discard）。取り込みは acceptSyncProposal、破棄は案の ID と「記事がゴミ箱に無い」ことを
// 条件にした1回の削除で行う（破棄は記事を変えないため、記事の版は確かめない）。
//
// proposal_action が不正なら 400、proposal_id（取り込みでは base_version も）が無ければ 400（PC の更新を案内する）、記事が無いか
// ゴミ箱にあれば 404、案が無ければ（先に反映・破棄されていても）404、proposal_id の案が新しい案に置き換わっていれば 409、
// base_version の後に記事（翻訳の案では原文も）が変わっていれば 409（SyncConflictCode。今の記事を添える）、ほかの PC の編集中の
// 印・編集ロックがあれば 409 を返し、どれも何も変えない。応答の Article は、取り込みではそのトランザクションで書いた記事、破棄では
// 案を消した後の記事。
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
	if errors.Is(err, article.ErrNotFound) || (err == nil && a.Status == article.StatusDeleted) {
		return echo.NewHTTPError(http.StatusNotFound, "記事が見つかりません")
	} else if err != nil {
		return err
	}
	actor := syncActorName(claims)
	if err := checkSyncCheckout(a, actor, req.ClientID, req.Force, clockNow()); err != nil {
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

	var written *SyncPendingArticle
	if action == SyncProposalAccept {
		written, err = s.acceptSyncProposal(c, a, p, userID, base, func(cur *article.Article, now time.Time) error {
			return checkSyncCheckout(cur, actor, req.ClientID, req.Force, now)
		})
	} else {
		var ok bool
		if ok, err = mcp.DeleteLiveProposal(ctx, s.db, id, p.ID); err == nil && !ok {
			err = errProposalGone
		}
	}
	var he *echo.HTTPError
	switch {
	case errors.Is(err, errProposalGone), errors.Is(err, article.ErrChanged):
		// 確かめてから書き込むまでの間に、案が消えた・置き換わった、記事が保存された・ゴミ箱に移った。
		return s.syncProposalRaced(c, id, p.ID)
	case errors.As(err, &he):
		// 書き込みのトランザクションの中で、ほかの PC の編集中の印が見つかった。
		return he
	case errors.Is(err, article.ErrInvalid):
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "変更案を取り込めませんでした。案の内容を確認してください")
	case err != nil:
		return fmt.Errorf("server: sync resolve proposal: %w", err)
	}
	if written == nil {
		if written, err = s.syncProposalArticle(c, id); err != nil {
			return err
		}
		if written == nil {
			return echo.NewHTTPError(http.StatusNotFound, "記事が見つかりません")
		}
	}
	return c.JSON(http.StatusOK, SyncResolveProposalResponse{Action: SyncActionResolveProposal, ProposalAction: action, Article: *written})
}

// acceptSyncProposal は記事 a（ロックの中で読んだ記事）に変更案 p を取り込み、書いた記事を応答の形で返す。base は差分を見せた
// ときの記事の版。書き込みと同じトランザクションの中で、保存済みの行（と翻訳の案なら原文）から版を計算し直して base と比べ、
// checkout（今の編集中の印を確かめる）を呼び、案が p の ID のまま残っていればそれを消し、案で変える項目だけを書き換え、
// 書き換える前と後の版を残し（後の版は抜粋だけの案でも必ず残す。メモに AI 接続の名前、記録者に反映した人 userID）、日本語の
// 原文のタイトルか本文が変われば同じグループの翻訳に要更新の印を付ける。違えば何も変えずに article.ErrChanged・errProposalGone・
// checkout のエラーを返す。公開日時と状態は変えない（予約中の記事は予約のまま）。翻訳の案で原文が変わっていた（確かめられない）
// ときは要更新の印を残す。
func (s *Server) acceptSyncProposal(c echo.Context, a *article.Article, p *mcp.Proposal, userID, base string,
	checkout func(cur *article.Article, now time.Time) error) (*SyncPendingArticle, error) {
	ps := s.checkProposalSource(c, p, a)
	seen := ""
	if ps != nil {
		seen = ps.Seen
	}
	if base != syncArticleVersion(a.UpdatedAt, a.Title, a.Excerpt, a.ContentMarkdown, seen) {
		return nil, article.ErrChanged
	}
	next := p.Changes.Apply(*a)
	switch {
	case ps != nil && ps.Status != sourceCurrent:
		next.IsOutdated = true
	case p.IsTranslation():
		next.IsOutdated = false
	}
	var names syncWrittenNames
	var stored *article.Article
	beforeProposalWrite(a.ID)
	err := s.articles.SaveIfUnchanged(&next, a, func(ctx context.Context, conn *sqlx.Conn, now time.Time) error {
		cur, err := article.GetByIDIn(ctx, conn, a.ID)
		if err != nil {
			return err
		}
		stored = cur
		curSeen, err := sourceFingerprintIn(ctx, conn, p)
		if err != nil {
			return err
		}
		if syncArticleVersion(cur.UpdatedAt, cur.Title, cur.Excerpt, cur.ContentMarkdown, curSeen) != base {
			return article.ErrChanged
		}
		if err := checkout(cur, now); err != nil {
			return err
		}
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
		if _, err := revision.RecordIn(ctx, conn, now, &next, userID, proposalComment("同期で変更案を取り込み", p)); err != nil {
			return err
		}
		if article.SourceChanged(a, &next) {
			if err := article.MarkTranslationsOutdatedIn(ctx, conn, next.TranslationGroupID, next.ID); err != nil {
				return err
			}
		}
		names, err = syncNamesIn(ctx, conn, next.CategoryID, next.AuthorID)
		return err
	})
	if err != nil {
		return nil, err
	}
	afterProposalWrite(a.ID)
	s.reindexArticle(c, a.ID)
	s.trackScheduled(c, a.ID)
	return syncWrittenArticle(&next, stored, names), nil
}

// beforeProposalWrite は変更案の取り込みで、記事を読んで版を確かめてから書き込みのトランザクションを始めるまでの間に呼ぶ。
// afterProposalWrite は書き込みをコミットした直後に呼ぶ（どちらもテストで、その間に別の保存などを割り込ませる）。
var beforeProposalWrite, afterProposalWrite = func(id string) {}, func(id string) {}

// sourceFingerprintIn は翻訳の案 p が訳した原文の、保存済みの今の印（mcp.SourceFingerprint）をトランザクション q の中で読む。
// 翻訳の案でない・原文の記録が無い・原文が無いときは空（checkProposalSource の Seen と同じ）。
func sourceFingerprintIn(ctx context.Context, q sqlx.QueryerContext, p *mcp.Proposal) (string, error) {
	if !p.IsTranslation() || p.SourceArticleID == "" {
		return "", nil
	}
	src, err := article.GetByIDIn(ctx, q, p.SourceArticleID)
	if errors.Is(err, article.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return mcp.SourceFingerprint(src), nil
}

// syncWrittenNames は書いた記事の応答に添える、カテゴリーのスラッグ・名前と執筆者の名前。
type syncWrittenNames struct {
	CategorySlug string `db:"category_slug"`
	CategoryName string `db:"category_name"`
	AuthorName   string `db:"author_name"`
}

// syncNamesIn はカテゴリー categoryID と執筆者 authorID の名前を、トランザクション q の中で読む（無ければ空）。
func syncNamesIn(ctx context.Context, q sqlx.QueryerContext, categoryID int64, authorID string) (syncWrittenNames, error) {
	var n syncWrittenNames
	err := sqlx.GetContext(ctx, q, &n, `SELECT
		COALESCE((SELECT slug FROM categories WHERE id = ?), '') AS category_slug,
		COALESCE((SELECT name FROM categories WHERE id = ?), '') AS category_name,
		COALESCE((SELECT COALESCE(NULLIF(display_name, ''), username) FROM users WHERE id = ?), '') AS author_name`,
		categoryID, categoryID, authorID)
	if err != nil {
		return n, fmt.Errorf("server: sync written names: %w", err)
	}
	return n, nil
}

// syncWrittenArticle は書き込みのトランザクションで保存した記事 a（article.Service の保存が反映した後の値）を、応答の形にする。
// 案は消した後のため添えない。編集中の印は、同じトランザクションで書き込む直前に読んだ行 stored のもの（記事の書き込みは印を変えない）。
func syncWrittenArticle(a, stored *article.Article, names syncWrittenNames) *SyncPendingArticle {
	parent, order := a.ParentID, a.SortOrder
	out := &SyncPendingArticle{
		ID: a.ID, Title: a.Title, Slug: a.Slug, ContentMarkdown: a.ContentMarkdown, Excerpt: a.Excerpt,
		FeaturedImage: a.FeaturedImage, IsOutdated: a.IsOutdated, Status: a.Status, Kind: a.Kind,
		Category: names.CategorySlug, CategoryName: names.CategoryName, AuthorID: a.AuthorID, AuthorName: names.AuthorName,
		CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt, PublishedAt: a.PublishedAt,
		Lang: a.Lang, TranslationGroupID: a.TranslationGroupID, SourceArticleID: a.SourceArticleID.String,
		ParentID: &parent, SortOrder: &order,
	}
	if stored.IsCheckedOut(clockNow()) {
		out.CheckedOutBy, out.CheckedOutAt, out.CheckedOutClient = stored.CheckedOutBy, stored.CheckedOutAt, stored.CheckedOutClient
	}
	out.Version = syncArticleVersion(a.UpdatedAt, a.Title, a.Excerpt, a.ContentMarkdown, "")
	return out
}

// syncProposalRaced は、変更案を取り込む・破棄する前に案か記事が変わっていたときの応答を返す。案が先に反映・破棄されていれば
// （記事がゴミ箱に移っていても）404、新しい案に置き換わっていれば 409、案が残っていれば（記事だけが変わった）今の記事を添えた
// 409（SyncConflictCode）。PC は 409 なら最新の差分を、404 なら「届いた原稿」を見せる。
func (s *Server) syncProposalRaced(c echo.Context, id, proposalID string) error {
	p, err := mcp.LoadProposal(c.Request().Context(), s.db, id)
	if err != nil {
		return err
	}
	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) || (err == nil && a.Status == article.StatusDeleted) || p == nil {
		return syncNoProposal()
	} else if err != nil {
		return err
	}
	if p.ID != proposalID {
		return syncProposalReplaced()
	}
	return s.syncConflict(c, a)
}
