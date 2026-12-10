package server

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/mcp"
)

// 変更案を破棄できるかは、編集画面の1件の破棄・記事一覧のまとめての破棄・AI アプリ（MCP）の cms_discard_proposal の3つの入口で
// 同じ規則（mcp.CanDiscardProposal）にする。編集者・管理者はすべて、執筆者は自分が出した案（どの経路でも）と自分の下書き・
// 校閲待ちの記事の案だけ。ゴミ箱の記事の案は誰も破棄しない。
func TestProposalDiscardRuleIsSharedByAllEntryPoints(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	clients := map[string]*client{}
	tokens := map[string]string{}
	for _, u := range []testUser{studentA, chief, admin} {
		c := env.loggedIn(u)
		clients[u.ID] = c
		tokens[u.ID] = issueMCPToken(c, "rule-"+u.Username, "30")
	}

	cases := []struct {
		name     string
		actor    testUser
		author   testUser
		status   article.Status
		proposer testUser
		channel  string
		want     bool
	}{
		{"editor other proposal on published", chief, studentB, article.StatusPublished, studentB, mcp.ProposalChannelMCP, true},
		{"admin sync proposal on published", admin, studentB, article.StatusPublished, studentB, mcp.ProposalChannelSync, true},
		{"writer own mcp proposal on published", studentA, studentB, article.StatusPublished, studentA, mcp.ProposalChannelMCP, true},
		{"writer own sync proposal on published", studentA, studentB, article.StatusPublished, studentA, mcp.ProposalChannelSync, true},
		{"writer other proposal on own draft", studentA, studentA, article.StatusDraft, studentB, mcp.ProposalChannelMCP, true},
		{"writer other proposal on own review", studentA, studentA, article.StatusReview, studentB, mcp.ProposalChannelSync, true},
		{"writer other proposal on own published", studentA, studentA, article.StatusPublished, studentB, mcp.ProposalChannelMCP, false},
		{"writer other proposal on other draft", studentA, studentB, article.StatusDraft, studentB, mcp.ProposalChannelMCP, false},
		{"editor proposal on trashed article", chief, studentB, article.StatusDeleted, chief, mcp.ProposalChannelMCP, false},
		{"writer own proposal on trashed own draft", studentA, studentA, article.StatusDeleted, studentA, mcp.ProposalChannelMCP, false},
	}
	entries := []struct {
		name    string
		discard func(c *client, token, articleID, proposalID string) (ok bool, detail string)
	}{
		{"edit screen", func(c *client, _, id, pid string) (bool, string) {
			res := c.postForm("/admin/articles/"+id+"/proposal/discard", url.Values{"proposal_id": {pid}})
			return res.StatusCode == http.StatusSeeOther, strconv.Itoa(res.StatusCode)
		}},
		{"bulk", func(c *client, _, id, pid string) (bool, string) {
			res := c.postForm("/admin/proposals/discard-bulk", url.Values{"article_ids": {id}, "proposal_id_" + id: {pid}})
			return res.StatusCode == http.StatusSeeOther, strconv.Itoa(res.StatusCode)
		}},
		{"mcp", func(_ *client, token, id, pid string) (bool, string) {
			isErr, _, text := env.mcpTool(token, "cms_discard_proposal", map[string]any{"article_id": id, "proposal_id": pid})
			return !isErr, text
		}},
	}
	n := 0
	for _, tc := range cases {
		for _, e := range entries {
			t.Run(tc.name+"/"+e.name, func(t *testing.T) {
				n++
				id := seedArticle(t, env.db, article.Article{Title: "規則の確認", Slug: "rule-" + strconv.Itoa(n), ContentMarkdown: "本文",
					Status: tc.status, AuthorID: tc.author.ID})
				pid := "rule" + strconv.Itoa(n)
				seedProposalRow(t, env.db, mcp.Proposal{ID: pid, ArticleID: id, ProposedBy: tc.proposer.ID, Channel: tc.channel,
					CreatedAt: time.Now().UTC().Truncate(time.Second), Changes: mcp.ProposalChanges{Title: newTitle("案")}})

				ok, detail := e.discard(clients[tc.actor.ID], tokens[tc.actor.ID], id, pid)
				if ok != tc.want {
					t.Fatalf("discard allowed = %v, want %v (%s)", ok, tc.want, detail)
				}
				if gone := loadProposal(t, env.db, id) == nil; gone != tc.want {
					t.Fatalf("proposal removed = %v, want %v", gone, tc.want)
				}
				if a := env.mustGetArticle(id); a.Title != "規則の確認" || a.Status != tc.status {
					t.Fatalf("article changed by discard: %+v", a)
				}
			})
		}
	}
}

// まとめての破棄を JavaScript なしのフォームで断られたときは、一般的なエラーページではなく、元の一覧を状態コードと
// お知らせ（ProposalBulkError）付きで描き直す。非同期の要求には JSON のエラーを返す。どちらも1件も破棄しない。
// 一度に選べるのは1ページの行数（articlesPerPage）まで。
func TestProposalBulkDiscardErrorsRerenderList(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := env.loggedIn(studentA)
	own := seedArticle(t, env.db, article.Article{Title: "山田の下書き", Slug: "own-draft", ContentMarkdown: "本文", Status: article.StatusDraft, AuthorID: studentA.ID})
	other := seedArticle(t, env.db, article.Article{Title: "鈴木の公開記事", Slug: "other-pub", ContentMarkdown: "本文", Status: article.StatusPublished, AuthorID: studentB.ID})
	now := time.Now().UTC().Truncate(time.Second)
	seedProposalRow(t, env.db, mcp.Proposal{ID: "own1", ArticleID: own, ProposedBy: studentB.ID, CreatedAt: now, Changes: mcp.ProposalChanges{Title: newTitle("案1")}})
	seedProposalRow(t, env.db, mcp.Proposal{ID: "oth1", ArticleID: other, ProposedBy: studentB.ID, CreatedAt: now, Changes: mcp.ProposalChanges{Title: newTitle("案2")}})
	form := func(ids ...string) url.Values {
		v := url.Values{"return_status": {"draft"}}
		for _, id := range ids {
			v.Add("article_ids", id)
		}
		return v
	}

	// 権限の無い案を含む: 403 で一覧を描き直す。トーストは重ねない。
	res := writer.postForm("/admin/proposals/discard-bulk", form(own, other))
	expectStatus(t, res, http.StatusForbidden)
	expectContains(t, res.Body, `id="proposal-bulk-error"`, "破棄する権限のない変更案が含まれているため、破棄しませんでした。", `id="article-rows"`)
	expectNotContains(t, res.Body, `data-flash="破棄する権限`)

	// 置き換わった案: 409 で一覧を描き直す。
	stale := form(own)
	stale.Set("proposal_id_"+own, "old-id")
	res = writer.postForm("/admin/proposals/discard-bulk", stale)
	expectStatus(t, res, http.StatusConflict)
	expectContains(t, res.Body, `id="proposal-bulk-error"`, "やり直してください", `id="article-rows"`)

	// 非同期の要求には JSON のエラー。
	res = writer.postAPI("/admin/proposals/discard-bulk", "application/x-www-form-urlencoded", strings.NewReader(form(other).Encode()))
	expectStatus(t, res, http.StatusForbidden)
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("async error content type = %q, body %.300s", res.Header.Get("Content-Type"), res.Body)
	}
	expectNotContains(t, res.Body, `id="article-rows"`)

	// 1ページの行数を超える選択は 422。
	many := form()
	for i := 0; i <= articlesPerPage; i++ {
		many.Add("article_ids", "missing-"+strconv.Itoa(i))
	}
	res = writer.postForm("/admin/proposals/discard-bulk", many)
	expectStatus(t, res, http.StatusUnprocessableEntity)
	expectContains(t, res.Body, `id="proposal-bulk-error"`, "一度に破棄できる変更案は"+strconv.Itoa(articlesPerPage)+"件までです。")

	if loadProposal(t, env.db, own) == nil || loadProposal(t, env.db, other) == nil {
		t.Fatal("a refused bulk discard removed a proposal")
	}

	// 成功のお知らせも一覧の上にだけ出し、トーストは重ねない。
	loc := expectRedirect(t, writer.postForm("/admin/proposals/discard-bulk", form(own)),
		"/admin/articles?proposals=1&status=draft&flash=proposals_discarded_bulk&discarded=1")
	body := writer.get(loc).Body
	expectContains(t, body, `id="proposal-bulk-notice"`, "1件の変更案を破棄しました")
	expectNotContains(t, body, `data-flash="1件の変更案を破棄しました`)
}

// 執筆者が ?proposals=1 を開いたとき、表示中に自分で破棄できる案が無ければ選択の欄を出さず、誰が確かめるかを伝える。
// 一部だけ破棄できるときは、選べない行の理由を出す。「最初の変更案の差分を見る」は、自分で差分を確かめて反映・破棄できる
// （記事を保存できる）案を指す。
func TestProposalListWriterUX(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := env.loggedIn(studentA)
	now := time.Now().UTC().Truncate(time.Second)
	otherPub := seedArticle(t, env.db, article.Article{Title: "鈴木の公開記事", Slug: "ux-other-pub", ContentMarkdown: "本文", Status: article.StatusPublished, AuthorID: studentB.ID})
	seedProposalRow(t, env.db, mcp.Proposal{ID: "ux1", ArticleID: otherPub, ProposedBy: studentB.ID, CreatedAt: now, Changes: mcp.ProposalChanges{Title: newTitle("案")}})

	body := writer.get("/admin/articles?proposals=1&status=published").Body
	expectContains(t, body, `id="proposal-bulk-readonly-note"`, "表示中の変更案は、案を出した人か編集者・管理者が差分を確かめて反映・破棄します。")
	expectNotContains(t, body, `id="proposal-bulk-toolbar"`, `id="proposal-select-all"`, `name="article_ids"`, `id="proposal-bulk-review-one-link"`)

	// 自分が出した案（公開中の記事）は破棄できるが、差分の画面では反映・破棄できない（読むだけ）。ほかの人の案と並べると、
	// 選べない行の理由を出し、差分を見る入口は出さない。
	ownProp := seedArticle(t, env.db, article.Article{Title: "佐藤の公開記事", Slug: "ux-own-prop", ContentMarkdown: "本文", Status: article.StatusPublished, AuthorID: chief.ID})
	seedProposalRow(t, env.db, mcp.Proposal{ID: "ux2", ArticleID: ownProp, ProposedBy: studentA.ID, CreatedAt: now.Add(time.Minute), Changes: mcp.ProposalChanges{Title: newTitle("案")}})
	body = writer.get("/admin/articles?proposals=1&status=published").Body
	expectContains(t, body, `id="proposal-bulk-toolbar"`, `id="proposal-bulk-partial-note"`, `name="article_ids" value="`+ownProp+`"`,
		"破棄できる変更案をすべて選択")
	expectNotContains(t, body, `id="proposal-bulk-readonly-note"`, `id="proposal-bulk-review-one-link"`, `name="article_ids" value="`+otherPub+`"`)

	// 自分の下書きの案は編集画面で差分を確かめられるので、入口はその記事を指す。
	ownDraft := seedArticle(t, env.db, article.Article{Title: "山田の下書き", Slug: "ux-own-draft", ContentMarkdown: "本文", Status: article.StatusDraft, AuthorID: studentA.ID})
	otherDraft := seedArticle(t, env.db, article.Article{Title: "鈴木の下書き", Slug: "ux-other-draft", ContentMarkdown: "本文", Status: article.StatusDraft, AuthorID: studentB.ID})
	seedProposalRow(t, env.db, mcp.Proposal{ID: "ux3", ArticleID: otherDraft, ProposedBy: studentB.ID, CreatedAt: now.Add(3 * time.Minute), Changes: mcp.ProposalChanges{Title: newTitle("案")}})
	seedProposalRow(t, env.db, mcp.Proposal{ID: "ux4", ArticleID: ownDraft, ProposedBy: studentB.ID, CreatedAt: now.Add(2 * time.Minute), Changes: mcp.ProposalChanges{Title: newTitle("案")}})
	body = writer.get("/admin/articles?proposals=1&status=draft").Body
	expectContains(t, body, `id="proposal-bulk-review-one-link"`, `href="/admin/articles/`+ownDraft+`/edit#article-proposal" id="proposal-bulk-review-one-link"`)
	expectNotContains(t, body, `href="/admin/articles/`+otherDraft+`/edit#article-proposal" id="proposal-bulk-review-one-link"`)
}
