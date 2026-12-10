package server

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"sorus/internal/article"
)

// E1: AI アプリ（MCP）から画像のタグ・説明を変えても、読者に見えているページ（公開中の記事の :::gallery・公開中/予約中の
// 記事に貼った画像）は変わらない。タグは管理画面で付ける。説明（alt・キャプション）は、タグが無く、公開中・予約中の記事に
// 使われていない画像だけ MCP で変えられる。登録したばかりの画像は、記事に使うまで一覧やフォトギャラリーに出ないため、登録時の説明は付けられる。
func TestMCPMediaChangesDoNotReachReaders(t *testing.T) {
	t.Parallel()
	future := time.Now().Add(48 * time.Hour)
	env := galleryEnv(t, map[string]string{"album": "# アルバム\n\n:::gallery tag=\"album\"\n:::\n"}, "")
	insertGalleryMedia(env, "album", 2, 1200, 1200)
	env.insertMedia("free", "free.webp", "自由な画像", "", "")
	env.insertMedia("in-live", "in-live.webp", "公開中の記事の画像", "", "")
	env.insertMedia("in-sched", "in-sched.webp", "予約中の記事の画像", "", "")
	env.insertMedia("in-draft", "in-draft.webp", "下書きの画像", "", "")
	seedArticle(t, env.db, article.Article{Title: "公開中", Slug: "live-img", Status: article.StatusPublished, PublishedAt: ago(time.Hour),
		ContentMarkdown: "![公開中の記事の画像](/uploads/in-live-800.webp)"})
	seedArticle(t, env.db, article.Article{Title: "予約中", Slug: "sched-img", Status: article.StatusPublished, PublishedAt: &future,
		FeaturedImage: "/uploads/in-sched-1200.webp"})
	seedArticle(t, env.db, article.Article{Title: "下書き", Slug: "draft-img", Status: article.StatusDraft,
		ContentMarkdown: "![下書きの画像](/uploads/in-draft-800.webp)"})
	token := issueMCPToken(env.loggedIn(studentA), "山田のエージェント", "30")
	reader := env.newClient()
	page := func() []string {
		t.Helper()
		res := reader.get("/articles/album")
		expectStatus(t, res, http.StatusOK)
		return galleryAlts(res.Body)
	}
	before := page()
	if len(before) != 2 {
		t.Fatalf("gallery before = %v", before)
	}

	// タグは MCP では付けられない（登録・変更とも）。管理画面で付けるよう案内する。
	mcpErr(t, env, token, "cms_upload_media", map[string]any{"filename": "new.png", "data_base64": b64(pngBytes(t, 8, 8)),
		"alt": "写真999", "tags": []string{"album"}}, "タグ", "管理画面")
	mcpErr(t, env, token, "cms_update_media", map[string]any{"id": "free", "tags": []string{"album"}}, "タグ", "管理画面")
	// タグのある画像（フォトギャラリーに出る）の説明は変えられない。
	mcpErr(t, env, token, "cms_update_media", map[string]any{"id": "album-000", "alt": "写真998"}, "管理画面")
	mcpErr(t, env, token, "cms_update_media", map[string]any{"id": "album-001", "caption": "AI のキャプション"}, "管理画面")
	// 公開中・予約中の記事に使われている画像の説明も変えられない。
	mcpErr(t, env, token, "cms_update_media", map[string]any{"id": "in-live", "alt": "AI の説明"}, "管理画面")
	mcpErr(t, env, token, "cms_update_media", map[string]any{"id": "in-sched", "caption": "AI の説明"}, "管理画面")

	// タグが無く、下書きにだけ使われている・どこにも使われていない画像の説明は変えられる。
	if upd := mcpOK(t, env, token, "cms_update_media", map[string]any{"id": "free", "alt": "AI の説明"}); upd["alt"] != "AI の説明" {
		t.Errorf("free update = %v", upd)
	}
	if upd := mcpOK(t, env, token, "cms_update_media", map[string]any{"id": "in-draft", "caption": "AI のキャプション"}); upd["caption"] != "AI のキャプション" {
		t.Errorf("draft image update = %v", upd)
	}
	// 登録時の説明は付けられる（タグは付かない）。
	up := mcpOK(t, env, token, "cms_upload_media", map[string]any{"filename": "new.png", "data_base64": b64(pngBytes(t, 8, 8)), "alt": "写真997"})
	if tags, _ := up["tags"].([]any); len(tags) != 0 {
		t.Errorf("uploaded tags = %v", up["tags"])
	}

	if after := page(); !slices.Equal(before, after) {
		t.Errorf("published gallery changed by MCP: %v -> %v", before, after)
	}
	var alts []string
	if err := env.db.Select(&alts, `SELECT alt FROM media WHERE id IN ('album-000', 'album-001', 'in-live', 'in-sched') ORDER BY id`); err != nil {
		t.Fatal(err)
	}
	if want := []string{"写真000", "写真001", "公開中の記事の画像", "予約中の記事の画像"}; !slices.Equal(alts, want) {
		t.Errorf("reader-visible media alts = %v, want %v", alts, want)
	}
	var tagged int
	if err := env.db.Get(&tagged, `SELECT COUNT(*) FROM media WHERE ai_tags != ''`); err != nil || tagged != 2 {
		t.Errorf("tagged media = %d, %v", tagged, err)
	}
}
