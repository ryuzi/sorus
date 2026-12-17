package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
	"sorus/internal/scheduler"
)

// authUser は試験の利用者 u を、同期の操作に渡す利用者にする。
func authUser(u testUser) *auth.User {
	return &auth.User{ID: u.ID, Username: u.Username, DisplayName: u.DisplayName, Role: u.Role, IsActive: true}
}

// writeRemoteImages は公開サーバーの uploads/ に w×h の画像（4サイズ）を置き、そのファイルを返す。
func writeRemoteImages(t *testing.T, e *remoteEnv, w, h int) []SyncImage {
	t.Helper()
	images := localImages(t, w, h)
	for _, img := range images {
		e.remote.writeUpload(img.Name, string(img.Data))
	}
	return images
}

// expectLocalUploads は PC の uploads/ に images がすべてあることを確かめる。
func expectLocalUploads(t *testing.T, e *remoteEnv, images []SyncImage) {
	t.Helper()
	for _, img := range images {
		if _, err := os.Stat(filepath.Join(e.local.uploadDir, img.Name)); err != nil {
			t.Errorf("image %s was not saved on the PC: %v", img.Name, err)
		}
	}
}

// waitMedia は PC のバックグラウンドの画像の取得が終わるまで待つ。
func waitMedia(t *testing.T, e *remoteEnv) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := e.local.server.WaitForMediaSync(ctx); err != nil {
		t.Fatalf("WaitForMediaSync: %v", err)
	}
}

// remoteFingerprint は公開サーバーの記事 id の同期する項目の印。
func remoteFingerprint(t *testing.T, e *remoteEnv, id string) string {
	t.Helper()
	p, err := storedSyncArticle(t.Context(), e.remote.db, id)
	if err != nil {
		t.Fatal(err)
	}
	return p.fingerprint()
}

// remoteAuthor は PC に設定した招待の、公開サーバーでの執筆者 ID（同期ユーザー）。
func remoteAuthor(t *testing.T, e *remoteEnv) string {
	t.Helper()
	id, err := e.remote.server.syncUser(t.Context(), e.remote.claimsOf(e.local.server.loadRemoteConfig().Token))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// 公開サーバーの公開済み記事・固定ページは、50件ずつ全件を読んでこの PC に写し、画像はバックグラウンドで取得する。足りない
// カテゴリーは作り、親ページは子より先に写す。変わっていない記事は何もしない。この PC に送っていない変更がある・送れていない
// 操作が残っている・開いている記事は、公開サーバーで変わっても置き換えない。
func TestRemoteSyncEnginePublishedSyncAndImages(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	s := e.local.server
	ctx := t.Context()
	user := authUser(studentA)

	world := seedCategory(t, e.remote.db, "海外ニュース", "world", "")
	body := writeRemoteImages(t, e, 320, 200)
	featured := writeRemoteImages(t, e, 300, 180)
	withImage := seedArticle(t, e.remote.db, article.Article{Title: "画像付きの記事", Slug: "with-image",
		ContentMarkdown: "![写真](/uploads/" + body[1].Name + ")", FeaturedImage: "/uploads/" + featured[0].Name,
		Status: article.StatusPublished, PublishedAt: ago(3 * time.Hour), CategoryID: world, AuthorID: chief.ID})
	// 子ページを親より新しくし、一覧（公開日時の新しい順）で親より先に来るようにする。
	parent := seedArticle(t, e.remote.db, article.Article{Title: "会社案内", Slug: "about", ContentMarkdown: "案内",
		Kind: article.KindPage, Status: article.StatusPublished, PublishedAt: ago(5 * time.Hour)})
	child := seedArticle(t, e.remote.db, article.Article{Title: "沿革", Slug: "history", ContentMarkdown: "沿革",
		Kind: article.KindPage, ParentID: parent, Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	var bulk []string
	for i := range 52 {
		bulk = append(bulk, seedArticle(t, e.remote.db, article.Article{Title: fmt.Sprintf("公開記事 %02d", i),
			Slug: fmt.Sprintf("bulk-%02d", i), ContentMarkdown: "本文", Status: article.StatusPublished,
			PublishedAt: ago(10*time.Hour + time.Duration(i)*time.Minute), AuthorID: studentB.ID}))
	}
	draft := seedArticle(t, e.remote.db, article.Article{Title: "ほかの人の下書き", Slug: "others-draft", Status: article.StatusDraft, AuthorID: studentB.ID})
	total := 3 + len(bulk)

	res, err := s.SyncPublishedFromRemote(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	if res.Listed != total || len(res.Received) != total || len(res.Kept) != 0 || len(res.Failed) != 0 || res.Images == 0 {
		t.Fatalf("first sync = %+v, want %d received", res, total)
	}
	waitMedia(t, e)
	expectLocalUploads(t, e, body)
	expectLocalUploads(t, e, featured)
	got := e.local.mustGetArticle(withImage)
	if got.Status != article.StatusPublished || got.FeaturedImage != "/uploads/"+featured[0].Name || got.RemoteFingerprint != remoteFingerprint(t, e, withImage) {
		t.Fatalf("mirrored article = %+v", got)
	}
	var catName string
	if err := e.local.db.Get(&catName, `SELECT c.name FROM categories c JOIN articles a ON a.category_id = c.id WHERE a.id = ?`, withImage); err != nil || catName != "海外ニュース" {
		t.Fatalf("category on the PC = %q, %v", catName, err)
	}
	if got := e.local.mustGetArticle(child); got.ParentID != parent {
		t.Fatalf("child page parent = %q, want %q", got.ParentID, parent)
	}
	if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, draft); n != 0 {
		t.Fatal("an unpublished article was synced")
	}
	if got := e.remote.getArticle(withImage); got.CheckedOutBy != "" {
		t.Fatalf("published sync checked out the article: %+v", got)
	}
	if got := e.local.mustGetArticle(withImage); got.LockedBy != nil {
		t.Fatalf("published sync left an edit lock: %v", *got.LockedBy)
	}

	res, err = s.SyncPublishedFromRemote(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Received) != 0 || res.Unchanged != total || res.Images != 0 {
		t.Fatalf("unchanged sync = %+v", res)
	}

	clean, edited, pending, opened := bulk[0], bulk[1], bulk[2], bulk[3]
	local := e.local.mustGetArticle(edited)
	local.ContentMarkdown = "この PC で直した本文（未送信）"
	if err := s.articles.Save(local); err != nil {
		t.Fatal(err)
	}
	destination, _ := s.remoteDestination(s.loadRemoteConfig())
	s.recordRemoteArticleResult(destination, remoteDirtyArticle{ID: pending, Title: "送れていない", Op: remoteArticlePublish},
		&remoteError{Status: http.StatusServiceUnavailable, Code: remoteCodeServerError})
	if _, err := s.locker.Acquire(ctx, opened, studentB.ID); err != nil {
		t.Fatal(err)
	}
	fresh := writeRemoteImages(t, e, 280, 160)
	for _, id := range []string{clean, edited, pending, opened} {
		bumpRemote(t, e, id, "公開サーバーで直した題", "![新しい写真](/uploads/"+fresh[2].Name+")")
	}

	res, err = s.SyncPublishedFromRemote(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(res.Kept)
	want := []string{edited, pending, opened}
	slices.Sort(want)
	if !slices.Equal(res.Received, []string{clean}) || !slices.Equal(res.Kept, want) || len(res.Failed) != 0 {
		t.Fatalf("sync after remote changes = %+v, want received %s and kept %v", res, clean, want)
	}
	waitMedia(t, e)
	expectLocalUploads(t, e, fresh)
	if got := e.local.mustGetArticle(clean); got.Title != "公開サーバーで直した題" || got.RemoteFingerprint != remoteFingerprint(t, e, clean) {
		t.Fatalf("clean article was not updated: %+v", got)
	}
	if got := e.local.mustGetArticle(edited); got.ContentMarkdown != local.ContentMarkdown || got.Title == "公開サーバーで直した題" {
		t.Fatalf("published sync overwrote unsent local edits: %+v", got)
	}
	for _, id := range []string{pending, opened} {
		if got := e.local.mustGetArticle(id); got.Title == "公開サーバーで直した題" {
			t.Fatalf("published sync replaced article %s that had to be kept", id)
		}
	}
}

func TestRemoteSyncEngineRemovesWithdrawnMirrors(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	s := e.local.server
	ctx := t.Context()
	user := authUser(studentA)
	me := remoteAuthor(t, e)
	publishedAt := ago(time.Hour)
	seed := func(slug, author string) string {
		return seedArticle(t, e.remote.db, article.Article{Title: slug, Slug: slug, ContentMarkdown: "公開記事の本文",
			Status: article.StatusPublished, PublishedAt: publishedAt, AuthorID: author})
	}
	withdrawn := seed("withdrawnmirror", studentB.ID)
	deleted := seed("deletedmirror", studentB.ID)
	edited := seed("editedmirror", studentB.ID)
	pending := seed("pendingmirror", studentB.ID)
	proposed := seed("proposedmirror", studentB.ID)
	locked := seed("lockedmirror", studentB.ID)
	own := seed("ownmirror", me)
	stillPublished := seed("publishedmirror", studentB.ID)
	localOnly := seedArticle(t, e.local.db, article.Article{Title: "この PC の記事", Slug: "local-only",
		Status: article.StatusPublished, PublishedAt: publishedAt})
	if res, err := s.SyncPublishedFromRemote(ctx, user); err != nil || len(res.Received) != 8 {
		t.Fatalf("initial sync = %+v, %v", res, err)
	}
	// この PC で予約記事として追跡した記録が、公開後の取り下げで消えることも確かめる。
	if err := scheduler.Track(ctx, e.local.db, publishedAt.Add(-time.Minute), withdrawn); err != nil {
		t.Fatal(err)
	}
	if got := scheduledSetIn(t, e.local); !got[withdrawn].Equal(*publishedAt) {
		t.Fatalf("the mirror was not tracked: %v", got)
	}
	checkSearch := func(want uint64) {
		t.Helper()
		got, err := s.search.Search("withdrawnmirror", 1, 10)
		if err != nil || got.Total != want {
			t.Fatalf("withdrawn mirror search = %+v, %v; want %d hits", got, err, want)
		}
	}
	checkSearch(1)
	local := e.local.mustGetArticle(edited)
	local.ContentMarkdown = "変更案にする未送信の本文"
	if err := s.articles.Save(local); err != nil {
		t.Fatal(err)
	}
	proposalBody := "この PC にだけある変更案"
	proposal := &mcp.Proposal{ArticleID: proposed, Kind: mcp.ProposalEdit, ProposedBy: user.ID, CreatedAt: s.now(),
		Channel: mcp.ProposalChannelMCP, Changes: mcp.ProposalChanges{ContentMarkdown: &proposalBody}}
	if _, err := mcp.SaveProposalIn(ctx, e.local.db, proposal); err != nil {
		t.Fatal(err)
	}
	destination, _ := s.remoteDestination(s.loadRemoteConfig())
	s.recordRemoteArticleResult(destination, remoteDirtyArticle{ID: pending, Op: remoteArticlePublish},
		&remoteError{Status: http.StatusServiceUnavailable, Code: remoteCodeServerError})
	if _, err := s.locker.Acquire(ctx, locked, user.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{withdrawn, edited, pending, proposed, locked, own} {
		a := e.remote.getArticle(id)
		a.Status = article.StatusDraft
		if err := e.remote.server.articles.Save(a); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.remote.server.articles.SoftDelete(deleted); err != nil {
		t.Fatal(err)
	}
	if res, err := s.SyncPublishedFromRemote(ctx, user); err != nil || res.Listed != 1 {
		t.Fatalf("sync after withdrawal = %+v, %v", res, err)
	}
	for _, id := range []string{withdrawn, deleted} {
		if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, id); n != 0 {
			t.Errorf("withdrawn mirror %s still exists", id)
		}
	}
	checkSearch(0)
	if got := scheduledSetIn(t, e.local); !got[withdrawn].IsZero() {
		t.Errorf("withdrawn mirror is still tracked: %v", got)
	}
	for _, id := range []string{edited, pending, proposed, locked, own, stillPublished, localOnly} {
		if got := e.local.mustGetArticle(id); got.Status != article.StatusPublished {
			t.Errorf("protected article %s has status %s", id, got.Status)
		}
	}
	if got := e.local.mustGetArticle(edited); got.ContentMarkdown != local.ContentMarkdown {
		t.Errorf("unsent body changed to %q", got.ContentMarkdown)
	}
	if got, err := mcp.LoadProposal(ctx, e.local.db, proposed); err != nil || got == nil || got.ID != proposal.ID {
		t.Errorf("pending proposal = %+v, %v; want %s", got, err, proposal.ID)
	}
	if err := s.locker.Release(ctx, locked, user.ID); err != nil {
		t.Fatal(err)
	}
	a := e.remote.getArticle(withdrawn)
	a.Status = article.StatusPublished
	if err := e.remote.server.articles.Save(a); err != nil {
		t.Fatal(err)
	}
	if res, err := s.SyncPublishedFromRemote(ctx, user); err != nil || !slices.Equal(res.Received, []string{withdrawn}) {
		t.Fatalf("sync after republication = %+v, %v", res, err)
	}
	if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, locked); n != 0 {
		t.Error("withdrawn mirror still exists after its edit lock was released")
	}
	checkSearch(1)
	for _, id := range []string{withdrawn, stillPublished} {
		if err := e.remote.server.articles.SoftDelete(id); err != nil {
			t.Fatal(err)
		}
	}
	if res, err := s.SyncPublishedFromRemote(ctx, user); err != nil || !res.fetched || res.Listed != 0 {
		t.Fatalf("sync after withdrawing all published articles = %+v, %v", res, err)
	}
	if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id IN (?, ?)`, withdrawn, stillPublished); n != 0 {
		t.Error("a clean mirror still exists after syncing the empty catalog")
	}
}

// 公開一覧から消えたほかの人の記事は、公開サーバーで1件ずつ確かめてから消す。予約中になった（編集者の招待には見える）記事の
// ミラーと、予約中のまま受け取った記事は、一覧に無いことを理由に消さない。書き手の招待には、ほかの人の予約中の記事は公開前の
// 記事と区別できない（403）ため、取り下げた記事と同じに扱う。
func TestRemoteSyncEngineKeepsMirrorsRescheduledOnServer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		role auth.Role
		user testUser
		// keep は、公開サーバーで予約中になった記事のミラーを残すか。
		keep bool
	}{{auth.RoleEditor, chief, true}, {auth.RoleWriter, studentA, false}} {
		t.Run(string(tc.role), func(t *testing.T) {
			t.Parallel()
			e := newPCUXEnv(t, "member", tc.role)
			proxy := newSyncProxy(t, e.remote)
			proxy.configureVia(e, "member", tc.role)
			s := e.local.server
			ctx := t.Context()
			user := authUser(tc.user)
			seed := func(slug string) string {
				return seedArticle(t, e.remote.db, article.Article{Title: slug, Slug: slug, ContentMarkdown: "公開記事の本文",
					Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: studentB.ID})
			}
			rescheduled, withdrawn, deleted := seed("rescheduled"), seed("withdrawn"), seed("deleted")
			if res, err := s.SyncPublishedFromRemote(ctx, user); err != nil || len(res.Received) != 3 {
				t.Fatalf("initial sync = %+v, %v", res, err)
			}
			future := time.Now().Add(24 * time.Hour).UTC()
			// 公開サーバーで、下書きに戻してから予約し直した・下書きに戻した・削除した。
			if _, err := e.remote.db.Exec(`UPDATE articles SET published_at = ? WHERE id = ?`, future, rescheduled); err != nil {
				t.Fatal(err)
			}
			a := e.remote.getArticle(withdrawn)
			a.Status = article.StatusDraft
			if err := e.remote.server.articles.Save(a); err != nil {
				t.Fatal(err)
			}
			if err := e.remote.server.articles.SoftDelete(deleted); err != nil {
				t.Fatal(err)
			}
			if res, err := s.SyncPublishedFromRemote(ctx, user); err != nil || res.Listed != 0 {
				t.Fatalf("sync after the changes = %+v, %v", res, err)
			}
			for _, id := range []string{withdrawn, deleted} {
				if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, id); n != 0 {
					t.Errorf("withdrawn mirror %s still exists", id)
				}
			}
			n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ? AND status = ?`, rescheduled, article.StatusPublished)
			if kept := n == 1; kept != tc.keep {
				t.Errorf("mirror of the article scheduled on the server kept = %t, want %t", kept, tc.keep)
			}
			if !tc.keep {
				return
			}

			// 編集者が開いて受け取った予約中の記事は、公開一覧に無くても消さず、公開サーバーに確かめにもいかない。
			scheduled := seedArticle(t, e.remote.db, article.Article{Title: "人の予約記事", Slug: "scheduled", ContentMarkdown: "予約の本文",
				Status: article.StatusPublished, PublishedAt: &future, AuthorID: studentB.ID})
			if res, err := s.AutoReceiveForEdit(ctx, scheduled, user); err != nil || res.Status != AutoReceiveOK || !res.Received {
				t.Fatalf("open a scheduled article = %+v, %v", res, err)
			}
			proxy.reset()
			if _, err := s.SyncPublishedFromRemote(ctx, user); err != nil {
				t.Fatal(err)
			}
			if got := e.local.mustGetArticle(scheduled); got.Status != article.StatusPublished || got.PublishedAt == nil || !got.PublishedAt.After(time.Now()) {
				t.Errorf("received scheduled article = %+v, want it kept as scheduled", got)
			}
			if got := proxy.count(SyncActionPullArticle, scheduled); got != 0 {
				t.Errorf("published sync pulled the scheduled article %d times", got)
			}
		})
	}
}

func TestRemoteSyncEngineKeepsMirrorsWhenPublishedPaginationStops(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	s := e.local.server
	user := authUser(studentA)
	seed := func(slug string) string {
		return seedArticle(t, e.remote.db, article.Article{Title: slug, Slug: slug, ContentMarkdown: "公開記事の本文",
			Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: studentB.ID})
	}
	withdrawn := seed("withdrawn")
	if res, err := s.SyncPublishedFromRemote(t.Context(), user); err != nil || !slices.Equal(res.Received, []string{withdrawn}) {
		t.Fatalf("initial sync = %+v, %v", res, err)
	}
	if err := e.remote.server.articles.SoftDelete(withdrawn); err != nil {
		t.Fatal(err)
	}
	var newest string
	for i := range remotePublishedSyncPage + 1 {
		newest = seed(fmt.Sprintf("listed-%d", i))
	}
	for _, interrupted := range []struct {
		name    string
		respond http.HandlerFunc
	}{
		{"connection closed", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }},
		{"empty page with more results", func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(SyncPublishedResponse{Action: SyncActionFetchPublished,
				Articles: []SyncPendingArticle{}, HasMore: true})
		}},
		{"shifted page boundary", func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(SyncPublishedResponse{Action: SyncActionFetchPublished,
				Articles: []SyncPendingArticle{{SyncArticle: SyncArticle{ID: newest, Kind: article.KindPost}}}})
		}},
	} {
		t.Run(interrupted.name, func(t *testing.T) {
			var firstPages, laterPages atomic.Int32
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				var req SyncRequest
				if err != nil || json.Unmarshal(body, &req) != nil || req.Action != SyncActionFetchPublished {
					http.Error(w, "unexpected request", http.StatusBadRequest)
					return
				}
				if req.Offset > 0 {
					if laterPages.Add(1) > 1 {
						http.Error(w, "unexpected extra page", http.StatusBadRequest)
						return
					}
					interrupted.respond(w, r)
					return
				}
				firstPages.Add(1)
				r.Body = io.NopCloser(bytes.NewReader(body))
				e.remote.server.Handler().ServeHTTP(w, r)
			}))
			onCleanup(t, proxy.Close)
			cfg := s.loadRemoteConfig()
			cfg.URL = proxy.URL
			if err := s.saveRemoteConfig(cfg); err != nil {
				t.Fatal(err)
			}
			if res, err := s.SyncPublishedFromRemote(t.Context(), user); err == nil || res.fetched {
				t.Errorf("interrupted sync fetched=%t listed=%d err=%v; want an error before applying the catalog", res.fetched, res.Listed, err)
			}
			if first, later := firstPages.Load(), laterPages.Load(); first != 1 || later != 1 {
				t.Errorf("requests for first/later pages = %d/%d; want 1/1", first, later)
			}
			if n := e.local.countRows(`SELECT COUNT(*) FROM articles`); n != 1 {
				t.Errorf("local article count after interrupted sync = %d; want 1", n)
			}
			if got := e.local.mustGetArticle(withdrawn); got.Status != article.StatusPublished {
				t.Errorf("mirror changed after interrupted sync: %s", got.Status)
			}
		})
	}
}

// ほかの同期が動いている間は、待たずに何もしない。公開サーバーと同期しない設定（未接続）でも何もしない。
func TestRemoteSyncEnginePublishedSyncSkips(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	s := e.local.server
	seedArticle(t, e.remote.db, article.Article{Title: "公開記事", Slug: "one", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	s.remoteSync.run.Lock()
	res, err := s.SyncPublishedFromRemote(t.Context(), authUser(studentA))
	s.remoteSync.run.Unlock()
	if err != nil || !res.Busy || res.Listed != 0 {
		t.Fatalf("sync while another runs = %+v, %v", res, err)
	}
	if err := s.saveRemoteConfig(remoteConfig{}); err != nil {
		t.Fatal(err)
	}
	if res, err := s.SyncPublishedFromRemote(t.Context(), authUser(studentA)); err != nil || res.Listed != 0 {
		t.Fatalf("sync without a connection = %+v, %v", res, err)
	}
}

// 記事を開くときは、安全なとき（この PC に送っていない変更が無い・ほかの PC が編集中でない・AI の変更案が無い）だけ、確認なしで
// 画像ごと最新版を受け取り、下書き・校閲待ちならこの PC で編集中の印を付ける。安全でなければ、どちらの記事も変えずに理由を返す。
func TestRemoteSyncEngineAutoReceiveForEdit(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	s := e.local.server
	ctx := t.Context()
	user := authUser(studentA)
	me := remoteAuthor(t, e)
	clientID := s.remoteClientID(ctx)
	receive := func(id string, want AutoReceiveStatus) *AutoReceiveResult {
		t.Helper()
		res, err := s.AutoReceiveForEdit(ctx, id, user)
		if err != nil || res == nil || res.Status != want {
			t.Fatalf("AutoReceiveForEdit(%s) = %+v, %v; want %s", id, res, err, want)
		}
		return res
	}

	// 公開サーバーの AI アプリ・別の PC で書いた自分の下書き。この PC に無ければ、画像ごと作って編集中の印を付ける。
	images := writeRemoteImages(t, e, 330, 210)
	id := seedArticle(t, e.remote.db, article.Article{Title: "AI アプリで書いた下書き", Slug: "mcp-draft",
		ContentMarkdown: "![図](/uploads/" + images[0].Name + ")", Status: article.StatusDraft, AuthorID: me})
	res := receive(id, AutoReceiveOK)
	if !res.Received || !res.CheckedOut || res.Unsent || res.ImagesFailed != 0 {
		t.Fatalf("first open = %+v", res)
	}
	expectLocalUploads(t, e, images)
	local := e.local.mustGetArticle(id)
	if local.Status != article.StatusDraft || local.AuthorID != studentA.ID || local.RemoteFingerprint != remoteFingerprint(t, e, id) {
		t.Fatalf("received draft = %+v", local)
	}
	if got := e.remote.getArticle(id); got.CheckedOutClient != clientID {
		t.Fatalf("remote checkout client = %q, want this PC %q", got.CheckedOutClient, clientID)
	}
	if res := receive(id, AutoReceiveOK); res.Received || !res.CheckedOut {
		t.Fatalf("reopening the latest version = %+v", res)
	}

	// この PC だけで直した（公開サーバーは変わっていない）なら、受け取るものは無く、そのまま開く。
	local.ContentMarkdown = "この PC で書き足した本文"
	if err := s.articles.Save(local); err != nil {
		t.Fatal(err)
	}
	if res := receive(id, AutoReceiveOK); res.Received || !res.Unsent {
		t.Fatalf("open with local edits only = %+v", res)
	}
	// 公開サーバーでも変わったら、食い違いとして何も変えない。
	bumpRemote(t, e, id, "別の PC で直した題", "別の PC の本文")
	if res := receive(id, AutoReceiveConflict); res.Server == nil || res.Server.Title != "別の PC で直した題" {
		t.Fatalf("conflict result = %+v", res)
	}
	if got := e.local.mustGetArticle(id); got.ContentMarkdown != local.ContentMarkdown {
		t.Fatalf("conflict overwrote the PC copy: %q", got.ContentMarkdown)
	}

	// 送っていない変更が無ければ、公開サーバーの新しい版で置き換える。
	other := seedArticle(t, e.remote.db, article.Article{Title: "別の PC で提出した記事", Slug: "submitted",
		ContentMarkdown: "提出した本文", Status: article.StatusReview, AuthorID: me})
	receive(other, AutoReceiveOK)
	bumpRemote(t, e, other, "直された題", "直された本文")
	if res := receive(other, AutoReceiveOK); !res.Received || !res.CheckedOut {
		t.Fatalf("open after a remote change = %+v", res)
	}
	if got := e.local.mustGetArticle(other); got.ContentMarkdown != "直された本文" || got.Status != article.StatusReview {
		t.Fatalf("replaced article = %+v", got)
	}

	// ほかの PC（同じ人の別の PC も）が編集中なら、受け取らない。
	busy := seedArticle(t, e.remote.db, article.Article{Title: "別の PC で編集中", Slug: "busy", Status: article.StatusDraft, AuthorID: me})
	if err := e.remote.server.articles.SetCheckout(ctx, busy, "yamada", "other-pc", time.Now()); err != nil {
		t.Fatal(err)
	}
	if res := receive(busy, AutoReceiveCheckedOut); res.CheckedOutBy != "yamada" {
		t.Fatalf("checked out result = %+v", res)
	}
	if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, busy); n != 0 {
		t.Fatal("received an article another PC is editing")
	}

	// 確認待ちの AI の変更案がある自分の記事は受け取らない（書き手は自分の記事の一覧で確かめる）。
	proposed := seedArticle(t, e.remote.db, article.Article{Title: "変更案のある記事", Slug: "proposed", ContentMarkdown: "本文",
		Status: article.StatusReview, AuthorID: me})
	e.remote.seedProposal(proposed, "prop-1", mcp.ProposalChanges{Title: strPtr("AI の題")})
	receive(proposed, AutoReceiveProposalPending)
	if got := e.remote.getArticle(proposed); got.CheckedOutBy != "" {
		t.Fatal("checked out an article with a pending proposal")
	}

	// ほかの人の下書き（書き手には 403）と、この PC だけの記事（404）は、受け取るものが無い。
	others := seedArticle(t, e.remote.db, article.Article{Title: "ほかの人の下書き", Slug: "others", Status: article.StatusDraft, AuthorID: studentB.ID})
	receive(others, AutoReceiveNotFound)
	pcOnly := e.local.loggedIn(studentA).createArticle("この PC だけの記事", "本文")
	receive(pcOnly, AutoReceiveNotFound)

	// 公開中の記事は、写すだけで編集中の印は付けない。
	published := seedArticle(t, e.remote.db, article.Article{Title: "ほかの人の公開記事", Slug: "published", ContentMarkdown: "公開本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: studentB.ID})
	if res := receive(published, AutoReceiveOK); !res.Received || res.CheckedOut {
		t.Fatalf("open a published article = %+v", res)
	}
	if got := e.remote.getArticle(published); got.CheckedOutBy != "" {
		t.Fatal("checked out a published article")
	}

	// 公開サーバーに届かないときは、この PC の記事をそのまま開く。
	e.remote.srv.Close()
	res, err := s.AutoReceiveForEdit(ctx, id, user)
	if err == nil || res.Status != AutoReceiveOffline {
		t.Fatalf("offline open = %+v, %v", res, err)
	}
}

// 招待が編集者以上でも、この PC の利用者が書き手なら、開くときに受け取れるのは書き手の招待と同じ記事だけ（自分の招待で書いた
// 記事と、読者に見えている公開中の記事）。ほかの人の下書き・校閲待ち・予約中の記事は、公開サーバーが書き手に断るとき（403）と
// 同じに扱い、本文も編集中の人も返さず、この PC に写さず、編集中の印も付けない。
func TestRemoteSyncEngineAutoReceiveLocalWriterWithEditorInvite(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	s := e.local.server
	ctx := t.Context()
	writer := authUser(studentA)
	me := remoteAuthor(t, e)
	clientID := s.remoteClientID(ctx)
	const secret = "ほかの人の公開前の本文"
	future := time.Now().Add(24 * time.Hour)
	others := map[string]string{
		"draft": seedArticle(t, e.remote.db, article.Article{Title: "人の下書き", Slug: "others-draft", ContentMarkdown: secret,
			Status: article.StatusDraft, AuthorID: studentB.ID}),
		"review": seedArticle(t, e.remote.db, article.Article{Title: "人の校閲待ち", Slug: "others-review", ContentMarkdown: secret,
			Status: article.StatusReview, AuthorID: studentB.ID}),
		"scheduled": seedArticle(t, e.remote.db, article.Article{Title: "人の予約", Slug: "others-scheduled", ContentMarkdown: secret,
			Status: article.StatusPublished, PublishedAt: &future, AuthorID: studentB.ID}),
		"checked out elsewhere": seedArticle(t, e.remote.db, article.Article{Title: "別の PC で編集中の人の下書き", Slug: "others-busy",
			ContentMarkdown: secret, Status: article.StatusDraft, AuthorID: studentB.ID}),
	}
	if err := e.remote.server.articles.SetCheckout(ctx, others["checked out elsewhere"], "鈴木", "other-pc", time.Now()); err != nil {
		t.Fatal(err)
	}
	for state, id := range others {
		res, err := s.AutoReceiveForEdit(ctx, id, writer)
		if err != nil || res.Status != AutoReceiveNotFound || res.Server != nil || res.Received || res.CheckedOut || res.CheckedOutBy != "" {
			t.Errorf("local writer opening %s = %+v, %v; want %s without the server article", state, res, err, AutoReceiveNotFound)
		}
		if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, id); n != 0 {
			t.Errorf("local writer received the other writer's %s article", state)
		}
		if got := e.remote.getArticle(id); got.CheckedOutClient == clientID {
			t.Errorf("local writer checked out the other writer's %s article", state)
		}
	}

	// 自分の招待で書いた下書きと、ほかの人の公開中の記事は、今までどおり受け取れる。
	own := seedArticle(t, e.remote.db, article.Article{Title: "別の PC で書いた下書き", Slug: "own-draft", ContentMarkdown: "自分の本文",
		Status: article.StatusDraft, AuthorID: me})
	if res, err := s.AutoReceiveForEdit(ctx, own, writer); err != nil || res.Status != AutoReceiveOK || !res.Received || !res.CheckedOut {
		t.Fatalf("local writer opening an own draft = %+v, %v", res, err)
	}
	live := seedArticle(t, e.remote.db, article.Article{Title: "人の公開記事", Slug: "others-live", ContentMarkdown: "公開中の本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: studentB.ID})
	if res, err := s.AutoReceiveForEdit(ctx, live, writer); err != nil || res.Status != AutoReceiveOK || !res.Received {
		t.Fatalf("local writer opening a published article = %+v, %v", res, err)
	}

	// 写した公開記事が、公開サーバーでほかの人の下書きに戻って書き直されても、書き手のこの PC には新しい本文を写さない。
	withdrawn := e.remote.getArticle(live)
	withdrawn.Status, withdrawn.ContentMarkdown = article.StatusDraft, secret
	if err := e.remote.server.articles.Save(withdrawn); err != nil {
		t.Fatal(err)
	}
	if res, err := s.AutoReceiveForEdit(ctx, live, writer); err != nil || res.Status != AutoReceiveNotFound || res.Server != nil {
		t.Fatalf("local writer reopening a withdrawn article = %+v, %v", res, err)
	}
	if got := e.local.mustGetArticle(live); got.ContentMarkdown != "公開中の本文" || got.Status != article.StatusPublished {
		t.Fatalf("withdrawn article on the PC = %+v, want the published copy", got)
	}

	// 同じ招待でも、この PC の編集者は、ほかの人の公開前の記事を受け取れる。
	if res, err := s.AutoReceiveForEdit(ctx, others["review"], authUser(chief)); err != nil || res.Status != AutoReceiveOK || !res.Received {
		t.Fatalf("local editor opening a manuscript = %+v, %v", res, err)
	}
}

// 開くときの変更案の確認は、招待の役割に関わらず、開く記事1件に絞った fetch_pending で行う。公開前の記事の本文をまとめて
// 返す fetch_pending（絞り込み無し）も、fetch_proposal も重ねて呼ばない。
func TestRemoteSyncEngineAutoReceiveChecksProposalsForOneArticle(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		role auth.Role
		user testUser
	}{{auth.RoleWriter, studentA}, {auth.RoleEditor, chief}} {
		t.Run(string(tc.role), func(t *testing.T) {
			t.Parallel()
			e := newPCUXEnv(t, "member", tc.role)
			proxy := newSyncProxy(t, e.remote)
			proxy.configureVia(e, "member", tc.role)
			s := e.local.server
			me := remoteAuthor(t, e)
			proposed := seedArticle(t, e.remote.db, article.Article{Title: "変更案のある自分の記事", Slug: "proposed", ContentMarkdown: "本文",
				Status: article.StatusReview, AuthorID: me})
			e.remote.seedProposal(proposed, "prop-own", mcp.ProposalChanges{Title: strPtr("AI の題")})
			plain := seedArticle(t, e.remote.db, article.Article{Title: "案の無い自分の記事", Slug: "plain", ContentMarkdown: "本文",
				Status: article.StatusDraft, AuthorID: me})
			if res, err := s.AutoReceiveForEdit(t.Context(), proposed, authUser(tc.user)); err != nil || res.Status != AutoReceiveProposalPending {
				t.Fatalf("open an article with a proposal = %+v, %v", res, err)
			}
			if res, err := s.AutoReceiveForEdit(t.Context(), plain, authUser(tc.user)); err != nil || res.Status != AutoReceiveOK || !res.Received {
				t.Fatalf("open an article without a proposal = %+v, %v", res, err)
			}
			for action, want := range map[string]int{SyncActionPullArticle: 2, SyncActionFetchPending: 2, SyncActionFetchProposal: 0} {
				if got := proxy.count(action, ""); got != want {
					t.Errorf("%s requests = %d, want %d", action, got, want)
				}
			}
			for _, id := range []string{proposed, plain} {
				if got := proxy.count(SyncActionFetchPending, id); got != 1 {
					t.Errorf("fetch_pending requests for %s = %d, want 1 (only that article)", id, got)
				}
			}
		})
	}
}

// 編集者の招待では、届いた原稿（校閲待ち）を開くと受け取って編集中の印を付け、確認待ちの変更案があれば受け取らない。
func TestRemoteSyncEngineAutoReceiveManuscriptAsEditor(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	s := e.local.server
	ctx := t.Context()
	manuscript := seedArticle(t, e.remote.db, article.Article{Title: "書き手の原稿", Slug: "manuscript", ContentMarkdown: "原稿",
		Status: article.StatusReview, AuthorID: studentB.ID})
	res, err := s.AutoReceiveForEdit(ctx, manuscript, authUser(chief))
	if err != nil || res.Status != AutoReceiveOK || !res.Received || !res.CheckedOut {
		t.Fatalf("open a manuscript = %+v, %v", res, err)
	}
	if got := e.remote.getArticle(manuscript); got.CheckedOutClient != s.remoteClientID(ctx) {
		t.Fatalf("manuscript checkout = %+v", got)
	}
	proposed := seedArticle(t, e.remote.db, article.Article{Title: "案のある公開記事", Slug: "live", ContentMarkdown: "本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	e.remote.seedProposal(proposed, "prop-2", mcp.ProposalChanges{Title: strPtr("AI の題")})
	if res, err := s.AutoReceiveForEdit(ctx, proposed, authUser(chief)); err != nil || res.Status != AutoReceiveProposalPending {
		t.Fatalf("open an article with a proposal = %+v, %v", res, err)
	}
	if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, proposed); n != 0 {
		t.Fatal("received an article with a pending proposal")
	}
}

// この PC の下書き保存は、公開サーバーへ下書きとして同期する。送れたら公開サーバーの版を照合の基準にし、続けて直して送っても
// 食い違いにならない。送った PC の編集中の印は残る。
func TestRemoteSyncEngineDraftSync(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	s := e.local.server
	ctx := t.Context()
	w := e.local.loggedIn(studentA)
	id := w.createArticle("PC-A で書いた下書き", "書きかけの本文")

	res, err := s.SyncLocalDraftToRemote(ctx, id)
	if err != nil || !res.Sent || res.Pending {
		t.Fatalf("draft sync = %+v, %v", res, err)
	}
	remote := e.remote.getArticle(id)
	if remote.Status != article.StatusDraft || remote.Title != "PC-A で書いた下書き" || remote.AuthorID != remoteAuthor(t, e) {
		t.Fatalf("remote draft = %+v", remote)
	}
	local := e.local.mustGetArticle(id)
	if local.RemoteFingerprint != remoteFingerprint(t, e, id) || !sameInstant(local.RemoteUpdatedAt, remote.UpdatedAt) {
		t.Fatalf("baseline after draft sync = %q %v, remote %v", local.RemoteFingerprint, local.RemoteUpdatedAt, remote.UpdatedAt)
	}
	if err := s.checkSynced(ctx, local); err != nil {
		t.Fatalf("PC copy is not in sync after the draft sync: %v", err)
	}

	// 開いて編集中の印を付け、直して送っても食い違いにならず、印も残る。
	if res, err := s.AutoReceiveForEdit(ctx, id, authUser(studentA)); err != nil || res.Status != AutoReceiveOK || !res.CheckedOut {
		t.Fatalf("open the synced draft = %+v, %v", res, err)
	}
	local.ContentMarkdown = "続きを書いた本文"
	if err := s.articles.Save(local); err != nil {
		t.Fatal(err)
	}
	if res, err := s.SyncLocalDraftToRemote(ctx, id); err != nil || !res.Sent {
		t.Fatalf("second draft sync = %+v, %v", res, err)
	}
	remote = e.remote.getArticle(id)
	if remote.ContentMarkdown != "続きを書いた本文" || remote.CheckedOutClient != s.remoteClientID(ctx) {
		t.Fatalf("remote after the second sync = %+v", remote)
	}

	// 下書きでない記事・この PC に無い記事は送らない。
	published := e.local.mustGetArticle(id)
	published.Status = article.StatusReview
	if err := s.articles.Save(published); err != nil {
		t.Fatal(err)
	}
	if res, err := s.SyncLocalDraftToRemote(ctx, id); err != nil || res.Sent || res.Pending {
		t.Fatalf("draft sync of a review article = %+v, %v", res, err)
	}
	if res, err := s.SyncLocalDraftToRemote(ctx, "0123456789abcdef0123456789abcdef"); err != nil || res.Sent {
		t.Fatalf("draft sync of a missing article = %+v, %v", res, err)
	}
}

// 送れなかった下書きの同期は remote_dirty_articles に「下書きの同期」として残り、RetryRemoteDraftSyncs で送り直すと消える。
// 食い違いは送り直さない。
func TestRemoteDirtyDraftSyncRetry(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	s := e.local.server
	ctx := t.Context()
	fail, calls := remoteArticleFailureProxy(t, e, SyncActionSaveDraft, http.StatusServiceUnavailable, "")
	id := e.local.loggedIn(studentA).createArticle("オフラインで書いた下書き", "電車の中で書いた本文")

	fail.Store(true)
	res, err := s.SyncLocalDraftToRemote(ctx, id)
	if err == nil || res.Sent || !res.Pending {
		t.Fatalf("draft sync while the server fails = %+v, %v", res, err)
	}
	item, ok := s.remoteDirtyArticles()[id]
	if !ok || item.Op != remoteArticleSaveDraft || !item.Retryable() || item.Title != "オフラインで書いた下書き" {
		t.Fatalf("recorded failure = %+v (%v)", item, ok)
	}
	if n := e.remote.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, id); n != 0 {
		t.Fatal("the failed draft reached the server")
	}
	if n := s.RetryRemoteDraftSyncs(ctx); n != 0 {
		t.Fatalf("retry while still failing sent %d", n)
	}

	fail.Store(false)
	if n := s.RetryRemoteDraftSyncs(ctx); n != 1 {
		t.Fatalf("retry sent %d, want 1", n)
	}
	if _, ok := s.remoteDirtyArticles()[id]; ok {
		t.Fatal("the record remained after a successful retry")
	}
	if got := e.remote.getArticle(id); got.Status != article.StatusDraft || got.ContentMarkdown != "電車の中で書いた本文" {
		t.Fatalf("retried draft on the server = %+v", got)
	}
	if got := e.local.mustGetArticle(id); got.RemoteFingerprint != remoteFingerprint(t, e, id) {
		t.Fatal("retry did not record the baseline")
	}

	// 別の PC で公開サーバーの下書きが変わってから送ると食い違い。記録は残るが、利用者が選ぶまで送り直さない。
	bumpRemote(t, e, id, "別の PC で直した題", "別の PC の本文")
	local := e.local.mustGetArticle(id)
	local.ContentMarkdown = "この PC でも直した本文"
	if err := s.articles.Save(local); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncLocalDraftToRemote(ctx, id); !isRemoteConflict(err) {
		t.Fatalf("draft sync after a remote change = %v, want a conflict", err)
	}
	if item := s.remoteDirtyArticles()[id]; !item.Conflict() || item.Retryable() {
		t.Fatalf("conflict record = %+v", item)
	}
	before := calls.Load()
	if n := s.RetryRemoteDraftSyncs(ctx); n != 0 || calls.Load() != before {
		t.Fatalf("retry resent a conflict: sent %d, calls %d -> %d", n, before, calls.Load())
	}
	if got := e.remote.getArticle(id); got.ContentMarkdown != "別の PC の本文" {
		t.Fatalf("conflict overwrote the server draft: %q", got.ContentMarkdown)
	}
}

// 管理者の「公開サーバーへ反映」（retryRemoteDirtyArticles）も、送れなかった下書きの同期を save_draft で送り直す。送るまでに下書きで
// なくなった記事は、下書きとして送るものが無いため記録だけを消す。
func TestRemoteDirtyDraftSyncRetriedBySettingsPush(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "root", auth.RoleAdmin)
	s := e.local.server
	ctx := t.Context()
	adm := e.local.loggedIn(admin)
	fail, _ := remoteArticleFailureProxy(t, e, SyncActionSaveDraft, http.StatusBadGateway, "")
	draft := adm.createArticle("送り直す下書き", "本文")
	gone := adm.createArticle("あとで提出した記事", "本文")
	fail.Store(true)
	for _, id := range []string{draft, gone} {
		if _, err := s.SyncLocalDraftToRemote(ctx, id); err == nil {
			t.Fatalf("draft sync of %s succeeded while failing", id)
		}
	}
	submitted := e.local.mustGetArticle(gone)
	submitted.Status = article.StatusReview
	if err := s.articles.Save(submitted); err != nil {
		t.Fatal(err)
	}
	fail.Store(false)
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, nil), http.StatusOK)
	if items := s.remoteDirtyArticles(); len(items) != 0 {
		t.Fatalf("records after the push = %+v", items)
	}
	if got := e.remote.getArticle(draft); got.Status != article.StatusDraft {
		t.Fatalf("retried draft status = %s", got.Status)
	}
	if n := e.remote.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, gone); n != 0 {
		t.Fatal("an article that is no longer a draft was sent as a draft")
	}
}

// 公開サーバーが送った内容と違う形で保存した（公開サーバーに無いカテゴリーを既定にした）ときは、この PC の記事を書き換えず、
// 公開サーバーの版を基準にする。次の同期も食い違いにならない。公開サーバーがスラッグを付け直したら、この PC も同じスラッグにする。
func TestRemoteSyncEngineDraftSyncServerNormalized(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	s := e.local.server
	ctx := t.Context()
	local := seedCategory(t, e.local.db, "PC だけのカテゴリー", "pc-only", "")
	id := seedArticle(t, e.local.db, article.Article{Title: "カテゴリー付きの下書き", Slug: "pc-category", ContentMarkdown: "本文",
		Status: article.StatusDraft, CategoryID: local})
	if res, err := s.SyncLocalDraftToRemote(ctx, id); err != nil || !res.Sent {
		t.Fatalf("draft sync = %+v, %v", res, err)
	}
	got := e.local.mustGetArticle(id)
	if got.CategoryID != local || got.RemoteFingerprint != remoteFingerprint(t, e, id) {
		t.Fatalf("PC copy after a normalized save = %+v", got)
	}
	if err := s.checkSynced(ctx, got); !errors.Is(err, errLocalUnsent) {
		t.Fatalf("PC copy should keep the fields the server could not store: %v", err)
	}
	if res, err := s.SyncLocalDraftToRemote(ctx, id); err != nil || !res.Sent {
		t.Fatalf("next draft sync = %+v, %v", res, err)
	}

	seedArticle(t, e.remote.db, article.Article{Title: "同じスラッグの記事", Slug: "taken", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	dup := seedArticle(t, e.local.db, article.Article{Title: "スラッグがぶつかる下書き", Slug: "taken", ContentMarkdown: "本文", Status: article.StatusDraft})
	res, err := s.SyncLocalDraftToRemote(ctx, dup)
	if err != nil || !res.Sent || !res.SlugAdopted {
		t.Fatalf("draft sync with a taken slug = %+v, %v", res, err)
	}
	if got, remote := e.local.mustGetArticle(dup), e.remote.getArticle(dup); got.Slug != remote.Slug || got.Slug == "taken" {
		t.Fatalf("slug on the PC %q, on the server %q", got.Slug, remote.Slug)
	}
	if err := s.checkSynced(ctx, e.local.mustGetArticle(dup)); err != nil {
		t.Fatalf("PC copy after adopting the slug: %v", err)
	}
}

// 編集画面の更新の確認（check=1）で、公開サーバーが書き手には読めないほかの人の公開前の記事（403）と答えたら、通信の失敗にせず
// 静かに終える（404 と同じ）。
func TestRemotePullLatestCheckForbiddenIsQuiet(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	w := e.local.loggedIn(studentA)
	id := w.createArticle("同じ ID の記事", "本文")
	seedArticle(t, e.remote.db, article.Article{ID: id, Title: "ほかの人の下書き", Slug: "others-same-id", Status: article.StatusDraft, AuthorID: studentB.ID})
	path := "/admin/remote/pending/" + id + "/pull-latest"
	expectStatus(t, w.postJSON(path, url.Values{"check": {"1"}}, nil), http.StatusNoContent)
	// 公開サーバーに無い記事も同じ。
	pcOnly := w.createArticle("この PC だけの記事", "本文")
	expectStatus(t, w.postJSON("/admin/remote/pending/"+pcOnly+"/pull-latest", url.Values{"check": {"1"}}, nil), http.StatusNoContent)
}

// 書き手の招待でも、公開サーバーにある自分の公開前の記事を一覧で読める。編集者の招待ではほかの人の記事を除く。
func TestRemoteOwnArticlesForWriterAndEditor(t *testing.T) {
	t.Parallel()
	for _, role := range []auth.Role{auth.RoleWriter, auth.RoleEditor} {
		t.Run(string(role), func(t *testing.T) {
			t.Parallel()
			e := newPCUXEnv(t, "member", role)
			me := remoteAuthor(t, e)
			mine := []string{
				seedArticle(t, e.remote.db, article.Article{Title: "自分の下書き", Slug: "mine-draft", Status: article.StatusDraft, AuthorID: me}),
				seedArticle(t, e.remote.db, article.Article{Title: "自分の提出", Slug: "mine-review", Status: article.StatusReview, AuthorID: me}),
			}
			seedArticle(t, e.remote.db, article.Article{Title: "ほかの人の下書き", Slug: "others-draft", Status: article.StatusDraft, AuthorID: studentB.ID})
			seedArticle(t, e.remote.db, article.Article{Title: "自分の公開記事", Slug: "mine-live", Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: me})
			own, err := e.local.server.fetchOwnRemoteArticles(t.Context(), e.local.server.loadRemoteConfig())
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, p := range own {
				ids = append(ids, p.ID)
			}
			slices.Sort(ids)
			slices.Sort(mine)
			if !slices.Equal(ids, mine) {
				t.Fatalf("own unpublished articles = %v, want %v", ids, mine)
			}
		})
	}
}
