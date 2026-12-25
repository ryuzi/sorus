package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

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

// markCompared は、この PC が公開サーバーの公開済みの記事を、もうそろえ終えていることにする（画面を開いただけでは取り込み直さない）。
func markCompared(t *testing.T, e *remoteEnv) {
	t.Helper()
	for key, value := range map[string]string{remoteSettingSiteID: e.remote.setting(settingSiteID),
		remoteSettingAlignedWith: remoteConnectionKey(e.local.server.loadRemoteConfig())} {
		if err := upsertSetting(e.local.db, key, value); err != nil {
			t.Fatal(err)
		}
	}
}

// JavaScript を使わなくても、「届いた原稿」の一覧（案の概要だけ）から差分の画面を開き、CSRF トークン付きのフォームで公開サーバーの
// 記事に反映・破棄できる。CSRF トークンが無い要求は断る。この PC に無い記事は、この PC には何も作らない。
func TestRemoteProposalNoJSFormRoundTrip(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "remote-only"
	markCompared(t, e)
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
	noCSRF.Set("proposal_action", SyncProposalAccept)
	ed.expectCSRFRefused(action, noCSRF)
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

// この PC にも同じ記事があり、公開サーバーへ送っていない変更が無ければ、反映した後の公開サーバーの記事全体（抜粋・カテゴリーも）で
// この PC の記事を置き換え、公開サーバーとそろった版として残す（版のメモに AI 接続の名前、記録者は反映した人）。
func TestRemoteProposalUpdatesUnchangedPCCopy(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "一\n二\n三")
	seedRemoteLiveProposal(t, e, id, proposalA, mcp.ProposalChanges{Title: newTitle("AI の題"), Excerpt: newTitle("AI の抜粋"),
		ContentMarkdown: newTitle("一\nAI の二\n三")})

	body, action, form := openRemoteProposal(t, ed, id)
	expectContains(t, body, "data-proposal-local-note", "この PC の同じ記事も、送っていない書き換えが無ければ同じ内容にします",
		"次にこの記事を公開サーバーへ送るときに違いが表示され")
	expectNotContains(t, body, "版の履歴")
	expectRedirect(t, submitProposal(ed, action, form, SyncProposalAccept), "/admin/manuscripts?flash=remote_proposal_applied_local")

	ra := e.remote.getArticle(id)
	a := e.local.mustGetArticle(id)
	if a.Title != "AI の題" || a.Excerpt != "AI の抜粋" || a.ContentMarkdown != "一\nAI の二\n三" || a.Status != article.StatusPublished ||
		a.CategoryID != ra.CategoryID || a.Slug != ra.Slug || a.Kind != ra.Kind || a.Lang != ra.Lang {
		t.Errorf("PC copy = %+v, publish server %+v", a, ra)
	}
	if a.RemoteUpdatedAt == nil || !ra.UpdatedAt.Equal(*a.RemoteUpdatedAt) {
		t.Errorf("PC copy remote_updated_at = %v, publish server %v", a.RemoteUpdatedAt, ra.UpdatedAt)
	}
	revs := localRevisions(t, e, id)
	last := revs[len(revs)-1]
	if last.Title != "AI の題" || !strings.Contains(last.Comment, "公開サーバーで反映"+remoteProposalComment) || last.AuthorID != chief.ID {
		t.Errorf("PC revisions = %+v", revs)
	}
	// そろったので、次の送信は食い違いにならない。
	expectStatus(t, ed.postJSON("/admin/remote/articles/"+id+"/publish", nil, nil), http.StatusOK)
}

// この PC の記事に公開サーバーへ送っていない変更があれば（カテゴリーだけの変更でも）、この PC の記事は変えず、そのわけをふつうの
// 言葉で伝える。次にこの記事を送るとき（1件の保存でも「公開サーバーへ反映する」でも）は食い違いの 409 になり、公開サーバーで反映した変更を
// 黙って上書きしない。違いの画面の「この PC の内容で上書き」「サーバー版を取り込む」で、どちらを残すかを選べる。
func TestRemoteProposalKeepsEditedPCCopy(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	adm := e.local.loggedIn(admin)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "一\n二\n三")
	for _, db := range []*sqlx.DB{e.local.db, e.remote.db} {
		if _, err := db.Exec(`INSERT INTO categories (name, slug) VALUES ('お知らせ', 'news')`); err != nil {
			t.Fatal(err)
		}
	}
	var newsID int64
	if err := e.local.db.Get(&newsID, `SELECT id FROM categories WHERE slug = 'news'`); err != nil {
		t.Fatal(err)
	}
	a := e.local.mustGetArticle(id)
	a.CategoryID = newsID
	if err := e.local.server.articles.Save(a); err != nil {
		t.Fatal(err)
	}
	remoteCategory := e.remote.getArticle(id).CategoryID
	seedRemoteLiveProposal(t, e, id, proposalA, mcp.ProposalChanges{ContentMarkdown: newTitle("一\nAI の二\n三")})

	_, action, form := openRemoteProposal(t, ed, id)
	loc := expectRedirect(t, submitProposal(ed, action, form, SyncProposalAccept), "/admin/manuscripts?flash=remote_proposal_local_unsent")
	expectContains(t, ed.get(loc).Body, "この PC の記事は変えていません", "次にこの記事を公開サーバーへ送るときに違いが表示され")
	if ra := e.remote.getArticle(id); ra.ContentMarkdown != "一\nAI の二\n三" || ra.CategoryID != remoteCategory || e.remote.hasProposal(id) {
		t.Errorf("publish server = %+v", ra)
	}
	before := e.local.mustGetArticle(id)
	if before.ContentMarkdown != "一\n二\n三" || before.CategoryID != newsID || before.Title != "公開中の記事" {
		t.Errorf("PC copy changed: %+v", before)
	}
	if revs := localRevisions(t, e, id); len(revs) > 0 && strings.Contains(revs[len(revs)-1].Comment, remoteProposalComment) {
		t.Errorf("PC history got the publish server's version: %+v", revs)
	}

	// 1件の保存: この PC には保存するが、公開サーバーへは送らず、編集画面に「公開サーバーとの違いを確認する」を出す。
	save := articleFormFor("公開中の記事", id, "publish")
	save.Set("content_markdown", "一\n二\n三")
	save.Set("category_id", strconv.FormatInt(newsID, 10))
	edit := expectRedirect(t, ed.postForm("/admin/articles/"+id, save), "/admin/articles/"+id+"/edit?flash="+flashRemotePublishConflict)
	page := ed.get(edit)
	expectContains(t, page.Body, "公開サーバーへは送っていません", `data-remote-review="`+id+`"`, "公開サーバーとの違いを確認する",
		`id="remote-conflict-modal"`, "この PC の内容で上書き", "サーバー版を取り込む", "js/remote_sync.js")
	if ra := e.remote.getArticle(id); ra.ContentMarkdown != "一\nAI の二\n三" || ra.CategoryID != remoteCategory {
		t.Errorf("save overwrote the publish server: %+v", ra)
	}

	// 送り直すと、差分付きの 409（違いの画面）になる。
	var conflict remoteConflictView
	expectStatus(t, ed.postJSON("/admin/remote/articles/"+id+"/publish", nil, &conflict), http.StatusConflict)
	if conflict.Code != SyncConflictCode || conflict.ServerContentMarkdown != "一\nAI の二\n三" || conflict.ServerUpdatedAt.IsZero() {
		t.Errorf("conflict = %+v", conflict)
	}

	// 「公開サーバーへ反映する」: この記事は送らずに残し、違いを確かめる編集画面へ案内する。
	expectStatus(t, pressPushButton(t, adm), http.StatusOK)
	st := waitSending(t, adm)
	if left := st.DirtyArticles; left.Count != 1 || left.Articles[id].Choice != remoteChoiceVersion || left.Href != "/admin/articles/"+id+"/edit" {
		t.Fatalf("left after pressing the button = %+v", left)
	}
	if ra := e.remote.getArticle(id); ra.ContentMarkdown != "一\nAI の二\n三" || ra.CategoryID != remoteCategory {
		t.Errorf("the button overwrote the publish server: %+v", ra)
	}

	// 「サーバー版を取り込む」: この PC の記事を公開サーバーの記事全体で置き換える（公開中のまま）。その後の送信は通る。
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/pull-latest", url.Values{"base_updated_at": {conflict.ServerUpdatedAt.Format(time.RFC3339Nano)}}, nil), http.StatusOK)
	ra := e.remote.getArticle(id)
	got := e.local.mustGetArticle(id)
	if got.ContentMarkdown != "一\nAI の二\n三" || got.CategoryID != remoteCategory || got.Status != article.StatusPublished ||
		got.RemoteUpdatedAt == nil || !ra.UpdatedAt.Equal(*got.RemoteUpdatedAt) {
		t.Errorf("PC copy after pull-latest = %+v (publish server %v)", got, ra.UpdatedAt)
	}
	if n := e.local.countRows(`SELECT COUNT(*) FROM article_revisions WHERE article_id = ? AND content_markdown = ?`, id, "一\n二\n三"); n == 0 {
		t.Error("the PC version before pull-latest is not in the history")
	}
	expectStatus(t, ed.postJSON("/admin/remote/articles/"+id+"/publish", nil, nil), http.StatusOK)
}

// 違いの画面の「この PC の内容で上書き」は、見せた公開サーバーの更新日時を base_updated_at に付けて送り直し、公開サーバーを
// この PC の内容にする。見せた後に公開サーバーがまた変わっていれば、もう一度 409 にする。
func TestRemoteResendOverwritesAfterConflict(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "一\n二")
	shown := bumpRemote(t, e, id, "公開サーバーで直した題", "公開サーバーで直した本文")
	var conflict remoteConflictView
	expectStatus(t, ed.postJSON("/admin/remote/articles/"+id+"/publish", nil, &conflict), http.StatusConflict)
	if !sameInstant(&conflict.ServerUpdatedAt, shown) {
		t.Fatalf("server_updated_at = %v, want %v", conflict.ServerUpdatedAt, shown)
	}

	bumpRemote(t, e, id, "さらに直した題", "さらに直した本文")
	base := url.Values{"base_updated_at": {conflict.ServerUpdatedAt.Format(time.RFC3339Nano)}}
	expectStatus(t, ed.postJSON("/admin/remote/articles/"+id+"/publish", base, &conflict), http.StatusConflict)
	if ra := e.remote.getArticle(id); ra.Title != "さらに直した題" {
		t.Fatalf("stale overwrite changed the publish server: %+v", ra)
	}

	base.Set("base_updated_at", conflict.ServerUpdatedAt.Format(time.RFC3339Nano))
	expectStatus(t, ed.postJSON("/admin/remote/articles/"+id+"/publish", base, nil), http.StatusOK)
	if ra := e.remote.getArticle(id); ra.Title != "公開中の記事" || ra.ContentMarkdown != "一\n二" {
		t.Errorf("publish server after overwrite = %+v", ra)
	}
	// この PC で公開していない記事は送らない。
	draft := ed.createArticle("下書き", "")
	expectStatus(t, ed.postJSON("/admin/remote/articles/"+draft+"/publish", nil, nil), http.StatusConflict)
}

// 日本語の原文への案を公開サーバーで反映し、この PC の記事を置き換えたら、この PC の同じグループの訳にも、この PC で原文を
// 直したときと同じく要更新の印を付ける。
func TestRemoteProposalMarksPCTranslations(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	newLivePairWith(t, e, article.Article{ID: "ja-1", Title: "原文", Slug: "ja-1", ContentMarkdown: "一", Status: article.StatusPublished,
		AuthorID: studentA.ID, Lang: "ja", TranslationGroupID: "g1"})
	newLivePairWith(t, e, article.Article{ID: "en-1", Title: "Original", Slug: "en-1", ContentMarkdown: "One", Status: article.StatusPublished,
		AuthorID: studentA.ID, Lang: "en", TranslationGroupID: "g1", SourceArticleID: sql.NullString{String: "ja-1", Valid: true}})
	seedRemoteLiveProposal(t, e, "ja-1", proposalA, mcp.ProposalChanges{ContentMarkdown: newTitle("AI の一")})

	_, action, form := openRemoteProposal(t, ed, "ja-1")
	expectRedirect(t, submitProposal(ed, action, form, SyncProposalAccept), "/admin/manuscripts?flash=remote_proposal_applied_local")
	if a := e.local.mustGetArticle("ja-1"); a.ContentMarkdown != "AI の一" {
		t.Fatalf("PC source = %+v", a)
	}
	if !e.local.mustGetArticle("en-1").IsOutdated {
		t.Error("PC translation is not marked outdated")
	}
	if !e.remote.getArticle("en-1").IsOutdated {
		t.Error("publish server translation is not marked outdated")
	}
}

// 差分を見せた後に公開サーバーの記事が変わっていれば（同じ時刻のままの2回目の保存でも）、どちらも変えずに差分の画面へ戻し、
// 最新の差分を見せる。案がもう無ければ（ほかの PC で反映・破棄された）「届いた原稿」へ戻して知らせる。
func TestRemoteProposalStaleOrGoneShowsLatest(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

// ダッシュボードに並べきれなかった公開サーバーの案は、記事一覧の絞り込み（この PC の案だけ）には出ないため、「届いた原稿」へ
// 件数つきで案内する。並べきれなかったのがこの PC の案だけなら出さない。
func TestDashboardRemoteProposalsBeyondLimitLinkToManuscripts(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	for i := range maxDashboardProposals + 2 {
		id := fmt.Sprintf("remote-%02d", i)
		seedArticle(t, e.remote.db, article.Article{ID: id, Title: "公開サーバーの記事 " + id, Slug: id, ContentMarkdown: "本文",
			Status: article.StatusPublished})
		seedRemoteLiveProposal(t, e, id, proposalA, mcp.ProposalChanges{Title: newTitle("AI の題")})
	}
	var pending struct {
		HTML string `json:"ai_proposals_html"`
	}
	expectStatus(t, ed.getJSON("/admin/remote/pending", &pending), http.StatusOK)
	expectContains(t, pending.HTML, "ほか 2 件", `id="ai-proposals-remote-link"`, `href="/admin/manuscripts"`,
		"公開サーバーの残りの変更案（2件）は「届いた原稿」で見る")

	// この PC の案だけなら、記事一覧の絞り込みへの入口だけを出す。
	local := newTestEnv(t)
	for i := range maxDashboardProposals + 2 {
		id := seedArticle(t, local.db, article.Article{Title: fmt.Sprintf("この PC の記事 %d", i), Slug: fmt.Sprintf("local-%d", i),
			ContentMarkdown: "本文", Status: article.StatusPublished})
		seedProposalRow(t, local.db, mcp.Proposal{ID: proposalA, ArticleID: id, Kind: mcp.ProposalEdit, CreatedAt: time.Now().UTC(),
			Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})
	}
	d := sectionHTML(t, local.loggedIn(chief).get("/admin").Body, "ai-proposals")
	expectContains(t, d, "ほか 2 件", `href="/admin/articles?proposals=1"`)
	expectNotContains(t, d, "ai-proposals-remote-link")
}

// AI 機能が OFF の PC では、公開サーバーの AI アプリの変更案を「届いた原稿」に出さず、差分の画面も反映・破棄も 404 にする
// （公開サーバーの記事と案は変えない）。
func TestRemoteProposalsHiddenWhenAIOff(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "一\n二")
	seedRemoteLiveProposal(t, e, id, proposalA, mcp.ProposalChanges{ContentMarkdown: newTitle("一\nAI の二")})
	review := seedArticle(t, e.remote.db, article.Article{ID: "review-1", Title: "校閲待ちの原稿", Slug: "review-1", ContentMarkdown: "原稿",
		Status: article.StatusReview})
	e.remote.seedProposal(review, proposalB, mcp.ProposalChanges{Title: newTitle("AI の題")})
	_, action, form := openRemoteProposal(t, ed, id)

	if err := e.local.server.putSetting(settingAIEnabled, formatAIEnabled(false)); err != nil {
		t.Fatal(err)
	}
	inbox := ed.get("/admin/manuscripts")
	expectStatus(t, inbox, http.StatusOK)
	expectContains(t, inbox.Body, "校閲待ちの原稿")
	expectNotContains(t, inbox.Body, `id="manuscript-proposals"`, "data-proposal-open=", `data-pill="proposal"`, "/admin/manuscripts/proposals/")
	expectStatus(t, ed.get(manuscriptProposalURL(id)), http.StatusNotFound)
	expectStatus(t, submitProposal(ed, action, form, SyncProposalAccept), http.StatusNotFound)
	if ra := e.remote.getArticle(id); ra.ContentMarkdown != "一\n二" || !e.remote.hasProposal(id) {
		t.Errorf("publish server changed while AI is off: %+v (proposal %v)", ra, e.remote.hasProposal(id))
	}
}

// 翻訳の案の差分の画面は、どの原文から作られたかと、案を作った後に原文が変わったかを、反映する前に見せる。
func TestRemoteTranslationProposalShowsSource(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	ja, en := seedTranslationPair(t, e.remote, true)
	e.remote.seedFullProposal(mcp.Proposal{ID: proposalA, ArticleID: en, Kind: mcp.ProposalTranslationSync, ProposedBy: studentA.ID,
		CreatedAt: time.Now().UTC().Truncate(time.Second), SourceArticleID: ja, SourceBase: mcp.SourceFingerprint(e.remote.getArticle(ja)),
		SourceLang: "ja", Changes: mcp.ProposalChanges{ContentMarkdown: newTitle("New source body")}})
	body, _, _ := openRemoteProposal(t, ed, en)
	expectContains(t, body, `data-proposal-source="current"`, "原文「原文」の今の内容から作られた翻訳の案です")

	if _, err := e.remote.db.Exec(`UPDATE articles SET content_markdown = ? WHERE id = ?`, "原文を直した", ja); err != nil {
		t.Fatal(err)
	}
	body, _, _ = openRemoteProposal(t, ed, en)
	expectContains(t, body, `data-proposal-source="changed"`, `role="alert"`, "この翻訳の案を作った後に、原文が変わっています",
		"反映しても、この翻訳は「要更新」のままです")
}

// 公開サーバーが fetch_proposal を断る（必須の応答が無い）ときは、別の方法に切り替えず、通常のエラーとして止める。
// 何も変えない。
func TestRemoteProposalFailsWhenFetchRefused(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "本文")
	seedRemoteLiveProposal(t, e, id, proposalA, mcp.ProposalChanges{Title: newTitle("AI の題")})
	_, action, form := openRemoteProposal(t, ed, id)

	old := newRefusingProposalServer(t, e.remote)
	cfg := e.local.server.loadRemoteConfig()
	cfg.URL = old.URL
	if err := e.local.server.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	loc := expectRedirect(t, ed.get(manuscriptProposalURL(id)), "/admin/manuscripts")
	expectStatus(t, ed.get(loc), http.StatusOK)
	expectRedirect(t, submitProposal(ed, action, form, SyncProposalAccept), manuscriptProposalURL(id)+"?flash="+flashRemoteProposalFailed)
	if ra := e.remote.getArticle(id); ra.Title != "公開中の記事" || !e.remote.hasProposal(id) {
		t.Errorf("refused request changed something: %+v", ra)
	}
}

// newRefusingProposalServer は fetch_proposal を断る公開サーバーを模す（400 で断り、ほかは中継する）。
func newRefusingProposalServer(t *testing.T, remote *syncEnv) *httptest.Server {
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
	onCleanup(t, srv.Close)
	return srv
}

// 反映後にこの PC の記事を置き換えるかは、最後に公開サーバーへ送った・受け取ったときのこの PC の値（同期する項目の印）と比べて
// 決める。反映前の公開サーバーの記事とは比べない。
//   - この PC だけで付けた公開予約・この PC で立った翻訳の要更新の印は、送っていない変更なので置き換えない。
//   - この PC が何も変えていなければ、ほかの PC が公開サーバーだけを書き換えていても置き換える。
//   - 送った・受け取った記録が無い記事は、送っていない変更があるとみなす。
func TestRemoteProposalUsesLastSyncedFingerprint(t *testing.T) {
	t.Parallel()
	accept := func(t *testing.T, e *remoteEnv, ed *client, id string) string {
		t.Helper()
		seedRemoteLiveProposal(t, e, id, proposalA, mcp.ProposalChanges{Title: newTitle("AI の題")})
		_, action, form := openRemoteProposal(t, ed, id)
		res := submitProposal(ed, action, form, SyncProposalAccept)
		expectStatus(t, res, http.StatusSeeOther)
		return res.Header.Get("Location")
	}
	const unsent = "/admin/manuscripts?flash=remote_proposal_local_unsent"
	const replaced = "/admin/manuscripts?flash=remote_proposal_applied_local"

	t.Run("schedule set only on this PC", func(t *testing.T) {
		e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
		ed := e.local.loggedIn(chief)
		const id = "review-1"
		newLivePairWith(t, e, article.Article{ID: id, Title: "校閲待ち", Slug: id, ContentMarkdown: "本文", Status: article.StatusReview,
			AuthorID: studentA.ID})
		future := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
		a := e.local.mustGetArticle(id)
		a.Status, a.PublishedAt = article.StatusPublished, &future
		if err := e.local.server.articles.Save(a); err != nil {
			t.Fatal(err)
		}
		if loc := accept(t, e, ed, id); loc != unsent {
			t.Fatalf("redirect = %q, want %q", loc, unsent)
		}
		if got := e.local.mustGetArticle(id); got.PublishedAt == nil || !got.PublishedAt.Equal(future) || got.Title != "校閲待ち" {
			t.Errorf("PC schedule replaced: published_at %v title %q", got.PublishedAt, got.Title)
		}
	})
	t.Run("outdated mark set only on this PC", func(t *testing.T) {
		e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
		ed := e.local.loggedIn(chief)
		newLivePairWith(t, e, article.Article{ID: "ja-1", Title: "原文", Slug: "ja-1", ContentMarkdown: "一", Status: article.StatusPublished,
			AuthorID: studentA.ID, Lang: "ja", TranslationGroupID: "g1"})
		newLivePairWith(t, e, article.Article{ID: "en-1", Title: "Original", Slug: "en-1", ContentMarkdown: "One", Status: article.StatusPublished,
			AuthorID: studentA.ID, Lang: "en", TranslationGroupID: "g1", SourceArticleID: sql.NullString{String: "ja-1", Valid: true}})
		// この PC で原文を直すと、この PC の訳に要更新の印が立つ（updated_at は変えない）。
		if err := e.local.server.articles.MarkTranslationsOutdated(context.Background(), "g1", "ja-1"); err != nil {
			t.Fatal(err)
		}
		if loc := accept(t, e, ed, "en-1"); loc != unsent {
			t.Fatalf("redirect = %q, want %q", loc, unsent)
		}
		if got := e.local.mustGetArticle("en-1"); !got.IsOutdated || got.Title != "Original" {
			t.Errorf("PC translation replaced: outdated %v title %q", got.IsOutdated, got.Title)
		}
	})
	t.Run("untouched copy follows a server-only edit", func(t *testing.T) {
		e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
		ed := e.local.loggedIn(chief)
		const id = "live-1"
		newLivePair(t, e, id, "公開中の記事", "A")
		bumpRemote(t, e, id, "公開中の記事", "ほかの PC が送った B")
		if loc := accept(t, e, ed, id); loc != replaced {
			t.Fatalf("redirect = %q, want %q", loc, replaced)
		}
		got := e.local.mustGetArticle(id)
		if got.Title != "AI の題" || got.ContentMarkdown != "ほかの PC が送った B" || (e.local.server.checkSynced(t.Context(), got) != nil) {
			t.Errorf("PC copy = %q %q (unsent %v)", got.Title, got.ContentMarkdown, (e.local.server.checkSynced(t.Context(), got) != nil))
		}
	})
	t.Run("no sync record", func(t *testing.T) {
		e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
		ed := e.local.loggedIn(chief)
		const id = "live-1"
		newLivePair(t, e, id, "公開中の記事", "A")
		markCompared(t, e)
		if _, err := e.local.db.Exec(`UPDATE articles SET remote_fingerprint = '' WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
		if loc := accept(t, e, ed, id); loc != unsent {
			t.Fatalf("redirect = %q, want %q", loc, unsent)
		}
		if got := e.local.mustGetArticle(id); got.Title != "公開中の記事" {
			t.Errorf("PC copy without a sync record replaced: %q", got.Title)
		}
	})
}
