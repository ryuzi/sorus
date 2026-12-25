package server

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// 「公開サーバーへ反映する」で記事をまとめて届ける送信（remote_send.go）。

// 記事は、画像・添付ファイル・フォトギャラリーの写真とともに届き、公開日時は PC と同じになる。結果はボタンを押した画面か、次に開いた画面に
// 1回だけ、画面の言葉で出る。
func TestPressingPushSendsArticlesWithTheirFiles(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t)
	ed := e.local.loggedIn(chief)
	adm := e.local.loggedIn(admin)
	m := ed.mustUpload("festival.png", "文化祭", "模擬店の様子")
	e.local.tagMedia(m.ID, "文化祭")
	gallery := articleFormFor("文化祭の記録", "festival", "publish")
	gallery.Set("content_markdown", "当日の写真です。\n\n:::gallery tag=\"文化祭\"\n:::\n")
	create := func(form url.Values) string {
		return editPathPattern.FindStringSubmatch(expectRedirect(t, ed.postForm("/admin/articles/new", form), "/admin/articles/"))[1]
	}
	galleryID, oldID := create(gallery), create(articleFormFor("昨年のお知らせ", "last-year", "publish"))
	oldPublished := time.Date(2025, 4, 1, 9, 30, 0, 0, time.UTC)
	if _, err := e.local.db.Exec(`UPDATE articles SET published_at = ? WHERE id = ?`, oldPublished, oldID); err != nil {
		t.Fatal(err)
	}
	writer := e.local.loggedIn(studentA)
	pdfID := writer.createArticle("研究発表の資料", "資料をご覧ください。")
	att := writer.mustAttach(pdfID, "発表資料.pdf", pdfData)
	expectStatus(t, writer.postAPI("/admin/articles/"+pdfID+"/unlock", "", nil), http.StatusNoContent)
	e.local.publish(pdfID, "slides")

	e.configure("root", auth.RoleAdmin)
	syncPC(t, e)
	expectUnsent(t, "connected", adm, 3)
	expectStatus(t, pressPushButton(t, adm), http.StatusOK)
	waitForCond(t, "the articles to be sent", func() bool { return !e.local.server.remoteSend.isRunning() })
	expectOnServer(t, e, article.StatusPublished, galleryID, oldID, pdfID)
	if a := e.remote.mustGetArticle(oldID); a.PublishedAt == nil || !a.PublishedAt.Equal(oldPublished) {
		t.Errorf("remote published_at = %v, want %v (kept from the PC)", a.PublishedAt, oldPublished)
	}
	expectSyncStatus(t, e.remote.get(AttachmentURLPrefix+att.ID+"/download"), http.StatusOK)
	if n := e.remote.countRows(`SELECT COUNT(*) FROM media WHERE id = ?`, m.ID); n != 1 {
		t.Errorf("remote gallery media rows = %d, want 1", n)
	}
	expectSyncStatus(t, e.remote.get("/articles/festival"), http.StatusOK)

	adm.useEnglish()
	page := adm.get("/admin/settings/general").Body
	if !bannerShown(page) || !strings.Contains(page, "Sent to the publish server. Posts and pages: 3") {
		t.Error("the next page does not report the result")
	}
	if bannerShown(adm.get("/admin").Body) {
		t.Error("the result is reported again on every page")
	}
}

// 送っている間は、どの画面のバナーにも進み具合が出て、もう一度押しても重ねて送らない。
func TestSendingContinuesAcrossPages(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t)
	for _, slug := range []string{"one", "two", "three", "four"} {
		publishedArticle(t, e.local, "記事 "+slug, slug)
	}
	gate := useRemoteGate(e, "root", auth.RoleAdmin)
	adm := e.local.loggedIn(admin)
	syncPC(t, e)
	sending, release := holdRequests(gate, func(_, action string) bool { return action == SyncActionPublishArticle })
	var pressed settingsPushResult
	expectStatus(t, adm.postJSON(testPushPath, url.Values{"articles": {"1"}}, &pressed), http.StatusOK)
	awaitRequests(t, sending, 1)
	if pressed.Sending == nil || !pressed.Sending.Running || !strings.Contains(pressed.Sending.Text, "0 / 4 件") {
		t.Errorf("response = %+v, want the sending to have started", pressed.Sending)
	}
	for _, path := range []string{"/admin", "/admin/settings/general", "/admin/articles?status=published"} {
		body := adm.get(path).Body
		if !bannerShown(body) || !strings.Contains(body, "公開サーバーへ送信中… 0 / 4 件") {
			t.Errorf("%s does not show the progress", path)
		}
		if button := between(t, body, `id="remote-push-settings"`, `</button>`); !strings.Contains(button, " disabled") {
			t.Errorf("%s: the button can be pressed while sending: %s", path, button)
		}
	}
	expectStatus(t, pressPushButton(t, adm), http.StatusOK)
	release()
	if st := waitSending(t, adm); st.Failed || st.Message != "記事・固定ページ 4 件を公開サーバーへ反映しました" || st.DirtyArticles.Count != 0 {
		t.Errorf("result = %+v", st)
	}
	if n := gate.callCount(SyncActionPublishArticle); n != 4 {
		t.Errorf("publish_article requests = %d, want 4", n)
	}
}

// 公開サーバーに届いた記事は、もう一度押しても送り直さない。後から直した記事だけを、そろえた版を基準に送る。
func TestPressingPushSendsOnlyChangedArticles(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t)
	first, second := publishedArticle(t, e.local, "記事1", "first"), publishedArticle(t, e.local, "記事2", "second")
	proxy := newSyncProxy(t, e.remote)
	proxy.configureVia(e, "root", auth.RoleAdmin)
	adm := e.local.loggedIn(admin)
	syncPC(t, e)
	sendUnsent(t, adm)
	if n := proxy.count(SyncActionPublishArticle, ""); n != 2 {
		t.Fatalf("publish_article requests = %d, want 2", n)
	}
	proxy.reset()
	touchArticle(t, e, second, "直した本文")
	sendUnsent(t, adm)
	if a, b := proxy.count(SyncActionPublishArticle, first), proxy.count(SyncActionPublishArticle, second); a != 0 || b != 1 {
		t.Errorf("publish_article requests = %d unchanged, %d changed, want 0 and 1", a, b)
	}
	if got := e.remote.mustGetArticle(second).ContentMarkdown; got != "直した本文" {
		t.Errorf("content on the public server = %q", got)
	}
	expectInSync(t, e, second)
}

// touchArticle は、記事 id の本文をこの PC で変える（公開サーバーへは送らない）。
func touchArticle(t *testing.T, e *remoteEnv, id, content string) {
	t.Helper()
	a := e.local.mustGetArticle(id)
	a.ContentMarkdown = content
	if err := e.local.server.articles.Save(a); err != nil {
		t.Fatal(err)
	}
}

// 子ページ・翻訳は、親ページ・原文より先に公開していても、その後に送る。
func TestSendingKeepsParentsAndOriginalsFirst(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t)
	at := func(day int) *time.Time {
		v := time.Date(2025, 1, day, 0, 0, 0, 0, time.UTC)
		return &v
	}
	seed := func(a article.Article) {
		a.Status, a.AuthorID, a.ContentMarkdown = article.StatusPublished, chief.ID, "本文"
		seedArticle(t, e.local.db, a)
	}
	seed(article.Article{ID: "parent", Title: "親", Slug: "parent", Kind: article.KindPage, PublishedAt: at(3)})
	seed(article.Article{ID: "child", Title: "子", Slug: "child", Kind: article.KindPage, ParentID: "parent", PublishedAt: at(1)})
	seed(article.Article{ID: "original", Title: "原文", Slug: "original", PublishedAt: at(4)})
	translation := article.Article{ID: "translation", Title: "Translation", Slug: "translation", Lang: "en", TranslationGroupID: "original", PublishedAt: at(2)}
	translation.SourceArticleID.String, translation.SourceArticleID.Valid = "original", true
	seed(translation)

	proxy := newSyncProxy(t, e.remote)
	proxy.configureVia(e, "root", auth.RoleAdmin)
	syncPC(t, e)
	sendUnsent(t, e.local.loggedIn(admin))
	var order []string
	for _, r := range proxy.requests {
		if r.Action == SyncActionPublishArticle {
			order = append(order, r.ArticleID)
		}
	}
	if slices.Index(order, "parent") > slices.Index(order, "child") || slices.Index(order, "original") > slices.Index(order, "translation") || len(order) != 4 {
		t.Errorf("sent in the order %v", order)
	}
	if got := e.remote.mustGetArticle("child").ParentID; got != "parent" {
		t.Errorf("parent of the child page = %q", got)
	}
}

// 送っても同じく断られる・つながらないと分かったら、残りを送らずにやめる。残りは未反映のまま、直ってからもう一度押せば届く。
func TestSendingStopsWhenTheServerRefusesEverything(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, code, reason string
		status             int
	}{
		{"different version", SyncVersionMismatchCode, "この PC と公開サーバーの SORUS の版が違います。", http.StatusPreconditionFailed},
		{"revoked invite", "", "トークンが公開サーバーで認められませんでした", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newRemoteEnv(t)
			e.configure("root", auth.RoleAdmin)
			fail, calls := remoteArticleFailureProxy(t, e, SyncActionPublishArticle, tc.status, tc.code)
			for _, slug := range []string{"one", "two", "three"} {
				publishedArticle(t, e.local, "記事 "+slug, slug)
			}
			adm := e.local.loggedIn(admin)
			syncPC(t, e)
			fail.Store(true)
			expectStatus(t, pressPushButton(t, adm), http.StatusOK)
			st := waitSending(t, adm)
			if !st.Failed || !strings.Contains(st.Message, "途中で止まりました。反映できたのは 0 / 3 件です。") || !strings.Contains(st.Message, tc.reason) {
				t.Errorf("result = %+v", st)
			}
			if n := calls.Load(); n != 1 {
				t.Errorf("publish_article requests = %d, want 1", n)
			}
			if st.DirtyArticles.Count != 3 {
				t.Errorf("unsent articles = %d, want 3", st.DirtyArticles.Count)
			}
			fail.Store(false)
			sendUnsent(t, adm)
			expectUnsent(t, "after recovering", adm, 0)
		})
	}

	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&remoteError{Status: http.StatusPreconditionFailed, Code: SyncVersionMismatchCode}, true},
		{&remoteError{Status: http.StatusUnauthorized, Code: remoteCodeUnauthorized}, true},
		{&remoteError{Status: http.StatusForbidden, Code: remoteCodeForbidden}, true},
		{&remoteError{Code: remoteCodeUnreachable}, true},
		{&remoteError{Status: http.StatusBadRequest, Code: remoteCodeInvalidRequest}, false},
		{&remoteError{Status: http.StatusConflict, Code: SyncConflictCode}, false},
		{nil, false},
	} {
		if got := remoteRefusesAll(tc.err); got != tc.want {
			t.Errorf("remoteRefusesAll(%+v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// 送っている途中で公開のしかたを「ファイルを送って公開」に替えたら、残りの記事を公開サーバーへ送らない。替えている間は、送信の進み具合も
// 結果も画面に出さない。戻したら、残りを数えて続きから送れる。
func TestSwitchingToStaticSiteStopsSending(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t)
	for _, slug := range []string{"one", "two", "three"} {
		publishedArticle(t, e.local, "記事 "+slug, slug)
	}
	adm := e.local.loggedIn(admin)
	saveFolderDestination(t, adm, t.TempDir()) // 公開サーバーにつなぐ前に保存する。
	gate := useRemoteGate(e, "root", auth.RoleAdmin)
	syncPC(t, e)
	expectUnsent(t, "connected", adm, 3)
	sending, release := holdRequests(gate, func(_, action string) bool { return action == SyncActionPublishArticle })
	expectStatus(t, pressPushButton(t, adm), http.StatusOK)
	awaitRequests(t, sending, 1)

	expectRedirect(t, adm.postForm("/admin/publish/method", url.Values{"method": {"static"}}), "/admin/publish")
	quiet := func(step string) {
		t.Helper()
		if bannerShown(adm.get("/admin").Body) {
			t.Errorf("%s: the banner reports the public server that is not in use", step)
		}
		var st sendingState
		if adm.getJSON(testPushPath, &st); st.Running || st.Text != "" || st.Message != "" || st.DirtyArticles.Count != 0 {
			t.Errorf("%s: state = %+v, want nothing about the public server that is not in use", step, st)
		}
	}
	quiet("sending")
	release()
	waitForCond(t, "the sending to stop", func() bool { return !e.local.server.remoteSend.isRunning() })
	if n := gate.callCount(SyncActionPublishArticle); n != 1 {
		t.Errorf("publish_article requests = %d, want 1 (only the article that was already being sent)", n)
	}
	quiet("stopped")

	expectRedirect(t, adm.postForm("/admin/publish/method", url.Values{"method": {"remote"}}), "/admin/")
	expectUnsent(t, "switched back", adm, 2)
	sendUnsent(t, adm)
	expectUnsent(t, "sent the rest", adm, 0)
}

// 進み具合と件数は、ボタンを押せる人にだけ返す。
func TestSendingStatusIsRefusedLikeTheButton(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t)
	e.configure("root", auth.RoleAdmin)
	syncPC(t, e)
	publishedArticle(t, e.local, "書き手に見せない記事", "hidden")
	adm := e.local.loggedIn(admin)
	expectStatus(t, adm.getJSON(testPushPath, nil), http.StatusOK)
	expectStatus(t, e.local.loggedIn(studentA).getJSON(testPushPath, nil), http.StatusForbidden)

	e.configure("writer", auth.RoleWriter)
	expectStatus(t, pressPushButton(t, adm), http.StatusForbidden)
	expectStatus(t, adm.getJSON(testPushPath, nil), http.StatusForbidden)
	if err := e.local.server.saveRemoteConfig(remoteConfig{}); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, pressPushButton(t, adm), http.StatusConflict)
	expectStatus(t, adm.getJSON(testPushPath, nil), http.StatusConflict)
}

// 開いた画面のバナーと、ボタンを押した後・送り終えた後の JSON は、同じ記事を同じように数える（自動で送り直す下書きは数えない）。
func TestBannerAndResponsesCountTheSameArticles(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	fail, _ := remoteArticleFailureProxy(t, e, SyncActionSaveDraft, http.StatusServiceUnavailable, "")
	syncPC(t, e)
	fail.Store(true)
	draft := e.local.loggedIn(admin).createArticle("送れなかった下書き", "途中")
	a := e.local.mustGetArticle(draft)
	a.ContentMarkdown = "続き"
	if err := e.local.server.articles.Save(a); err != nil {
		t.Fatal(err)
	}
	e.local.server.recordRemoteArticleResult(e.local.server.remoteDestinationRev, remoteDirtyArticle{ID: draft, Title: a.Title, Op: remoteArticleSaveDraft},
		&remoteError{Status: http.StatusServiceUnavailable})
	expectUnsent(t, "only a draft", adm, 0)
	var st sendingState
	expectStatus(t, adm.getJSON(testPushPath, &st), http.StatusOK)
	if st.DirtyArticles.Count != 0 || st.DirtyArticles.Failed != 0 || st.DirtyArticles.Text != "" {
		t.Errorf("status = %+v, want no articles as in the banner", st.DirtyArticles)
	}
	if _, listed := st.DirtyArticles.Articles[draft]; !listed {
		t.Error("the draft that was not sent lost its mark in the article list")
	}

	publishedArticle(t, e.local, "まだ送っていない記事", "waiting")
	expectUnsent(t, "a draft and an article", adm, 1)
	expectStatus(t, adm.getJSON(testPushPath, &st), http.StatusOK)
	if st.DirtyArticles.Count != 1 || !strings.Contains(st.DirtyArticles.Text, "まだ送っていない記事") {
		t.Errorf("status = %+v, want the article in the banner", st.DirtyArticles)
	}
	var out settingsPushResult
	expectStatus(t, adm.postJSON(testPushPath, url.Values{"articles": {"1"}}, &out), http.StatusOK)
	st = waitSending(t, adm)
	if st.Failed || st.DirtyArticles.Count != 0 || out.DirtyArticles.Failed != 0 {
		t.Errorf("after sending: response %+v, status %+v", out.DirtyArticles, st)
	}
	expectUnsent(t, "sent", adm, 0)
}

// isRunning は、記事を裏で送っている最中か。
func (st *remoteSendState) isRunning() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.running
}
