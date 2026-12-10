package server

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/lock"
	"sorus/internal/mcp"
)

func TestProposalBulkDiscardUIAndFlow(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)

	// Without ?proposals=1, or when no proposals exist, bulk discard controls are not rendered.
	plain := seedArticle(t, env.db, article.Article{Title: "通常の記事", Slug: "plain-article", ContentMarkdown: "本文", Status: article.StatusPublished})
	expectNotContains(t, ed.get("/admin/articles?status=published").Body, `id="proposal-bulk-toolbar"`, `id="proposal-select-all"`)
	expectNotContains(t, ed.get("/admin/articles?proposals=1").Body, `id="proposal-bulk-toolbar"`, `id="proposal-select-all"`, `proposal_bulk.js`)

	// Seed 3 published articles with pending proposals.
	id1 := seedArticle(t, env.db, article.Article{Title: "提案記事1", Slug: "prop-1", ContentMarkdown: "本文1", Status: article.StatusPublished})
	id2 := seedArticle(t, env.db, article.Article{Title: "提案記事2", Slug: "prop-2", ContentMarkdown: "本文2", Status: article.StatusPublished})
	id3 := seedArticle(t, env.db, article.Article{Title: "提案記事3", Slug: "prop-3", ContentMarkdown: "本文3", Status: article.StatusPublished})
	now := time.Now().UTC().Truncate(time.Second)
	seedProposalRow(t, env.db, mcp.Proposal{ID: "propid1", ArticleID: id1, ProposedBy: studentA.ID, CreatedAt: now.Add(-2 * time.Minute),
		Changes: mcp.ProposalChanges{Title: newTitle("AI案1")}})
	seedProposalRow(t, env.db, mcp.Proposal{ID: "propid2", ArticleID: id2, ProposedBy: studentA.ID, CreatedAt: now.Add(-time.Minute),
		Changes: mcp.ProposalChanges{Title: newTitle("AI案2")}})
	seedProposalRow(t, env.db, mcp.Proposal{ID: "propid3", ArticleID: id3, ProposedBy: studentB.ID, CreatedAt: now,
		Changes: mcp.ProposalChanges{Title: newTitle("AI案3")}})

	// Even with proposals present, normal list without ?proposals=1 does not render bulk checkboxes.
	expectNotContains(t, ed.get("/admin/articles?status=published").Body, `id="proposal-bulk-toolbar"`, `class="proposal-bulk-checkbox`)

	list := ed.get("/admin/articles?proposals=1&status=published")
	expectStatus(t, list, http.StatusOK)
	expectContains(t, list.Body,
		`id="proposal-bulk-toolbar"`,
		`id="proposal-bulk-discard-form"`,
		`method="post"`,
		`action="/admin/proposals/discard-bulk"`,
		`data-confirm=`,
		`data-confirm-template=`,
		`data-confirm-danger`,
		`id="proposal-bulk-discard-button"`,
		`btn btn-danger`,
		`id="proposal-select-all"`,
		`id="proposal-bulk-count"`,
		`id="proposal-bulk-note"`,
		`id="proposal-bulk-review-one-link"`,
		`/edit#article-proposal`,
		`/static/js/proposal_bulk.js`,
		`form="proposal-bulk-discard-form"`,
		`name="article_ids" value="`+id1+`"`,
		`name="proposal_id_`+id1+`" value="propid1"`,
		`name="article_ids" value="`+id2+`"`,
		`name="proposal_id_`+id2+`" value="propid2"`,
		`name="article_ids" value="`+id3+`"`,
		`name="proposal_id_`+id3+`" value="propid3"`,
	)
	expectNotContains(t, list.Body, `onclick=`, `onchange=`, `onsubmit=`, plain)

	js := ed.get("/static/js/proposal_bulk.js")
	expectStatus(t, js, http.StatusOK)
	expectContains(t, js.Body, "proposal-select-all", "proposal-bulk-count", "proposal-bulk-discard-button")

	// Partial selection: discard 2 of 3 proposals without JS (pure POST form submission).
	res := ed.postForm("/admin/proposals/discard-bulk", url.Values{
		"article_ids":        {id1, id2},
		"proposal_id_" + id1: {"propid1"},
		"proposal_id_" + id2: {"propid2"},
		"return_kind":        {"post"},
		"return_status":      {"published"},
	})
	loc := expectRedirect(t, res, "/admin/articles?proposals=1&status=published&flash=proposals_discarded_bulk&discarded=2")
	afterTwo := ed.get(loc)
	expectStatus(t, afterTwo, http.StatusOK)
	expectContains(t, afterTwo.Body, "2件の変更案を破棄しました（記事は変わっていません）", `id="proposal-bulk-notice"`, `data-article-id="`+id3+`"`)
	expectNotContains(t, afterTwo.Body, `data-article-id="`+id1+`"`, `data-article-id="`+id2+`"`)

	if loadProposal(t, env.db, id1) != nil || loadProposal(t, env.db, id2) != nil {
		t.Fatal("selected proposals were not discarded")
	}
	if loadProposal(t, env.db, id3) == nil {
		t.Fatal("unselected proposal should remain")
	}
	if a1 := env.mustGetArticle(id1); a1.Title != "提案記事1" || a1.ContentMarkdown != "本文1" {
		t.Fatalf("article1 modified by discard: %+v", a1)
	}

	// Discard the remaining 1 proposal: singular message, and bulk toolbar disappears once list is empty.
	resOne := ed.postForm("/admin/proposals/discard-bulk", url.Values{
		"article_ids":        {id3},
		"proposal_id_" + id3: {"propid3"},
		"return_kind":        {"post"},
		"return_status":      {"published"},
	})
	locOne := expectRedirect(t, resOne, "/admin/articles?proposals=1&status=published&flash=proposals_discarded_bulk&discarded=1")
	afterOne := ed.get(locOne)
	expectStatus(t, afterOne, http.StatusOK)
	expectContains(t, afterOne.Body, "1件の変更案を破棄しました（記事は変わっていません）", `id="proposal-bulk-notice"`)
	expectNotContains(t, afterOne.Body, `id="proposal-bulk-toolbar"`, `id="proposal-select-all"`)
}

func stripKnownNonEN(body string) string {
	s := strings.ReplaceAll(body, chief.DisplayName, "")
	s = strings.ReplaceAll(s, studentA.DisplayName, "")
	return strings.ReplaceAll(s, "日本語 (JA)", "")
}

func TestProposalBulkDiscardEnglishRendering(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	ed.useEnglish()

	id1 := seedArticle(t, env.db, article.Article{Title: "English Post 1", Slug: "en-1", ContentMarkdown: "Body 1", Status: article.StatusPublished, Lang: "en"})
	id2 := seedArticle(t, env.db, article.Article{Title: "English Post 2", Slug: "en-2", ContentMarkdown: "Body 2", Status: article.StatusPublished, Lang: "en"})
	id3 := seedArticle(t, env.db, article.Article{Title: "English Post 3", Slug: "en-3", ContentMarkdown: "Body 3", Status: article.StatusPublished, Lang: "en"})
	now := time.Now().UTC().Truncate(time.Second)
	for i, id := range []string{id1, id2, id3} {
		seedProposalRow(t, env.db, mcp.Proposal{ID: "enprop" + string(rune('1'+i)), ArticleID: id, ProposedBy: studentA.ID, CreatedAt: now,
			Changes: mcp.ProposalChanges{Title: newTitle("Updated")}})
	}

	list := ed.get("/admin/articles?proposals=1&status=published")
	expectStatus(t, list, http.StatusOK)
	expectContains(t, list.Body,
		"Discard selected proposals",
		"Review first proposal diff",
		"{n} selected",
		"Select all proposals you can discard",
	)
	expectNoJapanese(t, "english proposal list", stripKnownNonEN(list.Body))

	// Empty selection in English returns 422 with English error notice.
	emptyRes := ed.postForm("/admin/proposals/discard-bulk", url.Values{"return_status": {"published"}})
	expectStatus(t, emptyRes, http.StatusUnprocessableEntity)
	expectContains(t, emptyRes.Body, "Select at least one change proposal to discard.", `id="proposal-bulk-error"`)
	expectNoJapanese(t, "english empty bulk discard", stripKnownNonEN(emptyRes.Body))

	// Bulk discard 2 in English.
	loc2 := expectRedirect(t, ed.postForm("/admin/proposals/discard-bulk", url.Values{
		"article_ids":   {id1, id2},
		"return_status": {"published"},
	}), "/admin/articles?proposals=1&status=published&flash=proposals_discarded_bulk&discarded=2")
	body2 := ed.get(loc2).Body
	expectContains(t, body2, "Discarded 2 change proposals (articles were not changed).")
	expectNoJapanese(t, "english 2 discarded", stripKnownNonEN(body2))

	// Bulk discard 1 in English.
	loc1 := expectRedirect(t, ed.postForm("/admin/proposals/discard-bulk", url.Values{
		"article_ids":   {id3},
		"return_status": {"published"},
	}), "/admin/articles?proposals=1&status=published&flash=proposals_discarded_bulk&discarded=1")
	body1 := ed.get(loc1).Body
	expectContains(t, body1, "Discarded 1 change proposal (the article was not changed).")
	expectNoJapanese(t, "english 1 discarded", stripKnownNonEN(body1))
}

func TestProposalBulkDiscardValidationAndSafety(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)

	var logBuf bytes.Buffer
	env.server.echo.Logger.SetOutput(&logBuf)

	id1 := seedArticle(t, env.db, article.Article{Title: "検証記事1", Slug: "val-1", ContentMarkdown: "本文1", Status: article.StatusDraft, AuthorID: chief.ID})
	id2 := seedArticle(t, env.db, article.Article{Title: "検証記事2", Slug: "val-2", ContentMarkdown: "本文2", Status: article.StatusDraft, AuthorID: chief.ID})
	now := time.Now().UTC().Truncate(time.Second)
	seedProposalRow(t, env.db, mcp.Proposal{ID: "vp1", ArticleID: id1, ProposedBy: chief.ID, CreatedAt: now,
		Changes: mcp.ProposalChanges{ContentMarkdown: newTitle("SECRET_PROPOSAL_BODY_DO_NOT_LOG")}})
	seedProposalRow(t, env.db, mcp.Proposal{ID: "vp2", ArticleID: id2, ProposedBy: chief.ID, CreatedAt: now,
		Changes: mcp.ProposalChanges{Title: newTitle("案2")}})

	// Missing CSRF token is rejected with 403.
	expectStatus(t, ed.postRaw("/admin/proposals/discard-bulk", url.Values{"article_ids": {id1}}), http.StatusForbidden)
	if loadProposal(t, env.db, id1) == nil {
		t.Fatal("proposal discarded without CSRF token")
	}

	// Empty selection is rejected with 422.
	emptyRes := ed.postForm("/admin/proposals/discard-bulk", url.Values{"return_status": {"draft"}})
	expectStatus(t, emptyRes, http.StatusUnprocessableEntity)
	expectContains(t, emptyRes.Body, `id="proposal-bulk-error"`, "破棄する変更案を1件以上選択してください。")
	if loadProposal(t, env.db, id1) == nil || loadProposal(t, env.db, id2) == nil {
		t.Fatal("proposals modified on empty selection")
	}

	// Stale proposal_id returns 409 Conflict and leaves all selected proposals intact.
	expectStatus(t, ed.postForm("/admin/proposals/discard-bulk", url.Values{
		"article_ids":        {id1, id2},
		"proposal_id_" + id1: {"stale-id"},
		"proposal_id_" + id2: {"vp2"},
	}), http.StatusConflict)
	if loadProposal(t, env.db, id1) == nil || loadProposal(t, env.db, id2) == nil {
		t.Fatal("proposals discarded despite stale proposal_id")
	}

	// If one article is locked by another user, returns 409 Conflict, discards none, and releases locks.
	locker := lock.NewLocker(env.db, time.Minute)
	if _, err := locker.Acquire(context.Background(), id2, studentA.ID); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, ed.postForm("/admin/proposals/discard-bulk", url.Values{
		"article_ids":        {id1, id2},
		"proposal_id_" + id1: {"vp1"},
		"proposal_id_" + id2: {"vp2"},
	}), http.StatusConflict)
	if loadProposal(t, env.db, id1) == nil || loadProposal(t, env.db, id2) == nil {
		t.Fatal("partial discard happened when one article was locked")
	}
	if info, err := locker.Check(context.Background(), id1, studentA.ID); err != nil || info.IsLocked {
		t.Fatalf("lock on id1 was not released after failed bulk discard: %+v, err=%v", info, err)
	}
	_ = locker.Release(context.Background(), id2, studentA.ID)

	// Successful bulk discard leaves no dangling locks and writes audit log without proposal content.
	res := ed.postForm("/admin/proposals/discard-bulk", url.Values{
		"article_ids":        {id1, id2},
		"proposal_id_" + id1: {"vp1"},
		"proposal_id_" + id2: {"vp2"},
		"return_status":      {"draft"},
	})
	expectRedirect(t, res, "/admin/articles?proposals=1&status=draft&flash=proposals_discarded_bulk&discarded=2")

	for _, id := range []string{id1, id2} {
		if loadProposal(t, env.db, id) != nil {
			t.Fatalf("proposal on %s still exists", id)
		}
		if info, err := locker.Check(context.Background(), id, studentA.ID); err != nil || info.IsLocked {
			t.Fatalf("lock on %s left held after bulk discard: %+v, err=%v", id, info, err)
		}
	}

	logged := logBuf.String()
	for _, want := range []string{"bulk discarded 2 proposal(s)", chief.ID, chief.Username, id1 + ":vp1", id2 + ":vp2"} {
		if !strings.Contains(logged, want) {
			t.Errorf("audit log missing %q:\n%s", want, logged)
		}
	}
	if strings.Contains(logged, "SECRET_PROPOSAL_BODY_DO_NOT_LOG") {
		t.Errorf("audit log leaked proposal content:\n%s", logged)
	}
}

func TestProposalBulkDiscardPermissions(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	ownDraft := seedArticle(t, env.db, article.Article{Title: "山田の下書き", Slug: "yamada-draft", ContentMarkdown: "本文", Status: article.StatusDraft, AuthorID: studentA.ID})
	ownPropOnPub := seedArticle(t, env.db, article.Article{Title: "公開中の記事A", Slug: "pub-a", ContentMarkdown: "本文", Status: article.StatusPublished, AuthorID: chief.ID})
	otherDraft := seedArticle(t, env.db, article.Article{Title: "鈴木の下書き", Slug: "suzuki-draft", ContentMarkdown: "本文", Status: article.StatusDraft, AuthorID: studentB.ID})
	otherPub := seedArticle(t, env.db, article.Article{Title: "公開中の記事B", Slug: "pub-b", ContentMarkdown: "本文", Status: article.StatusPublished, AuthorID: studentB.ID})

	now := time.Now().UTC().Truncate(time.Second)
	seedProposalRow(t, env.db, mcp.Proposal{ID: "pa1", ArticleID: ownDraft, ProposedBy: studentA.ID, CreatedAt: now, Changes: mcp.ProposalChanges{Title: newTitle("T1")}})
	seedProposalRow(t, env.db, mcp.Proposal{ID: "pa2", ArticleID: ownPropOnPub, ProposedBy: studentA.ID, CreatedAt: now, Changes: mcp.ProposalChanges{Title: newTitle("T2")}})
	seedProposalRow(t, env.db, mcp.Proposal{ID: "pb1", ArticleID: otherDraft, ProposedBy: studentB.ID, CreatedAt: now, Changes: mcp.ProposalChanges{Title: newTitle("T3")}})
	seedProposalRow(t, env.db, mcp.Proposal{ID: "pb2", ArticleID: otherPub, ProposedBy: studentB.ID, CreatedAt: now, Changes: mcp.ProposalChanges{Title: newTitle("T4")}})

	// Unauthenticated user cannot post to bulk discard, and RoleReader is denied by mcp.CanDiscardProposal.
	anon := env.newClient()
	expectStatus(t, anon.postRaw("/admin/proposals/discard-bulk", url.Values{"article_ids": {ownPropOnPub}}), http.StatusForbidden)
	if loadProposal(t, env.db, ownPropOnPub) == nil {
		t.Fatal("unauthenticated client discarded proposal")
	}
	if mcp.CanDiscardProposal(&auth.User{ID: "r1", Role: auth.RoleReader}, &article.Article{AuthorID: "r1", Status: article.StatusDraft}, &mcp.Proposal{ID: "p", ProposedBy: "r1"}) {
		t.Fatal("reader should not be allowed to discard proposals")
	}

	// Writer (studentA): checkboxes only for own proposals/drafts, not other writers'.
	writer := env.loggedIn(studentA)
	draftList := writer.get("/admin/articles?proposals=1&status=draft").Body
	expectContains(t, rowHTML(t, draftList, ownDraft), `name="article_ids" value="`+ownDraft+`"`)
	expectNotContains(t, rowHTML(t, draftList, otherDraft), `name="article_ids"`)

	pubList := writer.get("/admin/articles?proposals=1&status=published").Body
	expectContains(t, rowHTML(t, pubList, ownPropOnPub), `name="article_ids" value="`+ownPropOnPub+`"`)
	expectNotContains(t, rowHTML(t, pubList, otherPub), `name="article_ids"`)

	// Mixed selection (own + other's) is rejected atomically with 403 and discards neither.
	expectStatus(t, writer.postForm("/admin/proposals/discard-bulk", url.Values{
		"article_ids": {ownDraft, otherDraft},
	}), http.StatusForbidden)
	if loadProposal(t, env.db, ownDraft) == nil || loadProposal(t, env.db, otherDraft) == nil {
		t.Fatal("mixed-permission bulk discard deleted a proposal")
	}

	// Other's proposal on published article is rejected with 403.
	expectStatus(t, writer.postForm("/admin/proposals/discard-bulk", url.Values{
		"article_ids": {otherPub},
	}), http.StatusForbidden)
	if loadProposal(t, env.db, otherPub) == nil {
		t.Fatal("writer discarded another user's proposal on a published article")
	}

	// Writer can bulk discard their own proposals.
	expectRedirect(t, writer.postForm("/admin/proposals/discard-bulk", url.Values{
		"article_ids": {ownDraft, ownPropOnPub},
	}), "/admin/articles?proposals=1&flash=proposals_discarded_bulk&discarded=2")
	if loadProposal(t, env.db, ownDraft) != nil || loadProposal(t, env.db, ownPropOnPub) != nil {
		t.Fatal("writer could not bulk discard own proposals")
	}

	// Editor+ can bulk discard all remaining proposals across authors and statuses.
	ed := env.loggedIn(chief)
	expectRedirect(t, ed.postForm("/admin/proposals/discard-bulk", url.Values{
		"article_ids": {otherDraft, otherPub},
	}), "/admin/articles?proposals=1&flash=proposals_discarded_bulk&discarded=2")
	if loadProposal(t, env.db, otherDraft) != nil || loadProposal(t, env.db, otherPub) != nil {
		t.Fatal("editor could not bulk discard remaining proposals")
	}
}
