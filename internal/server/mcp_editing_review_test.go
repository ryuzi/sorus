package server

import (
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
)

// WordPress から取り込んだ下書き（記事だけが INSERT され、版が無い）を AI アプリが初めて直接保存しても、編集画面の版の履歴から
// 取り込んだときのタイトル・本文を編集欄に反映して保存すれば戻せる（ai-editing.md E2、article-lifecycle-ux.md §3.2）。
func TestMCPFirstDirectSaveCanBeRestoredToImportedText(t *testing.T) {
	t.Parallel()
	var id string
	env := newTestEnvWith(t, Config{}, func(db *sqlx.DB) {
		seedCategory(t, db, "未分類", "uncategorized", "")
		id = seedArticle(t, db, article.Article{Title: "取り込んだ記事", ContentMarkdown: "取り込んだ本文"})
	})
	writer := env.loggedIn(studentA)
	token := issueMCPToken(writer, "agent", "30")

	mcpOK(t, env, token, "cms_save_draft", map[string]any{"article_id": id, "title": "AI の題", "content_markdown": "AI が直した本文"})
	if got := env.revisionComments(id); !slices.Equal(got, []string{"AIアプリの保存前の自動保存", "下書き保存（MCP: agent）"}) {
		t.Fatalf("revisions = %q", got)
	}
	values := candidateValues(t, revisionDiff(writer, id, 1, url.Values{"title": {"AI の題"}, "content_markdown": {"AI が直した本文"}}).Body)
	expectRedirect(t, writer.postForm("/admin/articles/"+id, url.Values{"title": {values["title"]}, "category_id": {"1"},
		"content_markdown": {values["content_markdown"]}, "action": {"draft"}, "revision_from": {"1"}}), "/admin/articles/"+id+"/edit")
	a, err := env.server.articles.GetByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if a.Title != "取り込んだ記事" || a.ContentMarkdown != "取り込んだ本文" || a.Status != article.StatusDraft {
		t.Errorf("after restore = %q / %q (%s), want the imported text", a.Title, a.ContentMarkdown, a.Status)
	}
}

// cms_update_media が画像を確かめてから保存するまでの間に、管理画面でその画像をアイキャッチや本文に使った記事が公開・予約されたら、
// 説明を変えない（公開中・予約中の記事からの参照とタグを、更新と同じ書き込みの中で確かめる。E1）。
func TestMCPMediaUpdateRechecksPublishedUseAtWrite(t *testing.T) {
	future := time.Now().Add(48 * time.Hour)
	for _, tc := range []struct {
		name  string
		use   article.Article
		media string
	}{
		{"featured image of a published article", article.Article{Title: "公開", Slug: "pub-featured", Status: article.StatusPublished,
			PublishedAt: ago(time.Hour), FeaturedImage: "/uploads/race-a-1200.webp"}, "race-a"},
		{"body of a scheduled article", article.Article{Title: "予約", Slug: "sched-body", Status: article.StatusPublished,
			PublishedAt: &future, ContentMarkdown: "![説明](/uploads/race-b-800.webp)"}, "race-b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			env.insertMedia(tc.media, tc.media+".webp", "人が付けた説明", "", "")
			token := issueMCPToken(env.loggedIn(studentA), "agent", "30")

			orig := beforeMCPMediaUpdate
			onCleanup(t, func() { beforeMCPMediaUpdate = orig })
			beforeMCPMediaUpdate = func() { seedArticle(t, env.db, tc.use) }

			mcpErr(t, env, token, "cms_update_media", map[string]any{"id": tc.media, "alt": "AI の説明"}, "管理画面")
			var alt string
			if err := env.db.Get(&alt, `SELECT alt FROM media WHERE id = ?`, tc.media); err != nil {
				t.Fatal(err)
			}
			if alt != "人が付けた説明" {
				t.Errorf("alt of an image used by a reader-visible article = %q, want unchanged", alt)
			}
		})
	}
}

// MCP 設定画面と OAuth の同意画面のページタイトルは、AI 設定の「外部ツール連携（MCP）」タブと同じ名前にする。
func TestMCPPagesUseAISettingsName(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	clientID := env.registerOAuthClient("Claude", oauthTestRedirect)
	for _, tc := range []struct{ lang, want, old string }{
		{"ja", "外部ツール連携（MCP）", "MCP連携"},
		{"en", "External tools (MCP)", "MCP integration"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			browser := env.loggedIn(chief)
			if tc.lang == "en" {
				browser.useEnglish()
			}
			for _, path := range []string{"/admin/settings/mcp", authorizeQuery(clientID, nil)} {
				// 同意画面（/oauth/）には管理画面の表示言語の Cookie（Path=/admin）が届かず、ブラウザの言語で表示する。
				req, err := http.NewRequest(http.MethodGet, env.srv.URL+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Accept", "text/html,application/xhtml+xml")
				req.Header.Set("Accept-Language", tc.lang)
				res := browser.do(req)
				expectStatus(t, res, http.StatusOK)
				expectContains(t, res.Body, "<title>"+tc.want+" | ")
				if strings.Contains(res.Body, "<title>"+tc.old) {
					t.Errorf("%s: title still uses %q", path, tc.old)
				}
			}
		})
	}
}

// 編集ロックは利用者ごとのため、MCP が下書きの添付資料を変える間にも、同じ利用者が管理画面で記事を公開できる。公開された記事の
// 添付資料は読者がダウンロードできるため、添付の追加・削除は、記事がまだ読んだときの版の下書きのときだけ、書き込みと同じ
// トランザクションの中で確かめて行う。入れ違ったら何も変えずに断る（ファイルも残さない）。
func TestMCPAttachmentsDoNotChangeArticlePublishedMeanwhile(t *testing.T) {
	env := newTestEnv(t)
	desk := env.loggedIn(chief)
	token := issueMCPToken(desk, "agent", "30")
	publish := func(id string) {
		t.Helper()
		form := url.Values{"title": {"公開する記事"}, "category_id": {"1"}, "content_markdown": {"本文"}, "action": {"publish"}}
		expectRedirect(t, desk.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit?flash=published")
	}
	files := func() int {
		t.Helper()
		entries, err := os.ReadDir(env.attachmentDir)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return len(entries)
	}
	orig := beforeMCPAttachmentWrite
	onCleanup(t, func() { beforeMCPAttachmentWrite = orig })

	// 追加: 下書きを確かめた後、ファイルを登録する前に公開された。
	addID := desk.createArticle("添付を足す下書き", "本文")
	beforeMCPAttachmentWrite = func(articleID string) { publish(articleID) }
	mcpErr(t, env, token, "cms_add_attachment", map[string]any{"article_id": addID, "filename": "a.pdf", "data_base64": b64(pdfData)},
		"記事が変わった", "資料を添付しませんでした")
	if a, err := env.server.articles.GetByID(addID); err != nil || a.Status != article.StatusPublished {
		t.Fatalf("article = %+v, %v", a, err)
	}
	if n := env.countAttachments(addID); n != 0 || files() != 0 {
		t.Errorf("attachments of the published article = %d (files %d), want none", n, files())
	}

	// 削除: 下書きの添付資料を確かめた後、消す前に公開された。
	beforeMCPAttachmentWrite = func(string) {}
	removeID := desk.createArticle("添付を消す下書き", "本文")
	att := mcpOK(t, env, token, "cms_add_attachment", map[string]any{"article_id": removeID, "filename": "b.pdf", "data_base64": b64(pdfData)})
	attID := att["attachment"].(map[string]any)["id"].(string)
	beforeMCPAttachmentWrite = func(articleID string) { publish(articleID) }
	mcpErr(t, env, token, "cms_remove_attachment", map[string]any{"article_id": removeID, "attachment_id": attID},
		"記事が変わった", "添付資料を削除しませんでした")
	if n := env.countAttachments(removeID); n != 1 || files() != 1 {
		t.Errorf("attachments of the published article = %d (files %d), want the one kept", n, files())
	}
}

func (e *testEnv) countAttachments(articleID string) int {
	e.t.Helper()
	var n int
	if err := e.db.Get(&n, `SELECT COUNT(*) FROM attachments WHERE article_id = ?`, articleID); err != nil {
		e.t.Fatal(err)
	}
	return n
}
