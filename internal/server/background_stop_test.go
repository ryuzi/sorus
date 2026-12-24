package server

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"sorus/internal/auth"
	"sorus/static"
)

// 裏の仕事（公開サーバーからの取り込み・一括同期）は、止めたあと（Shutdown・サイトの削除の前の StopBackground）に、ファイルにも DB にも
// 書かない。どの試験も、公開サーバーの応答を待たせて、仕事の途中で止める。

// stopWays は裏の仕事を止める2つの入口。
var stopWays = map[string]func(*Server, context.Context) error{"Shutdown": (*Server).Shutdown, "StopBackground": (*Server).StopBackground}

// holdRequests は match に合う公開サーバーへの要求を待たせる。待たせた要求は requests に入る。
func holdRequests(g *remoteGate, match func(path, action string) bool) (requests chan string, release func()) {
	requests = make(chan string, 1000)
	return requests, g.hold(func(path, action string) bool {
		if !match(path, action) {
			return false
		}
		requests <- action + " " + path
		return true
	})
}

// awaitRequests は n 件の要求が公開サーバーに届くまで待つ。
func awaitRequests(t *testing.T, requests <-chan string, n int) {
	t.Helper()
	for i := range n {
		select {
		case <-requests:
		case <-time.After(10 * time.Second):
			t.Fatalf("%d requests reached the public server, want %d", i, n)
		}
	}
}

// remoteJobsRunning は、裏の取り込みが動いているか、待ち行列に残っているか。
func remoteJobsRunning(s *Server) bool {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return s.WaitForMediaSync(ctx) != nil
}

// uploadedNames は PC の uploads/ のファイル（書きかけの一時ファイルを含む）の名前。
func uploadedNames(t *testing.T, e *testEnv) []string {
	t.Helper()
	entries, err := os.ReadDir(e.uploadDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// 止めると、動いている取り込みは公開サーバーの応答を待たずに終わり、待ち行列の取り込みは始まらない。止めたあとは新しく始めない。
// 取り消した取り込みは、失敗としてログに出さず、比べ終えたとも記録せず、次の起動（削除をやめたときは次の同期）でやり直す。
func TestStoppingCancelsRemoteImports(t *testing.T) {
	t.Parallel()
	for name, stop := range stopWays {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newRemoteEnv(t)
			gate := useRemoteGate(e, "root", auth.RoleAdmin)
			s := e.local.server
			logs := captureLogs(e.local)
			_, images := seedRemoteMedia(t, e, "写真1", "", "")
			_, more := seedRemoteMedia(t, e, "写真2", "", "")
			images = append(images, more...)

			// 画像の一覧を受け取り、ファイルの取得を待ち行列に入れる。続けて、設定と画像の一覧の取り込みも途中で待たせる。
			files, releaseFiles := holdRequests(gate, func(path, _ string) bool { return strings.HasPrefix(path, gate.mediaFiles) })
			res, err := s.SyncMediaFromRemote(t.Context())
			if err != nil || res.Files != len(images) || len(images) <= remoteMediaWorkers {
				t.Fatalf("media sync = %+v, %v; want %d queued files, more than %d workers", res, err, len(images), remoteMediaWorkers)
			}
			s.remoteSync.forgetPulls()
			pulls, releasePulls := holdRequests(gate, func(_, action string) bool {
				return action == SyncActionFetchSettings || action == SyncActionFetchMedia
			})
			s.startRemoteMediaPull()
			s.startSettingsPull()
			awaitRequests(t, files, remoteMediaWorkers)
			awaitRequests(t, pulls, 2)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := stop(s, ctx); err != nil {
				t.Fatalf("stopping waited for the public server: %v", err)
			}
			if remoteJobsRunning(s) {
				t.Fatal("remote imports are still running after stopping")
			}
			if n := len(files); n != 0 {
				t.Errorf("%d queued files were requested after stopping", n)
			}
			if names := uploadedNames(t, e.local); len(names) != 0 {
				t.Errorf("files after stopping = %v, want none", names)
			}
			if s.remoteSync.hasCompared(remoteJobSettingsPull) || s.remoteSync.hasCompared(remoteJobMediaPull) {
				t.Error("a cancelled import was recorded as compared")
			}
			if s.startSettingsPull() != nil || s.enqueueRemoteFiles(s.loadRemoteConfig(), "", []string{images[0].Name}) != 0 || remoteJobsRunning(s) {
				t.Error("an import started after stopping")
			}
			if out := logs.String(); out != "" {
				t.Errorf("cancelled imports were logged as failures:\n%s", out)
			}

			releaseFiles()
			releasePulls()
			if name == "Shutdown" {
				s = newTestServer(t, Config{DB: e.local.db, UploadDir: e.local.uploadDir, AttachmentDir: e.local.attachmentDir})
				e.local.server = s
			} else {
				s.ResumeBackground()
			}
			// 画面を開くと、間隔（remotePullInterval）を空けずに確かめ直し、受け取れなかったファイルも受け取る。
			s.checkRemote(t.Context())
			waitMedia(t, e)
			if !s.remoteSync.hasCompared(remoteJobSettingsPull) || !s.remoteSync.hasCompared(remoteJobMediaPull) {
				t.Error("the cancelled imports did not run again")
			}
			expectLocalUploads(t, e, images)
		})
	}
}

// 一括同期を止めると、送っている1件は送り終えて届いたと記録し（届いたか分からない記事を残さない）、次の記事へは進まない。
func TestStoppingBulkSyncFinishesTheCurrentArticle(t *testing.T) {
	t.Parallel()
	for name, stop := range stopWays {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newRemoteEnv(t)
			ids := []string{publishedArticle(t, e.local, "記事1", "bulk-1"), publishedArticle(t, e.local, "記事2", "bulk-2")}
			gate := useRemoteGate(e, "root", auth.RoleAdmin)
			s := e.local.server
			adm := e.local.loggedIn(admin)
			sending, release := holdRequests(gate, func(_, action string) bool { return action == SyncActionPublishArticle })
			expectStatus(t, adm.postJSON("/admin/remote/bulk-sync", nil, nil), http.StatusAccepted)
			awaitRequests(t, sending, 1)

			stopDuringRequest(t, s, stop, release)
			st := s.remoteBulk.snapshot()
			if st.Running || st.Outcome != remoteBulkStopped || st.Done != 1 || st.Articles != 1 || len(st.Failures) != 0 {
				t.Fatalf("bulk sync after stopping = %+v, want 1 of 2 articles sent and nothing failed", st)
			}
			if n := gate.callCount(SyncActionPublishArticle); n != 1 {
				t.Errorf("publish_article requests = %d, want 1", n)
			}
			sent := slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
				return e.remote.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, id) == 0
			})
			if len(sent) != 1 || e.local.mustGetArticle(sent[0]).RemoteFingerprint == "" {
				t.Errorf("articles on the public server = %v, want one, recorded as received on this PC", sent)
			}
			if dirty := s.remoteDirtyArticles(); len(dirty) != 0 {
				t.Errorf("unsent articles = %+v, want none", dirty)
			}
			if name == "Shutdown" {
				return
			}

			// 止めているあいだは始めない。削除をやめたら、もう一度押せば残りも送る。
			expectStatus(t, adm.postJSON("/admin/remote/bulk-sync", nil, nil), http.StatusAccepted)
			if st := waitRemoteBulk(t, adm); st.Outcome != remoteBulkStopped || st.Done != 0 || gate.callCount(SyncActionPublishArticle) != 1 {
				t.Errorf("bulk sync started while stopped: %+v", st)
			}
			s.ResumeBackground()
			expectStatus(t, adm.postJSON("/admin/remote/bulk-sync", nil, nil), http.StatusAccepted)
			if st := waitRemoteBulk(t, adm); st.Outcome != remoteBulkOK || st.Articles != 2 {
				t.Errorf("bulk sync after resuming = %+v, want both articles sent", st)
			}
		})
	}
}

// stopDuringRequest は、公開サーバーが要求に答える前に s を止め始め、止め始めたあとで release で答えさせて、止まるまで待つ。
func stopDuringRequest(t *testing.T, s *Server, stop func(*Server, context.Context) error, release func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- stop(s, ctx) }()
	waitForCond(t, "the server to start stopping", func() bool {
		s.bgMu.Lock()
		defer s.bgMu.Unlock()
		return s.shutDown || s.bgStopped
	})
	release()
	if err := <-stopped; err != nil {
		t.Fatalf("stop: %v", err)
	}
}

// フォトギャラリーの写真を送っている途中でも、送っている1回分を送り終えたら、次は送らない。
func TestStoppingBulkSyncBetweenGalleryRequests(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t)
	gate := useRemoteGate(e, "root", auth.RoleAdmin)
	s := e.local.server
	adm := e.local.loggedIn(admin)
	e.local.tagMedia(adm.mustUpload("gate.png", "正門", "").ID, "行事")
	if err := s.saveSiteStructure(t.Context(), SiteStructure{FrontSections: []FrontSection{{Type: FrontSectionGallery, Tag: "行事"}}}); err != nil {
		t.Fatal(err)
	}
	sending, release := holdRequests(gate, func(_, action string) bool { return action == SyncActionSyncMedia })
	expectStatus(t, adm.postJSON("/admin/remote/bulk-sync", nil, nil), http.StatusAccepted)
	awaitRequests(t, sending, 1)

	stopDuringRequest(t, s, (*Server).StopBackground, release)
	if st := s.remoteBulk.snapshot(); st.Running || st.Outcome != remoteBulkStopped || len(st.Failures) != 0 {
		t.Errorf("bulk sync after stopping = %+v, want it stopped without failures", st)
	}
	// 1回目は記録だけを尋ね、2回目に足りないファイルを送る。
	if n := gate.callCount(SyncActionSyncMedia); n != 1 {
		t.Errorf("sync_media requests = %d, want 1", n)
	}
}

// 公開サーバーの受付上限（429）が明けるのを待っているあいだは、何も送っていないので、すぐに止まる。
func TestStoppingBulkSyncWhileRateLimited(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t)
	publishedArticle(t, e.local, "記事1", "bulk-1")
	publishedArticle(t, e.local, "記事2", "bulk-2")
	proxy := newSyncProxy(t, e.remote)
	proxy.block = func(action string, _ int) (string, bool) { return "60", action == SyncActionPublishArticle }
	proxy.configureVia(e, "root", auth.RoleAdmin)
	s := e.local.server
	expectStatus(t, e.local.loggedIn(admin).postJSON("/admin/remote/bulk-sync", nil, nil), http.StatusAccepted)
	waitForCond(t, "the bulk sync to wait", func() bool { return s.remoteBulk.snapshot().Waiting == 60 })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.StopBackground(ctx); err != nil {
		t.Fatalf("stopping waited for the rate limit: %v", err)
	}
	if st := s.remoteBulk.snapshot(); st.Running || st.Outcome != remoteBulkStopped || st.Waiting != 0 {
		t.Errorf("bulk sync after stopping = %+v, want it stopped", st)
	}
	if n := proxy.count(SyncActionPublishArticle, ""); n != 1 {
		t.Errorf("publish_article requests = %d, want 1", n)
	}
}

// cancelledWhen は、when が true になったときから取り消されたことになる context。
type cancelledWhen struct {
	context.Context
	when func() bool
}

func (c cancelledWhen) Err() error {
	if c.when() {
		return context.Canceled
	}
	return c.Context.Err()
}

// 設定の取り込みが、確定する直前に取り消されたら、何も受け取らなかったことにする: 比べ終えたと記録せず、置いたテーマも戻す。
func TestCancelledSettingsPullRecordsNothing(t *testing.T) {
	t.Parallel()
	e, pcThemes, vpsThemes := newRemoteThemeEnv(t, false)
	writeTestTheme(t, vpsThemes, "paper", "ペーパー")
	if err := e.remote.server.themeCatalog().Reload(static.FS); err != nil {
		t.Fatal(err)
	}
	if err := upsertSetting(e.remote.db, "theme", "paper"); err != nil {
		t.Fatal(err)
	}
	s := e.local.server
	placed := false
	ctx := cancelledWhen{t.Context(), func() bool {
		if _, ok := s.themeCatalog().Get("paper"); ok {
			placed = true
		}
		return placed
	}}
	// テーマのファイルも頼む、1往復だけの取り込み。
	if err := s.pullSite(ctx, s.loadRemoteConfig(), []string{settingTheme}); !errors.Is(err, context.Canceled) || !placed {
		t.Fatalf("pull = %v (theme placed: %v), want it cancelled after placing the theme", err, placed)
	}
	if s.remoteSync.hasCompared(remoteJobSettingsPull) {
		t.Error("a cancelled pull was recorded as compared")
	}
	if got := s.getSetting("theme", ""); got == "paper" {
		t.Errorf("theme setting = %q after a cancelled pull", got)
	}
	if entries, err := os.ReadDir(pcThemes); err != nil || len(entries) != 0 {
		t.Errorf("themes folder after a cancelled pull = %v, %v; want it empty", entries, err)
	}

	if err := s.SyncSettingsFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := s.getSetting("theme", ""); got != "paper" || !s.remoteSync.hasCompared(remoteJobSettingsPull) {
		t.Errorf("theme setting = %q after the next pull, want paper", got)
	}
}
