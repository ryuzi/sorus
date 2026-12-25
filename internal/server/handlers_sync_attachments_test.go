package server

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"sorus/internal/auth"
)

// syncAttachmentOf は data を添付資料 id・filename として送る形にする（withData なら中身も付ける）。
func syncAttachmentOf(id, filename string, data []byte, withData bool) SyncAttachment {
	a := SyncAttachment{ID: id, Filename: filename, Size: int64(len(data)), SHA256: sha256Hex(data), CreatedAt: time.Date(2026, 4, 1, 9, 0, 0, 0, time.UTC)}
	if withData {
		a.Data = data
	}
	return a
}

// 公開サーバーは sync_attachments で、記事の添付資料を PC と同じ ID で保存する。中身の無い記録は、同じ中身のファイルが
// あれば保存し、無ければ Missing として返す（PC は Missing だけ中身を付けて送り直す）。保存した添付資料は公開サイトの
// /attachments/<ID>/download から落とせる。RemovedAttachments の資料は消す。
func TestSyncAttachmentsStoresAndRemoves(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	ed := env.loggedIn(chief)
	articleID := ed.createArticle("研究発表", "資料を添付します。")
	env.publish(articleID, "research")
	editor := env.token("編集者", auth.RoleEditor)
	const attID = "0123456789abcdef0123456789abcdef"
	req := func(atts ...SyncAttachment) SyncRequest {
		return SyncRequest{Action: SyncActionSyncAttachments, ArticleID: articleID, Attachments: atts}
	}

	rec := env.call(editor, req(syncAttachmentOf(attID, "研究 資料.pdf", pdfData, false)))
	expectSyncStatus(t, rec, http.StatusOK)
	out := decodeSync[SyncAttachmentsResponse](t, rec)
	if len(out.Missing) != 1 || out.Missing[0] != attID || len(out.Saved) != 0 {
		t.Fatalf("metadata only (no file yet) = %+v, want missing", out)
	}
	if n := env.countRows(`SELECT COUNT(*) FROM attachments WHERE id = ?`, attID); n != 0 {
		t.Fatalf("missing attachment saved a row (%d)", n)
	}

	rec = env.call(editor, req(syncAttachmentOf(attID, "研究 資料.pdf", pdfData, true)))
	expectSyncStatus(t, rec, http.StatusOK)
	if out := decodeSync[SyncAttachmentsResponse](t, rec); len(out.Saved) != 1 || len(out.Missing) != 0 {
		t.Fatalf("with data = %+v, want saved", out)
	}
	var row struct {
		ArticleID string `db:"article_id"`
		Filename  string `db:"filename"`
		FilePath  string `db:"file_path"`
		Size      int64  `db:"file_size"`
		Mime      string `db:"mime_type"`
	}
	if err := env.db.Get(&row, `SELECT article_id, filename, file_path, file_size, mime_type FROM attachments WHERE id = ?`, attID); err != nil {
		t.Fatal(err)
	}
	if row.ArticleID != articleID || row.Filename != "研究 資料.pdf" || row.FilePath != attID+".pdf" || row.Size != int64(len(pdfData)) || row.Mime != "application/pdf" {
		t.Fatalf("row = %+v", row)
	}
	if got, err := os.ReadFile(filepath.Join(env.attachmentDir, attID+".pdf")); err != nil || !bytes.Equal(got, pdfData) {
		t.Fatalf("stored file = %q, %v", got, err)
	}
	dl := env.get(AttachmentURLPrefix + attID + "/download")
	expectSyncStatus(t, dl, http.StatusOK)
	if !bytes.Equal(dl.Body.Bytes(), pdfData) {
		t.Errorf("download body = %q", dl.Body.Bytes())
	}

	// 同じ中身なら、中身を付けなくても保存済みとして扱う。中身が変わっていれば送り直してもらう。
	rec = env.call(editor, req(syncAttachmentOf(attID, "研究 資料（改）.pdf", pdfData, false)))
	expectSyncStatus(t, rec, http.StatusOK)
	if out := decodeSync[SyncAttachmentsResponse](t, rec); len(out.Saved) != 1 || len(out.Missing) != 0 || len(out.Removed) != 0 {
		t.Fatalf("unchanged file = %+v, want saved", out)
	}
	changed := append(append([]byte{}, pdfData...), []byte("% v2\n")...)
	rec = env.call(editor, req(syncAttachmentOf(attID, "研究 資料.pdf", changed, false)))
	if out := decodeSync[SyncAttachmentsResponse](t, rec); len(out.Missing) != 1 {
		t.Fatalf("changed file = %+v, want missing", out)
	}

	// 一覧に無いだけの資料（送る PC がまだ知らないもの）は残す。1つの記事の件数の上限には数える。
	rec = env.call(editor, req())
	expectSyncStatus(t, rec, http.StatusOK)
	if out := decodeSync[SyncAttachmentsResponse](t, rec); len(out.Removed) != 0 || env.countRows(`SELECT COUNT(*) FROM attachments WHERE id = ?`, attID) != 1 {
		t.Fatalf("attachment the PC does not list: %+v, want it kept", out)
	}
	var full []SyncAttachment
	for i := range maxAttachmentsPerArticle {
		full = append(full, syncAttachmentOf(fmt.Sprintf("%032x", i+1), "資料.pdf", pdfData, false))
	}
	expectSyncStatus(t, env.call(editor, req(full...)), http.StatusUnprocessableEntity)

	// PC で消した資料は、記録とファイルを消し、消した印を残す。ほかの記事の資料・公開サーバーに無い資料は、消さず、印も付けない。
	const unknownID = "ffffffffffffffffffffffffffffffff"
	file := filepath.Join(env.attachmentDir, attID+".pdf")
	other := publishedArticle(t, env.testEnv, "別の記事", "another")
	for _, id := range []string{other, articleID} {
		rec = env.call(editor, SyncRequest{Action: SyncActionSyncAttachments, ArticleID: id, RemovedAttachments: []string{attID, unknownID}})
		expectSyncStatus(t, rec, http.StatusOK)
		want := []string{}
		if id == articleID {
			want = []string{attID}
		}
		_, statErr := os.Stat(file)
		rows, marks := env.countRows(`SELECT COUNT(*) FROM attachments WHERE id = ?`, attID), env.countRows(`SELECT COUNT(*) FROM deleted_attachments`)
		if out := decodeSync[SyncAttachmentsResponse](t, rec); !slices.Equal(out.Removed, want) || rows != 1-len(want) || marks != len(want) || (statErr == nil) != (rows == 1) {
			t.Fatalf("remove from %s: removed = %q, rows = %d, marks = %d, file: %v; want removed %q", id, out.Removed, rows, marks, statErr, want)
		}
	}

	// 消した資料は、まだ知らない PC が中身を付けて送っても、ファイルごと登録し直さず、消したことを返す。上限いっぱいのほかの資料は受け付ける。
	rec = env.call(editor, req(append(slices.Clone(full[1:]), syncAttachmentOf(attID, "研究 資料.pdf", pdfData, true))...))
	expectSyncStatus(t, rec, http.StatusOK)
	if out := decodeSync[SyncAttachmentsResponse](t, rec); !slices.Equal(out.Removed, []string{attID}) || len(out.Saved) != 0 || len(out.Missing) != len(full)-1 {
		t.Errorf("sending a deleted attachment = %+v, want it refused as removed", out)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) || env.countRows(`SELECT COUNT(*) FROM attachments WHERE id = ?`, attID) != 0 {
		t.Errorf("the deleted attachment came back: %v", err)
	}
	for id, want := range map[string][]string{articleID: {attID}, other: {}} {
		rec = env.call(editor, SyncRequest{Action: SyncActionFetchAttachments, ArticleID: id})
		expectSyncStatus(t, rec, http.StatusOK)
		if out := decodeSync[SyncAttachmentListResponse](t, rec); !slices.Equal(out.Removed, want) || len(out.Attachments) != 0 {
			t.Errorf("fetch %s = %+v, want removed %q", id, out, want)
		}
	}
}

// ファイルを用意する間に消された資料は、記録を書かず、置いたファイルも消す。
func TestSyncAttachmentDeletedWhileSaving(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	id := publishedArticle(t, env.testEnv, "記事", "racing")
	const attID = "0123456789abcdef0123456789abcdef"
	f, err := env.server.checkSyncAttachment(syncAttachmentOf(attID, "資料.pdf", pdfData, true))
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := env.server.storeSyncAttachmentFile(f); err != nil || !ok {
		t.Fatalf("store = %t, %v", ok, err)
	}
	if _, err := env.db.Exec(`INSERT INTO deleted_attachments (article_id, attachment_id) VALUES (?, ?)`, id, attID); err != nil {
		t.Fatal(err)
	}
	if saved, err := env.server.saveSyncAttachmentRow(t.Context(), id, chief.ID, f); err != nil || saved {
		t.Errorf("save = %t, %v; want refused", saved, err)
	}
	expectFiles(t, "after saving", env.testEnv, id)
}

// 送られた添付資料は、管理画面での添付と同じく検査する（形式・中身・大きさ・ID）。記事が無い・権限が無いときは断る。
func TestSyncAttachmentsRejectsBadInput(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	ed := env.loggedIn(chief)
	articleID := ed.createArticle("検査", "本文")
	editor := env.token("編集者", auth.RoleEditor)
	const attID = "fedcba9876543210fedcba9876543210"
	call := func(token, article string, a SyncAttachment) *httptest.ResponseRecorder {
		return env.call(token, SyncRequest{Action: SyncActionSyncAttachments, ArticleID: article, Attachments: []SyncAttachment{a}})
	}
	tampered := syncAttachmentOf(attID, "a.pdf", pdfData, true)
	tampered.SHA256 = sha256Hex([]byte("other"))
	short := syncAttachmentOf(attID, "a.pdf", pdfData, true)
	short.Size--
	for _, tc := range []struct {
		name string
		a    SyncAttachment
		code int
	}{
		{"bad id", syncAttachmentOf("../../etc/passwd", "a.pdf", pdfData, true), http.StatusUnprocessableEntity},
		{"executable", syncAttachmentOf(attID, "virus.exe", []byte("MZ\x90\x00"), true), http.StatusUnprocessableEntity},
		{"fake pdf", syncAttachmentOf(attID, "fake.pdf", []byte("this is not a pdf"), true), http.StatusUnsupportedMediaType},
		{"sha mismatch", tampered, http.StatusUnprocessableEntity},
		{"size mismatch", short, http.StatusUnprocessableEntity},
		{"bad sha", SyncAttachment{ID: attID, Filename: "a.pdf", Size: 3, SHA256: "xyz"}, http.StatusUnprocessableEntity},
	} {
		if rec := call(editor, articleID, tc.a); rec.Code != tc.code {
			t.Errorf("%s: status %d, want %d (%s)", tc.name, rec.Code, tc.code, rec.Body.String())
		}
	}
	if n := env.countRows(`SELECT COUNT(*) FROM attachments`); n != 0 {
		t.Errorf("rejected attachments saved %d rows", n)
	}
	if entries, _ := os.ReadDir(env.attachmentDir); len(entries) != 0 {
		t.Errorf("rejected attachments left %d files", len(entries))
	}
	if rec := call(editor, "0123456789abcdef0123456789abcdef", syncAttachmentOf(attID, "a.pdf", pdfData, true)); rec.Code != http.StatusNotFound {
		t.Errorf("unknown article: status %d, want 404", rec.Code)
	}
	if rec := call(env.token("ライター", auth.RoleWriter), articleID, syncAttachmentOf(attID, "a.pdf", pdfData, true)); rec.Code != http.StatusForbidden {
		t.Errorf("writer: status %d, want 403", rec.Code)
	}
	env.server.cfg.MaxAttachmentSize = int64(len(pdfData)) - 1
	if rec := call(editor, articleID, syncAttachmentOf(attID, "a.pdf", pdfData, true)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("too large: status %d, want 413", rec.Code)
	}
}

// PC で記事を公開すると、添付資料（PDF）も公開サーバーへ送り、公開サーバーの /attachments/<ID>/download から落とせる。
// 添付資料を外して公開し直すと、公開サーバーからも消える。
func TestRemotePublishSendsAttachments(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("editor", auth.RoleEditor)
	writer := env.local.loggedIn(studentA)
	id := writer.createArticle("研究発表の資料", "資料をご覧ください。")
	att := writer.mustAttach(id, "発表資料.pdf", pdfData)
	expectStatus(t, writer.postAPI("/admin/articles/"+id+"/unlock", "", nil), http.StatusNoContent)

	ed := env.local.loggedIn(chief)
	a := env.local.mustGetArticle(id)
	form := url.Values{"title": {a.Title}, "slug": {"research-slides"}, "category_id": {"1"},
		"content_markdown": {a.ContentMarkdown + "\n\n" + att.Markdown}, "action": {"publish"}}
	loc := expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit")
	expectFlash(t, loc, "remote_published")

	dl := env.remote.get(AttachmentURLPrefix + att.ID + "/download")
	expectSyncStatus(t, dl, http.StatusOK)
	if !bytes.Equal(dl.Body.Bytes(), pdfData) {
		t.Errorf("remote download = %q", dl.Body.Bytes())
	}
	page := env.remote.get("/articles/research-slides")
	expectSyncStatus(t, page, http.StatusOK)
	if !strings.Contains(page.Body.String(), AttachmentURLPrefix+att.ID+"/download") {
		t.Error("remote article does not link the attachment")
	}

	// 添付資料を外して公開し直すと、公開サーバーからも消える。
	if res := ed.request(http.MethodDelete, "/admin/articles/"+id+"/attachments/"+att.ID, nil, nil); res.StatusCode != http.StatusOK && res.StatusCode != http.StatusNoContent {
		t.Fatalf("delete attachment = %d: %s", res.StatusCode, res.Body)
	}
	loc = expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit")
	expectFlash(t, loc, "remote_published")
	if n := env.remote.countRows(`SELECT COUNT(*) FROM attachments WHERE id = ?`, att.ID); n != 0 {
		t.Errorf("removed attachment remains on the publish server (%d rows)", n)
	}
}

// 添付資料の同期を断る公開サーバーには、記事だけを公開し、添付資料を送れなかったことを失敗としてはっきり知らせる。
func TestRemotePublishAttachmentsRefused(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte(`"action":"`+SyncActionSyncAttachments+`"`)) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"更新する設定を指定してください"}`))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		env.remote.server.Handler().ServeHTTP(w, r)
	}))
	onCleanup(t, proxy.Close)
	if err := env.local.server.saveRemoteConfig(remoteConfig{URL: proxy.URL, SyncPath: env.remote.server.cfg.SyncAPIPath,
		Token: env.remote.token("editor", auth.RoleEditor)}); err != nil {
		t.Fatal(err)
	}
	ed := env.local.loggedIn(chief)
	id := ed.createArticle("添付の同期を断る公開サーバー", "本文")
	ed.mustAttach(id, "資料.pdf", pdfData)
	a := env.local.mustGetArticle(id)
	form := url.Values{"title": {a.Title}, "slug": {"attachments-refused"}, "category_id": {"1"}, "content_markdown": {a.ContentMarkdown}, "action": {"publish"}}
	loc := expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit")
	expectFlash(t, loc, "remote_published_attachments_failed")
	env.remote.mustGetArticle(id)
	page := ed.get(loc)
	expectContains(t, page.Body, `data-flash="記事は公開サーバーに届きましたが、添付ファイル（PDF など）を送れませんでした`)
}

// 記事に資料を足して送っても・消して送っても、ほかの PC や AI アプリが公開サーバーに足した、この PC がまだ知らない資料は消えない。
// 公開サーバーから消えるのは、この PC が消した資料だけ。
func TestSendingKeepsAttachmentsAddedElsewhere(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	id := savePCArticle(t, e, adm, "", "資料のある記事", "with-files", "uncategorized", "publish")
	send := func() {
		t.Helper()
		out, err := e.local.server.sendTrackedRemoteArticle(t.Context(), e.local.server.loadRemoteConfig(), e.local.mustGetArticle(id), remoteSendOptions{}, t.Logf)
		if err != nil || out.AttachmentsErr != nil {
			t.Fatal(err, out.AttachmentsErr)
		}
	}
	onServer := func(step string, want ...string) {
		t.Helper()
		var got []string
		if err := e.remote.db.Select(&got, `SELECT id FROM attachments WHERE article_id = ? ORDER BY id`, id); err != nil {
			t.Fatal(err)
		}
		if slices.Sort(want); !slices.Equal(got, want) {
			t.Fatalf("%s: attachments on the public server = %v, want %v", step, got, want)
		}
	}
	first := adm.mustAttach(id, "この PC の資料.pdf", pdfData)
	send()
	other := e.remote.loggedIn(admin).mustAttach(id, "ほかで足した資料.pdf", pdfData)
	onServer("before", first.ID, other.ID)

	second := adm.mustAttach(id, "後から足した資料.pdf", pdfData)
	send()
	onServer("added on the PC", first.ID, second.ID, other.ID)
	expectStatus(t, adm.request(http.MethodDelete, "/admin/articles/"+id+"/attachments/"+first.ID, nil, nil), http.StatusNoContent)
	send()
	onServer("removed on the PC", second.ID, other.ID)
	// 記事を取り込むと、ほかで足した資料も届く。この PC で消した資料は戻らない。
	if _, err := e.local.server.SyncAttachmentsFromRemote(t.Context(), e.local.server.loadRemoteConfig(), id, admin.ID); err != nil {
		t.Fatal(err)
	}
	var here []string
	if err := e.local.db.Select(&here, `SELECT id FROM attachments WHERE article_id = ? ORDER BY id`, id); err != nil {
		t.Fatal(err)
	}
	if want := slices.Sorted(slices.Values([]string{second.ID, other.ID})); !slices.Equal(here, want) {
		t.Errorf("attachments on the PC = %v, want %v", here, want)
	}
	// 届いた資料をこの PC で消すと、公開サーバーからも消える。
	expectStatus(t, adm.request(http.MethodDelete, "/admin/articles/"+id+"/attachments/"+other.ID, nil, nil), http.StatusNoContent)
	send()
	onServer("removed the file added elsewhere", second.ID)
	expectUnsent(t, "all sent", adm, 0)
}
