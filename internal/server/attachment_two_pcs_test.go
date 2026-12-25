package server

import (
	"context"
	"net/http"
	"os"
	"slices"
	"testing"

	"sorus/internal/article"
)

// 2台の PC（A・B）を同じ公開サーバーにつなぎ、片方で消した添付資料がもう片方からも消えること、消したと分かっていない資料は
// どの場面でも消えないことを確かめる。

const keptFile, goneFile, ownFile = "残る資料.pdf", "消す資料.pdf", "B だけの資料.pdf"

// expectFiles は、env の記事 id の添付資料が want（ファイル名）だけであることと、添付資料のフォルダに、記録のある資料のファイルだけが
// すべてあることを確かめる。
func expectFiles(t *testing.T, step string, env *testEnv, id string, want ...string) {
	t.Helper()
	var got, recorded, stored []string
	if err := env.db.Select(&got, `SELECT filename FROM attachments WHERE article_id = ? ORDER BY filename`, id); err != nil {
		t.Fatal(err)
	}
	if slices.Sort(want); !slices.Equal(got, want) {
		t.Errorf("%s: attachments = %q, want %q", step, got, want)
	}
	if err := env.db.Select(&recorded, `SELECT file_path FROM attachments ORDER BY file_path`); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(env.attachmentDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		stored = append(stored, e.Name())
	}
	if !slices.Equal(stored, recorded) {
		t.Errorf("%s: files on disk = %q, recorded = %q", step, stored, recorded)
	}
}

func deleteAttachment(t *testing.T, c *client, id, attachmentID string) {
	t.Helper()
	expectStatus(t, c.request(http.MethodDelete, "/admin/articles/"+id+"/attachments/"+attachmentID, nil, nil), http.StatusNoContent)
}

// openArticle は PC で記事の編集画面を開き、公開サーバーとの同期が終わるまで待って、画面を返す。
func openArticle(t *testing.T, e *remoteEnv, c *client, id string) string {
	t.Helper()
	page := c.get("/admin/articles/" + id + "/edit")
	expectStatus(t, page, http.StatusOK)
	waitMedia(t, e)
	return page.Body
}

// twoPCs は、PC A が資料を2つ付けて公開した記事を、PC B も受け取った状態。
type twoPCs struct {
	a, b       *remoteEnv
	admA, admB *client
	id         string // 記事
	gone       string // 消す資料の ID
}

func newTwoPCs(t *testing.T) twoPCs {
	t.Helper()
	var p twoPCs
	p.a, p.admA = newCategoryEnv(t)
	p.id = savePCArticle(t, p.a, p.admA, "", "資料のある記事", "with-files", "uncategorized", "publish")
	p.b, p.admB = joinPC(t, p.a)
	p.admA.mustAttach(p.id, keptFile, pdfData)
	p.gone = p.admA.mustAttach(p.id, goneFile, pdfData).ID
	syncPC(t, p.a)
	sendUnsent(t, p.admA)
	syncPC(t, p.b)
	waitMedia(t, p.b)
	expectFiles(t, "B before", p.b.local, p.id, keptFile, goneFile)
	return p
}

// deleteOnA は、PC A で資料を消して公開サーバーへ送る。
func (p twoPCs) deleteOnA(t *testing.T) {
	t.Helper()
	deleteAttachment(t, p.admA, p.id, p.gone)
	sendUnsent(t, p.admA)
	expectFiles(t, "server after the removal", p.a.remote.testEnv, p.id, keptFile)
}

// ほかの PC・公開サーバーの管理画面で消した資料は、開いた PC の一覧とファイルからも消える。その PC で足して、まだ送っていない資料は残り、
// あとで届く。記事の版は変えないので、開いてある編集画面の保存は断られない。ほかの人が編集中の記事には触れない。
func TestAttachmentDeletedElsewhereDisappearsWhenOpened(t *testing.T) {
	t.Parallel()
	for name, remove := range map[string]func(t *testing.T, p twoPCs){
		"another PC":                  func(t *testing.T, p twoPCs) { p.deleteOnA(t) },
		"screen of the public server": func(t *testing.T, p twoPCs) { deleteAttachment(t, p.a.remote.loggedIn(admin), p.id, p.gone) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newTwoPCs(t)
			p.admB.mustAttach(p.id, ownFile, pdfData)
			remove(t, p)

			if _, err := p.b.local.server.locker.Acquire(context.Background(), p.id, chief.ID); err != nil {
				t.Fatal(err)
			}
			openArticle(t, p.b, p.admB, p.id)
			expectFiles(t, "B while another person is editing", p.b.local, p.id, keptFile, goneFile, ownFile)
			if err := p.b.local.server.locker.Release(context.Background(), p.id, chief.ID); err != nil {
				t.Fatal(err)
			}

			before := p.b.local.mustGetArticle(p.id)
			body := openArticle(t, p.b, p.admB, p.id)
			expectContains(t, body, keptFile, ownFile)
			expectNotContains(t, body, goneFile)
			expectFiles(t, "B opened", p.b.local, p.id, keptFile, ownFile)
			if after := p.b.local.mustGetArticle(p.id); after.Version != before.Version || !after.UpdatedAt.Equal(before.UpdatedAt) {
				t.Errorf("the article on B changed: version %d -> %d", before.Version, after.Version)
			}
			expectUnsent(t, "B has its own file to send", p.admB, 1)
			sendUnsent(t, p.admB)
			expectUnsent(t, "B sent", p.admB, 0)
			expectFiles(t, "server after B sent", p.a.remote.testEnv, p.id, keptFile, ownFile)
			openArticle(t, p.a, p.admA, p.id)
			expectFiles(t, "A opened", p.a.local, p.id, keptFile, ownFile)
			expectUnsent(t, "A", p.admA, 0)
		})
	}
}

// 公開サーバーの AI アプリが下書きから消した資料も、開いた PC から消える。
func TestAttachmentDeletedByAIAppDisappearsWhenOpened(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	token := issueMCPToken(e.remote.loggedIn(admin), "agent", "30")
	id := seedArticle(t, e.remote.db, article.Article{Title: "AI と書く下書き", Slug: "ai-draft", ContentMarkdown: "本文",
		Status: article.StatusDraft, AuthorID: admin.ID})
	remoteAttachmentFile(t, e, id, admin.ID, keptFile, pdfData)
	gone := remoteAttachmentFile(t, e, id, admin.ID, goneFile, pdfData)
	openArticle(t, e, adm, id)
	expectFiles(t, "opened", e.local, id, keptFile, goneFile)
	// PC で編集を終えると、AI アプリが変えられるようになる。
	if err := e.remote.server.articles.ClearCheckout(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	mcpOK(t, e.remote.testEnv, token, "cms_remove_attachment", map[string]any{"article_id": id, "attachment_id": gone})
	body := openArticle(t, e, adm, id)
	expectContains(t, body, keptFile)
	expectNotContains(t, body, goneFile)
	expectFiles(t, "opened again", e.local, id, keptFile)
}

// ほかの PC で消した資料を、まだ知らない PC が記事を送っても、公開サーバーには戻らない。送った PC からも消え、未反映に残り続けない。
// その PC で足した資料は届く。
func TestSendingDoesNotBringBackDeletedAttachment(t *testing.T) {
	t.Parallel()
	for name, send := range map[string]func(t *testing.T, p twoPCs) []string{
		"the banner": func(t *testing.T, p twoPCs) []string {
			p.admB.mustAttach(p.id, ownFile, pdfData)
			expectUnsent(t, "B has its own file to send", p.admB, 1)
			sendUnsent(t, p.admB)
			return []string{keptFile, ownFile}
		},
		"publishing the article": func(t *testing.T, p twoPCs) []string {
			savePCArticle(t, p.b, p.admB, p.id, "B で直した題名", "with-files", "uncategorized", "publish")
			return []string{keptFile}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newTwoPCs(t)
			p.deleteOnA(t)
			want := send(t, p)
			expectFiles(t, "server after B sent", p.a.remote.testEnv, p.id, want...)
			expectFiles(t, "B after sending", p.b.local, p.id, want...)
			expectUnsent(t, "B after sending", p.admB, 0)
			openArticle(t, p.b, p.admB, p.id)
			expectUnsent(t, "B opened", p.admB, 0)
			expectFiles(t, "B opened", p.b.local, p.id, want...)
		})
	}
}

// 公開サーバーを、資料が届く前のバックアップに戻すと、資料も、消した記録も無くなる。一覧に無いだけの資料は PC から消さず、送れば戻る。
func TestRestoredServerDoesNotDeleteAttachmentsOnPC(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	id := savePCArticle(t, a, admA, "", "資料のある記事", "with-files", "uncategorized", "publish")
	syncPC(t, a)
	server := a.remote.testEnv
	old := createBackupFile(t, server, server.db)
	admA.mustAttach(id, keptFile, pdfData)
	gone := admA.mustAttach(id, goneFile, pdfData).ID
	sendUnsent(t, admA)
	b, admB := joinPC(t, a)
	syncPC(t, b)
	waitMedia(t, b)
	deleteAttachment(t, admA, id, gone)
	sendUnsent(t, admA)
	expectFiles(t, "server before restoring", server, id, keptFile)

	restoreBackupFile(t, server, old)
	expectFiles(t, "restored server", server, id)
	openArticle(t, b, admB, id)
	expectFiles(t, "B opened", b.local, id, keptFile, goneFile)
	savePCArticle(t, b, admB, id, "B で直した題名", "with-files", "uncategorized", "publish")
	expectFiles(t, "server after B sent", server, id, keptFile, goneFile)
	expectFiles(t, "B after sending", b.local, id, keptFile, goneFile)
	expectUnsent(t, "B", admB, 0)
}

// 公開サーバーで完全に削除された記事をもう一度公開すると、PC にある資料がすべて届く。記事の完全な削除は、前に消した資料の印も残さない。
func TestPublishingPurgedArticleAgainSendsEveryAttachment(t *testing.T) {
	t.Parallel()
	p := newTwoPCs(t)
	p.deleteOnA(t)
	remote := p.a.remote.server
	if err := remote.articles.SoftDelete(p.id); err != nil {
		t.Fatal(err)
	}
	res, err := remote.articles.HardDelete(p.id)
	if err != nil {
		t.Fatal(err)
	}
	remote.afterPurge(remote.echo.Logger, res)
	if n := p.a.remote.countRows(`SELECT COUNT(*) FROM deleted_attachments`); n != 0 {
		t.Errorf("marks left after purging the article = %d", n)
	}
	openArticle(t, p.b, p.admB, p.id)
	expectFiles(t, "B opened the purged article", p.b.local, p.id, keptFile, goneFile)
	if _, err := p.b.local.db.Exec(`UPDATE articles SET content_markdown = '直した本文', version = version + 1 WHERE id = ?`, p.id); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, pressPushButton(t, p.admB), http.StatusOK)
	waitSending(t, p.admB)
	savePCArticle(t, p.b, p.admB, p.id, "もう一度公開した記事", "with-files", "uncategorized", "publish")
	expectFiles(t, "server after publishing again", p.a.remote.testEnv, p.id, keptFile, goneFile)
	expectFiles(t, "B after publishing again", p.b.local, p.id, keptFile, goneFile)
	expectUnsent(t, "B", p.admB, 0)
}
