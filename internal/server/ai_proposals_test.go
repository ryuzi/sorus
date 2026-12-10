package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/lock"
	"sorus/internal/mcp"
)

// 「AI からの変更案」の一覧（AI-T3）。ダッシュボードの件数と記事への入口、記事一覧の印と「変更案あり」の絞り込み、
// 公開サーバーの公開中の記事への案が PC に届き、PC で反映・破棄すると両方から消えること、古い公開サーバーとの互換、
// 権限を、合成データで確かめる。

// seedProposalRow は db に記事 p.ArticleID の変更案 p をそのまま保存する（ID・日時・接続名などを決めて置く）。
func seedProposalRow(t *testing.T, db *sqlx.DB, p mcp.Proposal) {
	t.Helper()
	if p.Kind == "" {
		p.Kind = mcp.ProposalEdit
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, mcp.ProposalKeyPrefix+p.ArticleID, string(b)); err != nil {
		t.Fatalf("seed proposal: %v", err)
	}
}

// sectionHTML は body から id の要素の開始タグから最初の </section> までを切り出す。
func sectionHTML(t *testing.T, body, id string) string {
	t.Helper()
	start := strings.Index(body, `id="`+id+`"`)
	if start < 0 {
		t.Fatalf("section %s not found:\n%.3000s", id, body)
	}
	end := strings.Index(body[start:], "</section>")
	if end < 0 {
		t.Fatalf("section %s is not closed", id)
	}
	return body[start : start+end]
}

func newTitle(s string) *string { return &s }

// 変更案の ID（mcp.saveProposal と同じ32桁の16進数。編集画面は16進数の ID だけを受け付ける）。
const (
	proposalA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1"
	proposalB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb2"
)

// ダッシュボード: 変更案があれば件数と、記事ごとのタイトル（編集画面の差分への入口）・誰の案か・どの接続か・いつかを、
// 新しい順に出す。ゴミ箱の記事の案は数えない。案が無ければ何も出さない。AI 機能が OFF でも出さない。
func TestDashboardShowsAIProposals(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	expectNotContains(t, ed.get("/admin").Body, `id="ai-proposals"`, "AI からの変更案が")

	live := seedArticle(t, env.db, article.Article{Title: "公開中のお知らせ", Slug: "live-news", ContentMarkdown: "本文", Status: article.StatusPublished})
	review := seedArticle(t, env.db, article.Article{Title: "校閲待ちの記事", Slug: "in-review", ContentMarkdown: "本文", Status: article.StatusReview})
	trashed := seedArticle(t, env.db, article.Article{Title: "ゴミ箱の記事", Slug: "trashed", ContentMarkdown: "本文", Status: article.StatusDeleted})
	now := time.Now().UTC().Truncate(time.Second)
	seedProposalRow(t, env.db, mcp.Proposal{ID: "p-live", ArticleID: live, ProposedBy: studentA.ID, Connection: "Claude（山田）",
		CreatedAt: now.Add(-time.Hour), Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})
	seedProposalRow(t, env.db, mcp.Proposal{ID: "p-review", ArticleID: review, ProposedBy: studentB.ID,
		Connection: "ChatGPT", CreatedAt: now, Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})
	seedProposalRow(t, env.db, mcp.Proposal{ID: "p-trash", ArticleID: trashed, ProposedBy: studentA.ID, CreatedAt: now,
		Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})

	sec := sectionHTML(t, ed.get("/admin").Body, "ai-proposals")
	expectContains(t, sec, "AI からの変更案が 2 件あります", `class="help-tip"`,
		`href="/admin/articles/`+live+`/edit#article-proposal"`, "公開中のお知らせ", "山田さん・Claude（山田）・",
		`href="/admin/articles/`+review+`/edit#article-proposal"`, "校閲待ちの記事", "鈴木さん・ChatGPT・",
		`href="/admin/articles?proposals=1"`)
	expectNotContains(t, sec, "ゴミ箱の記事")
	if strings.Index(sec, "校閲待ちの記事") > strings.Index(sec, "公開中のお知らせ") {
		t.Errorf("proposals are not newest first:\n%s", sec)
	}

	// 書き手の画面にも出す（反映できない記事では、編集画面が「確認を待っています」を出す）。
	expectContains(t, env.loggedIn(studentB).get("/admin").Body, "AI からの変更案が 2 件あります")

	// 英語の画面は英語の文言にする。
	ed.useEnglish()
	en := sectionHTML(t, ed.get("/admin").Body, "ai-proposals")
	expectContains(t, en, "Change proposals from AI apps: 2", "View in the article list", " · ")
	expectNotContains(t, en, "公開サーバー経由", "件あります", "さん", "・")

	// AI 機能が OFF なら出さない。
	if err := env.server.putSetting(settingAIEnabled, formatAIEnabled(false)); err != nil {
		t.Fatal(err)
	}
	expectNotContains(t, ed.get("/admin").Body, `id="ai-proposals"`)
}

// 記事一覧: 変更案がある記事に印（編集画面の差分への入口）を付け、「変更案あり」で案がある記事だけに絞る。
// 絞り込みは状態のタブ・件数にも効き、タブを指定しなければ案がある最初のタブを開く。もう一度押すと外れる。
func TestArticleListProposalMarkerAndFilter(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	withProposal := seedArticle(t, env.db, article.Article{Title: "案のある公開記事", Slug: "with-proposal", ContentMarkdown: "本文", Status: article.StatusPublished})
	plain := seedArticle(t, env.db, article.Article{Title: "案のない公開記事", Slug: "plain", ContentMarkdown: "本文", Status: article.StatusPublished})
	seedArticle(t, env.db, article.Article{Title: "案のない下書き", Slug: "draft", ContentMarkdown: "本文", Status: article.StatusDraft})
	seedProposalRow(t, env.db, mcp.Proposal{ID: "p1", ArticleID: withProposal, ProposedBy: studentA.ID, CreatedAt: time.Now().UTC(),
		Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})

	body := ed.get("/admin/articles?status=published").Body
	row := rowHTML(t, body, withProposal)
	expectContains(t, row, `data-proposal-marker`, `href="/admin/articles/`+withProposal+`/edit#article-proposal"`, ">変更案あり<")
	expectNotContains(t, rowHTML(t, body, plain), "data-proposal-marker")
	expectContains(t, body, `id="proposal-filter"`, `&proposals=1`, ">変更案あり<")
	expectNotContains(t, proposalFilterTag(t, body), `aria-current="true"`)

	// 絞り込み: 状態を指定しなければ、案がある「公開中」のタブを開き、案のある記事だけを並べる。
	filtered := ed.get("/admin/articles?proposals=1")
	expectStatus(t, filtered, http.StatusOK)
	expectContains(t, proposalFilterTag(t, filtered.Body), `aria-current="true"`)
	expectContains(t, filtered.Body, "案のある公開記事", `<input type="hidden" name="proposals" value="1">`,
		`href="/admin/articles?status=published&proposals=1" role="tab" aria-selected="true"`)
	expectNotContains(t, filtered.Body, "案のない公開記事", "案のない下書き")

	// 解除のリンクは絞り込みを外し、今のタブに戻る。
	expectContains(t, filtered.Body, `href="/admin/articles?kind=post&status=published"`)

	// 書き手の一覧でも印を出す。
	expectContains(t, rowHTML(t, env.loggedIn(studentB).get("/admin/articles?status=published").Body, withProposal), "data-proposal-marker")

	// AI 機能が OFF なら、印も絞り込みも出さない（?proposals=1 は無視する）。
	if err := env.server.putSetting(settingAIEnabled, formatAIEnabled(false)); err != nil {
		t.Fatal(err)
	}
	off := ed.get("/admin/articles?status=published&proposals=1").Body
	expectNotContains(t, off, "data-proposal-marker", `id="proposal-filter"`)
	expectContains(t, off, "案のない公開記事")
}

// proposalFilterTag は記事一覧の HTML から「変更案あり」のリンク（<a id="proposal-filter" …>）の開始タグを切り出す。
func proposalFilterTag(t *testing.T, body string) string {
	t.Helper()
	start := strings.Index(body, `id="proposal-filter"`)
	if start < 0 {
		t.Fatal("proposal filter not found")
	}
	return body[start : start+strings.Index(body[start:], ">")]
}

// rowHTML は記事一覧の HTML から記事 id の行（<tr ... data-article-id="id">…</tr>）を切り出す。
func rowHTML(t *testing.T, body, id string) string {
	t.Helper()
	start := strings.Index(body, `data-article-id="`+id+`"`)
	if start < 0 {
		t.Fatalf("row %s not found", id)
	}
	end := strings.Index(body[start:], "</tr>")
	return body[start : start+end]
}

// newLivePair は PC と公開サーバーの両方に、同じ ID の公開中の記事を置く（PC から公開サーバーへ公開した記事）。
func newLivePair(t *testing.T, e *remoteEnv, id, title, content string) {
	t.Helper()
	newLivePairWith(t, e, article.Article{ID: id, Title: title, Slug: id, ContentMarkdown: content, Status: article.StatusPublished,
		AuthorID: studentA.ID})
}

// newLivePairWith は PC と公開サーバーの両方に同じ公開中の記事 a を置き、PC から公開したときと同じく、公開サーバーの
// 更新日時と送った版の印を PC の記事に残す（PC の記事は公開サーバーと同じ版）。送ったのは1時間前とする。
func newLivePairWith(t *testing.T, e *remoteEnv, a article.Article) {
	t.Helper()
	if a.Status == article.StatusPublished && a.PublishedAt == nil {
		past := time.Date(2020, 1, 1, 10, 0, 0, 0, time.UTC)
		a.PublishedAt = &past
	}
	seedArticle(t, e.local.db, a)
	seedArticle(t, e.remote.db, a)
	sent := time.Now().UTC().Add(-time.Hour)
	if _, err := e.remote.db.Exec(`UPDATE articles SET updated_at = ? WHERE id = ?`, sent, a.ID); err != nil {
		t.Fatal(err)
	}
	w, err := e.local.server.remoteSyncArticle(t.Context(), e.local.mustGetArticle(a.ID))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.local.db.Exec("UPDATE articles SET remote_fingerprint=?, remote_updated_at=? WHERE id=?", w.fingerprint(), sent, a.ID); err != nil {
		t.Fatal(err)
	}

}

// 公開サーバー: 公開中の記事への案は、fetch_pending の proposals で返す（予約中の記事・案の無い記事は入れない）。どの一覧も
// 案は概要（誰の・どの接続の・どの項目を変える案か）だけで、案の中身と proposals の記事の本文は返さない。中身と記事の版は
// fetch_proposal で1件ずつ返す。
func TestSyncFetchPendingReturnsLiveProposals(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	newLivePair(t, e, "live-1", "公開中の記事", "一\n二\n三")
	seedArticle(t, e.remote.db, article.Article{ID: "live-plain", Title: "案の無い記事", Slug: "live-plain", ContentMarkdown: "本文",
		Status: article.StatusPublished})
	future := time.Now().UTC().Add(48 * time.Hour)
	seedArticle(t, e.remote.db, article.Article{ID: "sched-1", Title: "予約中の記事", Slug: "sched-1", ContentMarkdown: "本文",
		Status: article.StatusPublished, PublishedAt: &future})
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: "rp1", ArticleID: "live-1", ProposedBy: studentA.ID, Connection: "Claude（山田）",
		CreatedAt: time.Now().UTC().Truncate(time.Second), Changes: mcp.ProposalChanges{ContentMarkdown: newTitle("一\nAI の二\n三")}})
	e.remote.seedProposal("sched-1", "rp-sched", mcp.ProposalChanges{Title: newTitle("AI の題")})

	review := seedArticle(t, e.remote.db, article.Article{ID: "review-1", Title: "校閲待ち", Slug: "review-1", ContentMarkdown: "原稿",
		Status: article.StatusReview})
	e.remote.seedProposal(review, "rp-review", mcp.ProposalChanges{ContentMarkdown: newTitle("AI の原稿")})

	ctx := context.Background()
	cfg := e.local.server.loadRemoteConfig()
	queue, err := fetchRemoteQueue(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(queue.Proposals) != 1 || queue.Proposals[0].ID != "live-1" || queue.Proposals[0].ContentMarkdown != "" {
		t.Fatalf("proposals = %+v", queue.Proposals)
	}
	pp := queue.Proposals[0].PendingProposal
	if pp == nil || pp.ID != "rp1" || pp.ProposedBy != "山田" || pp.Connection != "Claude（山田）" || !pp.HasContent ||
		pp.ContentMarkdown != "" || pp.HasTitle {
		t.Errorf("pending proposal summary = %+v", pp)
	}
	if s := findPending(queue.Scheduled, "sched-1"); s == nil || s.PendingProposal == nil || s.PendingProposal.Title != "" {
		t.Errorf("scheduled article = %+v", s)
	}
	if r := findPending(queue.Articles, review); r == nil || r.ContentMarkdown != "原稿" || r.PendingProposal == nil ||
		r.PendingProposal.ID != "rp-review" || r.PendingProposal.ContentMarkdown != "" {
		t.Errorf("review article = %+v", r)
	}

	// fetch_proposal は1件の中身と版を返す（読むだけ）。
	var one SyncProposalResponse
	if err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionFetchProposal, ArticleID: "live-1"}, &one); err != nil {
		t.Fatal(err)
	}
	if a := one.Article; a.ContentMarkdown != "一\n二\n三" || a.PendingProposal == nil || a.PendingProposal.ContentMarkdown != "一\nAI の二\n三" ||
		a.Version == "" {
		t.Errorf("fetch_proposal = %+v (%+v)", a, a.PendingProposal)
	}
	var re *remoteError
	if err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionFetchProposal, ArticleID: "live-plain"}, nil); !errors.As(err, &re) ||
		re.Status != http.StatusNotFound {
		t.Errorf("fetch_proposal without a proposal = %v", err)
	}
}

// 権限: 公開中の記事の案を、書き手は反映・破棄できず、編集画面は「確認を待っています」を出す。編集者は差分を確かめて反映・
// 破棄できる。公開サーバーの案を受け取れるのは、校閲待ちを読める招待（編集者・管理者）だけ。
func TestLiveProposalPermissions(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	id := seedArticle(t, env.db, article.Article{Title: "公開中の記事", Slug: "live", ContentMarkdown: "本文", Status: article.StatusPublished,
		AuthorID: studentB.ID})
	seedProposalRow(t, env.db, mcp.Proposal{ID: proposalA, ArticleID: id, ProposedBy: studentA.ID, CreatedAt: time.Now().UTC(),
		Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})

	writer := env.loggedIn(studentB)
	edit := writer.get("/admin/articles/" + id + "/edit")
	expectStatus(t, edit, http.StatusOK)
	expectContains(t, edit.Body, `id="article-proposal-waiting"`)
	expectNotContains(t, edit.Body, `id="article-proposal"`)
	expectStatus(t, writer.postForm("/admin/articles/"+id+"/proposal/discard", url.Values{"proposal_id": {proposalA}}), http.StatusForbidden)
	if loadProposal(t, env.db, id) == nil {
		t.Fatal("writer discarded a proposal on a published article")
	}

	// 書き手が開いたときの編集ロックを外してから、編集者が開く。
	if err := lock.NewLocker(env.db, 0).Release(context.Background(), id, studentB.ID); err != nil {
		t.Fatal(err)
	}
	editor := env.loggedIn(chief)
	body, pid, _ := openProposal(t, editor, id)
	expectContains(t, body, "山田さんがAIアプリから作成")
	expectRedirect(t, editor.postForm("/admin/articles/"+id+"/proposal/discard", url.Values{"proposal_id": {pid}}),
		"/admin/articles/"+id+"/edit?flash=proposal_discarded")
	if loadProposal(t, env.db, id) != nil {
		t.Error("editor could not discard")
	}

	// 書き手の招待では公開サーバーの案を取り込めない（resolve_proposal は校閲待ちを読める立場だけ）。
	r := newSyncEnv(t)
	sid := seedArticle(t, r.db, article.Article{Title: "公開中", Slug: "live", ContentMarkdown: "本文", Status: article.StatusPublished})
	r.seedProposal(sid, "rp1", mcp.ProposalChanges{Title: newTitle("AI の題")})
	cfg := remoteConfig{URL: r.srv.URL, SyncPath: r.server.cfg.SyncAPIPath, Token: r.token("yamada", auth.RoleWriter)}
	err := callRemote(context.Background(), cfg, SyncRequest{Action: SyncActionResolveProposal, ArticleID: sid,
		ProposalAction: SyncProposalDiscard, ProposalID: "rp1"}, nil)
	var re *remoteError
	if !errors.As(err, &re) || re.Status != http.StatusForbidden || !r.hasProposal(sid) {
		t.Errorf("writer resolve_proposal = %v (proposal left %v)", err, r.hasProposal(sid))
	}
}
