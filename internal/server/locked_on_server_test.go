package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/mcp"
)

// 公開サーバーで記事を開いている人がいる（編集ロック）ために送れなかったときは、そのことを伝える。記事の内容は食い違っていないので、
// 「違いを確認する」は出さず、相手が閉じたらいつもの操作で届く。

const editingReason = "ほかの PC で編集中のため送れませんでした"

// lockOnServer は、公開サーバーで chief が記事 id を開いている間にし、閉じる関数を返す。
func lockOnServer(t *testing.T, e *testEnv, id string) (closeArticle func()) {
	t.Helper()
	if _, err := e.server.locker.Acquire(t.Context(), id, chief.ID); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := e.server.locker.Release(t.Context(), id, chief.ID); err != nil {
			t.Fatal(err)
		}
	}
}

// 編集ロックで断る同期の応答は、どの操作でも同じ code（SyncLockedCode）で、記事を変えない。閉じれば、同じ要求が通る。
func TestSyncRefusedWhileOpenOnServer(t *testing.T) {
	t.Parallel()
	e := newSyncEnv(t)
	editor := e.token("編集者", auth.RoleEditor)
	ops := syncBaseOperations(e)
	byID := func(action string) func(p *SyncPendingArticle) SyncRequest {
		return func(p *SyncPendingArticle) SyncRequest { return SyncRequest{Action: action, ArticleID: p.ID} }
	}
	ops["restore from the trash"] = syncBaseOperation{state: "draft", token: editor, req: byID(SyncActionRestoreArticle)}
	ops["delete for good"] = syncBaseOperation{state: "draft", token: editor, req: byID(SyncActionPurgeArticle)}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			id := trashTestArticle(t, e, op.state, article.KindPost, "")
			p, err := storedSyncArticle(t.Context(), e.db, id)
			if err != nil {
				t.Fatal(err)
			}
			req := op.req(p)
			if req.Action == SyncActionRestoreArticle || req.Action == SyncActionPurgeArticle {
				if err := e.server.articles.SoftDelete(id); err != nil {
					t.Fatal(err)
				}
			}
			before := e.mustGetArticle(id)
			req.ClientID, req.BaseUpdatedAt, req.BaseFingerprint = "pc", &p.UpdatedAt, p.fingerprint()
			closeArticle := lockOnServer(t, e.testEnv, id)
			rec := e.call(op.token, req)
			expectSyncStatus(t, rec, http.StatusConflict)
			if code := syncBodyCode(t, rec); code != SyncLockedCode {
				t.Errorf("code = %q, want %q: %s", code, SyncLockedCode, rec.Body)
			}
			if got := e.mustGetArticle(id); got.Version != before.Version || got.Status != before.Status {
				t.Errorf("the refused request changed the article: %+v", got)
			}
			closeArticle()
			expectSyncStatus(t, e.call(op.token, req), http.StatusOK)
		})
	}
}

// PC の知っている版の後に、公開サーバーで記事の状態が変わった（公開された・校閲待ちでなくなった・ゴミ箱から戻された）ための断りは、内容の
// 食い違いと同じ code にする。PC は、利用者が確かめるまで送り直さない。
func TestSyncStateChangedOnServerIsAConflict(t *testing.T) {
	t.Parallel()
	e := newSyncEnv(t)
	editor, at := e.token("編集者", auth.RoleEditor), time.Now().Add(48*time.Hour)
	for name, tc := range map[string]struct {
		known string // PC の知っている状態
		now   article.Status
		req   SyncRequest
	}{
		"delete a restored article for good":  {"draft", article.StatusDraft, SyncRequest{Action: SyncActionPurgeArticle}},
		"save a published article as a draft": {"draft", article.StatusPublished, SyncRequest{Action: SyncActionSaveDraft}},
		"submit a published article":          {"review", article.StatusPublished, SyncRequest{Action: SyncActionSubmitDraft}},
		"approve a draft":                     {"review", article.StatusDraft, SyncRequest{Action: SyncActionPublishArticle}},
		"schedule a draft":                    {"review", article.StatusDraft, SyncRequest{Action: SyncActionScheduleArticle, PublishAt: &at}},
		"schedule a published article":        {"review", article.StatusPublished, SyncRequest{Action: SyncActionScheduleArticle, PublishAt: &at}},
		"cancel the schedule of a draft":      {"scheduled", article.StatusDraft, SyncRequest{Action: SyncActionUnscheduleArticle}},
	} {
		t.Run(name, func(t *testing.T) {
			id := trashTestArticle(t, e, tc.known, article.KindPost, "")
			p, err := storedSyncArticle(t.Context(), e.db, id)
			if err != nil {
				t.Fatal(err)
			}
			a := e.mustGetArticle(id)
			if a.Status, a.PublishedAt = tc.now, nil; tc.now == article.StatusPublished {
				a.PublishedAt = ago(time.Hour)
			}
			if err := e.server.articles.Save(a); err != nil {
				t.Fatal(err)
			}
			before, err := storedSyncArticle(t.Context(), e.db, id)
			if err != nil {
				t.Fatal(err)
			}
			req := tc.req
			req.ClientID, req.BaseUpdatedAt, req.BaseFingerprint = "pc", &p.UpdatedAt, p.fingerprint()
			if req.Action == SyncActionSaveDraft || req.Action == SyncActionSubmitDraft {
				in := p.SyncArticle
				in.ContentMarkdown = "PC で直した本文"
				req.Article = &in
			} else {
				req.ArticleID = id
			}
			rec := e.call(editor, req)
			expectSyncStatus(t, rec, http.StatusConflict)
			if code := syncBodyCode(t, rec); code != SyncConflictCode {
				t.Errorf("code = %q, want %q: %s", code, SyncConflictCode, rec.Body)
			}
			if got, err := storedSyncArticle(t.Context(), e.db, id); err != nil || got.fingerprint() != before.fingerprint() {
				t.Errorf("the refused request changed the article: %+v, %v", got, err)
			}
		})
	}
}

// 送れなかった記録が食い違い（利用者がどちらの内容にするかを選ぶ）になるのは、公開サーバーが SyncConflictCode で断ったときだけ。編集中や、
// 理由の分からない 409 は、そのまま送り直せる。
func TestOnlyConflictCodeAsksWhichVersion(t *testing.T) {
	t.Parallel()
	for code, want := range map[string]remoteChoice{SyncConflictCode: remoteChoiceVersion, SyncLockedCode: "", SyncCheckedOutCode: "", "": ""} {
		item := remoteDirtyArticle{Op: remoteArticlePublish}
		item.ErrorCode, item.RemoteStatus = remoteArticleResultCode(&remoteError{Status: http.StatusConflict, Code: code})
		if item.Choice() != want || item.Retryable() != (want == "") {
			t.Errorf("%q: choice = %q, retryable = %t, want %q", code, item.Choice(), item.Retryable(), want)
		}
		for lang, editing := range map[string]string{"ja": editingReason, "en": "another PC is editing it"} {
			if got := item.Reason(lang); strings.Contains(got, editing) != (code == SyncLockedCode || code == SyncCheckedOutCode) {
				t.Errorf("%q in %s: %q", code, lang, got)
			}
		}
	}
}

// expectEditing は、編集画面の知らせが「編集中」だけを伝え、選ぶボタンを出さず、「公開サーバーへ反映する」を押せることを確かめる。
func expectEditing(t *testing.T, adm *client, id string) {
	t.Helper()
	body := adm.get("/admin/articles/" + id + "/edit").Body
	warning := articleWarning(t, body)
	if got := choicesIn(t, warning); len(got) != 0 || !strings.Contains(warning, editingReason) {
		t.Errorf("choices = %q, want none with %q in\n%s", got, editingReason, warning)
	}
	if button := between(t, body, `id="remote-push-settings"`, "</button>"); !strings.Contains(button, "data-retryable") || strings.Contains(button, " hidden") {
		t.Errorf("the button is not ready: %s", button)
	}
}

// 公開中の記事の公開・公開の取りやめ・ゴミ箱への移動が、公開サーバーで開いている人がいて届かなかったとき、「編集中」と伝え、公開サーバーの
// 記事を変えない。閉じるまでは何度押しても同じで、閉じた後は「公開サーバーへ反映する」で届く。
func TestPublishedArticleOpenOnServer(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		do     func(t *testing.T, e *remoteEnv, adm *client, id string)
		pc, on article.Status // 閉じて送った後の、PC と公開サーバーの状態
	}{
		"send an edited article": {func(t *testing.T, e *remoteEnv, adm *client, id string) {
			touchArticle(t, e, id, "PC で直した本文")
		}, article.StatusPublished, article.StatusPublished},
		"publish from the editor": {func(t *testing.T, e *remoteEnv, adm *client, id string) {
			form := articleFormFor("開いている記事", "open", "publish")
			form.Set("content_markdown", "PC で直した本文")
			expectFlash(t, expectRedirect(t, adm.postForm("/admin/articles/"+id, form), "/admin/articles/"), "remote_publish_failed")
		}, article.StatusPublished, article.StatusPublished},
		"unpublish": {func(t *testing.T, e *remoteEnv, adm *client, id string) {
			res := adm.postForm("/admin/articles/"+id, articleFormFor("開いている記事", "open", "draft"))
			expectStatus(t, res, http.StatusBadGateway)
			expectContains(t, res.Body, editingReason)
		}, article.StatusDraft, article.StatusDraft},
		"trash": {func(t *testing.T, e *remoteEnv, adm *client, id string) {
			res := adm.postForm("/admin/articles/"+id+"/delete", nil)
			expectStatus(t, res, http.StatusBadGateway)
			expectContains(t, res.Body, editingReason)
		}, article.StatusDeleted, article.StatusDeleted},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, adm := newCategoryEnv(t)
			id := savePCArticle(t, e, adm, "", "開いている記事", "open", "uncategorized", "publish")
			syncPC(t, e)
			before := serverCopy(t, e, id)
			closeArticle := lockOnServer(t, e.remote.testEnv, id)
			tc.do(t, e, adm, id)
			for range 2 {
				expectStatus(t, pressPushButton(t, adm), http.StatusOK)
				if st := waitSending(t, adm); st.DirtyArticles.Failed != 1 || !st.DirtyArticles.Retryable {
					t.Errorf("while it is open: %+v", st.DirtyArticles)
				}
				expectEditing(t, adm, id)
				if got := serverCopy(t, e, id); got != before {
					t.Errorf("the public server has %q, want %q", got, before)
				}
			}
			closeArticle()
			sendUnsent(t, adm)
			expectUnsent(t, "after it was closed", adm, 0)
			if a := e.local.mustGetArticle(id); a.Status != tc.pc {
				t.Errorf("on this PC: %s, want %s", a.Status, tc.pc)
			}
			expectOnServer(t, e, tc.on, id)
			if tc.on == article.StatusPublished {
				expectInSync(t, e, id)
			}
		})
	}
}

// 下書きの保存と完全な削除が、公開サーバーで開いている人がいて届かなかったときも、「編集中」と伝え、閉じた後に自動で届く。ゴミ箱への移動は、
// どちらの記事も変えずに断り、閉じた後にもう一度移せる。
func TestDraftOpenOnServer(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (*remoteEnv, *client, string) {
		e, adm := newCategoryEnv(t)
		return e, adm, syncedDraft(t, e, adm, "開いている下書き", "open-draft", article.KindPost)
	}
	save := func(t *testing.T, adm *client, id, flash string) {
		t.Helper()
		form := articleFormFor("開いている下書き", "open-draft", actionDraft)
		form.Set("content_markdown", "PC で直した下書き")
		expectFlash(t, expectRedirect(t, adm.postForm("/admin/articles/"+id, form), "/admin/articles/"), flash)
	}
	t.Run("save", func(t *testing.T) {
		t.Parallel()
		e, adm, id := setup(t)
		closeArticle := lockOnServer(t, e.remote.testEnv, id)
		save(t, adm, id, "article_sync_draft_local")
		expectUnsent(t, "refused", adm, 1)
		warning := between(t, adm.get("/admin/articles/"+id+"/edit").Body, `id="remote-article-warning"`, `</section>`)
		if got := choicesIn(t, warning); len(got) != 0 || !strings.Contains(warning, editingReason) {
			t.Errorf("choices = %q, want none with %q in\n%s", got, editingReason, warning)
		}
		closeArticle()
		if n := e.local.server.RetryRemoteDraftSyncs(t.Context()); n != 1 {
			t.Errorf("sent %d drafts after it was closed, want 1", n)
		}
		expectUnsent(t, "after it was closed", adm, 0)
		if got := e.remote.mustGetArticle(id); got.Status != article.StatusDraft || got.ContentMarkdown != "PC で直した下書き" {
			t.Errorf("on the public server: %s %q", got.Status, got.ContentMarkdown)
		}
	})
	t.Run("save after it was changed there", func(t *testing.T) {
		t.Parallel()
		e, adm, id := setup(t)
		closeArticle := lockOnServer(t, e.remote.testEnv, id)
		save(t, adm, id, "article_sync_draft_local")
		bumpRemote(t, e, id, "公開サーバーの題名", "公開サーバーの本文")
		closeArticle()
		for range 2 {
			if n := e.local.server.RetryRemoteDraftSyncs(t.Context()); n != 0 {
				t.Errorf("sent %d drafts over the change on the public server", n)
			}
		}
		if item := e.local.server.remoteDirtyArticles()[id]; !item.Conflict() {
			t.Errorf("record = %+v, want a conflict", item)
		}
		if got := e.remote.mustGetArticle(id); got.ContentMarkdown != "公開サーバーの本文" {
			t.Errorf("on the public server: %q", got.ContentMarkdown)
		}
	})
	t.Run("trash", func(t *testing.T) {
		t.Parallel()
		e, adm, id := setup(t)
		closeArticle := lockOnServer(t, e.remote.testEnv, id)
		res := adm.postForm("/admin/articles/"+id+"/delete", nil)
		expectContains(t, res.Body, editingReason)
		if a := e.local.mustGetArticle(id); a.Status != article.StatusDraft {
			t.Errorf("on this PC: %s", a.Status)
		}
		expectOnServer(t, e, article.StatusDraft, id)
		closeArticle()
		expectRedirect(t, adm.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted")
		expectOnServer(t, e, article.StatusDeleted, id)
	})
	t.Run("delete for good", func(t *testing.T) {
		t.Parallel()
		e, adm, id := setup(t)
		expectRedirect(t, adm.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted")
		closeArticle := lockOnServer(t, e.remote.testEnv, id)
		expectRedirect(t, adm.postForm("/admin/articles/"+id+"/purge", nil), "/admin/articles?status=deleted")
		expectOnServer(t, e, article.StatusDeleted, id)
		closeArticle()
		e.local.server.RetryRemoteDraftSyncs(t.Context())
		if _, err := e.remote.server.articles.GetByID(id); !errors.Is(err, article.ErrNotFound) {
			t.Errorf("on the public server after it was closed: %v, want it gone", err)
		}
		expectUnsent(t, "after it was closed", adm, 0)
	})
}

// 公開サーバーで記事を開いている人がいて案を反映できなかったときは、内容が変わったとは言わずに「編集中」と伝え、閉じた後に反映できる。
func TestProposalOpenOnServer(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "一\n二")
	seedRemoteLiveProposal(t, e, id, proposalA, mcp.ProposalChanges{ContentMarkdown: newTitle("一\nAI の二")})
	_, action, form := openRemoteProposal(t, ed, id)
	closeArticle := lockOnServer(t, e.remote.testEnv, id)
	expectRedirect(t, submitProposal(ed, action, form, SyncProposalAccept), manuscriptProposalURL(id)+"?flash="+flashRemoteProposalCheckedOut)
	if a := e.remote.mustGetArticle(id); a.ContentMarkdown != "一\n二" || !e.remote.hasProposal(id) {
		t.Errorf("the refused proposal changed the public server: %+v", a)
	}
	closeArticle()
	expectRedirect(t, submitProposal(ed, action, form, SyncProposalAccept), "/admin/manuscripts?flash="+flashRemoteProposalAppliedLocal)
	if a := e.remote.mustGetArticle(id); a.ContentMarkdown != "一\nAI の二" {
		t.Errorf("on the public server: %q", a.ContentMarkdown)
	}
}

// 公開サーバーに届いていない予約は、その時刻に公開されないので、編集画面に「自動で公開されます」と出さない。届けば出す。静的サイトを使って
// いるときは、この PC が公開するので出す。
func TestScheduleNoticeOnlyWhenDelivered(t *testing.T) {
	t.Parallel()
	at := time.Now().Add(48 * time.Hour).In(time.FixedZone("JST", 9*60*60)).Truncate(time.Minute)
	form := articleFormFor("予約した記事", "scheduled", "publish")
	form.Set("publish_at", at.Format("2006-01-02T15:04"))
	promised := func(t *testing.T, adm *client, id string) bool {
		t.Helper()
		body := adm.get("/admin/articles/" + id + "/edit").Body
		expectContains(t, body, `value="save"`) // 編集できる画面
		tag := between(t, body, `id="schedule-banner"`, ">")
		return !strings.Contains(tag, " hidden")
	}
	t.Run("the public server", func(t *testing.T) {
		t.Parallel()
		e, adm := newCategoryEnv(t)
		fail, _ := remoteArticleFailureProxy(t, e, SyncActionPublishArticle, http.StatusServiceUnavailable, "")
		syncPC(t, e)
		fail.Store(true)
		loc := expectRedirect(t, adm.postForm("/admin/articles/new", form), "/admin/articles/")
		expectFlash(t, loc, flashRemoteScheduleFailed)
		id := editPathPattern.FindStringSubmatch(loc)[1]
		expectContains(t, adm.get("/admin/articles/"+id+"/edit").Body, `id="remote-article-warning"`)
		if promised(t, adm, id) {
			t.Error("the schedule has not reached the public server, but the screen says it will be published")
		}

		// 時刻が来ても、この PC は送らず、公開サーバーの読者には見えない。
		later := at.Add(time.Hour)
		for _, s := range []*Server{e.local.server, e.remote.server} {
			s.setNow(func() time.Time { return later })
			onCleanup(t, func() { s.setNow(nil) })
		}
		fail.Store(false)
		e.local.server.onScheduledPublished([]string{id})
		syncPC(t, e)
		if _, err := e.remote.server.articles.GetByID(id); !errors.Is(err, article.ErrNotFound) {
			t.Errorf("at the scheduled time, on the public server: %v, want no article", err)
		}
		expectStatus(t, e.remote.newClient().get("/articles/scheduled"), http.StatusNotFound)
		e.local.server.setNow(nil)
		e.remote.server.setNow(nil)

		sendUnsent(t, adm)
		expectOnServer(t, e, article.StatusScheduled, id)
		if !promised(t, adm, id) {
			t.Error("the schedule has reached the public server, but the screen does not say when it will be published")
		}
	})
	t.Run("the static site", func(t *testing.T) {
		t.Parallel()
		e := newTestEnv(t)
		adm := e.loggedIn(admin)
		saveFolderDestination(t, adm, t.TempDir())
		id := editPathPattern.FindStringSubmatch(expectRedirect(t, adm.postForm("/admin/articles/new", form), "/admin/articles/"))[1]
		if !promised(t, adm, id) {
			t.Error("the screen does not say when the article will be published")
		}
	})
}

// 「公開サーバーへ反映する」で送れなかったことを伝える文は、起きたことだけにする。ボタンは同じ画面にあり、そのまま押せる。
func TestFailedSendLeavesTheButton(t *testing.T) {
	t.Parallel()
	texts := map[string]string{"ja": "公開サーバーへ反映する", "en": "Send to publish server"}
	expectButton := func(t *testing.T, adm *client, path string) {
		t.Helper()
		button := between(t, adm.get(path).Body, `id="remote-push-settings"`, "</button>")
		if strings.Contains(button, " hidden") || strings.Contains(button, " disabled") {
			t.Errorf("the button cannot be pressed: %s", button)
		}
	}
	for name, action := range map[string]string{"remote_push_outcome_unknown": SyncActionSyncSettings, "remote_push_gallery_failed": SyncActionSyncMedia} {
		for lang, button := range texts {
			t.Run(name+"/"+lang, func(t *testing.T) {
				t.Parallel()
				e, adm := newCategoryEnv(t)
				fail, _ := remoteArticleFailureProxy(t, e, action, http.StatusInternalServerError, "")
				m := adm.mustUpload("gate.png", "正門", "")
				form := structureForm(nil, "")
				setGalleryFormField(form, "tag", "学校")
				expectRedirect(t, adm.postForm("/admin/settings/structure", form), "/admin/settings/structure")
				expectStatus(t, bulkTags(t, adm, `{"media_ids":["`+m.ID+`"],"add_tags":["学校"]}`), http.StatusOK)
				fail.Store(true)
				adm.get("/admin/set-lang?lang=" + lang + "&return=/admin")
				var out struct {
					Message string `json:"message"`
				}
				expectStatus(t, adm.postJSON(testPushPath, nil, &out), http.StatusBadGateway)
				if want, _, _ := strings.Cut(i18n.Translate(lang, name, "%"), "%"); !strings.Contains(out.Message, want) || strings.Contains(out.Message, button) {
					t.Errorf("message = %q, want %q without the name of the button", out.Message, want)
				}
				expectButton(t, adm, "/admin")
			})
		}
	}
	t.Run("remote_dirty_timeout", func(t *testing.T) {
		t.Parallel()
		e, adm := newCategoryEnv(t)
		id := savePCArticle(t, e, adm, "", "届かない記事", "slow", "uncategorized", "publish")
		syncPC(t, e)
		touchArticle(t, e, id, "PC で直した本文")
		s := e.local.server
		destination, _ := s.remoteDestination(s.loadRemoteConfig())
		s.recordRemoteArticleResult(destination, remoteDirtyArticle{ID: id, Title: "届かない記事", Op: remoteArticlePublish}, context.DeadlineExceeded)
		path := "/admin/articles/" + id + "/edit"
		if warning := articleWarning(t, adm.get(path).Body); !strings.Contains(warning, "公開サーバーの応答が時間内に届きませんでした。</p>") {
			t.Errorf("warning = %s", warning)
		}
		expectButton(t, adm, path)
		sendUnsent(t, adm)
		expectUnsent(t, "sent", adm, 0)
	})
}
