package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// 公開サーバーに届いていない記事の判定。
//
// この PC で公開中・予約中の記事・固定ページのうち、公開サーバーと最後にそろえた版（articles.remote_fingerprint と、添付資料の記録
// remote_shared_attachments）と違うものを、届いていない記事として数える。つなぐ前に公開した記事・静的サイトから切り替える前の記事・
// 取り込んだ記事・AI アプリが公開した記事・直した記事を、どの経路で変わったかを問わずに、この1つの判定で見つける。
//
// 送るのに失敗した操作の記録（remote_dirty_articles）は、判定では分からないこと（失敗の理由・取り下げ・削除）だけに使い、記録のある記事を
// 判定で数え直さない（pendingRemoteArticles）。

// contentUnsent は、記事の今の内容の印 fingerprint が、最後にそろえた版の印 baseline（まだ一度もそろえていなければ空）と違うか。
func contentUnsent(fingerprint, baseline string) bool {
	return baseline == "" || fingerprint != baseline
}

// remoteContentCache は、公開中・予約中の記事の内容の印の覚え書き。印を作るには本文まで読むため、画面を開くたびに全部の記事を読み直さない
// よう、変わった記事だけを読む。
type remoteContentCache struct {
	mu    sync.Mutex
	marks map[string]contentMark
}

// contentMark は記事の内容の印と、それを作ったときの記事の版。記事を変える書き込みは必ず版を進める。カテゴリの印（uid）は記事の版と別に
// 変わるため、いっしょに覚える。
type contentMark struct {
	version                int64
	updatedAt, categoryUID string
	fingerprint            string
}

// unsentArticles は、公開サーバーに届いていない公開中・予約中の記事・固定ページを返す。
func (s *Server) unsentArticles(ctx context.Context) ([]remoteDirtyArticle, error) {
	var rows []struct {
		ID          string    `db:"id"`
		Title       string    `db:"title"`
		Version     int64     `db:"version"`
		UpdatedAt   time.Time `db:"updated_at"`
		UpdatedText string    `db:"updated_text"`
		Baseline    string    `db:"remote_fingerprint"`
		CategoryUID string    `db:"category_uid"`
	}
	if err := s.db.SelectContext(ctx, &rows, `SELECT a.id, a.title, a.version, a.updated_at, CAST(a.updated_at AS TEXT) AS updated_text,
			a.remote_fingerprint, COALESCE(c.uid, '') AS category_uid
		FROM articles a LEFT JOIN categories c ON c.id = a.category_id WHERE a.status = ?`, article.StatusPublished); err != nil {
		return nil, fmt.Errorf("server: unsent articles: %w", err)
	}
	var files []struct {
		ID        string `db:"id"`
		ArticleID string `db:"article_id"`
	}
	if err := s.db.SelectContext(ctx, &files, `SELECT at.id, at.article_id FROM attachments at JOIN articles a ON a.id = at.article_id
		WHERE a.status = ? ORDER BY at.id`, article.StatusPublished); err != nil {
		return nil, fmt.Errorf("server: unsent articles: attachments: %w", err)
	}
	attached := make(map[string][]string)
	for _, f := range files {
		if syncAttachmentIDPattern.MatchString(f.ID) { // 送らない添付資料（localAttachmentsFor）は比べない。
			attached[f.ArticleID] = append(attached[f.ArticleID], f.ID)
		}
	}
	shared := s.loadSharedRemoteAttachments()

	cache := &s.remoteContent
	cache.mu.Lock()
	defer cache.mu.Unlock()
	marks := make(map[string]contentMark, len(rows))
	var unsent []remoteDirtyArticle
	for _, r := range rows {
		differs := r.Baseline == "" || !slices.Equal(attached[r.ID], slices.Sorted(slices.Values(shared[r.ID])))
		if r.Baseline != "" { // 一度もそろえていなければ、内容を読むまでもなく届いていない。
			mark, known := cache.marks[r.ID]
			if !known || mark.version != r.Version || mark.updatedAt != r.UpdatedText || mark.categoryUID != r.CategoryUID {
				stored, err := storedSyncArticle(ctx, s.db, r.ID)
				if err != nil {
					return nil, fmt.Errorf("server: unsent articles: read %s: %w", r.ID, err)
				}
				mark = contentMark{version: r.Version, updatedAt: r.UpdatedText, categoryUID: r.CategoryUID, fingerprint: stored.fingerprint()}
			}
			marks[r.ID] = mark
			differs = differs || contentUnsent(mark.fingerprint, r.Baseline)
		}
		if differs {
			unsent = append(unsent, remoteDirtyArticle{ID: r.ID, Title: r.Title, Op: remoteArticlePublish, UpdatedAt: r.UpdatedAt})
		}
	}
	cache.marks = marks
	return unsent, nil
}

// pendingRemoteArticles は、画面に出す、公開サーバーへ未反映の記事を返す。送るのに失敗した操作の記録と、届いていない記事
// （unsentArticles）のうち、sender で送れるもの。
//
// 公開サーバーの公開済みの記事を、いまの接続でまだそろえ終えていない間（alignedWith）は、もう届いている記事も、前の公開サーバーにだけ届いた
// 記事もあるかもしれないため、判定では数えない（comparePublished がそろえる）。
func (s *Server) pendingRemoteArticles(ctx context.Context, sender remoteSender) map[string]remoteDirtyArticle {
	items := sender.articles(s.activeRemoteDirtyArticles())
	if !sender.Content || !s.remotePublishActive() || !s.alignedWith(s.loadRemoteConfig()) {
		return items
	}
	unsent, err := s.unsentArticles(ctx)
	if err != nil {
		s.echo.Logger.Warnf("%v", err)
	}
	for _, a := range unsent {
		// 下書きだったときの同期の記録は、公開した内容が届いていないことを表さない。
		if item, recorded := items[a.ID]; !recorded || item.automatic() {
			items[a.ID] = a
		}
	}
	return items
}

// comparePublished は、公開サーバーの公開済みの記事を、いまの接続でまだそろえ終えていなければ、公開サーバーの ID を確かめてからそろえ始める
// （SyncPublishedFromRemote。設定も受け取り、画像の取り込みも始める）。つないでから・起動してから初めてなら、開いた画面に未反映のものを出せる
// よう、少しだけ終わりを待つ（checkRemote と同じ）。応答が無ければ、画像は待たない。
func (s *Server) comparePublished(ctx context.Context, user *auth.User) {
	if s.alignedWith(s.loadRemoteConfig()) {
		return
	}
	first := !s.remoteSync.pulled(remoteJobBackgroundSync)
	done := s.startRemotePull(remoteJobBackgroundSync, func() <-chan struct{} { return s.StartRemoteBackgroundSync(user) })
	if first && waitRemotePull(ctx, done, remoteSettingsViewWait) {
		waitRemotePull(ctx, s.startRemoteMediaPull(), remoteMediaViewWait)
	}
}

// articlesToSend は、未反映の記事 items のうち、公開サーバーへ公開として送れば届くものの ID を、送る順（公開日時の古い順。同じ組に
// 親ページ・翻訳の原文があれば、その後）に返す。
func (s *Server) articlesToSend(ctx context.Context, items map[string]remoteDirtyArticle) ([]string, error) {
	ids := []string{}
	for id, item := range items {
		if item.Op == remoteArticlePublish && item.RemoteAction == "" && item.Retryable() {
			ids = append(ids, id)
		}
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	var rows []syncDependency
	if err := s.db.SelectContext(ctx, &rows, `SELECT id, COALESCE(parent_id, '') AS parent_id, COALESCE(source_article_id, '') AS source_article_id
		FROM articles WHERE status = ? AND id IN (SELECT value FROM json_each(?)) ORDER BY julianday(published_at), id`,
		article.StatusPublished, string(raw)); err != nil {
		return nil, fmt.Errorf("server: articles to send: %w", err)
	}
	return dependenciesFirst(rows), nil
}
