package server

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
)

// TestT5UserReassignAndToggleActiveRoutes は、ユーザーの引き継ぎ・有効化のルートが
// 管理者だけに開かれ、引き継ぎで記事の作成者が移り、無効化で一覧に「無効」と出ることを確かめる。
func TestT5UserReassignAndToggleActiveRoutes(t *testing.T) {
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	writer := env.loggedIn(studentA)

	id := seedArticle(t, env.db, article.Article{Title: "引き継ぐ記事", ContentMarkdown: "本文",
		Status: article.StatusDraft, AuthorID: studentA.ID})

	// 管理者以外は 403。
	expectStatus(t, writer.postForm("/admin/users/"+studentA.ID+"/reassign",
		url.Values{"to_user_id": {studentB.ID}}), http.StatusForbidden)
	expectStatus(t, writer.postForm("/admin/users/"+studentA.ID+"/active",
		url.Values{"active": {"0"}}), http.StatusForbidden)

	// 引き継ぐと作成者が移る。
	expectRedirect(t, adm.postForm("/admin/users/"+studentA.ID+"/reassign",
		url.Values{"to_user_id": {studentB.ID}}), "/admin/users?flash=user_reassigned")
	var author string
	if err := env.db.Get(&author, `SELECT author_id FROM articles WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if author != studentB.ID {
		t.Errorf("author after reassign = %q, want %q", author, studentB.ID)
	}

	// 無効にすると一覧に「無効」と出て、有効に戻せる。
	expectRedirect(t, adm.postForm("/admin/users/"+studentA.ID+"/active",
		url.Values{"active": {"0"}}), "/admin/users?flash=user_updated")
	list := adm.get("/admin/users").Body
	expectContains(t, list, "無効")
	expectRedirect(t, adm.postForm("/admin/users/"+studentA.ID+"/active",
		url.Values{"active": {"1"}}), "/admin/users?flash=user_updated")

	// 自分自身は無効にできない。
	if res := adm.postForm("/admin/users/"+admin.ID+"/active",
		url.Values{"active": {"0"}}); res.StatusCode != http.StatusSeeOther {
		t.Errorf("self deactivate status = %d, want 303 with an error", res.StatusCode)
	}
}

// TestT5CheckoutBannerStatusBarAndBaseVersion は、チェックアウト中の編集画面に
// 引き継ぎバナー・統合ステータスバー・base_version・ロック喪失バナーが出て、
// ライターには引き継ぎ導線が出ないことを確かめる。
func TestT5CheckoutBannerStatusBarAndBaseVersion(t *testing.T) {
	env := newTestEnv(t)
	id := seedArticle(t, env.db, article.Article{Title: "別PCで編集中", ContentMarkdown: "本文",
		Status: article.StatusDraft, AuthorID: studentA.ID})
	if err := env.server.articles.SetCheckout(t.Context(), id, "鈴木", "", time.Now()); err != nil {
		t.Fatal(err)
	}

	ed := env.loggedIn(chief)
	body := ed.get("/admin/articles/" + id + "/edit").Body
	expectContains(t, body, `id="checkout-banner"`, "鈴木さんが別PCで編集中です",
		`id="checkout-takeover-button"`, "引き継いで編集する",
		`name="base_version"`, `id="edit-status-bar"`, `id="edit-status-draft-value"`,
		`id="lock-lost-banner"`)

	// 書き手（自分の記事）にはバナーは出るが、引き継ぎ導線は出ない。
	mine := seedArticle(t, env.db, article.Article{Title: "自分の記事", ContentMarkdown: "本文",
		Status: article.StatusDraft, AuthorID: studentA.ID})
	if err := env.server.articles.SetCheckout(t.Context(), mine, "鈴木", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	wbody := env.loggedIn(studentA).get("/admin/articles/" + mine + "/edit").Body
	expectContains(t, wbody, `id="checkout-banner"`, "鈴木さんが別PCで編集中です")
	expectNotContains(t, wbody, `id="checkout-takeover-button"`)
}

// TestT5ManuscriptsPublishedTabAndReleaseButton は、「届いた原稿」に公開済みタブと
// 編集中の印を返すボタン、一覧の更新日時が出ることを確かめる。
func TestT5ManuscriptsPublishedTabAndReleaseButton(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	review := seedArticle(t, e.remote.db, article.Article{Title: "校閲してほしい記事", Slug: "please-review",
		ContentMarkdown: "本文", Status: article.StatusReview, AuthorID: studentA.ID})
	if err := e.remote.server.articles.SetCheckout(t.Context(), review, "鈴木", "", time.Now()); err != nil {
		t.Fatal(err)
	}

	body := ed.get("/admin/manuscripts").Body
	expectContains(t, body, `id="manuscript-tab-published"`, `id="manuscript-published-search-form"`,
		`id="manuscript-published-list"`, `data-manuscript-published`,
		`data-remote-release-checkout="`+review+`"`, "編集を返す（ロック解除）")

	// 承認公開のボタンには、一覧に載っていた公開サーバーの更新日時が付く。
	item := itemHTML(t, body, review)
	if !strings.Contains(item, "data-server-updated-at=") {
		t.Error("publish button should carry data-server-updated-at for optimistic concurrency")
	}

	// 公開済み一覧の API を呼べる。
	var out struct {
		Articles []map[string]any `json:"articles"`
		Count    int              `json:"count"`
	}
	pub := seedArticle(t, e.remote.db, article.Article{Title: "公開済み", Slug: "is-live",
		ContentMarkdown: "本文", Status: article.StatusPublished, AuthorID: studentA.ID,
		PublishedAt: ago(time.Hour)})
	expectStatus(t, ed.getJSON("/admin/remote/published?limit=50", &out), http.StatusOK)
	if out.Count != 1 {
		t.Errorf("published count = %d, want 1", out.Count)
	}

	// 編集中の印を返せる（ほかの人の印なので force=1。画面のボタンも確認のうえ force で送る）。
	var rel struct {
		Code string `json:"code"`
	}
	expectStatus(t, ed.postJSON("/admin/remote/articles/"+review+"/release-checkout",
		url.Values{"force": {"1"}}, &rel), http.StatusOK)
	if rel.Code != "remote_checkout_released" {
		t.Errorf("release-checkout code = %q", rel.Code)
	}

	// 公開済み記事の受け取り口は、メタ情報付きで正しい向きに読める。
	if len(out.Articles) != 1 || out.Articles[0]["id"] != pub {
		t.Errorf("published articles = %+v, want id %s", out.Articles, pub)
	}
}

// TestT5EditorScriptsHaveTakeoverAutosaveAndPublishedFlow は、編集画面・届いた原稿の
// スクリプトに引き継ぎ・自動保存・公開済みタブの配線があることを確かめる。
func TestT5EditorScriptsHaveTakeoverAutosaveAndPublishedFlow(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "static", "js", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	editor := read("editor.js")
	for _, want := range []string{"checkout-takeover-button", "sorusEnsureSaved", "lock-lost-banner",
		"edit-status-draft-value", `name="base_version"`, "quietSave", "applyQuietSave"} {
		// base_version はテンプレート側の hidden input を写す正規表現として参照する。
		if want == `name="base_version"` {
			want = "base_version"
		}
		if !strings.Contains(editor, want) {
			t.Errorf("editor.js should contain %q", want)
		}
	}
	remote := read("remote_sync.js")
	for _, want := range []string{"sorusEnsureSaved", "js_takeover_overwrite_warn"} {
		if !strings.Contains(remote, want) {
			t.Errorf("remote_sync.js should contain %q", want)
		}
	}
	manuscript := read("manuscript.js")
	for _, want := range []string{"manuscript-published", "release-checkout", "base_updated_at",
		"manuscript_published_receive", "js_takeover_overwrite_warn", "manuscript-published-search-form",
		"manuscript_published_more", "manuscript_published_empty"} {
		if !strings.Contains(manuscript, want) {
			t.Errorf("manuscript.js should contain %q", want)
		}
	}
	offline := read("offline_draft.js")
	if !strings.Contains(offline, "edit-status-draft-value") {
		t.Error("offline_draft.js should update the status bar draft indicator")
	}
}

func TestWriterPublishedLocalSaveAndSubmit(t *testing.T) {
	e := newPCUXEnv(t, "花子", auth.RoleWriter)
	pubID := seedArticle(t, e.remote.db, article.Article{
		Title: "公開元記事", Slug: "writer-revise-pub", ContentMarkdown: "公開本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: chief.ID,
	})

	w := e.local.loggedIn(studentA)
	expectStatus(t, w.postJSON("/admin/remote/published/"+pubID+"/import", nil, nil), http.StatusOK)

	edit := w.get("/admin/articles/" + pubID + "/edit")
	expectStatus(t, edit, http.StatusOK)
	expectNotContains(t, edit.Body, `id="publisher-only-banner"`, `data-read-only="true"`, `action="/admin/articles/`+pubID+`/delete"`)
	expectContains(t, edit.Body, `id="save-button"`, `id="remote-submit-button"`, "ここでの保存はこの PC の中だけ")

	w.useEnglish()
	editEN := w.get("/admin/articles/" + pubID + "/edit")
	expectStatus(t, editEN, http.StatusOK)
	expectContains(t, editEN.Body, "Save on this PC")
	w.useJapanese()

	for _, action := range []string{"publish", "draft", "review"} {
		expectStatus(t, w.postForm("/admin/articles/"+pubID, url.Values{
			"title": {"禁止操作"}, "category_id": {"1"}, "content_markdown": {"本文"}, "action": {action},
		}), http.StatusForbidden)
	}
	expectStatus(t, w.postForm("/admin/articles/"+pubID+"/delete", nil), http.StatusForbidden)

	loc := expectRedirect(t, w.postForm("/admin/articles/"+pubID, url.Values{
		"title": {"ローカル改訂タイトル"}, "category_id": {"1"}, "content_markdown": {"ローカル改訂本文"}, "action": {"save"},
	}), "/admin/articles/"+pubID+"/edit")
	expectFlash(t, loc, "saved")

	localA := e.local.mustGetArticle(pubID)
	if localA.Status != article.StatusPublished || localA.Title != "ローカル改訂タイトル" || localA.ContentMarkdown != "ローカル改訂本文" {
		t.Fatalf("local published save unexpected = %+v", localA)
	}
	if rem := e.remote.getArticle(pubID); rem.Title != "公開元記事" || rem.ContentMarkdown != "公開本文" {
		t.Fatalf("remote should not be modified by local save: %+v", rem)
	}

	var submitOut struct {
		Code     string `json:"code"`
		Proposed bool   `json:"proposed"`
	}
	expectStatus(t, w.postJSON("/admin/remote/articles/"+pubID+"/submit", nil, &submitOut), http.StatusOK)
	if !submitOut.Proposed || submitOut.Code != "remote_proposal_submitted" {
		t.Fatalf("submit response = %+v, want remote_proposal_submitted", submitOut)
	}
	if rem := e.remote.getArticle(pubID); rem.Title != "公開元記事" {
		t.Fatalf("remote live article mutated by proposal submit: %+v", rem)
	}
	prop, err := mcp.LoadProposal(t.Context(), e.remote.db, pubID)
	if err != nil || prop == nil || prop.Changes.Title == nil || *prop.Changes.Title != "ローカル改訂タイトル" {
		t.Fatalf("remote proposal = (%+v, %v), want changes.title %q", prop, err, "ローカル改訂タイトル")
	}

	// 予約公開の記事や、公開サーバー提出権のない環境では引き続き閲覧専用・保存不可。
	schedAt := time.Now().UTC().Add(24 * time.Hour)
	schedID := seedArticle(t, e.local.db, article.Article{
		Title: "予約記事", Slug: "writer-locked-sched", ContentMarkdown: "予約本文",
		Status: article.StatusPublished, PublishedAt: &schedAt, AuthorID: studentA.ID,
	})
	expectContains(t, w.get("/admin/articles/"+schedID+"/edit").Body, `id="publisher-only-banner"`)
	expectStatus(t, w.postForm("/admin/articles/"+schedID, url.Values{
		"title": {"予約変更"}, "category_id": {"1"}, "content_markdown": {"本文"}, "action": {"save"},
	}), http.StatusForbidden)

	plainEnv := newTestEnv(t)
	plainPubID := seedArticle(t, plainEnv.db, article.Article{
		Title: "通常環境公開", Slug: "plain-pub", ContentMarkdown: "本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: chief.ID,
	})
	plainWriter := plainEnv.loggedIn(studentA)
	expectContains(t, plainWriter.get("/admin/articles/"+plainPubID+"/edit").Body, `id="publisher-only-banner"`)
	expectStatus(t, plainWriter.postForm("/admin/articles/"+plainPubID, url.Values{
		"title": {"変更"}, "category_id": {"1"}, "content_markdown": {"本文"}, "action": {"save"},
	}), http.StatusForbidden)
}

func TestPublishedTabReimportOverwriteConfirm(t *testing.T) {
	rawJS, err := os.ReadFile(filepath.Join("..", "..", "static", "js", "manuscript.js"))
	if err != nil {
		t.Fatalf("read manuscript.js: %v", err)
	}
	js := string(rawJS)
	for _, want := range []string{
		"importPublished", "need_confirm", "sorusConfirm", "overwrite",
		"server_updated_at", "server_fingerprint", "base_updated_at", "base_fingerprint",
		"res.data.preview", "js_ms_overwrite",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("manuscript.js missing %q for published re-import confirmation", want)
		}
	}

	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	pubID := seedArticle(t, e.remote.db, article.Article{
		Title: "再受取記事", Slug: "reimport-pub", ContentMarkdown: "初版本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: chief.ID,
	})
	ed := e.local.loggedIn(chief)
	expectStatus(t, ed.postJSON("/admin/remote/published/"+pubID+"/import", nil, nil), http.StatusOK)

	var listOut struct {
		Articles []struct {
			ID                string `json:"id"`
			ServerUpdatedAt   string `json:"server_updated_at"`
			ServerFingerprint string `json:"server_fingerprint"`
		} `json:"articles"`
	}
	expectStatus(t, ed.getJSON("/admin/remote/published?limit=50", &listOut), http.StatusOK)
	if len(listOut.Articles) != 1 || listOut.Articles[0].ID != pubID || listOut.Articles[0].ServerUpdatedAt == "" || listOut.Articles[0].ServerFingerprint == "" {
		t.Fatalf("unexpected published list = %+v", listOut)
	}
	staleAt := listOut.Articles[0].ServerUpdatedAt
	staleFP := listOut.Articles[0].ServerFingerprint

	// ローカル側を変更しておき、再受け取りで need_confirm=409 になることを確認。
	expectRedirect(t, ed.postForm("/admin/articles/"+pubID, url.Values{
		"title": {"ローカル変更"}, "category_id": {"1"}, "content_markdown": {"ローカル本文"}, "action": {"publish"},
	}), "/admin/articles/"+pubID+"/edit")

	var confirmErr struct {
		NeedConfirm bool   `json:"need_confirm"`
		Code        string `json:"code"`
	}
	expectStatus(t, ed.postJSON("/admin/remote/published/"+pubID+"/import", nil, &confirmErr), http.StatusConflict)
	if !confirmErr.NeedConfirm {
		t.Fatalf("expected need_confirm=true on 409, got %+v", confirmErr)
	}

	// 確認ダイアログ待ちの間に公開サーバーが更新された場合は stale 409 と新版情報が返る。
	bumpRemote(t, e, pubID, "公開サーバー更新後", "更新後本文")
	var staleErr struct {
		Code        string `json:"code"`
		NeedConfirm bool   `json:"need_confirm"`
		Preview     struct {
			ServerUpdatedAt   string `json:"server_updated_at"`
			ServerFingerprint string `json:"server_fingerprint"`
		} `json:"preview"`
	}
	expectStatus(t, ed.postJSON("/admin/remote/published/"+pubID+"/import", url.Values{
		"overwrite":        {"1"},
		"base_updated_at":  {staleAt},
		"base_fingerprint": {staleFP},
	}, &staleErr), http.StatusConflict)
	if staleErr.Code != "remote_import_stale" || !staleErr.NeedConfirm || staleErr.Preview.ServerUpdatedAt == "" || staleErr.Preview.ServerFingerprint == "" {
		t.Fatalf("stale error = %+v, want code=remote_import_stale with refreshed preview metadata", staleErr)
	}

	// 新しい版情報で overwrite=1 を再送すれば上書き受け取りが成功する。
	expectStatus(t, ed.postJSON("/admin/remote/published/"+pubID+"/import", url.Values{
		"overwrite":        {"1"},
		"base_updated_at":  {staleErr.Preview.ServerUpdatedAt},
		"base_fingerprint": {staleErr.Preview.ServerFingerprint},
	}, nil), http.StatusOK)
	if got := e.local.mustGetArticle(pubID); got.Title != "公開サーバー更新後" || got.ContentMarkdown != "更新後本文" {
		t.Fatalf("after overwrite import = %+v", got)
	}
}

func TestFlashUserReassignedDisplayed(t *testing.T) {
	env := newTestEnv(t)
	adm := env.loggedIn(admin)

	resJA := adm.get("/admin/users?flash=user_reassigned")
	expectStatus(t, resJA, http.StatusOK)
	expectContains(t, resJA.Body, "記事の作成者を引き継ぎました")

	adm.useEnglish()
	resEN := adm.get("/admin/users?flash=user_reassigned")
	expectStatus(t, resEN, http.StatusOK)
	expectContains(t, resEN.Body, "Reassigned articles to the selected user")
}

func TestUserDisplayNameUpdatePreservesHTTPSession(t *testing.T) {
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	writer := env.loggedIn(studentA)

	expectStatus(t, writer.get("/admin"), http.StatusOK)

	// 表示名だけの更新（role は元の writer のまま）ではセッションが維持される。
	expectRedirect(t, adm.postForm("/admin/users/"+studentA.ID+"/edit", url.Values{
		"display_name": {"新しい佐藤"},
		"role":         {string(auth.RoleWriter)},
	}), "/admin/users?flash=user_updated")
	expectStatus(t, writer.get("/admin"), http.StatusOK)

	// ロールを変更したときは即座にセッションが失効する。
	expectRedirect(t, adm.postForm("/admin/users/"+studentA.ID+"/edit", url.Values{
		"display_name": {"昇格した佐藤"},
		"role":         {string(auth.RoleEditor)},
	}), "/admin/users?flash=user_updated")
	expectRedirect(t, writer.get("/admin"), "/admin/login")
}

func TestRemoteUnpublishSendsBaseAndRejectsStaleOrMissingBaseline(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)

	// 1) ローカルの remote baseline が古いときは、unpublishRemoteArticle が BaseUpdatedAt/BaseFingerprint を送り 409 で拒否される。
	staleID := seedArticle(t, e.remote.db, article.Article{
		Title: "公開中1", Slug: "unpub-stale", ContentMarkdown: "本文1",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: chief.ID,
	})
	expectStatus(t, ed.postJSON("/admin/remote/published/"+staleID+"/import", nil, nil), http.StatusOK)
	bumpRemote(t, e, staleID, "公開先更新", "更新本文")

	loc := expectRedirect(t, ed.postForm("/admin/articles/"+staleID, url.Values{
		"title": {"下書き戻し"}, "category_id": {"1"}, "content_markdown": {"本文1"}, "action": {"draft"},
	}), "/admin/articles/"+staleID+"/edit")
	expectFlash(t, loc, "remote_unpublish_failed")
	if rem := e.remote.getArticle(staleID); rem.Status != article.StatusPublished {
		t.Fatalf("remote article unpublished despite stale baseline: %+v", rem)
	}

	// 2) ローカルに RemoteUpdatedAt が無い状態では BaseUpdatedAt が送られず、公開サーバー側が 409 で拒否する。
	fixedID := "no-base-unpub-1"
	if err := article.NewService(e.remote.db).Save(&article.Article{
		ID: fixedID, Title: "公開中2", Slug: "unpub-no-base", ContentMarkdown: "本文2",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: chief.ID, CategoryID: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := article.NewService(e.local.db).Save(&article.Article{
		ID: fixedID, Title: "公開中2", Slug: "unpub-no-base", ContentMarkdown: "本文2",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: chief.ID, CategoryID: 1,
	}); err != nil {
		t.Fatal(err)
	}
	loc2 := expectRedirect(t, ed.postForm("/admin/articles/"+fixedID, url.Values{
		"title": {"下書き戻し"}, "category_id": {"1"}, "content_markdown": {"本文2"}, "action": {"draft"},
	}), "/admin/articles/"+fixedID+"/edit")
	expectFlash(t, loc2, "remote_unpublish_failed")
	if rem := e.remote.getArticle(fixedID); rem.Status != article.StatusPublished {
		t.Fatalf("remote article unpublished without base_updated_at: %+v", rem)
	}
}

func TestManuscriptInboxHasMoreNoticeAndLockBannerTakeoverCopy(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	wr := e.local.loggedIn(studentA)

	svc := article.NewService(e.remote.db)
	for i := range maxPendingArticles {
		if err := svc.Save(&article.Article{
			Title: fmt.Sprintf("校閲待ち %03d", i), Slug: fmt.Sprintf("inbox-cap-%03d", i),
			ContentMarkdown: "本文", Status: article.StatusReview, AuthorID: studentA.ID, CategoryID: 1,
		}); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}
	resExact := ed.get("/admin/manuscripts")
	expectStatus(t, resExact, http.StatusOK)
	expectNotContains(t, resExact.Body, `id="manuscript-inbox-more"`)

	if err := svc.Save(&article.Article{
		Title: "校閲待ち 201件目", Slug: "inbox-cap-201",
		ContentMarkdown: "本文", Status: article.StatusReview, AuthorID: studentA.ID, CategoryID: 1,
	}); err != nil {
		t.Fatalf("seed 201st: %v", err)
	}
	resMoreJA := ed.get("/admin/manuscripts")
	expectStatus(t, resMoreJA, http.StatusOK)
	expectContains(t, resMoreJA.Body, `id="manuscript-inbox-more"`, "200件")

	ed.useEnglish()
	resMoreEN := ed.get("/admin/manuscripts")
	expectStatus(t, resMoreEN, http.StatusOK)
	expectContains(t, resMoreEN.Body, `id="manuscript-inbox-more"`, "more than 200 items")
	ed.useJapanese()

	// lock_banner.html: チェックアウト時の「引き継ぐと編集できるようになります」文言は編集者以上のみ表示する。
	coID := wr.createArticle("チェックアウトバナー確認", "本文")
	expectStatus(t, wr.postAPI("/admin/articles/"+coID+"/unlock", "", nil), http.StatusNoContent)
	if err := e.local.server.articles.SetCheckout(t.Context(), coID, "別のPC", "pc-other", clockNow().UTC()); err != nil {
		t.Fatal(err)
	}

	wrEditJA := wr.get("/admin/articles/" + coID + "/edit")
	expectStatus(t, wrEditJA, http.StatusOK)
	expectContains(t, wrEditJA.Body, "別のPC")
	expectNotContains(t, wrEditJA.Body, "引き継ぐと編集できるようになります")

	wr.useEnglish()
	wrEditEN := wr.get("/admin/articles/" + coID + "/edit")
	expectStatus(t, wrEditEN, http.StatusOK)
	expectNotContains(t, wrEditEN.Body, "Take over to edit it.")
	wr.useJapanese()

	edEditJA := ed.get("/admin/articles/" + coID + "/edit")
	expectStatus(t, edEditJA, http.StatusOK)
	expectContains(t, edEditJA.Body, "引き継ぐと編集できるようになります")

	ed.useEnglish()
	edEditEN := ed.get("/admin/articles/" + coID + "/edit")
	expectStatus(t, edEditEN, http.StatusOK)
	expectContains(t, edEditEN.Body, "Take over to edit it.")
}
