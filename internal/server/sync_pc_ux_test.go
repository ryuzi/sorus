package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
)

func TestSyncPCUXWriterOpensMCPDraftAndSubmits(t *testing.T) {
	t.Parallel()
	e := &remoteEnv{local: newTestEnv(t), remote: newPublicMCPEnv(t)}
	token := e.configure("山田", auth.RoleWriter)
	writer := e.local.loggedIn(studentA)
	public := e.remote.newClient()

	issued := public.syncHTTP("Bearer "+token, SyncRequest{Action: SyncActionMCPIssueToken,
		MCP: &SyncMCPRequest{Name: "スマホのAIアプリ", ExpiresDays: 30}})
	expectStatus(t, issued, http.StatusOK)
	mcpToken := decodeResponse[SyncMCPIssueTokenResponse](t, issued).Token
	const title, body = "AI と作った取材メモ", "公開サーバーの MCP で書いた初稿"
	status, isErr, raw := e.remote.mcpToolAt(e.remote.server.cfg.MCPAPIPath, mcpToken, "cms_save_draft", map[string]any{
		"title": title, "content_markdown": body, "slug": "mcp-interview",
	})
	if status != http.StatusOK || isErr {
		t.Fatalf("cms_save_draft: HTTP %d, %s", status, raw)
	}
	var draft struct {
		Created bool `json:"created"`
		Article struct {
			ID string `json:"id"`
		} `json:"article"`
	}
	if err := json.Unmarshal([]byte(raw), &draft); err != nil || !draft.Created || draft.Article.ID == "" {
		t.Fatalf("cms_save_draft response: %s (%v)", raw, err)
	}
	id := draft.Article.ID
	if a := e.remote.getArticle(id); a.AuthorID != remoteAuthor(t, e) || a.Status != article.StatusDraft {
		t.Fatalf("MCP draft author/status = %q/%s", a.AuthorID, a.Status)
	}

	list := writer.get("/admin/articles")
	expectStatus(t, list, http.StatusOK)
	expectContains(t, list.Body, "自分の記事", "公開済みの全記事", `data-article-sync="article_sync_on_server"`)
	path := "/admin/articles/" + id
	editPath := path + "/edit"
	expectContains(t, list.Body, `href="`+editPath+`"`, ">"+title+"</a>")
	if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, id); n != 0 {
		t.Fatal("listing imported the draft before the writer opened it")
	}
	edit := writer.get(editPath)
	expectStatus(t, edit, http.StatusOK)
	expectContains(t, edit.Body, `id="article-form"`, `data-read-only="false"`, body, `data-remote-submit="`+id+`"`)
	expectNotContains(t, edit.Body, `id="remote-open-conflict"`, `id="checkout-banner"`)
	if a := e.local.mustGetArticle(id); a.AuthorID != studentA.ID || a.ContentMarkdown != body || a.Status != article.StatusDraft {
		t.Fatalf("draft received by the PC = %+v", a)
	}

	form := articleFormFor("取材メモの完成稿", "mcp-interview", actionSave)
	const savedBody = "PC で取材結果を書き足した本文"
	form.Set("content_markdown", savedBody)
	expectFlash(t, expectRedirect(t, writer.postForm(path, form), editPath), "article_sync_draft_sent")
	if a := e.remote.getArticle(id); a.Status != article.StatusDraft || a.ContentMarkdown != savedBody {
		t.Fatalf("remote draft after PC save = %+v", a)
	}
	expectStatus(t, writer.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil), http.StatusOK)
	if a := e.remote.getArticle(id); a.Status != article.StatusReview || a.ContentMarkdown != savedBody || a.CheckedOutClient != "" {
		t.Fatalf("remote article after submit = %+v", a)
	}
	expectStatus(t, public.get("/articles/mcp-interview"), http.StatusNotFound)
}

func TestSyncPCUXDraftMovesBetweenPCsAndRespectsCheckout(t *testing.T) {
	t.Parallel()
	e := &remoteEnv{local: newTestEnv(t), remote: newPublicOnlyEnv(t, nil)}
	token := e.configure("山田", auth.RoleWriter)
	pcB := newTestEnv(t)
	if err := pcB.server.saveRemoteConfig(e.local.server.loadRemoteConfig()); err != nil {
		t.Fatal(err)
	}
	a, b := e.local.loggedIn(studentA), pcB.loggedIn(studentA)
	public := e.remote.newClient()
	const title, slug = "二台で続ける取材メモ", "two-pc-interview"
	id := a.createArticle(title, "書き始めの本文")
	path := "/admin/articles/" + id
	editPath := path + "/edit"

	const firstBody = "PC-A で保存した取材結果"
	form := articleFormFor(title, slug, actionSave)
	form.Set("content_markdown", firstBody)
	expectFlash(t, expectRedirect(t, a.postForm(path, form), editPath), "article_sync_draft_sent")
	if got := e.remote.getArticle(id); got.Status != article.StatusDraft || got.ContentMarkdown != firstBody {
		t.Fatalf("PC-A save did not sync as a draft: %+v", got)
	}
	list := b.get("/admin/articles")
	expectStatus(t, list, http.StatusOK)
	expectContains(t, list.Body, "自分の記事", `href="`+editPath+`"`, ">"+title+"</a>")
	if n := pcB.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, id); n != 0 {
		t.Fatal("PC-B already had a copy before opening the draft")
	}
	edit := b.get(editPath)
	expectStatus(t, edit, http.StatusOK)
	expectContains(t, edit.Body, `id="article-form"`, `data-read-only="false"`, firstBody)
	expectNotContains(t, edit.Body, `id="checkout-banner"`, `id="remote-open-conflict"`)
	if got := pcB.mustGetArticle(id); got.Status != article.StatusDraft || got.ContentMarkdown != firstBody {
		t.Fatalf("PC-B received draft = %+v", got)
	}
	clientB := pcB.server.remoteClientID(t.Context())
	if got := e.remote.getArticle(id); got.CheckedOutClient != clientB || !got.IsCheckedOut(e.remote.server.now()) {
		t.Fatalf("PC-B did not check out the draft: %+v", got)
	}

	const secondBody = "PC-B から書き足した取材結果"
	form.Set("content_markdown", secondBody)
	expectFlash(t, expectRedirect(t, b.postForm(path, form), editPath), "article_sync_draft_sent")
	// PC-B が編集を返してから PC-A が開く。PC-A には PC-B の保存がそのまま届く。
	expectStatus(t, b.postAPI(path+"/unlock", "", nil), http.StatusNoContent)
	expectStatus(t, public.syncHTTP("Bearer "+token, SyncRequest{Action: SyncActionReleaseCheckout, ArticleID: id, ClientID: clientB}), http.StatusOK)
	edit = a.get(editPath)
	expectStatus(t, edit, http.StatusOK)
	expectContains(t, edit.Body, `data-read-only="false"`, secondBody)
	clientA := e.local.server.remoteClientID(t.Context())
	if got := e.remote.getArticle(id); clientA == clientB || got.CheckedOutClient != clientA || !got.IsCheckedOut(e.remote.server.now()) {
		t.Fatalf("expected an active checkout on PC-A (%q) distinct from PC-B (%q): %+v", clientA, clientB, got)
	}

	list = b.get("/admin/articles")
	expectStatus(t, list, http.StatusOK)
	expectContains(t, list.Body, `href="`+editPath+`"`, "別PCで編集中")
	edit = b.get(editPath)
	expectStatus(t, edit, http.StatusOK)
	expectContains(t, edit.Body, `id="checkout-banner"`, "別PCで編集中です", `data-read-only="true"`,
		`id="save-button" name="action" value="draft" disabled`, secondBody)
	expectNotContains(t, edit.Body, `data-remote-submit="`+id+`"`)
	blocked := b.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil)
	expectStatus(t, blocked, http.StatusConflict)
	expectContains(t, blocked.Body, SyncCheckedOutCode)
	if got := e.remote.getArticle(id); got.CheckedOutClient != clientA || got.Status != article.StatusDraft || got.ContentMarkdown != secondBody {
		t.Fatalf("PC-B changed a draft checked out by PC-A: %+v", got)
	}
}

func TestSyncPCUXPublishedCatalogDownloadsImagesAndCleansUpWithdrawals(t *testing.T) {
	t.Parallel()
	e := &remoteEnv{local: newTestEnv(t), remote: newPublicOnlyEnv(t, nil)}
	e.configure("山田", auth.RoleWriter)
	writer := e.local.loggedIn(studentA)
	localEditor := e.local.loggedIn(chief)
	public := e.remote.newClient()
	publisher := "Bearer " + e.remote.token("佐藤", auth.RoleEditor)

	images := localImages(t, 32, 24)
	featured := localImages(t, 28, 20)
	allImages := append(images, featured...)
	photoBody := "本文の写真 ![写真](" + UploadURLPrefix + images[1].Name + ")"
	publish := func(a SyncArticle, uploads []SyncImage) string {
		t.Helper()
		res := public.syncHTTP(publisher, SyncRequest{Action: SyncActionPublishArticle, Article: &a, Images: uploads})
		expectStatus(t, res, http.StatusOK)
		ref := decodeResponse[SyncPublishResponse](t, res).Article
		if ref.ID == "" || ref.Status != article.StatusPublished {
			t.Fatalf("publish %q: %+v", a.Title, ref)
		}
		expectStatus(t, public.get("/articles/"+a.Slug), http.StatusOK)
		return ref.ID
	}
	const cleanTitle, editedTitle = "会場の写真案内", "手元で追記する公開記事"
	clean := publish(SyncArticle{Title: cleanTitle, Slug: "venue-photos", ContentMarkdown: photoBody,
		FeaturedImageURL: strPtr(UploadURLPrefix + featured[0].Name)}, allImages)
	edited := publish(SyncArticle{Title: editedTitle, Slug: "venue-notes", ContentMarkdown: "公開時の本文"}, nil)

	const catalog = "/admin/articles?scope=published"
	list := writer.get(catalog)
	expectStatus(t, list, http.StatusOK)
	expectContains(t, list.Body, "公開済みの全記事", `data-article-id="`+clean+`"`, cleanTitle, `data-article-id="`+edited+`"`, editedTitle)
	if got := e.local.mustGetArticle(clean); got.Status != article.StatusPublished || got.ContentMarkdown != photoBody || got.FeaturedImage != UploadURLPrefix+featured[0].Name {
		t.Fatalf("PC mirror = %+v", got)
	}
	waitMedia(t, e)
	for _, img := range allImages {
		got, err := os.ReadFile(filepath.Join(e.local.server.cfg.UploadDir, img.Name))
		if err != nil || !bytes.Equal(got, img.Data) {
			t.Errorf("image %s in UploadDir: read %d bytes, want %d (%v)", img.Name, len(got), len(img.Data), err)
		}
	}
	mine := writer.get("/admin/articles")
	expectStatus(t, mine, http.StatusOK)
	expectContains(t, mine.Body, "自分の記事")
	expectNotContains(t, mine.Body, clean, edited)

	// PC の編集者が保存して閉じる。公開サーバーではライターの招待なので、この変更はこの PC にだけ残る。
	path := "/admin/articles/" + edited
	edit := localEditor.get(path + "/edit")
	expectStatus(t, edit, http.StatusOK)
	expectContains(t, edit.Body, `data-read-only="false"`, "公開時の本文")
	const unsentBody = "この PC にだけ残した追記"
	form := articleFormFor(editedTitle, "venue-notes", actionSave)
	form.Set("content_markdown", unsentBody)
	expectRedirect(t, localEditor.postForm(path, form), path+"/edit")
	expectStatus(t, localEditor.postAPI(path+"/unlock", "", nil), http.StatusNoContent)
	if a := e.remote.getArticle(edited); a.ContentMarkdown != "公開時の本文" {
		t.Fatalf("the local edit unexpectedly reached the remote: %q", a.ContentMarkdown)
	}
	for _, id := range []string{clean, edited} {
		res := public.syncHTTP(publisher, e.remote.latest(SyncRequest{Action: SyncActionUnpublishArticle, ArticleID: id}))
		expectStatus(t, res, http.StatusOK)
		if got := decodeResponse[SyncPublishResponse](t, res).Article.Status; got != article.StatusDraft {
			t.Fatalf("withdraw %s: status %s, want draft", id, got)
		}
	}
	expectStatus(t, public.get("/articles/venue-photos"), http.StatusNotFound)
	expectStatus(t, public.get("/articles/venue-notes"), http.StatusNotFound)
	list = writer.get(catalog)
	expectStatus(t, list, http.StatusOK)
	expectNotContains(t, list.Body, clean, editedTitle)
	if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, clean); n != 0 {
		t.Fatal("the next list load left a clean withdrawn mirror on the PC")
	}
	if got := e.local.mustGetArticle(edited); got.ContentMarkdown != unsentBody || got.Status != article.StatusPublished || got.LockedBy != nil {
		t.Fatalf("withdrawal did not preserve the unlocked PC copy with unsent edits: %+v", got)
	}
}

func TestSyncPCUXWriterCannotListOrOpenOthersUnpublished(t *testing.T) {
	t.Parallel()
	e := &remoteEnv{local: newTestEnv(t), remote: newPublicOnlyEnv(t, nil)}
	writerToken := "Bearer " + e.configure("山田", auth.RoleWriter)
	otherToken, otherID := e.remote.syncMember("鈴木", auth.RoleWriter)
	writer := e.local.loggedIn(studentA)
	public := e.remote.newClient()
	unpublished := []article.Article{
		{Title: "別の人の非公開下書き", Slug: "private-draft", ContentMarkdown: "下書き固有の秘密の本文", Status: article.StatusDraft},
		{Title: "別の人の校閲待ち原稿", Slug: "private-review", ContentMarkdown: "校閲待ち固有の秘密の本文", Status: article.StatusReview},
		{Title: "別の人の予約原稿", Slug: "private-scheduled", ContentMarkdown: "予約原稿固有の秘密の本文", Status: article.StatusPublished, PublishedAt: ago(-time.Hour)},
	}
	for i := range unpublished {
		unpublished[i].AuthorID = otherID
		unpublished[i].ID = seedArticle(t, e.remote.db, unpublished[i])
	}
	mine := public.syncHTTP(writerToken, SyncRequest{Action: SyncActionSaveDraft, Article: &SyncArticle{Title: "山田自身の下書き"}})
	expectStatus(t, mine, http.StatusOK)
	myID := decodeResponse[SyncSubmitResponse](t, mine).Article.ID
	myArticles := writer.get("/admin/articles")
	expectStatus(t, myArticles, http.StatusOK)
	expectContains(t, myArticles.Body, `href="/admin/articles/`+myID+`/edit"`, "山田自身の下書き")
	allPublished := writer.get("/admin/articles?scope=published")
	expectStatus(t, allPublished, http.StatusOK)
	list := public.syncHTTP(writerToken, SyncRequest{Action: SyncActionFetchPending})
	expectStatus(t, list, http.StatusOK)
	expectContains(t, list.Body, myID)
	otherList := public.syncHTTP("Bearer "+otherToken, SyncRequest{Action: SyncActionFetchPending})
	expectStatus(t, otherList, http.StatusOK)

	for _, a := range unpublished {
		t.Run(a.Slug, func(t *testing.T) {
			expectContains(t, otherList.Body, a.ID, a.ContentMarkdown)
			for _, body := range []string{myArticles.Body, allPublished.Body, list.Body} {
				expectNotContains(t, body, a.ID, a.Title, a.ContentMarkdown)
			}
			edit := writer.get("/admin/articles/" + a.ID + "/edit")
			expectStatus(t, edit, http.StatusNotFound)
			expectNotContains(t, edit.Body, a.Title, a.ContentMarkdown)
			pull := writer.postJSON("/admin/remote/pending/"+a.ID+"/pull-latest", nil, nil)
			expectStatus(t, pull, http.StatusBadGateway)
			denied := decodeResponse[struct {
				Code         string `json:"code"`
				RemoteStatus int    `json:"remote_status"`
			}](t, pull)
			if denied.Code != "forbidden" || denied.RemoteStatus != http.StatusForbidden {
				t.Fatalf("PC did not report the public server's permission denial: %s", pull.Body)
			}
			expectNotContains(t, pull.Body, a.ID, a.Title, a.ContentMarkdown)
			for _, action := range []string{SyncActionPullArticle, SyncActionCheckout} {
				res := public.syncHTTP(writerToken, SyncRequest{Action: action, ArticleID: a.ID, ClientID: "writer-pc"})
				expectStatus(t, res, http.StatusForbidden)
				expectNotContains(t, res.Body, a.ID, a.Title, a.ContentMarkdown)
			}
			if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, a.ID); n != 0 {
				t.Fatal("the other writer's unpublished article was imported")
			}
		})
	}
}

// newPCUXEnv は「届いた原稿」の画面も描けるローカル CMS と、公開サーバーの組を起動し、sub のトークンで接続する。
func newPCUXEnv(t *testing.T, sub string, role auth.Role) *remoteEnv {
	t.Helper()
	e := &remoteEnv{local: newTestEnvWith(t, Config{ThemesDir: t.TempDir()}, nil),
		remote: newSyncEnvWith(t, Config{ThemesDir: t.TempDir()}, nil)}
	e.configure(sub, role)
	return e
}

// bumpRemote は公開サーバーの記事 id を、ほかの人が公開サーバーで書き換えたことにする（更新日時を1時間進める）。
func bumpRemote(t *testing.T, e *remoteEnv, id, title, content string) time.Time {
	t.Helper()
	at := e.remote.getArticle(id).UpdatedAt.Add(time.Hour).UTC()
	if _, err := e.remote.db.Exec(`UPDATE articles SET title = ?, content_markdown = ?, updated_at = ? WHERE id = ?`,
		title, content, at, id); err != nil {
		t.Fatal(err)
	}
	return e.remote.getArticle(id).UpdatedAt
}

func sameInstant(a *time.Time, b time.Time) bool {
	return a != nil && a.Equal(b)
}

// 公開サーバーの作成中の下書きは、この PC に下書きのまま取り込み、公開サーバーに「編集中」の印を付け、
// 取り込んだ版の更新日時を残す。ほかの人が編集中なら 409（引き継ぐ案内）で、force=1 なら引き継ぐ。
func TestRemoteImportDraftChecksOut(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	id := seedArticle(t, e.remote.db, article.Article{Title: "書きかけ", Slug: "wip", ContentMarkdown: "途中まで",
		Status: article.StatusDraft, AuthorID: studentA.ID})
	remoteUpdated := e.remote.getArticle(id).UpdatedAt

	// ほかの人が PC で編集中なら、何も取り込まずに 409 で引き継ぐかを尋ねる。
	if err := e.remote.server.articles.SetCheckout(t.Context(), id, "鈴木", "pc-other", time.Now()); err != nil {
		t.Fatal(err)
	}
	res := ed.postJSON("/admin/remote/pending/"+id+"/import", nil, nil)
	expectStatus(t, res, http.StatusConflict)
	var co struct {
		Code         string `json:"code"`
		Message      string `json:"message"`
		CheckedOutBy string `json:"checked_out_by"`
		NeedForce    bool   `json:"need_force"`
	}
	if err := json.Unmarshal([]byte(res.Body), &co); err != nil {
		t.Fatal(err)
	}
	if co.Code != SyncCheckedOutCode || co.CheckedOutBy != "鈴木" || !co.NeedForce || !strings.Contains(co.Message, "鈴木さん") {
		t.Errorf("checked out response = %+v", co)
	}
	if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, id); n != 0 {
		t.Fatal("import created a local article despite another user's checkout")
	}

	// 引き継ぐ（force=1）: 下書きのまま取り込み、印は自分のものになる。
	var imported struct {
		Status  article.Status `json:"status"`
		EditURL string         `json:"edit_url"`
	}
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/import", url.Values{"force": {"1"}}, &imported), http.StatusOK)
	if imported.Status != article.StatusDraft || imported.EditURL != "/admin/articles/"+id+"/edit" {
		t.Errorf("import = %+v", imported)
	}
	la := e.local.mustGetArticle(id)
	if la.Status != article.StatusDraft || la.Title != "書きかけ" || !sameInstant(la.RemoteUpdatedAt, remoteUpdated) || e.local.server.checkSynced(t.Context(), la) != nil {
		t.Errorf("local draft = status %s title %q remote_updated_at %v (want %v)", la.Status, la.Title, la.RemoteUpdatedAt, remoteUpdated)
	}
	if ra := e.remote.getArticle(id); ra.CheckedOutBy != "佐藤" || !ra.IsCheckedOut(time.Now()) || ra.Status != article.StatusDraft {
		t.Errorf("remote after import: checked_out_by %q status %s", ra.CheckedOutBy, ra.Status)
	}
}

// 提出は成功すると PC に基準を作る。公開サーバーがスラッグを付け直したらこの PC も合わせ、
// その後に公開サーバーで変わっていれば差分付きの 409 を返す。差分を見て上書きを選ぶ（base_updated_at に公開サーバーの
// 今の更新日時を付ける）と提出できる。続けて提出しても食い違いにならない。
func TestRemoteSubmitSlugAdoptionAndConflict(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	seedArticle(t, e.remote.db, article.Article{Title: "先にある記事", Slug: "exhibit", ContentMarkdown: "x", Status: article.StatusPublished})
	c := e.local.loggedIn(studentA)
	id := c.createArticle("展示会", "")
	la := e.local.mustGetArticle(id)
	la.Slug, la.ContentMarkdown = "exhibit", "一行目\n二行目\n三行目"
	if err := e.local.server.articles.Save(la); err != nil {
		t.Fatal(err)
	}

	var out struct {
		Message     string         `json:"message"`
		Article     SyncArticleRef `json:"article"`
		SlugAdopted bool           `json:"slug_adopted"`
	}
	res := c.postJSON("/admin/remote/articles/"+id+"/submit", nil, &out)
	expectStatus(t, res, http.StatusOK)
	if out.Article.Slug == "exhibit" || !out.SlugAdopted {
		t.Fatalf("submit did not adopt the assigned slug: %+v", out)
	}
	if strings.Contains(out.Message, "両方") {
		t.Fatalf("submit message mentions both contents despite nothing differing: %q", out.Message)
	}
	la = e.local.mustGetArticle(id)
	if la.Slug != out.Article.Slug || !sameInstant(la.RemoteUpdatedAt, out.Article.UpdatedAt) || e.local.server.checkSynced(t.Context(), la) != nil {
		t.Fatalf("submit did not leave a baseline: %+v", la)
	}
	// 続けて提出しても食い違いにならない（画面と同じ手順で編集して再提出する）。
	expectStatus(t, c.postJSON("/admin/remote/articles/"+id+"/submit", nil, &out), http.StatusOK)
	if !sameInstant(e.local.mustGetArticle(id).RemoteUpdatedAt, out.Article.UpdatedAt) || e.local.server.checkSynced(t.Context(), e.local.mustGetArticle(id)) != nil {
		t.Fatalf("consecutive submit did not keep a baseline: %+v", out)
	}
	if strings.Contains(out.Message, "両方") {
		t.Fatalf("consecutive submit message mentions both contents: %q", out.Message)
	}
	la = e.local.mustGetArticle(id)
	la.ContentMarkdown = "一行目\n二行目\n三行目\n追記"
	if err := e.local.server.articles.Save(la); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, c.postJSON("/admin/remote/articles/"+id+"/submit", nil, &out), http.StatusOK)
	if strings.Contains(out.Message, "両方") {
		t.Fatalf("re-submit message mentions both contents: %q", out.Message)
	}
	la = e.local.mustGetArticle(id)
	if !sameInstant(la.RemoteUpdatedAt, out.Article.UpdatedAt) || e.local.server.checkSynced(t.Context(), la) != nil {
		t.Fatalf("re-submit did not advance the baseline: %+v", la)
	}
	// ほかの人が公開サーバーで書き換えた後の提出は、保存せずに差分付きの 409 を返す。
	serverAt := bumpRemote(t, e, id, "サーバーで直した題", "一行目\nサーバーで直した二行目\n三行目")
	la = e.local.mustGetArticle(id)
	la.ContentMarkdown = "一行目\nPC で直した二行目\n三行目"
	if err := e.local.server.articles.Save(la); err != nil {
		t.Fatal(err)
	}
	res = c.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil)
	expectStatus(t, res, http.StatusConflict)
	var cv remoteConflictView
	if err := json.Unmarshal([]byte(res.Body), &cv); err != nil {
		t.Fatal(err)
	}
	if cv.Code != SyncConflictCode || cv.ServerTitle != "サーバーで直した題" || !strings.Contains(cv.ServerContentMarkdown, "サーバーで直した二行目") ||
		!cv.ServerUpdatedAt.Equal(serverAt) || cv.ServerAuthorName == "" || !cv.Changed ||
		cv.TitleRow != (diffRow{Op: "change", Left: "展示会", Right: "サーバーで直した題"}) {
		t.Errorf("conflict = %+v", cv)
	}
	wantRow := diffRow{Op: "change", Left: "PC で直した二行目", Right: "サーバーで直した二行目"}
	if len(cv.Rows) != 3 || cv.Rows[1] != wantRow {
		t.Errorf("conflict rows = %+v", cv.Rows)
	}
	if got := e.remote.getArticle(id).ContentMarkdown; !strings.Contains(got, "サーバーで直した二行目") {
		t.Fatalf("stale submit overwrote the server: %q", got)
	}

	// 形式の正しくない base_updated_at は 400。
	expectStatus(t, c.postJSON("/admin/remote/articles/"+id+"/submit", url.Values{"base_updated_at": {"yesterday"}}, nil), http.StatusBadRequest)

	// 「この PC の内容で上書き提出」: 公開サーバーの今の更新日時を base_updated_at に付けて送り直す。
	base := cv.ServerUpdatedAt.Format(time.RFC3339Nano)
	expectStatus(t, c.postJSON("/admin/remote/articles/"+id+"/submit", url.Values{"base_updated_at": {base}}, &out), http.StatusOK)
	if got := e.remote.getArticle(id).ContentMarkdown; !strings.Contains(got, "PC で直した二行目") {
		t.Errorf("overwrite submit did not save: %q", got)
	}
	if la := e.local.mustGetArticle(id); !sameInstant(la.RemoteUpdatedAt, out.Article.UpdatedAt) {
		t.Errorf("remote_updated_at after overwrite = %v, want %v", la.RemoteUpdatedAt, out.Article.UpdatedAt)
	}
}

// 承認（公開）も、取り込んだ後に公開サーバーで変わっていれば差分付きの 409 を返す。「サーバー版を取り込む」
// （pull-latest）で公開サーバーの今の内容をこの PC に取り込むと、そのまま承認できる。
func TestRemotePublishConflictAndPullLatest(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	id := e.remote.seedReview("届いた記事", "arrived")
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/import", nil, nil), http.StatusOK)

	serverAt := bumpRemote(t, e, id, "書き手が直した題", "書き手が直した本文")
	res := ed.postJSON("/admin/remote/pending/"+id+"/publish", nil, nil)
	expectStatus(t, res, http.StatusConflict)
	var cv remoteConflictView
	if err := json.Unmarshal([]byte(res.Body), &cv); err != nil {
		t.Fatal(err)
	}
	if cv.Code != SyncConflictCode || cv.LocalTitle != "届いた記事" || cv.ServerTitle != "書き手が直した題" ||
		len(cv.Rows) != 1 || cv.Rows[0].Op != "change" {
		t.Errorf("publish conflict = %+v", cv)
	}
	if e.remote.getArticle(id).Status != article.StatusReview {
		t.Fatal("stale approval published the article")
	}

	// サーバー版を取り込む: 確認なしで上書きし、取り込んだ版の更新日時を残す。
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/pull-latest", url.Values{
		"base_updated_at":  {e.remote.getArticle(id).UpdatedAt.Format(time.RFC3339Nano)},
		"base_fingerprint": {cv.ServerFingerprint}}, nil), http.StatusOK)
	la := e.local.mustGetArticle(id)
	if la.Title != "書き手が直した題" || la.ContentMarkdown != "書き手が直した本文" || !sameInstant(la.RemoteUpdatedAt, serverAt) {
		t.Errorf("after pull-latest: %q %q %v", la.Title, la.ContentMarkdown, la.RemoteUpdatedAt)
	}
	var pub struct {
		Article SyncArticleRef `json:"article"`
	}
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/publish", nil, &pub), http.StatusOK)
	if pub.Article.Status != article.StatusPublished {
		t.Errorf("publish = %+v", pub)
	}
	if la := e.local.mustGetArticle(id); !sameInstant(la.RemoteUpdatedAt, pub.Article.UpdatedAt) {
		t.Errorf("remote_updated_at after publish = %v, want %v", la.RemoteUpdatedAt, pub.Article.UpdatedAt)
	}
}

// 予約も同じく、取り込んだ後に公開サーバーで変わっていれば 409 にし、上書きを選べば予約できる。
func TestRemoteScheduleConflict(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	id := e.remote.seedReview("予約する記事", "to-schedule")
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/import", nil, nil), http.StatusOK)
	serverAt := bumpRemote(t, e, id, "直した題", "直した本文")

	at := time.Now().In(jst).Add(48 * time.Hour).Format("2006-01-02T15:04")
	res := ed.postJSON("/admin/remote/pending/"+id+"/schedule", url.Values{"publish_at": {at}}, nil)
	expectStatus(t, res, http.StatusConflict)
	if !strings.Contains(res.Body, `"code":"conflict"`) || !strings.Contains(res.Body, "直した本文") {
		t.Errorf("schedule conflict = %s", res.Body)
	}
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/schedule",
		url.Values{"publish_at": {at}, "base_updated_at": {serverAt.Format(time.RFC3339Nano)}}, nil), http.StatusOK)
	if ra := e.remote.getArticle(id); ra.Status != article.StatusPublished || ra.PublishedAt == nil {
		t.Errorf("remote after schedule: %s %v", ra.Status, ra.PublishedAt)
	}
}

// 校閲待ちの記事への変更案も、「届いた原稿」の差分の画面で反映・破棄する。破棄すると記事を変えずに案だけを消し、確かめた案が
// 新しい案に置き換わっていれば今の案の差分の画面へ戻す。反映すると公開サーバーとこの PC の記事の両方に写し、この PC には
// 反映した後の版を残す（その後の提出は食い違いにならない）。
func TestRemoteResolveProposal(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	id := seedArticle(t, e.remote.db, article.Article{Title: "元の題", Slug: "orig", ContentMarkdown: "一\n二\n三",
		Status: article.StatusReview, AuthorID: studentA.ID})
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/import", nil, nil), http.StatusOK)
	expectStatus(t, ed.postForm("/admin/remote/pending/"+id+"/proposal", url.Values{"proposal_action": {"merge"}}), http.StatusBadRequest)

	// 破棄: 記事は変わらず、案だけが消える。
	e.remote.seedProposal(id, "p1", mcp.ProposalChanges{Title: strPtr("AI の題")})
	_, action, form := openRemoteProposal(t, ed, id)
	expectRedirect(t, submitProposal(ed, action, form, SyncProposalDiscard), "/admin/manuscripts?flash=remote_proposal_discarded")
	if e.remote.hasProposal(id) || e.remote.getArticle(id).Title != "元の題" || e.local.mustGetArticle(id).Title != "元の題" {
		t.Errorf("discard changed an article or left the proposal (%v)", e.remote.hasProposal(id))
	}

	// 新しい案に置き換わっていれば、確かめた案の ID では反映せず、今の案の差分の画面へ案内する。
	e.remote.seedProposal(id, "p2", mcp.ProposalChanges{Title: strPtr("AI の題"), ContentMarkdown: strPtr("一\nAI の二\n三")})
	body, action, form := openRemoteProposal(t, ed, id)
	stale := cloneValues(form)
	stale.Set("proposal_id", "p1")
	expectRedirect(t, submitProposal(ed, action, stale, SyncProposalAccept), manuscriptProposalURL(id)+"?flash=remote_proposal_stale")
	if !e.remote.hasProposal(id) || e.remote.getArticle(id).Title != "元の題" {
		t.Error("stale proposal id changed the publish server")
	}

	// 「届いた原稿」は変更案ありのピルと「差分を見て反映」を出し、差分は差分の画面だけに出す。
	page := ed.get("/admin/manuscripts")
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page.Body, `data-pill="proposal"`, "変更案あり", `data-proposal-open="`+id+`"`, "差分を見て反映",
		`href="/admin/manuscripts/proposals/`+id+`"`)
	expectNotContains(t, page.Body, "AI の二")
	expectContains(t, body, `data-diff-field="title"`, "AI の二", `data-proposal-resolve="accept"`, `data-proposal-resolve="discard"`)
	expectNotContains(t, body, "data-proposal-direct")

	// 反映: 公開サーバーとこの PC の記事の両方に写す。
	expectRedirect(t, submitProposal(ed, action, form, SyncProposalAccept), "/admin/manuscripts?flash=remote_proposal_applied_local")
	ra := e.remote.getArticle(id)
	if ra.Title != "AI の題" || ra.ContentMarkdown != "一\nAI の二\n三" || ra.Status != article.StatusReview || e.remote.hasProposal(id) {
		t.Errorf("remote after accept = %q %q %s (proposal left %v)", ra.Title, ra.ContentMarkdown, ra.Status, e.remote.hasProposal(id))
	}
	la := e.local.mustGetArticle(id)
	if la.Title != "AI の題" || la.ContentMarkdown != "一\nAI の二\n三" || !sameInstant(la.RemoteUpdatedAt, ra.UpdatedAt) {
		t.Errorf("local after accept = %q %q %v (remote %v)", la.Title, la.ContentMarkdown, la.RemoteUpdatedAt, ra.UpdatedAt)
	}
	if n := e.local.countRows(`SELECT COUNT(*) FROM article_revisions WHERE article_id = ? AND comment LIKE ? AND title = ?`,
		id, "公開サーバーで反映%", "AI の題"); n != 1 {
		t.Errorf("post-apply revisions = %d, want 1", n)
	}
	expectNotContains(t, ed.get("/admin/manuscripts").Body, `data-pill="proposal"`)
	expectStatus(t, ed.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil), http.StatusOK)
}

func TestSyncPCUXFeaturedImageProposal(t *testing.T) {
	t.Parallel()
	e := &remoteEnv{local: newTestEnv(t), remote: newPublicMCPEnv(t)}
	e.configure("佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "featured-image-proposal"
	newLivePair(t, e, id, "公開中の記事", "本文")
	images := writeRemoteImages(t, e, 32, 24)
	imageURL := UploadURLPrefix + images[1].Name
	proxyURL := remoteUploadProxyPrefix + images[1].Name
	seedRemoteLiveProposal(t, e, id, proposalA, mcp.ProposalChanges{FeaturedImage: &imageURL})

	inbox := ed.get("/admin/manuscripts")
	expectStatus(t, inbox, http.StatusOK)
	expectContains(t, inbox.Body, `href="`+manuscriptProposalURL(id)+`"`)
	expectNotContains(t, inbox.Body, images[1].Name)
	body, action, form := openRemoteProposal(t, ed, id)
	expectContains(t, body, "アイキャッチ画像", "今の画像", "変更案の画像", "border-dashed", ">なし</span>", `src="`+proxyURL+`"`)
	preview := ed.get(proxyURL)
	expectStatus(t, preview, http.StatusOK)
	if preview.Body != string(images[1].Data) {
		t.Fatal("preview returned different image bytes")
	}
	if _, err := os.Stat(filepath.Join(e.local.uploadDir, images[1].Name)); !os.IsNotExist(err) {
		t.Fatalf("preview should leave the upload absent on the PC, stat error = %v", err)
	}

	expectRedirect(t, submitProposal(ed, action, form, SyncProposalAccept), "/admin/manuscripts?flash=remote_proposal_applied_local")
	ra := e.remote.getArticle(id)
	la := e.local.mustGetArticle(id)
	if ra.FeaturedImage != imageURL || la.FeaturedImage != imageURL || e.remote.hasProposal(id) || !sameInstant(la.RemoteUpdatedAt, ra.UpdatedAt) {
		t.Fatalf("accept left remote image %q, local image %q, proposal %v, remote timestamps %v and %v",
			ra.FeaturedImage, la.FeaturedImage, e.remote.hasProposal(id), ra.UpdatedAt, la.RemoteUpdatedAt)
	}
	for _, img := range images {
		got, err := os.ReadFile(filepath.Join(e.local.uploadDir, img.Name))
		if err != nil || !bytes.Equal(got, img.Data) {
			t.Errorf("synced image %s: read %d bytes, want %d (%v)", img.Name, len(got), len(img.Data), err)
		}
	}

	seedRemoteLiveProposal(t, e, id, proposalB, mcp.ProposalChanges{FeaturedImage: strPtr("")})
	body, action, form = openRemoteProposal(t, ed, id)
	expectContains(t, body, `src="`+proxyURL+`"`, ">なし</span>")
	expectRedirect(t, submitProposal(ed, action, form, SyncProposalDiscard), "/admin/manuscripts?flash=remote_proposal_discarded")
	if ra, la := e.remote.getArticle(id), e.local.mustGetArticle(id); ra.FeaturedImage != imageURL || la.FeaturedImage != imageURL || e.remote.hasProposal(id) {
		t.Errorf("discard left remote image %q, local image %q, proposal %v", ra.FeaturedImage, la.FeaturedImage, e.remote.hasProposal(id))
	}
}

// 「届いた原稿」は校閲待ちと作成中の下書きを分けて並べ、状態を短いピルで、操作を短いボタンで示す。
func TestManuscriptInboxDraftsAndPills(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	review := e.remote.seedReview("校閲してほしい記事", "please-review")
	draft := seedArticle(t, e.remote.db, article.Article{Title: "書きかけの下書き", Slug: "wip-draft", ContentMarkdown: "途中",
		Status: article.StatusDraft, AuthorID: studentA.ID})
	taken := seedArticle(t, e.remote.db, article.Article{Title: "鈴木さんの下書き", Slug: "suzuki-draft", ContentMarkdown: "途中",
		Status: article.StatusDraft, AuthorID: studentA.ID})
	if err := e.remote.server.articles.SetCheckout(t.Context(), taken, "鈴木", "pc-other", time.Now()); err != nil {
		t.Fatal(err)
	}

	res := ed.get("/admin/manuscripts")
	expectStatus(t, res, http.StatusOK)
	body := res.Body
	expectContains(t, body, "校閲を待っている記事（1件）", `id="manuscript-drafts"`, "作成中の下書き（2件）",
		`data-id="`+review+`" data-status="review"`, `data-id="`+draft+`" data-status="draft"`, `data-pill="draft"`,
		"鈴木さんが別PCで編集中", `data-pill="checked-out" data-checkout="elsewhere"`)
	// 校閲待ち・下書きともに「受け取る」、ほかの人が編集中なら「引き継ぐ」。
	expectContains(t, itemHTML(t, body, review), `data-remote-inbox-import="`+review+`"`, ">受け取る<", "data-remote-inbox-publish=")
	d := itemHTML(t, body, draft)
	expectContains(t, d, `data-remote-inbox-import="`+draft+`" data-draft`, ">受け取る<")
	expectNotContainsAny(t, "draft item", d, "data-remote-inbox-publish=", `data-force="1"`, "変更案あり")
	expectContains(t, itemHTML(t, body, taken), `data-force="1"`, "引き継ぐ", "鈴木さんの編集を引き継ぎます")

	// この PC で編集中の記事はタイトルからそのまま編集でき、引き継ぎは不要。
	path := "/admin/remote/pending/" + draft
	editURL := "/admin/articles/" + draft + "/edit"
	var received struct {
		Created bool   `json:"created"`
		EditURL string `json:"edit_url"`
	}
	expectStatus(t, ed.postJSON(path+"/import", nil, &received), http.StatusOK)
	if !received.Created || received.EditURL != editURL {
		t.Fatalf("first receive: %+v", received)
	}
	d = itemHTML(t, ed.get("/admin/manuscripts").Body, draft)
	expectContains(t, d, "この PC で編集中", `data-checkout="here"`, `data-remote-inbox-import="`+draft+`" data-draft`, ">受け取る<", `href="`+editURL+`"`)
	expectNotContainsAny(t, "checked out here", d, `data-force="1"`, "別PCで編集中", "data-inbox-edit")

	// 内容が同じなら、公開サーバーの更新日時が変わっていても、ローカルの版を増やさずに開ける。
	before := e.local.mustGetArticle(draft)
	remoteAt := bumpRemote(t, e, draft, before.Title, before.ContentMarkdown)
	expectStatus(t, ed.postJSON(path+"/import", nil, &received), http.StatusOK)
	if got := e.local.mustGetArticle(draft); received.Created || received.EditURL != editURL ||
		got.Version != before.Version || !sameInstant(got.RemoteUpdatedAt, remoteAt) {
		t.Fatalf("receive of identical draft = %+v, article = %+v", received, got)
	}

	bumpRemote(t, e, draft, "公開サーバーで更新した下書き", "新しい本文")
	var confirm struct {
		NeedConfirm bool `json:"need_confirm"`
	}
	expectStatus(t, ed.postJSON(path+"/import", nil, &confirm), http.StatusConflict)
	if !confirm.NeedConfirm || e.local.mustGetArticle(draft).ContentMarkdown != "途中" {
		t.Fatalf("receive before confirmation: %+v", confirm)
	}
	var preview manuscriptPreview
	expectStatus(t, ed.postJSON(path+"/preview", nil, &preview), http.StatusOK)
	if preview.Existing == nil || !preview.Existing.Changed {
		t.Fatalf("draft preview: %+v", preview)
	}
	expectStatus(t, ed.postJSON(path+"/import", url.Values{
		"overwrite": {"1"}, "base_updated_at": {preview.ServerUpdatedAt.Format(time.RFC3339Nano)},
		"base_fingerprint": {preview.ServerFingerprint},
	}, &received), http.StatusOK)
	if received.Created || received.EditURL != editURL || e.local.mustGetArticle(draft).ContentMarkdown != "新しい本文" {
		t.Fatalf("receive after confirmation: %+v", received)
	}

	// スクリプトは下書きの取り込み・引き継ぎを持つ（変更案は差分の画面のフォームで送る）。
	js := ed.get("/static/js/manuscript.js").Body
	expectContains(t, js, "receiveRemote", "data-force", "data-received")
	expectNotContains(t, js, "data-proposal-template")
}

// 記事の編集画面は、提出の食い違い（409）で開く違いの画面（編集者の送り直しと同じ部品）を持ち、スクリプトがそれを動かす。
func TestRemoteSubmitConflictDialogMarkup(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	c := e.local.loggedIn(studentA)
	id := c.createArticle("差分の画面", "")
	edit := c.get("/admin/articles/" + id + "/edit")
	expectStatus(t, edit, http.StatusOK)
	expectContains(t, edit.Body, `id="remote-conflict-modal"`, `data-remote-conflict="`+id+`"`, "公開サーバー側が新しく更新されています",
		"サーバー版を取り込む", "この PC の内容で上書き", "data-remote-conflict-overwrite", "data-remote-conflict-pull")
	js := c.get("/static/js/remote_sync.js")
	expectStatus(t, js, http.StatusOK)
	expectContains(t, js.Body, "showConflict", "base_updated_at", "/pull-latest", "server_updated_at", "data-remote-resend", "js_bulk_conflict_open",
		"d.fields", "d.text_changed", "data-pull-history", "data-pull-lost")
	// 「履歴に残ります」は、版の履歴から戻せるタイトル・本文についてだけ言う（ほかの項目は戻せないと伝える）。
	expectContains(t, edit.Body, "data-remote-conflict-fields", "今のタイトル・本文は履歴に残ります。", "%sは履歴から戻せません。")
	expectNotContains(t, edit.Body, "今の内容は履歴に残ります")
}

func TestArticleEditChecksForRemoteUpdates(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	id := seedArticle(t, e.remote.db, article.Article{Title: "下書き", Slug: "draft-update", ContentMarkdown: "最初の本文",
		Status: article.StatusDraft, AuthorID: studentA.ID})
	path := "/admin/remote/pending/" + id
	editURL := "/admin/articles/" + id + "/edit"
	expectStatus(t, ed.postJSON(path+"/import", nil, nil), http.StatusOK)
	expectContains(t, ed.get("/admin").Body, "書きかけの下書き")
	// 受け取って編集中の印を付けた（引き継いだ）ほかの人の下書きは、自分の下書きに並ぶ。
	expectContains(t, ed.get("/admin/articles?status=draft").Body, editURL)
	expectContains(t, itemHTML(t, ed.get("/admin/manuscripts").Body, id), `href="`+editURL+`"`)
	edit := ed.get(editURL)
	expectStatus(t, edit, http.StatusOK)
	expectContains(t, edit.Body, `id="remote-update-banner" hidden`, `data-remote-check-update="`+id+`"`, "差分を確認して取り込む", "/static/js/remote_sync.js?v=")
	if n := strings.Count(edit.Body, `id="remote-conflict-modal"`); n != 1 {
		t.Errorf("edit page conflict dialogs = %d, want 1", n)
	}
	expectNotContains(t, ed.get("/admin/articles/new").Body, "data-remote-check-update")

	check := url.Values{"check": {"1"}}
	expectStatus(t, ed.postJSON(path+"/pull-latest", check, nil), http.StatusNoContent)
	local := e.local.mustGetArticle(id)
	local.ContentMarkdown = "この PC だけで編集した本文"
	if err := e.local.server.articles.Save(local); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, ed.postJSON(path+"/pull-latest", check, nil), http.StatusNoContent)
	expectStatus(t, e.local.loggedIn(studentA).postJSON(path+"/pull-latest", check, nil), http.StatusForbidden)

	remoteAt := local.RemoteUpdatedAt.Add(-time.Minute)
	if _, err := e.remote.db.Exec("UPDATE articles SET title=?, content_markdown=?, updated_at=? WHERE id=?",
		"公開サーバーで更新した下書き", "新しい本文", remoteAt, id); err != nil {
		t.Fatal(err)
	}
	if err := e.remote.server.articles.SetCheckout(t.Context(), id, "鈴木", "other-pc", time.Now()); err != nil {
		t.Fatal(err)
	}
	remoteBefore := e.remote.getArticle(id)
	var diff struct {
		remoteConflictView
		LocalVersion string `json:"local_version"`
	}
	expectStatus(t, ed.postJSON(path+"/pull-latest", check, &diff), http.StatusConflict)
	if diff.Code != SyncConflictCode || !diff.Changed || diff.ServerTitle != "公開サーバーで更新した下書き" ||
		!diff.ServerUpdatedAt.Equal(remoteAt) || diff.ServerFingerprint == "" || diff.LocalVersion == "" {
		t.Fatalf("remote update comparison: %+v", diff)
	}
	if got := e.local.mustGetArticle(id); got.ContentMarkdown != local.ContentMarkdown || got.Version != local.Version {
		t.Fatalf("checking for updates changed the local draft: %+v", got)
	}
	if got := e.remote.getArticle(id); got.CheckedOutBy != remoteBefore.CheckedOutBy ||
		got.CheckedOutClient != remoteBefore.CheckedOutClient || !equalSyncDate(got.CheckedOutAt, remoteBefore.CheckedOutAt) {
		t.Fatalf("checking for updates changed the remote checkout: %+v", got)
	}
	base := url.Values{"base_updated_at": {diff.ServerUpdatedAt.Format(time.RFC3339Nano)},
		"base_fingerprint": {diff.ServerFingerprint}, "base_local_version": {diff.LocalVersion}}
	local.ContentMarkdown = "差分を開いたあとで保存した本文"
	if err := e.local.server.articles.Save(local); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, ed.postJSON(path+"/pull-latest", base, &diff), http.StatusConflict)
	if got := e.local.mustGetArticle(id).ContentMarkdown; got != local.ContentMarkdown {
		t.Fatalf("stale confirmation overwrote the local draft: %q", got)
	}
	base.Set("base_local_version", diff.LocalVersion)
	base.Set("force", "1")
	expectStatus(t, ed.postJSON(path+"/pull-latest", base, nil), http.StatusOK)
	if got := e.local.mustGetArticle(id).ContentMarkdown; got != "新しい本文" {
		t.Fatalf("confirmed pull content: %q", got)
	}
	expectStatus(t, ed.postJSON(path+"/pull-latest", check, nil), http.StatusNoContent)

	e.remote.srv.Close()
	expectStatus(t, ed.get(editURL), http.StatusOK)
	expectStatus(t, ed.postJSON(path+"/pull-latest", check, nil), http.StatusBadGateway)
	if err := e.local.server.saveRemoteConfig(remoteConfig{}); err != nil {
		t.Fatal(err)
	}
	expectNotContains(t, ed.get(editURL).Body, "data-remote-check-update")
}

func TestRemoteUpdateCheckSkipsLocallyUnavailableArticles(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	for _, state := range []string{"checkout", "locked", "deleted"} {
		t.Run(state, func(t *testing.T) {
			id := ed.createArticle("下書き "+state, "")
			switch state {
			case "checkout":
				if err := e.local.server.articles.SetCheckout(t.Context(), id, "鈴木", "other-pc", time.Now()); err != nil {
					t.Fatal(err)
				}
			case "locked":
				if _, err := e.local.server.locker.Acquire(t.Context(), id, studentA.ID); err != nil {
					t.Fatal(err)
				}
			case "deleted":
				if err := e.local.server.articles.SoftDelete(id); err != nil {
					t.Fatal(err)
				}
			}
			// 公開サーバーには同じ ID の記事がないため、問い合わせた場合は 404 になる。
			expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/pull-latest", url.Values{"check": {"1"}}, nil), http.StatusNoContent)
		})
	}
}

func TestRemoteUpdateCheckDoesNotRetryRateLimit(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	proxy := newSyncProxy(t, e.remote)
	proxy.block = func(action string, _ int) (string, bool) { return "0", action == SyncActionPullArticle }
	proxy.configureVia(e, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	id := ed.createArticle("確認する下書き", "")
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/pull-latest", url.Values{"check": {"1"}}, nil), http.StatusBadGateway)
	if n := proxy.count(SyncActionPullArticle, id); n != 1 {
		t.Errorf("remote update check sent %d requests, want 1", n)
	}
}

func TestArticleEditChecksForRemoteUpdatesAsWriter(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	w := e.local.loggedIn(studentA)
	id := w.createArticle("書き手の下書き", "")
	local := e.local.mustGetArticle(id)
	mirror := *local
	mirror.Title, mirror.ContentMarkdown = "公開サーバーにある下書き", "公開サーバー側の本文"
	// 公開サーバーにある書き手自身の下書き（執筆者はこの PC の招待の同期ユーザー。書き手が読めるのは自分の公開前の記事だけ）。
	writerID, err := e.remote.server.syncUser(t.Context(), e.remote.claimsOf(e.local.server.loadRemoteConfig().Token))
	if err != nil {
		t.Fatal(err)
	}
	mirror.AuthorID, mirror.LastEditedBy = writerID, writerID
	seedArticle(t, e.remote.db, mirror)
	edit := w.get("/admin/articles/" + id + "/edit")
	expectStatus(t, edit, http.StatusOK)
	expectContains(t, edit.Body, `data-remote-check-update="`+id+`"`)
	if n := strings.Count(edit.Body, `id="remote-conflict-modal"`); n != 1 {
		t.Errorf("writer edit page conflict dialogs = %d, want 1", n)
	}
	path := "/admin/remote/pending/" + id + "/pull-latest"
	var diff remoteConflictView
	expectStatus(t, w.postJSON(path, url.Values{"check": {"1"}}, &diff), http.StatusConflict)
	if !diff.Changed || diff.ServerTitle != mirror.Title {
		t.Fatalf("draft with no baseline: %+v", diff)
	}
}

// 違いの画面には、タイトル・本文のほかに違う項目（抜粋・カテゴリー・スラッグ・アイキャッチ・公開日時）も、選ぶと置き換わる
// 項目として並べる。この PC がカテゴリーだけを変え、公開サーバーで抜粋だけの案を反映したときは、タイトル・本文は同じ
// （text_changed が false）で、抜粋とカテゴリーが違う項目として出る。
func TestRemoteConflictListsOtherFields(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "一\n二")
	if _, err := e.local.db.Exec(`INSERT INTO categories (name, slug) VALUES ('お知らせ', 'news')`); err != nil {
		t.Fatal(err)
	}
	a := e.local.mustGetArticle(id)
	if err := e.local.db.Get(&a.CategoryID, `SELECT id FROM categories WHERE slug = 'news'`); err != nil {
		t.Fatal(err)
	}
	if err := e.local.server.articles.Save(a); err != nil {
		t.Fatal(err)
	}
	at := e.remote.getArticle(id).UpdatedAt.Add(time.Hour)
	if _, err := e.remote.db.Exec(`UPDATE articles SET excerpt = ?, updated_at = ? WHERE id = ?`, "AI の抜粋", at, id); err != nil {
		t.Fatal(err)
	}
	var cv remoteConflictView
	expectStatus(t, ed.postJSON("/admin/remote/articles/"+id+"/publish", nil, &cv), http.StatusConflict)
	if cv.TextChanged || !cv.Changed || len(cv.Fields) != 2 {
		t.Fatalf("conflict = text_changed %v changed %v fields %+v", cv.TextChanged, cv.Changed, cv.Fields)
	}
	if cv.Fields[0] != (conflictField{Label: "抜粋", Local: "（なし）", Server: "AI の抜粋"}) ||
		cv.Fields[1].Label != "カテゴリー" || cv.Fields[1].Local != "お知らせ (news)" || cv.Fields[1].Server == "お知らせ" {
		t.Errorf("fields = %+v", cv.Fields)
	}
}

// itemHTML は「届いた原稿」の HTML から記事 id の1件（<li data-inbox-item ...>…</li>）を切り出す。
func itemHTML(t *testing.T, body, id string) string {
	t.Helper()
	start := strings.Index(body, `data-inbox-item data-id="`+id+`"`)
	if start < 0 {
		t.Fatalf("inbox item %s not found", id)
	}
	end := strings.Index(body[start:], "</li>")
	if end < 0 {
		t.Fatalf("inbox item %s is not closed", id)
	}
	return body[start : start+end]
}

// 書き手（writer のトークン）も、提出の食い違いの画面から「サーバー版を取り込む」（pull-latest）で公開サーバーの今の記事を
// この PC に取り込める。記事1件の取得（pull_article）で読み、状態（校閲待ち）・スラッグ・更新日時を写す。編集者だけの
// 「編集中」の印は付けない。取り込んだ後の提出は食い違いにならない。公開中の記事は取り込まない。
func TestRemotePullLatestByWriter(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	c := e.local.loggedIn(studentA)
	id := c.createArticle("書き手の記事", "")
	expectStatus(t, c.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil), http.StatusOK)

	serverAt := bumpRemote(t, e, id, "編集者が直した題", "編集者が直した本文")
	if _, err := e.remote.db.Exec(`UPDATE articles SET slug = ? WHERE id = ?`, "edited-slug", id); err != nil {
		t.Fatal(err)
	}
	la := e.local.mustGetArticle(id)
	la.ContentMarkdown = "PC で直した本文"
	if err := e.local.server.articles.Save(la); err != nil {
		t.Fatal(err)
	}
	var cv remoteConflictView
	expectStatus(t, c.postJSON("/admin/remote/articles/"+id+"/submit", nil, &cv), http.StatusConflict)
	if cv.ServerFingerprint == "" {
		t.Fatalf("conflict has no server fingerprint: %+v", cv)
	}

	var out struct {
		Status  article.Status `json:"status"`
		EditURL string         `json:"edit_url"`
	}
	expectStatus(t, c.postJSON("/admin/remote/pending/"+id+"/pull-latest", url.Values{
		"base_updated_at":  {serverAt.Format(time.RFC3339Nano)},
		"base_fingerprint": {cv.ServerFingerprint}}, &out), http.StatusOK)
	if out.Status != article.StatusReview || out.EditURL != "/admin/articles/"+id+"/edit" {
		t.Errorf("pull-latest = %+v", out)
	}
	la = e.local.mustGetArticle(id)
	if la.Title != "編集者が直した題" || la.ContentMarkdown != "編集者が直した本文" || la.Slug != "edited-slug" ||
		la.Status != article.StatusReview || !sameInstant(la.RemoteUpdatedAt, serverAt) {
		t.Errorf("local after writer pull-latest: %q %q slug %q status %s remote_updated_at %v (want %v)",
			la.Title, la.ContentMarkdown, la.Slug, la.Status, la.RemoteUpdatedAt, serverAt)
	}
	if n := e.local.countRows(`SELECT COUNT(*) FROM article_revisions WHERE article_id = ? AND comment = ?`, id, "公開サーバーから取り込む前の版"); n != 1 {
		t.Errorf("snapshots before pull = %d, want 1", n)
	}
	if ra := e.remote.getArticle(id); ra.CheckedOutBy != "" {
		t.Errorf("writer pull-latest checked out the remote article: %q", ra.CheckedOutBy)
	}
	expectStatus(t, c.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil), http.StatusOK)

	// 公開中の記事はローカルライターは pull-latest で取り込めない（403。この PC の記事も変えない）。
	pub := seedArticle(t, e.remote.db, article.Article{Title: "公開中", Slug: "live", ContentMarkdown: "x", Status: article.StatusPublished})
	expectStatus(t, c.postJSON("/admin/remote/pending/"+pub+"/pull-latest", nil, nil), http.StatusForbidden)
	if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, pub); n != 0 {
		t.Error("pull-latest imported a published article")
	}
}

// サイト共通の接続が編集者の招待でも、この PC に書き手としてログインした人は、公開中・予約中の記事をこの PC に取り込めない
// （公開・予約の内容でこの PC の公開中の記事を置き換えない）。編集者なら取り込める。
func TestRemotePullLatestPublishedNeedsLocalEditor(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	writer := e.local.loggedIn(studentA)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "PC の本文")
	bumpRemote(t, e, id, "公開中の記事", "公開サーバーの本文")
	expectStatus(t, writer.postJSON("/admin/remote/pending/"+id+"/pull-latest", nil, nil), http.StatusForbidden)
	if a := e.local.mustGetArticle(id); a.ContentMarkdown != "PC の本文" {
		t.Errorf("writer replaced the PC's published article: %q", a.ContentMarkdown)
	}
	expectStatus(t, e.local.loggedIn(chief).postJSON("/admin/remote/pending/"+id+"/pull-latest", url.Values{"base_updated_at": {e.remote.getArticle(id).UpdatedAt.Format(time.RFC3339Nano)}}, nil), http.StatusOK)
	if a := e.local.mustGetArticle(id); a.ContentMarkdown != "公開サーバーの本文" {
		t.Errorf("editor pull-latest = %q", a.ContentMarkdown)
	}
}

// 直接公開（publish_article）で公開サーバーがスラッグを付け直したら、この PC の記事もそれに合わせる。
func TestRemoteSendArticleAdoptsSlug(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	seedArticle(t, e.remote.db, article.Article{Title: "先にある記事", Slug: "taken", ContentMarkdown: "x", Status: article.StatusPublished})
	ed := e.local.loggedIn(chief)
	id := ed.createArticle("直接公開する記事", "")
	a := e.local.mustGetArticle(id)
	a.Slug = "taken"
	a.Status = article.StatusPublished
	if err := e.local.server.articles.Save(a); err != nil {
		t.Fatal(err)
	}
	if _, err := e.local.server.sendRemoteArticle(t.Context(), e.local.server.loadRemoteConfig(), a, remoteSendOptions{}, t.Logf); err != nil {
		t.Fatalf("sendRemoteArticle: %v", err)
	}
	remoteSlug := e.remote.getArticle(id).Slug
	if remoteSlug == "taken" {
		t.Fatal("public server kept the duplicate slug")
	}
	if got := e.local.mustGetArticle(id); got.Slug != remoteSlug || a.Slug != remoteSlug || (e.local.server.checkSynced(t.Context(), got) != nil) {
		t.Errorf("local slug = %q (arg %q), want %q; unsent %v", got.Slug, a.Slug, remoteSlug, (e.local.server.checkSynced(t.Context(), got) != nil))
	}
}

// スクリプトは、ほかの人が編集中の記事の引き継ぎ（force=1）と、公開・予約の食い違いの扱いを持つ。食い違いの画面の
// 日時は管理画面と同じ形（YYYY/MM/DD HH:MM）にする。
func TestRemoteScriptsTakeoverAndConflict(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	js := ed.get("/static/js/remote_sync.js").Body
	expectContains(t, js, "function takeover", "'checked_out'", "need_force", "goReview", "fmtDate(d.server_updated_at)", "sorus.fmtDate")
	expectNotContains(t, js, "toLocaleString")
	common := ed.get("/static/js/sorus_common.js").Body
	expectContains(t, common, "function fmtDate", "Asia/Tokyo", "function confirmTakeover")
	expectNotContains(t, common, "toLocaleString")
	ms := ed.get("/static/js/manuscript.js").Body
	expectContains(t, ms, "needForce", "confirmTakeover", "publishRemote", "js_ms_overwrite", "js_ms_open_review")
	expectNotContainsAny(t, "manuscript.js", ms, "data-inbox-edit", "js_ms_continue")
}

// remoteClientID は PC ごとに一度だけ 16バイトの乱数（32桁の16進数）を作って settings に保存し、以後は同じ値を返す。
func TestRemoteClientIDIsPersistentPerPC(t *testing.T) {
	t.Parallel()
	a := newTestEnvWith(t, Config{ThemesDir: t.TempDir()}, nil)
	b := newTestEnvWith(t, Config{ThemesDir: t.TempDir()}, nil)
	idA := a.server.remoteClientID(t.Context())
	if len(idA) != 32 || strings.Trim(idA, "0123456789abcdef") != "" {
		t.Fatalf("client id = %q, want 32 hex digits", idA)
	}
	if again := a.server.remoteClientID(t.Context()); again != idA {
		t.Errorf("client id changed: %q -> %q", idA, again)
	}
	if got := a.server.getSetting(remoteSettingClientID, ""); got != idA {
		t.Errorf("stored client id = %q, want %q", got, idA)
	}
	if idB := b.server.remoteClientID(t.Context()); idB == "" || idB == idA {
		t.Errorf("second PC client id = %q (first %q), want a different id", idB, idA)
	}
}

// 同じ人の同じ招待のトークンを2台の PC で同時に使っても、「届いた原稿」は編集中の印を PC ごとに見分ける。
// 取り込んだ PC には「この PC で編集中」、もう1台には「別PCで編集中」と「引き継ぐ」を出し、もう1台からの取り込みは
// 引き継ぐ（force=1）まで 409 で断る。引き継いだ後は、元の PC からの提出が断られる。
func TestManuscriptInboxSameTokenTwoPCs(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	pcB := newTestEnvWith(t, Config{ThemesDir: t.TempDir()}, nil)
	if err := pcB.server.saveRemoteConfig(e.local.server.loadRemoteConfig()); err != nil {
		t.Fatal(err)
	}
	if e.local.server.loadRemoteConfig().Token != pcB.server.loadRemoteConfig().Token {
		t.Fatal("the two PCs must share the same token")
	}
	edA, edB := e.local.loggedIn(chief), pcB.loggedIn(chief)
	clientA, clientB := e.local.server.remoteClientID(t.Context()), pcB.server.remoteClientID(t.Context())
	if clientA == clientB {
		t.Fatalf("both PCs have client id %q", clientA)
	}
	id := seedArticle(t, e.remote.db, article.Article{Title: "二台で書く下書き", Slug: "two-pcs", ContentMarkdown: "途中",
		Status: article.StatusDraft, AuthorID: studentA.ID})

	// PC A が取り込むと、公開サーバーの印は PC A の識別子を持つ。
	expectStatus(t, edA.postJSON("/admin/remote/pending/"+id+"/import", nil, nil), http.StatusOK)
	if ra := e.remote.getArticle(id); ra.CheckedOutBy != "佐藤" || ra.CheckedOutClient != clientA {
		t.Fatalf("remote checkout = %q on %q, want 佐藤 on PC A %q", ra.CheckedOutBy, ra.CheckedOutClient, clientA)
	}
	a := itemHTML(t, edA.get("/admin/manuscripts").Body, id)
	expectContains(t, a, `data-checkout="here"`, "この PC で編集中")
	expectNotContainsAny(t, "PC A item", a, `data-force="1"`, "別PCで編集中")

	// PC B（同じ名前・同じトークン）には「別PCで編集中」と「引き継ぐ」を出す。
	b := itemHTML(t, edB.get("/admin/manuscripts").Body, id)
	expectContains(t, b, `data-checkout="elsewhere"`, ">別PCで編集中<", `data-force="1"`, "引き継ぐ", "別の PC での編集を引き継ぎます")
	expectNotContains(t, b, "この PC で編集中")

	// PC B の取り込みは、引き継ぐまで 409 で断り、何も取り込まない。
	res := edB.postJSON("/admin/remote/pending/"+id+"/import", nil, nil)
	expectStatus(t, res, http.StatusConflict)
	var co struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		NeedForce bool   `json:"need_force"`
	}
	if err := json.Unmarshal([]byte(res.Body), &co); err != nil {
		t.Fatal(err)
	}
	if co.Code != SyncCheckedOutCode || !co.NeedForce || !strings.Contains(co.Message, "別の PC で編集中") {
		t.Errorf("PC B import = %+v", co)
	}
	if n := pcB.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, id); n != 0 {
		t.Fatal("PC B imported the article despite PC A's checkout")
	}

	// PC B が引き継ぐと、印は PC B のものになり、表示が入れ替わる。
	expectStatus(t, edB.postJSON("/admin/remote/pending/"+id+"/import", url.Values{"force": {"1"}}, nil), http.StatusOK)
	if ra := e.remote.getArticle(id); ra.CheckedOutClient != clientB {
		t.Fatalf("remote checkout client after takeover = %q, want PC B %q", ra.CheckedOutClient, clientB)
	}
	expectContains(t, itemHTML(t, edB.get("/admin/manuscripts").Body, id), `data-checkout="here"`, "この PC で編集中")
	expectContains(t, itemHTML(t, edA.get("/admin/manuscripts").Body, id), `data-checkout="elsewhere"`, ">別PCで編集中<", `data-force="1"`)

	// 引き継がれた後の PC A からの提出は、別の PC で編集中として断る。
	res = edA.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil)
	expectStatus(t, res, http.StatusConflict)
	expectContains(t, res.Body, SyncCheckedOutCode, "別の PC で編集中")
	if ra := e.remote.getArticle(id); ra.CheckedOutClient != clientB || ra.Status != article.StatusDraft {
		t.Errorf("remote after PC A submit: client %q status %s", ra.CheckedOutClient, ra.Status)
	}

	// PC B の提出は通る。
	expectStatus(t, edB.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil), http.StatusOK)
}

func TestRemotePublishedListImportAndWriterProposalE2E(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	writerClient := e.local.loggedIn(studentA)

	// 公開サーバーに画像付きの公開済み記事を2件用意する。
	imgs := localImages(t, 16, 12)
	imgName := imgs[1].Name
	if err := os.MkdirAll(e.remote.server.cfg.UploadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, img := range imgs {
		if err := os.WriteFile(filepath.Join(e.remote.server.cfg.UploadDir, img.Name), img.Data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t1 := time.Now().UTC().Add(-2 * time.Hour)
	t2 := time.Now().UTC().Add(-time.Hour)
	idOld := seedArticle(t, e.remote.db, article.Article{
		Title: "過去号レポート", Slug: "archive-report", ContentMarkdown: "古い本文",
		Status: article.StatusPublished, PublishedAt: &t1, AuthorID: chief.ID,
	})
	idLive := seedArticle(t, e.remote.db, article.Article{
		Title: "文化祭ガイド", Slug: "fest-guide", ContentMarkdown: "元の公開本文 ![写真](" + UploadURLPrefix + imgName + ")",
		Status: article.StatusPublished, PublishedAt: &t2, AuthorID: chief.ID,
	})

	// GET /admin/remote/published で一覧・ページング・検索できる。
	var listRes struct {
		Count    int                 `json:"count"`
		HasMore  bool                `json:"has_more"`
		Articles []remotePendingItem `json:"articles"`
	}
	expectStatus(t, writerClient.getJSON("/admin/remote/published?limit=1&offset=0", &listRes), http.StatusOK)
	if listRes.Count != 1 || !listRes.HasMore || listRes.Articles[0].ID != idLive {
		t.Fatalf("GET /admin/remote/published page1 = %+v", listRes)
	}
	expectStatus(t, writerClient.getJSON("/admin/remote/published?q=文化祭", &listRes), http.StatusOK)
	if listRes.Count != 1 || listRes.HasMore || listRes.Articles[0].ID != idLive || listRes.Articles[0].ServerUpdatedAt == nil || listRes.Articles[0].ServerFingerprint == "" {
		t.Fatalf("GET /admin/remote/published search = %+v", listRes)
	}
	expectStatus(t, writerClient.get("/admin/remote/published?limit=0"), http.StatusBadRequest)
	expectStatus(t, writerClient.get("/admin/remote/published?offset=-1"), http.StatusBadRequest)

	// POST /admin/remote/published/:id/import でローカルに無くても新規作成＋画像取得できる。
	var pullRes struct {
		Code    string         `json:"code"`
		Created bool           `json:"created"`
		Status  article.Status `json:"status"`
	}
	expectStatus(t, writerClient.postJSON("/admin/remote/published/"+idLive+"/import", nil, &pullRes), http.StatusOK)
	if !pullRes.Created || pullRes.Status != article.StatusPublished {
		t.Fatalf("published import = %+v", pullRes)
	}
	if _, err := os.Stat(filepath.Join(e.local.server.cfg.UploadDir, imgName)); err != nil {
		t.Fatalf("remote image not downloaded to local UploadDir: %v", err)
	}
	localArt := e.local.mustGetArticle(idLive)
	if localArt.LastEditedBy != studentA.ID || localArt.RemoteFingerprint == "" || localArt.RemoteUpdatedAt == nil {
		t.Fatalf("local imported article state = %+v", localArt)
	}

	// ローカルに公開中のまま再取り込みしようとすると、ローカル書き手は 403、ローカル編集者は上書き確認 409 → overwrite で更新。
	expectStatus(t, writerClient.postJSON("/admin/remote/published/"+idLive+"/import", nil, nil), http.StatusForbidden)
	edClient := e.local.loggedIn(chief)
	expectStatus(t, edClient.postJSON("/admin/remote/published/"+idLive+"/import", nil, nil), http.StatusConflict)
	expectStatus(t, edClient.postJSON("/admin/remote/published/"+idLive+"/import", url.Values{"overwrite": {"1"}}, nil), http.StatusBadRequest)
	expectStatus(t, edClient.postJSON("/admin/remote/published/"+idLive+"/import", url.Values{
		"overwrite":        {"1"},
		"base_updated_at":  {t1.Format(time.RFC3339Nano)},
		"base_fingerprint": {"stale-fp"},
	}, nil), http.StatusConflict)
	remoteLive := e.remote.getArticle(idLive)
	remoteLiveStored, _ := storedSyncArticle(t.Context(), e.remote.db, idLive)
	expectStatus(t, edClient.postJSON("/admin/remote/published/"+idLive+"/import", url.Values{
		"overwrite":        {"1"},
		"base_updated_at":  {remoteLive.UpdatedAt.Format(time.RFC3339Nano)},
		"base_fingerprint": {remoteLiveStored.fingerprint()},
	}, nil), http.StatusOK)

	// ライターがローカルで公開済み記事を編集して /submit すると、公開サーバー上は上書きされず Proposal になる。
	localArt.Title = "文化祭ガイド（改訂版）"
	localArt.ContentMarkdown = "ライターが改訂した本文 ![写真](" + UploadURLPrefix + imgName + ")"
	if err := e.local.server.articles.Save(localArt); err != nil {
		t.Fatal(err)
	}
	var submitOut struct {
		Code       string `json:"code"`
		Proposed   bool   `json:"proposed"`
		ProposalID string `json:"proposal_id"`
		Replaced   bool   `json:"replaced"`
	}
	expectStatus(t, writerClient.postJSON("/admin/remote/articles/"+idLive+"/submit", nil, &submitOut), http.StatusOK)
	if !submitOut.Proposed || submitOut.ProposalID == "" || submitOut.Replaced {
		t.Fatalf("writer remote submit = %+v", submitOut)
	}
	// ローカル側の改訂内容は消えず、公開サーバーの本番記事も元のまま。
	if curLocal := e.local.mustGetArticle(idLive); curLocal.Title != "文化祭ガイド（改訂版）" {
		t.Fatalf("local edits reverted after proposal submit: %q", curLocal.Title)
	}
	if curRemote := e.remote.getArticle(idLive); curRemote.Title != "文化祭ガイド" {
		t.Fatalf("remote live article overwritten by writer proposal: %q", curRemote.Title)
	}
	_ = idOld

	// 編集者側のトークンに切り替えると、「届いた原稿」の変更案から差分を確認し採用・公開反映できる。
	if err := e.local.server.saveRemoteConfig(remoteConfig{URL: e.remote.srv.URL, Token: e.remote.token("佐藤", auth.RoleEditor)}); err != nil {
		t.Fatal(err)
	}
	expectContains(t, edClient.get("/admin/manuscripts").Body, idLive, "文化祭ガイド")
	_, propPath, propForm := openRemoteProposal(t, edClient, idLive)
	expectStatus(t, submitProposal(edClient, propPath, propForm, SyncProposalAccept), http.StatusSeeOther)
	if merged := e.remote.getArticle(idLive); merged.Title != "文化祭ガイド（改訂版）" || !strings.Contains(merged.ContentMarkdown, "ライターが改訂した本文") {
		t.Fatalf("remote live article after editor accept = %+v", merged)
	}
}

func TestRemoteReleaseCheckoutEndpoint(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	wr := e.local.loggedIn(studentA)

	id := e.remote.seedReview("ロック解除テスト", "release-checkout")
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/import", nil, nil), http.StatusOK)

	// ローカル・リモート双方に別の人のチェックアウト印を載せておいた状態で、force なしは 409。
	if err := e.remote.server.articles.SetCheckout(t.Context(), id, "鈴木", "other-pc", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.local.server.articles.SetCheckout(t.Context(), id, "鈴木", "other-pc", time.Now()); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, wr.postJSON("/admin/remote/articles/"+id+"/release-checkout", nil, nil), http.StatusForbidden)
	expectStatus(t, ed.postJSON("/admin/remote/articles/"+id+"/release-checkout", nil, nil), http.StatusConflict)

	// force=1 で公開サーバーのチェックアウトとローカルのチェックアウトの両方を解除する。
	var relOut struct {
		Code      string `json:"code"`
		ArticleID string `json:"article_id"`
	}
	expectStatus(t, ed.postJSON("/admin/remote/articles/"+id+"/release-checkout", url.Values{"force": {"1"}}, &relOut), http.StatusOK)
	if relOut.Code != "remote_checkout_released" || relOut.ArticleID != id {
		t.Fatalf("release-checkout = %+v", relOut)
	}
	if ra := e.remote.getArticle(id); ra.CheckedOutBy != "" || ra.CheckedOutClient != "" {
		t.Fatalf("remote still checked out: %+v", ra)
	}
	if la := e.local.mustGetArticle(id); la.CheckedOutBy != "" || la.CheckedOutClient != "" {
		t.Fatalf("local checkout not cleared: %+v", la)
	}
	expectStatus(t, ed.postJSON("/admin/remote/articles/missing-article/release-checkout", nil, nil), http.StatusNotFound)
}

func TestRemotePublishAcceptsBaseUpdatedAt(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	id := e.remote.seedReview("承認競合テスト", "approve-base")
	initialAt := e.remote.getArticle(id).UpdatedAt

	// 無効な書式は 400。
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/publish", url.Values{"base_updated_at": {"not-a-time"}}, nil), http.StatusBadRequest)

	// 公開サーバーが更新された後に古い base_updated_at で承認すると、ローカル未保持でも 409 conflict で止まる。
	freshAt := bumpRemote(t, e, id, "承認直前に改訂", "新しい本文")
	var conflict remoteConflictView
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/publish", url.Values{
		"base_updated_at": {initialAt.Format(time.RFC3339Nano)},
	}, &conflict), http.StatusConflict)
	if conflict.Code != SyncConflictCode || e.remote.getArticle(id).Status != article.StatusReview {
		t.Fatalf("stale base_updated_at publish should fail cleanly: %+v status=%s", conflict, e.remote.getArticle(id).Status)
	}

	// 新しい base_updated_at を渡せば承認・公開できる。
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/publish", url.Values{
		"base_updated_at": {freshAt.Format(time.RFC3339Nano)},
	}, nil), http.StatusOK)
	if got := e.remote.getArticle(id); got.Status != article.StatusPublished {
		t.Fatalf("expected published after matching base_updated_at, got %s", got.Status)
	}
}
