package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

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
	if p.Kind != ProposalEdit || p.Changes.Title == nil || *p.Changes.Title != "AI が直した題" {
		t.Errorf("stored proposal = %+v", p)
	}

	// スラッグの変更は公開サーバーでも断る（URL が変わる事故を防ぐ）。
	if res := env.callTool(writerA.ID, "cms_save_draft", map[string]any{"article_id": id, "slug": "moved"}); !res.IsError {
		t.Errorf("slug change on published article was accepted: %s", res.StructuredContent)
	}
}

func TestPublicOnlyAcceptsFeaturedImageProposals(t *testing.T) {
	for _, state := range []article.Status{article.StatusReview, article.StatusScheduled, article.StatusPublished} {
		t.Run(string(state), func(t *testing.T) {
			media := newFakeMedia()
			env := newTestEnv(t, Config{PublicOnly: true, BaseURL: "https://example.jp"}, media.configure)
			const current, replacement = "/uploads/old.webp", "/uploads/known.webp"
			a := article.Article{Title: "確認する記事", AuthorID: writerB.ID, Status: state, FeaturedImage: current}
			if state == article.StatusScheduled {
				future := time.Now().Add(time.Hour).UTC()
				a.Status, a.PublishedAt = article.StatusPublished, &future
			}
			id := env.seed(a)
			var same saveDraftResult
			env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": id, "featured_image_url": "https://example.jp" + current}, &same)
			if same.NeedsConfirmation || same.Proposal != nil {
				t.Fatalf("equivalent URL made a proposal: %+v", same)
			}
			expectContains(t, env.toolErr(writerA.ID, "cms_save_draft", map[string]any{"article_id": id, "featured_image_url": "/uploads/missing.webp"}),
				"メディアライブラリの画像ではありません")
			for _, proposed := range []string{replacement, ""} {
				var out saveDraftResult
				env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": id, "featured_image_url": proposed}, &out)
				if !out.NeedsConfirmation || out.Proposal == nil || out.Proposal.ConfirmURL != "" || out.Article.Status != state ||
					!slices.Equal(out.Proposal.ChangedFields, []string{"featured_image_url"}) {
					t.Fatalf("result = %+v / %+v", out, out.Proposal)
				}
				p, err := LoadProposal(t.Context(), env.db, id)
				if err != nil || p == nil || p.Kind != ProposalEdit || p.Changes.FeaturedImage == nil || *p.Changes.FeaturedImage != proposed {
					t.Fatalf("proposal = %+v, %v", p, err)
				}
				if got := env.article(id).FeaturedImage; got != current {
					t.Errorf("featured image changed before confirmation: %q", got)
				}
			}
		})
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

func TestMCPProposalPreservesOtherPendingProposals(t *testing.T) {
	env := newTestEnv(t, Config{PublicOnly: true})
	id := env.seed(article.Article{Title: "公開記事", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusPublished})
	args := map[string]any{"article_id": id, "title": "新しい題"}
	for _, tc := range []struct{ name, by, channel string }{
		{"other MCP user", writerB.ID, "mcp"},
		{"same sync user", writerA.ID, "sync"},
		{"same legacy user", writerA.ID, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := map[string]any{"id": "pending", "article_id": id, "kind": ProposalEdit, "proposed_by": tc.by,
				"changes": map[string]string{"title": "確認待ち"}}
			if tc.channel != "" {
				data["channel"] = tc.channel
			}
			b, err := json.Marshal(data)
			if err != nil {
				t.Fatal(err)
			}
			key := ProposalKeyPrefix + id
			mustExec(t, env.db, `INSERT INTO settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, string(b))
			res := env.callTool(writerA.ID, "cms_save_draft", args)
			if !res.IsError {
				t.Fatal("expected proposal conflict")
			}
			expectContains(t, res.Content[0].Text, "確認待ちの変更案")
			var saved string
			if err := env.db.Get(&saved, "SELECT value FROM settings WHERE key = ?", key); err != nil || saved != string(b) {
				t.Fatalf("pending proposal changed: %q, %v", saved, err)
			}
		})
	}
}

// SaveProposalIn は同期と MCP で共通の変更案の保存規則: 案が無ければ置き、同じ人・同じ経路の前の案だけを置き換え、
// ほかの人・別の経路・経路の記録が無い旧版の案は置き換えずに ErrProposalPending を返す。AI アプリの案には経路 mcp を記録する。
func TestSaveProposalInReplacesOnlySameUserAndChannel(t *testing.T) {
	env := newTestEnv(t, Config{})
	id := env.seed(article.Article{Title: "公開中", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusPublished})
	current := func() *Proposal {
		t.Helper()
		p, err := LoadProposal(t.Context(), env.db, id)
		if err != nil || p == nil {
			t.Fatalf("proposal = %+v, %v", p, err)
		}
		return p
	}
	save := func(by, channel string) (*Proposal, bool, error) {
		t.Helper()
		tx, err := env.db.BeginTxx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		title := "案"
		p := &Proposal{ArticleID: id, Kind: ProposalEdit, ProposedBy: by, Channel: channel, Changes: ProposalChanges{Title: &title},
			CreatedAt: time.Now().UTC().Truncate(time.Second)}
		replaced, err := SaveProposalIn(t.Context(), tx, p)
		if err == nil {
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		return p, replaced, err
	}

	first, replaced, err := save(writerA.ID, ProposalChannelSync)
	if err != nil || replaced || first.ID == "" || first.CreatedAt.IsZero() || current().ID != first.ID {
		t.Fatalf("first save = %+v, %v, %v", first, replaced, err)
	}
	for _, c := range []struct{ by, channel string }{
		{writerA.ID, ProposalChannelMCP},
		{writerB.ID, ProposalChannelSync},
		{writerA.ID, ""},
	} {
		if _, _, err := save(c.by, c.channel); !errors.Is(err, ErrProposalPending) {
			t.Errorf("save by %s via %q = %v, want ErrProposalPending", c.by, c.channel, err)
		}
		if got := current().ID; got != first.ID {
			t.Errorf("save by %s via %q replaced the proposal: %q", c.by, c.channel, got)
		}
	}
	second, replaced, err := save(writerA.ID, ProposalChannelSync)
	if err != nil || !replaced || second.ID == first.ID || current().ID != second.ID {
		t.Errorf("same user and channel = %+v, %v, %v; want it to replace %q", second, replaced, err, first.ID)
	}

	// AI アプリから出した案は経路 mcp で記録され、同じ人がもう一度 AI アプリから出せば置き換わる。
	other := env.seed(article.Article{Title: "公開中2", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusPublished})
	var out saveDraftResult
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": other, "content_markdown": "AI の本文"}, &out)
	if p, err := LoadProposal(t.Context(), env.db, other); err != nil || p == nil || p.Channel != ProposalChannelMCP || p.ProposedBy != writerA.ID {
		t.Fatalf("MCP proposal = %+v, %v", p, err)
	}
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": other, "content_markdown": "AI の本文 2"}, &out)
	if out.Proposal == nil || !out.Proposal.ReplacedPrevious {
		t.Errorf("own MCP proposal not replaced: %+v", out.Proposal)
	}
}
