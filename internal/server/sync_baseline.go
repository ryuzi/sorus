package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/i18n"
	"sorus/internal/lock"
	"sorus/internal/revision"
)

func wireArticle(a *article.Article, category string) SyncArticle {
	parent, order := syncHierarchyOf(a)
	return SyncArticle{
		ID: a.ID, Title: a.Title, Slug: a.Slug, Excerpt: a.Excerpt, ContentMarkdown: a.ContentMarkdown,
		Category: category, Kind: a.Kind, Status: a.Status, PublishedAt: a.PublishedAt,
		FeaturedImageURL: &a.FeaturedImage, Lang: a.Lang, TranslationGroupID: a.TranslationGroupID,
		SourceArticleID: a.SourceArticleID.String, IsOutdated: a.IsOutdated, ParentID: parent, SortOrder: order,
	}
}

func (a SyncArticle) fingerprint() string {
	if a.PublishedAt != nil {
		at := a.PublishedAt.UTC()
		a.PublishedAt = &at
	}
	b, err := json.Marshal(a)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (a SyncArticle) imageURL() string {
	if a.FeaturedImageURL == nil {
		return ""
	}
	return *a.FeaturedImageURL
}

// remoteSyncArticle は記事 a を、公開サーバーとやり取りする形にする。
func (s *Server) remoteSyncArticle(ctx context.Context, a *article.Article) (SyncArticle, error) {
	w, _, err := s.remoteArticlePayload(ctx, a)
	return w, err
}

// remoteArticlePayload は記事 a を公開サーバーへ送る形と、そのカテゴリの内容（wireCategory）を返す。
func (s *Server) remoteArticlePayload(ctx context.Context, a *article.Article) (SyncArticle, *SyncCategory, error) {
	category, err := wireCategory(ctx, s.db, a.CategoryID)
	if err != nil {
		return SyncArticle{}, nil, err
	}
	return wireArticle(a, category.UID), &category, nil
}

func storedSyncArticle(ctx context.Context, q sqlx.QueryerContext, id string) (*SyncPendingArticle, error) {
	var p SyncPendingArticle
	err := sqlx.GetContext(ctx, q, &p, syncPendingSelect+" WHERE a.id=?", id)
	return &p, err
}

// Check the saved article in the same transaction that records the baseline.
// A normalized or partially representable receive must roll back its revisions
// and its article row as well. category is the article's category on the server:
// on a receive it can differ from this PC's until a category deleted here is
// pushed (receiveCategory). Empty means they must match.
func recordTransfer(ctx context.Context, q dbConn, id, category, expected string, at time.Time, remoteAuthorID string) error {
	p, err := storedSyncArticle(ctx, q, id)
	if err != nil {
		return err
	}
	if category != "" {
		p.Category = category
	}
	if expected == "" || at.IsZero() || p.fingerprint() != expected {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "記事の内容が一致しないため同期できませんでした。カテゴリーやスラッグ、公開日時を確認してください")
	}
	_, err = q.ExecContext(ctx, `UPDATE articles SET remote_updated_at=?, remote_fingerprint=?,
		remote_author_id=COALESCE(NULLIF(?, ''), remote_author_id) WHERE id=?`, at.UTC(), expected, remoteAuthorID, id)
	return err
}

// Receipt timestamps can come from an older database with a different time
// zone or SQLite date representation. Compare instants after decoding them.
func checkReceipt(ctx context.Context, q sqlx.QueryerContext, a *article.Article) error {
	var saved struct {
		Fingerprint string     `db:"remote_fingerprint"`
		UpdatedAt   *time.Time `db:"remote_updated_at"`
	}
	if err := sqlx.GetContext(ctx, q, &saved, "SELECT remote_fingerprint, remote_updated_at FROM articles WHERE id=?", a.ID); err != nil {
		return err
	}
	if saved.Fingerprint != a.RemoteFingerprint || !equalSyncDate(saved.UpdatedAt, a.RemoteUpdatedAt) {
		return article.ErrChanged
	}
	return nil
}

// 同じ内容の原稿を受け取るときは記事の版を増やさず、同期の記録だけを更新する。p を読んだ接続 cfg が変わっていれば何もしない（inRemoteTx）。
func (s *Server) refreshMatchingRemoteReceipt(ctx context.Context, cfg remoteConfig, p *SyncPendingArticle, local *article.Article, userID string) error {
	return s.inRemoteTx(ctx, cfg, func(tx *sqlx.Conn) error {
		if err := s.locker.RequireHeldIn(ctx, tx, local.ID, userID); err != nil {
			return err
		}
		current, err := storedSyncArticle(ctx, tx, local.ID)
		if err != nil {
			return err
		}
		if (&article.Article{CheckedOutBy: current.CheckedOutBy, CheckedOutAt: current.CheckedOutAt}).IsCheckedOut(s.now()) ||
			current.fingerprint() != p.fingerprint() {
			return article.ErrChanged
		}
		if err := checkReceipt(ctx, tx, local); err != nil {
			return err
		}
		return recordTransfer(ctx, tx, p.ID, p.Category, p.fingerprint(), p.UpdatedAt, p.AuthorID)
	})
}

func equalSyncDate(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// A full send can assign a different slug. Adopt it and the server's receipt
// together, provided no local edit or newer receipt arrived during the send.
// The server already accepted, so a concurrent local save is a 409 that asks
// for the next send to show the difference (same wording family as receive).
// cfg is the connection the article was sent to (inSentTx).
func (s *Server) acceptSend(ctx context.Context, cfg remoteConfig, a *article.Article, sent SyncArticle, res SyncSubmitResponse) error {
	const sentMeanwhile = "公開サーバーへは送れました。送っている間にこの PC でも保存されたため、次に送るときに内容を確認してください"
	version := a.Version
	err := s.inSentTx(ctx, cfg, func(tx *sqlx.Conn) error {
		cur, err := storedSyncArticle(ctx, tx, a.ID)
		if err != nil {
			return err
		}
		if cur.fingerprint() != sent.fingerprint() || res.Article.ID != a.ID {
			return echo.NewHTTPError(http.StatusConflict, sentMeanwhile)
		}
		if err := checkReceipt(ctx, tx, a); err != nil {
			if errors.Is(err, article.ErrChanged) {
				return echo.NewHTTPError(http.StatusConflict, sentMeanwhile)
			}
			return err
		}
		// スラッグを付け直すときは記事の版も進め、付け直す前に開いた編集画面からの保存（SaveIfUnchanged）を古い保存として断る。
		if a.Slug != res.Article.Slug {
			if err := tx.GetContext(ctx, &version, "UPDATE articles SET slug=?, version = version + 1 WHERE id=? RETURNING version", res.Article.Slug, a.ID); err != nil {
				if strings.Contains(err.Error(), "UNIQUE constraint failed") {
					return echo.NewHTTPError(http.StatusConflict, sentMeanwhile)
				}
				return err
			}
		}
		if err := recordTransfer(ctx, tx, a.ID, "", res.Fingerprint, res.Article.UpdatedAt, ""); err != nil {
			return err
		}
		return recordSentBaseline(ctx, tx, a.ID, &res.Article.UpdatedAt, res.Fingerprint)
	})
	if err != nil {
		return err
	}
	if a.Slug != res.Article.Slug {
		s.reindex(s.echo.Logger, a.ID)
	}
	a.Slug, a.Version = res.Article.Slug, version
	a.RemoteUpdatedAt, a.RemoteFingerprint = &res.Article.UpdatedAt, res.Fingerprint
	return nil
}

// acceptDraftSync は、記事 a を下書きとして公開サーバーへ送った（save_draft）応答 res の版（更新日時と印）を、次に送るときの照合の
// 基準にする。公開サーバーの今の記事は、この送信で保存したものなので、送っている間にこの PC で保存されていても基準にする（その
// 保存は、基準の上に重ねた送っていない変更として次に送る。基準を古いままにすると、次の送信が自分の下書きとの食い違いになる）。
// 記事の内容は書き換えない。公開サーバーがスラッグを付け直したときだけ、送った後にこの PC で保存されていなければ、そのスラッグを
// 使い（版も進め、付け直す前に開いた編集画面からの保存を古い保存として断る）、adopted を返す。公開サーバーが送った内容と違う形で
// 保存した項目があれば、この PC の記事は基準と違う（送っていない変更がある）ままになり、次の下書きの同期で送り直す。
// 送っている間に別の受け取り・送信が新しい基準を記録していたら、それを上書きしない（acceptUnpublish と同じ）。cfg は送った接続（inSentTx）。
func (s *Server) acceptDraftSync(ctx context.Context, cfg remoteConfig, a *article.Article, sent SyncArticle, res SyncSubmitResponse) (adopted bool, err error) {
	if res.Article.ID != a.ID || res.Fingerprint == "" || res.Article.UpdatedAt.IsZero() {
		return false, errors.New("server: draft sync: the response has no baseline")
	}
	version, kept := a.Version, false
	err = s.inSentTx(ctx, cfg, func(tx *sqlx.Conn) error {
		if err := checkReceipt(ctx, tx, a); err != nil {
			if errors.Is(err, article.ErrChanged) {
				kept = true
				return nil
			}
			return err
		}
		cur, err := storedSyncArticle(ctx, tx, a.ID)
		if err != nil {
			return err
		}
		if a.Slug != res.Article.Slug && cur.fingerprint() == sent.fingerprint() {
			err := tx.GetContext(ctx, &version, "UPDATE articles SET slug=?, version = version + 1 WHERE id=? RETURNING version", res.Article.Slug, a.ID)
			switch {
			case err == nil:
				adopted = true
			case strings.Contains(err.Error(), "UNIQUE constraint failed"):
				// この PC のほかの記事が同じスラッグを使っている。この PC のスラッグのまま次に送り直す。
			default:
				return err
			}
		}
		return recordSentBaseline(ctx, tx, a.ID, &res.Article.UpdatedAt, res.Fingerprint)
	})
	if err != nil || kept {
		return false, err
	}
	if adopted {
		s.reindex(s.echo.Logger, a.ID)
		a.Slug, a.Version = res.Article.Slug, version
	}
	a.RemoteUpdatedAt, a.RemoteFingerprint = &res.Article.UpdatedAt, res.Fingerprint
	return adopted, nil
}

// acceptUnpublish は、公開サーバーで記事 a を下書きに戻した応答 res（下書きにした後の更新日時と印）を、次に送るときの照合の基準に
// する。公開サーバーの記事は取り下げる前の基準から状態だけが変わったものなので、直後に直して公開しても食い違いにならない（ほかの人が
// その後に変えれば、今までどおり食い違いになる）。取り下げる前に読んだ基準（a）が保存したままのときだけ書き換え、その間に届いた
// 新しい基準は上書きしない。PC の記事の書き込み（下書き・ゴミ箱）とは別に、公開サーバーの記事の状態として先に記録する。
func (s *Server) acceptUnpublish(ctx context.Context, cfg remoteConfig, a *article.Article, res SyncPublishResponse) error {
	if res.Article.ID != a.ID || res.Fingerprint == "" || res.Article.UpdatedAt.IsZero() {
		return errors.New("server: remote unpublish: the response has no baseline")
	}
	return s.replaceSentBaseline(ctx, cfg, a, &res.Article.UpdatedAt, res.Fingerprint)
}

// replaceSentBaseline は、記事 a の照合の基準が読んだときのままなら、公開サーバー cfg の応答の at・fingerprint に書き換える（公開サーバーに
// 写しが無ければ nil と空）。その間に届いた新しい基準は上書きしない。
func (s *Server) replaceSentBaseline(ctx context.Context, cfg remoteConfig, a *article.Article, at *time.Time, fingerprint string) error {
	kept := false
	err := s.inSentTx(ctx, cfg, func(tx *sqlx.Conn) error {
		if err := checkReceipt(ctx, tx, a); err != nil {
			if errors.Is(err, article.ErrChanged) {
				kept = true
				return nil
			}
			return err
		}
		return recordSentBaseline(ctx, tx, a.ID, at, fingerprint)
	})
	if err != nil || kept {
		return err
	}
	a.RemoteUpdatedAt, a.RemoteFingerprint = at, fingerprint
	return nil
}

// recordSentBaseline は、この PC から送った記事 id の照合の基準を、at・fingerprint にする。送った記事は、ほかの執筆者の記事を受け取っただけの
// 写しではなくなる（公開サーバーで取り下げられても、裏の同期は消さない。markRemoteMirror）。
func recordSentBaseline(ctx context.Context, q dbConn, id string, at *time.Time, fingerprint string) error {
	var stored any
	if at != nil {
		stored = at.UTC()
	}
	_, err := q.ExecContext(ctx, "UPDATE articles SET remote_updated_at=?, remote_fingerprint=?, remote_mirror=0 WHERE id=?", stored, fingerprint, id)
	return err
}

// applyWire は記事 a を、送られた記事 w の内容にする。カテゴリは、記事を保存するトランザクションの中で決める（公開サーバーは
// syncArticleCategory、PC は receiveCategory）。
func (s *Server) applyWire(ctx context.Context, a *article.Article, w SyncArticle) error {
	if w.FeaturedImageURL == nil || w.ParentID == nil || w.SortOrder == nil {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "記事の一部が届いていません。もう一度同期してください")
	}
	if w.SourceArticleID != "" {
		var exists bool
		if err := s.db.GetContext(ctx, &exists, "SELECT EXISTS (SELECT 1 FROM articles WHERE id=?)", w.SourceArticleID); err != nil {
			return err
		}
		if !exists {
			return echo.NewHTTPError(http.StatusUnprocessableEntity, "翻訳元の記事が見つかりません。先に原文を同期してください")
		}
	}
	a.Title, a.Slug, a.ContentMarkdown, a.Excerpt = w.Title, w.Slug, w.ContentMarkdown, w.Excerpt
	a.Status, a.PublishedAt, a.Kind, a.Lang = w.Status, w.PublishedAt, w.Kind, w.Lang
	a.TranslationGroupID = w.TranslationGroupID
	a.SourceArticleID = sql.NullString{String: w.SourceArticleID, Valid: w.SourceArticleID != ""}
	a.IsOutdated, a.FeaturedImage, a.ParentID, a.SortOrder = w.IsOutdated, w.imageURL(), *w.ParentID, *w.SortOrder
	return nil
}

// receiveArticle は公開サーバーの記事 p で、この PC の記事 local を置き換える（local が nil なら新しく作る）。既存の記事を置き換える
// ときは、呼び出し側が userID で編集ロックを獲得しておく。保存と同じトランザクションの中で、userID がまだ有効な編集ロックを
// 持っているか（強制解除・失効・ほかの人の獲得が無いか）と、ほかの PC の有効な編集中の印（チェックアウト）が無いかを確かめ直し、
// どちらかが崩れていれば何も変えずに 409 を返す（この PC の記事の内容と同期の記録はそのまま残る）。
//
// expectedFP は受け取りを許す、保存済みの記事の指紋。nil なら呼び出し側が既に確かめた（取り込みの経路）。
// そうでなければ、保存と同じトランザクションの中で保存済みの行と比べ、違えば（送った・受け取った後に
// この PC で保存された）置き換えずに errLocalUnsent を返す。空の指紋は、同期の記録が無い記事のため、
// 保存済みの行と合わず、同じく置き換えない。
//
// 保存は、p を読んだ接続 cfg が変わっていないときだけ行う（whileConnected。変わっていれば errRemoteChanged）。
func (s *Server) receiveArticle(ctx context.Context, cfg remoteConfig, p *SyncPendingArticle, local *article.Article, userID, comment string, expectedFP *string) error {
	next := article.Article{ID: p.ID, AuthorID: userID}
	if local != nil {
		next = *local
	}
	next.LastEditedBy = userID
	if err := s.applyWire(ctx, &next, p.SyncArticle); err != nil {
		return err
	}
	before := func(ctx context.Context, conn *sqlx.Conn, saving *article.Article) error {
		category := func() (err error) {
			saving.CategoryID, err = receiveCategory(ctx, conn, p.CategoryContent)
			return err
		}
		if local == nil {
			return category()
		}
		if err := s.locker.RequireHeldIn(ctx, conn, p.ID, userID); err != nil {
			return err
		}
		if held, err := article.GetByIDIn(ctx, conn, p.ID); err != nil {
			return err
		} else if held.IsCheckedOut(s.now()) {
			return echo.NewHTTPError(http.StatusConflict, checkedOutErrorMessage(held.CheckedOutBy, "取り込み"))
		}
		if err := checkReceipt(ctx, conn, local); err != nil {
			return err
		}
		if expectedFP != nil {
			cur, err := storedSyncArticle(ctx, conn, p.ID)
			if err != nil {
				return err
			}
			if cur.fingerprint() != *expectedFP {
				return errLocalUnsent
			}
		}
		if _, _, err := revision.SnapshotIn(ctx, conn, saving.UpdatedAt, local, userID, "公開サーバーから取り込む前の版"); err != nil {
			return err
		}
		// カテゴリを揃えると保存済みの記事の指紋も変わりうるため、上の照合の後に行う。
		return category()
	}
	after := func(ctx context.Context, conn *sqlx.Conn, saved *article.Article) error {
		if err := recordTransfer(ctx, conn, p.ID, p.Category, p.fingerprint(), p.UpdatedAt, p.AuthorID); err != nil {
			return err
		}
		if local == nil && p.AuthorID != "" && p.AuthorID != remoteOwnAuthorID(cfg.Token, s.now()) {
			if err := markRemoteMirror(ctx, conn, p.ID); err != nil {
				return err
			}
		}
		if _, err := revision.RecordIn(ctx, conn, saved.UpdatedAt, saved, userID, comment); err != nil {
			return err
		}
		if local != nil && article.SourceChanged(local, &next) {
			return article.MarkTranslationsOutdatedIn(ctx, conn, next.TranslationGroupID, next.ID)
		}
		return nil
	}
	err := s.whileConnected(cfg, func() error { return s.articles.SaveTransfer(ctx, &next, local, true, before, after) })
	switch {
	case errors.Is(err, lock.ErrNotLockHolder):
		if info, cerr := s.locker.Check(ctx, p.ID, userID); cerr == nil && info.IsLocked && !info.IsOwnLock {
			return echo.NewHTTPError(http.StatusConflict, i18n.Translate(string(i18n.JA), "remote_local_locked", info.UserName))
		}
		return echo.NewHTTPError(http.StatusConflict, "編集ロックが失効または解除されたため取り込めませんでした。もう一度取り込んでください")
	case errors.Is(err, article.ErrReservedSlug):
		return echo.NewHTTPError(http.StatusUnprocessableEntity, i18n.Translate(string(i18n.JA), "reserved_page_slug", next.Slug))
	case errors.Is(err, article.ErrInvalidParent), errors.Is(err, article.ErrHasChildPages):
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "親ページを設定できません。先に親ページを取り込み、階層を確認してください")
	case errors.Is(err, article.ErrInvalid):
		return echo.NewHTTPError(http.StatusUnprocessableEntity, "この PC に同じ状態で記事を保存できません。公開日時や固定ページの設定を確認してください")
	}
	return err
}
