package mcp

import (
	"testing"
	"time"

	"sorus/internal/article"
)

// MCP からの状態の変更（校閲申請・承認・予約の承認・取り下げ）は、管理画面・同期 API と同じく記事の版（version）を1つ進める。
// 版を進めないと、その前に読んだ画面からの保存が、変わった状態を古い内容で上書きしてしまう。
func TestMCPStatusTransitionsIncrementVersion(t *testing.T) {
	env := newReaderActionTestEnv(t, Config{})
	step := func(name, id string, user testUser, tool string, args map[string]any) {
		t.Helper()
		before := env.article(id).Version
		env.toolOK(user.ID, tool, args, nil)
		if got := env.article(id).Version; got != before+1 {
			t.Errorf("%s: version %d -> %d, want +1", name, before, got)
		}
	}

	id := env.seed(article.Article{Title: "下書き", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusDraft})
	step("submit_for_review", id, writerA, "cms_submit_for_review", map[string]any{"article_id": id})
	step("approve_and_publish", id, editor, "cms_approve_and_publish", map[string]any{"article_id": id})
	step("unpublish_article", id, editor, "cms_unpublish_article", map[string]any{"article_id": id})

	scheduled := env.seed(article.Article{Title: "予約", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusReview})
	step("approve_and_publish scheduled", scheduled, editor, "cms_approve_and_publish",
		map[string]any{"article_id": scheduled, "publish_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
}
