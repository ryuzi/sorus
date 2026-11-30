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
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	expectNotContains(t, ed.get("/admin").Body, `id="ai-proposals"`, "AI からの変更案が")

	live := seedArticle(t, env.db, article.Article{Title: "公開中のお知らせ", Slug: "live-news", ContentMarkdown: "本文", Status: article.StatusPublished})
	review := seedArticle(t, env.db, article.Article{Title: "校閲待ちの記事", Slug: "in-review", ContentMarkdown: "本文", Status: article.StatusReview})
	trashed := seedArticle(t, env.db, article.Article{Title: "ゴミ箱の記事", Slug: "trashed", ContentMarkdown: "本文", Status: article.StatusDeleted})
	now := time.Now().UTC().Truncate(time.Second)
	seedProposalRow(t, env.db, mcp.Proposal{ID: "p-live", ArticleID: live, ProposedBy: studentA.ID, Connection: "Claude（山田）",
		CreatedAt: now.Add(-time.Hour), Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})
	seedProposalRow(t, env.db, mcp.Proposal{ID: "p-review", ArticleID: review, Remote: true, ProposedByName: "田中",
		Connection: "ChatGPT", CreatedAt: now, Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})
	seedProposalRow(t, env.db, mcp.Proposal{ID: "p-trash", ArticleID: trashed, ProposedBy: studentA.ID, CreatedAt: now,
		Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})

	sec := sectionHTML(t, ed.get("/admin").Body, "ai-proposals")
	expectContains(t, sec, "AI からの変更案が 2 件あります", `class="help-tip"`,
		`href="/admin/articles/`+live+`/edit#article-proposal"`, "公開中のお知らせ", "山田さん・Claude（山田）・",
		`href="/admin/articles/`+review+`/edit#article-proposal"`, "校閲待ちの記事", "田中さん・ChatGPT・公開サーバー経由・",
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
	expectContains(t, en, "Change proposals from AI apps: 2", "via the publish server", "View in the article list", " · ")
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
// 更新日時を PC の記事に残す（PC の記事は公開サーバーと同じ版）。
func newLivePairWith(t *testing.T, e *remoteEnv, a article.Article) {
	t.Helper()
	seedArticle(t, e.local.db, a)
	seedArticle(t, e.remote.db, a)
	if err := e.local.server.articles.SetRemoteUpdatedAt(context.Background(), a.ID, e.remote.getArticle(a.ID).UpdatedAt); err != nil {
		t.Fatal(err)
	}
}

// 公開サーバー: 公開中の記事への案は、fetch_pending の proposals で返す（予約中の記事・案の無い記事は入れない）。案の中身は
// 今の記事に重ねた値と、誰の・どの接続の案か。server_info は proposals に対応していると答える。
func TestSyncFetchPendingReturnsLiveProposals(t *testing.T) {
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

	ctx := context.Background()
	cfg := e.local.server.loadRemoteConfig()
	queue, err := fetchRemoteQueue(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(queue.Proposals) != 1 || queue.Proposals[0].ID != "live-1" {
		t.Fatalf("proposals = %+v", queue.Proposals)
	}
	pp := queue.Proposals[0].PendingProposal
	if pp == nil || pp.ID != "rp1" || pp.ProposedBy != "山田" || pp.Connection != "Claude（山田）" || !pp.HasContent ||
		pp.ContentMarkdown != "一\nAI の二\n三" || pp.HasTitle {
		t.Errorf("pending proposal = %+v", pp)
	}
	if findPending(queue.Scheduled, "sched-1") == nil {
		t.Errorf("scheduled article missing from scheduled: %+v", queue.Scheduled)
	}

	var info SyncServerInfoResponse
	if err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionServerInfo}, &info); err != nil || !info.Proposals {
		t.Errorf("server_info = %+v, %v", info, err)
	}

	// 既存の項目の形は変えない（古い PC は proposals を読まずに今までどおり動く）。
	var legacy struct {
		Action    string            `json:"action"`
		Articles  []json.RawMessage `json:"articles"`
		Scheduled []json.RawMessage `json:"scheduled"`
	}
	raw, err := json.Marshal(queue)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &legacy); err != nil || legacy.Action != SyncActionFetchPending || legacy.Articles == nil || len(legacy.Scheduled) != 1 {
		t.Errorf("legacy view = %+v, %v", legacy, err)
	}
}

// PC: 公開サーバーの公開中の記事への案は、ダッシュボードが一覧を読み直したとき（POST）に PC の同じ記事に写り、
// ダッシュボード・「届いた原稿」・編集画面の差分に出る。編集画面で反映して保存すると、PC の記事が変わり、いつもどおり
// 公開サーバーへ公開され、案は PC と公開サーバーの両方から消える。
func TestRemoteLiveProposalAppliedOnPC(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "一\n二\n三")
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: proposalA, ArticleID: id, ProposedBy: studentA.ID, Connection: "Claude（山田）",
		CreatedAt: time.Now().UTC().Truncate(time.Second),
		Changes:   mcp.ProposalChanges{Title: newTitle("AI の題"), ContentMarkdown: newTitle("一\nAI の二\n三")}})

	// ダッシュボードの一覧を読み直すと写り、ダッシュボードに読み直しを知らせる。2回目は変わらない。
	var pending struct {
		ProposalsChanged bool `json:"proposals_changed"`
	}
	expectStatus(t, ed.postJSON("/admin/remote/pending", nil, &pending), http.StatusOK)
	if !pending.ProposalsChanged {
		t.Error("first load did not report proposals_changed")
	}
	p := loadProposal(t, e.local.db, id)
	if p == nil || p.ID != proposalA || !p.Remote || p.ProposedByName != "山田" || p.Connection != "Claude（山田）" ||
		p.Changes.Title == nil || *p.Changes.Title != "AI の題" {
		t.Fatalf("mirrored proposal = %+v", p)
	}
	expectStatus(t, ed.postJSON("/admin/remote/pending", nil, &pending), http.StatusOK)
	if pending.ProposalsChanged {
		t.Error("second load reported proposals_changed")
	}
	if a := e.local.mustGetArticle(id); a.Title != "公開中の記事" {
		t.Errorf("local article changed by mirroring: %+v", a)
	}

	// ダッシュボード・「届いた原稿」に出る。届いた原稿は編集画面の差分へ案内する（その場で公開サーバーに反映しない）。
	expectContains(t, sectionHTML(t, ed.get("/admin").Body, "ai-proposals"), "AI からの変更案が 1 件あります",
		"山田さん・Claude（山田）・公開サーバー経由・", `href="/admin/articles/`+id+`/edit#article-proposal"`)
	inbox := sectionHTML(t, ed.get("/admin/manuscripts").Body, "manuscript-proposals")
	expectContains(t, inbox, "公開中・予約中の記事への変更案（1件）", `data-id="`+id+`" data-status="published"`, `data-pill="proposal"`,
		`href="/admin/articles/`+id+`/edit#article-proposal" data-proposal-edit`, "山田さん・Claude（山田）・")
	expectNotContains(t, inbox, `data-proposal-template="`+id+`"`, "data-proposal-remote-only")

	// 編集画面で差分を確かめ、反映して保存する（公開中のまま）。
	body, pid, base := openProposal(t, ed, id)
	expectContains(t, body, "山田さんがAIアプリから作成")
	if pid != proposalA {
		t.Fatalf("proposal id in editor = %q", pid)
	}
	a := e.local.mustGetArticle(id)
	res := ed.postForm("/admin/articles/"+id, proposalForm(a, "AI の題", "一\nAI の二\n三", pid, base, actionSave))
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("save = %d\n%.2000s", res.StatusCode, res.Body)
	}
	if got := e.local.mustGetArticle(id); got.Title != "AI の題" || got.ContentMarkdown != "一\nAI の二\n三" || got.Status != article.StatusPublished {
		t.Errorf("local article after apply = %+v", got)
	}
	if loadProposal(t, e.local.db, id) != nil || e.remote.hasProposal(id) {
		t.Errorf("proposal left: local %v remote %v", loadProposal(t, e.local.db, id), e.remote.hasProposal(id))
	}
	if ra := e.remote.getArticle(id); ra.Title != "AI の題" || ra.ContentMarkdown != "一\nAI の二\n三" || ra.Status != article.StatusPublished {
		t.Errorf("publish server article after apply = %+v", ra)
	}
	if done, _ := e.local.server.remoteProposalDone(context.Background(), id); done != "" {
		t.Errorf("done mark left: %q", done)
	}
	expectNotContains(t, ed.get("/admin").Body, `id="ai-proposals"`)
	expectNotContains(t, ed.get("/admin/manuscripts").Body, `id="manuscript-proposals"`)
}

// PC で写した案を破棄すると、公開サーバーの案も消え、記事はどちらも変わらない。公開サーバーにつながらないときは
// 印を残し、次に一覧を読み直したときに写し直さず、公開サーバーの案を消し直す。
func TestRemoteLiveProposalDiscardedOnBothSides(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "本文")
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: "rp1", ArticleID: id, ProposedBy: studentA.ID, CreatedAt: time.Now().UTC(),
		Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})
	refreshProposals(t, ed)
	if p := loadProposal(t, e.local.db, id); p == nil || p.ID != "rp1" {
		t.Fatalf("not mirrored: %+v", p)
	}

	// 公開サーバーにつながらない間に破棄する: PC の案は消え、印が残る。
	cfg := e.local.server.loadRemoteConfig()
	broken := cfg
	broken.URL = "http://127.0.0.1:1"
	if err := e.local.server.saveRemoteConfig(broken); err != nil {
		t.Fatal(err)
	}
	expectRedirect(t, ed.postForm("/admin/articles/"+id+"/proposal/discard", url.Values{"proposal_id": {"rp1"}}),
		"/admin/articles/"+id+"/edit?flash=proposal_discarded")
	if loadProposal(t, e.local.db, id) != nil || !e.remote.hasProposal(id) {
		t.Fatal("discard while offline did not keep the publish server proposal for retry")
	}
	if done, _ := e.local.server.remoteProposalDone(context.Background(), id); done != "rp1" {
		t.Fatalf("done mark = %q", done)
	}

	// つながったら、一覧を読み直したときに写し直さず、公開サーバーの案を消す。
	if err := e.local.server.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	refreshProposals(t, ed)
	page := ed.get("/admin/manuscripts")
	expectStatus(t, page, http.StatusOK)
	expectNotContains(t, page.Body, `id="manuscript-proposals"`)
	if loadProposal(t, e.local.db, id) != nil || e.remote.hasProposal(id) {
		t.Errorf("after retry: local %v remote %v", loadProposal(t, e.local.db, id), e.remote.hasProposal(id))
	}
	if done, _ := e.local.server.remoteProposalDone(context.Background(), id); done != "" {
		t.Errorf("done mark left after retry: %q", done)
	}
	if a, ra := e.local.mustGetArticle(id), e.remote.getArticle(id); a.Title != "公開中の記事" || ra.Title != "公開中の記事" {
		t.Errorf("articles changed by discard: local %q remote %q", a.Title, ra.Title)
	}

	// 公開サーバーで案が新しい案に置き換わったら、その案を写し直す。公開サーバーで消えた案の写しは消す。
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: "rp2", ArticleID: id, ProposedBy: studentA.ID, CreatedAt: time.Now().UTC(),
		Changes: mcp.ProposalChanges{Title: newTitle("AI の新しい題")}})
	refreshProposals(t, ed)
	if p := loadProposal(t, e.local.db, id); p == nil || p.ID != "rp2" {
		t.Fatalf("newer proposal not mirrored: %+v", p)
	}
	if _, err := mcp.DeleteProposal(context.Background(), e.remote.db, id, "rp2"); err != nil {
		t.Fatal(err)
	}
	refreshProposals(t, ed)
	if p := loadProposal(t, e.local.db, id); p != nil {
		t.Errorf("stale mirror left: %+v", p)
	}
}

// PC に同じ記事が無い公開中の記事への案は写さず、「届いた原稿」で差分を見て、公開サーバーの記事に直接反映・破棄する
// （すぐに公開中の記事が変わることを添えて）。
func TestRemoteLiveProposalWithoutLocalArticle(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "remote-only"
	seedArticle(t, e.remote.db, article.Article{ID: id, Title: "公開サーバーだけの記事", Slug: id, ContentMarkdown: "一\n二",
		Status: article.StatusPublished})
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: "rp1", ArticleID: id, ProposedBy: studentA.ID, CreatedAt: time.Now().UTC(),
		Changes: mcp.ProposalChanges{ContentMarkdown: newTitle("一\nAI の二")}})

	inbox := sectionHTML(t, ed.get("/admin/manuscripts").Body, "manuscript-proposals")
	expectContains(t, inbox, `data-proposal-open="`+id+`"`, `data-proposal-template="`+id+`"`, "data-proposal-remote-only",
		"公開サーバーの公開中の記事がすぐに変わります", `data-proposal-resolve="accept"`, `data-proposal-id="rp1"`, "AI の二")
	if loadProposal(t, e.local.db, id) != nil {
		t.Error("mirrored a proposal for an article this PC does not have")
	}
	var out struct {
		Action string `json:"action"`
	}
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/proposal",
		url.Values{"proposal_action": {"accept"}, "proposal_id": {"rp1"}}, &out), http.StatusOK)
	if ra := e.remote.getArticle(id); ra.ContentMarkdown != "一\nAI の二" || ra.Status != article.StatusPublished || e.remote.hasProposal(id) {
		t.Errorf("publish server after accept = %+v (proposal left %v)", ra, e.remote.hasProposal(id))
	}
}

// 古い公開サーバー（fetch_pending に proposals が無い）では何も写さず、PC にある写しも消さない。「届いた原稿」は今までどおり。
func TestRemoteProposalsOldServerCompatibility(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	newLivePair(t, e, "live-1", "公開中の記事", "本文")
	seedProposalRow(t, e.local.db, mcp.Proposal{ID: "rp-old", ArticleID: "live-1", Remote: true, CreatedAt: time.Now().UTC(),
		Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})
	old := &SyncPendingResponse{Action: SyncActionFetchPending, Articles: []SyncPendingArticle{},
		Drafts: []SyncPendingArticle{{ID: "live-1", Title: "公開中の記事", PendingProposal: &SyncProposalSummary{ID: "other"}}}}
	changed, err := e.local.server.refreshRemoteProposals(context.Background(), e.local.server.loadRemoteConfig(), old)
	if err != nil || changed {
		t.Fatalf("old server refresh = %v, %v", changed, err)
	}
	if entries, err := e.local.server.remoteProposalEntries(context.Background(), old); err != nil || len(entries) != 0 {
		t.Fatalf("old server entries = %+v, %v", entries, err)
	}
	if p := loadProposal(t, e.local.db, "live-1"); p == nil || p.ID != "rp-old" {
		t.Errorf("old server removed the local copy: %+v", p)
	}

	// 古い公開サーバーの応答（proposals の項目が無い JSON）を読んでも、Proposals は nil のまま（対応していないと分かる）。
	var decoded SyncPendingResponse
	if err := json.Unmarshal([]byte(`{"action":"fetch_pending","articles":[],"scheduled":[]}`), &decoded); err != nil || decoded.Proposals != nil {
		t.Errorf("old response decoded = %+v, %v", decoded, err)
	}
	// 新しい公開サーバーは案が無くても空の配列を返す（対応していると分かる）。
	ctx := context.Background()
	queue, err := fetchRemoteQueue(ctx, e.local.server.loadRemoteConfig())
	if err != nil || queue.Proposals == nil {
		t.Errorf("new server proposals = %#v, %v", queue, err)
	}
}

// 権限: 公開中の記事の案を、書き手は反映・破棄できず、編集画面は「確認を待っています」を出す。編集者は差分を確かめて反映・
// 破棄できる。公開サーバーの案を受け取れるのは、校閲待ちを読める招待（編集者・管理者）だけ。
func TestLiveProposalPermissions(t *testing.T) {
	env := newTestEnv(t)
	id := seedArticle(t, env.db, article.Article{Title: "公開中の記事", Slug: "live", ContentMarkdown: "本文", Status: article.StatusPublished,
		AuthorID: studentB.ID})
	seedProposalRow(t, env.db, mcp.Proposal{ID: proposalA, ArticleID: id, Remote: true, ProposedByName: "田中", CreatedAt: time.Now().UTC(),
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
	expectContains(t, body, "田中さんがAIアプリから作成")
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
