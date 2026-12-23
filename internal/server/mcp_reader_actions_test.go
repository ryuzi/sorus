package server

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/mcp"
)

var readerActionCheckbox = regexp.MustCompile(`<input type="checkbox" name="action" value="(cms_[a-z_]+)"( checked)?`)

// readerActionBoxes は「AI アプリに任せる操作」のチェックボックスを、画面の順に「道具名」と「オンかどうか」で返す。
func readerActionBoxes(body string) (names []string, checked []string) {
	for _, m := range readerActionCheckbox.FindAllStringSubmatch(body, -1) {
		names = append(names, m[1])
		if m[2] != "" {
			checked = append(checked, m[1])
		}
	}
	return names, checked
}

// mcpToolNames は token で tools/list を呼び、AI アプリに見えるツールの名前を返す。
func (e *testEnv) mcpToolNames(token string) []string {
	e.t.Helper()
	_, out := e.mcpCall(token, "tools/list", map[string]any{})
	res, _ := out["result"].(map[string]any)
	tools, _ := res["tools"].([]any)
	var names []string
	for _, tl := range tools {
		names = append(names, fmt.Sprint(tl.(map[string]any)["name"]))
	}
	return names
}

// 管理者は「設定 → AI → 外部の AI アプリとつなぐ」で、読者に見える状態を変える7つの操作を1つずつ AI アプリに任せられる。
// 既定ではすべてオフ。保存は再起動なしで MCP のツール一覧と実行に効く。管理者以外には出さず、保存もできない。
func TestMCPReaderActionsSettings(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{}, nil)
	adminC := env.loggedIn(admin)
	token := issueMCPToken(adminC, "管理者の Claude", "30")

	res := adminC.get("/admin/settings/mcp")
	expectStatus(t, res, http.StatusOK)
	names, checked := readerActionBoxes(res.Body)
	if !slices.Equal(names, mcp.ReaderActions()) || len(checked) != 0 {
		t.Fatalf("checkboxes = %v (checked %v), want all of %v unchecked", names, checked, mcp.ReaderActions())
	}
	expectContains(t, res.Body, `id="mcp-actions"`, `action="/admin/settings/mcp/actions"`, "AI アプリに任せる操作",
		"校閲待ちの記事を公開・予約する", "メニューとトップページを変える",
		`aria-describedby="mcp-action-cms_publish_site-risk"`)
	// 公開サーバー未接続の PC では、同じ PC への接続案内とトークン発行を先に置く。
	intro := strings.Index(res.Body, `id="mcp-connect-local"`)
	issue := strings.Index(res.Body, `id="token-form"`)
	actions := strings.Index(res.Body, `id="mcp-actions"`)
	if intro < 0 || issue <= intro || actions <= issue {
		t.Errorf("want local connection before issue form before reader actions, got %d, %d, %d", intro, issue, actions)
	}
	listed := env.mcpToolNames(token)
	for _, name := range mcp.ReaderActions() {
		if slices.Contains(listed, name) {
			t.Errorf("tools/list offers %s by default", name)
		}
	}
	if isErr, _, text := env.mcpTool(token, "cms_publish_site", map[string]any{"wait_seconds": 0}); !isErr || !strings.Contains(text, "既定でオフ") {
		t.Errorf("cms_publish_site by default = %v %s", isErr, text)
	}

	// オンにして保存すると、画面に戻って保存したことを伝え、すぐに AI アプリのツール一覧に出る。
	res = adminC.postForm(MCPReaderActionsPath, url.Values{"action": {"cms_publish_site", "cms_update_site_structure", "cms_unknown_tool"}})
	expectStatus(t, res, http.StatusSeeOther)
	if loc := res.Header.Get("Location"); loc != "/admin/settings/mcp?flash=mcp_actions_saved#mcp-actions" {
		t.Errorf("redirect = %q", loc)
	}
	res = adminC.get("/admin/settings/mcp?flash=mcp_actions_saved")
	expectContains(t, res.Body, flashAttr("AI アプリに任せる操作を保存しました"))
	if _, checked := readerActionBoxes(res.Body); !slices.Equal(checked, []string{"cms_publish_site", "cms_update_site_structure"}) {
		t.Errorf("checked after save = %v", checked)
	}
	listed = env.mcpToolNames(token)
	for _, name := range mcp.ReaderActions() {
		want := name == "cms_publish_site" || name == "cms_update_site_structure"
		if slices.Contains(listed, name) != want {
			t.Errorf("tools/list offers %s = %v, want %v", name, !want, want)
		}
	}

	// 管理者以外には出さず、保存もできない。
	chiefC := env.loggedIn(chief)
	res = chiefC.get("/admin/settings/mcp")
	expectStatus(t, res, http.StatusOK)
	expectNotContains(t, res.Body, `id="mcp-actions"`, `name="action"`)
	expectStatus(t, chiefC.postForm(MCPReaderActionsPath, url.Values{"action": {"cms_approve_and_publish"}}), http.StatusForbidden)
	expectStatus(t, env.loggedIn(studentA).postForm(MCPReaderActionsPath, url.Values{}), http.StatusForbidden)
	// CSRF トークンの無い送信は受け付けない。
	expectStatus(t, adminC.postRaw(MCPReaderActionsPath, url.Values{"action": {"cms_approve_and_publish"}}), http.StatusForbidden)
	if on, err := mcp.LoadReaderActions(t.Context(), env.db); err != nil || len(on) != 2 || on["cms_approve_and_publish"] {
		t.Errorf("stored actions = %v, %v", on, err)
	}

	// すべて外して保存すると、すぐに一覧から消え、呼ばれても断る。
	expectStatus(t, adminC.postForm(MCPReaderActionsPath, url.Values{}), http.StatusSeeOther)
	listed = env.mcpToolNames(token)
	for _, name := range mcp.ReaderActions() {
		if slices.Contains(listed, name) {
			t.Errorf("tools/list offers %s after turning everything off", name)
		}
	}
	if isErr, _, _ := env.mcpTool(token, "cms_publish_site", map[string]any{"wait_seconds": 0}); !isErr {
		t.Error("cms_publish_site ran after turning it off")
	}
}

// 画面に出す操作の名前と危険の説明は、道具ごとに日本語・英語の両方を用意する（T2 で道具を足すときも同じ）。
func TestMCPReaderActionLabelsExistInBothLanguages(t *testing.T) {
	t.Parallel()
	for _, name := range mcp.ReaderActions() {
		for _, key := range []string{"mcp_action_" + name, "mcp_action_" + name + "_risk"} {
			ja, en := i18n.Translate("ja", key), i18n.Translate("en", key)
			if !i18n.Has(key) || ja == key || en == ja {
				t.Errorf("%s: ja %q en %q", key, ja, en)
			}
		}
	}
}

// AI アプリから公開中の記事の本文を変えても、変更案として預かるだけで、公開ページは変わらない。
// 下書きの変更はそのまま保存し、版のコメントに API トークンの名前を残す。
func TestMCPEditsKeepPublicPageAndNameTheConnection(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{}, nil)
	env.insertPublished("live-1", "公開中の記事", "live-article")
	token := issueMCPToken(env.loggedIn(studentA), "研究室の Claude", "30")

	isErr, res, text := env.mcpTool(token, "cms_save_draft", map[string]any{"article_id": "live-1", "content_markdown": "AI が書き換えた本文"})
	if isErr || res["needs_confirmation"] != true {
		t.Fatalf("cms_save_draft on a published article = %v %s", isErr, text)
	}
	expectContains(t, text, "読者の見え方もまだ変えていません")
	page := env.newClient().get("/articles/live-article")
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page.Body, "公開中の記事", "本文")
	expectNotContains(t, page.Body, "AI が書き換えた本文")
	if a := env.mustGetArticle("live-1"); a.ContentMarkdown != "本文" {
		t.Errorf("published article body = %q", a.ContentMarkdown)
	}
	if p := loadProposal(t, env.db, "live-1"); p == nil || p.Changes.ContentMarkdown == nil {
		t.Errorf("proposal = %+v", p)
	}
	// スラッグ（URL）は変えられない。
	if isErr, _, text := env.mcpTool(token, "cms_save_draft", map[string]any{"article_id": "live-1", "slug": "moved"}); !isErr ||
		!strings.Contains(text, "公開中の記事では slug を変えられません") {
		t.Errorf("slug change on a published article = %v %s", isErr, text)
	}
	expectStatus(t, env.newClient().get("/articles/live-article"), http.StatusOK)

	id := env.loggedIn(studentB).createArticle("鈴木の下書き", "元の本文")
	if isErr, res, text := env.mcpTool(token, "cms_save_draft", map[string]any{"article_id": id, "content_markdown": "AI が直した本文"}); isErr ||
		res["needs_confirmation"] == true {
		t.Fatalf("cms_save_draft on a draft = %v %s", isErr, text)
	}
	if a := env.mustGetArticle(id); a.ContentMarkdown != "AI が直した本文" || a.AuthorID != studentB.ID {
		t.Errorf("draft after MCP save = %+v", a)
	}
	comments := env.revisionComments(id)
	if len(comments) == 0 || comments[len(comments)-1] != "下書き保存（MCP: 研究室の Claude）" {
		t.Errorf("revision comments = %v", comments)
	}
}

// allowMCPReaderActions は、管理者が「AI アプリに任せる操作」で names の道具をオンにした状態にする（ほかはオフ）。
// 既定ではオフの道具そのものの動きを確かめるテストで使う。
func (e *testEnv) allowMCPReaderActions(names ...string) {
	e.t.Helper()
	if err := mcp.SaveReaderActions(e.t.Context(), e.db, names); err != nil {
		e.t.Fatal(err)
	}
}

// 公開サイトの設定を変えられない招待の PC では、テーマとサイト構成を変える操作は使えないため、「AI アプリに任せる操作」にも出さず、直接の
// 保存も断る。前に選んだ結果は残り、設定を変えられるようになれば元どおり使える。
func TestMCPReaderActionsFollowTheInvitation(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	adm := env.local.loggedIn(admin)
	site := []string{"cms_update_site_structure", "cms_install_theme", "cms_activate_theme", "cms_uninstall_theme"}
	names, _ := readerActionBoxes(adm.get(MCPSettingsPath).Body)
	if !slices.Equal(names, mcp.ReaderActions()) {
		t.Fatalf("checkboxes of an admin invitation = %v", names)
	}
	expectStatus(t, adm.postForm(MCPReaderActionsPath, url.Values{"action": {"cms_update_site_structure", "cms_unpublish_article"}}), http.StatusSeeOther)

	env.configure("hanako", auth.RoleEditor)
	names, checked := readerActionBoxes(adm.get(MCPSettingsPath).Body)
	want := slices.DeleteFunc(mcp.ReaderActions(), func(name string) bool { return slices.Contains(site, name) })
	if !slices.Equal(names, want) || !slices.Equal(checked, []string{"cms_unpublish_article"}) {
		t.Errorf("checkboxes = %v (checked %v), want %v", names, checked, want)
	}
	for _, name := range site {
		res := adm.postForm(MCPReaderActionsPath, url.Values{"action": {name}})
		expectStatus(t, res, http.StatusForbidden)
		expectContains(t, res.Body, i18n.Translate("ja", "site_settings_read_only"))
	}
	expectStatus(t, adm.postForm(MCPReaderActionsPath, url.Values{"action": {"cms_apply_proposal"}}), http.StatusSeeOther)

	env.configure("root", auth.RoleAdmin)
	if _, checked = readerActionBoxes(adm.get(MCPSettingsPath).Body); !slices.Equal(checked, []string{"cms_apply_proposal", "cms_update_site_structure"}) {
		t.Errorf("checked with an admin invitation again = %v", checked)
	}
}
