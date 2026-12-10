package server

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
)

// AI アプリ（MCP）から記事を仕上げる道具（画像の登録・アイキャッチ・添付資料・カテゴリ・版の履歴）が、管理画面と同じ
// 検査・上限・保存を使うことを、合成データで確かめる（internal/mcp の単体テストは偽物の保存先で権限と流れを確かめる）。

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func mcpOK(t *testing.T, env *testEnv, token, name string, args map[string]any) map[string]any {
	t.Helper()
	isErr, res, text := env.mcpTool(token, name, args)
	if isErr {
		t.Fatalf("%s: %s", name, text)
	}
	return res
}

func mcpErr(t *testing.T, env *testEnv, token, name string, args map[string]any, wants ...string) {
	t.Helper()
	isErr, _, text := env.mcpTool(token, name, args)
	if !isErr {
		t.Fatalf("%s: expected an error, got %s", name, text)
	}
	expectContains(t, text, wants...)
}

func mediaCount(t *testing.T, env *testEnv) int {
	t.Helper()
	var n int
	if err := env.db.Get(&n, `SELECT COUNT(*) FROM media`); err != nil {
		t.Fatal(err)
	}
	return n
}

// cms_upload_media は管理画面のアップロードと同じ検査・WebP 変換・登録を通し、形式・拡張子の食い違い・上限は同じ文で断る。
func TestMCPUploadMediaUsesAdminPipeline(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	token := issueMCPToken(env.loggedIn(studentA), "山田のエージェント", "30")

	res := mcpOK(t, env, token, "cms_upload_media", map[string]any{
		"filename": "外観.png", "data_base64": b64(pngBytes(t, 40, 30)), "alt": "研究室の外観", "caption": "正面から",
	})
	url, _ := res["url"].(string)
	if !strings.HasPrefix(url, UploadURLPrefix) || !strings.HasSuffix(url, ".webp") || res["mime_type"] != "image/png" {
		t.Fatalf("upload result = %v", res)
	}
	if res["markdown"] != fmt.Sprintf("![研究室の外観](%s %q)", url, "正面から") || res["width"] != float64(40) {
		t.Errorf("markdown/size = %v %v", res["markdown"], res["width"])
	}
	if _, err := os.Stat(filepath.Join(env.uploadDir, filepath.Base(url))); err != nil {
		t.Errorf("converted file not saved: %v", err)
	}
	var row struct {
		Alt, Caption, Tags, Uploader string
	}
	if err := env.db.QueryRow(`SELECT alt, caption, ai_tags, uploaded_by FROM media WHERE id = ?`, res["id"]).Scan(&row.Alt, &row.Caption, &row.Tags, &row.Uploader); err != nil {
		t.Fatal(err)
	}
	if row.Alt != "研究室の外観" || row.Caption != "正面から" || row.Tags != "" || row.Uploader != studentA.ID {
		t.Errorf("media row = %+v", row)
	}

	// 管理画面と同じ文で断り、何も登録しない。Base64 で数 MB の中身も、MCP の本文の上限で 413 にならずに検査まで届く。
	before := mediaCount(t, env)
	mcpErr(t, env, token, "cms_upload_media", map[string]any{"filename": "anim.gif", "data_base64": b64([]byte("GIF89a\x01\x00\x01\x00"))}, "JPEG・PNG・WebP")
	mcpErr(t, env, token, "cms_upload_media", map[string]any{"filename": "photo.jpg", "data_base64": b64(pngBytes(t, 8, 8))}, "拡張子と中身の形式が一致しません")
	mcpErr(t, env, token, "cms_upload_media", map[string]any{"filename": "big.png", "data_base64": b64(bytes.Repeat([]byte("x"), 5<<20))}, "JPEG・PNG・WebP")
	mcpErr(t, env, token, "cms_upload_media", map[string]any{"filename": "a.png", "data_base64": b64(pngBytes(t, 8, 8)), "alt": strings.Repeat("あ", 301)}, "代替テキストは300文字以内")
	mcpErr(t, env, token, "cms_upload_media", map[string]any{"url": "https://127.0.0.1/a.png"}, "インターネットに公開されていないアドレス")
	if n := mediaCount(t, env); n != before {
		t.Fatalf("rejected uploads were registered: %d -> %d", before, n)
	}

	// 説明の変更も管理画面と同じ規則で整えて検査する。
	upd := mcpOK(t, env, token, "cms_update_media", map[string]any{"id": res["id"], "alt": "新しい [説明]"})
	if upd["alt"] != "新しい 説明" || upd["caption"] != "正面から" {
		t.Errorf("update result = %v", upd)
	}
	mcpErr(t, env, token, "cms_update_media", map[string]any{"id": res["id"], "caption": strings.Repeat("あ", 1001)}, "キャプションは1000文字以内")
	mcpErr(t, env, token, "cms_update_media", map[string]any{"id": "no-such-media", "alt": "x"}, "見つかりません")

	// 登録した画像は下書きのアイキャッチ画像にでき、メディアライブラリに無い URL は断る。
	draft := mcpOK(t, env, token, "cms_save_draft", map[string]any{"title": "画像の記事", "featured_image_url": url})
	draftID := draft["article"].(map[string]any)["id"].(string)
	if got := env.mustGetArticle(draftID).FeaturedImage; got != url {
		t.Errorf("featured image = %q, want %q", got, url)
	}
	mcpErr(t, env, token, "cms_save_draft", map[string]any{"article_id": draftID, "featured_image_url": "/uploads/not-in-library.webp"}, "メディアライブラリの画像ではありません")
	mcpErr(t, env, token, "cms_save_draft", map[string]any{"article_id": draftID, "featured_image_url": "https://example.com/x.png"}, "メディアライブラリの画像ではありません")

	// cms_get_article は本文の画像を返し、メディアライブラリの画像には ID を添える。
	mcpOK(t, env, token, "cms_save_draft", map[string]any{"article_id": draftID, "content_markdown": res["markdown"].(string) + "\n\n![外部](https://cdn.example.com/a.png)"})
	got := mcpOK(t, env, token, "cms_get_article", map[string]any{"article_id": draftID})
	imgs, _ := got["images"].([]any)
	if len(imgs) != 2 || imgs[0].(map[string]any)["media_id"] != res["id"] || imgs[1].(map[string]any)["media_id"] != nil {
		t.Errorf("images = %v", got["images"])
	}
}

// 上限は管理画面のアップロードと同じ値（Config.MaxUploadSize・MaxAttachmentSize）を使う。
func TestMCPUploadLimitsFollowAdminConfig(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{MaxUploadSize: 2 << 10, MaxAttachmentSize: 1 << 10}, nil)
	token := issueMCPToken(env.loggedIn(studentA), "agent", "30")
	mcpErr(t, env, token, "cms_upload_media", map[string]any{"filename": "a.png", "data_base64": b64(bytes.Repeat([]byte("x"), 3<<10))}, "大きすぎます（2KB まで")
	id := env.loggedIn(studentA).createArticle("添付の記事", "本文")
	mcpErr(t, env, token, "cms_add_attachment", map[string]any{"article_id": id, "filename": "a.pdf", "data_base64": b64(append([]byte("%PDF-1.4\n"), bytes.Repeat([]byte("x"), 2<<10)...))}, "大きすぎます（1KB まで")
}

// 公開中の記事のアイキャッチ画像は変更案になり、編集画面で今の画像と案の画像を見比べて、反映して保存したときにだけ変わる。
func TestMCPFeaturedImageProposalConfirmedInEditor(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	token := issueMCPToken(env.loggedIn(studentA), "山田のエージェント", "30")
	up := mcpOK(t, env, token, "cms_upload_media", map[string]any{"filename": "new.png", "data_base64": b64(pngBytes(t, 16, 16)), "alt": "新しい画像"})
	newURL := up["url"].(string)
	id := seedArticle(t, env.db, article.Article{Title: "公開中の記事", Slug: "published-fi", ContentMarkdown: "本文", Status: article.StatusPublished,
		AuthorID: studentB.ID, FeaturedImage: "/uploads/old.webp"})

	res := mcpOK(t, env, token, "cms_save_draft", map[string]any{"article_id": id, "featured_image_url": newURL})
	if res["needs_confirmation"] != true {
		t.Fatalf("featured image on a published article was not a proposal: %v", res)
	}
	if got := env.mustGetArticle(id).FeaturedImage; got != "/uploads/old.webp" {
		t.Fatalf("published featured image changed before confirmation: %q", got)
	}

	desk := env.loggedIn(chief)
	body, pid, base := openProposal(t, desk, id)
	expectContains(t, body, `id="proposal-featured-image"`, `data-has-featured-image="true"`, `data-featured-image="`+newURL+`"`,
		`src="/uploads/old.webp"`, `src="`+newURL+`"`, "変更案の画像", "保存したときだけ記事に入ります")
	// 文字の差分が無い案には、取り消し線・下線の見方を出さない。
	expectNotContains(t, body, "は案で入る部分です")
	a := env.mustGetArticle(id)
	form := proposalForm(a, a.Title, a.ContentMarkdown, pid, base, "publish")
	form.Set("featured_image_url", newURL)
	expectRedirect(t, desk.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit")
	if got := env.mustGetArticle(id); got.FeaturedImage != newURL || got.Status != article.StatusPublished {
		t.Errorf("confirmed featured image = %q (status %s)", got.FeaturedImage, got.Status)
	}
	if loadProposal(t, env.db, id) != nil {
		t.Error("proposal left after confirmation")
	}
}

// 添付資料は下書きにだけ、管理画面と同じ形式・中身の検査で付け外しでき、公開中の記事は管理画面へ案内する。
func TestMCPAttachmentsUseAdminValidation(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	token := issueMCPToken(env.loggedIn(studentA), "agent", "30")
	id := env.loggedIn(studentB).createArticle("鈴木の下書き", "本文")

	res := mcpOK(t, env, token, "cms_add_attachment", map[string]any{"article_id": id, "filename": "論文.pdf", "data_base64": b64(pdfData)})
	att := res["attachment"].(map[string]any)
	attID := att["id"].(string)
	if att["url"] != AttachmentURLPrefix+attID+"/download" || att["markdown"] != "[論文.pdf]("+AttachmentURLPrefix+attID+"/download)" ||
		att["size_bytes"] != float64(len(pdfData)) || att["mime_type"] != "application/pdf" {
		t.Errorf("attachment = %v", att)
	}
	var stored string
	if err := env.db.Get(&stored, `SELECT file_path FROM attachments WHERE id = ?`, attID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(env.attachmentDir, stored)); err != nil {
		t.Fatalf("attachment file: %v", err)
	}
	got := mcpOK(t, env, token, "cms_get_article", map[string]any{"article_id": id})
	if list, _ := got["attachments"].([]any); len(list) != 1 {
		t.Errorf("cms_get_article attachments = %v", got["attachments"])
	}

	mcpErr(t, env, token, "cms_add_attachment", map[string]any{"article_id": id, "filename": "tool.exe", "data_base64": b64([]byte("MZ\x90\x00"))}, "PDF・ZIP・TXT・CSV・Word・Excel・PowerPoint")
	mcpErr(t, env, token, "cms_add_attachment", map[string]any{"article_id": id, "filename": "fake.pdf", "data_base64": b64([]byte("MZ\x90\x00"))}, "実行ファイルやスクリプトは添付できません")
	mcpErr(t, env, token, "cms_add_attachment", map[string]any{"article_id": id, "filename": "notes.pdf", "data_base64": b64([]byte("plain text"))}, "拡張子と中身の形式が一致しません")

	// 公開すると、添付資料は読者がダウンロードできるファイルになるため、AI アプリからは変えない。
	if _, err := env.db.Exec(`UPDATE articles SET status = ?, published_at = ? WHERE id = ?`, article.StatusPublished, time.Now().Add(-time.Hour).UTC(), id); err != nil {
		t.Fatal(err)
	}
	mcpErr(t, env, token, "cms_add_attachment", map[string]any{"article_id": id, "filename": "b.pdf", "data_base64": b64(pdfData)}, "公開中の記事の添付資料", "#attachments")
	mcpErr(t, env, token, "cms_remove_attachment", map[string]any{"article_id": id, "attachment_id": attID}, "公開中の記事の添付資料")
	if _, err := env.db.Exec(`UPDATE articles SET status = ? WHERE id = ?`, article.StatusDraft, id); err != nil {
		t.Fatal(err)
	}
	mcpOK(t, env, token, "cms_remove_attachment", map[string]any{"article_id": id, "attachment_id": attID})
	if _, err := os.Stat(filepath.Join(env.attachmentDir, stored)); !os.IsNotExist(err) {
		t.Errorf("attachment file left after removal: %v", err)
	}
}

// カテゴリの作成は管理画面と同じく編集者・管理者だけで、同じ検査を通す。作ったカテゴリは記事に付けられる。
func TestMCPCreateCategoryUsesAdminValidation(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := issueMCPToken(env.loggedIn(studentA), "writer", "30")
	editorToken := issueMCPToken(env.loggedIn(chief), "editor", "30")

	mcpErr(t, env, writer, "cms_create_category", map[string]any{"name": "ニュース", "slug": "news"}, "編集者・管理者のみ")
	res := mcpOK(t, env, editorToken, "cms_create_category", map[string]any{"name": "ニュース", "slug": "news", "description": "お知らせ"})
	cat := res["category"].(map[string]any)
	var name string
	if err := env.db.Get(&name, `SELECT name FROM categories WHERE id = ?`, cat["id"]); err != nil || name != "ニュース" {
		t.Fatalf("created category = %v (%q, %v)", cat, name, err)
	}
	mcpErr(t, env, editorToken, "cms_create_category", map[string]any{"name": "別の名前", "slug": "news"}, "このスラッグはすでに使われています。")
	mcpErr(t, env, editorToken, "cms_create_category", map[string]any{"name": "ニュース", "slug": "news-2"}, "このカテゴリ名はすでに使われています。")
	mcpErr(t, env, editorToken, "cms_create_category", map[string]any{"name": "空白", "slug": "a b"}, "スラッグに /、空白、制御文字は使えません。")

	draft := mcpOK(t, env, writer, "cms_save_draft", map[string]any{"title": "お知らせ", "category_id": cat["id"]})
	if got := draft["article"].(map[string]any)["category"]; got != "ニュース" {
		t.Errorf("article category = %v", got)
	}
}

// 版の履歴には、どの AI 接続（API トークンの名前）が変えたかが残り、版の本文も読める。
func TestMCPRevisionsShowConnectionName(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	token := issueMCPToken(env.loggedIn(studentA), "山田のエージェント", "30")
	res := mcpOK(t, env, token, "cms_save_draft", map[string]any{"title": "版の記事", "content_markdown": "最初の本文"})
	id := res["article"].(map[string]any)["id"].(string)
	mcpOK(t, env, token, "cms_save_draft", map[string]any{"article_id": id, "content_markdown": "直した本文"})

	list := mcpOK(t, env, token, "cms_list_revisions", map[string]any{"article_id": id})
	revs := list["revisions"].([]any)
	if len(revs) != 2 {
		t.Fatalf("revisions = %v", list)
	}
	first := revs[1].(map[string]any)
	if first["comment"] != "作成（MCP: 山田のエージェント）" || first["author"] != studentA.DisplayName || first["revision_num"] != float64(1) {
		t.Errorf("first revision = %v", first)
	}
	if revs[0].(map[string]any)["comment"] != "下書き保存（MCP: 山田のエージェント）" {
		t.Errorf("second revision = %v", revs[0])
	}
	if list["history_url"] != "/admin/articles/"+id+"/edit#revisions" {
		t.Errorf("history_url = %v", list["history_url"])
	}
	rev := mcpOK(t, env, token, "cms_get_revision", map[string]any{"article_id": id, "revision_num": 1})
	if rev["content_markdown"] != "最初の本文" {
		t.Errorf("revision 1 = %v", rev)
	}
}
