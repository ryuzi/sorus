package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/image"
	"sorus/internal/mcp"
)

// 公開サーバーのメディアライブラリ・添付資料の PC への取り込み（docs/specs/media-sync-ux.md §2.1）。

// remoteGate は公開サーバーの前に置くプロキシ。down の間はすべての要求を 503 で断る（公開サーバーに届かない代わり）。
// hold で選んだ要求を、返した関数を呼ぶまで待たせる（取得の途中・応答の遅い公開サーバーの再現）。同期 API の action ごとの
// 要求の数も数える。
type remoteGate struct {
	srv   *httptest.Server
	down  atomic.Bool
	mu    sync.Mutex
	holds []remoteGateHold
	calls map[string]int
	// mediaFiles は公開サーバーのメディアライブラリの記録のファイルの取得（handleSyncMediaFile）のパスの、ID の前までの部分。
	mediaFiles string
}

type remoteGateHold struct {
	match   func(path, action string) bool
	release chan struct{}
}

// useRemoteGate はローカル CMS の接続先を、公開サーバーの前に置いた remoteGate にする（トークンは sub・role で発行する）。
func useRemoteGate(e *remoteEnv, sub string, role auth.Role) *remoteGate {
	e.local.t.Helper()
	g := &remoteGate{calls: map[string]int{}, mediaFiles: e.remote.server.cfg.SyncAPIPath + syncMediaFileSegment}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if g.down.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		var req struct {
			Action string `json:"action"`
		}
		_ = json.Unmarshal(body, &req)
		g.mu.Lock()
		if req.Action != "" {
			g.calls[req.Action]++
		}
		var waits []chan struct{}
		for _, h := range g.holds {
			if h.match(r.URL.Path, req.Action) {
				waits = append(waits, h.release)
			}
		}
		g.mu.Unlock()
		for _, ch := range waits {
			select {
			case <-ch:
			case <-r.Context().Done():
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		e.remote.server.Handler().ServeHTTP(w, r)
	}))
	onCleanup(e.local.t, func() {
		g.releaseAll()
		g.srv.Close()
	})
	cfg := remoteConfig{URL: g.srv.URL, SyncPath: e.remote.server.cfg.SyncAPIPath, Token: e.remote.token(sub, role)}
	if err := e.local.server.saveRemoteConfig(cfg); err != nil {
		e.local.t.Fatal(err)
	}
	return g
}

// hold は match に合う要求を待たせ、待たせるのをやめる関数を返す。
func (g *remoteGate) hold(match func(path, action string) bool) func() {
	ch := make(chan struct{})
	g.mu.Lock()
	g.holds = append(g.holds, remoteGateHold{match: match, release: ch})
	g.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			g.holds = slices.DeleteFunc(g.holds, func(h remoteGateHold) bool { return h.release == ch })
			g.mu.Unlock()
			close(ch)
		})
	}
}

func (g *remoteGate) releaseAll() {
	g.mu.Lock()
	holds := g.holds
	g.holds = nil
	g.mu.Unlock()
	for _, h := range holds {
		close(h.release)
	}
}

func (g *remoteGate) callCount(action string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls[action]
}

// holdUploads は公開サーバーの画像・動画のファイルの取得（記事の画像の /uploads/ と、メディアライブラリの記録のファイル）を
// 待たせる。
func (g *remoteGate) holdUploads() func() {
	return g.hold(func(path, _ string) bool {
		return strings.HasPrefix(path, UploadURLPrefix) || strings.HasPrefix(path, g.mediaFiles)
	})
}

// holdAction は公開サーバーの同期 API の action の要求を待たせる。
func (g *remoteGate) holdAction(action string) func() {
	return g.hold(func(_, a string) bool { return a == action })
}

// seedRemoteMedia は公開サーバーのメディアライブラリに、本物の WebP の4サイズのファイルとその記録を置き（AI アプリの
// cms_upload_media の代わり）、記録の ID とファイルを返す。
func seedRemoteMedia(t *testing.T, e *remoteEnv, alt, caption, tags string) (string, []SyncImage) {
	t.Helper()
	images := writeRemoteImages(t, e, 120, 80)
	id, err := newMediaID()
	if err != nil {
		t.Fatal(err)
	}
	paths := make([]string, len(images))
	for i, img := range images {
		paths[i] = filepath.ToSlash(filepath.Join(e.remote.server.cfg.UploadDir, img.Name))
	}
	created := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC).Format(image.TakenAtLayout)
	if _, err := e.remote.db.Exec(`INSERT INTO media (id, filename, path_original, path_large, path_medium, path_small,
			width, height, mime_type, uploaded_by, alt, caption, ai_tags, created_at, taken_at)
		VALUES (?, 'ai-photo.png', ?, ?, ?, ?, 120, 80, 'image/webp', NULL, ?, ?, ?, ?, NULL)`,
		id, paths[0], paths[1], paths[2], paths[3], alt, caption, tags, created); err != nil {
		t.Fatalf("seed remote media: %v", err)
	}
	return id, images
}

// localMediaState は PC のメディアライブラリの記録1件の、取り込みに関わる値。
type localMediaState struct {
	Alt        string         `db:"alt"`
	Caption    string         `db:"caption"`
	AITags     string         `db:"ai_tags"`
	Dirty      int            `db:"local_dirty_meta"`
	UploadedBy sql.NullString `db:"uploaded_by"`
	MimeType   string         `db:"mime_type"`
	Width      int            `db:"width"`
	Height     int            `db:"height"`
	Created    string         `db:"created"`
}

// localMedia は PC の記録 id を読む。無ければ ok は false。
func localMedia(t *testing.T, e *remoteEnv, id string) (localMediaState, bool) {
	t.Helper()
	var m localMediaState
	err := e.local.db.Get(&m, `SELECT alt, caption, ai_tags, local_dirty_meta, uploaded_by, mime_type, width, height,
		strftime('%Y-%m-%d %H:%M:%S', created_at) AS created FROM media WHERE id = ?`, id)
	if err == sql.ErrNoRows {
		return m, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return m, true
}

// tombstone は PC の墓標 id が、公開サーバーで消えたと確かめられているか（remote_deleted_at）を返す。無ければ exists は false。
func tombstone(t *testing.T, e *remoteEnv, id string) (exists, remoteDeleted bool) {
	t.Helper()
	var at sql.NullTime
	err := e.local.db.Get(&at, `SELECT remote_deleted_at FROM media_tombstones WHERE media_id = ?`, id)
	if err == sql.ErrNoRows {
		return false, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true, at.Valid
}

// pickerMedia は PC のメディアピッカー API（/admin/api/media）の応答。
type pickerMedia struct {
	Items []struct {
		ID      string `json:"id"`
		Alt     string `json:"alt"`
		Syncing bool   `json:"syncing"`
	} `json:"items"`
	Syncing bool `json:"syncing"`
}

func (p pickerMedia) item(id string) (int, bool) {
	i := slices.IndexFunc(p.Items, func(it struct {
		ID      string `json:"id"`
		Alt     string `json:"alt"`
		Syncing bool   `json:"syncing"`
	}) bool {
		return it.ID == id
	})
	return i, i >= 0
}

// 公開サーバーの AI アプリが登録した画像・動画の記録を、この PC のメディアライブラリに取り込み、ファイルはバックグラウンドで
// 取得する。登録した人は分からないため空。形の正しくない記録は読み飛ばし、取り込み済みの記録は何度読んでも変えない。
func TestRemoteMediaSyncReceivesNewMediaWithFiles(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "sato", auth.RoleEditor)
	s := e.local.server
	ctx := t.Context()

	photo, images := seedRemoteMedia(t, e, "AI が付けた代替", "AI が付けた説明", "行事, 2026年")
	const videoName = "abcdefghijklmnopqrstuvwxyz.mp4"
	e.remote.writeUpload(videoName, string(testMP4))
	videoPath := filepath.ToSlash(filepath.Join(e.remote.server.cfg.UploadDir, videoName))
	if _, err := e.remote.db.Exec(`INSERT INTO media (id, filename, path_original, path_large, path_medium, path_small,
			mime_type, alt) VALUES ('remote-video', 'clip.mp4', ?, ?, ?, ?, 'video/mp4', '動画')`,
		videoPath, videoPath, videoPath, videoPath); err != nil {
		t.Fatal(err)
	}
	// 同期の名前の形でないファイルだけの記録は、公開サーバーがファイル名を空にして返す。PC は取り込まない。
	if _, err := e.remote.db.Exec(`INSERT INTO media (id, filename, path_original, mime_type)
		VALUES ('remote-odd', 'odd.png', 'uploads/odd.png', 'image/png')`); err != nil {
		t.Fatal(err)
	}

	res, err := s.SyncMediaFromRemote(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Listed != 3 || res.Added != 2 || res.Skipped != 1 || res.Updated != 0 || res.Files != len(images)+1 {
		t.Fatalf("first media sync = %+v, want 2 added, 1 skipped, %d files", res, len(images)+1)
	}
	waitMedia(t, e)
	expectLocalUploads(t, e, images)
	if data, err := os.ReadFile(filepath.Join(e.local.uploadDir, videoName)); err != nil || !bytes.Equal(data, testMP4) {
		t.Fatalf("video on the PC = %q, %v", data, err)
	}
	got, ok := localMedia(t, e, photo)
	if !ok || got.Alt != "AI が付けた代替" || got.Caption != "AI が付けた説明" || got.AITags != "行事, 2026年" ||
		got.UploadedBy.Valid || got.Dirty != 0 || got.MimeType != "image/webp" || got.Width != 120 || got.Height != 80 ||
		got.Created != "2026-03-01 09:00:00" {
		t.Fatalf("received media = %+v (found %v)", got, ok)
	}
	if v, ok := localMedia(t, e, "remote-video"); !ok || v.MimeType != "video/mp4" || v.Alt != "動画" {
		t.Fatalf("received video = %+v (found %v)", v, ok)
	}
	if _, ok := localMedia(t, e, "remote-odd"); ok {
		t.Fatal("a record without a syncable file name was received")
	}

	// 書き手も、取り込んだ画像をメディアピッカーで選べる（ファイルはそろっている）。
	var picker pickerMedia
	expectStatus(t, e.local.loggedIn(studentA).getJSON("/admin/api/media", &picker), http.StatusOK)
	if i, ok := picker.item(photo); !ok || picker.Items[i].Syncing || picker.Items[i].Alt != "AI が付けた代替" {
		t.Fatalf("picker = %+v, want the received photo ready", picker)
	}

	res, err = s.SyncMediaFromRemote(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Added != 0 || res.Updated != 0 || res.Files != 0 || res.Listed != 3 {
		t.Fatalf("second media sync = %+v, want nothing to do", res)
	}
}

// この PC で説明を変えて公開サーバーへ送っていない画像は、公開サーバーの説明で上書きしない（変えていない画像は公開サーバーに
// そろえる）。この PC で消した画像は、公開サーバーに残っていても取り込み直さない。
func TestRemoteMediaSyncKeepsLocalEditsAndDeletedMedia(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "sato", auth.RoleEditor)
	s := e.local.server
	ctx := t.Context()
	edited, _ := seedRemoteMedia(t, e, "元の代替A", "元の説明A", "")
	deleted, deletedImages := seedRemoteMedia(t, e, "元の代替B", "", "")
	untouched, _ := seedRemoteMedia(t, e, "元の代替C", "元の説明C", "春")
	bulk, _ := seedRemoteMedia(t, e, "元の代替D", "", "春")
	if _, err := s.SyncMediaFromRemote(ctx); err != nil {
		t.Fatal(err)
	}
	waitMedia(t, e)

	ed := e.local.loggedIn(chief)
	form := url.Values{"alt": {"PC で直した代替"}, "caption": {"PC で直した説明"}, "ai_tags": {""}}
	expectStatus(t, ed.postJSON("/admin/media/"+edited, form, nil), http.StatusOK)
	if got, _ := localMedia(t, e, edited); got.Dirty != 1 {
		t.Fatalf("edited media = %+v, want local_dirty_meta 1", got)
	}
	// 同じ値で保存し直しても印は変わらない（付いていない画像に付けない）。
	expectStatus(t, ed.postJSON("/admin/media/"+untouched, url.Values{"alt": {"元の代替C"}, "caption": {"元の説明C"},
		"ai_tags": {"春"}}, nil), http.StatusOK)
	if got, _ := localMedia(t, e, untouched); got.Dirty != 0 {
		t.Fatalf("media saved without changes = %+v, want local_dirty_meta 0", got)
	}
	var bulkRes struct {
		Updated int `json:"updated_count"`
	}
	raw, _ := json.Marshal(mediaBulkTagsRequest{MediaIDs: []string{bulk}, AddTags: []string{"PCのタグ"}})
	res := ed.request(http.MethodPost, "/admin/api/media/bulk-tags", bytes.NewReader(raw),
		map[string]string{"Content-Type": "application/json", "Accept": "application/json", "X-CSRF-Token": ed.csrfToken()})
	expectStatus(t, res, http.StatusOK)
	if err := json.Unmarshal([]byte(res.Body), &bulkRes); err != nil || bulkRes.Updated != 1 {
		t.Fatalf("bulk tags = %s (%v)", res.Body, err)
	}
	if got, _ := localMedia(t, e, bulk); got.Dirty != 1 || got.AITags != "春, PCのタグ" {
		t.Fatalf("bulk tagged media = %+v, want local_dirty_meta 1", got)
	}
	adm := e.local.loggedIn(admin)
	expectStatus(t, adm.postJSON("/admin/media/"+deleted+"/delete", url.Values{}, nil), http.StatusOK)
	waitMedia(t, e)
	if exists, remoteDeleted := tombstone(t, e, deleted); !exists || remoteDeleted {
		t.Fatalf("tombstone of the deleted media = %v (remote deleted %v), want a pending tombstone", exists, remoteDeleted)
	}
	// 編集者の招待では公開サーバーの画像を消せないため、公開サーバーには残る。
	if n := e.remote.countRows(`SELECT COUNT(*) FROM media WHERE id = ?`, deleted); n != 1 {
		t.Fatalf("remote media after a delete with an editor invitation = %d, want 1", n)
	}

	// 公開サーバーの AI アプリが説明を直した（cms_update_media の代わり）。
	if _, err := e.remote.db.Exec(`UPDATE media SET alt = 'サーバーで直した代替', caption = 'サーバーで直した説明',
		ai_tags = 'サーバーのタグ'`); err != nil {
		t.Fatal(err)
	}
	got, err := s.SyncMediaFromRemote(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.Updated != 1 || got.Added != 0 || got.Skipped != 1 {
		t.Fatalf("media sync after remote edits = %+v, want 1 updated and the deleted media skipped", got)
	}
	waitMedia(t, e)
	if m, _ := localMedia(t, e, edited); m.Alt != "PC で直した代替" || m.Caption != "PC で直した説明" || m.Dirty != 1 {
		t.Fatalf("media with unsent local edits = %+v, want the PC's description kept", m)
	}
	if m, _ := localMedia(t, e, bulk); m.AITags != "春, PCのタグ" || m.Alt != "元の代替D" {
		t.Fatalf("media with unsent local tags = %+v, want the PC's description kept", m)
	}
	if m, _ := localMedia(t, e, untouched); m.Alt != "サーバーで直した代替" || m.Caption != "サーバーで直した説明" ||
		m.AITags != "サーバーのタグ" || m.Dirty != 0 {
		t.Fatalf("media without local edits = %+v, want the publish server's description", m)
	}
	if _, ok := localMedia(t, e, deleted); ok {
		t.Fatal("media deleted on this PC came back from the publish server")
	}
	for _, img := range deletedImages {
		if _, err := os.Stat(filepath.Join(e.local.uploadDir, img.Name)); err == nil {
			t.Errorf("file %s of the deleted media was downloaded again", img.Name)
		}
	}
}

// 管理者の招待なら、この PC で消した画像を公開サーバーからも消す。公開サーバーに届かなかったときは墓標を残し、次の取り込みで
// 送り直す。どちらのときも、消した画像は取り込み直さない。
func TestRemoteMediaSyncDeletesOnPublishServer(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "root", auth.RoleAdmin)
	gate := useRemoteGate(e, "root", auth.RoleAdmin)
	s := e.local.server
	ctx := t.Context()
	first, _ := seedRemoteMedia(t, e, "1枚目", "", "")
	second, _ := seedRemoteMedia(t, e, "2枚目", "", "")
	if _, err := s.SyncMediaFromRemote(ctx); err != nil {
		t.Fatal(err)
	}
	waitMedia(t, e)
	adm := e.local.loggedIn(admin)

	expectStatus(t, adm.postJSON("/admin/media/"+first+"/delete", url.Values{}, nil), http.StatusOK)
	waitMedia(t, e)
	if n := e.remote.countRows(`SELECT COUNT(*) FROM media WHERE id = ?`, first); n != 0 {
		t.Fatal("media deleted on the PC was not deleted on the publish server")
	}
	if exists, remoteDeleted := tombstone(t, e, first); !exists || !remoteDeleted {
		t.Fatalf("tombstone after the remote delete = %v (remote deleted %v)", exists, remoteDeleted)
	}

	// 公開サーバーに届かない間に消した画像は、墓標を残して送り直す。
	gate.down.Store(true)
	expectStatus(t, adm.postJSON("/admin/media/"+second+"/delete", url.Values{}, nil), http.StatusOK)
	waitMedia(t, e)
	if exists, remoteDeleted := tombstone(t, e, second); !exists || remoteDeleted {
		t.Fatalf("tombstone while offline = %v (remote deleted %v), want pending", exists, remoteDeleted)
	}
	if n := e.remote.countRows(`SELECT COUNT(*) FROM media WHERE id = ?`, second); n != 1 {
		t.Fatal("the publish server changed while it was unreachable")
	}
	gate.down.Store(false)
	res, err := s.SyncMediaFromRemote(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 1 || res.Added != 0 {
		t.Fatalf("media sync after reconnecting = %+v, want the pending delete resent", res)
	}
	if n := e.remote.countRows(`SELECT COUNT(*) FROM media WHERE id = ?`, second); n != 0 {
		t.Fatal("the pending delete was not resent to the publish server")
	}
	if _, remoteDeleted := tombstone(t, e, second); !remoteDeleted {
		t.Fatal("the resent delete was not recorded")
	}
	if gate.callCount(SyncActionDeleteMedia) != 2 {
		t.Fatalf("delete_media requests = %d, want 2", gate.callCount(SyncActionDeleteMedia))
	}
	// 確かめ終えた墓標は送り直さない。
	if res, err := s.SyncMediaFromRemote(ctx); err != nil || res.Deleted != 0 || gate.callCount(SyncActionDeleteMedia) != 2 {
		t.Fatalf("media sync with no pending deletes = %+v, %v, delete_media requests %d", res, err, gate.callCount(SyncActionDeleteMedia))
	}
}

// 送っていない説明の印は、sync_media で公開サーバーが保存したときに外す。送った後にこの PC で変えた説明は、まだ送っていない
// ため印を残す。印を外した画像は、公開サーバーの AI アプリが直した説明を取り込む。
func TestRemoteMediaSyncClearsDirtyAfterSendingDescriptions(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "root", auth.RoleAdmin)
	s := e.local.server
	ctx := t.Context()
	adm := e.local.loggedIn(admin)
	up := adm.mustUpload("gate.png", "正門", "")
	expectStatus(t, adm.postJSON("/admin/media/"+up.ID, url.Values{"alt": {"春の正門"}, "caption": {""},
		"ai_tags": {"学校"}}, nil), http.StatusOK)
	if got, _ := localMedia(t, e, up.ID); got.Dirty != 1 {
		t.Fatalf("tagged media = %+v, want local_dirty_meta 1", got)
	}
	cfg := s.loadRemoteConfig()
	if _, err := s.pushRemoteMedia(ctx, cfg, []string{"学校"}, 0); err != nil {
		t.Fatal(err)
	}
	if got, _ := localMedia(t, e, up.ID); got.Dirty != 0 {
		t.Fatalf("media after sync_media = %+v, want local_dirty_meta 0", got)
	}

	// 送ったときの説明と、今の説明が違えば印を外さない。
	expectStatus(t, adm.postJSON("/admin/media/"+up.ID, url.Values{"alt": {"夏の正門"}, "caption": {""},
		"ai_tags": {"学校"}}, nil), http.StatusOK)
	s.clearMediaMetaDirty(ctx, cfg, []SyncMedia{{ID: up.ID, Alt: "春の正門", AITags: "学校"}}, []string{up.ID})
	if got, _ := localMedia(t, e, up.ID); got.Dirty != 1 {
		t.Fatalf("media changed after sending = %+v, want local_dirty_meta kept", got)
	}
	if _, err := s.pushRemoteMedia(ctx, cfg, []string{"学校"}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := e.remote.db.Exec(`UPDATE media SET caption = 'AI が付けた説明' WHERE id = ?`, up.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncMediaFromRemote(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ := localMedia(t, e, up.ID); got.Alt != "夏の正門" || got.Caption != "AI が付けた説明" || got.Dirty != 0 {
		t.Fatalf("sent media after a remote edit = %+v, want the publish server's caption", got)
	}
}

// remoteMediaState は公開サーバーのメディアライブラリの記録1件の値。
type remoteMediaState struct {
	Alt        string         `db:"alt"`
	Caption    string         `db:"caption"`
	AITags     string         `db:"ai_tags"`
	Paths      string         `db:"paths"`
	UploadedBy sql.NullString `db:"uploaded_by"`
	Created    string         `db:"created"`
	Size       string         `db:"size"`
}

// remoteMedia は公開サーバーの記録 id を読む。
func remoteMedia(t *testing.T, e *remoteEnv, id string) remoteMediaState {
	t.Helper()
	var m remoteMediaState
	if err := e.remote.db.Get(&m, `SELECT alt, caption, ai_tags, uploaded_by,
			path_original || ' ' || path_large || ' ' || path_medium || ' ' || path_small AS paths,
			strftime('%Y-%m-%d %H:%M:%S', created_at) AS created, width || 'x' || height || ' ' || mime_type AS size
		FROM media WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	return m
}

// この PC で変えたタグの無い画像の代替テキスト・キャプション（管理画面・この PC の AI アプリ）は、メディアライブラリの取り込みで
// 公開サーバーへ送り、保存されたら送っていない印を外す。公開サーバーの記録のファイルの場所・寸法・登録した人などは変えない。
// 印を外した画像は、その後に公開サーバーで直された説明を取り込む。タグの付いた画像の説明と、この PC で付けたタグは読者に見える
// （フォトギャラリーに出る）ため取り込みでは送らず（「サイトに反映」で送る）、印を残す。
func TestRemoteMediaSyncSendsUntaggedDescriptions(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "sato", auth.RoleEditor)
	gate := useRemoteGate(e, "sato", auth.RoleEditor)
	s := e.local.server
	ctx := t.Context()
	plain, _ := seedRemoteMedia(t, e, "元の代替A", "元の説明A", "")
	viaAI, _ := seedRemoteMedia(t, e, "元の代替B", "", "")
	tagged, _ := seedRemoteMedia(t, e, "元の代替C", "", "春")
	newTag, _ := seedRemoteMedia(t, e, "元の代替D", "", "")
	if _, err := s.SyncMediaFromRemote(ctx); err != nil {
		t.Fatal(err)
	}
	waitMedia(t, e)
	before := map[string]remoteMediaState{}
	for _, id := range []string{plain, viaAI, tagged, newTag} {
		before[id] = remoteMedia(t, e, id)
	}

	ed := e.local.loggedIn(chief)
	expectStatus(t, ed.postJSON("/admin/media/"+plain, url.Values{"alt": {"PC で直した代替"}, "caption": {"PC で直した説明"},
		"ai_tags": {""}}, nil), http.StatusOK)
	aiAlt := "PC の AI アプリが付けた代替"
	if _, err := s.mcpUpdateMedia(ctx, viaAI, mcp.MediaUpdate{Alt: &aiAlt}); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, ed.postJSON("/admin/media/"+tagged, url.Values{"alt": {"PC で直した代替C"}, "caption": {""},
		"ai_tags": {"春"}}, nil), http.StatusOK)
	expectStatus(t, ed.postJSON("/admin/media/"+newTag, url.Values{"alt": {"元の代替D"}, "caption": {""},
		"ai_tags": {"夏"}}, nil), http.StatusOK)
	for _, id := range []string{plain, viaAI, tagged, newTag} {
		if m, _ := localMedia(t, e, id); m.Dirty != 1 {
			t.Fatalf("edited media %s = %+v, want local_dirty_meta 1", id, m)
		}
	}

	res, err := s.SyncMediaFromRemote(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Sent != 2 || res.Updated != 0 || gate.callCount(SyncActionSyncMedia) != 1 {
		t.Fatalf("media sync = %+v with %d sync_media requests, want the 2 untagged descriptions sent at once",
			res, gate.callCount(SyncActionSyncMedia))
	}
	for id, want := range map[string][2]string{plain: {"PC で直した代替", "PC で直した説明"}, viaAI: {aiAlt, ""}} {
		got := remoteMedia(t, e, id)
		sent := before[id]
		sent.Alt, sent.Caption = want[0], want[1]
		if got != sent {
			t.Errorf("publish server media %s = %+v, want %+v", id, got, sent)
		}
		if m, _ := localMedia(t, e, id); m.Dirty != 0 || m.Alt != want[0] || m.Caption != want[1] {
			t.Errorf("PC media %s after sending = %+v, want local_dirty_meta 0", id, m)
		}
	}
	for id, want := range map[string]string{tagged: "春", newTag: "夏"} {
		if got := remoteMedia(t, e, id); got != before[id] {
			t.Errorf("publish server media %s = %+v, want unchanged %+v", id, got, before[id])
		}
		if m, _ := localMedia(t, e, id); m.Dirty != 1 || m.AITags != want {
			t.Errorf("PC media %s = %+v, want its unsent tags kept for the reflect", id, m)
		}
	}

	// 公開サーバーで直された説明は、印を外した画像なら取り込む。送るものが無ければ sync_media を送らない。
	if _, err := e.remote.db.Exec(`UPDATE media SET caption = 'サーバーで直した説明' WHERE id = ?`, plain); err != nil {
		t.Fatal(err)
	}
	res, err = s.SyncMediaFromRemote(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Sent != 0 || res.Updated != 1 || gate.callCount(SyncActionSyncMedia) != 1 {
		t.Fatalf("media sync after a remote edit = %+v with %d sync_media requests, want 1 updated and nothing sent",
			res, gate.callCount(SyncActionSyncMedia))
	}
	if m, _ := localMedia(t, e, plain); m.Alt != "PC で直した代替" || m.Caption != "サーバーで直した説明" || m.Dirty != 0 {
		t.Fatalf("PC media after a remote edit = %+v, want the publish server's caption", m)
	}
}

// 取り込みの途中に一覧を読み直すとき（media.js の refreshResults）、残すカードも、読み直した一覧の説明・タグ・使用数
// （data-*）と、タグ・代替テキストの警告・使用数の表示にそろえる（選択と詳細ダイアログを保つため要素は同じまま）。
func TestRemoteMediaSyncRefreshUpdatesKeptCards(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	js := env.newClient().get("/static/js/media.js")
	expectStatus(t, js, http.StatusOK)
	expectContains(t, js.Body,
		"function refreshCard(card, fresh) {",
		"if (a.name.indexOf('data-') === 0) card.setAttribute(a.name, a.value);",
		"if (wasSyncing !== nowSyncing || !el.hasAttribute('data-media-preview')) el.remove();",
		"if (thumb) thumb.alt = card.dataset.alt;",
		"refreshCard(card, freshCard);\n        return card.parentElement;",
	)
}

// 送れなかった説明は印を残し、公開サーバーの説明で上書きしない（次の取り込みで送り直す）。書き手の招待は sync_media を使えない
// ため送らず、この PC の説明を残す。
func TestRemoteMediaSyncKeepsDescriptionsItCannotSend(t *testing.T) {
	t.Parallel()
	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		e := newPCUXEnv(t, "sato", auth.RoleEditor)
		proxy := e.useMediaProxy("sato", auth.RoleEditor, true)
		s := e.local.server
		ctx := t.Context()
		id, _ := seedRemoteMedia(t, e, "元の代替", "", "")
		if _, err := s.SyncMediaFromRemote(ctx); err != nil {
			t.Fatal(err)
		}
		waitMedia(t, e)
		expectStatus(t, e.local.loggedIn(chief).postJSON("/admin/media/"+id, url.Values{"alt": {"PC で直した代替"},
			"caption": {""}, "ai_tags": {""}}, nil), http.StatusOK)
		res, err := s.SyncMediaFromRemote(ctx)
		if err != nil {
			t.Fatalf("media sync with a refused sync_media = %v, want the library received", err)
		}
		if res.Sent != 0 || res.Listed != 1 || proxy.mediaCalls.Load() != 1 {
			t.Fatalf("media sync = %+v with %d sync_media requests, want 1 refused request", res, proxy.mediaCalls.Load())
		}
		if m, _ := localMedia(t, e, id); m.Dirty != 1 || m.Alt != "PC で直した代替" {
			t.Fatalf("PC media after a refused sync_media = %+v, want the unsent description kept", m)
		}
		if got := remoteMedia(t, e, id); got.Alt != "元の代替" {
			t.Fatalf("publish server media = %+v, want unchanged", got)
		}
	})
	t.Run("writer", func(t *testing.T) {
		t.Parallel()
		e := newPCUXEnv(t, "yamada", auth.RoleWriter)
		gate := useRemoteGate(e, "yamada", auth.RoleWriter)
		s := e.local.server
		ctx := t.Context()
		own, _ := seedRemoteMedia(t, e, "元の代替", "", "")
		if _, err := e.remote.db.Exec(`UPDATE media SET uploaded_by = ? WHERE id = ?`, remoteAuthor(t, e), own); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SyncMediaFromRemote(ctx); err != nil {
			t.Fatal(err)
		}
		waitMedia(t, e)
		expectStatus(t, e.local.loggedIn(chief).postJSON("/admin/media/"+own, url.Values{"alt": {"PC で直した代替"},
			"caption": {"PC で直した説明"}, "ai_tags": {""}}, nil), http.StatusOK)
		if _, err := e.remote.db.Exec(`UPDATE media SET caption = 'サーバーで直した説明' WHERE id = ?`, own); err != nil {
			t.Fatal(err)
		}
		res, err := s.SyncMediaFromRemote(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if res.Sent != 0 || res.Listed != 1 || gate.callCount(SyncActionSyncMedia) != 0 {
			t.Fatalf("writer media sync = %+v with %d sync_media requests, want nothing sent", res, gate.callCount(SyncActionSyncMedia))
		}
		if m, _ := localMedia(t, e, own); m.Dirty != 1 || m.Alt != "PC で直した代替" || m.Caption != "PC で直した説明" {
			t.Fatalf("writer PC media = %+v, want the unsent description kept", m)
		}
		if got := remoteMedia(t, e, own); got.Alt != "元の代替" || got.Caption != "サーバーで直した説明" {
			t.Fatalf("publish server media = %+v, want unchanged by the writer", got)
		}
	})
}

// メディアライブラリ・メディアピッカーを開くと、公開サーバーの新しい画像を取り込んでから一覧を返す。画像のファイルを取得して
// いる途中は syncing で知らせる。続けて開いた画面では取り込み直さない。
func TestRemoteMediaSyncOnOpeningMediaLibrary(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "sato", auth.RoleEditor)
	gate := useRemoteGate(e, "sato", auth.RoleEditor)
	photo, images := seedRemoteMedia(t, e, "AI の写真", "", "")
	release := gate.holdUploads()
	defer release()
	ed := e.local.loggedIn(chief)

	var picker pickerMedia
	expectStatus(t, ed.getJSON("/admin/api/media", &picker), http.StatusOK)
	i, ok := picker.item(photo)
	if !ok || !picker.Items[i].Syncing || !picker.Syncing {
		t.Fatalf("picker while the files are downloading = %+v, want the photo marked syncing", picker)
	}
	page := ed.get("/admin/media")
	expectStatus(t, page, http.StatusOK)
	release()
	waitMedia(t, e)
	expectLocalUploads(t, e, images)

	picker = pickerMedia{}
	expectStatus(t, ed.getJSON("/admin/api/media", &picker), http.StatusOK)
	if i, ok := picker.item(photo); !ok || picker.Items[i].Syncing || picker.Syncing {
		t.Fatalf("picker after the download = %+v, want the photo ready", picker)
	}
	if n := gate.callCount(SyncActionFetchMedia); n != 1 {
		t.Fatalf("fetch_media requests = %d, want 1 (pages opened in a row read the media library once)", n)
	}
}

// 公開サーバーに届かない・応答が遅いときも、メディアライブラリとメディアピッカーはこの PC の画像で開く（失敗にしない）。
// 応答の遅い取り込みはバックグラウンドで続け、終わると一覧に出る。
func TestRemoteMediaSyncNeverBlocksMediaLibrary(t *testing.T) {
	t.Parallel()
	t.Run("offline", func(t *testing.T) {
		t.Parallel()
		e := newPCUXEnv(t, "sato", auth.RoleEditor)
		gate := useRemoteGate(e, "sato", auth.RoleEditor)
		ed := e.local.loggedIn(chief)
		local := ed.mustUpload("local.png", "この PC の写真", "")
		seedRemoteMedia(t, e, "届かない写真", "", "")
		gate.down.Store(true)
		expectStatus(t, ed.get("/admin/media"), http.StatusOK)
		var picker pickerMedia
		expectStatus(t, ed.getJSON("/admin/api/media", &picker), http.StatusOK)
		if _, ok := picker.item(local.ID); !ok || len(picker.Items) != 1 {
			t.Fatalf("picker while offline = %+v, want only the PC's photo", picker)
		}
	})
	t.Run("slow", func(t *testing.T) {
		t.Parallel()
		e := newPCUXEnv(t, "sato", auth.RoleEditor)
		gate := useRemoteGate(e, "sato", auth.RoleEditor)
		ed := e.local.loggedIn(chief)
		local := ed.mustUpload("local.png", "この PC の写真", "")
		photo, _ := seedRemoteMedia(t, e, "遅れて届く写真", "", "")
		release := gate.holdAction(SyncActionFetchMedia)
		defer release()
		start := time.Now()
		var picker pickerMedia
		expectStatus(t, ed.getJSON("/admin/api/media", &picker), http.StatusOK)
		if elapsed := time.Since(start); elapsed > remoteMediaViewWait+10*time.Second {
			t.Fatalf("picker waited %v for a slow publish server", elapsed)
		}
		if _, ok := picker.item(local.ID); !ok || !picker.Syncing {
			t.Fatalf("picker while the media library is still loading = %+v, want the PC's photo and syncing", picker)
		}
		if _, ok := picker.item(photo); ok {
			t.Fatal("picker listed a photo that was not received yet")
		}
		release()
		waitMedia(t, e)
		picker = pickerMedia{}
		expectStatus(t, ed.getJSON("/admin/api/media", &picker), http.StatusOK)
		if _, ok := picker.item(photo); !ok || picker.Syncing {
			t.Fatalf("picker after the slow media library arrived = %+v, want the received photo", picker)
		}
	})
}

// 閲覧制限（Basic 認証）を有効にした公開サーバーでも、書き手の招待の PC は、自分の画像・公開されている画像の記録とファイルを
// メディアライブラリに取り込み、メディアピッカーで「準備中」のまま残らない（ファイルは閲覧用のパスワードの代わりに招待の
// トークンで、同期のメディアのファイルの取得から受け取る）。ほかの人の公開前の画像は記録もファイルも受け取らず、記録の ID を
// 指してファイルを取得しようとしても公開サーバーが断る。
func TestRemoteMediaSyncWriterThroughBasicAuth(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	s := e.local.server
	ctx := t.Context()

	own, ownImages := seedRemoteMedia(t, e, "自分の写真", "", "")
	if _, err := e.remote.db.Exec(`UPDATE media SET uploaded_by = ? WHERE id = ?`, remoteAuthor(t, e), own); err != nil {
		t.Fatal(err)
	}
	published, publishedImages := seedRemoteMedia(t, e, "公開記事の写真", "", "")
	draft, draftImages := seedRemoteMedia(t, e, "人の下書きの写真", "", "")
	seedArticle(t, e.remote.db, article.Article{Title: "公開記事", Slug: "published-photo", Status: article.StatusPublished,
		PublishedAt: ago(time.Hour), AuthorID: chief.ID, ContentMarkdown: "![](/uploads/" + publishedImages[1].Name + ")"})
	seedArticle(t, e.remote.db, article.Article{Title: "人の下書き", Slug: "draft-photo", Status: article.StatusDraft,
		AuthorID: chief.ID, ContentMarkdown: "![](/uploads/" + draftImages[1].Name + ")"})
	hash, err := auth.HashPassword(testBasicAuthPass)
	if err != nil {
		t.Fatal(err)
	}
	e.remote.server.setBasicAuth(basicAuthSettings{Enabled: true, User: testBasicAuthUser, PassHash: hash})
	if !e.remote.server.basicAuthActive() {
		t.Fatal("basic auth is not active on the publish server")
	}

	res, err := s.SyncMediaFromRemote(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Listed != 2 || res.Added != 2 || res.Files != len(ownImages)+len(publishedImages) {
		t.Fatalf("media sync = %+v, want the writer's photo and the published photo with %d files", res, len(ownImages)+len(publishedImages))
	}
	waitMedia(t, e)
	expectLocalUploads(t, e, ownImages)
	expectLocalUploads(t, e, publishedImages)
	for _, img := range ownImages {
		if data, err := os.ReadFile(filepath.Join(e.local.uploadDir, img.Name)); err != nil || !bytes.Equal(data, img.Data) {
			t.Errorf("file %s on the PC differs from the publish server (%v)", img.Name, err)
		}
	}
	var picker pickerMedia
	expectStatus(t, e.local.loggedIn(studentA).getJSON("/admin/api/media", &picker), http.StatusOK)
	for _, id := range []string{own, published} {
		if i, ok := picker.item(id); !ok || picker.Items[i].Syncing {
			t.Fatalf("picker = %+v, want %s ready", picker, id)
		}
	}

	if _, ok := localMedia(t, e, draft); ok {
		t.Error("received the record of another person's unpublished photo")
	}
	dst := filepath.Join(e.local.uploadDir, draftImages[0].Name)
	err = s.downloadRemoteMediaFile(ctx, s.loadRemoteConfig(), draft, draftImages[0].Name, dst)
	if err == nil || !strings.Contains(err.Error(), "status 403") {
		t.Fatalf("fetching another person's unpublished photo = %v, want 403", err)
	}
	for _, img := range draftImages {
		if _, err := os.Stat(filepath.Join(e.local.uploadDir, img.Name)); !os.IsNotExist(err) {
			t.Errorf("file %s of another person's unpublished photo is on the PC (%v)", img.Name, err)
		}
	}
}

// 公開済みの記事の同期（記事一覧を開いたとき）でも、メディアライブラリを取り込む。記事の画像もメディアピッカーで選べる。
func TestRemoteSyncEnginePublishedSyncReceivesMediaLibrary(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	s := e.local.server
	photo, images := seedRemoteMedia(t, e, "記事の写真", "", "")
	seedArticle(t, e.remote.db, article.Article{Title: "写真の記事", Slug: "photo-article",
		ContentMarkdown: "![記事の写真](/uploads/" + images[1].Name + ")", Status: article.StatusPublished,
		PublishedAt: ago(time.Hour), AuthorID: chief.ID})
	res, err := s.SyncPublishedFromRemote(t.Context(), authUser(studentA))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Received) != 1 {
		t.Fatalf("published sync = %+v", res)
	}
	waitMedia(t, e)
	expectLocalUploads(t, e, images)
	if m, ok := localMedia(t, e, photo); !ok || m.Alt != "記事の写真" {
		t.Fatalf("media of the published article = %+v (found %v), want it in the media library", m, ok)
	}
}

// remoteAttachmentFile は公開サーバーの記事 articleID に資料を添える（AI アプリの cms_add_attachment と同じ検査と保存）。
func remoteAttachmentFile(t *testing.T, e *remoteEnv, articleID, userID, name string, data []byte) string {
	t.Helper()
	att, err := e.remote.server.storeAttachment(name, bytes.NewReader(data), int64(len(data)), articleID, userID, nil)
	if err != nil {
		t.Fatalf("attach %s on the publish server: %v", name, err)
	}
	return att.ID
}

// localAttachment は PC の添付資料 id の記録。
type localAttachmentRow struct {
	ArticleID  string `db:"article_id"`
	Filename   string `db:"filename"`
	FilePath   string `db:"file_path"`
	FileSize   int64  `db:"file_size"`
	MimeType   string `db:"mime_type"`
	UploadedBy string `db:"uploaded_by"`
}

func localAttachment(t *testing.T, e *remoteEnv, id string) (localAttachmentRow, bool) {
	t.Helper()
	var a localAttachmentRow
	err := e.local.db.Get(&a, `SELECT article_id, filename, file_path, file_size, mime_type, uploaded_by FROM attachments WHERE id = ?`, id)
	if err == sql.ErrNoRows {
		return a, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return a, true
}

// 公開サーバーの AI アプリが下書きに添えた資料は、PC でその記事を開いた瞬間に取り込み、添付資料の一覧に出す。この PC で
// 消した資料は、公開サーバーに残っていても取り込み直さない。公開サーバーで後から添えた資料は取り込む。
func TestSyncAttachmentReceivedWhenOpeningArticle(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	s := e.local.server
	ctx := t.Context()
	me := remoteAuthor(t, e)
	id := seedArticle(t, e.remote.db, article.Article{Title: "AI と書いた下書き", Slug: "ai-draft",
		ContentMarkdown: "資料を添えました", Status: article.StatusDraft, AuthorID: me})
	first := remoteAttachmentFile(t, e, id, me, "配布資料.pdf", pdfData)

	user := authUser(studentA)
	res, err := s.AutoReceiveForEdit(ctx, id, user)
	if err != nil || res.Status != AutoReceiveOK || !res.Received {
		t.Fatalf("AutoReceiveForEdit = %+v, %v", res, err)
	}
	got, ok := localAttachment(t, e, first)
	if !ok || got.ArticleID != id || got.Filename != "配布資料.pdf" || got.MimeType != "application/pdf" ||
		got.FileSize != int64(len(pdfData)) || got.UploadedBy != studentA.ID || got.FilePath != first+".pdf" {
		t.Fatalf("received attachment = %+v (found %v)", got, ok)
	}
	if data, err := os.ReadFile(filepath.Join(s.cfg.AttachmentDir, got.FilePath)); err != nil || !bytes.Equal(data, pdfData) {
		t.Fatalf("attachment file on the PC = %q, %v", data, err)
	}
	edit := e.local.loggedIn(studentA).get("/admin/articles/" + id + "/edit")
	expectStatus(t, edit, http.StatusOK)
	if !strings.Contains(edit.Body, "配布資料.pdf") {
		t.Fatal("the received attachment is not listed on the edit page")
	}

	// この PC で消した資料は戻さない。公開サーバーで後から添えた資料は取り込む。
	if removed, err := s.removeAttachment(ctx, s.echo.Logger, id, first, nil); err != nil || !removed {
		t.Fatalf("remove attachment: %v, %v", removed, err)
	}
	second := remoteAttachmentFile(t, e, id, me, "追加の表.csv", []byte("名前,点数\n山田,90\n"))
	if res, err := s.AutoReceiveForEdit(ctx, id, user); err != nil || res.Status != AutoReceiveOK {
		t.Fatalf("AutoReceiveForEdit again = %+v, %v", res, err)
	}
	if _, ok := localAttachment(t, e, first); ok {
		t.Fatal("an attachment deleted on this PC came back from the publish server")
	}
	if got, ok := localAttachment(t, e, second); !ok || got.Filename != "追加の表.csv" || got.MimeType != "text/csv" {
		t.Fatalf("attachment added later on the publish server = %+v (found %v)", got, ok)
	}

	// 公開サーバーからも消えた資料は覚えておかない。
	if _, err := e.remote.db.Exec(`DELETE FROM attachments WHERE id = ?`, first); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncAttachmentsFromRemote(ctx, s.loadRemoteConfig(), id, studentA.ID); err != nil {
		t.Fatal(err)
	}
	if shared := s.sharedRemoteAttachments(id); !slices.Equal(shared, []string{second}) {
		t.Fatalf("shared attachments = %v, want only %s", shared, second)
	}
}

// 公開済みの記事を同期で作った・置き換えたときも、その記事の添付資料を取り込む。取り込む利用者がこの PC にいなければ、
// 記事の執筆者を登録者にする。
func TestSyncAttachmentReceivedWithPublishedSync(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "sato", auth.RoleEditor)
	s := e.local.server
	ctx := t.Context()
	id := seedArticle(t, e.remote.db, article.Article{Title: "資料つきのお知らせ", Slug: "notice",
		ContentMarkdown: "資料をご覧ください", Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: chief.ID})
	att := remoteAttachmentFile(t, e, id, chief.ID, "お知らせ.pdf", pdfData)
	res, err := s.SyncPublishedFromRemote(ctx, authUser(chief))
	if err != nil || !slices.Contains(res.Received, id) || res.Attachments != 1 {
		t.Fatalf("published sync = %+v, %v", res, err)
	}
	waitMedia(t, e)
	if got, ok := localAttachment(t, e, att); !ok || got.ArticleID != id || got.UploadedBy != chief.ID {
		t.Fatalf("attachment of the published article = %+v (found %v)", got, ok)
	}

	later := remoteAttachmentFile(t, e, id, chief.ID, "追記.pdf", pdfData)
	if _, err := s.SyncAttachmentsFromRemote(ctx, s.loadRemoteConfig(), id, "no-such-user"); err != nil {
		t.Fatal(err)
	}
	author := e.local.mustGetArticle(id).AuthorID
	if got, ok := localAttachment(t, e, later); !ok || got.UploadedBy != author {
		t.Fatalf("attachment received for a missing user = %+v (found %v), want the article author %s", got, ok, author)
	}
}

// 公開サーバーから届く資料も、管理画面の添付と同じ検査をする。形式の合わない資料・実行ファイルは保存しない。
func TestSyncAttachmentRejectsUnsafeFiles(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "sato", auth.RoleEditor)
	s := e.local.server
	ctx := t.Context()
	id := seedArticle(t, e.remote.db, article.Article{Title: "危ない資料", Slug: "unsafe",
		ContentMarkdown: "本文", Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: chief.ID})
	if _, err := s.SyncPublishedFromRemote(ctx, authUser(chief)); err != nil {
		t.Fatal(err)
	}
	waitMedia(t, e)
	for _, f := range []struct{ id, name, stored string }{
		{"0123456789abcdef0123456789abcdef", "見せかけ.pdf", "0123456789abcdef0123456789abcdef.pdf"},
		{"fedcba9876543210fedcba9876543210", "tool.exe", "fedcba9876543210fedcba9876543210.exe"},
	} {
		if err := os.WriteFile(filepath.Join(e.remote.server.cfg.AttachmentDir, f.stored), []byte("MZ\x90\x00 executable"), 0o640); err != nil {
			t.Fatal(err)
		}
		if _, err := e.remote.db.Exec(`INSERT INTO attachments (id, article_id, filename, file_path, file_size, mime_type, uploaded_by)
			VALUES (?, ?, ?, ?, 15, 'application/pdf', ?)`, f.id, id, f.name, f.stored, chief.ID); err != nil {
			t.Fatal(err)
		}
	}
	res, err := s.SyncAttachmentsFromRemote(ctx, s.loadRemoteConfig(), id, chief.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Listed != 2 || res.Failed != 2 || len(res.Received) != 0 {
		t.Fatalf("receiving unsafe attachments = %+v, want both refused", res)
	}
	if n := e.local.countRows(`SELECT COUNT(*) FROM attachments WHERE article_id = ?`, id); n != 0 {
		t.Fatalf("unsafe attachments saved on the PC = %d", n)
	}
	entries, _ := os.ReadDir(s.cfg.AttachmentDir)
	if len(entries) != 0 {
		t.Fatalf("files left in the attachment folder: %v", entries)
	}
}

// この PC から送った添付資料を消したときも、消したことを送る前に公開サーバーから取り込み直さない。
func TestSyncAttachmentNotReceivedAfterDeletingSentAttachment(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "sato", auth.RoleEditor)
	s := e.local.server
	ctx := t.Context()
	id := seedArticle(t, e.remote.db, article.Article{Title: "PC で資料を添える記事", Slug: "pc-attach",
		ContentMarkdown: "本文", Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: chief.ID})
	if _, err := s.SyncPublishedFromRemote(ctx, authUser(chief)); err != nil {
		t.Fatal(err)
	}
	waitMedia(t, e)
	att := e.local.loggedIn(chief).mustAttach(id, "PCの資料.pdf", pdfData)
	cfg := s.loadRemoteConfig()
	if _, err := s.pushRemoteAttachments(ctx, cfg, e.local.mustGetArticle(id), nil); err != nil {
		t.Fatal(err)
	}
	if n := e.remote.countRows(`SELECT COUNT(*) FROM attachments WHERE id = ?`, att.ID); n != 1 {
		t.Fatal("the attachment was not sent to the publish server")
	}
	if removed, err := s.removeAttachment(ctx, s.echo.Logger, id, att.ID, nil); err != nil || !removed {
		t.Fatalf("remove attachment: %v, %v", removed, err)
	}
	res, err := s.SyncAttachmentsFromRemote(ctx, cfg, id, chief.ID)
	if err != nil || len(res.Received) != 0 {
		t.Fatalf("receiving after deleting a sent attachment = %+v, %v", res, err)
	}
	if _, ok := localAttachment(t, e, att.ID); ok {
		t.Fatal("an attachment deleted on this PC came back before the delete was sent")
	}
}

// 公開サーバーに記事が無い・届かないときは、添付資料の取り込みは何もしない（記事を開く操作を失敗にしない）。
func TestSyncAttachmentSkipsUnknownArticles(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "sato", auth.RoleEditor)
	s := e.local.server
	id := seedArticle(t, e.local.db, article.Article{Title: "この PC だけの記事", Slug: "pc-only", ContentMarkdown: "本文",
		Status: article.StatusDraft, AuthorID: chief.ID})
	res, err := s.SyncAttachmentsFromRemote(t.Context(), s.loadRemoteConfig(), id, chief.ID)
	if err != nil || res.Listed != 0 || len(res.Received) != 0 {
		t.Fatalf("receiving attachments of a PC-only article = %+v, %v", res, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if res, err := s.AutoReceiveForEdit(ctx, id, authUser(chief)); err != nil || res.Status != AutoReceiveNotFound {
		t.Fatalf("AutoReceiveForEdit of a PC-only article = %+v, %v", res, err)
	}
}
