package server

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"sorus/internal/article"
)

// 編集画面を開いて受け取りを確かめたら、送れなかった記録を、そのとき分かった公開サーバーの今の状態に合わせる（noteEditRemoteState）。

const (
	deletedReason  = "公開サーバーで削除されたため、送っていません。"
	conflictReason = "公開サーバー側で変更されています。"
)

// purgeOnServer は、公開サーバーで記事 id をゴミ箱に入れてから完全に削除する。
func purgeOnServer(t *testing.T, e *remoteEnv, id string) {
	t.Helper()
	trashOnServer(t, e, id)
	if _, err := e.remote.server.articles.HardDelete(id); err != nil {
		t.Fatal(err)
	}
}

// takeServerVersion は、違いの画面の「サーバー版を取り込む」と同じ操作をする（違いを読み、読んだ版を取り込む）。
func takeServerVersion(t *testing.T, c *client, id string) {
	t.Helper()
	path := "/admin/remote/pending/" + id + "/pull-latest"
	var diff remoteConflictView
	expectStatus(t, c.postJSON(path, nil, &diff), http.StatusConflict)
	expectStatus(t, c.postJSON(path, url.Values{"base_updated_at": {diff.ServerUpdatedAt.Format(time.RFC3339Nano)},
		"base_fingerprint": {diff.ServerFingerprint}}, nil), http.StatusOK)
}

// 編集中など、内容の食い違いのほかの理由（409）で送れなかった記録も、公開サーバーの版にそろえれば、開いたときに消える。
func TestOpeningClearsRecordOnceInSync(t *testing.T) {
	t.Parallel()
	for name, code := range map[string]string{"locked": SyncLockedCode, "checked out": SyncCheckedOutCode, "changed": SyncConflictCode} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, adm := newCategoryEnv(t)
			fail, _ := remoteArticleFailureProxy(t, e, SyncActionPublishArticle, http.StatusConflict, code)
			id := savePCArticle(t, e, adm, "", "そろえる記事", "in-line", "uncategorized", "publish")
			syncPC(t, e)
			touchArticle(t, e, id, "PC で直した本文")
			fail.Store(true)
			expectStatus(t, pressPushButton(t, adm), http.StatusOK)
			waitSending(t, adm)
			fail.Store(false)
			expectUnsent(t, "refused", adm, 1)
			expectContains(t, openArticle(t, e, adm, id), `id="remote-article-warning"`)

			takeServerVersion(t, adm, id)
			expectNotContains(t, openArticle(t, e, adm, id), `id="remote-article-warning"`)
			expectUnsent(t, "in sync", adm, 0)
			expectInSync(t, e, id)
		})
	}
}

// 本文がそろっていても、送れていない添付資料が残っていれば、送れなかった記録を消さない。
func TestOpeningKeepsRecordOfUnsentAttachment(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	fail, _ := remoteArticleFailureProxy(t, e, SyncActionSyncAttachments, http.StatusServiceUnavailable, "")
	id := savePCArticle(t, e, adm, "", "資料のある記事", "with-file", "uncategorized", "publish")
	syncPC(t, e)
	adm.mustAttach(id, ownFile, pdfData)
	fail.Store(true)
	expectStatus(t, pressPushButton(t, adm), http.StatusOK)
	waitSending(t, adm)
	if !e.local.server.remoteDirtyArticles()[id].failed() {
		t.Fatal("the attachment that was not sent is not recorded")
	}
	openArticle(t, e, adm, id)
	if !e.local.server.remoteDirtyArticles()[id].failed() {
		t.Error("opening the article cleared the record of an attachment that was not sent")
	}
	fail.Store(false)
	sendUnsent(t, adm)
	expectUnsent(t, "sent again", adm, 0)
}

// 直した記事が公開サーバーでゴミ箱に入った・完全に削除されたら、まだ送っていなくても、食い違いを選ぶ前でも、開いたときに、選ぶことが
// 「もう一度公開する」「公開をやめる」（予約中は「もう一度予約する」「予約を取り消す」）になり、どちらも選べる。
func TestOpeningArticleDeletedOnServer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		remove    func(*testing.T, *remoteEnv, string)
		scheduled bool
		differed  bool // 先に食い違いを記録したか
	}{
		{"in the trash", trashOnServer, false, true},
		{"purged", purgeOnServer, false, true},
		{"scheduled, in the trash", trashOnServer, true, true},
		{"scheduled, purged", purgeOnServer, true, true},
		{"not sent yet, in the trash", trashOnServer, false, false},
		{"not sent yet, scheduled, purged", purgeOnServer, true, false},
	} {
		for _, again := range []bool{true, false} {
			t.Run(tc.name+map[bool]string{true: ", published again", false: ", given up"}[again], func(t *testing.T) {
				t.Parallel()
				e, adm := newCategoryEnv(t)
				form := articleFormFor("食い違う記事", "differs", "publish")
				want, status := []string{publishAgain, stopPublishing}, article.StatusPublished
				if tc.scheduled {
					form.Set("publish_at", time.Now().In(jst).Add(48*time.Hour).Format("2006-01-02T15:04"))
					want, status = []string{"もう一度予約する", "予約を取り消す"}, article.StatusScheduled
				}
				p := binnedArticle{e: e, adm: adm}
				p.id = editPathPattern.FindStringSubmatch(expectRedirect(t, adm.postForm("/admin/articles/new", form), "/admin/articles/"))[1]
				syncPC(t, e)
				touchArticle(t, e, p.id, "PC で直した本文")
				if tc.differed {
					bumpRemote(t, e, p.id, "公開サーバーの題名", "公開サーバーの本文")
					p.push(t)
					p.expectChoices(t, "conflict", conflictReason, compareVersions)
				}

				tc.remove(t, e, p.id)
				deleted := serverCopy(t, e, p.id)
				for range 2 {
					p.expectChoices(t, "opened", deletedReason, want...)
				}
				if got := serverCopy(t, e, p.id); got != deleted {
					t.Errorf("opening changed the public server: %q, want %q", got, deleted)
				}
				expectUnsent(t, "opened", adm, 1)

				form = articleFormFor("食い違う記事", "differs", map[bool]string{true: "publish", false: "draft"}[again])
				if again && tc.scheduled {
					form.Set("action", "save")
				}
				expectRedirect(t, adm.postForm("/admin/articles/"+p.id, form), "/admin/articles/")
				expectUnsent(t, "chosen", adm, 0)
				if again {
					expectOnServer(t, e, status, p.id)
					if n := e.remote.countRows(`SELECT COUNT(*) FROM article_revisions WHERE article_id = ? AND content_markdown = '公開サーバーの本文'`, p.id); tc.differed && deleted != "" && n != 1 {
						t.Errorf("the body changed on the public server is in its history %d times, want 1", n)
					}
				} else if got := serverCopy(t, e, p.id); got != deleted {
					t.Errorf("giving up changed the public server: %q, want %q", got, deleted)
				}
			})
		}
	}
}

// 公開サーバーに記事が無いと分からないとき（招待で読めない・ほかの理由の 404・つながらない・ほかの人が編集中）は、記録を変えない。
func TestOpeningKeepsConflictWhenNotConfirmed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status int
		code   string
	}{
		"not allowed":   {http.StatusForbidden, ""},
		"unrelated 404": {http.StatusNotFound, ""},
		"unavailable":   {http.StatusServiceUnavailable, ""},
		"being edited":  {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, adm := newCategoryEnv(t)
			fail, _ := remoteArticleFailureProxy(t, e, SyncActionPullArticle, tc.status, tc.code)
			p := binnedArticle{e: e, adm: adm, id: savePCArticle(t, e, adm, "", "食い違う記事", "differs", "uncategorized", "publish")}
			syncPC(t, e)
			bumpRemote(t, e, p.id, "公開サーバーの題名", "公開サーバーの本文")
			touchArticle(t, e, p.id, "PC で直した本文")
			p.push(t)
			before := e.local.server.getSetting(remoteSettingDirtyArticles, "")
			if tc.status == 0 {
				if _, err := e.remote.db.Exec(`UPDATE articles SET checked_out_by = '田中', checked_out_client = 'other', checked_out_at = ? WHERE id = ?`,
					time.Now().UTC(), p.id); err != nil {
					t.Fatal(err)
				}
			}
			fail.Store(tc.status != 0)
			openArticle(t, e, adm, p.id)
			if got := e.local.server.getSetting(remoteSettingDirtyArticles, ""); before == "" || got != before {
				t.Errorf("record = %s, want it unchanged %s", got, before)
			}
		})
	}
}

// 開いて「削除された」に変えるのは、公開サーバーにあった記事だけ。一度も届いていない記事は、いつものボタンで送れるまま。直していない記事は、
// 送るものが無いので未反映に数えない。取り下げの記録は変えない。
func TestOpeningMissingArticleThatIsNotDeleted(t *testing.T) {
	t.Parallel()
	t.Run("never sent", func(t *testing.T) {
		t.Parallel()
		e, adm := newCategoryEnv(t)
		fail, _ := remoteArticleFailureProxy(t, e, SyncActionPublishArticle, http.StatusServiceUnavailable, "")
		fail.Store(true)
		expectFlash(t, expectRedirect(t, adm.postForm("/admin/articles/new", articleFormFor("届いていない記事", "never-sent", "publish")), "/admin/articles/"), "remote_publish_failed")
		var id string
		if err := e.local.db.Get(&id, `SELECT id FROM articles WHERE slug = 'never-sent'`); err != nil {
			t.Fatal(err)
		}
		p := binnedArticle{e: e, adm: adm, id: id}
		p.expectChoices(t, "opened", "公開サーバーでエラーが発生しました")
		fail.Store(false)
		sendUnsent(t, adm)
		expectOnServer(t, e, article.StatusPublished, id)
	})
	t.Run("not edited", func(t *testing.T) {
		t.Parallel()
		e, adm := newCategoryEnv(t)
		id := savePCArticle(t, e, adm, "", "直していない記事", "untouched", "uncategorized", "publish")
		syncPC(t, e)
		trashOnServer(t, e, id)
		expectNotContains(t, openArticle(t, e, adm, id), `id="remote-article-warning"`)
		expectUnsent(t, "opened", adm, 0)
	})
	// この PC でゴミ箱から戻した記事の公開サーバーの写しは、次に送るときに戻す。ほかの人が削除したことにはしない。
	t.Run("being restored by this PC", func(t *testing.T) {
		t.Parallel()
		e, adm := newCategoryEnv(t)
		fail, _ := remoteArticleFailureProxy(t, e, SyncActionRestoreArticle, http.StatusServiceUnavailable, "")
		id := savePCArticle(t, e, adm, "", "戻す記事", "restored", "uncategorized", "publish")
		syncPC(t, e)
		expectRedirect(t, adm.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted")
		expectOnServer(t, e, article.StatusDeleted, id)
		fail.Store(true)
		expectRedirect(t, adm.postForm("/admin/articles/"+id+"/restore", nil), "/admin/")
		expectRedirect(t, adm.postForm("/admin/articles/"+id, articleFormFor("戻す記事", "restored", "publish")), "/admin/articles/")
		if item := e.local.server.remoteDirtyArticles()[id]; item.Op != remoteArticlePublish || !item.Restore {
			t.Fatalf("record = %+v, want a publish that also restores the copy", item)
		}
		p := binnedArticle{e: e, adm: adm, id: id}
		for range 2 {
			p.expectChoices(t, "opened", "公開サーバーでエラーが発生しました")
			fail.Store(false)
		}
		if item := e.local.server.remoteDirtyArticles()[id]; !item.Restore || !item.Retryable() {
			t.Errorf("record after opening = %+v, want the button to restore and send it", item)
		}
	})
	t.Run("take-down", func(t *testing.T) {
		t.Parallel()
		e, adm := newCategoryEnv(t)
		fail, _ := remoteArticleFailureProxy(t, e, SyncActionUnpublishArticle, http.StatusConflict, SyncConflictCode)
		id := savePCArticle(t, e, adm, "", "取り下げる記事", "take-down", "uncategorized", "publish")
		syncPC(t, e)
		fail.Store(true)
		expectStatus(t, adm.postForm("/admin/articles/"+id, articleFormFor("取り下げる記事", "take-down", "draft")), http.StatusBadGateway)
		if item := e.local.server.remoteDirtyArticles()[id]; item.Op != remoteArticleUnpublish || !item.Conflict() {
			t.Fatalf("record of the take-down = %+v", item)
		}
		before := e.local.server.getSetting(remoteSettingDirtyArticles, "")
		openArticle(t, e, adm, id)
		purgeOnServer(t, e, id)
		openArticle(t, e, adm, id)
		if got := e.local.server.getSetting(remoteSettingDirtyArticles, ""); got != before {
			t.Errorf("record = %s, want it unchanged %s", got, before)
		}
	})
}

// 同じ URL のまま公開サーバーが入れ替わったかもしれず、つないだ公開サーバーを確かめ終えていない間（alignedWith）は、開いても記録を変えない。
// 新しい公開サーバーに無いことは、削除されたことではない。
func TestOpeningBeforeServerIsConfirmed(t *testing.T) {
	t.Parallel()
	for _, recorded := range []bool{false, true} {
		t.Run(map[bool]string{false: "not sent yet", true: "conflict"}[recorded], func(t *testing.T) {
			t.Parallel()
			e, adm := newCategoryEnv(t)
			fail, _ := remoteArticleFailureProxy(t, e, SyncActionFetchPublished, http.StatusServiceUnavailable, "")
			url := e.local.server.loadRemoteConfig().URL
			p := binnedArticle{e: e, adm: adm, id: savePCArticle(t, e, adm, "", "直した記事", "edited", "uncategorized", "publish")}
			syncPC(t, e)
			touchArticle(t, e, p.id, "PC で直した本文")
			if recorded {
				bumpRemote(t, e, p.id, "公開サーバーの題名", "公開サーバーの本文")
				p.push(t)
				p.expectChoices(t, "conflict", conflictReason, compareVersions)
			}
			before := e.local.server.getSetting(remoteSettingDirtyArticles, "")

			fail.Store(true)
			e.remote = newSyncEnv(t)
			connectTo(t, e.local, url, e.remote, "root")
			openArticle(t, e, adm, p.id)
			if got := e.local.server.getSetting(remoteSettingDirtyArticles, ""); got != before {
				t.Errorf("record = %s, want it unchanged %s", got, before)
			}

			fail.Store(false)
			syncPC(t, e)
			expectUnsent(t, "confirmed", adm, 1)
			sendUnsent(t, adm)
			expectOnServer(t, e, article.StatusPublished, p.id)
		})
	}
}

// 選ぶ前に、公開サーバーで記事が元のとおりに戻されていれば、選ぶことは無くなり、いつものボタンで送れる。
func TestOpeningArticleBackOnServer(t *testing.T) {
	t.Parallel()
	p := newBinnedArticle(t)
	mustExecSQL(t, p.e.remote.testEnv, `UPDATE articles SET status = 'published' WHERE id = ?`, p.id)
	p.expectChoices(t, "back on the public server", "")
	sendUnsent(t, p.adm)
	p.expectDelivered(t)
}
