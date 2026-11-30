package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
)

// 公開サーバーに届いた変更案を PC で扱う流れ（独立レビューの指摘 1・2・10・11・12・13・15・18・21・22・23）。
// 一覧を開く GET は読むだけで、案の写し・置き換え・破棄は CSRF で守った POST（ダッシュボードの読み直し
// POST /admin/remote/pending、「差分を見て反映」の POST）だけが行う。

// refreshProposals はダッシュボードと同じく POST /admin/remote/pending で公開サーバーの案を読み直し、proposals_changed を返す。
func refreshProposals(t *testing.T, c *client) bool {
	t.Helper()
	var out struct {
		ProposalsChanged bool `json:"proposals_changed"`
	}
	expectStatus(t, c.postJSON("/admin/remote/pending", nil, &out), http.StatusOK)
	return out.ProposalsChanged
}

// remoteBase は公開サーバーの記事 id の今の更新日時を、差分の画面が送る base_updated_at の形にする。
func remoteBase(e *remoteEnv, id string) string {
	return e.remote.getArticle(id).UpdatedAt.UTC().Format(time.RFC3339Nano)
}

func appliedMark(t *testing.T, e *remoteEnv, id string) string {
	t.Helper()
	v, err := e.local.server.remoteProposalApplied(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// 一覧の GET（届いた原稿・ダッシュボードの一覧・ダッシュボード）は読むだけで、PC の新しい案も公開サーバーの古い案も残す。
// 写すのも置き換えるのも CSRF トークン付きの POST だけで、トークンの無い POST は断る。
func TestRemoteProposalGETKeepsBothSides(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	newLivePair(t, e, "live-1", "公開中の記事", "本文")
	newLivePair(t, e, "live-2", "もう1つの記事", "本文")
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: "rp-old", ArticleID: "live-1", ProposedBy: studentA.ID,
		CreatedAt: time.Now().UTC().Add(-time.Hour), Changes: mcp.ProposalChanges{Title: newTitle("公開サーバーの古い題")}})
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: proposalB, ArticleID: "live-2", ProposedBy: studentA.ID,
		CreatedAt: time.Now().UTC(), Changes: mcp.ProposalChanges{Title: newTitle("公開サーバーの題")}})
	local := pcAgentProposal(t, e, "live-1", "PC の新しい題")

	for i := 0; i < 2; i++ {
		expectStatus(t, ed.get("/admin/manuscripts"), http.StatusOK)
		expectStatus(t, ed.getJSON("/admin/remote/pending", nil), http.StatusOK)
		expectStatus(t, ed.get("/admin"), http.StatusOK)
	}
	if !e.remote.hasProposal("live-1") {
		t.Fatal("a GET dismissed the publish server proposal")
	}
	if p := loadProposal(t, e.local.db, "live-1"); p == nil || p.ID != local {
		t.Fatalf("a GET replaced the PC proposal: %+v", p)
	}
	if p := loadProposal(t, e.local.db, "live-2"); p != nil {
		t.Fatalf("a GET copied a proposal: %+v", p)
	}

	// CSRF トークンの無い POST は何もしない。
	expectStatus(t, ed.postRaw("/admin/remote/pending", url.Values{}), http.StatusForbidden)
	if !e.remote.hasProposal("live-1") || loadProposal(t, e.local.db, "live-2") != nil {
		t.Fatal("a POST without a CSRF token changed proposals")
	}

	if !refreshProposals(t, ed) {
		t.Error("refresh did not report a change")
	}
	if e.remote.hasProposal("live-1") {
		t.Error("older publish server proposal was not dismissed by the refresh")
	}
	if p := loadProposal(t, e.local.db, "live-1"); p == nil || p.ID != local {
		t.Errorf("refresh replaced the newer PC proposal: %+v", p)
	}
	if p := loadProposal(t, e.local.db, "live-2"); p == nil || p.ID != proposalB || !p.Remote {
		t.Errorf("refresh did not copy the proposal: %+v", p)
	}
}

// 同じ秒の中で、公開サーバー → PC の順に案を出したら、新しい PC の案を残す（秒未満も比べる）。
func TestRemoteProposalSubSecondOrdering(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	newLivePair(t, e, "live-1", "公開中の記事", "本文")
	at := time.Now().UTC()
	if at.Nanosecond() < int(time.Millisecond) {
		at = at.Add(time.Millisecond)
	}
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: "rp-1", ArticleID: "live-1", ProposedBy: studentA.ID, CreatedAt: at,
		Changes: mcp.ProposalChanges{Title: newTitle("公開サーバーの題")}})
	local := pcAgentProposal(t, e, "live-1", "PC の題")
	if p := loadProposal(t, e.local.db, "live-1"); p == nil || !p.CreatedAt.After(at) {
		t.Fatalf("PC proposal is not ordered after the publish server proposal: %+v (server %v)", p, at)
	}
	refreshProposals(t, ed)
	if p := loadProposal(t, e.local.db, "live-1"); p == nil || p.ID != local || p.Remote {
		t.Errorf("newer PC proposal replaced by an older copy: %+v", p)
	}
	if e.remote.hasProposal("live-1") {
		t.Error("older publish server proposal kept")
	}
}

// PC で写した案を反映して保存したとき、公開サーバーの案は、公開サーバーがその記事を受け取った後にだけ消える。送れなければ
// （つながらない）案は公開サーバーに残り、公開中の記事も変わらない。PC はその案を写し直さず、次にその記事を送れたときに消す。
// 版のメモには AI 接続の名前を残し、保存した人は反映した人にする。
func TestRemoteProposalSaveKeepsServerProposalUntilPushed(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "一\n二")
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: proposalA, ArticleID: id, ProposedBy: studentA.ID, Connection: "Claude（山田）",
		CreatedAt: time.Now().UTC(), Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})
	refreshProposals(t, ed)
	_, pid, base := openProposal(t, ed, id)

	cfg := e.local.server.loadRemoteConfig()
	broken := cfg
	broken.URL = "http://127.0.0.1:1"
	if err := e.local.server.saveRemoteConfig(broken); err != nil {
		t.Fatal(err)
	}
	a := e.local.mustGetArticle(id)
	expectRedirect(t, ed.postForm("/admin/articles/"+id, proposalForm(a, "AI の題", "一\n二", pid, base, actionSave)),
		"/admin/articles/"+id+"/edit?flash=remote_publish_failed")
	if got := e.local.mustGetArticle(id); got.Title != "AI の題" {
		t.Fatalf("local article not saved: %+v", got)
	}
	if !e.remote.hasProposal(id) || e.remote.getArticle(id).Title != "公開中の記事" {
		t.Fatalf("publish server proposal discarded without the article (proposal %v, title %q)",
			e.remote.hasProposal(id), e.remote.getArticle(id).Title)
	}
	if got := appliedMark(t, e, id); got != proposalA {
		t.Fatalf("applied mark = %q", got)
	}
	if done, _ := e.local.server.remoteProposalDone(context.Background(), id); done != "" {
		t.Errorf("discard mark set: %q", done)
	}

	// つながっても、一覧を読み直しただけでは消さず（記事を送っていない）、写し直しもしない。
	if err := e.local.server.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	refreshProposals(t, ed)
	if !e.remote.hasProposal(id) || loadProposal(t, e.local.db, id) != nil {
		t.Fatalf("after refresh: remote %v local %+v", e.remote.hasProposal(id), loadProposal(t, e.local.db, id))
	}
	expectNotContains(t, ed.get("/admin/manuscripts").Body, `id="manuscript-proposals"`)

	// もう一度保存すると、記事を送り、公開サーバーは受け取った記事と同じロックの中で案を消す。
	a = e.local.mustGetArticle(id)
	expectRedirect(t, ed.postForm("/admin/articles/"+id, proposalForm(a, "AI の題", "一\n二", "", "", actionSave)),
		"/admin/articles/"+id+"/edit?flash=remote_published")
	if ra := e.remote.getArticle(id); ra.Title != "AI の題" || e.remote.hasProposal(id) {
		t.Errorf("after retry: remote title %q, proposal %v", ra.Title, e.remote.hasProposal(id))
	}
	if got := appliedMark(t, e, id); got != "" {
		t.Errorf("applied mark left: %q", got)
	}
	var local []struct {
		Comment  string `db:"comment"`
		AuthorID string `db:"author_id"`
	}
	if err := e.local.db.Select(&local, `SELECT comment, author_id FROM article_revisions WHERE article_id = ? AND comment LIKE '%Claude（山田）%'`, id); err != nil {
		t.Fatal(err)
	}
	if len(local) != 1 || local[0].AuthorID != chief.ID {
		t.Errorf("PC revision with the AI connection name = %+v", local)
	}
	if !strings.Contains(strings.Join(revisionCommentsOf(t, e.remote.db, id), "\n"), "Claude（山田）") {
		t.Errorf("publish server revisions do not name the AI connection: %v", revisionCommentsOf(t, e.remote.db, id))
	}
}

// 写した後にほかの PC が公開サーバーの記事を直していたら、反映して保存しても公開サーバーの記事を上書きせず、案も残す。
// その案は、PC の記事が公開サーバーより古いため写さず、「届いた原稿」で公開サーバーの今の記事に直接反映する
// （タイトルだけの案なら、ほかの PC が直した本文はそのまま）。
func TestRemoteProposalSaveConflictKeepsServerVersion(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "古い本文")
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: proposalA, ArticleID: id, ProposedBy: studentA.ID, CreatedAt: time.Now().UTC(),
		Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})
	refreshProposals(t, ed)
	_, pid, base := openProposal(t, ed, id)
	bumpRemote(t, e, id, "公開中の記事", "ほかの PC が直した本文")

	a := e.local.mustGetArticle(id)
	expectRedirect(t, ed.postForm("/admin/articles/"+id, proposalForm(a, "AI の題", "古い本文", pid, base, actionSave)),
		"/admin/articles/"+id+"/edit?flash=remote_proposal_conflict")
	if ra := e.remote.getArticle(id); ra.ContentMarkdown != "ほかの PC が直した本文" || ra.Title != "公開中の記事" || !e.remote.hasProposal(id) {
		t.Fatalf("publish server after a conflicting save = %+v (proposal %v)", ra, e.remote.hasProposal(id))
	}
	if got := appliedMark(t, e, id); got != "" {
		t.Errorf("applied mark kept after a conflict: %q", got)
	}

	refreshProposals(t, ed)
	if p := loadProposal(t, e.local.db, id); p != nil {
		t.Fatalf("copied a proposal onto an article older than the publish server: %+v", p)
	}
	sec := sectionHTML(t, ed.get("/admin/manuscripts").Body, "manuscript-proposals")
	expectContains(t, sec, `href="/admin/manuscripts/proposals/`+id+`"`, `data-proposal-template="`+id+`"`)
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/proposal", url.Values{"proposal_action": {"accept"},
		"proposal_id": {proposalA}, "base_updated_at": {remoteBase(e, id)}}, nil), http.StatusOK)
	if ra := e.remote.getArticle(id); ra.Title != "AI の題" || ra.ContentMarkdown != "ほかの PC が直した本文" || e.remote.hasProposal(id) {
		t.Errorf("publish server after direct apply = %+v (proposal %v)", ra, e.remote.hasProposal(id))
	}
}

// 差分を見せた後に公開サーバーの記事が変わっていたら、「反映する」は記事を上書きせず案を残し、最新の差分の画面へ戻す
// （JavaScript の画面は JSON の redirect、フォームは 303）。
func TestRemoteDirectProposalStaleBaseKeepsProposal(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	id := seedArticle(t, e.remote.db, article.Article{Title: "公開サーバーだけの記事", Slug: "remote-only", ContentMarkdown: "一\n二",
		Status: article.StatusPublished})
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: "rp1", ArticleID: id, ProposedBy: studentA.ID, CreatedAt: time.Now().UTC(),
		Changes: mcp.ProposalChanges{ContentMarkdown: newTitle("一\nAI の二")}})
	shown := remoteBase(e, id)
	bumpRemote(t, e, id, "公開サーバーだけの記事", "一\nほかの PC の二")

	var out struct {
		Redirect string `json:"redirect"`
	}
	res := ed.postJSON("/admin/remote/pending/"+id+"/proposal", url.Values{"proposal_action": {"accept"}, "proposal_id": {"rp1"},
		"base_updated_at": {shown}}, &out)
	expectStatus(t, res, http.StatusConflict)
	if out.Redirect != "/admin/manuscripts/proposals/"+id+"?flash=remote_proposal_stale" {
		t.Errorf("redirect = %q", out.Redirect)
	}
	expectRedirect(t, ed.postForm("/admin/remote/pending/"+id+"/proposal", url.Values{"proposal_action": {"accept"},
		"proposal_id": {"rp1"}, "base_updated_at": {shown}}), "/admin/manuscripts/proposals/"+id+"?flash=remote_proposal_stale")
	if ra := e.remote.getArticle(id); ra.ContentMarkdown != "一\nほかの PC の二" || !e.remote.hasProposal(id) {
		t.Errorf("stale apply overwrote the article or dropped the proposal: %+v (proposal %v)", ra, e.remote.hasProposal(id))
	}
	// 最新の差分の画面は、今の本文と案を並べる。
	page := ed.get("/admin/manuscripts/proposals/" + id + "?flash=remote_proposal_stale")
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page.Body, "ほかの PC の二", "AI の二", remoteBase(e, id))
}

// 公開サーバーで予約中の記事への案も「届いた原稿」に出し、差分を見て反映・破棄できる。反映しても予約の日時は変わらない。
// この PC に同じ記事があっても（予約中は PC から送らないため）公開サーバーの記事に直接反映する。
func TestRemoteScheduledProposalAppliedKeepsSchedule(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	future := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
	sched := article.Article{ID: "sched-1", Title: "予約中の記事", Slug: "sched-1", ContentMarkdown: "本文", Status: article.StatusPublished,
		PublishedAt: &future}
	seedArticle(t, e.remote.db, sched)
	sched.Status, sched.PublishedAt = article.StatusReview, nil
	seedArticle(t, e.local.db, sched)
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: "rp-s1", ArticleID: "sched-1", ProposedBy: studentA.ID, CreatedAt: time.Now().UTC(),
		Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})

	refreshProposals(t, ed)
	if p := loadProposal(t, e.local.db, "sched-1"); p != nil {
		t.Errorf("scheduled proposal copied to the PC: %+v", p)
	}
	sec := sectionHTML(t, ed.get("/admin/manuscripts").Body, "manuscript-proposals")
	expectContains(t, sec, `data-id="sched-1" data-status="scheduled"`, `href="/admin/manuscripts/proposals/sched-1"`,
		`data-proposal-template="sched-1"`, "AI の題")
	expectStatus(t, ed.postJSON("/admin/remote/pending/sched-1/proposal", url.Values{"proposal_action": {"accept"},
		"proposal_id": {"rp-s1"}, "base_updated_at": {remoteBase(e, "sched-1")}}, nil), http.StatusOK)
	ra := e.remote.getArticle("sched-1")
	if ra.Title != "AI の題" || ra.Status != article.StatusPublished || ra.PublishedAt == nil || !ra.PublishedAt.Equal(future) {
		t.Errorf("scheduled article after apply = %+v", ra)
	}
	if e.remote.hasProposal("sched-1") {
		t.Error("proposal left after apply")
	}
	if la := e.local.mustGetArticle("sched-1"); la.Title != "AI の題" {
		t.Errorf("PC copy (in review) not updated: %q", la.Title)
	}

	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: "rp-s2", ArticleID: "sched-1", ProposedBy: studentA.ID, CreatedAt: time.Now().UTC(),
		Changes: mcp.ProposalChanges{Title: newTitle("AI の次の題")}})
	expectStatus(t, ed.postJSON("/admin/remote/pending/sched-1/proposal", url.Values{"proposal_action": {"discard"},
		"proposal_id": {"rp-s2"}}, nil), http.StatusOK)
	if e.remote.hasProposal("sched-1") || e.remote.getArticle("sched-1").Title != "AI の題" {
		t.Error("discard did not remove only the proposal")
	}
}

// ダッシュボードの件数には、PC に写していない公開サーバーの案（この PC に無い記事など）も入れ、その差分の画面へ案内する。
func TestDashboardCountsServerOnlyProposals(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	newLivePair(t, e, "live-1", "PC にもある記事", "本文")
	only := seedArticle(t, e.remote.db, article.Article{Title: "公開サーバーだけの記事", Slug: "remote-only", ContentMarkdown: "本文",
		Status: article.StatusPublished})
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: proposalA, ArticleID: "live-1", ProposedBy: studentA.ID, CreatedAt: time.Now().UTC(),
		Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: "rp-only", ArticleID: only, ProposedBy: studentA.ID, Connection: "ChatGPT",
		CreatedAt: time.Now().UTC().Add(-time.Minute), Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})

	refreshProposals(t, ed)
	sec := sectionHTML(t, ed.get("/admin").Body, "ai-proposals")
	expectContains(t, sec, "AI からの変更案が 2 件あります", `href="/admin/articles/live-1/edit#article-proposal"`,
		`href="/admin/manuscripts/proposals/`+only+`"`, "公開サーバーだけの記事", "ChatGPT", "公開サーバー経由")

	expectStatus(t, ed.postJSON("/admin/remote/pending/"+only+"/proposal", url.Values{"proposal_action": {"discard"},
		"proposal_id": {"rp-only"}}, nil), http.StatusOK)
	sec = sectionHTML(t, ed.get("/admin").Body, "ai-proposals")
	expectContains(t, sec, "AI からの変更案が 1 件あります")
	expectNotContains(t, sec, "公開サーバーだけの記事")
}

// 公開サーバーから写した翻訳の案は、原文の記事 ID・言語・印を残す。PC の原文が案を作ったときと同じなら「変わっていない」、
// 変わっていれば「変わった」と判定する（「確かめられない」にしない）。
func TestCopiedTranslationProposalKeepsSource(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	src := article.Article{ID: "src-ja", Title: "原文", Slug: "src-ja", ContentMarkdown: "日本語の本文", Lang: "ja", Status: article.StatusPublished,
		TranslationGroupID: "grp-1"}
	seedArticle(t, e.local.db, src)
	seedArticle(t, e.remote.db, src)
	newLivePairWith(t, e, article.Article{ID: "tr-en", Title: "Original", Slug: "tr-en", ContentMarkdown: "English", Lang: "en",
		Status: article.StatusPublished, TranslationGroupID: "grp-1"})
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: proposalA, ArticleID: "tr-en", Kind: mcp.ProposalTranslationSync,
		ProposedBy: studentA.ID, CreatedAt: time.Now().UTC(), SourceArticleID: "src-ja", SourceLang: "ja",
		SourceBase: mcp.SourceFingerprint(e.remote.getArticle("src-ja")), Changes: mcp.ProposalChanges{ContentMarkdown: newTitle("New English")}})
	refreshProposals(t, ed)
	p := loadProposal(t, e.local.db, "tr-en")
	if p == nil || p.SourceArticleID != "src-ja" || p.SourceLang != "ja" || p.SourceBase == "" {
		t.Fatalf("copied translation proposal = %+v", p)
	}
	check := func() string {
		c := e.local.server.echo.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), httptest.NewRecorder())
		return e.local.server.checkProposalSource(c, p, e.local.mustGetArticle("tr-en")).Status
	}
	if got := check(); got != sourceCurrent {
		t.Errorf("unchanged source = %q", got)
	}
	if _, err := e.local.db.Exec(`UPDATE articles SET content_markdown = ? WHERE id = ?`, "日本語の本文（直した）", "src-ja"); err != nil {
		t.Fatal(err)
	}
	if got := check(); got != sourceChanged {
		t.Errorf("changed source = %q", got)
	}
}

var baseFieldPattern = regexp.MustCompile(`name="base_updated_at" value="([^"]+)"`)

// JavaScript を使わなくても、公開サーバーの記事への案を差分の画面で確かめ、CSRF トークン付きのフォームで反映・破棄できる。
// この PC で編集画面から反映する記事（PC の記事が公開サーバーと同じ版）は、POST で案を写して編集画面へ案内する。
func TestRemoteDirectProposalWithoutJavaScript(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	id := seedArticle(t, e.remote.db, article.Article{Title: "公開サーバーだけの記事", Slug: "remote-only", ContentMarkdown: "一\n二",
		Status: article.StatusPublished})
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: "rp1", ArticleID: id, ProposedBy: studentA.ID, CreatedAt: time.Now().UTC(),
		Changes: mcp.ProposalChanges{ContentMarkdown: newTitle("一\nAI の二")}})

	inbox := sectionHTML(t, ed.get("/admin/manuscripts").Body, "manuscript-proposals")
	expectContains(t, inbox, `href="/admin/manuscripts/proposals/`+id+`"`)
	page := ed.get("/admin/manuscripts/proposals/" + id)
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page.Body, "公開サーバーだけの記事", "AI の二", `action="/admin/remote/pending/`+id+`/proposal"`,
		`name="_csrf"`, `name="proposal_id" value="rp1"`, `name="proposal_action" value="accept"`, `name="proposal_action" value="discard"`)
	m := baseFieldPattern.FindStringSubmatch(page.Body)
	if m == nil {
		t.Fatalf("base_updated_at field missing:\n%.3000s", page.Body)
	}

	expectStatus(t, ed.postRaw("/admin/remote/pending/"+id+"/proposal", url.Values{"proposal_action": {"accept"}, "proposal_id": {"rp1"},
		"base_updated_at": {m[1]}}), http.StatusForbidden)
	if !e.remote.hasProposal(id) {
		t.Fatal("a form without a CSRF token resolved the proposal")
	}
	expectRedirect(t, ed.postForm("/admin/remote/pending/"+id+"/proposal", url.Values{"proposal_action": {"accept"},
		"proposal_id": {"rp1"}, "base_updated_at": {m[1]}}), "/admin/manuscripts?flash=remote_proposal_applied")
	if ra := e.remote.getArticle(id); ra.ContentMarkdown != "一\nAI の二" || e.remote.hasProposal(id) {
		t.Errorf("after the form apply: %+v (proposal %v)", ra, e.remote.hasProposal(id))
	}

	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: "rp2", ArticleID: id, ProposedBy: studentA.ID, CreatedAt: time.Now().UTC(),
		Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})
	expectRedirect(t, ed.postForm("/admin/remote/pending/"+id+"/proposal", url.Values{"proposal_action": {"discard"},
		"proposal_id": {"rp2"}}), "/admin/manuscripts?flash=remote_proposal_discarded")
	if e.remote.hasProposal(id) || e.remote.getArticle(id).Title != "公開サーバーだけの記事" {
		t.Error("discard form did not remove only the proposal")
	}

	// この PC で公開している記事の案は、POST で写して編集画面の差分へ案内する。
	newLivePair(t, e, "live-1", "公開中の記事", "本文")
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: proposalA, ArticleID: "live-1", ProposedBy: studentA.ID, CreatedAt: time.Now().UTC(),
		Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})
	inbox = sectionHTML(t, ed.get("/admin/manuscripts").Body, "manuscript-proposals")
	expectContains(t, inbox, `action="/admin/manuscripts/proposals/live-1/review"`)
	expectRedirect(t, ed.postForm("/admin/manuscripts/proposals/live-1/review", nil), "/admin/articles/live-1/edit#article-proposal")
	if p := loadProposal(t, e.local.db, "live-1"); p == nil || p.ID != proposalA || !p.Remote {
		t.Errorf("review did not copy the proposal: %+v", p)
	}
}

// 公開サーバーの応答が大きさの上限で切れていたら（truncated）、載らなかった案の写しを消さない。
func TestRemoteProposalRefreshKeepsCopiesWhenTruncated(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	newLivePair(t, e, "live-1", "公開中の記事", "本文")
	seedProposalRow(t, e.local.db, mcp.Proposal{ID: proposalA, ArticleID: "live-1", Remote: true, CreatedAt: time.Now().UTC(),
		Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})
	queue := &SyncPendingResponse{Action: SyncActionFetchPending, Articles: []SyncPendingArticle{}, Proposals: []SyncPendingArticle{},
		Truncated: true}
	if _, err := e.local.server.refreshRemoteProposals(context.Background(), e.local.server.loadRemoteConfig(), queue); err != nil {
		t.Fatal(err)
	}
	if p := loadProposal(t, e.local.db, "live-1"); p == nil || p.ID != proposalA {
		t.Errorf("copy removed although the list was truncated: %+v", p)
	}
	queue.Truncated = false
	if _, err := e.local.server.refreshRemoteProposals(context.Background(), e.local.server.loadRemoteConfig(), queue); err != nil {
		t.Fatal(err)
	}
	if p := loadProposal(t, e.local.db, "live-1"); p != nil {
		t.Errorf("stale copy kept on a complete list: %+v", p)
	}
}
