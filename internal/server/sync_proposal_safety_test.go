package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
)

// seedPublishedForProposal は公開中の記事を置き、書き手が変更案を出すときに送る版（base_updated_at・base_fingerprint）を返す。
func (e *syncEnv) seedPublishedForProposal(slug string) (string, SyncRequest) {
	e.t.Helper()
	past := time.Now().UTC().Add(-2 * time.Hour)
	id := seedArticle(e.t, e.db, article.Article{Title: "公開中", Slug: slug, ContentMarkdown: "公開本文", Excerpt: "公開抜粋",
		Status: article.StatusPublished, PublishedAt: &past, AuthorID: studentA.ID})
	return id, e.proposalBase(id)
}

// proposalBase は記事 id の今の版を送る要求のひな形を返す。
func (e *syncEnv) proposalBase(id string) SyncRequest {
	e.t.Helper()
	a := e.getArticle(id)
	stored, err := storedSyncArticle(e.t.Context(), e.db, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return SyncRequest{Action: SyncActionSubmitProposal, BaseUpdatedAt: &a.UpdatedAt, BaseFingerprint: stored.fingerprint()}
}

// 書き手の変更案は、タイトル・抜粋・本文・アイキャッチだけを案にする。差分の画面に出ない slug・kind・lang・
// translation_group_id・source_article_id が送られても案に入れず、承認しても公開記事のそれらは変わらない。
func TestSyncProposalKeepsOnlyVisibleFields(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	writer := env.token("山田", auth.RoleWriter)
	editor := env.token("佐藤", auth.RoleEditor)
	id, req := env.seedPublishedForProposal("live-fields")
	before := env.getArticle(id)

	feat := "/uploads/hero.webp"
	req.Article = &SyncArticle{
		ID: id, Title: "新しい題", ContentMarkdown: "新しい本文", Excerpt: "新しい抜粋", FeaturedImageURL: &feat,
		Slug: "hijacked-slug", Kind: article.KindPage, Lang: "en", TranslationGroupID: "other-group", SourceArticleID: "other-source",
	}
	rec := env.call(writer, req)
	expectSyncStatus(t, rec, http.StatusOK)

	prop, err := mcp.LoadProposal(t.Context(), env.db, id)
	if err != nil || prop == nil {
		t.Fatalf("LoadProposal = %v, %v", prop, err)
	}
	c := prop.Changes
	if c.Title == nil || c.ContentMarkdown == nil || c.Excerpt == nil || c.FeaturedImage == nil {
		t.Errorf("visible fields missing from proposal: %v", c.Fields())
	}
	if c.Slug != nil || c.Kind != nil || c.Lang != nil || c.TranslationGroupID != nil || c.SourceArticleID != nil || c.CategoryID != nil {
		t.Errorf("proposal kept hidden fields: %v", c.Fields())
	}

	fp := decodeSync[SyncProposalResponse](t, env.call(editor, SyncRequest{Action: SyncActionFetchProposal, ArticleID: id}))
	expectSyncStatus(t, env.call(editor, SyncRequest{Action: SyncActionResolveProposal, ArticleID: id,
		ProposalAction: SyncProposalAccept, ProposalID: prop.ID, BaseVersion: fp.Article.Version}), http.StatusOK)
	after := env.getArticle(id)
	if after.Title != "新しい題" || after.Excerpt != "新しい抜粋" || after.FeaturedImage != feat {
		t.Errorf("visible fields not applied: %+v", after)
	}
	if after.Slug != before.Slug || after.Kind != before.Kind || after.Lang != before.Lang ||
		after.TranslationGroupID != before.TranslationGroupID || after.SourceArticleID != before.SourceArticleID {
		t.Errorf("hidden fields changed: before %q/%q/%q/%q/%v after %q/%q/%q/%q/%v", before.Slug, before.Kind, before.Lang, before.TranslationGroupID,
			before.SourceArticleID, after.Slug, after.Kind, after.Lang, after.TranslationGroupID, after.SourceArticleID)
	}
}

// 古い案や外から置かれた案に画面外の列が入っていても、Apply は公開記事のそれらを書き換えない。
func TestProposalChangesApplyIgnoresHiddenFields(t *testing.T) {
	t.Parallel()
	str := func(s string) *string { return &s }
	kind := article.KindPage
	a := article.Article{ID: "a1", Title: "題", Slug: "keep", Kind: article.KindPost, Lang: "ja", TranslationGroupID: "a1", ContentMarkdown: "本文"}
	got := mcp.ProposalChanges{
		Title: str("新題"), ContentMarkdown: str("新本文"), Excerpt: str("抜粋"), FeaturedImage: str("/uploads/x.webp"),
		Slug: str("evil"), Kind: &kind, Lang: str("en"), TranslationGroupID: str("g"), SourceArticleID: str("s"),
	}.Apply(a)
	if got.Title != "新題" || got.ContentMarkdown != "新本文" || got.Excerpt != "抜粋" || got.FeaturedImage != "/uploads/x.webp" {
		t.Errorf("visible fields not applied: %+v", got)
	}
	if got.Slug != "keep" || got.Kind != article.KindPost || got.Lang != "ja" || got.TranslationGroupID != "a1" || got.SourceArticleID.Valid {
		t.Errorf("hidden fields applied: %+v", got)
	}
}

// ほかのユーザーや AI アプリの未処理の変更案があれば、黙って置き換えずに 409 を返し、先の案はそのまま残る。
// 同じ人が出し直した案は置き換える。
func TestSyncProposalDoesNotOverwriteOthersProposal(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	writer := env.token("山田", auth.RoleWriter)
	other := env.token("鈴木", auth.RoleWriter)
	id, req := env.seedPublishedForProposal("live-pending")
	env.seedProposal(id, "ai-proposal", mcp.ProposalChanges{Title: strPtr("AI の題")})

	req.Article = &SyncArticle{ID: id, Title: "山田の題", ContentMarkdown: "山田の本文"}
	rec := env.call(writer, req)
	expectSyncStatus(t, rec, http.StatusConflict)
	if !strings.Contains(rec.Body.String(), "proposal_pending") {
		t.Errorf("body = %s, want code proposal_pending", rec.Body)
	}
	if p, _ := mcp.LoadProposal(t.Context(), env.db, id); p == nil || p.ID != "ai-proposal" {
		t.Fatalf("pending proposal was replaced: %+v", p)
	}

	// 先の案を片付ければ出せる。同じ人の出し直しは置き換え、別の人は断られる。
	if _, err := mcp.DeleteProposal(t.Context(), env.db, id, "ai-proposal"); err != nil {
		t.Fatal(err)
	}
	expectSyncStatus(t, env.call(writer, req), http.StatusOK)
	first, _ := mcp.LoadProposal(t.Context(), env.db, id)
	req = env.proposalBase(id)
	req.Article = &SyncArticle{ID: id, Title: "山田の題 2", ContentMarkdown: "山田の本文"}
	expectSyncStatus(t, env.call(writer, req), http.StatusOK)
	second, _ := mcp.LoadProposal(t.Context(), env.db, id)
	if first == nil || second == nil || second.ID == first.ID || second.Changes.Title == nil || *second.Changes.Title != "山田の題 2" {
		t.Errorf("own proposal not replaced: first %+v second %+v", first, second)
	}
	req.Article = &SyncArticle{ID: id, Title: "鈴木の題", ContentMarkdown: "山田の本文"}
	expectSyncStatus(t, env.call(other, req), http.StatusConflict)
	if p, _ := mcp.LoadProposal(t.Context(), env.db, id); p == nil || p.ID != second.ID {
		t.Errorf("other user's submission replaced the proposal: %+v", p)
	}
}

func TestSyncProposalPreservesSameUsersOtherChannels(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	writer := env.token("山田", auth.RoleWriter)
	id, req := env.seedPublishedForProposal("channel")
	req.Article = &SyncArticle{ID: id, Title: "PC の題", ContentMarkdown: "本文"}
	expectSyncStatus(t, env.call(writer, req), http.StatusOK)
	first, err := mcp.LoadProposal(t.Context(), env.db, id)
	if err != nil || first == nil || first.Channel != mcp.ProposalChannelSync {
		t.Fatalf("first proposal = %+v, %v; want channel %q", first, err, mcp.ProposalChannelSync)
	}
	key := mcp.ProposalKeyPrefix + id
	for _, channel := range []string{"mcp", ""} {
		// 提出者を維持して別経路の案を置く。旧版には channel が無い。
		if _, err := env.db.Exec(`UPDATE settings SET value = CASE WHEN ? = '' THEN json_remove(value, '$.channel')
			ELSE json_set(value, '$.channel', ?) END WHERE key = ?`, channel, channel, key); err != nil {
			t.Fatal(err)
		}
		rec := env.call(writer, req)
		expectSyncStatus(t, rec, http.StatusConflict)
		if !strings.Contains(rec.Body.String(), "proposal_pending") {
			t.Errorf("channel %q: %s", channel, rec.Body)
		}
		if p, err := mcp.LoadProposal(t.Context(), env.db, id); err != nil || p == nil || p.ID != first.ID {
			t.Fatalf("channel %q: pending proposal = %+v, %v", channel, p, err)
		}
	}
}

func TestSyncAcceptLegacyProposalChangesOnlyFourFields(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	editor := env.token("佐藤", auth.RoleEditor)
	id, _ := env.seedPublishedForProposal("legacy")
	before := env.getArticle(id)
	other := seedCategory(t, env.db, "別のカテゴリー", "other-category", "")
	page := article.KindPage
	env.seedProposal(id, "legacy", mcp.ProposalChanges{
		Title: strPtr("新題"), ContentMarkdown: strPtr("新本文"), Excerpt: strPtr("新抜粋"), FeaturedImage: strPtr("/uploads/new.webp"),
		CategoryID: &other, Slug: strPtr("other"), Kind: &page, Lang: strPtr("en"),
		TranslationGroupID: strPtr("other-group"), SourceArticleID: strPtr("other-source"),
	})
	version := env.fetchProposal(editor, id).Version
	if code, body := env.resolve(editor, id, SyncProposalAccept, "legacy", version); code != http.StatusOK {
		t.Fatalf("accept = %d %s", code, body)
	}
	after := env.getArticle(id)
	if after.Title != "新題" || after.ContentMarkdown != "新本文" || after.Excerpt != "新抜粋" || after.FeaturedImage != "/uploads/new.webp" ||
		after.CategoryID != before.CategoryID || after.Slug != before.Slug || after.Kind != before.Kind || after.Lang != before.Lang ||
		after.TranslationGroupID != before.TranslationGroupID || after.SourceArticleID != before.SourceArticleID {
		t.Errorf("legacy proposal acceptance: %+v", after)
	}
}

// 変更案の提出は公開記事の編集中の印を要求せず、外しもしない。
func TestSyncProposalIgnoresCheckout(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	writer := env.token("山田", auth.RoleWriter)
	id, req := env.seedPublishedForProposal("live-checkout")
	if err := env.server.articles.SetCheckout(t.Context(), id, "佐藤", "pc-editor", time.Now()); err != nil {
		t.Fatal(err)
	}
	req = env.proposalBase(id)
	req.Article = &SyncArticle{ID: id, Title: "山田の題", ContentMarkdown: "山田の本文"}
	expectSyncStatus(t, env.call(writer, req), http.StatusOK)
	if a := env.getArticle(id); a.CheckedOutBy != "佐藤" || a.CheckedOutClient != "pc-editor" || a.CheckedOutAt == nil {
		t.Errorf("proposal cleared the editor's checkout: %+v", a)
	}
}

// 別の PC の編集中の印を引き継ぐ（force）のは公開できる立場だけ。書き手が force を付けても 409 のまま。
func TestSyncForceCheckoutRequiresPublishRole(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	// 書き手が扱える自分の下書きで確かめる（ほかの人の下書きは force の前に 403。TestSyncWriterCannotTouchOthersUnpublished）。
	writer, writerID := env.syncMember("山田", auth.RoleWriter)
	editor := env.token("佐藤", auth.RoleEditor)
	id := seedArticle(t, env.db, article.Article{Title: "下書き", Slug: "forced", ContentMarkdown: "本文", Status: article.StatusDraft, AuthorID: writerID})
	if err := env.server.articles.SetCheckout(t.Context(), id, "鈴木", "pc-other", time.Now()); err != nil {
		t.Fatal(err)
	}
	send := func(tok string) int {
		a := env.getArticle(id)
		stored, _ := storedSyncArticle(t.Context(), env.db, id)
		return env.call(tok, SyncRequest{Action: SyncActionSubmitDraft, Force: true, ClientID: "pc-mine", BaseUpdatedAt: &a.UpdatedAt, BaseFingerprint: stored.fingerprint(),
			Article: &SyncArticle{ID: id, Title: "引き継ぎ", ContentMarkdown: "本文"}}).Code
	}
	if code := send(writer); code != http.StatusConflict {
		t.Fatalf("writer force = %d, want 409", code)
	}
	if a := env.getArticle(id); a.Title != "下書き" {
		t.Errorf("writer's force overwrote the article: %+v", a)
	}
	if code := send(editor); code != http.StatusOK {
		t.Fatalf("editor force = %d, want 200", code)
	}
}

// 無効にされたユーザー（is_active = 0）の同期 API の利用は 403 で断る。
func TestSyncRejectsDeactivatedUser(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	tok := env.token("山田", auth.RoleWriter)
	body := SyncRequest{Action: SyncActionSubmitDraft, Article: &SyncArticle{Title: "下書き", ContentMarkdown: "本文"}}
	expectSyncStatus(t, env.call(tok, body), http.StatusOK)
	if res, err := env.db.Exec(`UPDATE users SET is_active = 0 WHERE id LIKE 'sync-tok-%'`); err != nil {
		t.Fatal(err)
	} else if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("deactivated %d users, want 1", n)
	}
	expectSyncStatus(t, env.call(tok, body), http.StatusForbidden)
	var n int
	if err := env.db.Get(&n, `SELECT COUNT(*) FROM articles WHERE title = '下書き'`); err != nil || n != 1 {
		t.Errorf("articles after rejected call = %d, %v; want 1", n, err)
	}
}

// 公開の取り下げは、ゴミ箱の記事を下書きに戻さない。
func TestSyncUnpublishDoesNotRestoreTrashedArticle(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	editor := env.token("佐藤", auth.RoleEditor)
	past := time.Now().UTC().Add(-time.Hour)
	id := seedArticle(t, env.db, article.Article{Title: "ゴミ箱", Slug: "trashed", ContentMarkdown: "本文", Status: article.StatusPublished, PublishedAt: &past, AuthorID: studentA.ID})
	if _, err := env.db.Exec(`UPDATE articles SET status = ? WHERE id = ?`, article.StatusDeleted, id); err != nil {
		t.Fatal(err)
	}
	a := env.getArticle(id)
	expectSyncStatus(t, env.call(editor, SyncRequest{Action: SyncActionUnpublishArticle, ArticleID: id, BaseUpdatedAt: &a.UpdatedAt}), http.StatusNotFound)
	if got := env.getArticle(id); got.Status != article.StatusDeleted {
		t.Errorf("status = %q, want deleted", got.Status)
	}
}
