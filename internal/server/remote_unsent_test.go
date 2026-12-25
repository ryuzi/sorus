package server

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// 公開サーバーに届いていない公開中・予約中の記事を、バナーが知らせ、「公開サーバーへ反映する」が届けること（remote_unsent.go・
// remote_send.go）。画面と要求だけで確かめる。

var bannerCount = regexp.MustCompile(`記事・固定ページ (\d+) 件が未反映`)

// unsentInBanner は、管理画面のバナーに出ている未反映の記事の数を返す（出ていなければ 0）。
func unsentInBanner(t *testing.T, c *client) int {
	t.Helper()
	page := c.get("/admin")
	expectStatus(t, page, http.StatusOK)
	if !bannerShown(page.Body) {
		return 0
	}
	m := bannerCount.FindStringSubmatch(page.Body)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

func expectUnsent(t *testing.T, step string, c *client, want int) {
	t.Helper()
	if got := unsentInBanner(t, c); got != want {
		t.Fatalf("%s: the banner counts %d unsent articles, want %d", step, got, want)
	}
}

// sendingState は、記事の送信の進み具合と結果（GET /admin/remote/settings/push）。
type sendingState struct {
	Running       bool                      `json:"running"`
	Percent       int                       `json:"percent"`
	Text          string                    `json:"text"`
	Message       string                    `json:"message"`
	Failed        bool                      `json:"failed"`
	DirtyArticles remoteDirtyArticleSummary `json:"dirty_articles"`
}

// pressPushButton はバナーの「公開サーバーへ反映する」を押す（画面と同じ要求）。応答を返す。
func pressPushButton(t *testing.T, c *client) *response {
	t.Helper()
	return c.postJSON(testPushPath, url.Values{"articles": {"1"}}, nil)
}

// waitSending は記事の送信が終わるまで待ち、結果を返す。
func waitSending(t *testing.T, c *client) sendingState {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var st sendingState
		expectStatus(t, c.getJSON(testPushPath, &st), http.StatusOK)
		if !st.Running {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("sending did not finish: %+v", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// sendUnsent はボタンを押して送り終えるまで待ち、1件も残らず成功したことを確かめる。
func sendUnsent(t *testing.T, c *client) sendingState {
	t.Helper()
	expectStatus(t, pressPushButton(t, c), http.StatusOK)
	st := waitSending(t, c)
	if st.Failed {
		t.Fatalf("sending failed: %+v", st)
	}
	return st
}

// expectOnServer は、記事 ids が公開サーバーで want の状態（画面に出す状態）かを確かめる。
func expectOnServer(t *testing.T, e *remoteEnv, want article.Status, ids ...string) {
	t.Helper()
	for _, id := range ids {
		a, err := e.remote.server.articles.GetByID(id)
		if err != nil {
			t.Errorf("article %s on the public server: %v, want %s", id, err, want)
		} else if got := article.ViewStatus(a, time.Now()); got != want {
			t.Errorf("article %s on the public server is %s, want %s", id, got, want)
		}
	}
}

// joinWithInvite は「公開先」の画面で招待コードを入れて参加し、参加した後に開く画面を返す。
func joinWithInvite(t *testing.T, e *remoteEnv, adm *client) string {
	t.Helper()
	code, err := EncodeInviteCode(e.remote.srv.URL+e.remote.server.cfg.SyncAPIPath, e.remote.token("root", auth.RoleAdmin))
	if err != nil {
		t.Fatal(err)
	}
	return savedPage(t, adm, adm.postForm("/admin/settings/remote/join", url.Values{"invite_code": {code}}))
}

// 記事がどの経路で公開中になっても、公開サーバーに届いていなければバナーが数え、ボタン1つで届く。下書きは数えも送りもしない。
func TestUnsentArticlesAreCountedAndSentFromEveryPath(t *testing.T) {
	t.Parallel()
	for _, path := range []struct {
		name string
		// publish は、公開サーバーに届かない経路で記事を2件公開中にし、公開サーバーへ公開する方式の画面を開けるようにする。
		publish func(t *testing.T, e *remoteEnv, adm *client)
	}{
		{"published before connecting", func(t *testing.T, e *remoteEnv, adm *client) {
			for _, slug := range []string{"before-1", "before-2"} {
				expectRedirect(t, adm.postForm("/admin/articles/new", articleFormFor("つなぐ前の記事 "+slug, slug, "publish")), "/admin/articles/")
			}
			// つないだ直後の画面から数える。
			if body := joinWithInvite(t, e, adm); !bannerShown(body) || !strings.Contains(body, "記事・固定ページ 2 件が未反映") {
				t.Errorf("the page after joining does not report the unsent articles")
			}
		}},
		{"published on the static site before switching", func(t *testing.T, e *remoteEnv, adm *client) {
			saveFolderDestination(t, adm, t.TempDir())
			e.configure("root", auth.RoleAdmin)
			syncPC(t, e)
			expectRedirect(t, adm.postForm("/admin/publish/method", url.Values{"method": {"static"}}), "/admin/publish")
			for _, slug := range []string{"static-1", "static-2"} {
				expectRedirect(t, adm.postForm("/admin/articles/new", articleFormFor("静的サイトの記事 "+slug, slug, "publish")), "/admin/articles/")
			}
			// 待機中の公開サーバーへは、届いていないと言わない。
			expectUnsent(t, "standby", adm, 0)
			expectRedirect(t, adm.postForm("/admin/publish/method", url.Values{"method": {"remote"}}), "/admin/")
		}},
		{"imported", func(t *testing.T, e *remoteEnv, adm *client) {
			e.configure("root", auth.RoleAdmin)
			expectStatus(t, adm.postImport("/admin/import/run", map[string]string{"account_mode": importAccountCurrent}, "export.xml", importTestWXR), http.StatusOK)
			if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE status = 'published'`); n != 2 {
				t.Fatalf("imported %d published articles, want 2", n)
			}
		}},
		{"published by an AI app", func(t *testing.T, e *remoteEnv, adm *client) {
			e.configure("root", auth.RoleAdmin)
			e.local.allowMCPReaderActions("cms_approve_and_publish")
			token := issueMCPToken(adm, "AI アプリ", "30")
			for i, args := range []map[string]any{{}, {"publish_at": time.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)}} {
				id := seedArticle(t, e.local.db, article.Article{Title: "AI が公開する記事", Slug: "ai-" + strconv.Itoa(i), ContentMarkdown: "本文",
					Status: article.StatusReview})
				args["article_id"] = id
				if isErr, text := e.local.mcpToolJSON(token, "cms_approve_and_publish", args, nil); isErr {
					t.Fatalf("approve %s: %s", id, text)
				}
			}
		}},
	} {
		t.Run(path.name, func(t *testing.T) {
			t.Parallel()
			e := newRemoteEnv(t)
			adm := e.local.loggedIn(admin)
			draft := seedArticle(t, e.local.db, article.Article{Title: "書きかけ", Slug: "wip", ContentMarkdown: "途中", Status: article.StatusDraft})
			path.publish(t, e, adm)

			expectUnsent(t, "before sending", adm, 2)
			if n := e.remote.countRows(`SELECT COUNT(*) FROM articles`); n != 0 {
				t.Fatalf("the public server already has %d articles", n)
			}
			sendUnsent(t, adm)
			if n := e.remote.countRows(`SELECT COUNT(*) FROM articles WHERE status = 'published'`); n != 2 {
				t.Errorf("the public server has %d published articles, want 2", n)
			}
			if n := e.remote.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, draft); n != 0 {
				t.Error("the draft was sent to the public server")
			}
			expectUnsent(t, "after sending", adm, 0)
			syncPC(t, e)
			expectUnsent(t, "after the next sync", adm, 0)
		})
	}
}

// 「日時を決めて予約」「承認して予約」は、公開サーバーにも予約として届き、この PC を閉じていても公開されると伝える。予約中の記事の保存・
// 今すぐ公開・取り消しも、同じように届く。
func TestSchedulesReachPublicServer(t *testing.T) {
	t.Parallel()
	const closedNote = "この PC の SORUS を閉じていても、その時刻に公開されます"
	schedule := func(form url.Values, d time.Duration) url.Values {
		form.Set("publish_at", futureLocal(d))
		return form
	}
	// scheduledOnServer は、記事 id が公開サーバーで、この PC と同じ日時に予約されているかを確かめる。
	scheduledOnServer := func(t *testing.T, e *remoteEnv, id string) {
		t.Helper()
		expectOnServer(t, e, article.StatusScheduled, id)
		if t.Failed() {
			t.FailNow()
		}
		if local, remote := e.local.mustGetArticle(id), e.remote.mustGetArticle(id); !local.PublishedAt.Equal(*remote.PublishedAt) {
			t.Errorf("scheduled for %v on the PC and %v on the public server", local.PublishedAt, remote.PublishedAt)
		}
		expectSyncStatus(t, e.remote.get("/articles/"+e.remote.mustGetArticle(id).Slug), http.StatusNotFound)
	}
	setup := func(t *testing.T) (*remoteEnv, *client) {
		e, adm := newCategoryEnv(t)
		syncPC(t, e)
		return e, adm
	}
	// create は新しい記事を予約して作り、開いた画面で予約したことを伝えるのを確かめて、ID を返す。
	create := func(t *testing.T, e *remoteEnv, adm *client, slug string) string {
		t.Helper()
		loc := expectRedirect(t, adm.postForm("/admin/articles/new", schedule(articleFormFor("予約した記事", slug, "publish"), 72*time.Hour)), "/admin/articles/")
		id := editPathPattern.FindStringSubmatch(loc)[1]
		scheduledOnServer(t, e, id)
		expectContains(t, adm.get(loc).Body, closedNote)
		expectUnsent(t, "scheduled", adm, 0)
		return id
	}

	t.Run("new article, edits, publish now", func(t *testing.T) {
		t.Parallel()
		e, adm := setup(t)
		id := create(t, e, adm, "new-one")

		form := articleFormFor("題名を直した", "new-one", "save")
		loc := expectRedirect(t, adm.postForm("/admin/articles/"+id, form), "/admin/articles/")
		scheduledOnServer(t, e, id)
		if got := e.remote.mustGetArticle(id).Title; got != "題名を直した" {
			t.Errorf("title on the public server = %q", got)
		}
		expectContains(t, adm.get(loc).Body, closedNote)

		expectFlash(t, expectRedirect(t, adm.postForm("/admin/articles/"+id, articleFormFor("題名を直した", "new-one", "publish")), "/admin/articles/"), "remote_published")
		expectOnServer(t, e, article.StatusPublished, id)
		expectUnsent(t, "published now", adm, 0)
	})
	t.Run("cancel and publish again", func(t *testing.T) {
		t.Parallel()
		e, adm := setup(t)
		id := create(t, e, adm, "cancelled")
		loc := expectRedirect(t, adm.postForm("/admin/articles/"+id, articleFormFor("予約した記事", "cancelled", "draft")), "/admin/articles/")
		expectOnServer(t, e, article.StatusDraft, id)
		if got := e.local.mustGetArticle(id).Status; got != article.StatusDraft {
			t.Errorf("status on the PC = %s", got)
		}
		expectContains(t, adm.get(loc).Body, "予約を取り消し、下書きに戻しました")
		expectUnsent(t, "cancelled", adm, 0)
		expectFlash(t, expectRedirect(t, adm.postForm("/admin/articles/"+id, articleFormFor("予約した記事", "cancelled", "publish")), "/admin/articles/"), "remote_published")
		expectOnServer(t, e, article.StatusPublished, id)
	})
	t.Run("approval", func(t *testing.T) {
		t.Parallel()
		e, adm := setup(t)
		for i, async := range []bool{false, true} {
			id := seedArticle(t, e.local.db, article.Article{Title: "校閲待ち", Slug: "review-" + strconv.Itoa(i), ContentMarkdown: "本文",
				Status: article.StatusReview, AuthorID: studentA.ID})
			form := schedule(url.Values{}, 48*time.Hour)
			if async {
				res := adm.postWorkflowAPI(id, "approve-publish", form)
				expectStatus(t, res, http.StatusOK)
				expectContains(t, jsonMessage(t, res), closedNote)
			} else {
				loc := expectRedirect(t, adm.postForm("/admin/articles/"+id+"/approve-publish", form), "/admin/articles/")
				expectContains(t, adm.get(loc).Body, closedNote)
			}
			scheduledOnServer(t, e, id)
		}
		expectUnsent(t, "approved", adm, 0)
	})
	t.Run("public server unavailable", func(t *testing.T) {
		t.Parallel()
		e, adm := setup(t)
		fail, _ := remoteArticleFailureProxy(t, e, SyncActionPublishArticle, http.StatusServiceUnavailable, "")
		syncPC(t, e)
		fail.Store(true)
		loc := expectRedirect(t, adm.postForm("/admin/articles/new", schedule(articleFormFor("届かなかった予約", "offline", "publish"), 72*time.Hour)), "/admin/articles/")
		id := editPathPattern.FindStringSubmatch(loc)[1]
		body := adm.get(loc).Body
		expectNotContains(t, body, closedNote)
		expectContains(t, body, "この PC で予約しましたが、公開サーバーへはまだ届いていません")
		expectUnsent(t, "not delivered", adm, 1)
		fail.Store(false)
		sendUnsent(t, adm)
		scheduledOnServer(t, e, id)
		expectUnsent(t, "delivered", adm, 0)
	})
	t.Run("cancelling fails while unavailable", func(t *testing.T) {
		t.Parallel()
		e, adm := setup(t)
		fail, _ := remoteArticleFailureProxy(t, e, SyncActionUnpublishArticle, http.StatusServiceUnavailable, "")
		syncPC(t, e)
		id := create(t, e, adm, "kept")
		fail.Store(true)
		res := adm.postForm("/admin/articles/"+id, articleFormFor("予約した記事", "kept", "draft"))
		expectStatus(t, res, http.StatusBadGateway)
		expectContains(t, res.Body, "公開サーバーで予約を取り消せなかったため、記事は予約したままです")
		expectOnServer(t, e, article.StatusScheduled, id)
		if got := article.ViewStatus(e.local.mustGetArticle(id), time.Now()); got != article.StatusScheduled {
			t.Errorf("status on the PC = %s, want scheduled", got)
		}
	})
}

// 添付ファイルだけを足した・消した公開中の記事も数え、ボタンで届く。
func TestAttachmentChangesAreUnsent(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	id := savePCArticle(t, e, adm, "", "資料のある記事", "with-file", "uncategorized", "publish")
	syncPC(t, e)
	expectUnsent(t, "published", adm, 0)
	att := adm.mustAttach(id, "資料.pdf", pdfData)
	expectUnsent(t, "attached", adm, 1)
	sendUnsent(t, adm)
	if n := e.remote.countRows(`SELECT COUNT(*) FROM attachments WHERE article_id = ?`, id); n != 1 {
		t.Fatalf("attachments on the public server = %d, want 1", n)
	}
	expectUnsent(t, "sent", adm, 0)

	b, admB := joinPC(t, e)
	syncPC(t, b)
	waitMedia(t, b)
	expectUnsent(t, "another PC", admB, 0)

	expectStatus(t, adm.request(http.MethodDelete, "/admin/articles/"+id+"/attachments/"+att.ID, nil, nil), http.StatusNoContent)
	expectUnsent(t, "removed", adm, 1)
	sendUnsent(t, adm)
	if n := e.remote.countRows(`SELECT COUNT(*) FROM attachments WHERE article_id = ?`, id); n != 0 {
		t.Errorf("attachments on the public server = %d, want 0", n)
	}
	expectUnsent(t, "removal sent", adm, 0)

	// もう1台の PC では、消した資料がまだ残っていても、開いて消えても、未反映に数えない。
	syncPC(t, b)
	expectUnsent(t, "another PC after the removal", admB, 0)
	openArticle(t, b, admB, id)
	expectFiles(t, "another PC opened", b.local, id)
	expectUnsent(t, "another PC opened", admB, 0)
}

// 設定の保存による自動の反映は、届いていない記事を送らない（送れなかった記事は、今までどおり送り直す）。
func TestAutomaticReflectLeavesUnsentArticles(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	fail, _ := remoteArticleFailureProxy(t, e, SyncActionPublishArticle, http.StatusServiceUnavailable, "")
	syncPC(t, e)
	fail.Store(true)
	failed := editPathPattern.FindStringSubmatch(expectRedirect(t, adm.postForm("/admin/articles/new", articleFormFor("送れなかった記事", "failed", "publish")), "/admin/articles/"))[1]
	fail.Store(false)
	waiting := publishedArticle(t, e.local, "たまっている記事", "waiting")
	expectUnsent(t, "before", adm, 2)

	page := savedPage(t, adm, adm.postForm("/admin/settings/theme", url.Values{"theme": {"magazine"}}))
	expectSending(t, "theme saved", page, true)
	var out settingsPushResult
	expectStatus(t, adm.postJSON(testPushPath, nil, &out), http.StatusOK)
	if st := waitSending(t, adm); st.Failed || st.Running {
		t.Errorf("state after the automatic reflect = %+v", st)
	}
	expectOnServer(t, e, article.StatusPublished, failed)
	if n := e.remote.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, waiting); n != 0 {
		t.Error("the automatic reflect published an article the user did not send")
	}
	if out.Message != "公開サーバーへ反映しました" {
		t.Errorf("message = %q, want a success that does not mention the waiting article as a failure", out.Message)
	}
	expectUnsent(t, "after", adm, 1)

	// たまっている記事だけがあるときは、保存した変更が無ければ自動の反映を始めない。
	if err := e.local.server.SyncSettingsFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	expectSending(t, "nothing saved", adm.get("/admin/settings/theme?flash=theme_saved&reflect="+flashRemoteSending).Body, false)
}

// 公開サーバーへ送れない立場（書き手の招待・この PC の書き手）には、届いていない記事のバナーを出さない。
func TestUnsentBannerOnlyForThoseWhoCanSend(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t)
	publishedArticle(t, e.local, "公開中の記事", "local-only")
	adm := e.local.loggedIn(admin)
	e.configure("writer", auth.RoleWriter)
	syncPC(t, e)
	expectUnsent(t, "admin with a writer invite", adm, 0)
	expectStatus(t, pressPushButton(t, adm), http.StatusForbidden)

	e.configure("root", auth.RoleAdmin)
	syncPC(t, e)
	expectUnsent(t, "admin", adm, 1)
	expectUnsent(t, "editor", e.local.loggedIn(chief), 1)
	expectUnsent(t, "writer", e.local.loggedIn(studentA), 0)
	expectStatus(t, pressPushButton(t, e.local.loggedIn(studentA)), http.StatusForbidden)
}

// 公開サーバーで削除された（ゴミ箱に入れた・完全に削除した）記事は、直しても黙って戻さない・作り直さない。編集画面で、起きたことと、選べる2つのボタンを出す。どちらを選んでも、
// バナーから消える。予約中の記事は、もう一度予約するか、予約を取り消すか。バナーは題名と、その記事へ進むことだけ。
func TestDeletedArticleAsksBeforePublishingAgain(t *testing.T) {
	t.Parallel()
	for _, purged := range []bool{true, false} {
		t.Run(map[bool]string{true: "purged", false: "in the trash"}[purged], func(t *testing.T) {
			t.Parallel()
			testDeletedArticleAsks(t, purged)
		})
	}
}

func testDeletedArticleAsks(t *testing.T, purged bool) {
	const reason = "公開サーバーで削除されたため、送っていません。"
	for _, tc := range []struct {
		name, action, flash string
		scheduled           bool
		remains             bool // 公開サーバーに記事が戻るか
	}{
		{"publish again", "publish", "remote_published", false, true},
		{"unpublish", "draft", "remote_unpublished", false, false},
		{"schedule again", "save", "remote_scheduled", true, true},
		{"cancel the schedule", "draft", "remote_unscheduled_draft", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, adm := newCategoryEnv(t)
			form := articleFormFor("消された記事", "purged", "publish")
			choices := []string{"もう一度公開する", "公開をやめる"}
			if tc.scheduled {
				form.Set("publish_at", time.Now().In(jst).Add(48*time.Hour).Format("2006-01-02T15:04"))
				choices = []string{"もう一度予約する", "予約を取り消す"}
			}
			id := editPathPattern.FindStringSubmatch(expectRedirect(t, adm.postForm("/admin/articles/new", form), "/admin/articles/"))[1]
			planned := e.local.mustGetArticle(id).PublishedAt
			syncPC(t, e)
			trashOnServer(t, e, id)
			if purged {
				if _, err := e.remote.server.articles.HardDelete(id); err != nil {
					t.Fatal(err)
				}
			}
			deleted := serverCopy(t, e, id)
			syncPC(t, e)
			expectUnsent(t, "deleted, not edited", adm, 0)
			if _, err := e.local.db.Exec(`UPDATE articles SET content_markdown = '直した本文', version = version + 1 WHERE id = ?`, id); err != nil {
				t.Fatal(err)
			}
			expectUnsent(t, "deleted and edited", adm, 1)
			if got := choicesIn(t, articleWarning(t, adm.get("/admin/articles/"+id+"/edit").Body)); len(got) != 0 {
				t.Errorf("choices before trying to send = %q, want none (the button in the banner sends it)", got)
			}

			// 何度押しても、選ぶまで戻さない・作り直さない。
			for range 2 {
				expectStatus(t, pressPushButton(t, adm), http.StatusOK)
				st := waitSending(t, adm)
				if got := st.DirtyArticles.Articles[id]; !st.Failed || got.Reason != reason || got.Choice != remoteChoicePublish {
					t.Errorf("sending = %+v, want it to report the article that was not sent", st)
				}
			}
			if got := serverCopy(t, e, id); got != deleted {
				t.Fatalf("the public server has %q without asking, want %q", got, deleted)
			}
			banner := between(t, adm.get("/admin").Body, `id="remote-dirty-banner"`, `</main>`)
			expectContains(t, banner, "消された記事", `href="/admin/articles/`+id+`/edit"`)
			expectNotContains(t, banner, reason)
			warning := articleWarning(t, adm.get("/admin/articles/"+id+"/edit").Body)
			if got := choicesIn(t, warning); !strings.Contains(warning, reason) || !slices.Equal(got, choices) {
				t.Errorf("choices in the editor = %q, want %q\n%s", got, choices, warning)
			}

			form = articleFormFor("消された記事", "purged", tc.action)
			expectFlash(t, expectRedirect(t, adm.postForm("/admin/articles/"+id, form), "/admin/articles/"), tc.flash)
			if tc.remains {
				want := article.StatusPublished
				if tc.scheduled {
					want = article.StatusScheduled
				}
				expectOnServer(t, e, want, id)
				if got := e.remote.mustGetArticle(id).PublishedAt; tc.scheduled && (got == nil || !got.Equal(*planned)) {
					t.Errorf("scheduled for %v, want %v", got, planned)
				}
			} else {
				if got := e.local.mustGetArticle(id).Status; got != article.StatusDraft {
					t.Errorf("status on the PC = %s", got)
				}
				if got := serverCopy(t, e, id); got != deleted {
					t.Errorf("the public server has %q after unpublishing, want %q", got, deleted)
				}
			}
			expectUnsent(t, "after choosing", adm, 0)
			syncPC(t, e)
			expectUnsent(t, "after the next sync", adm, 0)
		})
	}
}

// 公開サーバーでも直された記事を開くと、違いを確かめてどちらにするかを選ぶボタンが1つだけ出る（取り込む・差分を見る枠を重ねない）。
func TestOpeningChangedArticleShowsOneChoice(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	id := savePCArticle(t, e, adm, "", "両方で直した記事", "both", "uncategorized", "publish")
	syncPC(t, e)
	bumpRemote(t, e, id, "公開サーバーで直した題名", "公開サーバーで直した本文")
	touchArticle(t, e, id, "この PC で直した本文")
	for _, step := range []string{"before sending", "after the button was pressed"} {
		body := adm.get("/admin/articles/" + id + "/edit").Body
		warning := articleWarning(t, body)
		if got := choicesIn(t, warning); !strings.Contains(warning, "公開サーバー側で変更されています。") || !slices.Equal(got, []string{"公開サーバーとの違いを確認する"}) {
			t.Errorf("%s: choices = %q in %s", step, got, warning)
		}
		expectContains(t, body, `id="remote-conflict-modal"`, "この PC の内容で上書き", "サーバー版を取り込む")
		expectStatus(t, pressPushButton(t, adm), http.StatusOK)
		waitSending(t, adm)
	}
	if got := e.remote.mustGetArticle(id).ContentMarkdown; got != "公開サーバーで直した本文" {
		t.Errorf("the button overwrote the publish server: %q", got)
	}
}

// pushButtonShown は、画面 body のバナーに「公開サーバーへ反映する」が見えているか。
func pushButtonShown(body string) bool {
	_, button, found := strings.Cut(body, `id="remote-push-settings"`)
	tag, _, _ := strings.Cut(button, ">")
	return found && !strings.Contains(tag, " hidden")
}

// 利用者がどちらの内容にするかを選ぶ記事だけが残っているときは、押しても届かないので、バナーに「公開サーバーへ反映する」を出さない（件数・題名・
// 記事へのリンクは残す）。ふつうに送れる記事が1件でもあれば出す。どちらの内容を選んでも、選んだ記事は未反映から消える。
func TestBannerOffersSendingOnlyWhenSomethingCanBeSent(t *testing.T) {
	t.Parallel()
	for _, mixed := range []bool{false, true} {
		t.Run(map[bool]string{false: "only an article to choose", true: "with an article to send"}[mixed], func(t *testing.T) {
			t.Parallel()
			e, adm := newCategoryEnv(t)
			id := savePCArticle(t, e, adm, "", "両方で直した記事", "both", "uncategorized", "publish")
			syncPC(t, e)
			bumpRemote(t, e, id, "公開サーバーで直した題名", "公開サーバーで直した本文")
			touchArticle(t, e, id, "この PC で直した本文")
			count := 1
			if mixed {
				publishedArticle(t, e.local, "ふつうに送れる記事", "plain")
				count = 2
			}
			edit := "/admin/articles/" + id + "/edit"
			check := func(step string, count int, button bool) {
				t.Helper()
				for _, path := range []string{edit, "/admin", "/admin/articles?status=published"} {
					body := adm.get(path).Body
					banner := between(t, body, `id="remote-dirty-banner"`, `<main>`)
					expectContains(t, banner, fmt.Sprintf("%d 件が未反映（両方で直した記事）", count), `href="`+edit+`"`)
					if got := pushButtonShown(body); got != button {
						t.Errorf("%s: %s: the button is shown = %t, want %t", step, path, got, button)
					}
				}
				var st sendingState
				expectStatus(t, adm.getJSON(testPushPath, &st), http.StatusOK)
				if got := st.DirtyArticles; got.Count != count || got.Retryable != button || got.Articles[id].Choice != remoteChoiceVersion {
					t.Errorf("%s: status = %+v, want the same as the banner", step, got)
				}
			}
			check("opened the changed article", count, mixed)
			if mixed {
				expectStatus(t, pressPushButton(t, adm), http.StatusOK)
				if st := waitSending(t, adm); st.Failed {
					t.Errorf("sending = %+v, want only the other article to be sent", st)
				}
				check("sent the other article", 1, false)
			}
			if got := e.remote.mustGetArticle(id).ContentMarkdown; got != "公開サーバーで直した本文" {
				t.Fatalf("the publish server was overwritten without asking: %q", got)
			}

			// 違いを見比べる画面は、公開サーバーの内容を読むだけで、どちらも変えない。
			var diff remoteConflictView
			pull := "/admin/remote/pending/" + id + "/pull-latest"
			expectStatus(t, adm.postJSON(pull, nil, &diff), http.StatusConflict)
			shown := url.Values{"base_updated_at": {diff.ServerUpdatedAt.Format(time.RFC3339Nano)}, "base_fingerprint": {diff.ServerFingerprint}}
			if mixed {
				expectStatus(t, adm.postJSON("/admin/remote/articles/"+id+"/publish", shown, nil), http.StatusOK)
			} else {
				expectStatus(t, adm.postJSON(pull, shown, nil), http.StatusOK)
			}
			body := adm.get(edit).Body // 選んだ後に、画面を開き直す（remote_sync.js）。
			expectNotContains(t, body, `id="remote-article-warning"`)
			if left := e.local.server.getSetting(remoteSettingDirtyArticles, ""); bannerShown(body) || left != "" {
				t.Errorf("the chosen article is still counted: %s", left)
			}
			if pc, server := e.local.mustGetArticle(id).ContentMarkdown, e.remote.mustGetArticle(id).ContentMarkdown; pc != server {
				t.Errorf("the PC has %q and the publish server has %q", pc, server)
			}
		})
	}
}
