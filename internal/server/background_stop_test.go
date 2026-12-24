package server

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"sorus/internal/auth"
)

// 裏の仕事（公開サーバーからの取り込み）は、止めたあと（Shutdown・サイトの削除の前の StopBackground）に、ファイルにも DB にも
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
