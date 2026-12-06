package server

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/lock"
)

// formBaseVersion は編集画面 body のフォーム id（approve-form など）が送る base_version を返す。
func formBaseVersion(t *testing.T, body, id string) string {
	t.Helper()
	_, after, ok := strings.Cut(body, `id="`+id+`"`)
	if !ok {
		t.Fatalf("form %q is missing", id)
	}
	form, _, _ := strings.Cut(after, "</form>")
	m := regexp.MustCompile(`name="base_version" value="(\d+)"`).FindStringSubmatch(form)
	if m == nil {
		t.Fatalf("form %q does not send base_version", id)
	}
	return m[1]
}

// 管理画面の保存と校閲申請は base_version を必須にする。送らない（空の）・古い版の要求は 409 で、記事を変えない。
func TestArticleSaveRequiresBaseVersion(t *testing.T) {
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	id := ed.createArticle("版の確認", "最初の本文")
	before := env.mustGetArticle(id)

	form := url.Values{"title": {"版の確認"}, "category_id": {"1"}, "content_markdown": {"版を送らない保存"}, "action": {"draft"}}
	for name, v := range map[string]string{"missing": "", "stale": strconv.FormatInt(before.Version-1, 10), "future": strconv.FormatInt(before.Version+1, 10), "garbage": "abc"} {
		f := cloneValues(form)
		f.Set("base_version", v)
		res := ed.postForm("/admin/articles/"+id, f)
		expectStatus(t, res, http.StatusConflict)
		expectContains(t, res.Body, "他の端末またはユーザーによって記事が更新されています")
		if got := env.mustGetArticle(id); got.ContentMarkdown != "最初の本文" || got.Version != before.Version {
			t.Fatalf("%s base_version: article changed to %q (version %d)", name, got.ContentMarkdown, got.Version)
		}
	}

	// 編集画面が送る版なら保存でき、版が1つ進む。
	page := ed.get("/admin/articles/" + id + "/edit")
	form.Set("base_version", formBaseVersion(t, page.Body, "article-form"))
	form.Set("content_markdown", "編集画面の版で保存")
	expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit")
	if got := env.mustGetArticle(id); got.ContentMarkdown != "編集画面の版で保存" || got.Version != before.Version+1 {
		t.Fatalf("save with the edit page version = %q (version %d), want version %d", got.ContentMarkdown, got.Version, before.Version+1)
	}

	// 校閲申請も版を送らなければ 409 で、下書きのまま。
	writer := env.loggedIn(studentA)
	draft := writer.createArticle("申請する記事", "本文")
	expectStatus(t, writer.postForm("/admin/articles/"+draft+"/submit-review", url.Values{"base_version": {""}}), http.StatusConflict)
	expectStatus(t, writer.postWorkflowAPI(draft, "submit-review", url.Values{"base_version": {""}}), http.StatusConflict)
	if got := env.mustGetArticle(draft); got.Status != article.StatusDraft {
		t.Fatalf("submit-review without base_version: status = %q, want draft", got.Status)
	}
}

// writeGuard は記事を書き込むトランザクションの中で、編集ロックとチェックアウトを確かめ直す。読んだ後にロックを失った・
// ほかの PC が編集中にしたときは、古い読み取りのまま書き込まない。引き継げる人の force なら印を外して書き込む。
func TestArticleWriteGuardRechecksLockAndCheckoutInTransaction(t *testing.T) {
	env := newTestEnv(t)
	s := env.server
	ctx := t.Context()
	id := seedArticle(t, env.db, article.Article{Title: "書き込みの確認", ContentMarkdown: "保存済みの本文",
		Status: article.StatusDraft, AuthorID: studentA.ID})
	if _, err := s.locker.Acquire(ctx, id, chief.ID); err != nil {
		t.Fatal(err)
	}
	read := env.mustGetArticle(id)

	// 読んだ後に強制解除され、ほかの人がロックを獲得した。
	if err := s.locker.ForceUnlock(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.locker.Acquire(ctx, id, studentA.ID); err != nil {
		t.Fatal(err)
	}
	next := *read
	next.ContentMarkdown = "失ったロックでの保存"
	if err := s.articles.SaveIfUnchanged(&next, read, s.writeGuard(id, chief.ID, false, nil, nil)); !errors.Is(err, lock.ErrNotLockHolder) {
		t.Fatalf("save after losing the lock: err = %v, want lock.ErrNotLockHolder", err)
	}
	got := env.mustGetArticle(id)
	if got.ContentMarkdown != "保存済みの本文" || got.Version != read.Version || got.LockedBy == nil || *got.LockedBy != studentA.ID {
		t.Fatalf("article after the refused save = %q version %d locked_by %v, want unchanged and locked by the writer", got.ContentMarkdown, got.Version, got.LockedBy)
	}

	// ロックを取り戻した後、ほかの PC が編集中にした。force が無ければ断り、force なら印を外して保存する。
	if err := s.locker.ForceUnlock(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.locker.Acquire(ctx, id, chief.ID); err != nil {
		t.Fatal(err)
	}
	read = env.mustGetArticle(id)
	if err := s.articles.SetCheckout(ctx, id, "佐藤", "pc-sato", s.now().UTC()); err != nil {
		t.Fatal(err)
	}
	next = *read
	next.ContentMarkdown = "チェックアウト中の保存"
	var co *checkedOutError
	if err := s.articles.SaveIfUnchanged(&next, read, s.writeGuard(id, chief.ID, false, nil, nil)); !errors.As(err, &co) || co.by != "佐藤" {
		t.Fatalf("save while checked out: err = %v, want checkedOutError by 佐藤", err)
	}
	if got := env.mustGetArticle(id); got.ContentMarkdown != "保存済みの本文" || !got.IsCheckedOut(s.now()) {
		t.Fatalf("article after the refused checked-out save = %q checked out %v", got.ContentMarkdown, got.IsCheckedOut(s.now()))
	}
	cleared := false
	next = *read
	next.ContentMarkdown = "引き継いだ保存"
	if err := s.articles.SaveIfUnchanged(&next, read, s.writeGuard(id, chief.ID, true, &cleared, nil)); err != nil {
		t.Fatalf("save with force: %v", err)
	}
	if got := env.mustGetArticle(id); !cleared || got.ContentMarkdown != "引き継いだ保存" || got.CheckedOutBy != "" || got.Version != read.Version+1 {
		t.Fatalf("forced save = cleared %v content %q checked_out_by %q version %d", cleared, got.ContentMarkdown, got.CheckedOutBy, got.Version)
	}
	if got := env.mustGetArticle(id); got.LockedBy == nil || *got.LockedBy != chief.ID {
		t.Fatalf("forced save changed the lock: locked_by = %v, want %s", got.LockedBy, chief.ID)
	}
}

// 承認・差し戻しは編集画面で確かめた版（base_version）だけに行い、ほかの PC が編集中なら断り（編集者の force で引き継ぐ）、
// 書き込むたびに版を1つ進める。
func TestWorkflowReviewDecisionChecksVersionAndCheckout(t *testing.T) {
	env := newTestEnv(t)
	ctx := t.Context()
	writer := env.loggedIn(studentA)
	ed := env.loggedIn(chief)
	submit := func(title string) string {
		t.Helper()
		id := writer.createArticle(title, title+"の本文")
		expectRedirect(t, writer.postForm("/admin/articles/"+id+"/submit-review", nil), "/admin/articles?status=review")
		return id
	}

	// 承認: 画面のフォームは版を送る。送らない・古い版は 409 で校閲待ちのまま。
	id := submit("承認する記事")
	page := ed.get("/admin/articles/" + id + "/edit")
	approveVersion := formBaseVersion(t, page.Body, "approve-form")
	if rejectVersion := formBaseVersion(t, page.Body, "reject-form"); rejectVersion != approveVersion {
		t.Fatalf("reject-form base_version = %s, approve-form = %s", rejectVersion, approveVersion)
	}
	review := env.mustGetArticle(id)
	if approveVersion != strconv.FormatInt(review.Version, 10) {
		t.Fatalf("approve-form base_version = %s, want %d", approveVersion, review.Version)
	}
	for _, v := range []string{"", strconv.FormatInt(review.Version-1, 10)} {
		expectStatus(t, ed.postForm("/admin/articles/"+id+"/approve-publish", url.Values{"base_version": {v}}), http.StatusConflict)
		expectStatus(t, ed.postForm("/admin/articles/"+id+"/reject-review", url.Values{"base_version": {v}, "reason": {"直してください"}}), http.StatusConflict)
	}
	if got := env.mustGetArticle(id); got.Status != article.StatusReview || got.Version != review.Version {
		t.Fatalf("after refused decisions: status %q version %d, want review version %d", got.Status, got.Version, review.Version)
	}

	// ほかの PC が編集中なら、承認も差し戻しも 409。
	if err := env.server.articles.SetCheckout(ctx, id, "佐藤", "pc-sato", env.server.now().UTC()); err != nil {
		t.Fatal(err)
	}
	res := ed.postForm("/admin/articles/"+id+"/approve-publish", url.Values{"base_version": {approveVersion}})
	expectStatus(t, res, http.StatusConflict)
	expectContains(t, res.Body, checkedOutErrorMessage("佐藤", "承認"))
	expectStatus(t, ed.postForm("/admin/articles/"+id+"/reject-review", url.Values{"base_version": {approveVersion}, "reason": {"直してください"}}), http.StatusConflict)
	if got := env.mustGetArticle(id); got.Status != article.StatusReview {
		t.Fatalf("decision while checked out changed status to %q", got.Status)
	}

	// 編集者の force=1 なら印を外して承認し、版が1つ進む。
	expectRedirect(t, ed.postForm("/admin/articles/"+id+"/approve-publish", url.Values{"base_version": {approveVersion}, "force": {"1"}}),
		"/admin/articles/"+id+"/edit?flash=")
	got := env.mustGetArticle(id)
	if got.Status != article.StatusPublished || got.PublishedAt == nil || got.CheckedOutBy != "" || got.Version != review.Version+1 {
		t.Fatalf("approved article = status %q published_at %v checked_out_by %q version %d, want published version %d",
			got.Status, got.PublishedAt, got.CheckedOutBy, got.Version, review.Version+1)
	}

	// 差し戻しも版を1つ進める（承認と同じく、送った版のまま）。
	rejected := submit("差し戻す記事")
	before := env.mustGetArticle(rejected)
	expectRedirect(t, ed.postForm("/admin/articles/"+rejected+"/reject-review", url.Values{
		"base_version": {strconv.FormatInt(before.Version, 10)}, "reason": {"出典を足してください"},
	}), "/admin/articles/"+rejected+"/edit?flash=rejected")
	if got := env.mustGetArticle(rejected); got.Status != article.StatusDraft || got.Version != before.Version+1 {
		t.Fatalf("rejected article = status %q version %d, want draft version %d", got.Status, got.Version, before.Version+1)
	}

	// 差し戻した後に（承認の画面を開いたままの）古い版で承認しても 409。
	expectStatus(t, ed.postForm("/admin/articles/"+rejected+"/approve-publish", url.Values{"base_version": {strconv.FormatInt(before.Version, 10)}}), http.StatusConflict)
}

// 公開サーバーへの提出で、公開の権限の無いライターが force=1 を送っても、ほかの人の編集中の印を引き継がない
// （管理画面の引き継ぎと同じ canTakeoverCheckout）。公開サーバーは編集中の印を理由に断り、記事は変わらない。
func TestCheckoutForceTakeoverNeedsPublishPermissionOnRemote(t *testing.T) {
	e := newPCUXEnv(t, "花子", auth.RoleWriter)
	w := e.local.loggedIn(studentA)
	id := w.createArticle("提出する記事", "最初の本文")
	expectStatus(t, w.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil), http.StatusOK)
	if rem := e.remote.getArticle(id); rem.ContentMarkdown != "最初の本文" {
		t.Fatalf("first submit = %q", rem.ContentMarkdown)
	}

	// 公開サーバーで、ほかの PC が編集中にした。
	if err := e.remote.server.articles.SetCheckout(t.Context(), id, "鈴木", "pc-suzuki", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	expectRedirect(t, w.postForm("/admin/articles/"+id, url.Values{
		"title": {"提出する記事"}, "category_id": {"1"}, "content_markdown": {"直した本文"}, "action": {"draft"},
	}), "/admin/articles/"+id+"/edit")
	expectStatus(t, w.postJSON("/admin/remote/articles/"+id+"/submit", url.Values{"force": {"1"}}, nil), http.StatusConflict)
	rem := e.remote.getArticle(id)
	if rem.ContentMarkdown != "最初の本文" || rem.CheckedOutBy != "鈴木" || rem.CheckedOutClient != "pc-suzuki" {
		t.Fatalf("writer force=1 took over the checkout: content %q checked_out %q/%q", rem.ContentMarkdown, rem.CheckedOutBy, rem.CheckedOutClient)
	}
}
