package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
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
	return extractHTMLTagAttr(t, form, `name="base_version"`, "value")
}

// 校閲待ちの記事の保存が競合（409）して出し直した画面は、表示中の本文が保存されていない入力で、承認・差し戻しの対象（保存済みの
// 最新版）と違う。承認・差し戻しのボタンと入力欄は無効で、フォームをそのまま送っても版が空のため 409 になり、見ていない最新版を
// 承認・差し戻ししない。最新版を開き直せば承認できる。
func TestArticleReviewConflictBlocksDecisionsUntilReload(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	id := seedArticle(t, env.db, article.Article{Title: "校閲待ち", ContentMarkdown: "第1稿", Status: article.StatusReview})
	path := "/admin/articles/" + id
	page := ed.get(path + "/edit")
	expectStatus(t, page, http.StatusOK)
	form := articleFormFor("校閲待ち", "review", "save")
	form.Set("base_version", formBaseVersion(t, page.Body, "article-form"))
	form.Set("content_markdown", "別のタブで保存した第2稿")
	expectRedirect(t, ed.postForm(path, form), path+"/edit")
	before := env.mustGetArticle(id)

	form.Set("content_markdown", "第1稿からの未保存の編集")
	conflict := ed.postForm(path, form)
	expectStatus(t, conflict, http.StatusConflict)
	expectContains(t, conflict.Body, form.Get("content_markdown"), `id="review-conflict-reload"`)
	for _, button := range []string{"approve-button", "reject-button"} {
		if !disabledAttr.MatchString(tagWithID(t, conflict.Body, button)) {
			t.Errorf("%s is enabled on the conflict page", button)
		}
	}
	// 競合画面のフォームをそのまま送った場合も、未確認の第2稿への承認・差し戻しを拒む。
	expectStatus(t, ed.postForm(path+"/approve-publish", url.Values{
		"base_version": {formBaseVersion(t, conflict.Body, "approve-form")},
	}), http.StatusConflict)
	expectStatus(t, ed.postForm(path+"/reject-review", url.Values{
		"base_version": {formBaseVersion(t, conflict.Body, "reject-form")}, "reason": {"要修正"},
	}), http.StatusConflict)
	if got := env.mustGetArticle(id); got.Status != article.StatusReview || got.Version != before.Version || got.ContentMarkdown != before.ContentMarkdown {
		t.Fatalf("review changed after conflict: status %s, version %d, content %q", got.Status, got.Version, got.ContentMarkdown)
	}
	latest := ed.get(extractHTMLTagAttr(t, conflict.Body, `id="review-conflict-reload"`, "href"))
	expectStatus(t, latest, http.StatusOK)
	expectContains(t, latest.Body, before.ContentMarkdown)
	expectRedirect(t, ed.postForm(path+"/approve-publish", url.Values{
		"base_version": {formBaseVersion(t, latest.Body, "approve-form")},
	}), path+"/edit")
}

// 公開中の記事を開いた、公開の権限の無い執筆者の画面は閲覧専用で、開いても・ハートビートを送っても編集ロックを獲得しない（403）。
// 編集画面を開いた後に記事が公開されたときも、次のハートビートでロックを延長せずに手放す。どちらでも編集者は保存できる。
func TestWriterPublishedArticleHeartbeatLeavesEditorFreeToSave(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := env.loggedIn(studentA)
	ed := env.loggedIn(chief)
	id := seedArticle(t, env.db, article.Article{Title: "公開記事", ContentMarkdown: "公開本文",
		AuthorID: studentA.ID, Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	path := "/admin/articles/" + id
	page := writer.get(path + "/edit")
	expectStatus(t, page, http.StatusOK)
	expectContains(t, tagWithID(t, page.Body, "article-form"), `data-read-only="true"`)
	if a := env.mustGetArticle(id); a.LockedBy != nil {
		t.Fatal("opening a read-only page acquired an edit lock")
	}
	expectStatus(t, writer.postAPI(path+"/lock", "", nil), http.StatusForbidden)
	if a := env.mustGetArticle(id); a.LockedBy != nil {
		t.Fatal("the read-only heartbeat acquired an edit lock")
	}

	// 編集者が編集を始めた後の、執筆者のハートビートも編集者のロックを変えない。
	page = ed.get(path + "/edit")
	expectStatus(t, page, http.StatusOK)
	expectStatus(t, writer.postAPI(path+"/lock", "", nil), http.StatusForbidden)
	form := articleFormFor("公開記事", "published", "save")
	form.Set("base_version", formBaseVersion(t, page.Body, "article-form"))
	expectRedirect(t, ed.postForm(path, form), path+"/edit")
	if a := env.mustGetArticle(id); a.LockedBy == nil || *a.LockedBy != chief.ID || a.ContentMarkdown != form.Get("content_markdown") || a.Status != article.StatusPublished {
		t.Fatalf("editor save: owner %v, content %q, status %s", a.LockedBy, a.ContentMarkdown, a.Status)
	}

	// 執筆者が自分の下書きを編集中に、記事が公開された（PC からの取り込みなど）。次のハートビートは 403 で、ロックを手放す。
	draft := seedArticle(t, env.db, article.Article{Title: "書きかけ", ContentMarkdown: "下書き本文",
		AuthorID: studentA.ID, Status: article.StatusDraft})
	draftPath := "/admin/articles/" + draft
	expectStatus(t, writer.get(draftPath+"/edit"), http.StatusOK)
	expectStatus(t, writer.postAPI(draftPath+"/lock", "", nil), http.StatusOK)
	if a := env.mustGetArticle(draft); a.LockedBy == nil || *a.LockedBy != studentA.ID {
		t.Fatalf("writer's own draft: locked_by = %v, want %s", a.LockedBy, studentA.ID)
	}
	if _, err := env.db.Exec(`UPDATE articles SET status = ?, published_at = ? WHERE id = ?`,
		article.StatusPublished, time.Now().UTC().Add(-time.Minute), draft); err != nil {
		t.Fatal(err)
	}
	res := writer.postAPI(draftPath+"/lock", "", nil)
	expectStatus(t, res, http.StatusForbidden)
	expectContains(t, res.Body, "公開中・予約中の記事を変更できるのは編集者・管理者だけです")
	if a := env.mustGetArticle(draft); a.LockedBy != nil {
		t.Fatalf("heartbeat after publication kept the writer's lock: locked_by = %v", a.LockedBy)
	}
	page = ed.get(draftPath + "/edit")
	expectStatus(t, page, http.StatusOK)
	expectContains(t, tagWithID(t, page.Body, "article-form"), `data-read-only="false"`)
	form = articleFormFor("書きかけ", "was-draft", "save")
	form.Set("base_version", formBaseVersion(t, page.Body, "article-form"))
	expectRedirect(t, ed.postForm(draftPath, form), draftPath+"/edit")
	if a := env.mustGetArticle(draft); a.ContentMarkdown != form.Get("content_markdown") || a.LockedBy == nil || *a.LockedBy != chief.ID {
		t.Fatalf("editor save after publication: content %q, locked_by %v", a.ContentMarkdown, a.LockedBy)
	}
}

// 編集画面の 403 のハートビートは、ハートビートを止めて閲覧専用にする（サーバーはロックを手放している）。
func TestEditorHeartbeatForbiddenTurnsReadOnly(t *testing.T) {
	t.Parallel()
	js := readEditorJS(t)
	beat := jsBetween(t, js, "function heartbeat() {", "var heartbeatTimer")
	forbidden := jsBetween(t, beat, "if (res.status === 403) {", "if (res.status === 401)")
	for _, want := range []string{"clearInterval(heartbeatTimer);", "setReadOnly(data.message"} {
		if !strings.Contains(forbidden, want) {
			t.Errorf("403 heartbeat handling should contain %q:\n%s", want, forbidden)
		}
	}
}

// 送信前の自動保存（editor.js の quietSave）が保存の競合（409）を受けたときは、応答の版を写さず、書きかけ下書きを消さず、
// 続けて公開・提出しない。409 の画面は送った入力を保存済みの最新版の版（base_version）で出し直したもので、写すと次の保存が
// 見ていない最新版を上書きしてしまう。通知の文はサーバーの data-flash から読む。
func TestQuietSaveConflictKeepsBaseVersionAndDraft(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	id := ed.createArticle("裏保存", "第1稿")
	path := "/admin/articles/" + id
	page := ed.get(path + "/edit")
	expectStatus(t, page, http.StatusOK)
	form := articleFormFor("裏保存", "quiet-save", "save")
	form.Set("base_version", formBaseVersion(t, page.Body, "article-form"))
	form.Set("content_markdown", "別の端末で保存した第2稿")
	expectRedirect(t, ed.postForm(path, form), path+"/edit")
	latest := env.mustGetArticle(id)

	// 開いたままの画面の裏保存（古い版）は 409 で、応答は最新版の版と競合の文を持つ。
	form.Set("content_markdown", "第1稿からの未保存の編集")
	res := ed.postForm(path, form)
	expectStatus(t, res, http.StatusConflict)
	if got, want := extractHTMLTagAttr(t, res.Body, `data-flash="`, "data-flash"), i18n.Translate("ja", changedKey); got != want {
		t.Errorf("conflict data-flash = %q, want %q", got, want)
	}
	if got := formBaseVersion(t, res.Body, "article-form"); got != strconv.FormatInt(latest.Version, 10) {
		t.Fatalf("conflict page base_version = %s, want the latest version %d", got, latest.Version)
	}
	if got := env.mustGetArticle(id); got.ContentMarkdown != latest.ContentMarkdown || got.Version != latest.Version {
		t.Fatalf("refused quiet save changed the article: %q version %d", got.ContentMarkdown, got.Version)
	}

	js := readEditorJS(t)
	quiet := jsBetween(t, js, "function quietSave(", "window.sorusEnsureSaved")
	refused := jsBetween(t, quiet, "if (!r.ok) {", "}")
	if !strings.Contains(refused, "quietSaveError(r.html)") || !strings.HasSuffix(strings.TrimSpace(refused), "return false;") {
		t.Errorf("quietSave should show the server message and return false on !r.ok:\n%s", refused)
	}
	for _, write := range []string{"applyQuietSave(", "clearBrowserDraft()", "savedState ="} {
		if i := strings.Index(quiet, write); i < 0 || i < strings.Index(quiet, "if (!r.ok) {") {
			t.Errorf("quietSave must check r.ok before %q", write)
		}
	}
	if !strings.Contains(js, "querySelector('[data-flash]')") {
		t.Error("quietSaveError should read the server's data-flash message")
	}
	// 「公開する」の前の自動保存は、保存できなかったら送らない。
	publish := jsBetween(t, js, "quietSave().then(function (saved) {", "requestSubmit")
	if !strings.HasPrefix(strings.TrimSpace(publish), "if (!saved) return;") {
		t.Errorf("publish after quietSave should stop when it fails:\n%s", publish)
	}
}

// 削除は、読んでからゴミ箱へ移すまでの間に編集ロックを失った（強制解除されてほかの人が獲得した）ら、ゴミ箱へ移すのと同じ
// トランザクションで気づいて 409 にし、記事・版・ほかの人のロックを変えない。版・状態が変わっていたときも何も変えない。
func TestArticleDeleteRechecksLockAndVersionInTransaction(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	id := seedArticle(t, env.db, article.Article{Title: "消す記事", ContentMarkdown: "残す本文", AuthorID: studentA.ID, Status: article.StatusDraft})
	before := env.mustGetArticle(id)

	// 削除の要求がロックを獲得した直後に、管理者が強制解除して編集を始めた。
	if _, err := env.db.Exec(`CREATE TRIGGER steal_lock_after_acquire AFTER UPDATE OF locked_at ON articles
		WHEN NEW.locked_by = '` + chief.ID + `'
		BEGIN UPDATE articles SET locked_by = '` + admin.ID + `' WHERE id = NEW.id; END`); err != nil {
		t.Fatal(err)
	}
	res := ed.postForm("/admin/articles/"+id+"/delete", nil)
	expectStatus(t, res, http.StatusConflict)
	expectContains(t, res.Body, "編集ロックが失効または解除されたため削除できませんでした")
	got := env.mustGetArticle(id)
	if got.Status != before.Status || got.Version != before.Version || got.ContentMarkdown != before.ContentMarkdown {
		t.Fatalf("delete after losing the lock changed the article: status %s version %d content %q", got.Status, got.Version, got.ContentMarkdown)
	}
	if got.LockedBy == nil || *got.LockedBy != admin.ID {
		t.Fatalf("delete released the new holder's lock: locked_by = %v", got.LockedBy)
	}
	if _, err := env.db.Exec(`DROP TRIGGER steal_lock_after_acquire`); err != nil {
		t.Fatal(err)
	}

	// 読んだ後に版・状態が変わっていれば、ガードを呼ぶ前に article.ErrChanged で断る。
	s := env.server
	if err := s.locker.ForceUnlock(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	read := env.mustGetArticle(id)
	guarded := false
	guard := func(context.Context, *sqlx.Conn, time.Time) error { guarded = true; return nil }
	for name, stale := range map[string]func(a *article.Article){
		"version": func(a *article.Article) { a.Version-- },
		"status":  func(a *article.Article) { a.Status = article.StatusReview },
	} {
		r := *read
		stale(&r)
		if err := s.softDeleteIfUnchanged(t.Context(), &r, guard); !errors.Is(err, article.ErrChanged) {
			t.Fatalf("%s changed: err = %v, want article.ErrChanged", name, err)
		}
	}
	if guarded {
		t.Error("guard ran for a stale read")
	}
	if got := env.mustGetArticle(id); got.Status != read.Status || got.Version != read.Version {
		t.Fatalf("stale delete changed the article: status %s version %d", got.Status, got.Version)
	}

	// 変わっていなければゴミ箱へ移る。
	expectRedirect(t, ed.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles")
	if got := env.mustGetArticle(id); got.Status != article.StatusDeleted || got.Version != read.Version+1 {
		t.Fatalf("delete = status %s version %d, want deleted version %d", got.Status, got.Version, read.Version+1)
	}
}

// readEditorJS は static/js/editor.js を読む。
func readEditorJS(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "static", "js", "editor.js"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// jsBetween は src の start の後から、次の end の前までを返す（どちらも無ければテストを止める）。
func jsBetween(t *testing.T, src, start, end string) string {
	t.Helper()
	_, after, ok := strings.Cut(src, start)
	if !ok {
		t.Fatalf("%q not found", start)
	}
	body, _, ok := strings.Cut(after, end)
	if !ok {
		t.Fatalf("%q not found after %q", end, start)
	}
	return body
}

// 管理画面の保存と校閲申請は base_version を必須にする。送らない（空の）・古い版の要求は 409 で、記事を変えない。
func TestArticleSaveRequiresBaseVersion(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	expectContains(t, res.Body, checkedOutErrorMessage("佐藤", "承認").text("ja"))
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
	t.Parallel()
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
