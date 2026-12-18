package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
)

// 公開サーバーの同期 API が AI アプリの変更案を扱うときの条件を、同期 API に直接要求を送って確かめる。PC の画面からの流れは
// remote_proposals_test.go で確かめる。

// seedFullProposal は公開サーバーに、接続名などを決めた変更案 p を置く。
func (e *syncEnv) seedFullProposal(p mcp.Proposal) {
	e.t.Helper()
	seedProposalRow(e.t, e.db, p)
}

// fetchProposal は fetch_proposal で記事 id と届いている案の中身・記事の版を読む。
func (e *syncEnv) fetchProposal(tok, id string) SyncPendingArticle {
	e.t.Helper()
	rec := e.call(tok, SyncRequest{Action: SyncActionFetchProposal, ArticleID: id})
	if rec.Code != http.StatusOK {
		e.t.Fatalf("fetch_proposal %s = %d %s", id, rec.Code, rec.Body)
	}
	var out SyncProposalResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		e.t.Fatal(err)
	}
	return out.Article
}

// resolve は resolve_proposal を送る。
func (e *syncEnv) resolve(tok, id, action, proposalID, version string) (int, string) {
	rec := e.call(tok, SyncRequest{Action: SyncActionResolveProposal, ArticleID: id, ProposalAction: action,
		ProposalID: proposalID, BaseVersion: version})
	return rec.Code, rec.Body.String()
}

// storedRevision は記事の版の履歴の1件。
type storedRevision struct {
	Title    string `db:"title"`
	Content  string `db:"content_markdown"`
	Comment  string `db:"comment"`
	AuthorID string `db:"author_id"`
}

// 記事の版は保存のたびに変わる。同じ時刻（秒未満まで同じ）に2回保存されても、中身が違えば違う版になる。
func TestSyncArticleVersionChangesOnEverySave(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	v1 := syncArticleVersion(at, "題", "", "本文", "", "")
	if v1 != syncArticleVersion(at, "題", "", "本文", "", "") {
		t.Error("same article gave different versions")
	}
	for _, v := range []string{
		syncArticleVersion(at, "題", "", "本文を直した", "", ""),
		syncArticleVersion(at, "題を直した", "", "本文", "", ""),
		syncArticleVersion(at, "題", "抜粋", "本文", "", ""),
		syncArticleVersion(at, "題", "", "本文", "/uploads/image.webp", ""),
		syncArticleVersion(at.Add(time.Millisecond), "題", "", "本文", "", ""),
		syncArticleVersion(at, "題", "", "本文", "", "原文の印"),
	} {
		if v == v1 {
			t.Errorf("version did not change: %s", v)
		}
	}
}

func TestSyncProposalFeaturedImageDetails(t *testing.T) {
	t.Parallel()
	r := newSyncEnv(t)
	const current = "/uploads/current.webp"
	id := seedArticle(t, r.db, article.Article{Title: "公開中", Slug: "live", FeaturedImage: current, Status: article.StatusPublished})
	tok := r.token("佐藤", auth.RoleEditor)
	for _, proposed := range []string{"/uploads/proposed.webp", ""} {
		r.seedProposal(id, "image", mcp.ProposalChanges{FeaturedImage: strPtr(proposed)})
		listed := r.call(tok, SyncRequest{Action: SyncActionFetchPending})
		var pending SyncPendingResponse
		if err := json.Unmarshal(listed.Body.Bytes(), &pending); listed.Code != http.StatusOK || err != nil {
			t.Fatalf("fetch_pending = %d %s (%v)", listed.Code, listed.Body, err)
		}
		if p := findPending(pending.Proposals, id); p == nil || p.PendingProposal == nil || p.PendingProposal.ID != "image" {
			t.Fatalf("fetch_pending missing proposal summary: %+v", p)
		}
		expectNotContains(t, listed.Body.String(), `"has_featured_image"`, `"featured_image"`, `"/uploads/proposed.webp"`)

		fetched := r.call(tok, SyncRequest{Action: SyncActionFetchProposal, ArticleID: id})
		if fetched.Code != http.StatusOK {
			t.Fatalf("fetch_proposal = %d %s", fetched.Code, fetched.Body)
		}
		expectContains(t, fetched.Body.String(), `"featured_image_url":"`+current+`"`, `"has_featured_image":true`)
		if proposed == "" {
			expectNotContains(t, fetched.Body.String(), `"featured_image"`)
		} else {
			expectContains(t, fetched.Body.String(), `"featured_image":"`+proposed+`"`)
		}
	}
}

func TestSyncResolveProposalConflictsWhenOnlyFeaturedImageChanges(t *testing.T) {
	t.Parallel()
	r := newSyncEnv(t)
	id := seedArticle(t, r.db, article.Article{Title: "公開中", Slug: "live", FeaturedImage: "/uploads/original.webp", Status: article.StatusPublished})
	r.seedProposal(id, "image", mcp.ProposalChanges{FeaturedImage: strPtr("/uploads/proposed.webp")})
	tok := r.token("佐藤", auth.RoleEditor)
	shown := r.fetchProposal(tok, id)

	const updated = "/uploads/updated.webp"
	if _, err := r.db.Exec(`UPDATE articles SET featured_image_url = ? WHERE id = ?`, updated, id); err != nil {
		t.Fatal(err)
	}
	code, body := r.resolve(tok, id, SyncProposalAccept, "image", shown.Version)
	var conflict SyncConflictResponse
	if err := json.Unmarshal([]byte(body), &conflict); code != http.StatusConflict || err != nil || conflict.Code != SyncConflictCode || conflict.Article.imageURL() != updated {
		t.Fatalf("stale accept = %d %s (%v)", code, body, err)
	}
	if a := r.getArticle(id); a.FeaturedImage != updated || !r.hasProposal(id) {
		t.Errorf("stale accept left image %q and proposal %v", a.FeaturedImage, r.hasProposal(id))
	}
}

// resolve_proposal の accept は、差分を見せたときの記事の版を確かめる。その後に記事が保存されていれば（同じ秒の中の2回目の
// 保存でも）、案を残したまま 409（code: conflict。今の記事の内容つき）を返し、何も変えない。今の版なら、案で変える項目だけを
// 書き換え、案を消し、反映する前と後の版を残す（後の版のメモに AI 接続の名前、記録者は反映した人）。
func TestSyncResolveProposalChecksExactVersion(t *testing.T) {
	t.Parallel()
	r := newSyncEnv(t)
	id := seedArticle(t, r.db, article.Article{Title: "公開中", Slug: "live", ContentMarkdown: "最初の本文", Status: article.StatusPublished})
	r.seedFullProposal(mcp.Proposal{ID: "rp1", ArticleID: id, Kind: mcp.ProposalEdit, ProposedBy: studentA.ID, Connection: "Claude（山田）",
		CreatedAt: time.Now().UTC().Truncate(time.Second), Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})
	tok := r.token("佐藤", auth.RoleEditor)
	shown := r.fetchProposal(tok, id)

	// 差分を見せた後に、ほかの PC が同じ時刻のまま本文だけを直した（更新日時では見分けられない2回目の保存）。
	at := r.getArticle(id).UpdatedAt
	if _, err := r.db.Exec(`UPDATE articles SET content_markdown = ?, updated_at = ? WHERE id = ?`, "ほかの PC が直した本文", at, id); err != nil {
		t.Fatal(err)
	}
	code, body := r.resolve(tok, id, SyncProposalAccept, "rp1", shown.Version)
	if code != http.StatusConflict {
		t.Fatalf("stale accept = %d %s", code, body)
	}
	var sc SyncConflictResponse
	if err := json.Unmarshal([]byte(body), &sc); err != nil || sc.Code != SyncConflictCode || sc.Article.ContentMarkdown != "ほかの PC が直した本文" {
		t.Errorf("conflict body = %+v, %v", sc, err)
	}
	if a := r.getArticle(id); a.Title != "公開中" || a.ContentMarkdown != "ほかの PC が直した本文" || !r.hasProposal(id) {
		t.Errorf("stale accept changed the article or dropped the proposal: %+v (proposal %v)", a, r.hasProposal(id))
	}

	// 今の版を見てから取り込むと、案のタイトルだけが入り、ほかの PC の本文は残る。応答は反映した後の記事と版。
	latest := r.fetchProposal(tok, id)
	if latest.Version == shown.Version {
		t.Fatal("version did not change after the save")
	}
	code, body = r.resolve(tok, id, SyncProposalAccept, "rp1", latest.Version)
	if code != http.StatusOK {
		t.Fatalf("accept = %d %s", code, body)
	}
	var out SyncResolveProposalResponse
	if err := json.Unmarshal([]byte(body), &out); err != nil || out.Article.Title != "AI の題" || out.Article.PendingProposal != nil ||
		out.Article.Version == "" || out.Article.Version == latest.Version {
		t.Errorf("accept response = %+v, %v", out, err)
	}
	if a := r.getArticle(id); a.Title != "AI の題" || a.ContentMarkdown != "ほかの PC が直した本文" || a.Status != article.StatusPublished || r.hasProposal(id) {
		t.Errorf("after accept = %+v (proposal %v)", a, r.hasProposal(id))
	}
	var revs []storedRevision
	if err := r.db.Select(&revs, `SELECT title, content_markdown, comment, author_id FROM article_revisions WHERE article_id = ? ORDER BY revision_num`, id); err != nil {
		t.Fatal(err)
	}
	if len(revs) != 2 || revs[0].Title != "公開中" || revs[1].Title != "AI の題" || !strings.Contains(revs[1].Comment, "Claude（山田）") ||
		revs[1].AuthorID == studentA.ID || revs[1].AuthorID != revs[0].AuthorID {
		t.Fatalf("revisions = %+v", revs)
	}
	var saver string
	if err := r.db.Get(&saver, `SELECT display_name FROM users WHERE id = ?`, revs[1].AuthorID); err != nil || saver != "佐藤" {
		t.Errorf("revision saver = %q, %v", saver, err)
	}
}

// 同じ招待（同じ人の2台の PC、2回押したボタン）から同じ案の取り込みが同時に届いても、反映されるのは1回だけ。ほかは何も変えずに
// 404（もう無い）か 409 を返す。
func TestSyncResolveProposalSameInviteRace(t *testing.T) {
	t.Parallel()
	r := newSyncEnv(t)
	id := seedArticle(t, r.db, article.Article{Title: "公開中", Slug: "live", ContentMarkdown: "本文", Status: article.StatusPublished})
	r.seedFullProposal(mcp.Proposal{ID: "rp1", ArticleID: id, Kind: mcp.ProposalEdit, ProposedBy: studentA.ID, Connection: "Claude（山田）",
		CreatedAt: time.Now().UTC(), Changes: mcp.ProposalChanges{ContentMarkdown: newTitle("AI の本文")}})
	tok := r.token("佐藤", auth.RoleEditor)
	version := r.fetchProposal(tok, id).Version

	const n = 6
	codes := make([]int, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			codes[i], _ = r.resolve(tok, id, SyncProposalAccept, "rp1", version)
		}()
	}
	close(start)
	wg.Wait()
	ok := 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusNotFound, http.StatusConflict:
		default:
			t.Errorf("unexpected status %d in %v", c, codes)
		}
	}
	if ok != 1 {
		t.Fatalf("accepted %d times: %v", ok, codes)
	}
	var applied int
	if err := r.db.Get(&applied, `SELECT COUNT(*) FROM article_revisions WHERE article_id = ? AND comment LIKE ?`, id, "%Claude（山田）%"); err != nil {
		t.Fatal(err)
	}
	if a := r.getArticle(id); a.ContentMarkdown != "AI の本文" || r.hasProposal(id) || applied != 1 {
		t.Errorf("after race: %+v (proposal %v, applied revisions %d)", a, r.hasProposal(id), applied)
	}
}

// 先に反映・破棄された案はもう無いため 404、新しい案に置き換わっていれば 409 を返し、どちらも記事と今の案を変えない
// （「反映しました」とは答えない）。
func TestSyncResolveProposalAlreadyResolved(t *testing.T) {
	t.Parallel()
	r := newSyncEnv(t)
	id := seedArticle(t, r.db, article.Article{Title: "公開中", Slug: "live", ContentMarkdown: "本文", Status: article.StatusPublished})
	r.seedProposal(id, "rp1", mcp.ProposalChanges{Title: newTitle("AI の題")})
	tok := r.token("佐藤", auth.RoleEditor)
	version := r.fetchProposal(tok, id).Version

	if code, body := r.resolve(tok, id, SyncProposalDiscard, "rp1", ""); code != http.StatusOK {
		t.Fatalf("discard = %d %s", code, body)
	}
	if code, body := r.resolve(tok, id, SyncProposalAccept, "rp1", version); code != http.StatusNotFound || strings.Contains(body, `"proposal_action"`) {
		t.Errorf("accept after discard = %d %s", code, body)
	}
	if code, _ := r.resolve(tok, id, SyncProposalDiscard, "rp1", ""); code != http.StatusNotFound {
		t.Errorf("second discard = %d", code)
	}
	if a := r.getArticle(id); a.Title != "公開中" {
		t.Errorf("article changed: %+v", a)
	}

	// 確かめた案（rp1）の後に新しい案（rp2）が届いていたら、どちらの操作も rp2 を残して断る。
	r.seedProposal(id, "rp2", mcp.ProposalChanges{Title: newTitle("AI の新しい題")})
	for _, action := range []string{SyncProposalAccept, SyncProposalDiscard} {
		code, body := r.resolve(tok, id, action, "rp1", r.fetchProposal(tok, id).Version)
		if code != http.StatusConflict || strings.Contains(body, SyncConflictCode) {
			t.Errorf("%s of a replaced proposal = %d %s", action, code, body)
		}
	}
	if p := loadProposal(t, r.db, id); p == nil || p.ID != "rp2" || r.getArticle(id).Title != "公開中" {
		t.Errorf("replaced proposal handling changed something: %+v", p)
	}
}

// 予約中の記事に案を取り込んでも、予約の日時と状態はそのまま。
func TestSyncResolveProposalKeepsSchedule(t *testing.T) {
	t.Parallel()
	r := newSyncEnv(t)
	at := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
	id := seedArticle(t, r.db, article.Article{Title: "予約中", Slug: "sched", ContentMarkdown: "本文", Status: article.StatusPublished, PublishedAt: &at})
	r.seedProposal(id, "rp1", mcp.ProposalChanges{Title: newTitle("AI の題")})
	tok := r.token("佐藤", auth.RoleEditor)
	if code, body := r.resolve(tok, id, SyncProposalAccept, "rp1", r.fetchProposal(tok, id).Version); code != http.StatusOK {
		t.Fatalf("accept = %d %s", code, body)
	}
	a := r.getArticle(id)
	if a.Title != "AI の題" || a.Status != article.StatusPublished || a.PublishedAt == nil || !a.PublishedAt.Equal(at) {
		t.Errorf("scheduled article after accept = %+v (published_at %v)", a, a.PublishedAt)
	}
}

// 確かめた案の ID と（取り込みでは）記事の版は必須。無ければ何も変えずに、「要求が正しくない」（400 の invalid_request）
// として欠けた項目を伝える。版の違いではない（同期 API が版を確かめる）ため、PC の SORUS の更新は案内しない。
func TestSyncResolveProposalRequiresProposalAndVersion(t *testing.T) {
	t.Parallel()
	r := newSyncEnv(t)
	id := seedArticle(t, r.db, article.Article{Title: "公開中", Slug: "live", ContentMarkdown: "本文", Status: article.StatusPublished})
	r.seedProposal(id, "rp1", mcp.ProposalChanges{Title: newTitle("AI の題")})
	tok := r.token("佐藤", auth.RoleEditor)
	version := r.fetchProposal(tok, id).Version
	for _, tc := range []struct{ action, pid, version, missing string }{
		{SyncProposalAccept, "rp1", "", "base_version"},
		{SyncProposalAccept, "", version, "proposal_id"},
		{SyncProposalDiscard, "", "", "proposal_id"},
	} {
		code, body := r.resolve(tok, id, tc.action, tc.pid, tc.version)
		if code != http.StatusBadRequest || !strings.Contains(body, `"code":"`+remoteCodeInvalidRequest+`"`) ||
			!strings.Contains(body, tc.missing) || strings.Contains(body, "更新") || strings.Contains(body, "古い") {
			t.Errorf("%+v = %d %s, want invalid_request naming %s without asking to update SORUS", tc, code, body, tc.missing)
		}
	}
	if a := r.getArticle(id); a.Title != "公開中" || !r.hasProposal(id) {
		t.Errorf("rejected request changed something: %+v (proposal %v)", a, r.hasProposal(id))
	}
}
