package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
)

// getArticle は記事 id を読み直す。
func (e *syncEnv) getArticle(id string) *article.Article {
	e.t.Helper()
	a, err := e.server.articles.GetByID(id)
	if err != nil {
		e.t.Fatalf("GetByID(%s): %v", id, err)
	}
	return a
}

// seedProposal は記事 articleID に変更案を直接置き、案の ID を返す。
func (e *syncEnv) seedProposal(articleID, proposalID string, changes mcp.ProposalChanges) string {
	e.t.Helper()
	p := mcp.Proposal{ID: proposalID, ArticleID: articleID, Kind: mcp.ProposalEdit, ProposedBy: studentA.ID,
		CreatedAt: time.Now().UTC().Truncate(time.Second), Changes: changes}
	b, err := json.Marshal(p)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, mcp.ProposalKeyPrefix+articleID, string(b)); err != nil {
		e.t.Fatalf("seed proposal: %v", err)
	}
	return proposalID
}

func (e *syncEnv) hasProposal(articleID string) bool {
	e.t.Helper()
	p, err := mcp.LoadProposal(e.t.Context(), e.db, articleID)
	if err != nil {
		e.t.Fatalf("LoadProposal: %v", err)
	}
	return p != nil
}

func findPending(list []SyncPendingArticle, id string) *SyncPendingArticle {
	for i := range list {
		if list[i].ID == id {
			return &list[i]
		}
	}
	return nil
}

func TestSyncFetchPendingDraftsCheckoutAndProposal(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	editor := env.token("desk", auth.RoleEditor)

	older := seedArticle(t, env.db, article.Article{Title: "古い下書き", ContentMarkdown: "古い本文", Status: article.StatusDraft})
	newer := seedArticle(t, env.db, article.Article{Title: "新しい下書き", Status: article.StatusDraft})
	review := env.seedReview("校閲待ち", "review")
	seedArticle(t, env.db, article.Article{Title: "公開中", Status: article.StatusPublished})
	if _, err := env.db.Exec(`UPDATE articles SET updated_at = ? WHERE id = ?`, time.Now().UTC().Add(-time.Hour), older); err != nil {
		t.Fatal(err)
	}
	// 有効な印（older）と、期限の切れた印（newer）。
	if err := env.server.articles.SetCheckout(t.Context(), older, "佐藤", "pc-other", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := env.server.articles.SetCheckout(t.Context(), newer, "鈴木", "pc-other", time.Now().Add(-article.CheckoutTTL-time.Minute)); err != nil {
		t.Fatal(err)
	}
	env.seedProposal(older, "prop1", mcp.ProposalChanges{ContentMarkdown: strPtr("AI の本文")})

	rec := env.call(editor, SyncRequest{Action: SyncActionFetchPending})
	expectSyncStatus(t, rec, http.StatusOK)
	res := decodeSync[SyncPendingResponse](t, rec)
	if len(res.Drafts) != 2 || res.Drafts[0].ID != older || res.Drafts[1].ID != newer {
		t.Fatalf("drafts = %+v, want [older newer]", res.Drafts)
	}
	if len(res.Articles) != 1 || res.Articles[0].ID != review {
		t.Errorf("articles = %+v, want only the review article", res.Articles)
	}
	d := res.Drafts[0]
	if d.CheckedOutBy != "佐藤" || d.CheckedOutAt == nil {
		t.Errorf("active checkout not reported: %+v", d)
	}
	if res.Drafts[1].CheckedOutBy != "" || res.Drafts[1].CheckedOutAt != nil {
		t.Errorf("expired checkout must be hidden: %+v", res.Drafts[1])
	}
	pp := d.PendingProposal
	if pp == nil || pp.ID != "prop1" || pp.Kind != mcp.ProposalEdit || pp.ProposedBy != studentA.DisplayName ||
		!pp.HasContent || pp.HasTitle || pp.HasExcerpt || pp.ContentMarkdown != "" {
		t.Errorf("pending proposal = %+v", pp)
	}
	if res.Drafts[1].PendingProposal != nil {
		t.Errorf("article without a proposal got %+v", res.Drafts[1].PendingProposal)
	}
}

func TestSyncCheckoutReleaseAndForce(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	sato := env.token("佐藤", auth.RoleEditor)
	suzuki := env.token("鈴木", auth.RoleEditor)
	writer := env.token("田中", auth.RoleWriter)
	id := env.seedReview("記事", "a")
	// PC の sorus は、どの要求にも自分の識別子（client_id）を付けて送る。
	const pcSato, pcSuzuki = "pc-sato", "pc-suzuki"

	// writer は権限が無い。
	expectSyncStatus(t, env.call(writer, SyncRequest{Action: SyncActionCheckout, ArticleID: id, ClientID: "pc-writer"}), http.StatusForbidden)
	expectSyncStatus(t, env.call(sato, SyncRequest{Action: SyncActionCheckout, ArticleID: "missing", ClientID: pcSato}), http.StatusNotFound)

	// 識別子の無い checkout は印を付けずに断る。
	expectSyncStatus(t, env.call(sato, SyncRequest{Action: SyncActionCheckout, ArticleID: id}), http.StatusBadRequest)
	if a := env.getArticle(id); a.CheckedOutBy != "" || a.CheckedOutAt != nil {
		t.Fatalf("checkout without client_id set a mark: %q %v", a.CheckedOutBy, a.CheckedOutAt)
	}

	before := env.getArticle(id).UpdatedAt
	rec := env.call(sato, SyncRequest{Action: SyncActionCheckout, ArticleID: id, ClientID: pcSato})
	expectSyncStatus(t, rec, http.StatusOK)
	res := decodeSync[SyncCheckoutResponse](t, rec)
	if res.CheckedOutBy != "佐藤" || res.CheckedOutAt == nil || !res.UpdatedAt.Equal(before) {
		t.Errorf("checkout response = %+v (updated_at before %v)", res, before)
	}
	if a := env.getArticle(id); !a.IsCheckedOut(time.Now()) || a.CheckedOutBy != "佐藤" || !a.UpdatedAt.Equal(before) {
		t.Errorf("article after checkout = by %q at %v updated %v", a.CheckedOutBy, a.CheckedOutAt, a.UpdatedAt)
	}
	// 同じ人は付け直せる。
	expectSyncStatus(t, env.call(sato, SyncRequest{Action: SyncActionCheckout, ArticleID: id, ClientID: pcSato}), http.StatusOK)

	// ほかの人は付けられず、外せず、提出・公開もできない。
	rec = env.call(suzuki, SyncRequest{Action: SyncActionCheckout, ArticleID: id, ClientID: pcSuzuki})
	expectSyncStatus(t, rec, http.StatusConflict)
	if msg := syncErrorMessage(t, rec); !strings.Contains(msg, "佐藤さんが PC で編集中") {
		t.Errorf("message = %q", msg)
	}
	expectSyncStatus(t, env.call(suzuki, SyncRequest{Action: SyncActionReleaseCheckout, ArticleID: id, ClientID: pcSuzuki}), http.StatusConflict)
	submit := submitRequest(SyncArticle{ID: id, Title: "上書き"})
	submit.ClientID = pcSuzuki
	expectSyncStatus(t, env.call(suzuki, submit), http.StatusConflict)
	publish := publishRequest(id)
	publish.ClientID = pcSuzuki
	expectSyncStatus(t, env.call(suzuki, publish), http.StatusConflict)
	expectSyncStatus(t, env.call(suzuki, SyncRequest{Action: SyncActionScheduleArticle, ArticleID: id, ClientID: pcSuzuki,
		PublishAt: timePtr(time.Now().Add(time.Hour))}), http.StatusConflict)
	if a := env.getArticle(id); a.Title != "記事" || a.Status != article.StatusReview {
		t.Fatalf("article changed despite checkout: %q %s", a.Title, a.Status)
	}

	// 期限の切れた印は無いものとして扱う。
	if err := env.server.articles.SetCheckout(t.Context(), id, "佐藤", "pc-other", time.Now().Add(-article.CheckoutTTL-time.Second)); err != nil {
		t.Fatal(err)
	}
	expectSyncStatus(t, env.call(suzuki, SyncRequest{Action: SyncActionCheckout, ArticleID: id, ClientID: pcSuzuki}), http.StatusOK)

	// force で奪える。
	rec = env.call(sato, SyncRequest{Action: SyncActionCheckout, ArticleID: id, ClientID: pcSato, Force: true})
	expectSyncStatus(t, rec, http.StatusOK)
	if got := env.getArticle(id).CheckedOutBy; got != "佐藤" {
		t.Errorf("forced checkout by = %q, want 佐藤", got)
	}

	// 本人は外せる。外した後の外す要求も成功する。
	expectSyncStatus(t, env.call(sato, SyncRequest{Action: SyncActionReleaseCheckout, ArticleID: id, ClientID: pcSato}), http.StatusOK)
	if a := env.getArticle(id); a.CheckedOutBy != "" || a.CheckedOutAt != nil {
		t.Errorf("checkout not released: %q %v", a.CheckedOutBy, a.CheckedOutAt)
	}
	expectSyncStatus(t, env.call(suzuki, SyncRequest{Action: SyncActionReleaseCheckout, ArticleID: id, ClientID: pcSuzuki}), http.StatusOK)

	// force ならほかの人の印も外せる。
	if err := env.server.articles.SetCheckout(t.Context(), id, "佐藤", "pc-other", time.Now()); err != nil {
		t.Fatal(err)
	}
	expectSyncStatus(t, env.call(suzuki, SyncRequest{Action: SyncActionReleaseCheckout, ArticleID: id, ClientID: pcSuzuki, Force: true}), http.StatusOK)
	if env.getArticle(id).CheckedOutBy != "" {
		t.Error("forced release did not clear the checkout")
	}

	// force の提出はほかの人の印があっても通り、印を外す。
	if err := env.server.articles.SetCheckout(t.Context(), id, "佐藤", "pc-other", time.Now()); err != nil {
		t.Fatal(err)
	}
	req := env.latest(submitRequest(SyncArticle{ID: id, Title: "強制で提出"}))
	req.ClientID, req.Force = pcSuzuki, true
	expectSyncStatus(t, env.call(suzuki, req), http.StatusOK)
	if a := env.getArticle(id); a.Title != "強制で提出" || a.CheckedOutBy != "" {
		t.Errorf("forced submit: title %q checked_out_by %q", a.Title, a.CheckedOutBy)
	}
}

func TestSyncSubmitClearsCheckout(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	sato := env.token("佐藤", auth.RoleEditor)
	id := env.seedReview("記事", "a")
	other := env.seedReview("別の記事", "b")
	sched := env.seedReview("予約する記事", "c")

	const pc = "pc-sato"
	for _, aid := range []string{id, other, sched} {
		expectSyncStatus(t, env.call(sato, SyncRequest{Action: SyncActionCheckout, ArticleID: aid, ClientID: pc}), http.StatusOK)
	}
	submit := env.latest(submitRequest(SyncArticle{ID: id, Title: "提出した", ContentMarkdown: "本文"}))
	submit.ClientID = pc
	expectSyncStatus(t, env.call(sato, submit), http.StatusOK)
	if a := env.getArticle(id); a.Title != "提出した" || a.CheckedOutBy != "" || a.CheckedOutAt != nil {
		t.Errorf("after submit: title %q checkout %q %v", a.Title, a.CheckedOutBy, a.CheckedOutAt)
	}
	publish := env.latest(publishRequest(other))
	publish.ClientID = pc
	expectSyncStatus(t, env.call(sato, publish), http.StatusOK)
	if a := env.getArticle(other); a.Status != article.StatusPublished || a.CheckedOutBy != "" {
		t.Errorf("after publish: status %s checkout %q", a.Status, a.CheckedOutBy)
	}
	expectSyncStatus(t, env.call(sato, env.latest(SyncRequest{Action: SyncActionScheduleArticle, ArticleID: sched, ClientID: pc,
		PublishAt: timePtr(time.Now().Add(time.Hour))})), http.StatusOK)
	if a := env.getArticle(sched); a.CheckedOutBy != "" {
		t.Errorf("after schedule: checkout %q", a.CheckedOutBy)
	}
}

func TestSyncSubmitConflictOnStaleBase(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	editor := env.token("desk", auth.RoleEditor)
	id := seedArticle(t, env.db, article.Article{Title: "サーバーの題", ContentMarkdown: "サーバーの本文",
		Status: article.StatusReview, AuthorID: studentA.ID})
	base := env.getArticle(id).UpdatedAt

	// 版は保存・返却するのと同じ精度で厳密に比べる。1秒未満のずれ（初回送信の直後に別の編集者が案を採用したなど）も別の版。
	req := submitRequest(SyncArticle{ID: id, Title: "PC の題", ContentMarkdown: "PC の本文"})
	req.BaseUpdatedAt = timePtr(base.Add(500 * time.Millisecond))
	expectSyncStatus(t, env.call(editor, req), http.StatusConflict)
	req.BaseUpdatedAt = timePtr(base.Add(time.Nanosecond))
	expectSyncStatus(t, env.call(editor, req), http.StatusConflict)
	req.BaseUpdatedAt = timePtr(base)
	expectSyncStatus(t, env.call(editor, req), http.StatusOK)

	// PC が古い版から編集していたら 409 で、公開サーバーの今の内容を返す。
	cur := env.getArticle(id)
	stale := submitRequest(SyncArticle{ID: id, Title: "古い版からの題", ContentMarkdown: "古い版からの本文"})
	stale.BaseUpdatedAt = timePtr(cur.UpdatedAt.Add(-time.Hour))
	rec := env.call(editor, stale)
	expectSyncStatus(t, rec, http.StatusConflict)
	res := decodeSync[SyncConflictResponse](t, rec)
	if res.Code != SyncConflictCode || res.Article.ID != id || res.Article.Title != "PC の題" ||
		res.Article.ContentMarkdown != "PC の本文" || !res.ServerUpdatedAt.Equal(cur.UpdatedAt) || res.ServerAuthorName == "" {
		t.Errorf("conflict response = %+v (server updated %v)", res, cur.UpdatedAt)
	}
	if a := env.getArticle(id); a.Title != "PC の題" {
		t.Errorf("stale submit overwrote the article: %q", a.Title)
	}

	// force でも版の食い違いは無視しない。
	stale.Force = true
	expectSyncStatus(t, env.call(editor, stale), http.StatusConflict)

	// publish_article（記事付き）も同じく確かめる。
	pub := SyncRequest{Action: SyncActionPublishArticle, Article: &SyncArticle{ID: id, Title: "公開"},
		BaseUpdatedAt: timePtr(cur.UpdatedAt.Add(-time.Hour))}
	expectSyncStatus(t, env.call(editor, pub), http.StatusConflict)
	pub.BaseUpdatedAt = timePtr(cur.UpdatedAt)
	expectSyncStatus(t, env.call(editor, pub), http.StatusOK)
}

func TestSyncResolveProposal(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	editor := env.token("desk", auth.RoleEditor)
	writer := env.token("田中", auth.RoleWriter)
	id := seedArticle(t, env.db, article.Article{Title: "元の題", ContentMarkdown: "元の本文", Excerpt: "元の抜粋", Status: article.StatusDraft})

	// 取り込みには、今の記事の版（差分を見せたときの版）を添える。
	resolve := func(action, proposalID string) SyncRequest {
		req := SyncRequest{Action: SyncActionResolveProposal, ArticleID: id, ProposalAction: action, ProposalID: proposalID}
		if action == SyncProposalAccept {
			a := env.getArticle(id)
			req.BaseVersion = syncArticleVersion(a.UpdatedAt, a.Title, a.Excerpt, a.ContentMarkdown, a.FeaturedImage, "")
		}
		return req
	}
	expectSyncStatus(t, env.call(writer, resolve(SyncProposalAccept, "p0")), http.StatusForbidden)
	expectSyncStatus(t, env.call(editor, resolve("merge", "p0")), http.StatusBadRequest)
	expectSyncStatus(t, env.call(editor, resolve(SyncProposalAccept, "")), http.StatusBadRequest)
	expectSyncStatus(t, env.call(editor, resolve(SyncProposalAccept, "p0")), http.StatusNotFound)

	// 破棄: 記事は変わらず、案だけが消える。
	env.seedProposal(id, "p1", mcp.ProposalChanges{Title: strPtr("AI の題")})
	expectSyncStatus(t, env.call(editor, resolve(SyncProposalDiscard, "other")), http.StatusConflict)
	if !env.hasProposal(id) {
		t.Fatal("proposal removed despite a stale proposal_id")
	}
	rec := env.call(editor, resolve(SyncProposalDiscard, "p1"))
	expectSyncStatus(t, rec, http.StatusOK)
	res := decodeSync[SyncResolveProposalResponse](t, rec)
	if res.ProposalAction != SyncProposalDiscard || res.Article.Title != "元の題" || res.Article.PendingProposal != nil {
		t.Errorf("discard response = %+v", res)
	}
	if env.hasProposal(id) || env.getArticle(id).Title != "元の題" {
		t.Error("discard must remove the proposal and keep the article")
	}

	// 取り込み: 案の項目だけを今の記事に重ねて保存し、版を残して案を消す。
	env.seedProposal(id, "p2", mcp.ProposalChanges{Title: strPtr("AI の題"), ContentMarkdown: strPtr("AI の本文")})
	rec = env.call(editor, resolve(SyncProposalAccept, "p2"))
	expectSyncStatus(t, rec, http.StatusOK)
	res = decodeSync[SyncResolveProposalResponse](t, rec)
	if res.ProposalAction != SyncProposalAccept || res.Article.ID != id || res.Article.Title != "AI の題" ||
		res.Article.ContentMarkdown != "AI の本文" || res.Article.Excerpt != "元の抜粋" || res.Article.PendingProposal != nil {
		t.Errorf("accept response = %+v", res.Article)
	}
	if a := env.getArticle(id); a.Title != "AI の題" || a.ContentMarkdown != "AI の本文" || a.Excerpt != "元の抜粋" ||
		a.Status != article.StatusDraft {
		t.Errorf("article after accept = %q %q %q %s", a.Title, a.ContentMarkdown, a.Excerpt, a.Status)
	}
	if env.hasProposal(id) {
		t.Error("accepted proposal must be removed")
	}
	var revs int
	if err := env.db.Get(&revs, `SELECT COUNT(*) FROM article_revisions WHERE article_id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if revs == 0 {
		t.Error("accept must record a revision")
	}

	// ほかの人の編集中の印があれば、force を付けない限り取り込まない。
	env.seedProposal(id, "p3", mcp.ProposalChanges{Title: strPtr("次の題")})
	if err := env.server.articles.SetCheckout(t.Context(), id, "佐藤", "pc-other", time.Now()); err != nil {
		t.Fatal(err)
	}
	expectSyncStatus(t, env.call(editor, resolve(SyncProposalAccept, "p3")), http.StatusConflict)
	req := resolve(SyncProposalAccept, "p3")
	req.Force = true
	expectSyncStatus(t, env.call(editor, req), http.StatusOK)
	if env.getArticle(id).Title != "次の題" {
		t.Error("forced accept did not apply the proposal")
	}
}

func timePtr(t time.Time) *time.Time { return &t }

// pull_article は writer のトークンでも、自分の下書き・校閲待ち・予約中の記事と公開中の記事1件を、本文・印・公開サーバーにある
// 参照画像とともに返す。ほかの人の公開前の記事は 403、削除済みの記事は 404 で返さない。
func TestSyncPullArticle(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	writer, writerID := env.syncMember("田中", auth.RoleWriter)

	const hash = "0123456789abcdef0123456789abcdef"
	const featHash = "fedcba9876543210fedcba9876543210"
	for _, name := range []string{hash + "-original.webp", hash + "-1200.webp", featHash + "-800.webp"} {
		if err := os.WriteFile(filepath.Join(env.server.cfg.UploadDir, name), []byte("webp"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	src := seedArticle(t, env.db, article.Article{Title: "原文", Status: article.StatusDraft, Lang: "ja"})
	draft := seedArticle(t, env.db, article.Article{AuthorID: writerID,
		Title: "英語の下書き", Slug: "en-draft", Excerpt: "抜粋", Kind: article.KindPage, Status: article.StatusDraft, Lang: "en",
		ContentMarkdown:    "![図](/uploads/" + hash + "-1200.webp)\n![無い](/uploads/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-800.webp)",
		FeaturedImage:      "/uploads/" + featHash + "-800.webp",
		TranslationGroupID: src, SourceArticleID: sql.NullString{String: src, Valid: true},
	})
	if err := env.server.articles.SetCheckout(t.Context(), draft, "佐藤", "pc-other", time.Now()); err != nil {
		t.Fatal(err)
	}
	review := seedArticle(t, env.db, article.Article{Title: "校閲待ち", Slug: "review", ContentMarkdown: "校閲待ちの本文", Status: article.StatusReview, AuthorID: writerID})

	rec := env.call(writer, SyncRequest{Action: SyncActionPullArticle, ArticleID: draft})
	expectSyncStatus(t, rec, http.StatusOK)
	res := decodeSync[SyncPullArticleResponse](t, rec)
	a := res.Article
	if res.Action != SyncActionPullArticle || a.ID != draft || a.Title != "英語の下書き" || a.Slug != "en-draft" ||
		a.Excerpt != "抜粋" || a.Kind != article.KindPage || a.Lang != "en" || a.TranslationGroupID != src ||
		a.SourceArticleID != src || a.Category == "" || a.UpdatedAt.IsZero() || !strings.Contains(a.ContentMarkdown, hash) {
		t.Errorf("pull_article draft = %+v", res)
	}
	if a.CheckedOutBy != "佐藤" || a.CheckedOutAt == nil {
		t.Errorf("checkout = %q %v", a.CheckedOutBy, a.CheckedOutAt)
	}
	wantImages := []string{hash + "-original.webp", hash + "-1200.webp", featHash + "-800.webp"}
	if strings.Join(res.Images, ",") != strings.Join(wantImages, ",") {
		t.Errorf("images = %v, want %v", res.Images, wantImages)
	}

	rec = env.call(writer, SyncRequest{Action: SyncActionPullArticle, ArticleID: review})
	expectSyncStatus(t, rec, http.StatusOK)
	if res := decodeSync[SyncPullArticleResponse](t, rec); res.Article.ID != review || res.Article.Status != article.StatusReview || res.Images == nil {
		t.Errorf("pull_article review = %+v", res)
	}

	published := seedArticle(t, env.db, article.Article{Title: "公開中", Status: article.StatusPublished})
	scheduled := seedArticle(t, env.db, article.Article{Title: "予約中", ContentMarkdown: "予約中の本文", Status: article.StatusPublished, PublishedAt: timePtr(time.Now().Add(time.Hour))})
	ownScheduled := seedArticle(t, env.db, article.Article{Title: "自分の予約中", Status: article.StatusPublished, PublishedAt: timePtr(time.Now().Add(time.Hour)), AuthorID: writerID})
	// 公開済みの記事は書き手・編集者ともに読める。予約中（未公開）の記事は、書き手は自分の記事だけ、編集者以上はどれでも読める。
	editor := env.token("佐藤", auth.RoleEditor)
	for _, id := range []string{published, ownScheduled} {
		rec = env.call(writer, SyncRequest{Action: SyncActionPullArticle, ArticleID: id})
		expectSyncStatus(t, rec, http.StatusOK)
		if res := decodeSync[SyncPullArticleResponse](t, rec); res.Article.ID != id || res.Article.Status != article.StatusPublished {
			t.Errorf("writer pull_article %s = %+v", id, res)
		}
	}
	// ほかの人の下書き・校閲待ち・予約中の記事は、書き手には本文を渡さず 403 で断る。
	othersDraft := seedArticle(t, env.db, article.Article{Title: "人の下書き", ContentMarkdown: "人の下書きの本文", Status: article.StatusDraft})
	othersReview := env.seedReview("人の校閲待ち", "others-review")
	for _, id := range []string{othersDraft, othersReview, scheduled} {
		rec := env.call(writer, SyncRequest{Action: SyncActionPullArticle, ArticleID: id})
		expectSyncStatus(t, rec, http.StatusForbidden)
		if body := rec.Body.String(); strings.Contains(body, id) || strings.Contains(body, "の本文") {
			t.Errorf("writer pull_article of another person's %s leaked: %s", id, body)
		}
	}
	for id, want := range map[string]article.Status{published: article.StatusPublished, scheduled: article.StatusPublished,
		othersDraft: article.StatusDraft, othersReview: article.StatusReview} {
		rec := env.call(editor, SyncRequest{Action: SyncActionPullArticle, ArticleID: id})
		expectSyncStatus(t, rec, http.StatusOK)
		if res := decodeSync[SyncPullArticleResponse](t, rec); res.Article.ID != id || res.Article.Status != want {
			t.Errorf("editor pull_article %s = %+v", id, res)
		}
	}
	if _, err := env.db.Exec(`UPDATE articles SET status = ? WHERE id = ?`, article.StatusDeleted, review); err != nil {
		t.Fatal(err)
	}
	expectSyncStatus(t, env.call(writer, SyncRequest{Action: SyncActionPullArticle, ArticleID: review}), http.StatusNotFound)
	expectSyncStatus(t, env.call(writer, SyncRequest{Action: SyncActionPullArticle, ArticleID: "missing"}), http.StatusNotFound)
	expectSyncStatus(t, env.call(writer, SyncRequest{Action: SyncActionPullArticle}), http.StatusBadRequest)
}

// checkSyncCheckout は編集中の印を PC の識別子（client_id）で見分ける。同じ人・同じトークンでも別の PC なら断り、
// 識別子の無い要求は印のある記事を通さない。
func TestCheckSyncCheckoutClientID(t *testing.T) {
	t.Parallel()
	now := time.Now()
	at := now.Add(-time.Minute)
	mark := func(by, client string) *article.Article {
		return &article.Article{CheckedOutBy: by, CheckedOutClient: client, CheckedOutAt: &at}
	}
	cases := []struct {
		name     string
		a        *article.Article
		actor    string
		clientID string
		force    bool
		ok       bool
		message  string
	}{
		{"same PC", mark("佐藤", "pc-a"), "佐藤", "pc-a", false, true, ""},
		{"same actor, other PC", mark("佐藤", "pc-a"), "佐藤", "pc-b", false, false, "佐藤さんが別の PC で編集中のため変更できません"},
		{"same actor, no client ID", mark("佐藤", "pc-a"), "佐藤", "", false, false, "佐藤さんが別の PC で編集中のため変更できません"},
		{"other actor, same client id", mark("鈴木", "pc-a"), "佐藤", "pc-a", false, true, ""},
		{"other actor", mark("鈴木", "pc-a"), "佐藤", "pc-b", false, false, "鈴木さんが PC で編集中のため変更できません"},
		{"other actor, no client ID", mark("鈴木", "pc-a"), "佐藤", "", false, false, "鈴木さんが PC で編集中のため変更できません"},
		{"force", mark("佐藤", "pc-a"), "佐藤", "pc-b", true, true, ""},
		{"no mark", &article.Article{}, "佐藤", "pc-b", false, true, ""},
	}
	for _, tc := range cases {
		err := checkSyncCheckout(tc.a, tc.actor, tc.clientID, tc.force, now)
		if tc.ok {
			if err != nil {
				t.Errorf("%s: err = %v, want nil", tc.name, err)
			}
			continue
		}
		var he *echo.HTTPError
		if !errors.As(err, &he) || he.Code != http.StatusConflict {
			t.Errorf("%s: err = %v, want 409", tc.name, err)
			continue
		}
		body, _ := he.Message.(map[string]any)
		if body["code"] != SyncCheckedOutCode || body["message"] != tc.message || body["checked_out_by"] != tc.a.CheckedOutBy {
			t.Errorf("%s: body = %v, want message %q", tc.name, body, tc.message)
		}
	}
}

// 同じ人・同じトークンを2台の PC（client_id が違う）で同時に使っても、編集中の印はそれを付けた PC のものになり、
// もう1台の PC からの提出・公開・予約・変更案の操作・印の外し・付け直しは、引き継ぐ（force）まで 409 で断る。
func TestSyncCheckoutSameTokenTwoClients(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	tok := env.token("佐藤", auth.RoleEditor)
	id := env.seedReview("記事", "two-pcs")
	const pcA, pcB = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	rec := env.call(tok, SyncRequest{Action: SyncActionCheckout, ArticleID: id, ClientID: pcA})
	expectSyncStatus(t, rec, http.StatusOK)
	if res := decodeSync[SyncCheckoutResponse](t, rec); res.CheckedOutBy != "佐藤" || res.CheckedOutClient != pcA {
		t.Fatalf("checkout = %+v, want 佐藤 on %s", res, pcA)
	}
	if a := env.getArticle(id); a.CheckedOutClient != pcA {
		t.Fatalf("stored client = %q, want %s", a.CheckedOutClient, pcA)
	}

	// fetch_pending・pull_article は印を付けた PC の識別子を返す。
	pending := decodeSync[SyncPendingResponse](t, env.call(tok, SyncRequest{Action: SyncActionFetchPending}))
	if p := findPending(pending.Articles, id); p == nil || p.CheckedOutBy != "佐藤" || p.CheckedOutClient != pcA {
		t.Errorf("fetch_pending item = %+v, want client %s", p, pcA)
	}
	pulled := decodeSync[SyncPullArticleResponse](t, env.call(tok, SyncRequest{Action: SyncActionPullArticle, ArticleID: id}))
	if pulled.Article.CheckedOutClient != pcA {
		t.Errorf("pull_article client = %q, want %s", pulled.Article.CheckedOutClient, pcA)
	}

	// 同じトークンでも PC B からの操作はすべて断る。
	env.seedProposal(id, "p1", mcp.ProposalChanges{Title: strPtr("AI の題")})
	submit := env.latest(submitRequest(SyncArticle{ID: id, Title: "PC B の版"}))
	submit.ClientID = pcB
	publish := publishRequest(id)
	publish.ClientID = pcB
	for name, req := range map[string]SyncRequest{
		"checkout":         {Action: SyncActionCheckout, ArticleID: id, ClientID: pcB},
		"release_checkout": {Action: SyncActionReleaseCheckout, ArticleID: id, ClientID: pcB},
		"submit_draft":     submit,
		"publish_article":  publish,
		"schedule_article": {Action: SyncActionScheduleArticle, ArticleID: id, ClientID: pcB, PublishAt: timePtr(time.Now().Add(time.Hour))},
		"resolve_proposal": {Action: SyncActionResolveProposal, ArticleID: id, ClientID: pcB, ProposalAction: SyncProposalDiscard, ProposalID: "p1"},
	} {
		rec := env.call(tok, req)
		expectSyncStatus(t, rec, http.StatusConflict)
		var body struct {
			Code         string `json:"code"`
			Message      string `json:"message"`
			CheckedOutBy string `json:"checked_out_by"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: decode: %v", name, err)
		}
		if body.Code != SyncCheckedOutCode || body.CheckedOutBy != "佐藤" || body.Message != "佐藤さんが別の PC で編集中のため変更できません" {
			t.Errorf("%s: 409 body = %+v", name, body)
		}
	}
	// 識別子を送らない checkout は、印を奪わずに断る。
	expectSyncStatus(t, env.call(tok, SyncRequest{Action: SyncActionCheckout, ArticleID: id}), http.StatusBadRequest)
	if a := env.getArticle(id); a.Title != "記事" || a.Status != article.StatusReview || a.CheckedOutClient != pcA || !env.hasProposal(id) {
		t.Fatalf("article changed by PC B: title %q status %s client %q proposal %v", a.Title, a.Status, a.CheckedOutClient, env.hasProposal(id))
	}

	// PC A 自身は付け直せ、変更案も扱える。
	expectSyncStatus(t, env.call(tok, SyncRequest{Action: SyncActionCheckout, ArticleID: id, ClientID: pcA}), http.StatusOK)
	expectSyncStatus(t, env.call(tok, SyncRequest{Action: SyncActionResolveProposal, ArticleID: id, ClientID: pcA,
		ProposalAction: SyncProposalDiscard, ProposalID: "p1"}), http.StatusOK)

	// PC B が引き継ぐ（force）と、印は PC B のものになり、今度は PC A が断られる。
	expectSyncStatus(t, env.call(tok, SyncRequest{Action: SyncActionCheckout, ArticleID: id, ClientID: pcB, Force: true}), http.StatusOK)
	if a := env.getArticle(id); a.CheckedOutBy != "佐藤" || a.CheckedOutClient != pcB {
		t.Fatalf("after takeover: by %q client %q, want 佐藤 on %s", a.CheckedOutBy, a.CheckedOutClient, pcB)
	}
	submitA := env.latest(submitRequest(SyncArticle{ID: id, Title: "PC A の版"}))
	submitA.ClientID = pcA
	expectSyncStatus(t, env.call(tok, submitA), http.StatusConflict)

	// PC B の提出は通り、印（識別子も）を外す。
	expectSyncStatus(t, env.call(tok, submit), http.StatusOK)
	if a := env.getArticle(id); a.Title != "PC B の版" || a.CheckedOutBy != "" || a.CheckedOutClient != "" || a.CheckedOutAt != nil {
		t.Errorf("after PC B submit: title %q checkout %q %q %v", a.Title, a.CheckedOutBy, a.CheckedOutClient, a.CheckedOutAt)
	}
}

// 既存の記事の全文保存（提出・記事付きの公開。まとめて送るときと上書きの再送も同じ）は、送られた版とチェックアウトを記事の書き込み
// トランザクションの中で確かめ直す。版を確かめてから書き込むまで（画像の保存中など）に別の保存（変更案の採用）やほかの PC の
// チェックアウトが入れば、何も書かずに 409 を返す（版の食い違いには今の版を添える）。
func TestSyncFullSaveRechecksInWriteTransaction(t *testing.T) {
	env := newSyncEnv(t)
	editor := env.token("desk", auth.RoleEditor)
	for _, action := range []string{SyncActionSubmitDraft, SyncActionPublishArticle} {
		t.Run(action+" version", func(t *testing.T) {
			id := seedArticle(t, env.db, article.Article{Title: "サーバーの題", ContentMarkdown: "サーバーの本文",
				Status: article.StatusReview, AuthorID: studentA.ID})
			setSyncWriteHook(t, func(id string) {
				a := env.getArticle(id)
				a.Title = "採用した案の題"
				if err := env.server.articles.Save(a); err != nil {
					t.Fatal(err)
				}
			})
			req := env.latest(SyncRequest{Action: action, Article: &SyncArticle{ID: id, Title: "PC の題", ContentMarkdown: "PC の本文"}})
			rec := env.call(editor, req)
			expectSyncStatus(t, rec, http.StatusConflict)
			cur := env.getArticle(id)
			res := decodeSync[SyncConflictResponse](t, rec)
			if res.Code != SyncConflictCode || res.Article.Title != "採用した案の題" || !res.ServerUpdatedAt.Equal(cur.UpdatedAt) {
				t.Errorf("conflict = %+v (current %v)", res, cur.UpdatedAt)
			}
			if cur.Title != "採用した案の題" || cur.Status != article.StatusReview {
				t.Errorf("article overwritten: %q %s", cur.Title, cur.Status)
			}
		})
	}
	for _, lost := range []struct{ name, holder, want string }{
		{"released edit lock", "", "編集ロック"},
		{"edit lock taken over", studentB.ID, studentB.DisplayName + "さんが編集中"},
	} {
		t.Run(lost.name, func(t *testing.T) {
			id := seedArticle(t, env.db, article.Article{Title: "保存済み", ContentMarkdown: "本文", Status: article.StatusReview, AuthorID: studentA.ID})
			setSyncWriteHook(t, func(id string) {
				if err := env.server.locker.ForceUnlock(t.Context(), id); err != nil {
					t.Fatal(err)
				}
				if lost.holder != "" {
					if _, err := env.server.locker.Acquire(t.Context(), id, lost.holder); err != nil {
						t.Fatal(err)
					}
				}
			})
			rec := env.call(editor, env.latest(submitRequest(SyncArticle{ID: id, Title: "PC の題", ContentMarkdown: "PC の本文"})))
			expectSyncStatus(t, rec, http.StatusConflict)
			if !strings.Contains(rec.Body.String(), lost.want) {
				t.Errorf("body = %s, want %q", rec.Body, lost.want)
			}
			if a := env.getArticle(id); a.Title != "保存済み" || len(env.revisionsOf(id)) != 0 {
				t.Errorf("save after losing the lock: %+v", a)
			}
		})
	}
	t.Run("checkout", func(t *testing.T) {
		id := seedArticle(t, env.db, article.Article{Title: "サーバーの題", ContentMarkdown: "本文",
			Status: article.StatusReview, AuthorID: studentA.ID})
		setSyncWriteHook(t, func(id string) {
			if err := env.server.articles.SetCheckout(context.Background(), id, "鈴木", "other-pc", time.Now()); err != nil {
				t.Fatal(err)
			}
		})
		rec := env.call(editor, env.latest(submitRequest(SyncArticle{ID: id, Title: "PC の題", ContentMarkdown: "PC の本文"})))
		expectSyncStatus(t, rec, http.StatusConflict)
		if !strings.Contains(rec.Body.String(), SyncCheckedOutCode) {
			t.Errorf("want checked_out, got %s", rec.Body.String())
		}
		if a := env.getArticle(id); a.Title != "サーバーの題" {
			t.Errorf("article overwritten despite another PC's checkout: %q", a.Title)
		}
	})
}

// setSyncWriteHook は、同期の全文保存が版を確かめた後・記事を書き込む直前に f を1回呼ぶようにする。
func setSyncWriteHook(t *testing.T, f func(id string)) {
	t.Helper()
	syncBeforeArticleWrite = func(id string) {
		syncBeforeArticleWrite = nil
		f(id)
	}
	onCleanup(t, func() { syncBeforeArticleWrite = nil })
}

func TestSyncFetchPublishedAndPendingHasMore(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	writer := env.token("田中", auth.RoleWriter)
	editor := env.token("佐藤", auth.RoleEditor)
	adminTok := env.token("管理", auth.RoleAdmin)

	base := time.Now().UTC().Add(-time.Hour)
	seedPub := func(title, slug string, offset time.Duration) string {
		pub := base.Add(offset)
		return seedArticle(t, env.db, article.Article{
			Title: title, Slug: slug, ContentMarkdown: "本文:" + title,
			Status: article.StatusPublished, PublishedAt: &pub, AuthorID: studentA.ID,
		})
	}
	idOld := seedPub("100%学祭レポート", "fes-100pct", 0)
	idMid := seedPub("春休み案内", "spring-guide", time.Minute)
	idNew := seedPub("学祭プログラム案内", "fes-program", 2*time.Minute)
	seedArticle(t, env.db, article.Article{Title: "下書き記事", Status: article.StatusDraft, AuthorID: studentA.ID})
	seedArticle(t, env.db, article.Article{Title: "校閲待ち記事", Status: article.StatusReview, AuthorID: studentA.ID})
	seedArticle(t, env.db, article.Article{Title: "予約記事", Status: article.StatusPublished, PublishedAt: timePtr(time.Now().Add(time.Hour)), AuthorID: studentA.ID})
	seedArticle(t, env.db, article.Article{Title: "削除記事", Status: article.StatusDeleted, AuthorID: studentA.ID})

	// 公開記事に確認待ちの変更案があっても、fetch_published では提案の中身を漏らさない。
	propBody := "変更案の本文"
	propID := env.seedProposal(idNew, "prop-1", mcp.ProposalChanges{ContentMarkdown: &propBody})

	// writer / editor / admin 全員が取得でき、limit/offset/has_more が効く。
	for _, tok := range []string{writer, editor, adminTok} {
		rec := env.call(tok, SyncRequest{Action: SyncActionFetchPublished, Limit: 2, Offset: 0})
		expectSyncStatus(t, rec, http.StatusOK)
		res := decodeSync[SyncPublishedResponse](t, rec)
		if res.Action != SyncActionFetchPublished || !res.HasMore || len(res.Articles) != 2 {
			t.Fatalf("page 1 = action:%s has_more:%v len:%d", res.Action, res.HasMore, len(res.Articles))
		}
		if res.Articles[0].ID != idNew || res.Articles[1].ID != idMid {
			t.Fatalf("unexpected order = [%s %s], want [%s %s]", res.Articles[0].ID, res.Articles[1].ID, idNew, idMid)
		}
		pp := res.Articles[0].PendingProposal
		if pp == nil || pp.ID != propID || !pp.HasContent || pp.ContentMarkdown != "" || pp.Title != "" {
			t.Fatalf("proposal leaked or missing summary = %+v", pp)
		}
	}

	// 2ページ目は 1件のみ返り has_more=false。
	rec := env.call(writer, SyncRequest{Action: SyncActionFetchPublished, Limit: 2, Offset: 2})
	expectSyncStatus(t, rec, http.StatusOK)
	page2 := decodeSync[SyncPublishedResponse](t, rec)
	if page2.HasMore || len(page2.Articles) != 1 || page2.Articles[0].ID != idOld {
		t.Fatalf("page 2 = %+v", page2)
	}

	// q でタイトル・スラッグ検索でき、% は文字どおりエスケープして一致させる。
	rec = env.call(writer, SyncRequest{Action: SyncActionFetchPublished, Query: "100%"})
	expectSyncStatus(t, rec, http.StatusOK)
	qRes := decodeSync[SyncPublishedResponse](t, rec)
	if len(qRes.Articles) != 1 || qRes.Articles[0].ID != idOld {
		t.Fatalf("escaped %% search = %+v", qRes)
	}

	rec = env.call(writer, SyncRequest{Action: SyncActionFetchPublished, Query: "spring-guide"})
	expectSyncStatus(t, rec, http.StatusOK)
	slugRes := decodeSync[SyncPublishedResponse](t, rec)
	if len(slugRes.Articles) != 1 || slugRes.Articles[0].ID != idMid {
		t.Fatalf("slug search = %+v", slugRes)
	}

	// fetch_pending の has_more: 200件以下は false、201件で true。
	recPending := env.call(editor, SyncRequest{Action: SyncActionFetchPending})
	expectSyncStatus(t, recPending, http.StatusOK)
	if p := decodeSync[SyncPendingResponse](t, recPending); p.HasMore {
		t.Fatalf("expected has_more=false when <= 200")
	}
	for i := 0; i < maxPendingArticles; i++ {
		seedArticle(t, env.db, article.Article{
			Title: fmt.Sprintf("審査%03d", i), Slug: fmt.Sprintf("review-%03d", i),
			Status: article.StatusReview, AuthorID: studentA.ID,
		})
	}
	recOver := env.call(editor, SyncRequest{Action: SyncActionFetchPending})
	expectSyncStatus(t, recOver, http.StatusOK)
	over := decodeSync[SyncPendingResponse](t, recOver)
	if !over.HasMore || len(over.Articles) != maxPendingArticles {
		t.Fatalf("fetch_pending >200: has_more=%v len=%d", over.HasMore, len(over.Articles))
	}
}

// 書き手が公開中の記事と自分の予約中の記事に送った変更は、記事を書き換えずに変更案（Proposal）になる。ほかの人の予約中・下書きの
// 記事には、変更案も 403 で出せない。
func TestSyncWriterProposalOnLiveAndScheduled(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	writer, writerID := env.syncMember("田中", auth.RoleWriter)
	editor := env.token("佐藤", auth.RoleEditor)

	imgs := localImages(t, 12, 8)
	imgName := imgs[0].Name
	past := time.Now().UTC().Add(-2 * time.Hour)
	pubID := seedArticle(t, env.db, article.Article{
		Title: "公開中タイトル", Slug: "pub-prop", ContentMarkdown: "公開本文",
		Status: article.StatusPublished, PublishedAt: &past, AuthorID: studentA.ID,
	})
	future := time.Now().UTC().Add(48 * time.Hour)
	// 予約中・下書きの記事は書き手自身のもの（ほかの人の予約中・下書きは下の 4) で 403 になる）。
	schedID := seedArticle(t, env.db, article.Article{
		Title: "予約中タイトル", Slug: "sched-prop", ContentMarkdown: "予約本文",
		Status: article.StatusPublished, PublishedAt: &future, AuthorID: writerID,
	})
	draftID := seedArticle(t, env.db, article.Article{
		Title: "下書き", Slug: "draft-prop", ContentMarkdown: "下書き本文",
		Status: article.StatusDraft, AuthorID: writerID,
	})

	// 1) writer が submit_draft で公開済み記事を更新しようとすると本番は上書きせず Proposal に保存する。
	pubArt := env.getArticle(pubID)
	pubStored, _ := storedSyncArticle(t.Context(), env.db, pubID)
	rec := env.call(writer, SyncRequest{
		Action:          SyncActionSubmitDraft,
		BaseUpdatedAt:   &pubArt.UpdatedAt,
		BaseFingerprint: pubStored.fingerprint(),
		Article: &SyncArticle{
			ID: pubID, Title: "変更案タイトル", ContentMarkdown: "改訂 ![図](" + UploadURLPrefix + imgName + ")", Excerpt: "新しい抜粋",
		},
		Images: []SyncImage{imgs[0]},
	})
	expectSyncStatus(t, rec, http.StatusOK)
	subRes := decodeSync[SyncSubmitResponse](t, rec)
	if !subRes.Proposed || subRes.ProposalID == "" || subRes.Created || len(subRes.Images) != 1 {
		t.Fatalf("writer proposal response = %+v", subRes)
	}
	// 本番記事は変わっていない。
	afterPub := env.getArticle(pubID)
	if afterPub.Title != "公開中タイトル" || afterPub.ContentMarkdown != "公開本文" || afterPub.Status != article.StatusPublished {
		t.Fatalf("live article mutated by writer: %+v", afterPub)
	}
	// Proposal が保存されており、編集者が fetch_proposal -> accept で反映できる。
	prop, err := mcp.LoadProposal(t.Context(), env.db, pubID)
	if err != nil || prop == nil || prop.ID != subRes.ProposalID {
		t.Fatalf("LoadProposal = %v, %+v", err, prop)
	}
	if prop.Changes.Title == nil || *prop.Changes.Title != "変更案タイトル" || prop.Changes.ContentMarkdown == nil {
		t.Fatalf("proposal changes = %+v", prop.Changes)
	}

	// editor が fetch_pending -> fetch_proposal -> resolve_proposal(accept) で公開記事へ反映する。
	pendRec := env.call(editor, SyncRequest{Action: SyncActionFetchPending})
	expectSyncStatus(t, pendRec, http.StatusOK)
	pend := decodeSync[SyncPendingResponse](t, pendRec)
	if len(pend.Proposals) != 1 || pend.Proposals[0].ID != pubID || pend.Proposals[0].PendingProposal.ID != prop.ID {
		t.Fatalf("fetch_pending proposals = %+v", pend.Proposals)
	}
	fpRec := env.call(editor, SyncRequest{Action: SyncActionFetchProposal, ArticleID: pubID})
	expectSyncStatus(t, fpRec, http.StatusOK)
	fpRes := decodeSync[SyncProposalResponse](t, fpRec)
	accRec := env.call(editor, SyncRequest{
		Action:         SyncActionResolveProposal,
		ArticleID:      pubID,
		ProposalAction: SyncProposalAccept,
		ProposalID:     prop.ID,
		BaseVersion:    fpRes.Article.Version,
	})
	expectSyncStatus(t, accRec, http.StatusOK)
	if merged := env.getArticle(pubID); merged.Title != "変更案タイトル" || !strings.Contains(merged.ContentMarkdown, imgName) || merged.Status != article.StatusPublished {
		t.Fatalf("merged published article = %+v", merged)
	}

	// 2) 自分の予約中記事への writer の submit_draft / submit_proposal も同様に Proposal として保存され予約を壊さない。
	schedArt := env.getArticle(schedID)
	schedStored, _ := storedSyncArticle(t.Context(), env.db, schedID)
	recSched := env.call(writer, SyncRequest{
		Action:          SyncActionSubmitProposal,
		BaseUpdatedAt:   &schedArt.UpdatedAt,
		BaseFingerprint: schedStored.fingerprint(),
		Article:         &SyncArticle{ID: schedID, Title: "予約の変更案", ContentMarkdown: "予約改訂本文"},
	})
	expectSyncStatus(t, recSched, http.StatusOK)
	schedSub := decodeSync[SyncSubmitResponse](t, recSched)
	if schedSub.Action != SyncActionSubmitProposal || !schedSub.Proposed || schedSub.ProposalID == "" {
		t.Fatalf("scheduled proposal = %+v", schedSub)
	}
	if cur := env.getArticle(schedID); cur.Title != "予約中タイトル" || cur.PublishedAt == nil || !cur.PublishedAt.Equal(schedArt.PublishedAt.UTC()) {
		t.Fatalf("scheduled article mutated = %+v", cur)
	}

	// 3) エラーケース・ガード: 下書きは submit_proposal 409、存在しない記事は 404、古い BaseUpdatedAt/Fingerprint は 409、他者チェックアウトも 409。
	draftArt := env.getArticle(draftID)
	expectSyncStatus(t, env.call(writer, SyncRequest{
		Action: SyncActionSubmitProposal, BaseUpdatedAt: &draftArt.UpdatedAt,
		Article: &SyncArticle{ID: draftID, Title: "x", ContentMarkdown: "y"},
	}), http.StatusConflict)
	expectSyncStatus(t, env.call(writer, SyncRequest{
		Action: SyncActionSubmitProposal, BaseUpdatedAt: &past,
		Article: &SyncArticle{ID: "missing-id", Title: "x", ContentMarkdown: "y"},
	}), http.StatusNotFound)

	curPub := env.getArticle(pubID)
	expectSyncStatus(t, env.call(writer, SyncRequest{
		Action: SyncActionSubmitProposal, BaseUpdatedAt: timePtr(curPub.UpdatedAt.Add(-time.Minute)),
		Article: &SyncArticle{ID: pubID, Title: "stale", ContentMarkdown: "y"},
	}), http.StatusConflict)
	expectSyncStatus(t, env.call(writer, SyncRequest{
		Action: SyncActionSubmitProposal, BaseUpdatedAt: &curPub.UpdatedAt, BaseFingerprint: "wrong-fp",
		Article: &SyncArticle{ID: pubID, Title: "bad-fp", ContentMarkdown: "y"},
	}), http.StatusConflict)

	if err := env.server.articles.SetCheckout(t.Context(), pubID, "鈴木", "other-pc", time.Now()); err != nil {
		t.Fatal(err)
	}
	// 変更案の提出は編集中の印を要求せず、外しもしない（公開記事を編集中の PC の編集は妨げない）。
	expectSyncStatus(t, env.call(writer, SyncRequest{
		Action: SyncActionSubmitProposal, BaseUpdatedAt: &curPub.UpdatedAt,
		Article: &SyncArticle{ID: pubID, Title: "checked", ContentMarkdown: "y"},
	}), http.StatusOK)
	if a := env.getArticle(pubID); a.CheckedOutBy != "鈴木" || a.CheckedOutClient != "other-pc" {
		t.Errorf("proposal cleared the checkout: %+v", a)
	}

	// 4) ほかの人の予約中・下書きの記事には、書き手は変更案も出せない（403）。案は保存せず、記事の本文も返さない。
	othersSched := seedArticle(t, env.db, article.Article{
		Title: "人の予約", Slug: "others-sched", ContentMarkdown: "人の予約本文",
		Status: article.StatusPublished, PublishedAt: &future, AuthorID: studentA.ID,
	})
	othersDraft := seedArticle(t, env.db, article.Article{
		Title: "人の下書き", Slug: "others-draft", ContentMarkdown: "人の下書き本文", Status: article.StatusDraft, AuthorID: studentA.ID,
	})
	for _, id := range []string{othersSched, othersDraft} {
		for _, action := range []string{SyncActionSubmitProposal, SyncActionSubmitDraft} {
			a := env.getArticle(id)
			rec := env.call(writer, SyncRequest{
				Action: action, BaseUpdatedAt: &a.UpdatedAt,
				Article: &SyncArticle{ID: id, Title: "人の記事への案", ContentMarkdown: "y"},
			})
			expectSyncStatus(t, rec, http.StatusForbidden)
			if strings.Contains(rec.Body.String(), "本文") {
				t.Errorf("%s on %s leaked the article: %s", action, id, rec.Body.String())
			}
			if p, err := mcp.LoadProposal(t.Context(), env.db, id); err != nil || p != nil {
				t.Errorf("%s on %s saved a proposal: %+v (%v)", action, id, p, err)
			}
			if cur := env.getArticle(id); cur.Title != a.Title || !cur.UpdatedAt.Equal(a.UpdatedAt) || cur.LockedBy != nil {
				t.Errorf("%s on %s changed the article: %+v", action, id, cur)
			}
		}
	}
}

func TestSyncUnpublishAndUnscheduleGuards(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	sato := env.token("佐藤", auth.RoleEditor)
	suzuki := env.token("鈴木", auth.RoleEditor)

	past := time.Now().UTC().Add(-time.Hour)
	pubID := seedArticle(t, env.db, article.Article{
		Title: "公開済み", Slug: "unpub-guard", ContentMarkdown: "本文",
		Status: article.StatusPublished, PublishedAt: &past, AuthorID: studentA.ID,
	})
	future := time.Now().UTC().Add(48 * time.Hour)
	schedID := seedArticle(t, env.db, article.Article{
		Title: "予約済み", Slug: "unsched-guard", ContentMarkdown: "本文",
		Status: article.StatusPublished, PublishedAt: &future, AuthorID: studentA.ID,
	})

	// 他の人がチェックアウト中なら unpublish / unschedule は 409 で拒否される。
	if err := env.server.articles.SetCheckout(t.Context(), pubID, "鈴木", "pc-suzuki", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := env.server.articles.SetCheckout(t.Context(), schedID, "鈴木", "pc-suzuki", time.Now()); err != nil {
		t.Fatal(err)
	}
	expectSyncStatus(t, env.call(sato, SyncRequest{Action: SyncActionUnpublishArticle, ArticleID: pubID, ClientID: "pc-sato"}), http.StatusConflict)
	expectSyncStatus(t, env.call(sato, SyncRequest{Action: SyncActionUnscheduleArticle, ArticleID: schedID, ClientID: "pc-sato"}), http.StatusConflict)

	// BaseUpdatedAt / BaseFingerprint が古い場合は、チェックアウト保持者でも 409 conflict を返す。
	pubArt := env.getArticle(pubID)
	schedArt := env.getArticle(schedID)
	expectSyncStatus(t, env.call(suzuki, SyncRequest{
		Action: SyncActionUnpublishArticle, ArticleID: pubID, ClientID: "pc-suzuki",
		BaseUpdatedAt: timePtr(pubArt.UpdatedAt.Add(-time.Minute)),
	}), http.StatusConflict)
	expectSyncStatus(t, env.call(suzuki, SyncRequest{
		Action: SyncActionUnpublishArticle, ArticleID: pubID, ClientID: "pc-suzuki",
		BaseUpdatedAt: &pubArt.UpdatedAt, BaseFingerprint: "bad-fp",
	}), http.StatusConflict)
	expectSyncStatus(t, env.call(suzuki, SyncRequest{
		Action: SyncActionUnscheduleArticle, ArticleID: schedID, ClientID: "pc-suzuki",
		BaseUpdatedAt: timePtr(schedArt.UpdatedAt.Add(-time.Minute)),
	}), http.StatusConflict)
	expectSyncStatus(t, env.call(suzuki, SyncRequest{
		Action: SyncActionUnscheduleArticle, ArticleID: schedID, ClientID: "pc-suzuki",
		BaseUpdatedAt: &schedArt.UpdatedAt, BaseFingerprint: "bad-fp",
	}), http.StatusConflict)

	// Force=true か本人 + 一致する BaseUpdatedAt・BaseFingerprint なら成功し、version と last_edited_by が更新される。
	pubStored, _ := storedSyncArticle(t.Context(), env.db, pubID)
	rec := env.call(sato, SyncRequest{
		Action: SyncActionUnpublishArticle, ArticleID: pubID, ClientID: "pc-sato", Force: true,
		BaseUpdatedAt: &pubArt.UpdatedAt, BaseFingerprint: pubStored.fingerprint(),
	})
	expectSyncStatus(t, rec, http.StatusOK)
	afterPub := env.getArticle(pubID)
	if afterPub.Status != article.StatusDraft || afterPub.Version != pubArt.Version+1 || afterPub.LastEditedBy == "" {
		t.Fatalf("after guarded unpublish = %+v", afterPub)
	}

	schedStored, _ := storedSyncArticle(t.Context(), env.db, schedID)
	rec = env.call(suzuki, SyncRequest{
		Action: SyncActionUnscheduleArticle, ArticleID: schedID, ClientID: "pc-suzuki",
		BaseUpdatedAt: &schedArt.UpdatedAt, BaseFingerprint: schedStored.fingerprint(),
	})
	expectSyncStatus(t, rec, http.StatusOK)
	afterSched := env.getArticle(schedID)
	if afterSched.Status != article.StatusReview || afterSched.Version != schedArt.Version+1 || afterSched.LastEditedBy == "" {
		t.Fatalf("after guarded unschedule = %+v", afterSched)
	}
}

func TestSyncBaseFingerprintAndLastEditedByStrictness(t *testing.T) {
	env := newSyncEnv(t)
	sato := env.token("佐藤", auth.RoleEditor)
	suzuki := env.token("鈴木", auth.RoleEditor)

	id := seedArticle(t, env.db, article.Article{
		Title: "元の題", Slug: "strict-fp", ContentMarkdown: "元の本文",
		Status: article.StatusReview, AuthorID: studentA.ID,
	})
	a := env.getArticle(id)

	// BaseUpdatedAt が一致していても BaseFingerprint が違えば 409 conflict を返す。
	for _, action := range []string{SyncActionSubmitDraft, SyncActionPublishArticle} {
		rec := env.call(sato, SyncRequest{
			Action:          action,
			BaseUpdatedAt:   &a.UpdatedAt,
			BaseFingerprint: "mismatched-fingerprint",
			Article:         &SyncArticle{ID: id, Title: "更新", ContentMarkdown: "更新本文"},
		})
		expectSyncStatus(t, rec, http.StatusConflict)
		if res := decodeSync[SyncConflictResponse](t, rec); res.Code != SyncConflictCode {
			t.Fatalf("%s mismatch code = %q", action, res.Code)
		}
	}

	// BaseFingerprint が空のまま読み取りから保存までの間に DB の内容だけ同じ updated_at のまま変わった場合も ErrChanged -> 409 で拒否する。
	setSyncWriteHook(t, func(aid string) {
		if _, err := env.db.Exec(`UPDATE articles SET content_markdown = '別人が直した本文' WHERE id = ?`, aid); err != nil {
			t.Fatal(err)
		}
	})
	recRace := env.call(sato, SyncRequest{
		Action:        SyncActionSubmitDraft,
		BaseUpdatedAt: &a.UpdatedAt,
		Article:       &SyncArticle{ID: id, Title: "競合する更新", ContentMarkdown: "競合本文"},
	})
	expectSyncStatus(t, recRace, http.StatusConflict)
	if cur := env.getArticle(id); cur.ContentMarkdown != "別人が直した本文" {
		t.Fatalf("race overwrote article: %q", cur.ContentMarkdown)
	}

	// 正常な更新では LastEditedBy が実行ユーザー（佐藤 → 鈴木）になり、AuthorID は元の著者のまま保たれる。
	cur := env.getArticle(id)
	stored, _ := storedSyncArticle(t.Context(), env.db, id)
	expectSyncStatus(t, env.call(sato, SyncRequest{
		Action: SyncActionSubmitDraft, BaseUpdatedAt: &cur.UpdatedAt, BaseFingerprint: stored.fingerprint(),
		Article: &SyncArticle{ID: id, Title: "佐藤が編集", ContentMarkdown: "佐藤の本文"},
	}), http.StatusOK)
	afterSato := env.getArticle(id)
	var satoUserID string
	if err := env.db.Get(&satoUserID, `SELECT id FROM users WHERE display_name = ? ORDER BY created_at DESC LIMIT 1`, "佐藤"); err != nil {
		t.Fatalf("lookup sato sync user: %v", err)
	}
	if afterSato.AuthorID != studentA.ID || afterSato.LastEditedBy != satoUserID {
		t.Fatalf("afterSato author=%q last_edited_by=%q (want %q %q)", afterSato.AuthorID, afterSato.LastEditedBy, studentA.ID, satoUserID)
	}

	stored2, _ := storedSyncArticle(t.Context(), env.db, id)
	expectSyncStatus(t, env.call(suzuki, SyncRequest{
		Action: SyncActionPublishArticle, BaseUpdatedAt: &afterSato.UpdatedAt, BaseFingerprint: stored2.fingerprint(),
		Article: &SyncArticle{ID: id, Title: "鈴木が公開", ContentMarkdown: "鈴木の本文"},
	}), http.StatusOK)
	afterSuzuki := env.getArticle(id)
	var suzukiUserID string
	if err := env.db.Get(&suzukiUserID, `SELECT id FROM users WHERE display_name = ? ORDER BY created_at DESC LIMIT 1`, "鈴木"); err != nil {
		t.Fatalf("lookup suzuki sync user: %v", err)
	}
	if afterSuzuki.AuthorID != studentA.ID || afterSuzuki.LastEditedBy != suzukiUserID {
		t.Fatalf("afterSuzuki author=%q last_edited_by=%q (want %q %q)", afterSuzuki.AuthorID, afterSuzuki.LastEditedBy, studentA.ID, suzukiUserID)
	}
}

func TestSyncPartialPreconditionsRequireBaseUpdatedAt(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	sato := env.token("佐藤", auth.RoleEditor)

	pubID := seedArticle(t, env.db, article.Article{
		Title: "公開中記事", Slug: "req-base-pub", ContentMarkdown: "本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: chief.ID,
	})
	future := time.Now().UTC().Add(24 * time.Hour)
	schedID := seedArticle(t, env.db, article.Article{
		Title: "予約記事", Slug: "req-base-sched", ContentMarkdown: "本文",
		Status: article.StatusPublished, PublishedAt: &future, AuthorID: chief.ID,
	})
	reviewID := seedArticle(t, env.db, article.Article{
		Title: "校閲待ち記事", Slug: "req-base-review", ContentMarkdown: "本文",
		Status: article.StatusReview, AuthorID: chief.ID,
	})

	for _, req := range []SyncRequest{
		{Action: SyncActionUnpublishArticle, ArticleID: pubID},
		{Action: SyncActionUnscheduleArticle, ArticleID: schedID},
		{Action: SyncActionScheduleArticle, ArticleID: reviewID, PublishAt: &future},
		{Action: SyncActionPublishArticle, ArticleID: reviewID},
	} {
		rec := env.call(sato, req)
		expectSyncStatus(t, rec, http.StatusConflict)
		var out struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s: %v", req.Action, err)
		}
		if out.Code != SyncConflictCode {
			t.Fatalf("%s code = %q, want %q", req.Action, out.Code, SyncConflictCode)
		}
	}
}
