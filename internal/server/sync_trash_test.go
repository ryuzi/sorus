package server

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// trashTestArticle は公開サーバーに状態 state の記事（kind が page なら固定ページ）を作り、ID を返す。
func trashTestArticle(t *testing.T, e *syncEnv, state string, kind article.Kind, authorID string) string {
	t.Helper()
	a := article.Article{Title: "ゴミ箱の確認 " + state + " " + string(kind), ContentMarkdown: "本文", Kind: kind, AuthorID: authorID}
	switch state {
	case "draft":
		a.Status = article.StatusDraft
	case "review":
		a.Status = article.StatusReview
	case "published":
		a.Status, a.PublishedAt = article.StatusPublished, ago(time.Hour)
	case "scheduled":
		future := time.Now().UTC().Add(24 * time.Hour)
		a.Status, a.PublishedAt = article.StatusPublished, &future
	default:
		t.Fatalf("unknown state %q", state)
	}
	return seedArticle(t, e.db, a)
}

// syncBodyCode は同期 API のエラー応答 {"code": ...} の理由の種類を返す。
func syncBodyCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	return decodeSync[struct {
		Code string `json:"code"`
	}](t, rec).Code
}

func trashRequest(t *testing.T, e *syncEnv, id, clientID string, force bool) SyncRequest {
	t.Helper()
	p, err := storedSyncArticle(t.Context(), e.db, id)
	if err != nil {
		t.Fatal(err)
	}
	return SyncRequest{Action: SyncActionDeleteArticle, ArticleID: id, ClientID: clientID, Force: force,
		BaseUpdatedAt: &p.UpdatedAt, BaseFingerprint: p.fingerprint()}
}

func TestSyncTrashRequiresReviewedVersion(t *testing.T) {
	t.Parallel()
	e := newSyncEnv(t)
	editor := e.token("編集者", auth.RoleEditor)
	for _, tc := range []string{"no time", "no fingerprint", "stale version", "changed content"} {
		t.Run(tc, func(t *testing.T) {
			id := trashTestArticle(t, e, "published", article.KindPost, "")
			req := trashRequest(t, e, id, "pc", true)
			switch tc {
			case "no time":
				req.BaseUpdatedAt = nil
			case "no fingerprint":
				req.BaseFingerprint = ""
			case "stale version": // 更新日時だけが古いときは受け付ける（TestSyncBaseIsComparedByContent）。
				at := req.BaseUpdatedAt.Add(-time.Second)
				req.BaseUpdatedAt = &at
				if _, err := e.db.Exec("UPDATE articles SET content_markdown = '後の版' WHERE id = ?", id); err != nil {
					t.Fatal(err)
				}
			case "changed content":
				if _, err := e.db.Exec("UPDATE articles SET title = '同時刻の別の版' WHERE id = ?", id); err != nil {
					t.Fatal(err)
				}
			}
			before := e.getArticle(id)
			rec := e.call(editor, req)
			expectSyncStatus(t, rec, http.StatusConflict)
			conflict := decodeSync[SyncConflictResponse](t, rec)
			if conflict.Code != SyncConflictCode || conflict.Article.Title != before.Title || !conflict.ServerUpdatedAt.Equal(before.UpdatedAt) {
				t.Errorf("conflict = %+v", conflict)
			}
			if got := e.getArticle(id); got.Status != before.Status || got.Version != before.Version {
				t.Errorf("stale forced delete changed the article: %+v", got)
			}
		})
	}
}

func TestSyncTrashRechecksBeforeWrite(t *testing.T) {
	e := newSyncEnv(t)
	editor := e.token("編集者", auth.RoleEditor)
	id := trashTestArticle(t, e, "draft", article.KindPost, "")
	req := trashRequest(t, e, id, "pc", false)
	setSyncWriteHook(t, func(id string) {
		if _, err := e.db.Exec("UPDATE articles SET title = '別の PC で変更' WHERE id = ?", id); err != nil {
			t.Fatal(err)
		}
	})
	rec := e.call(editor, req)
	expectSyncStatus(t, rec, http.StatusConflict)
	if syncBodyCode(t, rec) != SyncConflictCode || e.getArticle(id).Status != article.StatusDraft {
		t.Fatalf("delete after concurrent change = %s", rec.Body)
	}
	setSyncWriteHook(t, func(id string) {
		if _, err := e.db.Exec("UPDATE articles SET locked_by = NULL, locked_at = NULL WHERE id = ?", id); err != nil {
			t.Fatal(err)
		}
	})
	rec = e.call(editor, trashRequest(t, e, id, "pc", false))
	expectSyncStatus(t, rec, http.StatusConflict)
	if e.getArticle(id).Status != article.StatusDraft {
		t.Fatal("deleted after losing the write lock")
	}
}

func TestSyncTrashUnpublishedOnlyWithEditorInvite(t *testing.T) {
	t.Parallel()
	e := newSyncEnv(t)
	editor := e.token("共有の編集者", auth.RoleEditor)
	for _, state := range []string{"published", "scheduled"} {
		id := trashTestArticle(t, e, state, article.KindPage, "")
		req := trashRequest(t, e, id, "pc", true)
		rec := e.call(editor, map[string]any{
			"action": req.Action, "article_id": id, "force": true, "unpublished_only": true,
			"base_updated_at": req.BaseUpdatedAt, "base_fingerprint": req.BaseFingerprint,
		})
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusConflict {
			t.Errorf("%s: HTTP %d %s", state, rec.Code, rec.Body)
		}
		if got := e.getArticle(id); got.Status != article.StatusPublished || got.PublishedAt == nil {
			t.Errorf("%s changed by unpublished_only: %+v", state, got)
		}
	}
}

func pendingAndPublishedIDs(t *testing.T, e *syncEnv, tok string) []string {
	t.Helper()
	rec := e.call(tok, SyncRequest{Action: SyncActionFetchPending})
	expectSyncStatus(t, rec, http.StatusOK)
	pending := decodeSync[SyncPendingResponse](t, rec)
	var ids []string
	for _, list := range [][]SyncPendingArticle{pending.Articles, pending.Scheduled, pending.Drafts, pending.Proposals} {
		ids = append(ids, pendingIDs(list)...)
	}
	rec = e.call(tok, SyncRequest{Action: SyncActionFetchPublished, Limit: 100})
	expectSyncStatus(t, rec, http.StatusOK)
	for _, p := range decodeSync[SyncPublishedResponse](t, rec).Articles {
		ids = append(ids, p.ID)
	}
	return ids
}

// delete_article は下書き・校閲待ち・公開中・予約中の記事と固定ページを公開サーバーのゴミ箱へ移し、公開サイト・
// 「届いた原稿」（fetch_pending）・公開済み一覧（fetch_published）から外す。編集中の印と予約の未来の公開日時は消す。
// 記事が無い・すでにゴミ箱にあるときは何も変えずに成功を返す。
func TestSyncDeleteArticle(t *testing.T) {
	t.Parallel()
	e := newSyncEnv(t)
	editor := e.token("編集長", auth.RoleEditor)
	for _, kind := range []article.Kind{article.KindPost, article.KindPage} {
		for _, state := range []string{"draft", "review", "published", "scheduled"} {
			t.Run(string(kind)+"/"+state, func(t *testing.T) {
				id := trashTestArticle(t, e, state, kind, "")
				if err := e.server.articles.SetCheckout(t.Context(), id, "編集長", "pc-editor", time.Now()); err != nil {
					t.Fatal(err)
				}
				before := e.getArticle(id)
				rec := e.call(editor, trashRequest(t, e, id, "pc-editor", false))
				expectSyncStatus(t, rec, http.StatusOK)
				out := decodeSync[SyncTrashResponse](t, rec)
				if out.Action != SyncActionDeleteArticle || out.ArticleID != id || !out.Changed || out.Status != article.StatusDeleted {
					t.Fatalf("response = %+v", out)
				}
				a := e.getArticle(id)
				if a.Status != article.StatusDeleted || a.CheckedOutBy != "" || a.CheckedOutClient != "" || a.CheckedOutAt != nil ||
					a.Version != before.Version+1 {
					t.Fatalf("article after delete_article = %+v", a)
				}
				if state == "scheduled" && a.PublishedAt != nil {
					t.Errorf("scheduled article kept its future published_at %v", a.PublishedAt)
				}
				if state == "published" && (a.PublishedAt == nil || !a.PublishedAt.Equal(*before.PublishedAt)) {
					t.Errorf("published article published_at = %v, want %v kept", a.PublishedAt, before.PublishedAt)
				}
				if slices.Contains(pendingAndPublishedIDs(t, e, editor), id) {
					t.Errorf("trashed article %s is still listed by fetch_pending/fetch_published", id)
				}
				if got := e.get(a.URL()).Code; got != http.StatusNotFound {
					t.Errorf("public page of the trashed article = %d, want 404", got)
				}

				// 同じ要求を送り直しても結果は変わらない。
				rec = e.call(editor, SyncRequest{Action: SyncActionDeleteArticle, ArticleID: id})
				expectSyncStatus(t, rec, http.StatusOK)
				if out := decodeSync[SyncTrashResponse](t, rec); out.Changed || out.Status != article.StatusDeleted {
					t.Errorf("repeated delete_article = %+v, want unchanged deleted", out)
				}
				if again := e.getArticle(id); !again.UpdatedAt.Equal(a.UpdatedAt) || again.Version != a.Version {
					t.Errorf("repeated delete_article changed the article: %+v", again)
				}
			})
		}
	}
	t.Run("missing article", func(t *testing.T) {
		rec := e.call(editor, SyncRequest{Action: SyncActionDeleteArticle, ArticleID: "missing-id"})
		expectSyncStatus(t, rec, http.StatusOK)
		if out := decodeSync[SyncTrashResponse](t, rec); out.Changed || out.Status != "" {
			t.Errorf("delete_article of a missing article = %+v", out)
		}
	})
	t.Run("invalid id", func(t *testing.T) {
		for _, id := range []string{"", "bad/id"} {
			expectSyncStatus(t, e.call(editor, SyncRequest{Action: SyncActionDeleteArticle, ArticleID: id}), http.StatusBadRequest)
		}
	})
}

// 書き手がゴミ箱へ移せる・戻せるのは自分の公開前の記事だけ。ほかの人の記事、公開中・予約中の記事は 403 で断り、完全な
// 削除はどの記事も 403 で断る。ほかの PC の編集中の印があれば、引き継ぎ（force）を付けない限り 409 checked_out で断る
// （書き手の force は無視する）。
func TestSyncTrashPermissions(t *testing.T) {
	t.Parallel()
	e := newSyncEnv(t)
	hanako, hanakoID := e.syncMember("花子", auth.RoleWriter)
	editor := e.token("編集長", auth.RoleEditor)

	t.Run("writer trashes and restores own unpublished articles", func(t *testing.T) {
		for _, state := range []string{"draft", "review"} {
			id := trashTestArticle(t, e, state, article.KindPost, hanakoID)
			expectSyncStatus(t, e.call(hanako, trashRequest(t, e, id, "", false)), http.StatusOK)
			if st := e.getArticle(id).Status; st != article.StatusDeleted {
				t.Fatalf("%s after writer delete = %s", state, st)
			}
			expectSyncStatus(t, e.call(hanako, SyncRequest{Action: SyncActionRestoreArticle, ArticleID: id}), http.StatusOK)
			if st := e.getArticle(id).Status; st != article.StatusDraft {
				t.Fatalf("%s after writer restore = %s", state, st)
			}
		}
	})
	t.Run("writer cannot trash others or published articles", func(t *testing.T) {
		cases := map[string]string{
			"others draft":     trashTestArticle(t, e, "draft", article.KindPost, ""),
			"others review":    trashTestArticle(t, e, "review", article.KindPost, ""),
			"others page":      trashTestArticle(t, e, "draft", article.KindPage, ""),
			"own published":    trashTestArticle(t, e, "published", article.KindPost, hanakoID),
			"own scheduled":    trashTestArticle(t, e, "scheduled", article.KindPost, hanakoID),
			"others published": trashTestArticle(t, e, "published", article.KindPost, ""),
		}
		for name, id := range cases {
			before := e.getArticle(id)
			expectSyncStatus(t, e.call(hanako, trashRequest(t, e, id, "", false)), http.StatusForbidden)
			if a := e.getArticle(id); a.Status != before.Status || !a.UpdatedAt.Equal(before.UpdatedAt) {
				t.Errorf("%s changed by forbidden delete_article: %+v", name, a)
			}
		}
	})
	t.Run("writer cannot restore others articles", func(t *testing.T) {
		id := trashTestArticle(t, e, "draft", article.KindPost, "")
		expectSyncStatus(t, e.call(editor, trashRequest(t, e, id, "", false)), http.StatusOK)
		expectSyncStatus(t, e.call(hanako, SyncRequest{Action: SyncActionRestoreArticle, ArticleID: id}), http.StatusForbidden)
		if st := e.getArticle(id).Status; st != article.StatusDeleted {
			t.Errorf("others article after forbidden restore = %s", st)
		}
	})
	t.Run("writer cannot purge", func(t *testing.T) {
		id := trashTestArticle(t, e, "draft", article.KindPost, hanakoID)
		expectSyncStatus(t, e.call(hanako, trashRequest(t, e, id, "", false)), http.StatusOK)
		expectSyncStatus(t, e.call(hanako, SyncRequest{Action: SyncActionPurgeArticle, ArticleID: id}), http.StatusForbidden)
		if st := e.getArticle(id).Status; st != article.StatusDeleted {
			t.Errorf("own trashed article after forbidden purge = %s", st)
		}
	})
	t.Run("another PC's checkout", func(t *testing.T) {
		id := trashTestArticle(t, e, "draft", article.KindPost, hanakoID)
		if err := e.server.articles.SetCheckout(t.Context(), id, "花子", "pc-other", time.Now()); err != nil {
			t.Fatal(err)
		}
		for name, req := range map[string]SyncRequest{
			"writer":            trashRequest(t, e, id, "pc-hanako", false),
			"writer with force": trashRequest(t, e, id, "pc-hanako", true),
		} {
			rec := e.call(hanako, req)
			expectSyncStatus(t, rec, http.StatusConflict)
			if code := syncBodyCode(t, rec); code != SyncCheckedOutCode {
				t.Errorf("%s: code = %q, want %q", name, code, SyncCheckedOutCode)
			}
		}
		rec := e.call(editor, trashRequest(t, e, id, "pc-editor", false))
		expectSyncStatus(t, rec, http.StatusConflict)
		if code := syncBodyCode(t, rec); code != SyncCheckedOutCode {
			t.Errorf("editor without force: code = %q, want %q", code, SyncCheckedOutCode)
		}
		if st := e.getArticle(id).Status; st != article.StatusDraft {
			t.Fatalf("article after refused delete = %s", st)
		}
		// 印を付けた PC 自身はゴミ箱へ移せる。
		expectSyncStatus(t, e.call(hanako, trashRequest(t, e, id, "pc-other", false)), http.StatusOK)
		other := trashTestArticle(t, e, "review", article.KindPost, hanakoID)
		if err := e.server.articles.SetCheckout(t.Context(), other, "花子", "pc-other", time.Now()); err != nil {
			t.Fatal(err)
		}
		// 編集者は引き継いでゴミ箱へ移せる。
		expectSyncStatus(t, e.call(editor, trashRequest(t, e, other, "pc-editor", true)), http.StatusOK)
		if a := e.getArticle(other); a.Status != article.StatusDeleted || a.CheckedOutBy != "" {
			t.Errorf("article after forced delete = %+v", a)
		}
	})
}

// restore_article は公開サーバーのゴミ箱の記事を下書きに戻し、戻した後の更新日時と同期する項目の印を返す。ゴミ箱に
// 無ければ何も変えずに今の状態を返し、記事が無ければ 404 article_not_found、同じ翻訳の同じ言語の記事がゴミ箱の外に
// あれば 409 restore_conflict を返す。
func TestSyncRestoreArticle(t *testing.T) {
	t.Parallel()
	e := newSyncEnv(t)
	editor := e.token("編集長", auth.RoleEditor)
	id := trashTestArticle(t, e, "published", article.KindPost, "")
	expectSyncStatus(t, e.call(editor, trashRequest(t, e, id, "", false)), http.StatusOK)

	rec := e.call(editor, SyncRequest{Action: SyncActionRestoreArticle, ArticleID: id})
	expectSyncStatus(t, rec, http.StatusOK)
	out := decodeSync[SyncTrashResponse](t, rec)
	a := e.getArticle(id)
	stored, err := storedSyncArticle(t.Context(), e.db, id)
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != article.StatusDraft || !out.Changed || out.Status != article.StatusDraft ||
		out.UpdatedAt == nil || !out.UpdatedAt.Equal(a.UpdatedAt) || out.Fingerprint != stored.fingerprint() {
		t.Fatalf("restore_article = %+v, article = %+v", out, a)
	}
	if slices.Contains(pendingAndPublishedIDs(t, e, editor), id) == false {
		t.Errorf("restored draft %s is not listed by fetch_pending", id)
	}

	// ゴミ箱に無い記事は今の状態を返すだけ。
	rec = e.call(editor, SyncRequest{Action: SyncActionRestoreArticle, ArticleID: id})
	expectSyncStatus(t, rec, http.StatusOK)
	if again := decodeSync[SyncTrashResponse](t, rec); again.Changed || again.Status != article.StatusDraft ||
		again.Fingerprint != out.Fingerprint || !again.UpdatedAt.Equal(*out.UpdatedAt) {
		t.Errorf("restore_article of a draft = %+v, want unchanged %+v", again, out)
	}

	rec = e.call(editor, SyncRequest{Action: SyncActionRestoreArticle, ArticleID: "missing-id"})
	expectSyncStatus(t, rec, http.StatusNotFound)
	if code := syncBodyCode(t, rec); code != SyncArticleNotFoundCode {
		t.Errorf("restore_article of a missing article: code = %q", code)
	}

	t.Run("translation conflict", func(t *testing.T) {
		trashed := seedArticle(t, e.db, article.Article{Title: "古い版", Status: article.StatusDraft, TranslationGroupID: "grp-restore", Lang: "ja"})
		expectSyncStatus(t, e.call(editor, trashRequest(t, e, trashed, "", false)), http.StatusOK)
		seedArticle(t, e.db, article.Article{Title: "新しい版", Status: article.StatusDraft, TranslationGroupID: "grp-restore", Lang: "ja"})
		rec := e.call(editor, SyncRequest{Action: SyncActionRestoreArticle, ArticleID: trashed})
		expectSyncStatus(t, rec, http.StatusConflict)
		if code := syncBodyCode(t, rec); code != SyncRestoreConflictCode {
			t.Errorf("code = %q, want %q", code, SyncRestoreConflictCode)
		}
		if st := e.getArticle(trashed).Status; st != article.StatusDeleted {
			t.Errorf("conflicting article status = %s, want deleted", st)
		}
	})
}

// purge_article は公開サーバーのゴミ箱の記事を完全に削除する。記事が無ければ何も変えずに成功を返し、ゴミ箱に無い記事は
// 409 で断る。
func TestSyncPurgeArticle(t *testing.T) {
	t.Parallel()
	e := newSyncEnv(t)
	editor := e.token("編集長", auth.RoleEditor)
	id := trashTestArticle(t, e, "draft", article.KindPage, "")
	live := trashTestArticle(t, e, "published", article.KindPost, "")
	expectSyncStatus(t, e.call(editor, SyncRequest{Action: SyncActionPurgeArticle, ArticleID: live}), http.StatusConflict)
	expectSyncStatus(t, e.call(editor, SyncRequest{Action: SyncActionPurgeArticle, ArticleID: id}), http.StatusConflict)
	if st := e.getArticle(live).Status; st != article.StatusPublished {
		t.Fatalf("published article after refused purge = %s", st)
	}
	expectSyncStatus(t, e.call(editor, trashRequest(t, e, id, "", false)), http.StatusOK)
	rec := e.call(editor, SyncRequest{Action: SyncActionPurgeArticle, ArticleID: id})
	expectSyncStatus(t, rec, http.StatusOK)
	if out := decodeSync[SyncTrashResponse](t, rec); !out.Changed || out.ArticleID != id {
		t.Errorf("purge_article = %+v", out)
	}
	if _, err := e.server.articles.GetByID(id); err == nil {
		t.Fatalf("purged article %s still exists", id)
	}
	rec = e.call(editor, SyncRequest{Action: SyncActionPurgeArticle, ArticleID: id})
	expectSyncStatus(t, rec, http.StatusOK)
	if out := decodeSync[SyncTrashResponse](t, rec); out.Changed {
		t.Errorf("repeated purge_article = %+v, want unchanged", out)
	}

	// 公開サーバーの管理画面でほかの人が開いている記事は消さない。
	opened := trashTestArticle(t, e, "draft", article.KindPost, "")
	expectSyncStatus(t, e.call(editor, trashRequest(t, e, opened, "", false)), http.StatusOK)
	if _, err := e.server.locker.Acquire(t.Context(), opened, studentB.ID); err != nil {
		t.Fatal(err)
	}
	expectSyncStatus(t, e.call(editor, SyncRequest{Action: SyncActionPurgeArticle, ArticleID: opened}), http.StatusConflict)
	if st := e.getArticle(opened).Status; st != article.StatusDeleted {
		t.Errorf("locked trashed article after refused purge = %s", st)
	}
}
