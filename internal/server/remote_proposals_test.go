package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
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

// 公開サーバーに届いた AI アプリの変更案を、PC の「届いた原稿」で差分を確かめて公開サーバーの記事に直接反映・破棄する流れ
// （remote_proposals.go）を、PC の画面から確かめる。

var (
	proposalFormPattern   = regexp.MustCompile(`<form method="post" action="([^"]+)"[^>]*data-proposal-form="[^"]*">([\s\S]*?)</form>`)
	hiddenInputPattern    = regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]*)">`)
	remoteProposalComment = "（AIアプリの変更案を反映: Claude（山田））"
)

// openRemoteProposal は差分の画面を開き、ブラウザがフォームから送る送り先と値（CSRF トークン・案の ID・記事の版）を返す。
func openRemoteProposal(t *testing.T, c *client, id string) (body, action string, form url.Values) {
	t.Helper()
	res := c.get(manuscriptProposalURL(id))
	expectStatus(t, res, http.StatusOK)
	m := proposalFormPattern.FindStringSubmatch(res.Body)
	if m == nil {
		t.Fatalf("no proposal form on the diff page:\n%.3000s", res.Body)
	}
	form = url.Values{}
	for _, in := range hiddenInputPattern.FindAllStringSubmatch(m[2], -1) {
		form.Set(html.UnescapeString(in[1]), html.UnescapeString(in[2]))
	}
	return res.Body, html.UnescapeString(m[1]), form
}

// submitProposal はフォームの値に、押したボタン（proposal_action）を加えてそのまま送る（JavaScript を使わないブラウザと同じ）。
func submitProposal(c *client, action string, form url.Values, button string) *response {
	form = cloneValues(form)
	form.Set("proposal_action", button)
	return c.postRaw(action, form)
}

// seedRemoteLiveProposal は公開サーバーの記事 id に、Claude（山田）からの変更案 pid を置く。
func seedRemoteLiveProposal(t *testing.T, e *remoteEnv, id, pid string, changes mcp.ProposalChanges) {
	t.Helper()
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: pid, ArticleID: id, Kind: mcp.ProposalEdit, ProposedBy: studentA.ID,
		Connection: "Claude（山田）", CreatedAt: time.Now().UTC().Truncate(time.Second), Changes: changes})
}

// localRevisions はこの PC の記事 id の版の履歴を古い順に返す。
func localRevisions(t *testing.T, e *remoteEnv, id string) []storedRevision {
	t.Helper()
	var revs []storedRevision
	if err := e.local.db.Select(&revs, `SELECT title, content_markdown, comment, author_id FROM article_revisions
		WHERE article_id = ? ORDER BY revision_num`, id); err != nil {
		t.Fatal(err)
	}
	return revs
}

// JavaScript を使わなくても、「届いた原稿」の一覧（案の概要だけ）から差分の画面を開き、CSRF トークン付きのフォームで公開サーバーの
// 記事に反映・破棄できる。CSRF トークンが無い要求は断る。この PC に無い記事は、この PC には何も作らない。
func TestRemoteProposalNoJSFormRoundTrip(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "remote-only"
	seedArticle(t, e.remote.db, article.Article{ID: id, Title: "公開サーバーだけの記事", Slug: id, ContentMarkdown: "一\n二",
		Status: article.StatusPublished})
	seedRemoteLiveProposal(t, e, id, proposalA, mcp.ProposalChanges{ContentMarkdown: newTitle("一\nAI の二")})

	inbox := sectionHTML(t, ed.get("/admin/manuscripts").Body, "manuscript-proposals")
	expectContains(t, inbox, "公開中・予約中の記事への変更案（1件）", `data-id="`+id+`" data-status="published"`,
		`href="/admin/manuscripts/proposals/`+id+`"`, "差分を見て反映", "山田さん・Claude（山田）・")
	expectNotContains(t, inbox, "AI の二", "<template", "data-proposal-form")

	body, action, form := openRemoteProposal(t, ed, id)
	expectContains(t, body, "AI の二", "公開サーバーの公開中の記事がすぐに変わります", `data-proposal-resolve="accept"`, `data-proposal-resolve="discard"`)
	expectNotContains(t, body, "data-proposal-local-note", "onclick=")
	if action != "/admin/remote/pending/"+id+"/proposal" || form.Get(CSRFFormField) == "" || form.Get("proposal_id") != proposalA || form.Get("base_version") == "" {
		t.Fatalf("form = %s %v", action, form)
	}

	noCSRF := cloneValues(form)
	noCSRF.Del(CSRFFormField)
	expectStatus(t, submitProposal(ed, action, noCSRF, SyncProposalAccept), http.StatusForbidden)
	if ra := e.remote.getArticle(id); ra.ContentMarkdown != "一\n二" || !e.remote.hasProposal(id) {
		t.Fatalf("request without CSRF token changed the publish server: %+v", ra)
	}

	loc := expectRedirect(t, submitProposal(ed, action, form, SyncProposalAccept), "/admin/manuscripts?flash=remote_proposal_applied")
	if loc != "/admin/manuscripts?flash=remote_proposal_applied" {
		t.Errorf("redirect = %q", loc)
	}
	expectContains(t, ed.get(loc).Body, "変更案を公開サーバーの記事に反映しました")
	if ra := e.remote.getArticle(id); ra.ContentMarkdown != "一\nAI の二" || ra.Status != article.StatusPublished || e.remote.hasProposal(id) {
		t.Errorf("publish server after accept = %+v (proposal left %v)", ra, e.remote.hasProposal(id))
	}
	if _, err := e.local.server.articles.GetByID(id); err == nil {
		t.Error("accept created the article on this PC")
	}

	// 破棄: 記事は変えず、案だけを消す。
	seedRemoteLiveProposal(t, e, id, proposalB, mcp.ProposalChanges{Title: newTitle("AI の題")})
	_, action, form = openRemoteProposal(t, ed, id)
	expectRedirect(t, submitProposal(ed, action, form, SyncProposalDiscard), "/admin/manuscripts?flash=remote_proposal_discarded")
	if ra := e.remote.getArticle(id); ra.Title != "公開サーバーだけの記事" || e.remote.hasProposal(id) {
		t.Errorf("publish server after discard = %+v (proposal left %v)", ra, e.remote.hasProposal(id))
	}
	expectNotContains(t, ed.get("/admin/manuscripts").Body, `id="manuscript-proposals"`)
}

// この PC にも同じ記事があり、公開サーバーへ送っていない変更が無ければ、反映した後の公開サーバーの内容をこの PC の記事にも写し、
// 公開サーバーとそろった版として残す（版のメモに AI 接続の名前、記録者は反映した人）。
func TestRemoteProposalUpdatesUnchangedPCCopy(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "一\n二\n三")
	seedRemoteLiveProposal(t, e, id, proposalA, mcp.ProposalChanges{Title: newTitle("AI の題"), ContentMarkdown: newTitle("一\nAI の二\n三")})

	body, action, form := openRemoteProposal(t, ed, id)
	expectContains(t, body, "data-proposal-local-note", "この PC の同じ記事も、送っていない書き換えが無ければ同じ内容にします", "「版の履歴」に残す")
	expectRedirect(t, submitProposal(ed, action, form, SyncProposalAccept), "/admin/manuscripts?flash=remote_proposal_applied_local")

	ra := e.remote.getArticle(id)
	a := e.local.mustGetArticle(id)
	if a.Title != "AI の題" || a.ContentMarkdown != "一\nAI の二\n三" || a.Status != article.StatusPublished {
		t.Errorf("PC copy = %+v", a)
	}
	if a.RemoteUpdatedAt == nil || syncUpdatedAtDiffers(ra.UpdatedAt, *a.RemoteUpdatedAt) {
		t.Errorf("PC copy remote_updated_at = %v, publish server %v", a.RemoteUpdatedAt, ra.UpdatedAt)
	}
	revs := localRevisions(t, e, id)
	last := revs[len(revs)-1]
	if last.Title != "AI の題" || !strings.Contains(last.Comment, "公開サーバーで反映"+remoteProposalComment) || last.AuthorID != chief.ID {
		t.Errorf("PC revisions = %+v", revs)
	}
}

// この PC の記事に公開サーバーへ送っていない変更があれば、書き換えずに公開サーバーの内容を版の履歴に残し、編集画面の
// 「版の履歴」へ案内して、そのわけをふつうの言葉で伝える。
func TestRemoteProposalKeepsEditedPCCopy(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "一\n二\n三")
	a := e.local.mustGetArticle(id)
	a.ContentMarkdown = "この PC で直した本文"
	if err := e.local.server.articles.Save(a); err != nil {
		t.Fatal(err)
	}
	seedRemoteLiveProposal(t, e, id, proposalA, mcp.ProposalChanges{ContentMarkdown: newTitle("一\nAI の二\n三")})

	_, action, form := openRemoteProposal(t, ed, id)
	loc := expectRedirect(t, submitProposal(ed, action, form, SyncProposalAccept), "/admin/articles/"+id+"/edit?flash=remote_proposal_local_kept")
	if !strings.HasSuffix(loc, "#revisions") {
		t.Errorf("redirect = %q, want the version history", loc)
	}
	if ra := e.remote.getArticle(id); ra.ContentMarkdown != "一\nAI の二\n三" || e.remote.hasProposal(id) {
		t.Errorf("publish server = %+v", ra)
	}
	if got := e.local.mustGetArticle(id); got.ContentMarkdown != "この PC で直した本文" || got.Title != "公開中の記事" {
		t.Errorf("PC copy overwritten: %+v", got)
	}
	revs := localRevisions(t, e, id)
	last := revs[len(revs)-1]
	if last.Content != "一\nAI の二\n三" || !strings.Contains(last.Comment, "この PC の記事には未反映"+remoteProposalComment) || last.AuthorID != chief.ID {
		t.Errorf("kept version not in the PC history: %+v", revs)
	}
	edit := ed.get(strings.TrimSuffix(loc, "#revisions"))
	expectStatus(t, edit, http.StatusOK)
	expectContains(t, edit.Body, "公開サーバーへ送っていない変更があるため、書き換えていません", `id="revisions"`)
}

// 差分を見せた後に公開サーバーの記事が変わっていれば（同じ時刻のままの2回目の保存でも）、どちらも変えずに差分の画面へ戻し、
// 最新の差分を見せる。案がもう無ければ（ほかの PC で反映・破棄された）「届いた原稿」へ戻して知らせる。
func TestRemoteProposalStaleOrGoneShowsLatest(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "一\n二")
	seedRemoteLiveProposal(t, e, id, proposalA, mcp.ProposalChanges{ContentMarkdown: newTitle("一\nAI の二")})
	_, action, form := openRemoteProposal(t, ed, id)

	at := e.remote.getArticle(id).UpdatedAt
	if _, err := e.remote.db.Exec(`UPDATE articles SET content_markdown = ?, updated_at = ? WHERE id = ?`, "ほかの PC が直した本文", at, id); err != nil {
		t.Fatal(err)
	}
	loc := expectRedirect(t, submitProposal(ed, action, form, SyncProposalAccept), manuscriptProposalURL(id)+"?flash=remote_proposal_stale")
	if ra := e.remote.getArticle(id); ra.ContentMarkdown != "ほかの PC が直した本文" || !e.remote.hasProposal(id) {
		t.Errorf("stale accept changed the publish server: %+v", ra)
	}
	if a := e.local.mustGetArticle(id); a.Title != "公開中の記事" || a.ContentMarkdown != "一\n二" {
		t.Errorf("stale accept changed the PC copy: %+v", a)
	}
	body, _, latest := openRemoteProposal(t, ed, id)
	expectContains(t, ed.get(loc).Body, "最新の差分を確かめてください")
	expectContains(t, body, "ほかの PC が直した本文")
	if latest.Get("base_version") == form.Get("base_version") {
		t.Error("the diff page still shows the old version")
	}

	// ほかの PC が破棄した後に押した。
	if _, err := mcp.DeleteProposal(context.Background(), e.remote.db, id, proposalA); err != nil {
		t.Fatal(err)
	}
	expectRedirect(t, submitProposal(ed, action, latest, SyncProposalAccept), "/admin/manuscripts?flash=remote_proposal_gone")
	expectRedirect(t, ed.get(manuscriptProposalURL(id)), "/admin/manuscripts?flash=remote_proposal_gone")
	if ra := e.remote.getArticle(id); ra.ContentMarkdown != "ほかの PC が直した本文" {
		t.Errorf("gone accept changed the publish server: %+v", ra)
	}
}

// 一覧・差分の画面・ダッシュボード・公開サーバーの一覧の読み直し（どれも GET）は、どちらの記事も案も変えない。一覧を読み直す
// POST は無い。
func TestRemoteProposalGETsAreReadOnly(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	newLivePair(t, e, "live-1", "公開中の記事", "本文")
	seedRemoteLiveProposal(t, e, "live-1", proposalA, mcp.ProposalChanges{Title: newTitle("AI の題")})
	local := seedArticle(t, e.local.db, article.Article{Title: "PC の記事", Slug: "pc-only", ContentMarkdown: "本文", Status: article.StatusReview})
	seedProposalRow(t, e.local.db, mcp.Proposal{ID: proposalB, ArticleID: local, Kind: mcp.ProposalEdit, ProposedBy: studentA.ID,
		CreatedAt: time.Now().UTC(), Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})

	// 変更案・記事・版の履歴を比べる（PC の識別子など、初めて使うときに作る設定は対象にしない）。
	type state struct {
		Proposals, Articles string
		Revisions           int
	}
	snapshot := func(db interface {
		Get(dest any, query string, args ...any) error
	}) state {
		var s state
		if err := db.Get(&s.Proposals, `SELECT COALESCE(group_concat(key || '=' || value, '|'), '') FROM
			(SELECT key, value FROM settings WHERE key LIKE ? ORDER BY key)`, mcp.ProposalKeyPrefix+"%"); err != nil {
			t.Fatal(err)
		}
		if err := db.Get(&s.Articles, `SELECT COALESCE(group_concat(id || ':' || title || ':' || content_markdown || ':' || updated_at, '|'), '')
			FROM (SELECT * FROM articles ORDER BY id)`); err != nil {
			t.Fatal(err)
		}
		if err := db.Get(&s.Revisions, `SELECT COUNT(*) FROM article_revisions`); err != nil {
			t.Fatal(err)
		}
		return s
	}
	beforeLocal, beforeRemote := snapshot(e.local.db), snapshot(e.remote.db)
	for _, path := range []string{"/admin", "/admin/manuscripts", manuscriptProposalURL("live-1"), "/admin/articles?proposals=1"} {
		expectStatus(t, ed.get(path), http.StatusOK)
	}
	var pending map[string]any
	expectStatus(t, ed.getJSON("/admin/remote/pending", &pending), http.StatusOK)
	if afterLocal, afterRemote := snapshot(e.local.db), snapshot(e.remote.db); afterLocal != beforeLocal || afterRemote != beforeRemote {
		t.Errorf("GET changed data:\nlocal  %+v\n    -> %+v\nremote %+v\n    -> %+v", beforeLocal, afterLocal, beforeRemote, afterRemote)
	}
	if res := ed.postJSON("/admin/remote/pending", nil, nil); res.StatusCode != http.StatusMethodNotAllowed && res.StatusCode != http.StatusNotFound {
		t.Errorf("POST /admin/remote/pending = %d", res.StatusCode)
	}
}

// ダッシュボードの「AI からの変更案」: 最初はこの PC の案だけを出し、公開サーバーの一覧を読んだら（ai_proposals_html）、いま
// つないでいる公開サーバーの案を加える。同じ記事の同じ案は1件に数える。つなぐ先を変えたら、前の公開サーバーの案は数えない。
func TestDashboardProposalCountPerConnection(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	newLivePair(t, e, "both", "両方にある記事", "本文")
	// 同じ記事の同じ案が、この PC と公開サーバーの両方にある（バックアップから戻したときなど）。
	seedProposalRow(t, e.local.db, mcp.Proposal{ID: proposalA, ArticleID: "both", Kind: mcp.ProposalEdit, ProposedBy: studentA.ID,
		CreatedAt: time.Now().UTC(), Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})
	seedRemoteLiveProposal(t, e, "both", proposalA, mcp.ProposalChanges{Title: newTitle("AI の題")})
	seedArticle(t, e.remote.db, article.Article{ID: "remote-only", Title: "公開サーバーだけの記事", Slug: "remote-only", ContentMarkdown: "本文",
		Status: article.StatusPublished})
	seedRemoteLiveProposal(t, e, "remote-only", proposalB, mcp.ProposalChanges{Title: newTitle("AI の題")})

	expectContains(t, sectionHTML(t, ed.get("/admin").Body, "ai-proposals"), "AI からの変更案が 1 件あります")
	var pending struct {
		HTML string `json:"ai_proposals_html"`
	}
	expectStatus(t, ed.getJSON("/admin/remote/pending", &pending), http.StatusOK)
	expectContains(t, pending.HTML, "AI からの変更案が 2 件あります", `href="/admin/manuscripts/proposals/remote-only"`,
		"山田さん・Claude（山田）・公開サーバー経由・", `href="/admin/articles/both/edit#article-proposal"`)
	if n := strings.Count(pending.HTML, `data-ai-proposal="both"`); n != 1 {
		t.Errorf("same proposal counted %d times:\n%s", n, pending.HTML)
	}

	// 別の公開サーバーにつなぎ直すと、その公開サーバーの案だけを加える。
	other := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	if err := e.local.server.saveRemoteConfig(other.local.server.loadRemoteConfig()); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, ed.getJSON("/admin/remote/pending", &pending), http.StatusOK)
	expectContains(t, pending.HTML, "AI からの変更案が 1 件あります")
	expectNotContains(t, pending.HTML, "remote-only")

	// AI 機能が OFF なら、枠の中身を返さない。
	if err := e.local.server.putSetting(settingAIEnabled, formatAIEnabled(false)); err != nil {
		t.Fatal(err)
	}
	var off map[string]any
	expectStatus(t, ed.getJSON("/admin/remote/pending", &off), http.StatusOK)
	if _, ok := off["ai_proposals_html"]; ok {
		t.Error("ai_proposals_html returned while AI is off")
	}
}

// 公開サーバーの SORUS が古く、変更案を1件ずつ読めない（fetch_proposal を知らない）ときは、別の方法に切り替えず、公開サーバーの
// 更新をふつうの言葉で案内する。何も変えない。
func TestRemoteProposalAsksToUpdateOldServer(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "本文")
	seedRemoteLiveProposal(t, e, id, proposalA, mcp.ProposalChanges{Title: newTitle("AI の題")})
	_, action, form := openRemoteProposal(t, ed, id)

	old := newOldProposalServer(t, e.remote)
	cfg := e.local.server.loadRemoteConfig()
	cfg.URL = old.URL
	if err := e.local.server.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	loc := expectRedirect(t, ed.get(manuscriptProposalURL(id)), "/admin/manuscripts?flash=remote_proposal_server_old")
	expectContains(t, ed.get(loc).Body, "公開サーバーの SORUS を更新してください")
	expectRedirect(t, submitProposal(ed, action, form, SyncProposalAccept), "/admin/manuscripts?flash=remote_proposal_server_old")
	if ra := e.remote.getArticle(id); ra.Title != "公開中の記事" || !e.remote.hasProposal(id) {
		t.Errorf("old server request changed something: %+v", ra)
	}
}

// newOldProposalServer は fetch_proposal を知らない古い公開サーバーを模す（未対応の action として 400 で断り、ほかは中継する）。
func newOldProposalServer(t *testing.T, remote *syncEnv) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req struct {
			Action string `json:"action"`
		}
		_ = json.Unmarshal(body, &req)
		if req.Action == SyncActionFetchProposal {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"message":%q}`, fmt.Sprintf("未対応の action です: %q", req.Action))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		remote.server.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}
