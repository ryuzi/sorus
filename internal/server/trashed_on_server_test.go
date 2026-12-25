package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// 公開サーバーでゴミ箱に入れた記事を PC から送ると、完全に削除された記事と同じく、もう一度公開するか、公開をやめるかを選んでもらう
// （選ぶところまでは TestDeletedArticleAsksBeforePublishingAgain）。

const publishAgain, stopPublishing, compareVersions = "もう一度公開する", "公開をやめる", "公開サーバーとの違いを確認する"

// trashOnServer は、公開サーバーの管理画面で記事 id をゴミ箱に入れる。
func trashOnServer(t *testing.T, e *remoteEnv, id string) {
	t.Helper()
	expectRedirect(t, e.remote.loggedIn(admin).postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted")
	if got := e.remote.mustGetArticle(id).Status; got != article.StatusDeleted {
		t.Fatalf("status on the public server = %s", got)
	}
}

// serverCopy は、公開サーバーの記事 id の状態・版・本文を1つの文字列にして返す。記事が無ければ空。
func serverCopy(t *testing.T, e *remoteEnv, id string) string {
	t.Helper()
	var rows []string
	if err := e.remote.db.Select(&rows, `SELECT concat_ws(' ', status, 'v' || version, content_markdown) FROM articles WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	return strings.Join(rows, "\n")
}

// binnedArticle は、PC から公開し、公開サーバーでゴミ箱に入れ、PC で直して一度送った（断られた）記事。newBinnedArticle の via は、記事を
// 送る前に、PC と公開サーバーの間に中継を入れる（後から入れると接続先が変わる）。
type binnedArticle struct {
	e       *remoteEnv
	adm     *client
	id      string
	trashed string // ゴミ箱に入れたときの serverCopy
}

func newBinnedArticle(t *testing.T, via ...func(*remoteEnv)) binnedArticle {
	t.Helper()
	p := binnedArticle{}
	p.e, p.adm = newCategoryEnv(t)
	for _, set := range via {
		set(p.e)
	}
	p.id = savePCArticle(t, p.e, p.adm, "", "ゴミ箱の記事", "trashed", "uncategorized", "publish")
	syncPC(t, p.e)
	trashOnServer(t, p.e, p.id)
	p.trashed = serverCopy(t, p.e, p.id)
	touchArticle(t, p.e, p.id, "PC で直した本文")
	p.push(t)
	p.expectChoices(t, "sent", "公開サーバーで削除されたため、送っていません。", publishAgain, stopPublishing)
	return p
}

// push は「公開サーバーへ反映する」を押し、送り終えるまで待つ。
func (p binnedArticle) push(t *testing.T) sendingState {
	t.Helper()
	expectStatus(t, pressPushButton(t, p.adm), http.StatusOK)
	return waitSending(t, p.adm)
}

// choose は編集画面の「もう一度公開する」（publish）・「公開をやめる」（draft）と同じ操作をし、結果の知らせのキーを確かめる。
func (p binnedArticle) choose(t *testing.T, action, flash string) {
	t.Helper()
	form := articleFormFor("ゴミ箱の記事", "trashed", action)
	form.Set("content_markdown", "PC で直した本文")
	expectFlash(t, expectRedirect(t, p.adm.postForm("/admin/articles/"+p.id, form), "/admin/articles/"), flash)
}

// expectChoices は、編集画面の知らせに理由 reason とボタン want だけが見えていることを確かめる。
func (p binnedArticle) expectChoices(t *testing.T, step, reason string, want ...string) {
	t.Helper()
	warning := articleWarning(t, p.adm.get("/admin/articles/"+p.id+"/edit").Body)
	if got := choicesIn(t, warning); !slices.Equal(got, want) || !strings.Contains(warning, reason) {
		t.Errorf("%s: choices = %q, want %q with %q in\n%s", step, got, want, reason, warning)
	}
}

func (p binnedArticle) expectTrashed(t *testing.T, step string) {
	t.Helper()
	if got := serverCopy(t, p.e, p.id); got != p.trashed {
		t.Errorf("%s: the public server has %q, want the trashed article %q", step, got, p.trashed)
	}
}

// expectDelivered は、PC の本文が公開サーバーで公開され、未反映が残っていないことを確かめる。
func (p binnedArticle) expectDelivered(t *testing.T) {
	t.Helper()
	if got := p.e.remote.mustGetArticle(p.id); got.Status != article.StatusPublished || got.ContentMarkdown != "PC で直した本文" {
		t.Errorf("on the public server: %s %q", got.Status, got.ContentMarkdown)
	}
	expectUnsent(t, "delivered", p.adm, 0)
	expectInSync(t, p.e, p.id)
}

// 選ぶまでは、ボタンを押しても、設定の保存の後の自動の反映でも、記事や一覧を開いても、公開サーバーのゴミ箱の記事に触れない。
func TestTrashedArticleIsLeftAloneUntilChosen(t *testing.T) {
	t.Parallel()
	p := newBinnedArticle(t)
	for step, do := range map[string]func(){
		"the button":            func() { p.push(t) },
		"the automatic reflect": func() { expectStatus(t, p.adm.postJSON(testPushPath, nil, nil), http.StatusOK); waitSending(t, p.adm) },
		"opening the article":   func() { openArticle(t, p.e, p.adm, p.id) },
		"opening the list":      func() { expectStatus(t, p.adm.get("/admin/articles"), http.StatusOK) },
		"the background sync":   func() { syncPC(t, p.e) },
	} {
		do()
		p.expectTrashed(t, step)
		p.expectChoices(t, step, "公開サーバーで削除されたため、送っていません。", publishAgain, stopPublishing)
	}
	p.choose(t, "publish", "remote_published")
	p.expectDelivered(t)
}

// もう一度公開すると、添付資料も届く。この PC で足した資料は届き、ほかの PC で消した資料は戻らない。
func TestTrashedArticleIsPublishedAgainWithAttachments(t *testing.T) {
	t.Parallel()
	p := newTwoPCs(t)
	p.deleteOnA(t)
	trashOnServer(t, p.a, p.id)
	p.admB.mustAttach(p.id, ownFile, pdfData)
	expectStatus(t, pressPushButton(t, p.admB), http.StatusOK)
	waitSending(t, p.admB)
	expectFiles(t, "server in the trash", p.a.remote.testEnv, p.id, keptFile)
	savePCArticle(t, p.b, p.admB, p.id, "もう一度公開した記事", "with-files", "uncategorized", "publish")
	expectOnServer(t, p.a, article.StatusPublished, p.id)
	expectFiles(t, "server after publishing again", p.a.remote.testEnv, p.id, keptFile, ownFile)
	expectFiles(t, "B after publishing again", p.b.local, p.id, keptFile, ownFile)
	expectUnsent(t, "B", p.admB, 0)
}

// ゴミ箱に入れる前に公開サーバーで直された本文は、もう一度公開した後も、公開サーバーの版の履歴に残る。
func TestPublishingTrashedArticleAgainKeepsServerHistory(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	p := binnedArticle{e: e, adm: adm, id: savePCArticle(t, e, adm, "", "ゴミ箱の記事", "trashed", "uncategorized", "publish")}
	syncPC(t, e)
	form := articleFormFor("ゴミ箱の記事", "trashed", "publish")
	form.Set("content_markdown", "公開サーバーで直した本文")
	expectRedirect(t, e.remote.loggedIn(admin).postForm("/admin/articles/"+p.id, form), "/admin/articles/")
	trashOnServer(t, e, p.id)
	touchArticle(t, e, p.id, "PC で直した本文")
	p.push(t)
	p.expectChoices(t, "sent", "公開サーバーで削除されたため、送っていません。", publishAgain, stopPublishing)
	p.choose(t, "publish", "remote_published")
	p.expectDelivered(t)
	var bodies []string
	if err := e.remote.db.Select(&bodies, `SELECT content_markdown FROM article_revisions WHERE article_id = ? ORDER BY revision_num`, p.id); err != nil {
		t.Fatal(err)
	}
	if want := []string{"公開サーバーで直した本文", "PC で直した本文"}; len(bodies) < 2 || !slices.Equal(bodies[len(bodies)-2:], want) {
		t.Errorf("history on the public server = %q, want it to end with %q", bodies, want)
	}
}

// ゴミ箱から戻した後、記事を送る前に通信が切れても、戻した記事は読者に見えない。開いても選び直しにならず、ボタンで届く。
func TestConnectionLostAfterRestoringTrashedArticle(t *testing.T) {
	t.Parallel()
	var fail *atomic.Bool
	p := newBinnedArticle(t, func(e *remoteEnv) {
		fail, _ = remoteArticleFailureProxy(t, e, SyncActionPublishArticle, http.StatusServiceUnavailable, "")
	})
	fail.Store(true)
	p.choose(t, "publish", "remote_publish_failed")
	expectOnServer(t, p.e, article.StatusDraft, p.id)
	for range 2 {
		p.expectChoices(t, "after the connection was lost", "公開サーバーでエラーが発生しました")
		syncPC(t, p.e)
		expectOnServer(t, p.e, article.StatusDraft, p.id)
	}
	fail.Store(false)
	sendUnsent(t, p.adm)
	p.expectDelivered(t)
}

// ゴミ箱から戻せたのに、その応答だけが届かなかったときは、次に送ると、公開サーバーの記事との違いを見て選べる（上書きも公開もしていない）。
func TestRestoreAnswerLostIsNotADeadEnd(t *testing.T) {
	t.Parallel()
	broken := true
	p := newBinnedArticle(t, func(e *remoteEnv) {
		remoteAnswerProxy(t, e, SyncActionRestoreArticle, func() {
			if broken {
				broken = false
				panic(http.ErrAbortHandler)
			}
		})
	})
	p.choose(t, "publish", "remote_publish_failed")
	expectOnServer(t, p.e, article.StatusDraft, p.id)
	p.push(t)
	expectOnServer(t, p.e, article.StatusDraft, p.id)
	p.expectChoices(t, "after sending", "公開サーバー側で変更されています。", compareVersions)
	var diff remoteConflictView
	expectStatus(t, p.adm.postJSON("/admin/remote/pending/"+p.id+"/pull-latest", nil, &diff), http.StatusConflict)
	expectStatus(t, p.adm.postJSON("/admin/remote/articles/"+p.id+"/publish", url.Values{
		"base_updated_at": {diff.ServerUpdatedAt.Format(time.RFC3339Nano)}, "base_fingerprint": {diff.ServerFingerprint}}, nil), http.StatusOK)
	p.expectDelivered(t)
}

// ゴミ箱から戻せなければ、その理由を出し、選ぶことは「もう一度公開する」「公開をやめる」のままにする（読めない記事との「違い」を見せない）。
// 理由が無くなれば、もう一度公開できる。
func TestTrashedArticleThatCannotBeRestored(t *testing.T) {
	t.Parallel()
	t.Run("another version in the same language", func(t *testing.T) {
		t.Parallel()
		p := newBinnedArticle(t)
		group := p.e.remote.mustGetArticle(p.id).TranslationGroupID
		other := seedArticle(t, p.e.remote.db, article.Article{Title: "同じ言語の版", Slug: "same-language", Status: article.StatusDraft, TranslationGroupID: group})
		for range 2 {
			p.choose(t, "publish", "remote_publish_failed")
			p.expectChoices(t, "refused", "同じ記事がすでに公開サーバーにあるため、戻せませんでした", publishAgain, stopPublishing)
			p.push(t)
			p.expectTrashed(t, "refused")
		}
		if err := p.e.remote.server.articles.SoftDelete(other); err != nil {
			t.Fatal(err)
		}
		p.choose(t, "publish", "remote_published")
		p.expectDelivered(t)
	})
	t.Run("open on the public server", func(t *testing.T) {
		t.Parallel()
		p := newBinnedArticle(t)
		expectStatus(t, p.e.remote.loggedIn(admin).get("/admin/articles/"+p.id+"/edit"), http.StatusOK)
		for range 2 {
			p.choose(t, "publish", "remote_publish_failed")
			p.expectChoices(t, "refused", "ほかの PC で編集中のため送れませんでした", publishAgain, stopPublishing)
			p.push(t)
			p.expectTrashed(t, "refused")
		}
		if err := p.e.remote.server.locker.ForceUnlock(context.Background(), p.id); err != nil {
			t.Fatal(err)
		}
		p.choose(t, "publish", "remote_published")
		p.expectDelivered(t)
	})
	t.Run("not allowed", func(t *testing.T) {
		t.Parallel()
		var fail *atomic.Bool
		p := newBinnedArticle(t, func(e *remoteEnv) {
			fail, _ = remoteArticleFailureProxy(t, e, SyncActionRestoreArticle, http.StatusForbidden, "")
		})
		fail.Store(true)
		p.choose(t, "publish", "remote_publish_failed")
		p.expectChoices(t, "refused", "このトークンにはこの操作の権限がありません")
		p.expectTrashed(t, "refused")
		fail.Store(false)
		p.push(t)
		p.expectTrashed(t, "after the button")
		p.expectChoices(t, "after the button", "公開サーバーで削除されたため、送っていません。", publishAgain, stopPublishing)
		p.choose(t, "publish", "remote_published")
		p.expectDelivered(t)
	})
}

// 選ぶ前に、ほかの人が公開サーバーでゴミ箱から戻して直していれば、上書きせずに食い違いとして見せる。
func TestTrashedArticleRestoredByOthersIsAConflict(t *testing.T) {
	t.Parallel()
	p := newBinnedArticle(t)
	expectRedirect(t, p.e.remote.loggedIn(admin).postForm("/admin/articles/"+p.id+"/restore", nil), "/admin/articles?status=deleted")
	bumpRemote(t, p.e, p.id, "戻して直した題名", "戻して直した本文")
	before := serverCopy(t, p.e, p.id)
	p.choose(t, "publish", flashRemotePublishConflict)
	if got := serverCopy(t, p.e, p.id); got != before {
		t.Errorf("the public server has %q, want %q", got, before)
	}
	p.expectChoices(t, "refused", "公開サーバー側で変更されています。", compareVersions)
}

// 食い違いを選ぶ前に、その記事が公開サーバーでゴミ箱に入ったときは、PC の内容を送ると、選ぶことが「もう一度公開する」「公開をやめる」に
// 変わる。送っただけでは戻さない。
func TestConflictingArticleTrashedBeforeChoosing(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	p := binnedArticle{e: e, adm: adm, id: savePCArticle(t, e, adm, "", "ゴミ箱の記事", "trashed", "uncategorized", "publish")}
	syncPC(t, e)
	bumpRemote(t, e, p.id, "公開サーバーの題名", "公開サーバーの本文")
	touchArticle(t, e, p.id, "PC で直した本文")
	p.push(t)
	p.expectChoices(t, "conflict", "公開サーバー側で変更されています。", compareVersions)
	trashOnServer(t, e, p.id)
	p.trashed = serverCopy(t, e, p.id)
	p.choose(t, "publish", "remote_publish_failed")
	p.expectTrashed(t, "sent")
	p.expectChoices(t, "sent", "公開サーバーで削除されたため、送っていません。", publishAgain, stopPublishing)
	p.choose(t, "publish", "remote_published")
	p.expectDelivered(t)
}

// 「公開をやめる」は、公開サーバーでその記事を開いている人がいてもできる。その後の下書きは、この PC にだけ残る。ゴミ箱の記事は変わらず、
// 送れなかったものとして数えず、裏で送り直さない。あとで公開するときに、もう一度公開するかを選べば届く。
func TestDraftOfTrashedArticleStaysOnPC(t *testing.T) {
	t.Parallel()
	var fail *atomic.Bool
	var sent *atomic.Int32
	p := newBinnedArticle(t, func(e *remoteEnv) {
		fail, sent = remoteArticleFailureProxy(t, e, SyncActionSaveDraft, http.StatusServiceUnavailable, "")
	})
	expectStatus(t, p.e.remote.loggedIn(admin).get("/admin/articles/"+p.id+"/edit"), http.StatusOK)
	p.choose(t, "draft", "remote_unpublished")
	p.expectTrashed(t, "unpublished")
	expectUnsent(t, "unpublished", p.adm, 0)
	if err := p.e.remote.server.locker.ForceUnlock(context.Background(), p.id); err != nil {
		t.Fatal(err)
	}

	sent.Store(0)
	for i, action := range []string{"draft", "save"} {
		p.choose(t, action, "article_sync_draft_local")
		if n := sent.Load(); n != int32(i+1) {
			t.Errorf("drafts sent = %d after saving %d times", n, i+1)
		}
		expectNotContains(t, openArticle(t, p.e, p.adm, p.id), `id="remote-article-warning"`, `id="remote-update-banner" class=`)
		expectStatus(t, p.adm.get("/admin/articles"), http.StatusOK) // 送れなかった下書きは、一覧を開くと送り直す。
		expectStatus(t, p.adm.postJSON(testPushPath, nil, nil), http.StatusOK)
		waitSending(t, p.adm)
		if n := sent.Load(); n != int32(i+1) {
			t.Errorf("the draft was sent again in the background: %d", n)
		}
		expectUnsent(t, "draft saved", p.adm, 0)
		p.expectTrashed(t, "draft saved")
	}
	// つながらなかった下書きは送り直すが、公開サーバーがゴミ箱にあると答えたら、そこで終える。
	fail.Store(true)
	p.choose(t, "draft", "article_sync_draft_retry")
	fail.Store(false)
	sent.Store(0)
	for range 3 {
		expectStatus(t, p.adm.get("/admin/articles"), http.StatusOK)
	}
	if n := sent.Load(); n != 1 {
		t.Errorf("the draft that did not connect was sent again %d times, want once", n)
	}
	p.expectTrashed(t, "sent again")
	if got := p.e.local.mustGetArticle(p.id); got.Status != article.StatusDraft || got.ContentMarkdown != "PC で直した本文" {
		t.Errorf("draft on the PC = %s %q", got.Status, got.ContentMarkdown)
	}

	p.choose(t, "publish", "remote_publish_failed")
	p.expectTrashed(t, "published on the PC")
	p.expectChoices(t, "published on the PC", "公開サーバーで削除されたため、送っていません。", publishAgain, stopPublishing)
	p.choose(t, "publish", "remote_published")
	p.expectDelivered(t)
}

// 下書きを「公開サーバーには無い」として終えるのは、公開サーバーがそう答えた（code: article_not_found）ときだけ。パス違いなどの 404 は、
// 今までどおり送れなかったものとして記録する。
func TestDraftRefusedByUnrelated404IsStillPending(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	id := syncedDraft(t, e, adm, "下書き", "draft-404", article.KindPost)
	fail, _ := remoteArticleFailureProxy(t, e, SyncActionSaveDraft, http.StatusNotFound, "")
	fail.Store(true)
	form := articleFormFor("直した下書き", "draft-404", actionDraft)
	expectFlash(t, expectRedirect(t, adm.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit"), "article_sync_draft_retry")
	fail.Store(false)
	expectStatus(t, adm.get("/admin/articles"), http.StatusOK)
	if got := e.remote.mustGetArticle(id).Title; got != "直した下書き" {
		t.Errorf("title on the public server after resending = %q", got)
	}
}

// 公開サーバーは、ゴミ箱の記事への送信に「無い」（404・article_not_found）と答え、記事を変えない。書き手がほかの人のゴミ箱の記事を指したときは、
// ほかの人の下書きと同じ 403 で、ゴミ箱にあることも本文も伝えない。
func TestSyncTreatsTrashedArticleAsMissing(t *testing.T) {
	t.Parallel()
	e := newSyncEnv(t)
	editor, writer := e.token("編集者", auth.RoleEditor), e.token("書き手", auth.RoleWriter)
	other := seedArticle(t, e.db, article.Article{Title: "ほかの人の下書き", Slug: "others-draft", ContentMarkdown: "秘密の本文", Status: article.StatusDraft})
	id := seedArticle(t, e.db, article.Article{Title: "ほかの人のゴミ箱の記事", Slug: "others-trash", ContentMarkdown: "秘密の本文", Status: article.StatusDeleted})
	expectSyncStatus(t, e.call(writer, submitRequest(SyncArticle{ID: "mine", Title: "自分の記事"})), http.StatusOK)
	if err := e.server.articles.SoftDelete("mine"); err != nil {
		t.Fatal(err)
	}
	send := func(token, action, id string) (int, string) {
		t.Helper()
		before := e.getArticle(id)
		req := SyncRequest{Action: action, ArticleID: id}
		if action != SyncActionUnpublishArticle {
			req.Article = &SyncArticle{ID: id, Title: "送った題名", ContentMarkdown: "送った本文"}
		}
		rec := e.call(token, e.latest(req))
		if got := e.getArticle(id); got.Version != before.Version || got.Status != before.Status || got.Title != before.Title {
			t.Errorf("%s changed the article: %+v", action, got)
		}
		return rec.Code, rec.Body.String()
	}
	for _, action := range []string{SyncActionPublishArticle, SyncActionSaveDraft, SyncActionSubmitDraft, SyncActionUnpublishArticle} {
		for token, target := range map[string]string{editor: id, writer: "mine"} {
			if token == writer && (action == SyncActionPublishArticle || action == SyncActionUnpublishArticle) {
				continue // 書き手は公開・取り下げをできない。
			}
			code, body := send(token, action, target)
			var out struct{ Code string }
			if err := json.Unmarshal([]byte(body), &out); err != nil || code != http.StatusNotFound || out.Code != SyncArticleNotFoundCode {
				t.Errorf("%s to %s = %d %s, want 404 %s", action, target, code, body, SyncArticleNotFoundCode)
			}
		}
	}
	for _, action := range []string{SyncActionSaveDraft, SyncActionSubmitDraft} {
		draftCode, draftBody := send(writer, action, other)
		trashCode, trashBody := send(writer, action, id)
		if trashCode != http.StatusForbidden || trashCode != draftCode || trashBody != draftBody {
			t.Errorf("%s to another person's trashed article = %d %s, want the same as their draft (%d %s)", action, trashCode, trashBody, draftCode, draftBody)
		}
	}
}
