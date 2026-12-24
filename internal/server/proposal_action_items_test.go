package server

import (
	"path/filepath"
	"testing"
)

// AI アプリ（MCP）の cms_get_action_items のサイト反映待ち（publish_pending）は、ダッシュボードの「まだサイトに反映していない
// 変更があります」と同じ判定（publishAttention。Config.PublishPending に mcpPublishPending を渡す）で、管理者にだけ返す。
func TestProposalInboxActionItemsPublishPendingMatchesDashboard(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{Desktop: true}, nil)
	c := env.loggedIn(admin)
	adminToken := issueMCPToken(c, "action-items-admin", "30")
	editorToken := issueMCPToken(env.loggedIn(chief), "action-items-editor", "30")
	type actionItems struct {
		PublishPending   bool `json:"publish_pending"`
		TotalActionItems int  `json:"total_action_items"`
	}
	get := func(token string) actionItems {
		t.Helper()
		var out actionItems
		if isErr, text := env.mcpToolJSON(token, "cms_get_action_items", map[string]any{}, &out); isErr {
			t.Fatalf("cms_get_action_items: %s", text)
		}
		return out
	}
	const pendingNote = "まだサイトに反映していない変更があります"

	// 公開先が無いうちは、ダッシュボードも未反映の変更を出さない（公開先の案内だけ）。
	if got := get(adminToken); got.PublishPending {
		t.Fatalf("publish_pending without destination = %+v", got)
	}
	saveFolderDestination(t, c, filepath.Join(t.TempDir(), "out"))
	if out := c.reflectAndWait(); !out.OK {
		t.Fatalf("initial reflect failed: %s", out.Error)
	}
	expectNotContains(t, c.get("/admin/publish/panel").Body, pendingNote)
	if got := get(adminToken); got.PublishPending {
		t.Fatalf("publish_pending right after reflect = %+v", got)
	}

	publishedArticle(t, env, "未反映の記事", "pending-action-item")
	expectContains(t, c.get("/admin/publish/panel").Body, pendingNote)
	got := get(adminToken)
	if !got.PublishPending || got.TotalActionItems != 1 {
		t.Fatalf("admin action items with unreflected change = %+v", got)
	}
	// ダッシュボードと同じく、管理者以外には返さない。
	if got := get(editorToken); got.PublishPending || got.TotalActionItems != 0 {
		t.Fatalf("editor action items = %+v", got)
	}

	if out := c.reflectAndWait(); !out.OK {
		t.Fatalf("reflect failed: %s", out.Error)
	}
	expectNotContains(t, c.get("/admin/publish/panel").Body, pendingNote)
	if got := get(adminToken); got.PublishPending {
		t.Fatalf("publish_pending after reflect = %+v", got)
	}
}
