package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode"

	"sorus/internal/article"
	"sorus/internal/auth"
)

const checkedOutMessage = "山田さんが PC で編集中のため、そちらの作業が終わるまで変更できません"

// checkout は記事 id に、at から 山田 さんが PC で編集中の印を付ける。
func (e *testEnv) checkout(id string, at time.Time) {
	e.t.Helper()
	if err := article.NewService(e.db).SetCheckout(context.Background(), id, "山田", "pc-test", at); err != nil {
		e.t.Fatalf("SetCheckout(%s): %v", id, err)
	}
}

func TestSaveDraftRejectsCheckedOutArticle(t *testing.T) {
	env := newTestEnv(t, Config{})
	id := env.seed(article.Article{Title: "下書き", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusDraft})
	env.checkout(id, time.Now().Add(-time.Hour))

	// 文章の変更も、設定だけの変更も断る。
	for _, args := range []map[string]any{
		{"article_id": id, "content_markdown": "書き直した本文"},
		{"article_id": id, "slug": "changed"},
	} {
		expectContains(t, env.toolErr(writerB.ID, "cms_save_draft", args), checkedOutMessage)
	}
	a := env.article(id)
	if a.ContentMarkdown != "本文" || a.Slug == "changed" {
		t.Errorf("article changed while checked out: %+v", a)
	}
	if p, err := LoadProposal(context.Background(), env.db, id); err != nil || p != nil {
		t.Errorf("proposal staged while checked out: %+v (%v)", p, err)
	}

	// 24時間以上前の印は無視して保存できる。
	env.checkout(id, time.Now().Add(-25*time.Hour))
	var res saveDraftResult
	env.toolOK(writerB.ID, "cms_save_draft", map[string]any{"article_id": id, "slug": "changed"}, &res)
	if res.Article.Slug != "changed" {
		t.Errorf("save after stale checkout = %+v", res.Article)
	}

	// 印を外せば保存できる。
	env.checkout(id, time.Now())
	expectContains(t, env.toolErr(writerB.ID, "cms_save_draft", map[string]any{"article_id": id, "slug": "again"}), checkedOutMessage)
	if err := article.NewService(env.db).ClearCheckout(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	env.toolOK(writerB.ID, "cms_save_draft", map[string]any{"article_id": id, "slug": "again"}, &res)
	if res.Article.Slug != "again" {
		t.Errorf("save after clear = %+v", res.Article)
	}
}

func TestSubmitForReviewRejectsCheckedOutArticle(t *testing.T) {
	env := newTestEnv(t, Config{})
	id := env.seed(article.Article{Title: "下書き", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusDraft})
	env.checkout(id, time.Now().Add(-time.Minute))
	expectContains(t, env.toolErr(writerA.ID, "cms_submit_for_review", map[string]any{"article_id": id}), checkedOutMessage)
	if a := env.article(id); a.Status != article.StatusDraft {
		t.Errorf("status = %s, want draft", a.Status)
	}
	if by := lockedBy(t, env, id); by != "" {
		t.Errorf("lock left by %q", by)
	}
}

func TestApproveAndPublishRejectsCheckedOutArticle(t *testing.T) {
	env := newTestEnv(t, Config{})
	env.allowReaderActions("cms_approve_and_publish")
	id := env.seed(article.Article{Title: "校閲待ち", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusReview})
	env.checkout(id, time.Now().Add(-time.Minute))
	expectContains(t, env.toolErr(editor.ID, "cms_approve_and_publish", map[string]any{"article_id": id}), checkedOutMessage)
	if a := env.article(id); a.Status != article.StatusReview {
		t.Errorf("status = %s, want review", a.Status)
	}
}

func TestPublicOnlyOmitsAdminLinks(t *testing.T) {
	env := newTestEnv(t, Config{PublicOnly: true, BaseURL: "https://example.jp"})
	// 変更案になるのは校閲待ち・予約中の記事（下書きはそのまま保存する）。
	id := env.seed(article.Article{Title: "校閲待ち", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusReview})

	// 変更案: confirm_url・edit_url を返さず、PC の sorus の「届いた原稿」へ案内する。
	res := env.callTool(writerA.ID, "cms_save_draft", map[string]any{"article_id": id, "content_markdown": "書き直した本文"})
	if res.IsError {
		t.Fatalf("propose: %s", res.Content[0].Text)
	}
	raw := string(res.StructuredContent)
	for _, key := range []string{"confirm_url", "confirm_path", "edit_url", "edit_path", "/admin"} {
		if strings.Contains(raw, key) {
			t.Errorf("public-only proposal contains %q: %s", key, raw)
		}
	}
	var proposal saveDraftResult
	if err := json.Unmarshal(res.StructuredContent, &proposal); err != nil {
		t.Fatal(err)
	}
	if !proposal.NeedsConfirmation || proposal.Proposal == nil {
		t.Fatalf("proposal = %+v", proposal)
	}
	expectContains(t, proposal.Message, "PC の SORUS の「届いた原稿」")
	if strings.Contains(proposal.Message, "confirm_url") {
		t.Errorf("message mentions confirm_url: %q", proposal.Message)
	}

	// 新規作成・記事の取得でも編集画面の URL を返さない。
	created := env.callTool(writerA.ID, "cms_save_draft", map[string]any{"title": "新規"})
	if created.IsError || strings.Contains(string(created.StructuredContent), "/admin") {
		t.Errorf("public-only create = %s", created.StructuredContent)
	}
	got := env.callTool(writerA.ID, "cms_get_article", map[string]any{"article_id": id})
	if got.IsError || strings.Contains(string(got.StructuredContent), "/admin") || strings.Contains(string(got.StructuredContent), "confirm_url") {
		t.Errorf("public-only get_article = %s", got.StructuredContent)
	}

	// initialize の使い方も「届いた原稿」へ案内する。
	var init initializeResult
	if err := json.Unmarshal(env.call(writerA.ID, "initialize", map[string]any{"protocolVersion": LatestProtocolVersion}), &init); err != nil {
		t.Fatal(err)
	}
	expectContains(t, init.Instructions, "「届いた原稿」")
	if strings.Contains(init.Instructions, "confirm_url") {
		t.Errorf("instructions mention confirm_url: %q", init.Instructions)
	}
}

// 公開サーバーの使い方（instructions）は、実際の受け付け（checkProposable）と同じく、公開中の記事の変更案も預かり、PC の
// 「届いた原稿」・ダッシュボードで確かめると伝える（公開中の記事は PC で直すようにとは言わない）。古い PC には出ないことも添える。
func TestPublicOnlyInstructionsMatchLiveProposals(t *testing.T) {
	env := newTestEnv(t, Config{PublicOnly: true, BaseURL: "https://example.jp"})
	id := env.seed(article.Article{Title: "公開中", Slug: "live", ContentMarkdown: "本文", Status: article.StatusPublished, AuthorID: writerB.ID})
	var res saveDraftResult
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": id, "title": "AI の題"}, &res)
	if !res.NeedsConfirmation || res.Proposal == nil {
		t.Fatalf("live proposal on the publish server = %+v", res)
	}
	var init initializeResult
	if err := json.Unmarshal(env.call(writerA.ID, "initialize", map[string]any{"protocolVersion": LatestProtocolVersion}), &init); err != nil {
		t.Fatal(err)
	}
	expectContains(t, init.Instructions, "公開中・予約中・校閲待ちの記事", "「届いた原稿」", "ダッシュボード", "古い")
	if strings.Contains(init.Instructions, "公開中の記事は、PC の SORUS で直して") {
		t.Errorf("instructions still say published articles must be fixed on the PC: %q", init.Instructions)
	}
}

func TestDefaultModeKeepsAdminLinks(t *testing.T) {
	env := newTestEnv(t, Config{BaseURL: "https://example.jp"})
	// 変更案になるのは公開中・予約中・校閲待ちの記事（下書きはそのまま保存する）。
	id := env.seed(article.Article{Title: "公開中", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusPublished})
	var res saveDraftResult
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": id, "content_markdown": "書き直した本文"}, &res)
	wantPath := "/admin/articles/" + id + "/edit"
	if res.EditPath != wantPath || res.EditURL != "https://example.jp"+wantPath || res.Proposal == nil ||
		res.Proposal.ConfirmURL != "https://example.jp"+wantPath+proposalAnchor || res.Proposal.ConfirmPath != wantPath+proposalAnchor {
		t.Errorf("default proposal links = %+v / %+v", res, res.Proposal)
	}
	expectContains(t, res.Message, "confirm_url")
}

// PC の sorus で編集中の翻訳の記事には、cms_create_translation・cms_sync_translation とも AI を呼ぶ前に断り、案も預からない。
func TestTranslationToolsRejectCheckedOutArticle(t *testing.T) {
	f := &fakeAI{}
	env := newTestEnv(t, Config{AI: f})
	jaID, enID := seedTranslationPair(env)
	mustExec(t, env.db, `UPDATE articles SET is_outdated = 1 WHERE id = ?`, enID)
	env.checkout(enID, time.Now().Add(-time.Minute))
	before := env.article(enID)

	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"cms_create_translation", map[string]any{"source_article_id": jaID, "target_lang": "en"}},
		{"cms_sync_translation", map[string]any{"article_id": enID}},
	} {
		f.last.op = ""
		expectContains(t, env.toolErr(writerB.ID, c.tool, c.args), checkedOutMessage)
		if f.last.op != "" {
			t.Errorf("%s: AI called while checked out (op=%q)", c.tool, f.last.op)
		}
		after := env.article(enID)
		if after.Title != before.Title || after.ContentMarkdown != before.ContentMarkdown || !after.UpdatedAt.Equal(before.UpdatedAt) {
			t.Errorf("%s: article changed while checked out: %+v", c.tool, after)
		}
		if p, err := LoadProposal(context.Background(), env.db, enID); err != nil || p != nil {
			t.Errorf("%s: proposal staged while checked out: %+v (%v)", c.tool, p, err)
		}
	}
}

// AI の翻訳を待つ間に PC の sorus で編集中になったら、翻訳の案を預けない。
func TestTranslationToolsRejectCheckoutDuringTranslation(t *testing.T) {
	for _, c := range []struct {
		tool string
		args func(jaID, enID string) map[string]any
	}{
		{"cms_create_translation", func(jaID, _ string) map[string]any {
			return map[string]any{"source_article_id": jaID, "target_lang": "en"}
		}},
		{"cms_sync_translation", func(_, enID string) map[string]any { return map[string]any{"article_id": enID} }},
	} {
		t.Run(c.tool, func(t *testing.T) {
			h := &hookAI{}
			env := newTestEnv(t, Config{AI: h})
			jaID, enID := seedTranslationPair(env)
			mustExec(t, env.db, `UPDATE articles SET is_outdated = 1 WHERE id = ?`, enID)
			h.onTranslate = func() {
				h.onTranslate = nil
				env.checkout(enID, time.Now())
			}
			expectContains(t, env.toolErr(writerB.ID, c.tool, c.args(jaID, enID)), checkedOutMessage)
			if p, err := LoadProposal(context.Background(), env.db, enID); err != nil || p != nil {
				t.Errorf("proposal staged after checkout: %+v (%v)", p, err)
			}
		})
	}
}

// 記事・翻訳を変える MCP の道具はどれも、PC の sorus で編集中（チェックアウト中）の記事を同じ文言で断り、
// 記事を変えず、変更案もロックも残さず、AI も呼ばない。印を外せば同じ呼び出しが通る（断ったのが印のためであることを確かめる）。
func TestEveryMutatingToolRejectsCheckedOutArticle(t *testing.T) {
	for _, c := range []struct {
		name string
		user string
		tool string
		// setup は対象の記事を用意し、その ID と道具の引数を返す。
		setup func(env *testEnv) (id string, args map[string]any)
	}{
		{"save_draft draft content", writerB.ID, "cms_save_draft", func(env *testEnv) (string, map[string]any) {
			id := env.seed(article.Article{Title: "下書き", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusDraft})
			return id, map[string]any{"article_id": id, "content_markdown": "書き直した本文"}
		}},
		{"save_draft published content (proposal)", writerB.ID, "cms_save_draft", func(env *testEnv) (string, map[string]any) {
			id := env.seed(article.Article{Title: "公開中", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusPublished})
			return id, map[string]any{"article_id": id, "content_markdown": "書き直した本文"}
		}},
		{"save_draft settings only", writerB.ID, "cms_save_draft", func(env *testEnv) (string, map[string]any) {
			id := env.seed(article.Article{Title: "下書き", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusDraft})
			return id, map[string]any{"article_id": id, "slug": "changed"}
		}},
		{"submit_for_review", writerA.ID, "cms_submit_for_review", func(env *testEnv) (string, map[string]any) {
			id := env.seed(article.Article{Title: "下書き", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusDraft})
			return id, map[string]any{"article_id": id}
		}},
		{"approve_and_publish now", editor.ID, "cms_approve_and_publish", func(env *testEnv) (string, map[string]any) {
			id := env.seed(article.Article{Title: "校閲待ち", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusReview})
			return id, map[string]any{"article_id": id}
		}},
		{"approve_and_publish scheduled", editor.ID, "cms_approve_and_publish", func(env *testEnv) (string, map[string]any) {
			id := env.seed(article.Article{Title: "校閲待ち", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusReview})
			return id, map[string]any{"article_id": id, "publish_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
		}},
		{"create_translation on existing", writerB.ID, "cms_create_translation", func(env *testEnv) (string, map[string]any) {
			jaID, enID := seedTranslationPair(env)
			return enID, map[string]any{"source_article_id": jaID, "target_lang": "en"}
		}},
		{"sync_translation draft", writerB.ID, "cms_sync_translation", func(env *testEnv) (string, map[string]any) {
			_, enID := seedTranslationPair(env)
			mustExec(t, env.db, `UPDATE articles SET is_outdated = 1 WHERE id = ?`, enID)
			return enID, map[string]any{"article_id": enID}
		}},
		{"unpublish_article published", editor.ID, "cms_unpublish_article", func(env *testEnv) (string, map[string]any) {
			id := env.seed(article.Article{Title: "公開中", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusPublished})
			return id, map[string]any{"article_id": id}
		}},
		{"unpublish_article review by author", writerA.ID, "cms_unpublish_article", func(env *testEnv) (string, map[string]any) {
			id := env.seed(article.Article{Title: "校閲待ち", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusReview})
			return id, map[string]any{"article_id": id}
		}},
		{"delete_article own draft", writerA.ID, "cms_delete_article", func(env *testEnv) (string, map[string]any) {
			id := env.seed(article.Article{Title: "下書き", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusDraft})
			return id, map[string]any{"article_id": id}
		}},
		{"delete_article review by editor", editor.ID, "cms_delete_article", func(env *testEnv) (string, map[string]any) {
			id := env.seed(article.Article{Title: "校閲待ち", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusReview})
			return id, map[string]any{"article_id": id}
		}},
		{"sync_translation published with force", editor.ID, "cms_sync_translation", func(env *testEnv) (string, map[string]any) {
			_, enID := seedTranslationPair(env)
			mustExec(t, env.db, `UPDATE articles SET status = ?, published_at = ?, is_outdated = 1 WHERE id = ?`,
				article.StatusPublished, time.Now().Add(-time.Hour).UTC(), enID)
			return enID, map[string]any{"article_id": enID, "force": true}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeAI{}
			env := newTestEnv(t, Config{AI: f})
			// 読者に見える状態を変える道具も、オンにしたうえで編集中の印を確かめる。
			env.allowReaderActions(ReaderActions()...)
			id, args := c.setup(env)
			env.checkout(id, time.Now().Add(-time.Minute))
			before := env.article(id)

			expectContains(t, env.toolErr(c.user, c.tool, args), checkedOutMessage)
			if f.last.op != "" {
				t.Errorf("AI called while checked out (op=%q)", f.last.op)
			}
			after := env.article(id)
			if after.Status != before.Status || after.Title != before.Title || after.ContentMarkdown != before.ContentMarkdown ||
				after.Slug != before.Slug || !after.UpdatedAt.Equal(before.UpdatedAt) || !timePtrEqual(after.PublishedAt, before.PublishedAt) {
				t.Errorf("article changed while checked out:\nbefore %+v\nafter  %+v", before, after)
			}
			if p, err := LoadProposal(context.Background(), env.db, id); err != nil || p != nil {
				t.Errorf("proposal staged while checked out: %+v (%v)", p, err)
			}
			if by := lockedBy(t, env, id); by != "" {
				t.Errorf("lock left by %q", by)
			}

			// 印を外せば同じ呼び出しが通る。
			if err := article.NewService(env.db).ClearCheckout(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			if res := env.callTool(c.user, c.tool, args); res.IsError {
				t.Errorf("after clearing checkout: %s", res.Content[0].Text)
			}
		})
	}
}

// ロックを獲得するまでに PC で編集が始まったら（手元に読んだ記事には印が無くても）、印だけを読み直して断り、
// 獲得したロックは戻す。
func TestGuardWriteRechecksCheckoutAfterLock(t *testing.T) {
	env := newTestEnv(t, Config{})
	id := env.seed(article.Article{Title: "下書き", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusDraft})
	stale := env.article(id) // 印を付ける前に読んだ記事
	env.checkout(id, time.Now())
	user := &auth.User{ID: writerA.ID, Role: auth.RoleWriter}

	_, err := env.server.guardWrite(context.Background(), user, stale, checkEditable)
	var te *toolError
	if !errors.As(err, &te) {
		t.Fatalf("guardWrite err = %v, want toolError", err)
	}
	expectContains(t, err.Error(), checkedOutMessage)
	if by := lockedBy(t, env, id); by != "" {
		t.Errorf("lock left by %q", by)
	}

	// 24時間以上前の印は、読み直しでも編集中としない。
	env.checkout(id, time.Now().Add(-25*time.Hour))
	release, err := env.server.guardWrite(context.Background(), user, stale, checkEditable)
	if err != nil {
		t.Fatalf("guardWrite after stale checkout: %v", err)
	}
	if by := lockedBy(t, env, id); by != writerA.ID {
		t.Errorf("locked_by = %q, want %q", by, writerA.ID)
	}
	release(false)
	if by := lockedBy(t, env, id); by != "" {
		t.Errorf("lock left by %q after release", by)
	}
}

func timePtrEqual(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// 管理画面の無い公開サーバーでは、変更案を作る道具の説明も、開けない編集画面（confirm_url）ではなく PC の SORUS の
// 「届いた原稿」へ案内する。PC の SORUS では今までどおり confirm_url を伝えるよう案内する。
func TestProposalToolDescriptionsPointToManuscriptsOnPublicServer(t *testing.T) {
	descriptions := func(env *testEnv) map[string]string {
		t.Helper()
		var res struct {
			Tools []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(env.call(writerA.ID, "tools/list", nil), &res); err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, tl := range res.Tools {
			out[tl.Name] = tl.Description
		}
		return out
	}
	proposing := []string{"cms_save_draft", "cms_create_translation", "cms_sync_translation"}
	public := descriptions(newTestEnv(t, Config{PublicOnly: true}))
	pc := descriptions(newTestEnv(t, Config{}))
	for _, name := range proposing {
		if d := public[name]; !strings.Contains(d, "「届いた原稿」") || strings.Contains(d, "confirm_url") || strings.Contains(d, "編集画面") {
			t.Errorf("public server %s: %s", name, d)
		}
		if d := pc[name]; !strings.Contains(d, "confirm_url") || strings.Contains(d, "届いた原稿") {
			t.Errorf("PC %s: %s", name, d)
		}
	}
}

// ツール応答の文言は辞書（internal/i18n）から引き、要求の Accept-Language が英語なら英語で、それ以外は日本語で返す。
func TestToolErrorsFollowRequestLanguage(t *testing.T) {
	env := newTestEnv(t, Config{})
	args := map[string]any{"content_markdown": "x"}
	expectContains(t, env.toolErr(writerA.ID, "cms_save_draft", args), "新規作成では title が必須です")
	env.acceptLanguage = "en-US,en;q=0.9"
	expectContains(t, env.toolErr(writerA.ID, "cms_save_draft", args), "title is required")
	env.acceptLanguage = "ja,en;q=0.8"
	expectContains(t, env.toolErr(writerA.ID, "cms_save_draft", args), "新規作成では title が必須です")
}

// Accept-Language が英語の要求には、断る理由（状態・権限・PC での編集中・ロック）、文言に埋め込む語（状態の名前など）、
// 成功の案内、記事の診断の説明まで、日本語を混ぜずに英語で返す。
func TestToolResponsesAreEnglishForEnglishRequests(t *testing.T) {
	env := newTestEnv(t, Config{BaseURL: "https://lab.example.jp"})
	env.acceptLanguage = "en"
	noJapanese := func(what, s string) {
		t.Helper()
		for _, r := range s {
			if unicode.In(r, unicode.Hiragana, unicode.Katakana, unicode.Han) || (r >= 0x3000 && r <= 0x303f) || (r >= 0xff01 && r <= 0xff60) {
				t.Errorf("%s contains Japanese: %q", what, s)
				return
			}
		}
	}
	errEN := func(userID, name string, args map[string]any, want string) {
		t.Helper()
		got := env.toolErr(userID, name, args)
		expectContains(t, got, want)
		noJapanese(name+" error", got)
	}

	review := env.seed(article.Article{Title: "Review", ContentMarkdown: "body", AuthorID: writerA.ID, Status: article.StatusReview})
	errEN(writerA.ID, "cms_submit_for_review", map[string]any{"article_id": review}, "Only draft articles can be changed (current: review)")
	env.allowReaderActions("cms_approve_and_publish")
	errEN(writerA.ID, "cms_approve_and_publish", map[string]any{"article_id": review}, "You do not have permission to approve and publish articles.")
	var revs listRevisionsResult
	env.toolOK(writerA.ID, "cms_list_revisions", map[string]any{"article_id": review}, &revs)
	if revs.Message != "This article has no versions yet. To go back to a version, save the title and body fetched with cms_get_revision using cms_save_draft. A draft is saved as is; a published, scheduled or in-review article becomes a proposal (a person checks the differences on the editing screen and applies it). A person goes back by choosing “Apply to editor” in “Version history” (history_url) on the editing screen and then saving." {
		t.Errorf("revisions message = %q", revs.Message)
	}

	published := env.seed(article.Article{Title: "Published", ContentMarkdown: "body", AuthorID: writerA.ID, Status: article.StatusPublished})
	errEN(writerA.ID, "cms_save_draft", map[string]any{"article_id": published, "slug": "moved"}, "For published articles, you cannot change slug")

	draft := env.seed(article.Article{Title: "Draft", ContentMarkdown: "body", AuthorID: writerA.ID, Status: article.StatusDraft})
	env.checkout(draft, time.Now().Add(-time.Hour))
	// 名前（山田）は利用者のデータのため、そのまま埋め込む。
	expectContains(t, env.toolErr(writerB.ID, "cms_save_draft", map[string]any{"article_id": draft, "content_markdown": "x"}),
		"山田 is editing this article on their PC, so it cannot be changed until they finish.")

	var saved saveDraftResult
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"title": "New", "content_markdown": "body"}, &saved)
	if saved.Message != "Created the draft." {
		t.Errorf("save message = %q", saved.Message)
	}
	var proposed saveDraftResult
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": published, "content_markdown": "new body"}, &proposed)
	expectContains(t, proposed.Message, "The article is published, so neither the article nor what readers see has been changed yet.",
		"confirm_url", "Only editors and administrators can apply change proposals to published or scheduled articles.")
	noJapanese("proposal message", proposed.Message)

	var d diagnosisResult
	env.toolOK(writerA.ID, "cms_diagnose_article", map[string]any{"title": "t", "content_markdown": "# Title\n\n[missing](/articles/missing)"}, &d)
	if len(d.Issues) == 0 || len(d.Suggestions) != len(d.Issues) {
		t.Fatalf("diagnosis = %+v", d)
	}
	for i, issue := range d.Issues {
		noJapanese("issue "+issue.Code, issue.Message)
		noJapanese("suggestion for "+issue.Code, d.Suggestions[i])
	}
	expectContains(t, d.Issues[0].Message, "The body has an H1 heading.")
}
