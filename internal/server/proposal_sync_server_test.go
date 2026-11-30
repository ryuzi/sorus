package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
)

// 公開サーバーの同期 API が変更案を扱うときの条件（独立レビューの指摘 1・2・13・15・18・23）を、同期 API に直接要求を
// 送って確かめる。PC の画面からの流れは remote_proposals_flow_test.go で確かめる。

// seedRemoteProposal は公開サーバーの記事 articleID に、接続名などを決めた変更案 p を置く。
func (e *syncEnv) seedFullProposal(p mcp.Proposal) {
	e.t.Helper()
	seedProposalRow(e.t, e.db, p)
}

// resolve_proposal の accept は、差分を見せたときの記事の更新日時（base_updated_at）を確かめる。その後に記事が変わって
// いれば、案を残したまま 409（code: conflict。今の記事の内容つき）を返し、記事を上書きしない。同じ版なら取り込む。
// 案の項目に無い本文は公開サーバーの今の値のまま（タイトルだけの案で本文を古い値に戻さない）。
func TestSyncResolveProposalChecksBaseUpdatedAt(t *testing.T) {
	r := newSyncEnv(t)
	id := seedArticle(t, r.db, article.Article{Title: "公開中", Slug: "live", ContentMarkdown: "最初の本文", Status: article.StatusPublished})
	r.seedProposal(id, "rp1", mcp.ProposalChanges{Title: newTitle("AI の題")})
	shown := r.getArticle(id).UpdatedAt
	tok := r.token("佐藤", auth.RoleEditor)

	// 差分を見せた後に、ほかの PC が本文を直した。
	later := shown.Add(time.Hour)
	if _, err := r.db.Exec(`UPDATE articles SET content_markdown = ?, updated_at = ? WHERE id = ?`, "ほかの PC が直した本文", later, id); err != nil {
		t.Fatal(err)
	}
	rec := r.call(tok, SyncRequest{Action: SyncActionResolveProposal, ArticleID: id, ProposalAction: SyncProposalAccept,
		ProposalID: "rp1", BaseUpdatedAt: &shown})
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale accept = %d %s", rec.Code, rec.Body)
	}
	var sc SyncConflictResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &sc); err != nil || sc.Code != SyncConflictCode || sc.ServerContentMarkdown != "ほかの PC が直した本文" {
		t.Errorf("conflict body = %+v, %v", sc, err)
	}
	if a := r.getArticle(id); a.Title != "公開中" || a.ContentMarkdown != "ほかの PC が直した本文" || !r.hasProposal(id) {
		t.Errorf("stale accept changed the article or dropped the proposal: %+v (proposal %v)", a, r.hasProposal(id))
	}

	// 今の版を見てから取り込むと、案のタイトルだけが入り、ほかの PC の本文は残る。
	now := r.getArticle(id).UpdatedAt
	rec = r.call(tok, SyncRequest{Action: SyncActionResolveProposal, ArticleID: id, ProposalAction: SyncProposalAccept,
		ProposalID: "rp1", BaseUpdatedAt: &now})
	if rec.Code != http.StatusOK {
		t.Fatalf("accept = %d %s", rec.Code, rec.Body)
	}
	if a := r.getArticle(id); a.Title != "AI の題" || a.ContentMarkdown != "ほかの PC が直した本文" || r.hasProposal(id) {
		t.Errorf("after accept = %+v (proposal %v)", a, r.hasProposal(id))
	}

	// base_updated_at を送らない古い PC は、今までどおり確かめずに取り込める。
	r.seedProposal(id, "rp2", mcp.ProposalChanges{Title: newTitle("AI の次の題")})
	rec = r.call(tok, SyncRequest{Action: SyncActionResolveProposal, ArticleID: id, ProposalAction: SyncProposalAccept, ProposalID: "rp2"})
	if rec.Code != http.StatusOK || r.getArticle(id).Title != "AI の次の題" {
		t.Errorf("legacy accept = %d %s", rec.Code, rec.Body)
	}
}

// publish_article に proposal_id を付けると、今の案がその ID のときだけ記事を保存し、同じロックの中で案を消して
// proposal_resolved を返す。案が置き換わっていた・破棄されていたら、記事を保存せず案も消さずに 409（proposal_changed）を返す。
func TestSyncPublishResolvesNamedProposal(t *testing.T) {
	r := newSyncEnv(t)
	id := seedArticle(t, r.db, article.Article{Title: "公開中", Slug: "live", ContentMarkdown: "本文", Status: article.StatusPublished})
	r.seedProposal(id, "rp-new", mcp.ProposalChanges{Title: newTitle("新しい案の題")})
	tok := r.token("佐藤", auth.RoleEditor)
	send := func(title, proposalID string) *SyncSubmitResponse {
		t.Helper()
		rec := r.call(tok, SyncRequest{Action: SyncActionPublishArticle, ArticleID: id, ProposalID: proposalID,
			Article: &SyncArticle{ID: id, Title: title, Slug: "live", ContentMarkdown: "本文"}})
		if rec.Code != http.StatusOK {
			var body map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if rec.Code == http.StatusConflict && body["code"] == SyncProposalChangedCode {
				return nil
			}
			t.Fatalf("publish = %d %s", rec.Code, rec.Body)
		}
		var out SyncSubmitResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return &out
	}

	// PC が反映したのは古い案（rp-old）。公開サーバーでは新しい案に置き換わっている。
	if out := send("古い案の題", "rp-old"); out != nil {
		t.Fatalf("publish with a replaced proposal succeeded: %+v", out)
	}
	if a := r.getArticle(id); a.Title != "公開中" || !r.hasProposal(id) {
		t.Errorf("replaced proposal: article %q, proposal %v", a.Title, r.hasProposal(id))
	}

	out := send("新しい案の題", "rp-new")
	if out == nil || !out.ProposalResolved {
		t.Fatalf("publish with the current proposal = %+v", out)
	}
	if a := r.getArticle(id); a.Title != "新しい案の題" || r.hasProposal(id) {
		t.Errorf("after resolving publish: article %q, proposal %v", a.Title, r.hasProposal(id))
	}

	// proposal_id を付けない公開は、今までどおり案に触れない。
	r.seedProposal(id, "rp-3", mcp.ProposalChanges{Title: newTitle("別の案")})
	if out := send("PC の題", ""); out == nil || out.ProposalResolved || !r.hasProposal(id) {
		t.Errorf("plain publish = %+v (proposal %v)", out, r.hasProposal(id))
	}
}

// fetch_pending は翻訳の案の原文の記事 ID・言語・印を返す（PC が写した案で原文の変化を確かめられるように）。
func TestSyncFetchPendingSendsTranslationSource(t *testing.T) {
	r := newSyncEnv(t)
	src := seedArticle(t, r.db, article.Article{Title: "原文", Slug: "src", ContentMarkdown: "日本語の本文", Lang: "ja",
		Status: article.StatusPublished})
	tr := seedArticle(t, r.db, article.Article{Title: "Original", Slug: "src-en", ContentMarkdown: "English", Lang: "en",
		Status: article.StatusPublished})
	srcArticle := r.getArticle(src)
	r.seedFullProposal(mcp.Proposal{ID: "rp-tr", ArticleID: tr, Kind: mcp.ProposalTranslationSync, ProposedBy: studentA.ID,
		CreatedAt: time.Now().UTC(), SourceArticleID: src, SourceLang: "ja", SourceBase: mcp.SourceFingerprint(srcArticle),
		Changes: mcp.ProposalChanges{ContentMarkdown: newTitle("New English")}})
	rec := r.call(r.token("佐藤", auth.RoleEditor), SyncRequest{Action: SyncActionFetchPending})
	if rec.Code != http.StatusOK {
		t.Fatalf("fetch_pending = %d %s", rec.Code, rec.Body)
	}
	var out SyncPendingResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	p := findPending(out.Proposals, tr)
	if p == nil || p.PendingProposal == nil {
		t.Fatalf("translation proposal missing: %+v", out.Proposals)
	}
	pp := p.PendingProposal
	if pp.SourceArticleID != src || pp.SourceLang != "ja" || pp.SourceBase != mcp.SourceFingerprint(srcArticle) {
		t.Errorf("source fields = %+v", pp)
	}
}

// 人が取り込んだ案の版のメモには、どの AI 接続の案かを残す（保存した人は取り込んだ人）。公開サーバーで直接取り込んだときも、
// PC で反映した記事を送って案を消したときも同じ。
func TestSyncProposalRevisionKeepsConnectionName(t *testing.T) {
	r := newSyncEnv(t)
	id := seedArticle(t, r.db, article.Article{Title: "公開中", Slug: "live", ContentMarkdown: "本文", Status: article.StatusPublished})
	r.seedFullProposal(mcp.Proposal{ID: "rp1", ArticleID: id, ProposedBy: studentA.ID, Connection: "Claude（山田）",
		CreatedAt: time.Now().UTC(), Changes: mcp.ProposalChanges{Title: newTitle("AI の題")}})
	tok := r.token("佐藤", auth.RoleEditor)
	if rec := r.call(tok, SyncRequest{Action: SyncActionResolveProposal, ArticleID: id, ProposalAction: SyncProposalAccept,
		ProposalID: "rp1"}); rec.Code != http.StatusOK {
		t.Fatalf("accept = %d %s", rec.Code, rec.Body)
	}
	r.seedFullProposal(mcp.Proposal{ID: "rp2", ArticleID: id, ProposedBy: studentA.ID, Connection: "ChatGPT",
		CreatedAt: time.Now().UTC(), Changes: mcp.ProposalChanges{Title: newTitle("AI の次の題")}})
	if rec := r.call(tok, SyncRequest{Action: SyncActionPublishArticle, ArticleID: id, ProposalID: "rp2",
		Article: &SyncArticle{ID: id, Title: "AI の次の題", Slug: "live", ContentMarkdown: "本文"}}); rec.Code != http.StatusOK {
		t.Fatalf("publish = %d %s", rec.Code, rec.Body)
	}
	var revs []struct {
		Comment  string `db:"comment"`
		AuthorID string `db:"author_id"`
	}
	if err := r.db.Select(&revs, `SELECT comment, author_id FROM article_revisions WHERE article_id = ? ORDER BY revision_num`, id); err != nil {
		t.Fatal(err)
	}
	var accepted, published bool
	for _, rv := range revs {
		if strings.Contains(rv.Comment, "Claude（山田）") {
			accepted = true
			if rv.AuthorID == studentA.ID {
				t.Errorf("accept revision saved as the AI proposer: %+v", rv)
			}
		}
		published = published || strings.Contains(rv.Comment, "ChatGPT")
	}
	if !accepted || !published {
		t.Errorf("revision comments do not name the AI connection: %+v", revs)
	}
}

// fetch_pending の応答は、PC が読める大きさ（maxRemoteResponseBytes）を超えない。大きな案が2件あっても、1件目と短い原稿は
// 返し、入りきらない案は後ろに回して truncated を付ける（PC は写した案を消さない）。
func TestSyncFetchPendingStaysUnderPCLimit(t *testing.T) {
	r := newSyncEnv(t)
	review := seedArticle(t, r.db, article.Article{Title: "短い原稿", Slug: "short", ContentMarkdown: "本文", Status: article.StatusReview})
	big := strings.Repeat("あ", 11<<20) // 33 MiB（UTF-8 で1文字3バイト）
	var ids []string
	for i, slug := range []string{"big-1", "big-2"} {
		id := seedArticle(t, r.db, article.Article{Title: "大きな案の記事", Slug: slug, ContentMarkdown: "本文", Status: article.StatusPublished})
		r.seedFullProposal(mcp.Proposal{ID: "rp-" + slug, ArticleID: id, ProposedBy: studentA.ID,
			CreatedAt: time.Now().UTC().Add(time.Duration(i) * time.Second), Changes: mcp.ProposalChanges{ContentMarkdown: &big}})
		ids = append(ids, id)
	}
	rec := r.call(r.token("佐藤", auth.RoleEditor), SyncRequest{Action: SyncActionFetchPending})
	if rec.Code != http.StatusOK {
		t.Fatalf("fetch_pending = %d", rec.Code)
	}
	if n := rec.Body.Len(); n > maxRemoteResponseBytes {
		t.Fatalf("response is %d bytes, over the PC limit %d", n, maxRemoteResponseBytes)
	}
	var out SyncPendingResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if findPending(out.Articles, review) == nil {
		t.Errorf("short manuscript missing: %d articles", len(out.Articles))
	}
	if len(out.Proposals) != 1 || out.Proposals[0].ID != ids[0] || !out.Truncated {
		got := []string{}
		for _, p := range out.Proposals {
			got = append(got, p.ID)
		}
		t.Errorf("proposals = %v, truncated = %v", got, out.Truncated)
	}
}
