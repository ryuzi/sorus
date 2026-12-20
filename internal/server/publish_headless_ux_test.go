package server

import (
	"context"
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
	const entry = "/admin/publish/headless"
	res := c.get("/admin/publish")
	expectStatus(t, res, http.StatusOK)
	tabs := between(t, res.Body, `id="publish-method-tabs"`, "</nav>")
	expectNotContains(t, tabs, entry)
	expectContains(t, res.Body, `id="headless-entry" href="`+entry+`"`)
	expectNotContains(t, res.Body, `id="headless-form"`)

	res = c.get("/admin/publish?section=headless")
	if got := expectRedirect(t, res, entry); got != entry {
		t.Errorf("legacy link redirects to %q, want %q", got, entry)
	}
	res = c.get(entry)
	expectStatus(t, res, http.StatusOK)
	if n := strings.Count(res.Body, `id="headless-form"`); n != 1 {
		t.Fatalf("got %d headless forms, want one", n)
	}
	expectContains(t, res.Body, `id="headless-back" href="/admin/publish"`, `id="headless-data"`, `id="headless-external"`,
		"いつでも利用可能", "オフ（SORUS で表示中）", `href="/admin/settings/general#base_url"`,
		"基本設定で公開サイトURLを設定する", `id="headless-preview-url"`)
	expectNotContains(t, res.Body, `id="publish-form"`, `id="publish-method-tabs"`)
	nav := between(t, res.Body, `id="nav-publish"`, "</a>")
	expectContains(t, nav, `aria-current="page"`)
	settingsNav := between(t, res.Body, `<nav class="admin-settings-sidebar`, "</nav>")
	publishLink := between(t, settingsNav, `href="/admin/publish"`, "</a>")
	expectContains(t, publishLink, `aria-current="page"`)

	expectContains(t, c.get("/admin/settings").Body, `href="`+entry+`"`, "ほかのサイトやアプリで使う")
	for _, user := range []testUser{chief, studentA} {
		member := env.loggedIn(user)
		expectNotContains(t, member.get("/admin/settings").Body, entry)
		expectStatus(t, member.get(entry), http.StatusForbidden)
	}
}

func TestHeadlessRemoteTabLinksToCommonSettings(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	c := env.local.loggedIn(admin)
	const entry = "/admin/publish/headless"
	shared := c.get(entry)
	expectStatus(t, shared, http.StatusOK)
	expectContains(t, shared.Body, `id="headless-back" href="/admin/settings/remote"`, `id="headless-form"`,
		`id="headless-data"`, `id="headless-external"`)
	expectNotContains(t, shared.Body, `id="publish-form"`)

	const saved = entry + "?flash=headless_saved"
	res := c.postForm(entry, url.Values{"external_site_url": {testReaderSite}})
	if got := expectRedirect(t, res, saved); got != saved {
		t.Errorf("save redirects to %q, want %q", got, saved)
	}
	bad := c.postForm(entry, url.Values{"external_site_url": {"https://example.com/?query=1"}})
	expectStatus(t, bad, http.StatusUnprocessableEntity)
	expectContains(t, bad.Body, `id="headless-back" href="/admin/settings/remote"`, `id="headless-errors"`, `value="https://example.com/?query=1"`)
	expectNotContains(t, bad.Body, `id="publish-form"`)

	var card string
	for _, path := range []string{"/admin/settings/remote", "/admin/publish?view=static"} {
		res := c.get(path)
		expectStatus(t, res, http.StatusOK)
		markup := between(t, res.Body, `id="headless-entry"`, "</a>")
		expectContains(t, markup, `href="`+entry+`"`, "外部サイトで表示中")
		expectNotContains(t, res.Body, `id="headless-form"`)
		if card != "" && card != markup {
			t.Errorf("headless entry markup differs on %s", path)
		}
		card = markup
	}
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

// TestPublishSummaryAllStates は publishSummary が返す全ての状態（live・local・external・remote・remote_pending・
// running・failed・pending・folder・published・unknown）を、状態ごとに独立したサーバーで確かめる。
// 公開サーバーへの未反映は基本設定（general）だけでなくテーマ・サイト構成・メディアのどれでも remote_pending になる。
func TestPublishSummaryAllStates(t *testing.T) {
	t.Parallel()
	setRemoteDirty := func(t *testing.T, s *Server, kinds ...string) {
		t.Helper()
		s.remoteDirtyMu.Lock()
		defer s.remoteDirtyMu.Unlock()
		if err := s.saveRemoteDirtyLocked(kinds); err != nil {
			t.Fatal(err)
		}
	}
	// reflected は、いま反映が済んで未反映の変更が無い状態にする（最後の反映の開始を未来にし、マニフェストを置く）。
	reflected := func(t *testing.T, s *Server, cfg publishConfig) {
		t.Helper()
		if err := s.savePublishConfig(cfg); err != nil {
			t.Fatal(err)
		}
		if err := upsertSetting(s.db, publishSettingManifestPrefix+cfg.destinationID(), `{"index.html":"x"}`); err != nil {
			t.Fatal(err)
		}
		if err := s.saveReflectSucceeded(time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	ok := &publishOutcome{OK: true, FinishedAt: time.Now()}
	netlify := publishConfig{Kind: publishKindNetlify, Netlify: publishNetlifyConfig{SiteID: "site-1"}}
	folder := publishConfig{Kind: publishKindFolder, Folder: publishFolderConfig{Path: t.TempDir()}}

	cases := []struct {
		name    string
		desktop bool
		method  string
		status  publishStatus
		ctx     func() context.Context
		setup   func(t *testing.T, s *Server)
		want    string
	}{
		{name: "live", method: "", want: "live"},
		{name: "local", desktop: true, method: "", want: "local"},
		{name: "external", method: "", setup: func(t *testing.T, s *Server) { setReaderSite(t, s, testReaderSite) }, want: "external"},
		{name: "remote", method: publishMethodRemote, want: "remote"},
		{name: "remote with reader site", method: publishMethodRemote, setup: func(t *testing.T, s *Server) { setReaderSite(t, s, testReaderSite) }, want: "external"},
		{name: "remote_pending general", method: publishMethodRemote, setup: func(t *testing.T, s *Server) { setRemoteDirty(t, s, remoteDirtyGeneral) }, want: "remote_pending"},
		{name: "remote_pending theme", method: publishMethodRemote, setup: func(t *testing.T, s *Server) { setRemoteDirty(t, s, remoteDirtyTheme) }, want: "remote_pending"},
		{name: "remote_pending structure", method: publishMethodRemote, setup: func(t *testing.T, s *Server) { setRemoteDirty(t, s, remoteDirtyStructure) }, want: "remote_pending"},
		{name: "remote_pending media", method: publishMethodRemote, setup: func(t *testing.T, s *Server) { setRemoteDirty(t, s, remoteDirtyMedia) }, want: "remote_pending"},
		{name: "remote_pending beats reader site", method: publishMethodRemote, setup: func(t *testing.T, s *Server) {
			setReaderSite(t, s, testReaderSite)
			setRemoteDirty(t, s, remoteDirtyTheme)
		}, want: "remote_pending"},
		{name: "running", method: publishMethodStatic, status: publishStatus{Running: true}, want: "running"},
		{name: "failed", method: publishMethodStatic, status: publishStatus{Last: &publishOutcome{OK: false, Message: "失敗"}}, want: "failed"},
		{name: "pending never reflected", method: publishMethodStatic, want: "pending"},
		{name: "folder", method: publishMethodStatic, status: publishStatus{Last: ok}, setup: func(t *testing.T, s *Server) { reflected(t, s, folder) }, want: "folder"},
		{name: "published", method: publishMethodStatic, status: publishStatus{Last: ok}, setup: func(t *testing.T, s *Server) { reflected(t, s, netlify) }, want: "published"},
		{name: "external after reflect", method: publishMethodStatic, status: publishStatus{Last: ok}, setup: func(t *testing.T, s *Server) {
			reflected(t, s, netlify)
			setReaderSite(t, s, testReaderSite)
			// データ配信（読者のサイトが別）の反映は index.html を持たない。
			if err := upsertSetting(s.db, publishSettingManifestPrefix+netlify.destinationID(), `{"data.json":"x"}`); err != nil {
				t.Fatal(err)
			}
		}, want: "external"},
		{name: "unknown", method: publishMethodStatic, status: publishStatus{Last: ok}, ctx: func() context.Context {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx
		}, want: "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newTestEnvWith(t, Config{Desktop: tc.desktop}, nil)
			if tc.setup != nil {
				tc.setup(t, env.server)
			}
			ctx := context.Background()
			if tc.ctx != nil {
				ctx = tc.ctx()
			}
			got := env.server.publishSummary(ctx, tc.method, tc.status)
			if got.State != tc.want {
				t.Fatalf("publishSummary state = %q, want %q", got.State, tc.want)
			}
		})
	}
}
