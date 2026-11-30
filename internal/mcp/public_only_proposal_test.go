package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// 公開サーバー（管理画面の無い PublicOnly）でも、AI アプリは公開中の記事に変更案を出せる。記事も読者の見え方も変わらず、
// 案は PC の SORUS が同期 API の fetch_pending（proposals）で受け取って確かめる（ai-editing.md E3・AI-T3）。
// スラッグなど URL が変わる項目は公開サーバーでも今どおり断る。案には AI 接続の名前を残す。
func TestPublicOnlyAcceptsProposalForPublishedArticle(t *testing.T) {
	env := newTestEnv(t, Config{PublicOnly: true, BaseURL: "https://example.jp"})
	id := env.seed(article.Article{Title: "公開中の記事", Slug: "live", ContentMarkdown: "公開中の本文", AuthorID: writerA.ID,
		Status: article.StatusPublished})

	res := env.callTool(writerA.ID, "cms_save_draft", map[string]any{"article_id": id, "title": "AI が直した題",
		"content_markdown": "AI が直した本文"})
	if res.IsError {
		t.Fatalf("propose on published article: %s", res.Content[0].Text)
	}
	var out saveDraftResult
	if err := json.Unmarshal(res.StructuredContent, &out); err != nil {
		t.Fatal(err)
	}
	if !out.NeedsConfirmation || out.Proposal == nil || out.Proposal.ConfirmURL != "" {
		t.Fatalf("result = %+v", out)
	}
	expectContains(t, out.Message, "PC の SORUS の「届いた原稿」")

	a, err := env.server.articles.GetByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if a.Title != "公開中の記事" || a.ContentMarkdown != "公開中の本文" || a.Status != article.StatusPublished {
		t.Errorf("published article changed before review: %+v", a)
	}
	p, err := LoadProposal(context.Background(), env.db, id)
	if err != nil || p == nil {
		t.Fatalf("proposal = %+v, %v", p, err)
	}
	if p.Kind != ProposalEdit || p.Changes.Title == nil || *p.Changes.Title != "AI が直した題" || p.Remote || p.ProposedByName != "" {
		t.Errorf("stored proposal = %+v", p)
	}

	// スラッグの変更は公開サーバーでも断る（URL が変わる事故を防ぐ）。
	if res := env.callTool(writerA.ID, "cms_save_draft", map[string]any{"article_id": id, "slug": "moved"}); !res.IsError {
		t.Errorf("slug change on published article was accepted: %s", res.StructuredContent)
	}
}

// 変更案には、案を出した AI 接続の名前（API トークンの名前・OAuth で許可したアプリの名前）を残す。
func TestProposalRecordsConnectionName(t *testing.T) {
	env := newTestEnv(t, Config{})
	id := env.seed(article.Article{Title: "校閲待ち", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusReview})
	user := &auth.User{ID: writerA.ID, Role: auth.RoleWriter}
	title := "新しい題"
	summary, err := env.server.stageProposal(withConnection(context.Background(), "Claude（山田）"), user,
		&article.Article{ID: id}, ProposalEdit, nil, ProposalChanges{Title: &title})
	if err != nil || summary == nil {
		t.Fatalf("stageProposal = %+v, %v", summary, err)
	}
	p, err := LoadProposal(context.Background(), env.db, id)
	if err != nil || p == nil || p.Connection != "Claude（山田）" {
		t.Fatalf("proposal = %+v, %v", p, err)
	}
}
