package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sorus/internal/article"
)

// allowReaderActions は、管理者が「AI アプリに任せる操作」で names の道具をオンにした状態にする（ほかはオフ）。
func (e *testEnv) allowReaderActions(names ...string) {
	e.t.Helper()
	if err := SaveReaderActions(context.Background(), e.db, names); err != nil {
		e.t.Fatalf("SaveReaderActions: %v", err)
	}
}

// listedTools は userID のトークンで tools/list を呼び、返ったツールの名前を返す。
func (e *testEnv) listedTools(userID string) []string {
	e.t.Helper()
	var res struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(e.call(userID, "tools/list", nil), &res); err != nil {
		e.t.Fatal(err)
	}
	var names []string
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	return names
}

// 読者に見える状態を変える8つの道具は、既定ではどれもオフ: tools/list に出さず、呼ばれても実行せずに、管理画面で人が行う
// ことと、オンにする場所を案内する。管理者のトークンでも同じ。
func TestReaderActionsAreOffByDefault(t *testing.T) {
	site := &fakeSite{}
	var published, themeChanged atomic.Int32
	env := newTestEnv(t, Config{
		ThemesDir:      filepath.Join(t.TempDir(), "themes"),
		OnThemeChanged: func() { themeChanged.Add(1) },
		PublishSite: func(context.Context, bool, time.Duration) (PublishResult, error) {
			published.Add(1)
			return PublishResult{Status: "success"}, nil
		},
	}, func(_ *testEnv, cfg *Config) { site.config(cfg) })
	reviewID := env.seed(article.Article{Title: "校閲待ち", AuthorID: writerA.ID, Status: article.StatusReview})
	publishedID := env.seed(article.Article{Title: "公開中", ContentMarkdown: "元の本文", AuthorID: writerA.ID, Status: article.StatusPublished})
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": publishedID, "content_markdown": "変更案の本文"}, nil)

	want := []string{"cms_approve_and_publish", "cms_apply_proposal", "cms_unpublish_article", "cms_publish_site", "cms_update_site_structure",
		"cms_install_theme", "cms_activate_theme", "cms_uninstall_theme"}
	if got := ReaderActions(); !slices.Equal(got, want) {
		t.Fatalf("ReaderActions() = %v, want %v", got, want)
	}
	listed := env.listedTools(admin.ID)
	for _, name := range want {
		if slices.Contains(listed, name) {
			t.Errorf("tools/list offers %s while it is off", name)
		}
	}
	// 読者に見える状態を変えない道具はそのまま出す。
	for _, name := range []string{"cms_save_draft", "cms_submit_for_review", "cms_delete_article", "cms_list_themes", "cms_get_publish_status"} {
		if !slices.Contains(listed, name) {
			t.Errorf("tools/list lacks %s", name)
		}
	}

	calls := map[string]map[string]any{
		"cms_approve_and_publish":   {"article_id": reviewID},
		"cms_apply_proposal":        {"article_id": publishedID},
		"cms_unpublish_article":     {"article_id": publishedID},
		"cms_publish_site":          {"wait_seconds": 0},
		"cms_update_site_structure": {"front_sections": []any{}},
		"cms_install_theme":         {"zip_base64": "eA=="},
		"cms_activate_theme":        {"theme_id": "corporate"},
		"cms_uninstall_theme":       {"theme_id": "corporate"},
	}
	for _, name := range want {
		msg := env.toolErr(admin.ID, name, calls[name])
		expectContains(t, msg, name, "既定でオフ", "人が行ってください", "設定 → AI → 外部の AI アプリとつなぐ", "AI アプリに任せる操作")
	}
	if a := env.article(reviewID); a.Status != article.StatusReview {
		t.Errorf("approve ran while off: %s", a.Status)
	}
	if a := env.article(publishedID); a.Status != article.StatusPublished || a.ContentMarkdown != "元の本文" {
		t.Errorf("unpublish or apply ran while off: %+v", a)
	}
	if p, err := LoadProposal(context.Background(), env.db, publishedID); err != nil || p == nil {
		t.Errorf("proposal deleted while cms_apply_proposal was off: %+v, %v", p, err)
	}
	if published.Load() != 0 || site.updateCount() != 0 || themeChanged.Load() != 0 || len(env.changedIDs()) != 0 {
		t.Errorf("a reader-visible tool ran while off: publish=%d structure=%d theme=%d articles=%v",
			published.Load(), site.updateCount(), themeChanged.Load(), env.changedIDs())
	}
	if theme, err := env.server.storedThemeID(context.Background()); err != nil || theme == "corporate" {
		t.Errorf("theme after refused activation = %q, %v", theme, err)
	}
}

// 管理者が道具をオンにすると、再起動せずにすぐ tools/list に出て使える。オンにした道具だけが出て、役割の検査は今と同じ。
// オフに戻せば、すぐに一覧から消え、呼ばれても断る。
func TestReaderActionToggleAppliesImmediately(t *testing.T) {
	env := newTestEnv(t, Config{})
	id := env.seed(article.Article{Title: "校閲待ち", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusReview})

	env.allowReaderActions("cms_approve_and_publish")
	listed := env.listedTools(editor.ID)
	if !slices.Contains(listed, "cms_approve_and_publish") {
		t.Errorf("cms_approve_and_publish is not offered after turning it on: %v", listed)
	}
	for _, other := range []string{"cms_unpublish_article", "cms_publish_site", "cms_update_site_structure", "cms_activate_theme"} {
		if slices.Contains(listed, other) {
			t.Errorf("%s is offered although only cms_approve_and_publish is on", other)
		}
	}
	// 役割は今と同じ: 執筆者は承認・公開できない。編集者はできる。
	expectContains(t, env.toolErr(writerA.ID, "cms_approve_and_publish", map[string]any{"article_id": id}), "記事を承認・公開する権限がありません")
	if a := env.article(id); a.Status != article.StatusReview {
		t.Fatalf("writer published: %s", a.Status)
	}
	env.toolOK(editor.ID, "cms_approve_and_publish", map[string]any{"article_id": id}, nil)
	if a := env.article(id); a.Status != article.StatusPublished {
		t.Errorf("status after editor approval = %s", a.Status)
	}

	// オフに戻すと、同じサーバーのまま、すぐに断る。
	env.allowReaderActions()
	if slices.Contains(env.listedTools(editor.ID), "cms_approve_and_publish") {
		t.Error("cms_approve_and_publish is still offered after turning it off")
	}
	other := env.seed(article.Article{Title: "次の校閲待ち", AuthorID: writerA.ID, Status: article.StatusReview})
	expectContains(t, env.toolErr(editor.ID, "cms_approve_and_publish", map[string]any{"article_id": other}), "既定でオフ")
	if a := env.article(other); a.Status != article.StatusReview {
		t.Errorf("approve ran after turning it off: %s", a.Status)
	}

	// 読めない値や知らない道具の名前は、オフとして扱う。
	mustExec(t, env.db, `UPDATE settings SET value = '{broken' WHERE key = ?`, ReaderActionsKey)
	if on, err := LoadReaderActions(context.Background(), env.db); err != nil || len(on) != 0 {
		t.Errorf("broken setting = %v, %v", on, err)
	}
	if err := SaveReaderActions(context.Background(), env.db, []string{"cms_save_draft", "cms_publish_site"}); err != nil {
		t.Fatal(err)
	}
	if on, _ := LoadReaderActions(context.Background(), env.db); len(on) != 1 || !on["cms_publish_site"] {
		t.Errorf("saved actions = %v, want only cms_publish_site", on)
	}
}

// メニュー・トップページの変更（cms_update_site_structure）は、オンにしても管理画面と同じく管理者だけ。
func TestSiteStructureNeedsAdmin(t *testing.T) {
	site := &fakeSite{}
	env := newTestEnv(t, Config{}, func(_ *testEnv, cfg *Config) { site.config(cfg) })
	env.allowReaderActions("cms_update_site_structure")
	args := map[string]any{"site_menu": []map[string]any{{"type": "articles"}}}
	for _, u := range []string{writerA.ID, editor.ID} {
		expectContains(t, env.toolErr(u, "cms_update_site_structure", args), "サイト構成を変更する権限がありません（管理者のみ）")
	}
	if n := site.updateCount(); n != 0 {
		t.Fatalf("non-admin saved the site structure (%d updates)", n)
	}
	env.toolOK(admin.ID, "cms_update_site_structure", args, nil)
	if n := site.updateCount(); n != 1 {
		t.Errorf("admin updates = %d, want 1", n)
	}
}

// 下書きは、既存の下書きのタイトル・本文・抜粋も含めて、変更案にせずそのまま保存する。保存ごとに版を1つ記録し、
// 版のコメントにはどの AI 接続（API トークンの名前）が変えたかを残す。編集ロックは今どおり確かめる。
func TestSaveDraftSavesDraftsDirectly(t *testing.T) {
	env := newTestEnv(t, Config{})
	raw, _, err := IssueToken(context.Background(), env.db, writerA.ID, "Claude Desktop", nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	env.tokens[writerA.ID] = raw
	id := env.seed(article.Article{Title: "鈴木の下書き", ContentMarkdown: "前の本文", AuthorID: writerB.ID, Status: article.StatusDraft})

	var res saveDraftResult
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{
		"article_id": id, "title": "直したタイトル", "content_markdown": "直した本文", "excerpt": "直した抜粋",
	}, &res)
	a := env.article(id)
	if res.NeedsConfirmation || res.Proposal != nil || a.Title != "直したタイトル" || a.ContentMarkdown != "直した本文" || a.Excerpt != "直した抜粋" {
		t.Fatalf("draft update = %+v, article %+v", res, a)
	}
	if p, err := LoadProposal(context.Background(), env.db, id); err != nil || p != nil {
		t.Errorf("proposal for a draft = %+v, %v", p, err)
	}
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": id, "content_markdown": "もう一度直した本文"}, nil)
	// seed した下書きには版が無いため、最初の保存の前の状態も版に残す（AI 接続が書いたのではないため名前は添えない）。
	if got := revisionComments(t, env, id); !slices.Equal(got, []string{"AIアプリの保存前の自動保存", "下書き保存（MCP: Claude Desktop）", "下書き保存（MCP: Claude Desktop）"}) {
		t.Errorf("revisions = %v, want one per save with the connection name", got)
	}
	if a := env.article(id); a.ContentMarkdown != "もう一度直した本文" || a.AuthorID != writerB.ID {
		t.Errorf("after second save = %+v", a)
	}

	// 文章と親・並び順を一度に変えられる（下書きは案にしないため）。
	pageID := env.seed(article.Article{Title: "固定ページ", Kind: article.KindPage, AuthorID: writerA.ID, Status: article.StatusDraft})
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": pageID, "content_markdown": "ページ本文", "sort_order": 3}, nil)
	if p := env.article(pageID); p.ContentMarkdown != "ページ本文" || p.SortOrder != 3 {
		t.Errorf("page after content and sort_order save = %+v", p)
	}
}

// 公開中・予約中・校閲待ちの記事のタイトル・本文・抜粋の変更は、変更案として預かり、記事（読者の見え方）は変えない。
// 版も記録しない。案は同じ記事の前の案を置き換える。
func TestSaveDraftProposesForReaderVisibleArticles(t *testing.T) {
	env := newTestEnv(t, Config{})
	later := time.Now().Add(2 * time.Hour).UTC()
	ids := map[string]string{
		"published": env.seed(article.Article{Title: "公開中の記事", Slug: "live", ContentMarkdown: "公開中の本文", Excerpt: "公開中の抜粋", AuthorID: writerB.ID, Status: article.StatusPublished}),
		"scheduled": env.seed(article.Article{Title: "予約中の記事", ContentMarkdown: "予約中の本文", AuthorID: writerB.ID, Status: article.StatusPublished, PublishedAt: &later}),
		"review":    env.seed(article.Article{Title: "校閲待ちの記事", ContentMarkdown: "校閲待ちの本文", AuthorID: writerB.ID, Status: article.StatusReview}),
	}
	for state, id := range ids {
		before := env.article(id)
		var res saveDraftResult
		env.toolOK(writerA.ID, "cms_save_draft", map[string]any{
			"article_id": id, "title": "AI のタイトル", "content_markdown": "AI の本文", "excerpt": "AI の抜粋",
		}, &res)
		if !res.NeedsConfirmation || res.Proposal == nil || !slices.Equal(res.Proposal.ChangedFields, []string{"title", "content_markdown", "excerpt"}) {
			t.Errorf("%s: result = %+v", state, res)
			continue
		}
		expectContains(t, res.Message, "読者の見え方もまだ変えていません", "confirm_url")
		after := env.article(id)
		if after.Title != before.Title || after.ContentMarkdown != before.ContentMarkdown || after.Excerpt != before.Excerpt ||
			after.Status != before.Status || !after.UpdatedAt.Equal(before.UpdatedAt) || !timePtrEqual(after.PublishedAt, before.PublishedAt) {
			t.Errorf("%s: article changed by a proposal:\nbefore %+v\nafter  %+v", state, before, after)
		}
		p, err := LoadProposal(context.Background(), env.db, id)
		if err != nil || p == nil || p.Kind != ProposalEdit || p.Changes.ContentMarkdown == nil || *p.Changes.ContentMarkdown != "AI の本文" {
			t.Errorf("%s: proposal = %+v, %v", state, p, err)
		}
		if got := revisionComments(t, env, id); len(got) != 0 {
			t.Errorf("%s: revisions recorded for a proposal: %v", state, got)
		}
	}
	// 執筆者の案でも預かるが、公開中・予約中の案を反映できるのは編集者・管理者であることを伝える。
	var again saveDraftResult
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": ids["published"], "content_markdown": "AI の本文 2"}, &again)
	if !again.Proposal.ReplacedPrevious {
		t.Errorf("second proposal did not replace the first: %+v", again.Proposal)
	}
	expectContains(t, again.Message, "反映できるのは、編集者・管理者です")
	// 今の内容と同じなら案を作らない。
	var same saveDraftResult
	env.toolOK(editor.ID, "cms_save_draft", map[string]any{"article_id": ids["review"], "title": "校閲待ちの記事"}, &same)
	if same.NeedsConfirmation || same.Proposal != nil {
		t.Errorf("unchanged save made a proposal: %+v", same)
	}
}

// 公開中・予約中・校閲待ちの記事では、URL や置き場所が変わる項目（スラッグ・カテゴリ・親・種類・並び順など）は今どおり断り、
// 文章と一緒に送っても案を預からない。
func TestSaveDraftRefusesURLChangesOnReaderVisibleArticles(t *testing.T) {
	env := newTestEnv(t, Config{})
	id := env.seed(article.Article{Title: "公開中の記事", Slug: "live", ContentMarkdown: "公開中の本文", AuthorID: writerB.ID, Status: article.StatusPublished})
	for _, c := range []struct {
		args  map[string]any
		field string
	}{
		{map[string]any{"slug": "renamed"}, "slug"},
		{map[string]any{"slug": "renamed", "content_markdown": "AI の本文"}, "slug"},
		{map[string]any{"category": "research"}, "category"},
		{map[string]any{"kind": "page"}, "kind"},
		{map[string]any{"sort_order": 4, "title": "AI のタイトル"}, "sort_order"},
		{map[string]any{"lang": "en"}, "lang"},
	} {
		c.args["article_id"] = id
		expectContains(t, env.toolErr(editor.ID, "cms_save_draft", c.args), "公開中の記事では "+c.field, "変えられません")
	}
	if a := env.article(id); a.Slug != "live" || a.CategoryID != categoryDefault || a.Kind != article.KindPost || a.ContentMarkdown != "公開中の本文" {
		t.Errorf("article changed: %+v", a)
	}
	if p, err := LoadProposal(context.Background(), env.db, id); err != nil || p != nil {
		t.Errorf("proposal after refused saves = %+v, %v", p, err)
	}
	// 今と同じスラッグを添えるのは変更ではないため、文章は案になる。
	var res saveDraftResult
	env.toolOK(editor.ID, "cms_save_draft", map[string]any{"article_id": id, "slug": "live", "content_markdown": "AI の本文"}, &res)
	if !res.NeedsConfirmation {
		t.Errorf("same slug with content = %+v", res)
	}
	// ゴミ箱の記事は変えられない。
	trashed := env.seed(article.Article{Title: "ゴミ箱", AuthorID: writerA.ID, Status: article.StatusDeleted})
	expectContains(t, env.toolErr(writerA.ID, "cms_save_draft", map[string]any{"article_id": trashed, "title": "x"}), "ゴミ箱の記事は変更できません")
}

// 版のコメントの AI 接続の名前は、OAuth で許可した AI アプリならその名前（無ければクライアント ID）。
// 成功した書き込みは、ツール名・記事 ID・ユーザー・接続の名前だけを1行記録し、本文やトークンは残さない。
func TestWritesRecordConnectionName(t *testing.T) {
	var logs bytes.Buffer
	env := newTestEnv(t, Config{Logger: log.New(&logs, "", 0)})
	const raw = "oauth-access-token-for-test"
	mustExec(t, env.db, `INSERT INTO oauth_clients (client_id, client_name, redirect_uris) VALUES ('client-1', 'ChatGPT', '[]'), ('client-2', '', '[]')`)
	mustExec(t, env.db, `INSERT INTO oauth_tokens (id, token_hash, client_id, user_id, expires_at) VALUES ('t1', ?, 'client-1', ?, ?), ('t2', ?, 'client-2', ?, ?)`,
		HashToken(raw), writerA.ID, time.Now().Add(time.Hour).UTC(), HashToken(raw+"-2"), writerB.ID, time.Now().Add(time.Hour).UTC())
	env.tokens[writerA.ID], env.tokens[writerB.ID] = raw, raw+"-2"

	const secret = "SECRET-BODY-5d1e"
	var created saveDraftResult
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"title": "OAuth の下書き", "content_markdown": secret}, &created)
	env.toolOK(writerB.ID, "cms_save_draft", map[string]any{"article_id": created.Article.ID, "content_markdown": "直した本文"}, nil)
	if got := revisionComments(t, env, created.Article.ID); !slices.Equal(got, []string{"作成（MCP: ChatGPT）", "下書き保存（MCP: client-2）"}) {
		t.Errorf("revisions = %v", got)
	}
	out := logs.String()
	expectContains(t, out, `mcp: write tool=cms_save_draft article=`+created.Article.ID+` user="yamada" connection="ChatGPT"`,
		`connection="client-2"`)
	for _, leaked := range []string{secret, raw, "直した本文", "OAuth の下書き"} {
		if strings.Contains(out, leaked) {
			t.Errorf("log contains %q:\n%s", leaked, out)
		}
	}
	// 読み取りの道具と失敗した呼び出しは記録しない。
	logs.Reset()
	env.toolOK(writerA.ID, "cms_get_article", map[string]any{"article_id": created.Article.ID}, nil)
	env.toolErr(writerA.ID, "cms_save_draft", map[string]any{"article_id": "no-such-article", "title": "x"})
	if strings.Contains(logs.String(), "mcp: write") {
		t.Errorf("read or failed calls were logged:\n%s", logs.String())
	}
}

// newReaderActionTestEnv は、読者に見える状態を変える道具をすべてオンにした newTestEnv。既定ではオフの道具そのものの
// 動き（役割の検査・状態の検査・後処理）を確かめるテストで使う。
func newReaderActionTestEnv(t *testing.T, cfg Config, opts ...func(*testEnv, *Config)) *testEnv {
	t.Helper()
	all := func(env *testEnv, _ *Config) { env.allowReaderActions(ReaderActions()...) }
	return newTestEnv(t, cfg, append(opts, all)...)
}

// 公開サーバー（PublicOnly）では、通常モードで「AI アプリに任せる操作」をオンにした DB を使っても、読者に見える状態を変える道具は
// すべてオフのまま: API トークンでも OAuth でも、tools/list に出さず、呼ばれても実行しない（publicOnlyInstructions の約束）。
func TestPublicOnlyIgnoresStoredReaderActions(t *testing.T) {
	f := newOAuthFixture(t, Config{PublicOnly: true, BaseURL: "https://example.jp"})
	f.store.SetClock(time.Now)
	env := f.env
	env.allowReaderActions(ReaderActions()...)
	id := env.seed(article.Article{Title: "校閲待ち", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusReview})

	set, err := f.store.ExchangeCode(context.Background(), f.issueCode(t, admin.ID), f.client.ClientID, testRedirect, testVerifier)
	if err != nil {
		t.Fatal(err)
	}
	oauth := map[string]string{"Authorization": "Bearer " + set.AccessToken}
	rpc := func(headers map[string]string, method string, params any) rpcResponse {
		t.Helper()
		msg := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
		body, _ := json.Marshal(msg)
		r := env.post(admin.ID, string(body), headers)
		if r.Status != http.StatusOK {
			t.Fatalf("%s: status %d: %s", method, r.Status, r.Body)
		}
		return checkEnvelope(t, []byte(r.Body))
	}
	for _, conn := range []struct {
		name    string
		headers map[string]string
	}{{"API token", nil}, {"OAuth", oauth}} {
		var listed struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(rpc(conn.headers, "tools/list", map[string]any{}).Result, &listed); err != nil {
			t.Fatal(err)
		}
		for _, tl := range listed.Tools {
			if IsReaderAction(tl.Name) {
				t.Errorf("%s: tools/list offers %s on the public server", conn.name, tl.Name)
			}
		}
		var res toolResult
		if err := json.Unmarshal(rpc(conn.headers, "tools/call", map[string]any{"name": "cms_approve_and_publish",
			"arguments": map[string]any{"article_id": id}}).Result, &res); err != nil {
			t.Fatal(err)
		}
		if !res.IsError || len(res.Content) != 1 {
			t.Fatalf("%s: cms_approve_and_publish ran on the public server: %+v", conn.name, res)
		}
		expectContains(t, res.Content[0].Text, "公開サーバーでは AI アプリから使えません")
		if a := env.article(id); a.Status != article.StatusReview {
			t.Fatalf("%s: article was published on the public server: %s", conn.name, a.Status)
		}
	}
}
