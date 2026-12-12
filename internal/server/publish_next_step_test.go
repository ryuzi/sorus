package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// 公開は2段階（記事を「公開する」→「サイトに反映」）。公開先がまだ無いまま記事を公開した直後は、記事の編集画面に次に
// すること（公開先を設定して「サイトに反映」を押す）を、消えるトーストとは別に残す。公開先の画面は管理者だけが開けるため、
// 管理者には画面へのリンクを、ほかの人には管理者に頼むよう伝える。
func TestPublishWithoutDestinationShowsNextStepInEditor(t *testing.T) {
	t.Parallel()
	t.Run("admin", func(t *testing.T) {
		t.Parallel()
		env, _ := newDesktopEnv(t)
		c := env.completeSetup()
		loc := expectRedirect(t, c.postForm("/admin/articles/new", articleFormFor("公開先なし", "no-target", "publish")), "/admin/articles/")
		expectFlash(t, loc, flashPublishedNoTarget)
		body := c.get(loc).Body
		expectContains(t, body, `id="publish-next-step"`, "次は「公開先」を設定します",
			"まだインターネットには出ていません", "「サイトに反映」を押す",
			`<a id="publish-next-step-link" href="/admin/publish"`,
			"記事を公開しました。読者に届けるには、次に「公開先」を設定してください")
		expectNotContainsAny(t, "admin next step", body, `id="publish-next-step-ask-admin"`)
		expectStatus(t, c.get("/admin/publish"), http.StatusOK)

		// ふだん開いた編集画面には出さない。
		id := editPathPattern.FindStringSubmatch(loc)[1]
		expectNotContainsAny(t, "plain edit page", c.get("/admin/articles/"+id+"/edit").Body, `id="publish-next-step"`)
	})
	t.Run("editor", func(t *testing.T) {
		t.Parallel()
		env := newTestEnv(t)
		ed := env.loggedIn(chief)
		loc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("編集者の記事", "editor-post", "publish")), "/admin/articles/")
		id := editPathPattern.FindStringSubmatch(loc)[1]
		body := ed.get("/admin/articles/" + id + "/edit?flash=" + flashPublishedNoTarget).Body
		expectContains(t, body, `id="publish-next-step"`, `id="publish-next-step-ask-admin"`, "管理者に設定を頼んでください")
		expectNotContainsAny(t, "editor next step", body, `id="publish-next-step-link"`)
	})
}

// 初めて公開先を保存したときは、最後の一歩（サイトに反映）を通知と画面（反映の状態の欄）の両方で示す。一度でも反映したあとや、2回目からの保存は
// いつもどおり。記事公開時の自動反映を切っていれば、次からも自分で押すよう伝える。
func TestPublishFirstDestinationGuidesToUpdateSite(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	c := env.loggedIn(admin)
	page := func(path string) string {
		t.Helper()
		res := c.get(path)
		expectStatus(t, res, http.StatusOK)
		return res.Body
	}
	const notice = `id="publish-first-reflect"`
	expectNotContainsAny(t, "no destination", page("/admin/publish"), notice)

	form := url.Values{"kind": {"folder"}, "folder_path": {t.TempDir()}, "folder_site_url": {testBaseURL}}
	loc := expectRedirect(t, c.postForm("/admin/publish", form), "/admin/publish")
	if loc != "/admin/publish?flash=publish_saved_first" {
		t.Fatalf("Location after the first save = %q, want /admin/publish?flash=publish_saved_first", loc)
	}
	body := page(loc)
	expectContains(t, body, notice, "あと一歩です。「サイトに反映」を押してください", "次からは、記事を公開するたびに自動で反映されます。",
		`data-flash-key="publish_saved_first"`, "公開先を保存しました。最後に「サイトに反映」を押すと、サイトが公開されます")
	// 案内は「サイトに反映」のボタンの下の反映の状態の欄（#publish-status）に出し、反映を始めると reflect.js が進み具合と
	// 結果に描き替える。
	_, status, ok := strings.Cut(body, `<div id="publish-status"`)
	if !ok {
		t.Fatalf("publish page has no #publish-status:\n%s", body)
	}
	if b := strings.Index(body, `id="publish-reflect-button"`); b < 0 || b > strings.Index(body, `<div id="publish-status"`) {
		t.Errorf("the Update site button (%d) must come before the status area", b)
	}
	status, _, _ = strings.Cut(status, "</section>")
	expectContains(t, status, notice)

	form.Set("auto_reflect_on_publish", "0")
	if loc := expectRedirect(t, c.postForm("/admin/publish", form), "/admin/publish"); loc != "/admin/publish?flash=publish_saved" {
		t.Errorf("Location after saving again = %q, want /admin/publish?flash=publish_saved", loc)
	}
	expectContains(t, page("/admin/publish"), notice, "次からも、記事を公開したらここで「サイトに反映」を押してください。")

	if err := env.server.saveLastOutcome(publishOutcome{OK: true, FinishedAt: time.Now(), Message: "サイトに反映しました"}); err != nil {
		t.Fatal(err)
	}
	expectNotContainsAny(t, "after a reflect", page("/admin/publish"), notice)
}

// 公開サーバーを使っているあいだ（静的サイトは待機中）は静的サイトへ反映しないため、初めて静的サイトの公開先を保存しても
// 「サイトに反映」を促さない。
func TestPublishFirstDestinationWhileRemoteActiveDoesNotGuideToReflect(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	if err := env.server.saveRemoteConfig(remoteConfig{URL: "https://media.example.jp/api/sync", Token: "configured-token"}); err != nil {
		t.Fatal(err)
	}
	c := env.loggedIn(admin)
	loc := expectRedirect(t, c.postForm("/admin/publish", url.Values{
		"kind": {"folder"}, "folder_path": {t.TempDir()}, "folder_site_url": {testBaseURL},
	}), "/admin/publish")
	if loc != "/admin/publish?view=static&flash=publish_saved" {
		t.Fatalf("Location = %q, want /admin/publish?view=static&flash=publish_saved", loc)
	}
	body := c.get(loc).Body
	expectContains(t, body, `id="publish-reflect-standby"`)
	expectNotContainsAny(t, "remote active", body, `id="publish-first-reflect"`)
}
