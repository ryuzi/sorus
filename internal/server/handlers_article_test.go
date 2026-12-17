package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"sorus/internal/ai"
	"sorus/internal/article"
	"sorus/internal/auth"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
)

type captureRenderer struct {
	inner echo.Renderer
	last  any
}

func TestArticleListCombinesOwnArticlesAndSeparatesSitePublications(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	proxy := newSyncProxy(t, e.remote)
	proxy.configureVia(e, "yamada", auth.RoleWriter)
	w := e.local.loggedIn(studentA)
	s := e.local.server
	local := w.createArticle("この PC の下書き", "手元の本文")
	me := remoteAuthor(t, e)
	remoteDraft := seedArticle(t, e.remote.db, article.Article{Title: "別の PC の下書き", Slug: "remote-draft", Status: article.StatusDraft, AuthorID: me})
	remoteReview := seedArticle(t, e.remote.db, article.Article{Title: "自分の校閲待ち", Slug: "remote-review", Status: article.StatusReview, AuthorID: me})
	myPublished := seedArticle(t, e.remote.db, article.Article{Title: "自分の公開記事", Slug: "my-public", Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: me})
	otherPublished := seedArticle(t, e.remote.db, article.Article{Title: "ほかの人の公開記事", Slug: "other-public", Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: studentB.ID})
	otherDraft := seedArticle(t, e.remote.db, article.Article{Title: "ほかの人の下書き", Slug: "other-draft", Status: article.StatusDraft, AuthorID: studentB.ID})
	if err := e.remote.server.articles.SetCheckout(t.Context(), remoteDraft, "山田", "another-pc", time.Now()); err != nil {
		t.Fatal(err)
	}
	res := w.get("/admin/articles")
	expectStatus(t, res, http.StatusOK)
	if got := proxy.count(SyncActionFetchPublished, ""); got != 1 {
		t.Fatalf("article list requested the published catalog %d times, want 1", got)
	}
	expectContains(t, res.Body, "自分の記事", "公開済みの全記事", "別PCで編集中", `data-article-id="`+local+`"`, `/admin/articles/`+remoteDraft+`/edit`, remoteReview, myPublished)
	expectNotContains(t, res.Body, otherDraft)
	a := e.local.mustGetArticle(otherPublished)
	var authorOnServer string
	if err := e.local.db.Get(&authorOnServer, `SELECT remote_author_id FROM articles WHERE id = ?`, otherPublished); err != nil {
		t.Fatal(err)
	}
	if a.AuthorID != studentA.ID || authorOnServer != studentB.ID {
		t.Fatalf("local mirror authors = %q (local), %q (remote)", a.AuthorID, authorOnServer)
	}
	res = w.get("/admin/articles?status=review")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `/admin/articles/`+remoteReview+`/edit`)
	if a, err := s.localArticle(remoteReview); err != nil || a != nil {
		t.Fatalf("listing imported a review: %v, %v", a, err)
	}
	res = w.get("/admin/articles?status=published")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, myPublished, "同期済み")
	expectNotContains(t, res.Body, otherPublished)
	res = w.get("/admin/articles?scope=published")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, myPublished, otherPublished, "ほかの人の公開記事")
	expectNotContains(t, res.Body, remoteDraft)
	w.get("/admin/set-lang?lang=en&return=/admin/articles")
	res = w.get("/admin/articles?scope=published")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, "My articles", "All published articles", "Synced")
	e.remote.srv.Close()
	res = w.get("/admin/articles?status=published")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, myPublished)
	expectNotContains(t, res.Body, otherPublished)
}

// 「公開済みの全記事」のタブは公開一覧だけで描けるため、自分の公開前の記事（fetch_pending。本文をまとめて返す）を読まない。
// 「自分の記事」のタブも、1回の表示で公開一覧と自分の記事をそれぞれ1回だけ読む。
func TestArticleListReadsEachRemoteListOnce(t *testing.T) {
	t.Parallel()
	for _, role := range []auth.Role{auth.RoleWriter, auth.RoleEditor} {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()
			e := newPCUXEnv(t, "member", role)
			proxy := newSyncProxy(t, e.remote)
			proxy.configureVia(e, "member", role)
			me := remoteAuthor(t, e)
			draft := seedArticle(t, e.remote.db, article.Article{Title: "別の PC の下書き", Slug: "remote-draft", Status: article.StatusDraft, AuthorID: me})
			live := seedArticle(t, e.remote.db, article.Article{Title: "ほかの人の公開記事", Slug: "other-public", Status: article.StatusPublished,
				PublishedAt: ago(time.Hour), AuthorID: studentB.ID})
			c := e.local.loggedIn(studentA)
			if role == auth.RoleEditor {
				c = e.local.loggedIn(chief)
			}
			for _, tc := range []struct {
				path    string
				pending int
				want    string
			}{{"/admin/articles", 1, draft}, {"/admin/articles?scope=published", 0, live}} {
				proxy.reset()
				res := c.get(tc.path)
				expectStatus(t, res, http.StatusOK)
				expectContains(t, res.Body, tc.want)
				if got := proxy.count(SyncActionFetchPending, ""); got != tc.pending {
					t.Errorf("%s requested fetch_pending %d times, want %d", tc.path, got, tc.pending)
				}
				if got := proxy.count(SyncActionFetchPublished, ""); got != 1 {
					t.Errorf("%s requested fetch_published %d times, want 1", tc.path, got)
				}
			}
		})
	}
}

// 公開サーバーへこの PC から公開した自分の記事は、公開サーバーでの執筆者（remote_author_id）をまだ記録していなくても、
// 公開サーバーに届かないときの「自分の記事」（すべて・公開中）と「公開済みの全記事」に出る。
func TestArticleListOfflineKeepsOwnPublishedWithoutRemoteAuthor(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	loc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("この PC から公開した記事", "pc-published", "publish")), "/admin/articles/")
	id := editPathPattern.FindStringSubmatch(loc)[1]
	if got := e.remote.getArticle(id); got.Status != article.StatusPublished {
		t.Fatalf("article on the server = %+v, want published", got)
	}
	var recorded struct {
		Author string     `db:"remote_author_id"`
		At     *time.Time `db:"remote_updated_at"`
	}
	if err := e.local.db.Get(&recorded, `SELECT remote_author_id, remote_updated_at FROM articles WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if recorded.Author != "" || recorded.At == nil {
		t.Fatalf("sync record after publishing = %+v, want a sent article without its server author", recorded)
	}
	e.remote.srv.Close()
	for _, path := range []string{"/admin/articles", "/admin/articles?status=published", "/admin/articles?scope=published"} {
		res := ed.get(path)
		expectStatus(t, res, http.StatusOK)
		expectContains(t, res.Body, `data-article-id="`+id+`"`)
	}
}

// 招待が編集者以上でも、この PC の書き手は、ほかの人の公開前の記事を編集画面・違いの画面の「サーバー版を取り込む」・
// 公開記事の受け取りのどれからも開けない（本文を見せず、この PC にも写さない）。この PC の編集者は今までどおり開ける。
func TestArticleEditLocalWriterWithEditorInviteCannotOpenOthersUnpublished(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	w := e.local.loggedIn(studentA)
	const secret = "ほかの人の公開前の本文"
	future := time.Now().Add(24 * time.Hour)
	draft := seedArticle(t, e.remote.db, article.Article{Title: "人の下書き", Slug: "others-draft", ContentMarkdown: secret,
		Status: article.StatusDraft, AuthorID: studentB.ID})
	scheduled := seedArticle(t, e.remote.db, article.Article{Title: "人の予約", Slug: "others-scheduled", ContentMarkdown: secret,
		Status: article.StatusPublished, PublishedAt: &future, AuthorID: studentB.ID})
	for _, id := range []string{draft, scheduled} {
		res := w.get("/admin/articles/" + id + "/edit")
		expectStatus(t, res, http.StatusNotFound)
		expectNotContains(t, res.Body, secret)
		for _, path := range []string{"/admin/remote/pending/" + id + "/pull-latest", "/admin/remote/published/" + id + "/import"} {
			res := w.postJSON(path, nil, nil)
			expectStatus(t, res, http.StatusForbidden)
			expectNotContains(t, res.Body, secret)
		}
		if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, id); n != 0 {
			t.Fatalf("local writer received the other writer's article %s", id)
		}
		if got := e.remote.getArticle(id); got.CheckedOutBy != "" {
			t.Fatalf("local writer checked out the other writer's article %s", id)
		}
	}
	res := e.local.loggedIn(chief).get("/admin/articles/" + draft + "/edit")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, secret)
}

func TestArticleEditReceivesLatestDraftAndProtectsConflicts(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	w := e.local.loggedIn(studentA)
	id := seedArticle(t, e.remote.db, article.Article{Title: "別の PC の原稿", Slug: "remote-open", ContentMarkdown: "書きかけの本文", Status: article.StatusDraft, AuthorID: remoteAuthor(t, e)})
	path := "/admin/articles/" + id + "/edit"
	res := w.get(path)
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `id="article-form"`, `data-read-only="false"`, "書きかけの本文")
	if got := e.remote.getArticle(id).CheckedOutClient; got != e.local.server.remoteClientID(t.Context()) {
		t.Fatalf("remote checkout belongs to %q", got)
	}
	bumpRemote(t, e, id, "最新の原稿", "サーバーで書き足した本文")
	res = w.get(path)
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, "サーバーで書き足した本文", `data-read-only="false"`)
	a := e.local.mustGetArticle(id)
	a.ContentMarkdown = "この PC で書き足した本文"
	if err := e.local.server.articles.Save(a); err != nil {
		t.Fatal(err)
	}
	bumpRemote(t, e, id, "新しい題名", "別PCで書き足した本文")
	res = w.get(path)
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `id="remote-open-conflict"`, `data-read-only="true"`, "この PC で書き足した本文", "別PCで書き足した本文")
	if got := e.local.mustGetArticle(id).ContentMarkdown; got != a.ContentMarkdown {
		t.Fatalf("conflicting local content was replaced: %q", got)
	}
}

func TestArticleSaveSyncsDraftAndRetriesAfterOfflineSave(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	w := e.local.loggedIn(studentA)
	s := e.local.server
	id := w.createArticle("同期テスト初稿", "初稿の本文")
	path := "/admin/articles/" + id
	seedArticle(t, e.remote.db, article.Article{Title: "同じスラッグ", Slug: "taken-on-server", Status: article.StatusDraft})
	dest := expectRedirect(t, w.postForm(path, articleFormFor("同期した下書き", "taken-on-server", "draft")), path+"/edit")
	remote, local := e.remote.getArticle(id), e.local.mustGetArticle(id)
	if local.Slug != remote.Slug || local.Slug == "taken-on-server" || remote.Title != "同期した下書き" {
		t.Fatalf("saved draft local %q, remote %q (%s)", local.Slug, remote.Slug, remote.Title)
	}
	res := w.get(dest)
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `value="`+remote.Slug+`"`, "同期済み")
	fail, _ := remoteArticleFailureProxy(t, e, SyncActionSaveDraft, http.StatusServiceUnavailable, "")
	fail.Store(true)
	dest = expectRedirect(t, w.postForm(path, articleFormFor("オフラインで保存", local.Slug, "draft")), path+"/edit")
	res = w.get(dest)
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `id="draft-sync-notice"`, "この PC に保存しました", "接続後に自動で同期")
	if got := e.local.mustGetArticle(id).Title; got != "オフラインで保存" {
		t.Fatalf("local title = %q", got)
	}
	if item := s.remoteDirtyArticles()[id]; item.Op != remoteArticleSaveDraft || !item.Retryable() {
		t.Fatalf("retry record = %+v", item)
	}
	fail.Store(false)
	res = w.get("/admin/articles")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, "同期済み")
	if got := e.remote.getArticle(id).Title; got != "オフラインで保存" {
		t.Fatalf("retried remote title = %q", got)
	}
}

func TestArticleSavePreservesContentWithoutRevision(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := env.loggedIn(studentA)
	a := &article.Article{AuthorID: studentA.ID, LastEditedBy: studentA.ID, CategoryID: 1, Title: "取り込んだ記事", ContentMarkdown: "取り込んだ本文", Status: article.StatusDraft}
	if err := env.server.articles.Save(a); err != nil {
		t.Fatal(err)
	}
	path := "/admin/articles/" + a.ID
	newForm := url.Values{"title": {"保存した記事"}, "category_id": {"1"}, "content_markdown": {"保存した本文"}, "action": {"draft"}}
	expectRedirect(t, writer.postForm(path, newForm), path+"/edit")
	old, err := env.server.revisions.GetRevision(context.Background(), a.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if old.Title != a.Title || old.ContentMarkdown != a.ContentMarkdown || old.Comment != "保存前の自動保存" {
		t.Errorf("first revision = %+v, want imported content and autosave comment", old)
	}
	if got := env.revisionComments(a.ID); len(got) != 2 || got[1] != "下書き保存" {
		t.Errorf("revision comments = %q, want autosave and draft save", got)
	}
}

func TestArticleSaveDoesNotDuplicateLatestRevision(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := env.loggedIn(studentA)
	id := writer.createArticle("版のある記事", "保存済みの本文")
	path := "/admin/articles/" + id
	form := url.Values{"title": {"版のある記事"}, "category_id": {"1"}, "content_markdown": {"保存済みの本文"}, "action": {"draft"}}
	expectRedirect(t, writer.postForm(path, form), path+"/edit")
	if got := env.revisionComments(id); len(got) != 1 || got[0] != "作成" {
		t.Errorf("revision comments = %q, want only the initial revision", got)
	}
}

func TestArticleSaveRecordsRevisionFrom(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	for _, tc := range []struct {
		action string
		want   string
	}{
		{"draft", "第3版をもとに保存"},
		{"publish", "第3版をもとに公開"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			id := ed.createArticle("版をもとにする記事 "+tc.action, "初稿")
			path := "/admin/articles/" + id
			expectRedirect(t, ed.postForm(path, url.Values{
				"title": {"版をもとにする記事 " + tc.action}, "category_id": {"1"}, "content_markdown": {"編集した本文"},
				"action": {tc.action}, "revision_from": {"3"},
			}), path+"/edit")
			if got := env.revisionComments(id); len(got) != 2 || got[1] != tc.want {
				t.Errorf("revision comments = %q, want %q as the second comment", got, tc.want)
			}
		})
	}
}

func (r *captureRenderer) Render(w io.Writer, name string, data any, c echo.Context) error {
	r.last = data
	return r.inner.Render(w, name, data, c)
}

// 記事公開時の自動反映（reflectAfterPublish）: 記事を今すぐ公開したときに、公開先へ自動で反映するか・利用者に何を知らせるか。

// reflectState は始めた反映の数と、自動の反映を始めるのを待っているか（タイマーがあるか）を返す。
func reflectState(s *Server) (reflects int, pending bool) {
	st := s.publishState()
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.reflects, st.timer != nil
}

// configureFolderReflect はフォルダの公開先を保存し、書き出し先のフォルダを返す。自動の反映は、待ち時間を過ぎたことに
// すると（waitReflectDone・fireReflectTimers）始まる。
func configureFolderReflect(t *testing.T, env *testEnv) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "site-export")
	saveFolderDestination(t, env.loggedIn(admin), out)
	return out
}

// articleFormFor は記事フォームの送信（スラッグを決めて、押したボタンを action にする）。
func articleFormFor(title, slug, action string) url.Values {
	return url.Values{"title": {title}, "slug": {slug}, "category_id": {"1"},
		"content_markdown": {title + "の本文"}, "action": {action}}
}

func TestArticleUpdateConflictDetection(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	loc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("競合検出", "conflict-detection", "draft")), "/admin/articles/")
	id := editPathPattern.FindStringSubmatch(loc)[1]
	a, err := env.server.articles.GetByID(id)
	if err != nil {
		t.Fatal(err)
	}

	stale := articleFormFor("古い内容", "conflict-detection", "draft")
	stale.Set("base_updated_at", strconv.FormatInt(a.UpdatedAt.Unix()-100, 10))
	res := ed.postForm("/admin/articles/"+id, stale)
	expectStatus(t, res, http.StatusConflict)
	expectContains(t, res.Body, "他の端末またはユーザーによって記事が更新されています")

	current := articleFormFor("最新の内容", "conflict-detection", "draft")
	current.Set("base_updated_at", strconv.FormatInt(a.UpdatedAt.Unix(), 10))
	res = ed.postForm("/admin/articles/"+id, current)
	expectStatus(t, res, http.StatusSeeOther)
}

// expectFlash は Location の ?flash= が want であることを確かめる。
func expectFlash(t *testing.T, loc, want string) {
	t.Helper()
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Query().Get("flash"); got != want {
		t.Fatalf("Location = %q, want flash=%s", loc, want)
	}
}

// expectNoReflect は待ち時間を過ぎても、反映を始めず・待ってもいないことを確かめる。
func expectNoReflect(t *testing.T, env *testEnv, step string) {
	t.Helper()
	expectReflectsAfterWait(t, env, step, 0)
}

// expectReflectsAfterWait は自動の反映の待ち時間を過ぎたことにしても（待っているタイマーを鳴らしても）、始めた反映が
// want 回のままで、待ってもいないことを確かめる。
func expectReflectsAfterWait(t *testing.T, env *testEnv, step string, want int) {
	t.Helper()
	fireReflectTimers(env.server)
	if reflects, pending := reflectState(env.server); reflects != want || pending {
		t.Fatalf("%s: reflects = %d (timer pending %v), want %d and no automatic reflect", step, reflects, pending, want)
	}
}

// 新規作成・編集画面が、端末内下書きの判定に必要な更新日時と復元 UI を含めて返す。
func TestArticleEditorIncludesOfflineDraftSupport(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)

	newPage := ed.get("/admin/articles/new")
	expectStatus(t, newPage, http.StatusOK)
	expectContains(t, newPage.Body, `data-updated-at="0"`, `id="offline-draft-banner"`, `/static/js/offline_draft.js`)

	loc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("下書き復元テスト", "offline-draft", "draft")), "/admin/articles/")
	id := editPathPattern.FindStringSubmatch(loc)[1]
	editPage := ed.get("/admin/articles/" + id + "/edit")
	expectStatus(t, editPage, http.StatusOK)
	expectContains(t, editPage.Body, `id="offline-draft-banner"`, `/static/js/offline_draft.js`)
	if !strings.Contains(editPage.Body, `data-updated-at="`) || strings.Contains(editPage.Body, `data-updated-at="0"`) {
		t.Errorf("saved article edit page should have a nonzero data-updated-at")
	}
}

// 未保存の下書きのバナーに「差分を確認」ボタンと差分の表示枠があり、差分の文言が表示言語の辞書から
// data-* 属性で渡される（offline_draft.js が textContent で組み立てる）。
func TestArticleEditorOfflineDraftDiffUI(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	loc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("差分表示テスト", "offline-draft-diff", "draft")), "/admin/articles/")
	id := editPathPattern.FindStringSubmatch(loc)[1]

	ja := ed.get("/admin/articles/" + id + "/edit")
	expectStatus(t, ja, http.StatusOK)
	expectContains(t, ja.Body,
		`id="offline-draft-diff-toggle"`, `aria-controls="offline-draft-diff"`, `aria-expanded="false"`,
		`id="offline-draft-diff" class="hidden`,
		`data-msg-view-diff="差分を確認"`, `data-msg-hide-diff="差分を閉じる"`,
		`data-msg-current="現在（サーバー）"`, `data-msg-local="このブラウザの保存していない入力"`,
		`data-msg-no-body-diff="本文に違いはありません。"`,
		`data-label-title="タイトル"`, `data-label-content-markdown="本文"`, `data-label-category-id="カテゴリ"`)
	// ギャラリーのタグ入力の例は、特定の業界・行事に寄らない汎用の言葉にする。
	expectContains(t, ja.Body, `placeholder="例: イベント"`)
	if strings.Contains(ja.Body, "例: 学園祭") {
		t.Error("gallery tag placeholder should use a generic example, not 学園祭")
	}

	expectStatus(t, ed.get("/admin/set-lang?lang=en&return=/admin"), http.StatusSeeOther)
	en := ed.get("/admin/articles/" + id + "/edit")
	expectStatus(t, en, http.StatusOK)
	expectContains(t, en.Body,
		`id="offline-draft-diff-toggle"`, `>View changes</button>`,
		`data-msg-view-diff="View changes"`, `data-msg-hide-diff="Hide changes"`,
		`data-msg-current="Current (server)"`, `data-msg-local="Unsaved input in this browser"`,
		`data-label-title="Title"`, `data-label-content-markdown="Body"`, `placeholder="e.g. event"`)
}

// offline_draft.js は差分を DOM API と textContent で組み立て、端末の下書きを innerHTML に流し込まない。
func TestOfflineDraftScriptBuildsDiffWithTextContent(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("..", "..", "static", "js", "offline_draft.js"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(data)
	for _, want := range []string{"function renderDiff(", "function lineDiff(", "offline-draft-diff-toggle", "textContent", "'content_markdown'", "'category_id'", "'excerpt'"} {
		if !strings.Contains(src, want) {
			t.Errorf("offline_draft.js should contain %q", want)
		}
	}
	for _, banned := range []string{"innerHTML", "insertAdjacentHTML", "outerHTML", "document.write"} {
		if strings.Contains(src, banned) {
			t.Errorf("offline_draft.js must not use %s (draft text is user input)", banned)
		}
	}
}

func TestArticleCreateAndSaveWithDraftToken(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	form := articleFormFor("Token test", "", "draft")
	form.Set("draft_token", "token-abc")
	loc := expectRedirect(t, ed.postForm("/admin/articles/new", form), "/admin/articles/")
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	id := editPathPattern.FindStringSubmatch(u.Path)
	if len(id) != 2 {
		t.Fatalf("redirect path %q does not identify the created article", u.Path)
	}
	if got := u.Query().Get("saved_draft_token"); got != "token-abc" {
		t.Fatalf("saved_draft_token = %q, want token-abc (Location %q)", got, loc)
	}
	editPage := ed.get(loc)
	expectStatus(t, editPage, http.StatusOK)
	expectContains(t, editPage.Body, `data-saved-draft-token="token-abc"`)

	form = articleFormFor("Token test updated ", "", "draft")
	form.Set("draft_token", "token-save-456")
	a, err := env.server.articles.GetByID(id[1])
	if err != nil {
		t.Fatal(err)
	}
	form.Set("base_updated_at", strconv.FormatInt(a.UpdatedAt.Unix(), 10))
	loc = expectRedirect(t, ed.postForm("/admin/articles/"+id[1], form), "/admin/articles/")
	u, err = url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Query().Get("saved_draft_token"); got != "token-save-456" {
		t.Fatalf("saved_draft_token = %q, want token-save-456 (Location %q)", got, loc)
	}
}

func TestArticleCreateReviewAndSchedulePreserveDraftToken(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)

	review := articleFormFor("Token review", "token-review", "review")
	review.Set("draft_token", "review-token")
	loc := expectRedirect(t, ed.postForm("/admin/articles/new", review), "/admin/articles?")
	parsed, err := url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	if got := parsed.Query().Get("saved_draft_token"); got != "review-token" {
		t.Fatalf("review saved_draft_token = %q, want review-token (Location %q)", got, loc)
	}

	scheduled := articleFormFor("Token scheduled", "token-scheduled", "publish")
	scheduled.Set("publish_at", futureLocal(2*time.Hour))
	scheduled.Set("draft_token", "scheduled-token")
	loc = expectRedirect(t, ed.postForm("/admin/articles/new", scheduled), "/admin/articles/")
	parsed, err = url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	if got := parsed.Query().Get("saved_draft_token"); got != "scheduled-token" {
		t.Fatalf("scheduled saved_draft_token = %q, want scheduled-token (Location %q)", got, loc)
	}
}

// 公開先を決めてあれば、作成と同時の公開・下書きからの公開・公開中の記事の更新のたびに、少し待ってから自動で反映する。
// 待っているあいだも反映中として出し、予約投稿にしたときは自動の反映を予約しない。
func TestArticlePublishAutoReflects(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	out := configureFolderReflect(t, env)
	ed := env.loggedIn(chief)
	adm := env.loggedIn(admin)

	loc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("作成と同時に公開", "created-now", "publish")), "/admin/articles/")
	expectFlash(t, loc, flashPublishedReflecting)
	// 反映を始めるのを待っているあいだも、状態の API は反映中として返し、画面が結果まで読み続けられるようにする。
	res := adm.get("/admin/publish/status")
	expectStatus(t, res, http.StatusOK)
	var status publishStatus
	if err := json.Unmarshal([]byte(res.Body), &status); err != nil {
		t.Fatal(err)
	}
	if !status.Running || status.Message == "" {
		t.Errorf("status while waiting for the automatic reflect = %+v, want running with a message", status)
	}
	expectContains(t, ed.get(loc).Body, "記事を公開しました。公開先への反映を開始しました")
	got := waitReflectDone(t, env.server)
	if !got.OK || got.Trigger != publishTriggerArticlePublish {
		t.Fatalf("reflect after creating a published article = %+v", got)
	}
	if _, err := os.Stat(filepath.Join(out, "articles", "created-now", "index.html")); err != nil {
		t.Errorf("article published on create not reflected: %v", err)
	}

	// 下書きから公開する。
	loc = expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("下書きから公開", "from-draft", "draft")), "/admin/articles/")
	expectFlash(t, loc, "created")
	id := editPathPattern.FindStringSubmatch(loc)[1]
	if reflects, pending := reflectState(env.server); reflects != 1 || pending {
		t.Fatalf("after saving a draft: reflects = %d (timer pending %v), want no new reflect", reflects, pending)
	}
	expectFlash(t, expectRedirect(t, ed.postForm("/admin/articles/"+id, articleFormFor("下書きから公開", "from-draft", "publish")),
		"/admin/articles/"+id+"/edit"), flashPublishedReflecting)
	if got := waitReflectDone(t, env.server); !got.OK || got.Trigger != publishTriggerArticlePublish {
		t.Fatalf("reflect after publishing a draft = %+v", got)
	}
	page := filepath.Join(out, "articles", "from-draft", "index.html")
	if _, err := os.Stat(page); err != nil {
		t.Fatalf("article published from a draft not reflected: %v", err)
	}

	// 公開中の記事を、公開したまま直す。
	expectFlash(t, expectRedirect(t, ed.postForm("/admin/articles/"+id, articleFormFor("公開したまま直した記事", "from-draft", "save")),
		"/admin/articles/"+id+"/edit"), flashPublishedReflecting)
	if got := waitReflectDone(t, env.server); !got.OK {
		t.Fatalf("reflect after updating a published article = %+v", got)
	}
	if b, err := os.ReadFile(page); err != nil || !strings.Contains(string(b), "公開したまま直した記事") {
		t.Errorf("updated article not reflected (err %v)", err)
	}
	if reflects, _ := reflectState(env.server); reflects != 3 {
		t.Errorf("reflects = %d, want 3 (one per publish)", reflects)
	}

	// 日時を決めて予約したときは、予約時刻が来てから予約投稿の反映で送るため、自動の反映を予約しない。
	form := articleFormFor("予約した記事", "scheduled-later", "publish")
	form.Set("publish_at", futureLocal(2*time.Hour))
	expectFlash(t, expectRedirect(t, ed.postForm("/admin/articles/new", form), "/admin/articles/"), "scheduled")
	expectReflectsAfterWait(t, env, "after scheduling", 3)
}

// 「記事公開時に自動でサイトに反映する」を外していれば、公開しても反映せず、「サイトに反映」を押すよう知らせる。
func TestArticlePublishWithoutAutoReflect(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	out := configureFolderReflect(t, env)
	if err := upsertSetting(env.db, publishSettingAutoReflect, "0"); err != nil {
		t.Fatal(err)
	}
	ed := env.loggedIn(chief)

	loc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("自動で送らない記事", "no-auto", "publish")), "/admin/articles/")
	expectFlash(t, loc, flashPublishedManual)
	expectContains(t, ed.get(loc).Body, "記事を公開しました。公開先へ反映するには『サイトに反映』を実行してください")
	id := editPathPattern.FindStringSubmatch(loc)[1]
	expectFlash(t, expectRedirect(t, ed.postForm("/admin/articles/"+id, articleFormFor("自動で送らない記事", "no-auto", "save")),
		"/admin/articles/"+id+"/edit"), flashPublishedManual)
	expectNoReflect(t, env, "auto reflect off")
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("export folder written with the automatic reflect off: %v", err)
	}
}

// 公開中の記事を下書きに戻すかゴミ箱へ移したら、自動反映で公開先から取り下げる。
func TestArticleUnpublishAutoReflects(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	out := configureFolderReflect(t, env)
	ed := env.loggedIn(chief)

	for _, action := range []string{"draft", "trash"} {
		t.Run(action, func(t *testing.T) {
			loc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("取り下げる記事", "unpublish-"+action, "publish")), "/admin/articles/")
			id := editPathPattern.FindStringSubmatch(loc)[1]
			if got := waitReflectDone(t, env.server); !got.OK {
				t.Fatalf("initial publish reflect = %+v", got)
			}
			page := filepath.Join(out, "articles", "unpublish-"+action, "index.html")
			if _, err := os.Stat(page); err != nil {
				t.Fatalf("initially published article missing: %v", err)
			}

			if action == "draft" {
				form := articleFormFor("取り下げる記事", "unpublish-"+action, action)
				loc = expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit")
			} else {
				loc = expectRedirect(t, ed.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted")
			}
			expectFlash(t, loc, "unpublished_reflecting")
			if got := waitReflectDone(t, env.server); !got.OK {
				t.Fatalf("reflect after %s = %+v", action, got)
			}
			if _, err := os.Stat(page); !os.IsNotExist(err) {
				t.Errorf("article still exists in static site after %s (stat error %v)", action, err)
			}
		})
	}
}

func TestArticleUnpublishWithoutAutoReflect(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	configureFolderReflect(t, env)
	if err := upsertSetting(env.db, publishSettingAutoReflect, "0"); err != nil {
		t.Fatal(err)
	}
	ed := env.loggedIn(chief)
	loc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("手動で取り下げる記事", "unpublish-manual", "publish")), "/admin/articles/")
	id := editPathPattern.FindStringSubmatch(loc)[1]
	loc = expectRedirect(t, ed.postForm("/admin/articles/"+id, articleFormFor("手動で取り下げる記事", "unpublish-manual", "draft")), "/admin/articles/"+id+"/edit")
	expectFlash(t, loc, "unpublished_manual")
	expectContains(t, ed.get(loc).Body, "公開先へ反映するには『サイトに反映』を実行してください")
	expectNoReflect(t, env, "unpublish with auto reflect off")
}

// 公開先が決まっていなければ反映しない。デスクトップモードでは公開先を決めるよう知らせ、サーバーモード（sorus が
// 公開サイトそのもの）では、いつもの通知のままにする。以前の版の「はじめに」で保存した立場（desktop_intent）は読まない。
func TestArticlePublishWithoutDestination(t *testing.T) {
	t.Parallel()
	t.Run("server", func(t *testing.T) {
		env := newTestEnv(t)
		ed := env.loggedIn(chief)
		loc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("公開先なし", "no-target", "publish")), "/admin/articles/")
		expectFlash(t, loc, "created")
		id := editPathPattern.FindStringSubmatch(loc)[1]
		expectFlash(t, expectRedirect(t, ed.postForm("/admin/articles/"+id, articleFormFor("公開先なし", "no-target", "save")),
			"/admin/articles/"+id+"/edit"), "published")
		expectNoReflect(t, env, "server without a destination")
	})
	t.Run("desktop", func(t *testing.T) {
		env, _ := newDesktopEnv(t)
		c := env.completeSetup()
		loc := expectRedirect(t, c.postForm("/admin/articles/new", articleFormFor("公開先なし", "no-target", "publish")), "/admin/articles/")
		expectFlash(t, loc, flashPublishedNoTarget)
		expectContains(t, c.get(loc).Body, "記事を公開しました。読者に届けるには、次に「公開先」を設定してください")

		if err := upsertSetting(env.db, "desktop_intent", "writer"); err != nil {
			t.Fatal(err)
		}
		id := editPathPattern.FindStringSubmatch(loc)[1]
		expectFlash(t, expectRedirect(t, c.postForm("/admin/articles/"+id, articleFormFor("公開先なし", "no-target", "save")),
			"/admin/articles/"+id+"/edit"), flashPublishedNoTarget)
		expectNoReflect(t, env, "desktop without a destination")
	})
}

// デスクトップモードで、起動する前に予約時刻を過ぎた記事について尋ねているあいだは、記事を公開しても自動では
// 反映しない（尋ねた記事が一緒に送られるため）。「サイトに反映」を押すよう知らせる。
func TestDesktopOverdueSkipsArticlePublishReflect(t *testing.T) {
	t.Parallel()
	out := filepath.Join(t.TempDir(), "site-export")
	env := newDesktopEnvWith(t, func(env *testEnv) { seedOverdueDesktop(t, env, out) })
	expectOverdueOnStart(t, env)
	c := env.loggedIn(testUser{ID: "w", Username: "writer0"})
	loc := expectRedirect(t, c.postForm("/admin/articles/new", articleFormFor("尋ねているあいだに公開", "while-asking", "publish")), "/admin/articles/")
	expectFlash(t, loc, flashPublishedManual)
	expectNoReflect(t, env, "overdue articles awaiting an answer")
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("export folder written while asking about overdue articles: %v", err)
	}
}

func TestArticleTranslateFull(t *testing.T) {
	t.Parallel()
	fake := &fakeAI{}
	env := newTestEnvWith(t, Config{
		AI:              fake,
		SiteName:        "テストラボ",
		SiteDescription: "先端研究の情報発信",
	}, nil)
	c := env.loggedIn(studentA)
	srcID := c.createArticle("日本語タイトル", "# 日本語本文\n\n段落です。")

	t.Run("full article translation returns fields", func(t *testing.T) {
		reqBody := `{"source_article_id":"` + srcID + `","target_lang":"en","instruction":"高校生向けにわかりやすく"}`
		res := c.postAPI("/admin/articles/translate", "application/json", strings.NewReader(reqBody))
		expectStatus(t, res, http.StatusOK)
		var out translateResponse
		if err := json.Unmarshal([]byte(res.Body), &out); err != nil {
			t.Fatalf("unmarshal json: %v\n%s", err, res.Body)
		}
		if !out.Configured || out.Provider != "Fake (test-model)" || len(out.Fields) != 3 ||
			out.Fields[0].After != "Translated: 日本語タイトル" || out.Fields[2].After != "Translated: # 日本語本文\n\n段落です。" {
			t.Errorf("full translation result mismatch: %s", res.Body)
		}
		fake.mu.Lock()
		lastOpts := fake.lastTranslateOpts
		fake.mu.Unlock()
		if lastOpts.Instruction != "高校生向けにわかりやすく" {
			t.Errorf("opts.Instruction = %q, want 高校生向けにわかりやすく", lastOpts.Instruction)
		}
		if !strings.Contains(lastOpts.SiteContext, "テストラボ") {
			t.Errorf("opts.SiteContext = %q, want to contain テストラボ", lastOpts.SiteContext)
		}
	})

	t.Run("validation on empty params", func(t *testing.T) {
		res := c.postAPI("/admin/articles/translate", "application/json", strings.NewReader(`{"target_lang":"en"}`))
		expectStatus(t, res, http.StatusBadRequest)
	})

	t.Run("editor uses the AI edit dialog instead of the partial translation dialog", func(t *testing.T) {
		res := c.get("/admin/articles/" + srcID + "/edit")
		expectStatus(t, res, http.StatusOK)
		expectContains(t, res.Body, `data-ai-edit`, `data-ai-pane="compose"`, `data-ai-pane="review"`, `id="ai-edit-instruction"`, `/static/js/ai_edit.js`)
		expectNotContains(t, res.Body, `data-ai-partial`, `id="partial-translate-modal"`, `name="partial-style"`, `id="translate-confirm-modal"`)
	})
}

type failOnTranslateAI struct {
	fakeAI
	failAt int
	calls  int
}

func (f *failOnTranslateAI) Translate(_ context.Context, text string, _, _ string, _ ai.TranslateOptions) (string, error) {
	f.calls++
	if f.calls == f.failAt {
		return "", ai.ErrTruncated
	}
	return "Translated: " + text, nil
}

func TestArticleTranslateDoesNotReturnRawAIError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, prefix string
		failAt       int
	}{
		{"title", "タイトルの翻訳に失敗しました: ", 1},
		{"excerpt", "抜粋の翻訳に失敗しました: ", 2},
		{"body", "本文の翻訳に失敗しました: ", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &failOnTranslateAI{failAt: tc.failAt}
			env := newTestEnvWith(t, Config{AI: fake}, nil)
			c := env.loggedIn(studentA)
			srcID := c.createArticle("日本語タイトル", "本文")
			if _, err := env.db.Exec(`UPDATE articles SET excerpt = '抜粋' WHERE id = ?`, srcID); err != nil {
				t.Fatal(err)
			}
			res := c.postAPI("/admin/articles/translate", "application/json",
				strings.NewReader(fmt.Sprintf(`{"source_article_id":"%s","target_lang":"en"}`, srcID)))
			expectStatus(t, res, http.StatusBadGateway)
			var out struct {
				Message string `json:"message"`
			}
			if err := json.Unmarshal([]byte(res.Body), &out); err != nil {
				t.Fatal(err)
			}
			want := tc.prefix + "AIの応答が途中で切れたため、保存していません。記事を短く分けてもう一度試してください"
			if out.Message != want || strings.Contains(res.Body, ai.ErrTruncated.Error()) {
				t.Errorf("translation error = %+v, want safe Japanese error %q", out, want)
			}
		})
	}
}

// AI翻訳の応答は欄ごとの変更（fields）を必ず持つ。編集画面の script は差分欠落を空差分で補わないこと
// （辞書キー経由の JA/EN エラーで置き換えを中止する）を確かめる。
func TestArticleTranslateDiffMissingAbortsReplacement(t *testing.T) {
	t.Parallel()
	fake := &fakeAI{}
	env := newTestEnvWith(t, Config{AI: fake}, nil)
	c := env.loggedIn(studentA)
	srcID := c.createArticle("日本語タイトル", "# 日本語本文")

	// 1. 編集欄の内容を送ると、応答の fields に欄ごとの差分（changed 付き）が入る。
	reqBody := `{"source_article_id":"` + srcID + `","target_lang":"en",` +
		`"current_title":"書きかけの題","current_excerpt":"","current_markdown":"書きかけの本文"}`
	res := c.postAPI("/admin/articles/translate", "application/json", strings.NewReader(reqBody))
	expectStatus(t, res, http.StatusOK)
	var out translateResponse
	if err := json.Unmarshal([]byte(res.Body), &out); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, res.Body)
	}
	if len(out.Fields) != 3 || !out.Fields[0].Changed || out.Fields[0].DiffHTML == "" || !out.Fields[2].Changed || out.Fields[2].DiffHTML == "" {
		t.Errorf("translation fields = %+v, want changed title/body with diff HTML", out.Fields)
	}

	// 2. 編集画面のスクリプト（static/js/editor_translate.js）は fields の欠落を空の変更で補わず、辞書キー経由のエラーで
	// 置き換えを中止する。確認は「AI で直す」と同じ確認画面（window.sorusAIEdit.openFields）で行う。
	// 文言は画面の window.sorusT（表示言語の辞書）から引く。
	edit := c.get("/admin/articles/" + srcID + "/edit")
	expectStatus(t, edit, http.StatusOK)
	expectContains(t, edit.Body, "AI翻訳の応答を読み取れませんでした", "/static/js/editor_translate.js")
	js := c.get("/static/js/editor_translate.js").Body
	expectContains(t, js, `!Array.isArray(fields)`, `T('translate_diff_unreadable')`, `window.sorusAIEdit.openFields(`)
	expectNotContains(t, js, `data.diff`, `res.data.ok`, `translate-confirm-modal`)
	c.useEnglish()
	en := c.get("/admin/articles/" + srcID + "/edit")
	expectStatus(t, en, http.StatusOK)
	expectContains(t, en.Body, "Could not read the AI translation response")
}

// 空の編集欄でも、AI翻訳の応答に必須の差分が無ければ置き換えに進まない。編集画面の script は
// hasContent 分岐より前で差分欠落を検出し、辞書の JA/EN エラーで applyTranslation を呼ばずに止める。
func TestArticleTranslateEmptyEditorDiffMissingAbortsApply(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{AI: &fakeAI{}}, nil)
	c := env.loggedIn(studentA)
	srcID := c.createArticle("日本語タイトル", "# 日本語本文")

	// 応答の処理は static/js/editor_translate.js にあり、文言は辞書のキー（translate_diff_unreadable）で引く。
	js := c.get("/static/js/editor_translate.js").Body
	assertOrder := func(body, unreadable string) {
		t.Helper()
		start := strings.Index(body, "AI.request('/admin/articles/translate',")
		if start < 0 {
			t.Fatal("translate request not found in editor_translate.js")
		}
		script := body[start:]
		diffCheck := strings.Index(script, "!Array.isArray(fields)")
		emptyBranch := strings.Index(script, "if (!hasContent)")
		if diffCheck < 0 || emptyBranch < 0 {
			t.Fatalf("translate handler shape changed: diffCheck=%d hasContent=%d", diffCheck, emptyBranch)
		}
		if diffCheck > emptyBranch {
			t.Error("diff validation must run before the empty-editor apply branch")
		}
		if msg := strings.Index(script, unreadable); msg < 0 || msg > emptyBranch {
			t.Errorf("unreadable notice %q must precede the empty-editor apply branch", unreadable)
		}
	}

	assertOrder(js, "T('translate_diff_unreadable')")
	ja := c.get("/admin/articles/" + srcID + "/edit")
	expectStatus(t, ja, http.StatusOK)
	expectContains(t, ja.Body, "AI翻訳の応答を読み取れませんでした")
	c.useEnglish()
	en := c.get("/admin/articles/" + srcID + "/edit")
	expectStatus(t, en, http.StatusOK)
	expectContains(t, en.Body, "Could not read the AI translation response")
}

// 記事編集画面の UX（desktop_quit_and_editor_ux_spec.md §1.3）: 装飾ツールバーと「? 書き方ガイド」、
// シンタックスハイライトのミラー層、メディアバー、カテゴリ管理リンクの見た目を表示言語ごとに確かめる。
func TestArticleEditorFormattingToolbarAndGuide(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)

	ja := ed.get("/admin/articles/new")
	expectStatus(t, ja, http.StatusOK)
	expectContains(t, ja.Body,
		`id="editor-format-toolbar" role="toolbar" aria-controls="content_markdown"`,
		`data-md-format="heading"`, `data-md-format="bold"`, `data-md-format="link"`, `data-md-format="list"`,
		`data-md-format="quote"`, `data-md-format="code"`, `data-md-format="math"`,
		`>見出し</button>`, `>太字</button>`, `>リンク</button>`, `>箇条書き</button>`, `>引用</button>`, `>コード</button>`, `>数式</button>`,
		`id="editor-writing-guide" class="help-tip`, `>? 書き方ガイド</button>`, `<code>$E=mc^2$</code>`, `<code>$$</code>`,
		`詳しい方向け: Markdown 記法に対応しています。`,
		// ハイライトは textarea の背面の、読み上げない <pre> のミラー層。
		`<div id="editor-wrap" class="editor-wrap">`, `<pre class="editor-highlight text-base lg:text-sm" aria-hidden="true"><code id="editor-highlight"></code></pre>`,
		`id="content_markdown" name="content_markdown"`,
		// 画像の挿入はドロップ枠の横のメディアバーにまとめる。
		`id="editor-media-bar"`, `id="dropzone" for="image-input"`, `id="gallery-modal-open"`, `id="media-picker-open" data-media-picker-open="insert"`,
		// カテゴリ管理は青い下線リンクではなく、控えめなボタン。
		`id="category-manage-link" class="btn btn-ghost btn-sm`,
		// プレビューは簡易表示と明示し、新規でも「公開デザインで確認」で入力中の内容を確かめられる（live-theme-preview.md §3.7）。
		`内容のプレビュー（簡易表示）`, `id="public-design-link" data-design-preview=""`)
	// AI で本文を直す入口は AI ツールバーの「AI で直す」だけにし、装飾バーに重複ボタンは出さない（browser-ai-editing.md §3.1）。
	expectNotContains(t, ja.Body, `text-blue-700 underline`, `<span>Markdown <span`, `id="public-design-hint"`, `partial-translate-open-btn`)
	toolbar := ja.Body[strings.Index(ja.Body, `id="editor-format-toolbar"`):]
	toolbar = toolbar[:strings.Index(toolbar, `id="editor-wrap"`)]
	expectNotContains(t, toolbar, `AI推敲`, `AI翻訳`, `data-ai-edit`)
	if strings.Index(ja.Body, `id="editor-format-toolbar"`) > strings.Index(ja.Body, `id="content_markdown"`) {
		t.Error("formatting toolbar should be placed above the body textarea")
	}
	if strings.Index(ja.Body, `id="editor-highlight"`) > strings.Index(ja.Body, `id="content_markdown"`) {
		t.Error("highlight mirror should come before (behind) the body textarea")
	}

	expectStatus(t, ed.get("/admin/set-lang?lang=en&return=/admin"), http.StatusSeeOther)
	en := ed.get("/admin/articles/new")
	expectStatus(t, en, http.StatusOK)
	expectContains(t, en.Body, `>Heading</button>`, `>Bold</button>`, `>Link</button>`, `>List</button>`, `>Quote</button>`,
		`>Code</button>`, `>Math</button>`, `>? Writing guide</button>`, `For advanced users: Markdown syntax is supported.`,
		`Content preview (quick view)`, `View in site design ↗`)
	expectNotContains(t, en.Body, `Save a draft to check it in the site design`)
	expectNotContains(t, en.Body, `見出し</button>`, `書き方ガイド`)
}

// expectOneDesignPreviewButton は編集画面の「公開デザインで確認 ↗」が、記事 ID id を送るボタン1つ（翻訳モードでは原文バーにも
// もう1つ）で、記事フォームの外に送信用の隠しフォームがあり、古いリンク・案内・ツールチップが無いことを確かめる。
func expectOneDesignPreviewButton(t *testing.T, body, id string, translation bool) {
	t.Helper()
	want := 1
	if translation {
		want = 2
	}
	if n := strings.Count(body, `data-design-preview="`); n != want {
		t.Errorf("data-design-preview appears %d times, want %d", n, want)
	}
	expectContains(t, body,
		`<button type="button" id="public-design-link" data-design-preview="`+id+`"`, `公開デザインで確認 ↗`,
		`<form id="design-preview-form" method="post" action="/admin/design-preview" target="_blank" rel="noopener" hidden>`)
	if translation {
		expectContains(t, body, `<button type="button" id="translation-public-design-link" data-design-preview="`+id+`"`)
	}
	// 送信用のフォームは記事フォームの外（記事フォームを送ると保存用の処理が動くため）で、CSRF だけを持つ。
	formAt, articleAt := strings.Index(body, `id="design-preview-form"`), strings.Index(body, `id="article-form"`)
	if formAt < 0 || articleAt < 0 || formAt < articleAt+strings.Index(body[articleAt:], `</form>`) {
		t.Error("design-preview-form should come after the article form")
	}
	pf := body[formAt:]
	pf = pf[:strings.Index(pf, `</form>`)]
	expectContains(t, pf, `name="_csrf"`)
	if strings.Count(pf, `<input`) != 1 {
		t.Errorf("design-preview-form should hold only the CSRF token: %s", pf)
	}
	expectNotContains(t, body, `id="public-design-hint"`, `下書き保存すると公開デザインで確認できます`, `data-desktop-preview`,
		`/preview-open`, `/preview" target`, `公開テーマを当てた見た目を別タブで開きます`)
	if tag := tagWithID(t, body, "public-design-link"); strings.Contains(tag, `title=`) || strings.Contains(tag, `href=`) {
		t.Errorf("public-design-link should be a plain button without a tooltip or URL: %s", tag)
	}
}

// 「公開デザインで確認 ↗」（live-theme-preview.md §3.7）は、新規・下書き・校閲待ち・予約中・公開中・閲覧専用のどれでも
// 同じ位置・同じ文言のボタン1つで、いま入力している内容を隠しフォームで /admin/design-preview に送る（記事 ID は新規なら空）。
func TestArticleEditorPublicDesignLink(t *testing.T) {
	t.Parallel()
	future := time.Now().Add(48 * time.Hour)
	var reviewID, scheduledID, otherPubID string
	env := newTestEnvWith(t, Config{}, func(db *sqlx.DB) {
		catID := seedCategory(t, db, "デザイン確認", "design-check", "")
		reviewID = seedArticle(t, db, article.Article{Title: "校閲待ちの記事", Slug: "review-design", CategoryID: catID, ContentMarkdown: "本文", Status: article.StatusReview})
		scheduledID = seedArticle(t, db, article.Article{Title: "予約中の記事", Slug: "scheduled-design", CategoryID: catID, ContentMarkdown: "本文", Status: article.StatusPublished, PublishedAt: &future})
		otherPubID = seedArticle(t, db, article.Article{Title: "ほかの人の公開記事", Slug: "other-published", CategoryID: catID, ContentMarkdown: "本文",
			Status: article.StatusPublished, AuthorID: chief.ID})
	})
	ed := env.loggedIn(chief)

	newPage := ed.get("/admin/articles/new")
	expectStatus(t, newPage, http.StatusOK)
	expectOneDesignPreviewButton(t, newPage.Body, "", false)

	draftLoc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("下書きの記事", "draft-design", "draft")), "/admin/articles/")
	draftID := editPathPattern.FindStringSubmatch(draftLoc)[1]
	pubLoc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("公開した記事", "published-design", "publish")), "/admin/articles/")
	pubID := editPathPattern.FindStringSubmatch(pubLoc)[1]
	for name, id := range map[string]string{"draft": draftID, "review": reviewID, "scheduled": scheduledID, "published": pubID} {
		t.Run(name, func(t *testing.T) {
			res := ed.get("/admin/articles/" + id + "/edit")
			expectStatus(t, res, http.StatusOK)
			expectOneDesignPreviewButton(t, res.Body, id, false)
		})
	}
	expectStatus(t, env.newClient().get("/articles/published-design"), http.StatusOK)

	// 閲覧専用（公開の権限が無いライターが公開中の記事を開いた）でもボタンは出す。
	ro := env.loggedIn(studentB).get("/admin/articles/" + otherPubID + "/edit")
	expectStatus(t, ro, http.StatusOK)
	expectOneDesignPreviewButton(t, ro.Body, otherPubID, false)

	expectStatus(t, ed.get("/admin/set-lang?lang=en&return=/admin"), http.StatusSeeOther)
	en := ed.get("/admin/articles/" + draftID + "/edit")
	expectContains(t, en.Body, `View in site design ↗`)
	expectNotContains(t, en.Body, `Save a draft to check it in the site design`, `Open it with the site theme applied`)
}

// 翻訳編集画面（+EN, admin_ux_phase5_spec.md §1.5）: 原文バーに「全文をAI翻訳」と表示の2択（原文と比較 / 仕上がりプレビュー）、
// 保存済みなら「公開デザインで確認 ↗」を置く。AI ツールバーは翻訳・推敲・仕上げに絞り、左右のペインの上に1本だけ出す。
// 原文ペインの操作行と本文の枠は、右の装飾ツールバーと編集欄に高さ・余白をそろえる。
func TestArticleEditorTranslationModeLayout(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{AI: &fakeAI{}}, func(db *sqlx.DB) {
		catID := seedCategory(t, db, "翻訳", "translation", "")
		seedArticle(t, db, article.Article{ID: "art-ja-src", Title: "原文の記事", Slug: "source-ja", CategoryID: catID, Excerpt: "原文の抜粋",
			ContentMarkdown: "## はじめに\n\n原文の本文。", Status: article.StatusPublished, Lang: "ja", TranslationGroupID: "grp-tr"})
	})
	enableMultilingual(t, env.db)
	ed := env.loggedIn(chief)

	check := func(t *testing.T, body string) {
		t.Helper()
		banner := body[strings.Index(body, `id="source-article-banner"`):]
		banner = banner[:strings.Index(banner, `id="title"`)]
		expectContains(t, banner, `原文の記事`)
		// 始め方は文で説明せず、AI ツールバーの先頭の主ボタン「全文をAI翻訳」で示す。
		expectNotContains(t, banner, `下の「全文をAI翻訳」から始めると`)
		// 「全文をAI翻訳」と表示の2択は原文バーに埋もれさせず、AI ツールバーの先頭に置く（ux_security_docs_final_polish_spec.md §1.3）。
		expectNotContains(t, banner, `id="translate-article-btn"`, `id="translation-view-toggle"`)
		expectNotContains(t, body, `id="toggle-split-btn"`, `partial-translate-open-btn`)
		for _, id := range []string{`id="translate-article-btn"`, `id="translation-view-toggle"`} {
			if n := strings.Count(body, id); n != 1 {
				t.Errorf("%s appears %d times, want 1", id, n)
			}
		}

		// AI ツールバーは1本だけ、左右のペイン（原文・編集欄）の上に置き、「AI で下書き」「翻訳する」は出さない。
		if n := strings.Count(body, `id="ai-toolbar"`); n != 1 {
			t.Fatalf("ai-toolbar appears %d times", n)
		}
		toolbarAt := strings.Index(body, `id="ai-toolbar"`)
		if !(toolbarAt < strings.Index(body, `id="split-source-pane"`) && toolbarAt < strings.Index(body, `id="editor-pane-edit"`)) {
			t.Error("translation mode: ai-toolbar should sit above both panes")
		}
		toolbar := body[toolbarAt:]
		toolbar = toolbar[:strings.Index(toolbar, `src="/static/js/ai.js`)]
		expectContains(t, toolbar, `data-ai-mode="translation"`, `data-ai-edit`, `AI で直す`,
			`id="translate-article-btn" class="btn btn-primary btn-sm`, `全文をAI翻訳`,
			`id="translation-view-toggle" role="group"`, `data-view-mode="compare" aria-pressed="true"`, `data-view-mode="preview" aria-pressed="false"`,
			`>原文と比較</button>`, `>仕上がりプレビュー</button>`,
			`data-ai-action="fact-check"`, `data-ai-action="suggest-titles"`, `data-ai-action="summarize"`, `id="social-open-button"`)
		expectNotContains(t, toolbar, `data-ai-action="draft"`, `AI で下書き`, `data-ai-action="translate"`, `data-ai-partial`, `選択範囲を英語に翻訳・推敲`)
		// 並びは「全文をAI翻訳」（主導線・最上段の左端）→「AI で直す」→「仕上げ・告知 ▾」→表示の2択→右端の参照・使う AI。
		order := []string{`id="translate-article-btn"`, `data-ai-edit`, `<details`, `id="translation-view-toggle"`, `id="ai-toolbar-side"`, `id="ai-use-rag"`}
		for i := 1; i < len(order); i++ {
			if a, b := strings.Index(toolbar, order[i-1]), strings.Index(toolbar, order[i]); a < 0 || b < 0 || a > b {
				t.Errorf("translation toolbar: %s should come before %s", order[i-1], order[i])
			}
		}
		if first, tr := strings.Index(toolbar, "<button"), strings.Index(toolbar, `<button type="button" id="translate-article-btn"`); first < 0 || first != tr {
			t.Error("translation mode: 全文をAI翻訳 should be the first button of the toolbar")
		}

		// 原文ペイン: 操作行は装飾ツールバーと同じ枠、本文の枠は編集欄と同じ高さ。
		pane := body[strings.Index(body, `id="split-source-pane"`):strings.Index(body, `id="editor-pane-edit"`)]
		expectContains(t, pane, `id="source-pane-toolbar" class="mb-1.5 flex flex-wrap items-center gap-1 rounded-lg border border-neutral-200 bg-neutral-50 px-1 py-1"`,
			`id="source-partial-translate-btn"`, `選択文を翻訳して挿入`, `id="source-scroll-sync" type="checkbox" checked`,
			`id="source-body-scroll"`, `h-[60vh]`, `lg:h-[65vh]`, `id="source-title-display"`, `id="source-excerpt-display"`, `id="source-body-display"`)
		ta := tagWithID(t, body, "content_markdown")
		if !strings.Contains(ta, "h-[60vh]") || !strings.Contains(ta, "lg:h-[65vh]") {
			t.Errorf("editor height changed; keep it aligned with the source pane: %s", ta)
		}
	}

	t.Run("new translation", func(t *testing.T) {
		res := ed.get("/admin/articles/new?source_article_id=art-ja-src&lang=en")
		expectStatus(t, res, http.StatusOK)
		check(t, res.Body)
		// 未保存でも、原文バーと本文のプレビューの上に同じ「公開デザインで確認 ↗」を出す（記事 ID は空）。
		expectOneDesignPreviewButton(t, res.Body, "", true)
	})

	t.Run("saved translation", func(t *testing.T) {
		form := articleFormFor("Source article", "source-en", "draft")
		form.Set("lang", "en")
		form.Set("source_article_id", "art-ja-src")
		form.Set("translation_group_id", "grp-tr")
		loc := expectRedirect(t, ed.postForm("/admin/articles/new", form), "/admin/articles/")
		id := editPathPattern.FindStringSubmatch(loc)[1]
		res := ed.get("/admin/articles/" + id + "/edit")
		expectStatus(t, res, http.StatusOK)
		check(t, res.Body)
		expectOneDesignPreviewButton(t, res.Body, id, true)
	})

	t.Run("english UI", func(t *testing.T) {
		expectStatus(t, ed.get("/admin/set-lang?lang=en&return=/admin"), http.StatusSeeOther)
		res := ed.get("/admin/articles/new?source_article_id=art-ja-src&lang=en")
		expectStatus(t, res, http.StatusOK)
		expectContains(t, res.Body, `Translate all with AI`, `>Compare with original</button>`, `>Result preview</button>`,
			`Fix with AI`, `Translate selection and insert`, `Sync scrolling`)
	})

	// 多言語対応を OFF にしたら、原文がある記事でも翻訳の画面にはせず、いつもの AI ツールバーを編集欄の上に出す。
	t.Run("multilingual off", func(t *testing.T) {
		setSettingForTest(t, env.db, settingMultilingualEnabled, "0")
		res := ed.get("/admin/articles/new?source_article_id=art-ja-src&lang=en")
		expectStatus(t, res, http.StatusOK)
		expectNotContains(t, res.Body, `id="source-article-banner"`, `id="split-source-pane"`, `data-ai-mode="translation"`)
		expectContains(t, res.Body, `data-ai-action="draft"`, `data-ai-edit`, `Fix with AI`)
		// 通常の執筆でも翻訳編集と同じく、ツールバーは左右のペインの上に1本だけ置き、右端の参照・使う AI の位置をそろえる。
		if n := strings.Count(res.Body, `id="ai-toolbar"`); n != 1 {
			t.Fatalf("ai-toolbar appears %d times", n)
		}
		if strings.Index(res.Body, `id="ai-toolbar"`) > strings.Index(res.Body, `id="editor-pane-edit"`) {
			t.Error("normal mode: ai-toolbar should sit above the panes like translation mode")
		}
	})
}

// 翻訳の表示切り替え・スクロール連動（editor.js）と、「AI で直す」を開く導線（ai.js・ai_edit.js）。
func TestEditorScriptTranslationViewAndPartialEntry(t *testing.T) {
	t.Parallel()
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join("..", "..", "static", "js", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	editor := read("editor.js")
	for _, want := range []string{
		"getElementById('translation-view-toggle')", "function setViewMode(", "'aria-pressed'", "classList.toggle('hidden', !compare)",
		"getElementById('source-body-scroll')", "getElementById('source-scroll-sync')", "function syncSourceScroll(", "scrollEcho",
		"[data-ai-edit], #translate-article-btn, #source-partial-translate-btn",
	} {
		if !strings.Contains(editor, want) {
			t.Errorf("editor.js should contain %q", want)
		}
	}
	aiJS := read("ai.js")
	expectContains(t, aiJS, "[data-ai-edit]", "window.sorusAIEdit.open('editor')")
	expectNotContains(t, aiJS, "partial-translate-open-btn", ".click()", "data-ai-partial", "sorusOpenPartialTranslate")

	tmpl, err := os.ReadFile(filepath.Join("..", "..", "templates", "admin", "article_edit.html"))
	if err != nil {
		t.Fatal(err)
	}
	// 原文ペインの「選択文を翻訳して挿入」は「AI で直す」を原文から入れる状態で開く（ai_edit.js）。部分翻訳の処理は残さない。
	expectContains(t, string(tmpl), `js/editor_translate.js`, `js/ai_edit.js`)
	expectContains(t, read("ai_edit.js"), "getElementById('source-partial-translate-btn')", "open('source')")
	expectNotContains(t, read("editor_translate.js"), "sorusOpenPartialTranslate", "insertOrReplaceInTextarea", "partial-translate-modal")
	expectNotContains(t, string(tmpl), "toggle-split-btn", "partial-translate-open-btn", "<script>")
}

// editor.js のハイライトは本文を HTML エスケープしてから描き、スクロール・大きさ・IME の確定・value の書き換えに追従する。
func TestEditorScriptHighlightAndToolbar(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("..", "..", "static", "js", "editor.js"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(data)
	for _, want := range []string{
		"function highlightMarkdown(", "function escapeHTML(", "highlightCode.innerHTML = highlightMarkdown(textarea.value)",
		"'&lt;'", "'&amp;'", "addEventListener('scroll', syncHighlightScroll)", "highlightPre.scrollTop = textarea.scrollTop",
		"highlightPre.scrollLeft = textarea.scrollLeft", "new ResizeObserver(syncHighlightGeometry)", "'compositionend'",
		"Object.defineProperty(textarea, 'value'", "classList.add('has-highlight')",
		"getElementById('editor-format-toolbar')", "data-md-format", "execCommand('insertText'", "new Event('input', { bubbles: true })",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("editor.js should contain %q", want)
		}
	}
	// ミラーの innerHTML に入れるのは highlightMarkdown の結果だけ（その中で本文は必ず escapeHTML を通る）。
	if n := strings.Count(src, "highlightCode.innerHTML"); n != 1 {
		t.Errorf("highlightCode.innerHTML should be assigned exactly once, got %d", n)
	}

	css, err := os.ReadFile(filepath.Join("..", "..", "static", "css", "admin.css"))
	if err != nil {
		t.Fatal(err)
	}
	// textarea とミラーは1つの規則で同じ文字・余白・枠線・折り返しにそろえる（カーソルずれを防ぐ）。
	for _, want := range []string{
		".editor-wrap .editor-input, .editor-wrap .editor-highlight {", "white-space: pre-wrap; overflow-wrap: break-word;",
		".editor-wrap.has-highlight .editor-input { background: transparent; color: transparent; caret-color:",
		".editor-wrap:not(.has-highlight) .editor-highlight { display: none; }",
	} {
		if !strings.Contains(string(css), want) {
			t.Errorf("admin.css should contain %q", want)
		}
	}
}

// AI ツールバーは通常の執筆でも翻訳編集（+EN）でも、左右のペインのすぐ上に1本だけ置き、右端の「自サイトの過去記事を参照する」
// 「使う AI」（#ai-toolbar-side）を同じ枠・同じ高さで出す（ux_security_docs_final_polish_spec.md §1.3）。
// 閲覧専用（他の人が編集中）の翻訳編集では、ツールバーを出さない代わりに表示の2択を原文バーに出す。
func TestAIToolbarSamePlaceInNormalAndTranslationMode(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{AI: &fakeAI{}}, func(db *sqlx.DB) {
		catID := seedCategory(t, db, "位置", "position", "")
		seedArticle(t, db, article.Article{ID: "art-ja-pos", Title: "位置の原文", Slug: "pos-ja", CategoryID: catID,
			ContentMarkdown: "原文", Status: article.StatusPublished, Lang: "ja", TranslationGroupID: "grp-pos"})
	})
	enableMultilingual(t, env.db)
	ed := env.loggedIn(chief)

	layout := func(t *testing.T, body string) (bar, side string) {
		t.Helper()
		if n := strings.Count(body, `id="ai-toolbar"`); n != 1 {
			t.Fatalf("ai-toolbar appears %d times", n)
		}
		at := strings.Index(body, `id="ai-toolbar"`)
		if !(strings.Index(body, `id="featured-image-field"`) < at && at < strings.Index(body, `id="editor-tabs"`)) {
			t.Error("ai-toolbar should sit between the featured image field and the panes")
		}
		bar = strings.Replace(tagWithID(t, body, "ai-toolbar"), ` data-ai-mode="translation"`, "", 1)
		return bar, tagWithID(t, body, "ai-toolbar-side")
	}
	normal := ed.get("/admin/articles/new")
	expectStatus(t, normal, http.StatusOK)
	tr := ed.get("/admin/articles/new?source_article_id=art-ja-pos&lang=en")
	expectStatus(t, tr, http.StatusOK)
	nBar, nSide := layout(t, normal.Body)
	tBar, tSide := layout(t, tr.Body)
	if nBar != tBar || nSide != tSide {
		t.Errorf("toolbar frame differs between modes:\nnormal: %s\n        %s\ntranslation: %s\n             %s", nBar, nSide, tBar, tSide)
	}

	// 閲覧専用の翻訳編集: ツールバーは出さず、表示の2択は原文バーに1つだけ。
	form := articleFormFor("Position", "pos-en", "draft")
	form.Set("lang", "en")
	form.Set("source_article_id", "art-ja-pos")
	form.Set("translation_group_id", "grp-pos")
	id := editPathPattern.FindStringSubmatch(expectRedirect(t, ed.postForm("/admin/articles/new", form), "/admin/articles/"))[1]
	ed.get("/admin/articles/" + id + "/edit") // 編集長がロックを取る。
	other := env.loggedIn(admin)
	ro := other.get("/admin/articles/" + id + "/edit")
	expectStatus(t, ro, http.StatusOK)
	expectContains(t, ro.Body, "閲覧専用モード")
	expectNotContains(t, ro.Body, `id="ai-toolbar"`, `id="translate-article-btn"`, `下の「全文をAI翻訳」から始めると`)
	banner := ro.Body[strings.Index(ro.Body, `id="source-article-banner"`):]
	banner = banner[:strings.Index(banner, `id="title"`)]
	expectContains(t, banner, `id="translation-view-toggle" role="group"`, `>原文と比較</button>`)
	if n := strings.Count(ro.Body, `id="translation-view-toggle"`); n != 1 {
		t.Errorf("translation-view-toggle appears %d times in read-only mode", n)
	}
}

// デスクトップ版の「公開デザインで確認 ↗」（live-theme-preview.md §3.7）: サーバーモードと同じボタン1つ（状態で分岐しない）で、
// admin.js が body の data-open-external を見て POST /admin/design-preview/open に入力中の値を送り、204 でなければ
// 隠しフォームの送信（新しいタブ）に切り替える。外部リンクの処理より先に登録する。
func TestArticleEditorDesktopPreviewLink(t *testing.T) {
	t.Parallel()
	env, _ := newDesktopEnv(t)
	c := env.newClient()
	c.setupCSRF()
	expectRedirect(t, c.postForm(SetupPath, setupForm()), "/admin")
	if err := env.db.Get(new(string), `SELECT id FROM users LIMIT 1`); err != nil {
		t.Fatal(err)
	}
	enableMultilingual(t, env.db)

	newPage := c.get("/admin/articles/new")
	expectStatus(t, newPage, http.StatusOK)
	expectContains(t, newPage.Body, `data-open-external="/admin/desktop/open-external"`)
	expectOneDesignPreviewButton(t, newPage.Body, "", false)

	draftID := editPathPattern.FindStringSubmatch(expectRedirect(t, c.postForm("/admin/articles/new", articleFormFor("既定ブラウザ", "default-browser", "draft")), "/admin/articles/"))[1]
	draft := c.get("/admin/articles/" + draftID + "/edit")
	expectStatus(t, draft, http.StatusOK)
	expectOneDesignPreviewButton(t, draft.Body, draftID, false)

	// 翻訳編集画面の原文バーにも同じボタンを置く。
	form := articleFormFor("Default browser", "default-browser-en", "draft")
	form.Set("lang", "en")
	form.Set("source_article_id", draftID)
	trID := editPathPattern.FindStringSubmatch(expectRedirect(t, c.postForm("/admin/articles/new", form), "/admin/articles/"))[1]
	tr := c.get("/admin/articles/" + trID + "/edit")
	expectStatus(t, tr, http.StatusOK)
	expectContains(t, tr.Body, `id="source-article-banner"`)
	expectOneDesignPreviewButton(t, tr.Body, trID, true)

	// 公開中の記事も同じ（公開ページそのものへのリンクにはしない）。
	pubID := editPathPattern.FindStringSubmatch(expectRedirect(t, c.postForm("/admin/articles/new", articleFormFor("公開済み", "published-browser", "publish")), "/admin/articles/"))[1]
	pub := c.get("/admin/articles/" + pubID + "/edit")
	expectStatus(t, pub, http.StatusOK)
	expectOneDesignPreviewButton(t, pub.Body, pubID, false)
	expectNotContains(t, pub.Body, `href="/articles/published-browser" target="_blank"`)

	js := c.get("/static/js/admin.js")
	expectStatus(t, js, http.StatusOK)
	expectContains(t, js.Body, "closest('[data-design-preview]')", "document.body.dataset.openExternal",
		"fetch('/admin/design-preview/open', {", "'X-CSRF-Token': csrfToken()", "r.status !== 204", "submitDesignPreview(form, values);")
	expectNotContains(t, js.Body, "data-desktop-preview", "/preview-open")
	if strings.Index(js.Body, "closest('[data-design-preview]')") > strings.Index(js.Body, "var link = externalLink(e);") {
		t.Error("the desktop preview handler should run before the external link handler")
	}
}

// 公開サーバーに執筆者として参加しているとき、この PC での公開は公開サーバーに届かないため、「この PC で確認公開」のような紛らわしい
// ボタン・予約・校閲の申請は出さず、主ボタンは「公開サーバーへ提出」（新しい記事は「保存して提出」）の1つにする。仕上がりの確認は
// 「公開デザインで確認」に一本化する。編集者として参加しているときは、「公開する」で公開サーバーにも反映すると添える
// （ux_security_docs_final_polish_spec.md §1.3）。
func TestArticleEditorLocalPublishVsRemoteServer(t *testing.T) {
	t.Parallel()
	env, _ := newDesktopEnv(t)
	c := env.newClient()
	c.setupCSRF()
	expectRedirect(t, c.postForm(SetupPath, setupForm()), "/admin")
	var userID string
	if err := env.db.Get(&userID, `SELECT id FROM users LIMIT 1`); err != nil {
		t.Fatal(err)
	}
	draftID := seedArticle(t, env.db, article.Article{Title: "私の記事", ContentMarkdown: "本文", Status: article.StatusDraft, AuthorID: userID})
	pubID := seedArticle(t, env.db, article.Article{Title: "公開中の記事", Slug: "local-published", ContentMarkdown: "本文", Status: article.StatusPublished, AuthorID: userID})

	// 公開サーバー未連携: いつもの「公開する」で、案内は出さない。
	plain := c.get("/admin/articles/" + draftID + "/edit").Body
	expectContains(t, tagWithID(t, plain, "publish-button"), `name="action" value="publish"`)
	expectContains(t, plain, ">公開する", `data-proxy-for="publish-button"`)
	expectNotContains(t, plain, `id="publish-scope-note"`, `id="remote-submit-button"`)

	remote := newSyncEnv(t)
	save := func(role auth.Role) {
		cfg := remoteConfig{URL: remote.srv.URL, SyncPath: remote.server.cfg.SyncAPIPath, Token: remote.token("hanako", role)}
		if err := env.server.saveRemoteConfig(cfg); err != nil {
			t.Fatal(err)
		}
	}

	save(auth.RoleWriter)
	body := c.get("/admin/articles/" + draftID + "/edit").Body
	expectNotContains(t, body, `id="publish-button"`, `id="schedule-box"`, "確認公開", "Preview on this PC", "校閲を申請")
	submit := tagWithID(t, body, "remote-submit-button")
	expectContains(t, submit, `data-remote-submit="`+draftID+`"`, "btn btn-primary btn-md", `aria-describedby="publish-scope-note"`)
	expectContains(t, tagWithID(t, body, "save-button"), `name="action" value="draft"`)
	expectContains(t, body, "公開サーバーへ提出", `data-proxy-for="remote-submit-button"`,
		"「公開サーバーへ提出」で送ると、公開サーバーの編集者が確かめてから公開します。", "仕上がりは「公開デザインで確認」で見られます。")
	expectContains(t, tagWithID(t, body, "publish-scope-note"), `class="-mt-2 mb-4 text-right text-xs text-neutral-500"`)

	// 公開中の記事も、この PC への保存と「公開サーバーへ提出」だけを出す（「この PC で更新して確認公開」は出さない）。
	pub := c.get("/admin/articles/" + pubID + "/edit").Body
	expectContains(t, tagWithID(t, pub, "save-button"), `name="action" value="save"`)
	expectContains(t, pub, `data-remote-submit="`+pubID+`"`)
	expectNotContains(t, pub, `id="publish-button"`, "確認公開")

	// 新しい記事は「保存して提出」1回で、下書きとして保存してから提出する（remote_sync.js・editor.js の sorusCreateDraft）。
	newPage := c.get("/admin/articles/new").Body
	expectContains(t, tagWithID(t, newPage, "remote-submit-button"), `data-remote-submit=""`, "btn btn-primary btn-md")
	expectContains(t, newPage, "保存して提出", "「保存して提出」で送ると", "記事を下書きとして保存し、公開サーバーへ提出します。")
	expectNotContains(t, newPage, `id="publish-button"`, "確認公開", "（提出は下書き保存のあとにできます）")

	save(auth.RoleEditor)
	body = c.get("/admin/articles/" + pubID + "/edit").Body
	expectContains(t, body, `id="publish-scope-note"`, "この PC で公開したうえで公開サーバーのサイトにも反映します", "更新して公開")
	expectNotContains(t, body, `data-remote-submit=`)

	// 英語の画面。
	save(auth.RoleWriter)
	expectStatus(t, c.get("/admin/set-lang?lang=en&return=/admin"), http.StatusSeeOther)
	en := c.get("/admin/articles/" + pubID + "/edit").Body
	expectContains(t, en, "Submit to the publish server", "an editor checks it before publishing", "View in site design")
	expectNotContains(t, en, "Update the preview on this PC", "Preview on this PC")
	expectContains(t, c.get("/admin/articles/new").Body, "Save and submit")
}

// trashedArticle は writer で記事を作って添付資料を1つ付け、ゴミ箱に移す。記事 ID と添付資料の保存先を返す。
func trashedArticle(t *testing.T, env *testEnv, writer *client, title string) (id, attachmentFile string) {
	t.Helper()
	id = writer.createArticle(title, "本文")
	writer.mustAttach(id, "資料.pdf", pdfData)
	var name string
	if err := env.db.Get(&name, `SELECT file_path FROM attachments WHERE article_id = ?`, id); err != nil {
		t.Fatal(err)
	}
	attachmentFile = filepath.Join(env.attachmentDir, name)
	if _, err := os.Stat(attachmentFile); err != nil {
		t.Fatalf("attachment file: %v", err)
	}
	expectRedirect(t, writer.postForm("/admin/articles/"+id+"/delete", url.Values{}), "/admin/articles?status=deleted")
	return id, attachmentFile
}

func articleExists(t *testing.T, env *testEnv, id string) bool {
	t.Helper()
	var n int
	if err := env.db.Get(&n, `SELECT COUNT(*) FROM articles WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

// ゴミ箱のタブ: 執筆者は「元に戻す」で下書きに戻せる。「完全に削除」「ゴミ箱を空にする」は編集者・管理者だけが行え、
// 確認モーダル（data-confirm）で確かめてから送る。完全に削除すると添付資料のファイルも消える。
func TestTrashRestoreAndPurge(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := env.loggedIn(studentA)
	id, file := trashedArticle(t, env, writer, "ゴミ箱の記事")

	list := writer.get("/admin/articles?status=deleted")
	expectStatus(t, list, http.StatusOK)
	expectContains(t, list.Body, `id="trash-auto-purge-note"`, "ゴミ箱に入れた記事は30日後に自動で完全削除されます",
		`action="/admin/articles/`+id+`/restore"`, `id="confirm-modal"`)
	expectNotContains(t, list.Body, `action="/admin/articles/`+id+`/purge"`, `id="trash-empty-form"`)
	// ゴミ箱以外のタブには出さない。
	expectNotContains(t, writer.get("/admin/articles").Body, `id="trash-auto-purge-note"`)

	// 執筆者は完全に削除できない。
	if res := writer.postForm("/admin/articles/"+id+"/purge", url.Values{}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("writer purge: status %d, want 403", res.StatusCode)
	}
	if res := writer.postForm("/admin/articles/trash/empty", url.Values{}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("writer empty trash: status %d, want 403", res.StatusCode)
	}

	// 元に戻すと下書きになる。
	loc := expectRedirect(t, writer.postForm("/admin/articles/"+id+"/restore", url.Values{}), "/admin/articles?status=deleted")
	if !strings.Contains(loc, "trash=restored") {
		t.Errorf("restore redirect = %q", loc)
	}
	expectContains(t, writer.get(loc).Body, `id="trash-result-notice"`, "記事をゴミ箱から下書きに戻しました")
	if a := env.mustGetArticle(id); a.Status != "draft" {
		t.Fatalf("status after restore = %q, want draft", a.Status)
	}
	// ゴミ箱にない記事は戻せない・完全に削除できない（公開中の記事を誤って消さない）。
	expectStatus(t, writer.postForm("/admin/articles/"+id+"/restore", url.Values{}), http.StatusConflict)
	adm := env.loggedIn(admin)
	expectStatus(t, adm.postForm("/admin/articles/"+id+"/purge", url.Values{}), http.StatusConflict)
	if !articleExists(t, env, id) {
		t.Fatal("article outside the trash was deleted")
	}

	expectRedirect(t, writer.postForm("/admin/articles/"+id+"/delete", url.Values{}), "/admin/articles?status=deleted")
	list = adm.get("/admin/articles?status=deleted")
	expectContains(t, list.Body, `action="/admin/articles/`+id+`/purge"`, `data-confirm="「ゴミ箱の記事」を完全に削除します。`,
		`id="trash-empty-form"`, "ゴミ箱にあるすべての記事とページ（1件）")

	loc = expectRedirect(t, adm.postForm("/admin/articles/"+id+"/purge", url.Values{}), "/admin/articles?status=deleted")
	if !strings.Contains(loc, "trash=purged") {
		t.Errorf("purge redirect = %q", loc)
	}
	if articleExists(t, env, id) {
		t.Fatal("article still exists after purge")
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("attachment file after purge: %v, want removed", err)
	}
	expectStatus(t, adm.postForm("/admin/articles/"+id+"/purge", url.Values{}), http.StatusNotFound)
}

func TestTrashEmpty(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := env.loggedIn(studentA)
	a, fileA := trashedArticle(t, env, writer, "ゴミ1")
	b, fileB := trashedArticle(t, env, writer, "ゴミ2")
	keep := writer.createArticle("残す記事", "本文")

	adm := env.loggedIn(chief)
	loc := expectRedirect(t, adm.postForm("/admin/articles/trash/empty", url.Values{}), "/admin/articles?status=deleted")
	if !strings.Contains(loc, "trash=emptied") {
		t.Errorf("empty redirect = %q", loc)
	}
	for _, id := range []string{a, b} {
		if articleExists(t, env, id) {
			t.Errorf("article %s still exists", id)
		}
	}
	for _, f := range []string{fileA, fileB} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("attachment %s: %v, want removed", f, err)
		}
	}
	if !articleExists(t, env, keep) {
		t.Error("article outside the trash was deleted")
	}
	page := adm.get(loc)
	expectContains(t, page.Body, "ゴミ箱を空にしました", "ゴミ箱は空です")
	expectNotContains(t, page.Body, `id="trash-empty-form"`)
}

// スケジューラの自動削除: ゴミ箱に入れてから30日たった記事だけを消し、添付資料のファイルも消す。
func TestTrashAutoPurgeAfter30Days(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	if env.server.scheduler == nil {
		t.Fatal("scheduler is not running")
	}
	writer := env.loggedIn(studentA)
	old, oldFile := trashedArticle(t, env, writer, "古いゴミ")
	fresh, freshFile := trashedArticle(t, env, writer, "新しいゴミ")
	past := time.Now().UTC().Add(-31 * 24 * time.Hour)
	if _, err := env.db.Exec(`UPDATE articles SET updated_at = ? WHERE id = ?`, past, old); err != nil {
		t.Fatal(err)
	}

	res, err := env.server.scheduler.PurgeExpiredTrash(context.Background())
	if err != nil {
		t.Fatalf("PurgeExpiredTrash: %v", err)
	}
	if len(res.IDs) != 1 || res.IDs[0] != old {
		t.Fatalf("purged = %v, want [%s]", res.IDs, old)
	}
	if articleExists(t, env, old) {
		t.Error("expired trash article still exists")
	}
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Errorf("attachment of the purged article: %v, want removed", err)
	}
	if !articleExists(t, env, fresh) {
		t.Error("recent trash article was purged")
	}
	if _, err := os.Stat(freshFile); err != nil {
		t.Errorf("attachment of the kept article: %v", err)
	}
}

func TestArticleSaveAndWorkflowVersionConflictAndLastEditedBy(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := env.loggedIn(studentA)
	ed := env.loggedIn(chief)
	id := writer.createArticle("版管理の記事", "第1稿")

	initial := env.mustGetArticle(id)
	if initial.Version != 1 || initial.AuthorID != studentA.ID || initial.LastEditedBy != studentA.ID {
		t.Fatalf("initial = version:%d author:%q last_edited_by:%q", initial.Version, initial.AuthorID, initial.LastEditedBy)
	}

	// editData に Form.Version が設定されること。
	{
		req := httptest.NewRequest(http.MethodGet, "/admin/articles/"+id+"/edit", nil)
		rec := httptest.NewRecorder()
		c := env.server.echo.NewContext(req, rec)
		c.SetParamNames("id")
		c.SetParamValues(id)
		writerUser, _ := auth.GetUserByID(env.db, studentA.ID)
		auth.SetUser(c, writerUser)
		if err := env.server.handleArticleEdit(c); err != nil {
			t.Fatalf("handleArticleEdit: %v", err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("handleArticleEdit status = %d", rec.Code)
		}
	}
	expectStatus(t, writer.postAPI("/admin/articles/"+id+"/unlock", "", nil), http.StatusNoContent)

	// 編集者が base_version=1 で保存すると Version が 2 になり、AuthorID は維持され LastEditedBy が編集者に変わる。
	res := ed.postForm("/admin/articles/"+id, url.Values{
		"title": {"版管理の記事（改）"}, "category_id": {"1"}, "content_markdown": {"第2稿"},
		"action": {"draft"}, "base_version": {"1"},
	})
	expectRedirect(t, res, "/admin/articles/"+id+"/edit")
	afterSave := env.mustGetArticle(id)
	if afterSave.Version != 2 || afterSave.AuthorID != studentA.ID || afterSave.LastEditedBy != chief.ID {
		t.Fatalf("afterSave = version:%d author:%q last_edited_by:%q", afterSave.Version, afterSave.AuthorID, afterSave.LastEditedBy)
	}

	// 古い base_version や不正な base_version での保存は 409 Conflict になり、保存されない。
	for _, badVer := range []string{"1", "0", "abc"} {
		res = ed.postForm("/admin/articles/"+id, url.Values{
			"title": {"競合タイトル"}, "category_id": {"1"}, "content_markdown": {"競合本文"},
			"action": {"draft"}, "base_version": {badVer},
		})
		expectStatus(t, res, http.StatusConflict)
		if cur := env.mustGetArticle(id); cur.Title != "版管理の記事（改）" || cur.Version != 2 {
			t.Fatalf("stale base_version=%q modified article: %+v", badVer, cur)
		}
	}

	// 古い base_version での校閲申請も 409 Conflict。
	expectStatus(t, ed.submitReview(id, url.Values{"base_version": {"1"}}), http.StatusConflict)
	if cur := env.mustGetArticle(id); cur.Title != "版管理の記事（改）" || cur.Status != article.StatusDraft {
		t.Fatalf("article changed by stale submit: %+v", cur)
	}

	// 版の履歴の第1版を編集欄に反映して、正しい base_version=2 で保存すると、元の内容に戻って Version が上がる。
	expectRedirect(t, ed.postForm("/admin/articles/"+id, url.Values{
		"title": {"版管理の記事"}, "category_id": {"1"}, "content_markdown": {"初稿"},
		"action": {"draft"}, "base_version": {"2"}, "revision_from": {"1"},
	}), "/admin/articles/"+id+"/edit")
	afterRestore := env.mustGetArticle(id)
	if afterRestore.Version != 3 || afterRestore.Title != "版管理の記事" || afterRestore.AuthorID != studentA.ID || afterRestore.LastEditedBy != chief.ID {
		t.Fatalf("afterRestore = %+v", afterRestore)
	}
	if comments := env.revisionComments(id); len(comments) < 3 || comments[len(comments)-1] != "第1版をもとに保存" {
		t.Fatalf("revision comments = %q", comments)
	}
	expectStatus(t, ed.postAPI("/admin/articles/"+id+"/unlock", "", nil), http.StatusNoContent)

	// 正しい base_version=3 での校閲申請も成功し、LastEditedBy が申請者に更新され AuthorID は保たれる。
	expectRedirect(t, writer.submitReview(id, url.Values{"base_version": {"3"}}), "/admin/articles?status=review")
	afterSubmit := env.mustGetArticle(id)
	if afterSubmit.Version != 4 || afterSubmit.Status != article.StatusReview || afterSubmit.AuthorID != studentA.ID || afterSubmit.LastEditedBy != studentA.ID {
		t.Fatalf("afterSubmit = %+v", afterSubmit)
	}
}

func TestWebHandlersRespectPCCheckoutAndForceTakeover(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := env.loggedIn(studentA)
	id := writer.createArticle("チェックアウト記事", "第1版")
	expectRedirect(t, writer.postForm("/admin/articles/"+id, url.Values{
		"title": {"チェックアウト記事"}, "category_id": {"1"}, "content_markdown": {"第2版"}, "action": {"draft"},
	}), "/admin/articles/"+id+"/edit")
	expectStatus(t, writer.postAPI("/admin/articles/"+id+"/unlock", "", nil), http.StatusNoContent)

	ctx := context.Background()
	now := env.server.now().UTC()
	if err := env.server.articles.SetCheckout(ctx, id, "佐藤PC", "pc-1", now); err != nil {
		t.Fatal(err)
	}

	// GET /edit は 200 OK の閲覧専用表示になり、editData にチェックアウト情報と Version が渡り、Web ロックを獲得しない。
	origRenderer := env.server.echo.Renderer
	capRend := &captureRenderer{inner: origRenderer}
	env.server.echo.Renderer = capRend
	res := writer.get("/admin/articles/" + id + "/edit")
	env.server.echo.Renderer = origRenderer
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `data-read-only="true"`)
	if got := env.mustGetArticle(id).LockedBy; got != nil {
		t.Fatalf("checked out GET /edit acquired web lock: %v", *got)
	}
	p, ok := capRend.last.(page)
	if !ok {
		t.Fatalf("rendered data = %T, want page", capRend.last)
	}
	edData, ok := p.Data.(editData)
	if !ok {
		t.Fatalf("page.Data = %T, want editData", p.Data)
	}
	if !edData.CheckedOut || edData.CheckedOutBy != "佐藤PC" || edData.CheckedOutAt == "" || !edData.ReadOnly() || edData.Form.Version != env.mustGetArticle(id).Version {
		t.Fatalf("editData = checkedOut:%v by:%q at:%q readOnly:%v version:%d", edData.CheckedOut, edData.CheckedOutBy, edData.CheckedOutAt, edData.ReadOnly(), edData.Form.Version)
	}

	// force=1 が無ければ保存・削除・校閲申請のすべてが 409 Conflict。
	expectStatus(t, writer.postForm("/admin/articles/"+id, url.Values{
		"title": {"上書き"}, "category_id": {"1"}, "content_markdown": {"上書き本文"}, "action": {"draft"},
	}), http.StatusConflict)
	expectStatus(t, writer.postForm("/admin/articles/"+id+"/delete", nil), http.StatusConflict)
	expectStatus(t, writer.submitReview(id, nil), http.StatusConflict)
	if a := env.mustGetArticle(id); a.ContentMarkdown != "第2版" || a.Status != article.StatusDraft || !a.IsCheckedOut(env.server.now()) {
		t.Fatalf("article modified without force=1: %+v", a)
	}

	// 期限切れのチェックアウトはブロックせず通常通り編集・保存できる。
	if err := env.server.articles.SetCheckout(ctx, id, "期限切れPC", "pc-old", env.server.now().UTC().Add(-2*article.CheckoutTTL)); err != nil {
		t.Fatal(err)
	}
	expectRedirect(t, writer.postForm("/admin/articles/"+id, url.Values{
		"title": {"期限切れ後"}, "category_id": {"1"}, "content_markdown": {"期限切れ後本文"}, "action": {"draft"},
	}), "/admin/articles/"+id+"/edit")
	expectStatus(t, writer.postAPI("/admin/articles/"+id+"/unlock", "", nil), http.StatusNoContent)

	// 改めて有効なチェックアウトを設定する。ライターの force=1 は無視されて 409 のまま、編集者の force=1 で引き継げる。
	if err := env.server.articles.SetCheckout(ctx, id, "佐藤PC", "pc-1", env.server.now().UTC()); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, writer.postForm("/admin/articles/"+id, url.Values{
		"title": {"ライター引き継ぎ"}, "category_id": {"1"}, "content_markdown": {"ライター本文"}, "action": {"draft"}, "force": {"1"},
	}), http.StatusConflict)
	expectStatus(t, writer.submitReview(id, url.Values{"force": {"1"}}), http.StatusConflict)
	expectStatus(t, writer.postForm("/admin/articles/"+id+"/delete", url.Values{"force": {"1"}}), http.StatusConflict)
	if a := env.mustGetArticle(id); !a.IsCheckedOut(env.server.now()) || a.ContentMarkdown == "ライター本文" {
		t.Fatalf("writer force=1 modified checked-out article: %+v", a)
	}

	ed := env.loggedIn(chief)
	// 編集者の force=1 を付けた保存はチェックアウトを解除して保存する。
	expectRedirect(t, ed.postForm("/admin/articles/"+id, url.Values{
		"title": {"引き継ぎ保存"}, "category_id": {"1"}, "content_markdown": {"引き継ぎ本文"}, "action": {"draft"}, "force": {"1"},
	}), "/admin/articles/"+id+"/edit")
	if a := env.mustGetArticle(id); a.ContentMarkdown != "引き継ぎ本文" || a.CheckedOutBy != "" || a.CheckedOutAt != nil || a.CheckedOutClient != "" {
		t.Fatalf("save with force=1 did not clear checkout: %+v", a)
	}

	// 校閲申請でも編集者の force=1 でチェックアウトが解除される。
	if err := env.server.articles.SetCheckout(ctx, id, "佐藤PC", "pc-1", env.server.now().UTC()); err != nil {
		t.Fatal(err)
	}
	expectRedirect(t, ed.submitReview(id, url.Values{"force": {"1"}}), "/admin/articles?status=review")
	if a := env.mustGetArticle(id); a.Status != article.StatusReview || a.CheckedOutBy != "" || a.CheckedOutAt != nil {
		t.Fatalf("review submission with force=1 did not clear checkout: %+v", a)
	}

	// 削除でも編集者の force=1 でチェックアウトが解除される。
	if err := env.server.articles.SetCheckout(ctx, id, "佐藤PC", "pc-1", env.server.now().UTC()); err != nil {
		t.Fatal(err)
	}
	expectRedirect(t, ed.postForm("/admin/articles/"+id+"/delete", url.Values{"force": {"1"}}), "/admin/articles?status=deleted")
	if a := env.mustGetArticle(id); a.Status != article.StatusDeleted || a.CheckedOutBy != "" || a.CheckedOutAt != nil {
		t.Fatalf("delete with force=1 did not clear checkout: %+v", a)
	}
}

func TestWriterOwnershipEnforcedAcrossWebHandlers(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	a := env.loggedIn(studentA)
	b := env.loggedIn(studentB)
	ed := env.loggedIn(chief)
	adm := env.loggedIn(admin)

	draftID := a.createArticle("Aの下書き", "本文1")
	expectRedirect(t, a.postForm("/admin/articles/"+draftID, url.Values{
		"title": {"Aの下書き"}, "category_id": {"1"}, "content_markdown": {"本文2"}, "action": {"draft"},
	}), "/admin/articles/"+draftID+"/edit")
	// studentA がロックを保持中でも、他人の下書きに対する studentB の操作は 409 ではなく 403 になる。
	expectStatus(t, a.get("/admin/articles/"+draftID+"/edit"), http.StatusOK)

	reviewID := a.createArticle("Aの校閲待ち", "校閲本文1")
	expectRedirect(t, a.postForm("/admin/articles/"+reviewID, url.Values{
		"title": {"Aの校閲待ち"}, "category_id": {"1"}, "content_markdown": {"校閲本文2"}, "action": {"draft"},
	}), "/admin/articles/"+reviewID+"/edit")
	expectRedirect(t, a.submitReview(reviewID, nil), "/admin/articles?status=review")

	pubID := ed.createArticle("公開記事", "公開本文")
	expectRedirect(t, ed.postForm("/admin/articles/"+pubID, url.Values{
		"title": {"公開記事"}, "category_id": {"1"}, "content_markdown": {"公開本文2"}, "action": {"publish"},
	}), "/admin/articles/"+pubID+"/edit?flash=published")
	expectStatus(t, ed.postAPI("/admin/articles/"+pubID+"/unlock", "", nil), http.StatusNoContent)

	// ライター B は他人の下書き・校閲待ちに対して閲覧編集画面も含めてすべて 403。
	for _, targetID := range []string{draftID, reviewID} {
		expectStatus(t, b.get("/admin/articles/"+targetID+"/edit"), http.StatusForbidden)
		expectStatus(t, b.postForm("/admin/articles/"+targetID, url.Values{
			"title": {"乗っ取り"}, "category_id": {"1"}, "content_markdown": {"不正本文"}, "action": {"draft"},
		}), http.StatusForbidden)
		expectStatus(t, b.postForm("/admin/articles/"+targetID+"/delete", nil), http.StatusForbidden)
		expectStatus(t, b.postHX("/admin/articles/"+targetID+"/revisions/1/diff", nil), http.StatusForbidden)
		expectStatus(t, b.submitReview(targetID, nil), http.StatusForbidden)
	}
	if cur := env.mustGetArticle(reviewID); cur.LockedBy != nil {
		t.Fatalf("forbidden GET /edit on reviewID acquired lock: %v", *cur.LockedBy)
	}

	// 公開記事の GET /edit はライターでも閲覧専用（200 OK）で開く。保存・削除は 403、校閲申請は 409。版の差分は見られるが、
	// 「編集欄に反映」は出ない。
	pubEdit := b.get("/admin/articles/" + pubID + "/edit")
	expectStatus(t, pubEdit, http.StatusOK)
	expectContains(t, pubEdit.Body, `id="publisher-only-banner"`)
	expectStatus(t, b.postForm("/admin/articles/"+pubID, url.Values{
		"title": {"改変"}, "category_id": {"1"}, "content_markdown": {"改変本文"}, "action": {"draft"},
	}), http.StatusForbidden)
	expectStatus(t, b.postForm("/admin/articles/"+pubID+"/delete", nil), http.StatusForbidden)
	pubDiff := b.postHX("/admin/articles/"+pubID+"/revisions/1/diff", url.Values{"title": {"公開記事"}, "content_markdown": {"公開本文2"}})
	expectStatus(t, pubDiff, http.StatusOK)
	expectNotContains(t, pubDiff.Body, revisionApplyButton)
	expectStatus(t, b.submitReview(pubID, nil), http.StatusConflict)

	// 編集者・管理者は他人の下書き・校閲待ちも操作できる。
	expectStatus(t, a.postAPI("/admin/articles/"+draftID+"/unlock", "", nil), http.StatusNoContent)
	expectStatus(t, ed.get("/admin/articles/"+draftID+"/edit"), http.StatusOK)
	expectRedirect(t, ed.postForm("/admin/articles/"+draftID, url.Values{
		"title": {"編集長更新"}, "category_id": {"1"}, "content_markdown": {"編集長本文"}, "action": {"draft"},
	}), "/admin/articles/"+draftID+"/edit")
	expectStatus(t, ed.postAPI("/admin/articles/"+draftID+"/unlock", "", nil), http.StatusNoContent)
	expectStatus(t, adm.get("/admin/articles/"+reviewID+"/edit"), http.StatusOK)
	expectRedirect(t, adm.postForm("/admin/articles/"+reviewID+"/delete", nil), "/admin/articles?status=deleted")
}
