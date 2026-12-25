package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// PC が知っている公開サーバーの記事の版（同期の基準）と、今の記事が食い違うかの決まり（syncBaseMatches）。内容の印があれば印だけで、無ければ
// 更新日時で比べる。

// どの操作でも、内容が PC の知っているままなら、更新日時だけが進んでいても食い違いにしない。内容が変わった・基準が無いなら 409 で、何も変えない。
func TestSyncBaseIsComparedByContent(t *testing.T) {
	t.Parallel()
	e := newSyncEnv(t)
	editor, writer := e.token("編集者", auth.RoleEditor), e.token("書き手", auth.RoleWriter)
	full := func(p *SyncPendingArticle) *SyncArticle {
		in := p.SyncArticle
		in.ContentMarkdown = "PC で直した本文"
		return &in
	}
	for name, op := range map[string]struct {
		state, token string
		req          func(p *SyncPendingArticle) SyncRequest
		// 基準の片方だけが欠けた要求を断るか（ゴミ箱へ移す操作は、両方が要る）。
		needsBoth bool
	}{
		"publish": {"published", editor, func(p *SyncPendingArticle) SyncRequest {
			return SyncRequest{Action: SyncActionPublishArticle, Article: full(p)}
		}, false},
		"save a draft": {"draft", editor, func(p *SyncPendingArticle) SyncRequest {
			return SyncRequest{Action: SyncActionSaveDraft, Article: full(p)}
		}, false},
		"submit": {"review", editor, func(p *SyncPendingArticle) SyncRequest {
			return SyncRequest{Action: SyncActionSubmitDraft, Article: full(p)}
		}, false},
		"propose a change": {"published", writer, func(p *SyncPendingArticle) SyncRequest {
			return SyncRequest{Action: SyncActionSubmitProposal, Article: full(p)}
		}, false},
		"approve": {"review", editor, func(p *SyncPendingArticle) SyncRequest { return publishRequest(p.ID) }, false},
		"schedule": {"review", editor, func(p *SyncPendingArticle) SyncRequest {
			at := time.Now().Add(48 * time.Hour)
			return SyncRequest{Action: SyncActionScheduleArticle, ArticleID: p.ID, PublishAt: &at}
		}, false},
		"cancel the schedule": {"scheduled", editor, func(p *SyncPendingArticle) SyncRequest {
			return SyncRequest{Action: SyncActionUnscheduleArticle, ArticleID: p.ID}
		}, false},
		"unpublish": {"published", editor, func(p *SyncPendingArticle) SyncRequest {
			return SyncRequest{Action: SyncActionUnpublishArticle, ArticleID: p.ID}
		}, false},
		"trash": {"published", editor, func(p *SyncPendingArticle) SyncRequest {
			return SyncRequest{Action: SyncActionDeleteArticle, ArticleID: p.ID}
		}, true},
	} {
		for _, tc := range []struct {
			name              string
			time, fingerprint string // now は今の版、old は前の版、空は送らない
			accepted          bool
		}{
			{"the same version", "now", "now", true},
			{"only the time moved on", "old", "now", true},
			{"the content changed", "old", "old", false},
			{"the content changed within the same time", "now", "old", false},
			{"no fingerprint, the same time", "now", "", !op.needsBoth},
			{"no fingerprint, an older time", "old", "", false},
			{"no time", "", "now", !op.needsBoth},
			{"nothing to compare", "", "", false},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				id := trashTestArticle(t, e, op.state, article.KindPost, "")
				p, err := storedSyncArticle(t.Context(), e.db, id)
				if err != nil {
					t.Fatal(err)
				}
				req := op.req(p)
				req.ClientID = "pc"
				if tc.time != "" {
					at := p.UpdatedAt
					if tc.time == "old" {
						at = at.Add(-time.Hour)
					}
					req.BaseUpdatedAt = &at
				}
				switch tc.fingerprint {
				case "now":
					req.BaseFingerprint = p.fingerprint()
				case "old":
					req.BaseFingerprint = SyncArticle{ID: id, Title: "前の版"}.fingerprint()
				}
				rec := e.call(op.token, req)
				if tc.accepted {
					expectSyncStatus(t, rec, http.StatusOK)
					return
				}
				expectSyncStatus(t, rec, http.StatusConflict)
				if code := syncBodyCode(t, rec); code != SyncConflictCode {
					t.Errorf("code = %q, want %q: %s", code, SyncConflictCode, rec.Body)
				}
				if got, err := storedSyncArticle(t.Context(), e.db, id); err != nil || got.fingerprint() != p.fingerprint() || !got.UpdatedAt.Equal(p.UpdatedAt) {
					t.Errorf("the refused request changed the article: %+v, %v", got, err)
				}
			})
		}
	}
}

func mustExecSQL(t *testing.T, env *testEnv, query string, args ...any) {
	t.Helper()
	if _, err := env.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

// twoPCsWithArticle は、PC A が公開した記事を PC B も受け取った状態にする。
func twoPCsWithArticle(t *testing.T) (a *remoteEnv, admA *client, b *remoteEnv, admB *client, id string) {
	t.Helper()
	a, admA = newCategoryEnv(t)
	id = savePCArticle(t, a, admA, "", "2台で直す記事", "shared", "uncategorized", "publish")
	b, admB = joinPC(t, a)
	syncPC(t, a)
	syncPC(t, b)
	return a, admA, b, admB, id
}

// ほかの PC が同じ内容を送り直した・添付資料だけを変えたなら、この PC で直した記事は、開いてからでも開かずにでも、ボタン1つで届く。前の版が
// 残した「食い違い」の記録があっても、開けば届くようになる。
func TestSameContentFromOtherPCIsNotAConflict(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(t *testing.T, a *remoteEnv, admA *client, id string){
		"sent the same content again": func(t *testing.T, a *remoteEnv, admA *client, id string) {
			savePCArticle(t, a, admA, id, "2台で直す記事", "shared", "uncategorized", "publish")
		},
		"changed only an attachment": func(t *testing.T, a *remoteEnv, admA *client, id string) {
			admA.mustAttach(id, "資料.pdf", pdfData)
			sendUnsent(t, admA)
		},
	} {
		for _, step := range []string{"send", "open", "recorded"} {
			t.Run(name+"/"+step, func(t *testing.T) {
				t.Parallel()
				a, admA, b, admB, id := twoPCsWithArticle(t)
				before := a.remote.mustGetArticle(id)
				change(t, a, admA, id)
				if after := a.remote.mustGetArticle(id); after.UpdatedAt.Equal(before.UpdatedAt) || remoteFingerprint(t, a, id) != b.local.mustGetArticle(id).RemoteFingerprint {
					t.Fatal("the other PC was expected to move only the time")
				}
				touchArticle(t, b, id, "B で直した本文")
				if step == "recorded" {
					s := b.local.server
					rev, _ := s.remoteDestination(s.loadRemoteConfig())
					s.recordRemoteArticleResult(rev, remoteDirtyArticle{ID: id, Title: "2台で直す記事", Op: remoteArticlePublish},
						&remoteError{Status: http.StatusConflict, Code: SyncConflictCode})
				}
				if step != "send" {
					body := admB.get("/admin/articles/" + id + "/edit").Body
					expectNotContains(t, body, "公開サーバー側で変更されています。")
					if got := choicesIn(t, articleWarning(t, body)); len(got) != 0 || !pushButtonShown(body) {
						t.Errorf("choices = %q, the banner offers to send = %t, want only the button in the banner", got, pushButtonShown(body))
					}
				}
				sendUnsent(t, admB)
				if got := a.remote.mustGetArticle(id).ContentMarkdown; got != "B で直した本文" {
					t.Errorf("body on the public server = %q", got)
				}
				expectUnsent(t, "sent", admB, 0)
			})
		}
	}
}

// 本文が同じでも、公開サーバーで公開をやめた・公開日時を変えた・ゴミ箱に入れた記事は、直した PC から送っても上書きせず、勝手に公開し直さない。
// 開くのと送るのがどの順でも、編集画面には次に選ぶボタンが必ず出る。違いを見た後に公開サーバーでまた変わっていれば、上書きもしない。
func TestChangedOnServerIsNeverOverwrittenWithoutAsking(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]string{
		"unpublished":      `status = 'draft'`,
		"new publish time": `published_at = '2020-01-02 03:04:05'`,
		"trashed":          `status = 'deleted'`,
		"new content":      `content_markdown = '公開サーバーで直した本文'`,
	} {
		for _, order := range [][]string{{"send", "open", "send", "open"}, {"open", "send", "open"}} {
			t.Run(name+"/"+strings.Join(order, " "), func(t *testing.T) {
				t.Parallel()
				a, _, b, admB, id := twoPCsWithArticle(t)
				mustExecSQL(t, a.remote.testEnv, `UPDATE articles SET `+set+`, updated_at = datetime('now', '+1 hour'), version = version + 1 WHERE id = ?`, id)
				want := remoteFingerprint(t, a, id)
				touchArticle(t, b, id, "B で直した本文")
				for i, step := range order {
					if step == "send" {
						expectStatus(t, pressPushButton(t, admB), http.StatusOK)
						waitSending(t, admB)
					} else if name == "trashed" && i == 0 {
						continue // ゴミ箱の記事は公開サーバーから読めず、送るまで分からない。
					} else if warning := articleWarning(t, admB.get("/admin/articles/"+id+"/edit").Body); len(choicesIn(t, warning)) == 0 {
						t.Errorf("step %d: the editor offers nothing to choose:\n%s", i+1, warning)
					}
					if got := remoteFingerprint(t, a, id); got != want {
						t.Fatalf("step %d (%s): the public server was overwritten without asking", i+1, step)
					}
				}
				if name == "trashed" {
					return
				}

				var diff remoteConflictView
				expectStatus(t, admB.postJSON("/admin/remote/pending/"+id+"/pull-latest", nil, &diff), http.StatusConflict)
				shown := url.Values{"base_updated_at": {diff.ServerUpdatedAt.Format(time.RFC3339Nano)}, "base_fingerprint": {diff.ServerFingerprint}}
				mustExecSQL(t, a.remote.testEnv, `UPDATE articles SET title = '見た後に変わった題名' WHERE id = ?`, id)
				want = remoteFingerprint(t, a, id)
				expectStatus(t, admB.postJSON("/admin/remote/articles/"+id+"/publish", shown, &diff), http.StatusConflict)
				if got := remoteFingerprint(t, a, id); got != want || diff.ServerTitle != "見た後に変わった題名" {
					t.Errorf("overwriting an unseen version: changed = %t, shown title = %q", got != want, diff.ServerTitle)
				}
			})
		}
	}
}

// 食い違いのほかの理由（ほかの人が公開サーバーで編集中など）で断られた記録は、開いて内容が食い違っていないと分かっても消さない。選ぶボタンが
// 残り、その理由が無くなれば、違いを見てこの PC の内容で送れる。
func TestOpeningKeepsOtherRefusals(t *testing.T) {
	t.Parallel()
	a, _, b, admB, id := twoPCsWithArticle(t)
	if _, err := a.remote.server.locker.Acquire(t.Context(), id, chief.ID); err != nil {
		t.Fatal(err)
	}
	touchArticle(t, b, id, "B で直した本文")
	expectStatus(t, pressPushButton(t, admB), http.StatusOK)
	if st := waitSending(t, admB); !st.Failed {
		t.Fatalf("sending = %+v, want a refusal while another person is editing", st)
	}
	for range 2 {
		if got := choicesIn(t, articleWarning(t, admB.get("/admin/articles/"+id+"/edit").Body)); len(got) != 1 {
			t.Errorf("choices = %q, want one", got)
		}
	}
	if err := a.remote.server.locker.Release(t.Context(), id, chief.ID); err != nil {
		t.Fatal(err)
	}
	var diff remoteConflictView
	expectStatus(t, admB.postJSON("/admin/remote/pending/"+id+"/pull-latest", nil, &diff), http.StatusConflict)
	expectStatus(t, admB.postJSON("/admin/remote/articles/"+id+"/publish", url.Values{
		"base_updated_at": {diff.ServerUpdatedAt.Format(time.RFC3339Nano)}, "base_fingerprint": {diff.ServerFingerprint}}, nil), http.StatusOK)
	if got := a.remote.mustGetArticle(id).ContentMarkdown; got != "B で直した本文" {
		t.Errorf("body on the public server = %q", got)
	}
	expectUnsent(t, "sent", admB, 0)
}
