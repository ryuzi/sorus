package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"sorus/internal/auth"
)

func TestPublishHeadlessSettingsSingleEntry(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{Desktop: true}, nil)
	c := env.loggedIn(admin)
	const entry = "/admin/publish?section=headless#headless-settings"
	for _, path := range []string{"/admin/publish", entry} {
		res := c.get(path)
		expectStatus(t, res, http.StatusOK)
		if n := strings.Count(res.Body, `id="headless-form"`); n != 1 {
			t.Fatalf("%s: got %d headless forms, want one", path, n)
		}
		settings := between(t, res.Body, `id="headless-settings"`, `id="publish-form"`)
		expectContains(t, settings, `href="/admin/settings/general#base_url"`, "基本設定で公開サイトURLを設定する")
		if path == entry {
			expectContains(t, settings, `<details id="headless" class="publish-manage" open>`)
		}
	}
	expectContains(t, c.get("/admin/settings").Body, `href="`+entry+`"`, "ほかのサイトやアプリで使う")
	for _, user := range []testUser{chief, studentA} {
		member := env.loggedIn(user)
		expectNotContains(t, member.get("/admin/settings").Body, "#headless-settings")
		expectStatus(t, member.get(entry), http.StatusForbidden)
	}
}

func TestHeadlessRemoteTabLinksToCommonSettings(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	c := env.local.loggedIn(admin)
	const entry = "/admin/publish?section=headless#headless-settings"
	remote := c.get("/admin/settings/remote")
	expectStatus(t, remote, http.StatusOK)
	expectContains(t, remote.Body, `href="`+entry+`"`)
	expectNotContains(t, remote.Body, `id="headless-form"`)
	shared := c.get(entry)
	expectStatus(t, shared, http.StatusOK)
	expectContains(t, shared.Body, `id="headless-form"`, `<details id="headless" class="publish-manage" open>`)
}

func TestDashboardAndPublishDeliverySummary(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{Desktop: true}, nil)
	c := env.loggedIn(admin)
	assertSummary := func(state string, want ...string) {
		t.Helper()
		for _, path := range []string{"/admin", "/admin/publish"} {
			res := c.get(path)
			expectStatus(t, res, http.StatusOK)
			summary := between(t, res.Body, `id="publish-summary"`, "</section>")
			expectContains(t, summary, append([]string{`data-publish-state="` + state + `"`}, want...)...)
		}
	}
	assertSummary("local", "このPCのみ", "読者には届いていません", "仕上がりを見る")
	step := between(t, c.get("/admin").Body, `data-onboarding-step="2"`, "</li>")
	expectContains(t, step, "あとで", `id="onboarding-destination"`)

	form := url.Values{"kind": {"folder"}, "folder_path": {t.TempDir()}, "folder_site_url": {testBaseURL}, "auto_reflect_on_publish": {"0"}}
	expectRedirect(t, c.postForm("/admin/publish", form), "/admin/publish")
	assertSummary("pending", "反映待ち", "自動反映オフ", "サイトに反映")

	if out := c.reflectAndWait(); !out.OK {
		t.Fatalf("initial reflect failed: %s", out.Error)
	}
	setReaderSite(t, env.server, testReaderSite)
	assertSummary("pending", "反映待ち")
	if err := env.server.saveLastOutcome(publishOutcome{OK: false, Message: "接続先に書き込めませんでした", FinishedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	st := env.server.publishState()
	st.mu.Lock()
	st.last = nil
	st.mu.Unlock()
	assertSummary("failed", "接続先に書き込めませんでした", "最後に成功した反映", "再送する")

	if out := c.reflectAndWait(); !out.OK {
		t.Fatalf("headless reflect failed: %s", out.Error)
	}
	assertSummary("external", "データ配信中", `href="`+testReaderSite+`"`, "読者のサイトを開く")
}
