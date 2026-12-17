package server

import (
	"net/http"
	"testing"

	"sorus/internal/auth"
	"sorus/internal/mcp"
)

func TestMediaUISyncPlaceholders(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "sato", auth.RoleEditor)
	gate := useRemoteGate(e, "sato", auth.RoleEditor)
	id, _ := seedRemoteMedia(t, e, "後から届く写真", "", "")
	releaseList := gate.holdAction(SyncActionFetchMedia)
	defer releaseList()
	releaseUploads := gate.holdUploads()
	defer releaseUploads()
	ed := e.local.loggedIn(chief)

	page := ed.get("/admin/media")
	expectStatus(t, page, http.StatusOK)
	expectNotContains(t, tagWithID(t, page.Body, "media-sync-status"), "hidden")
	if n := countCards(page.Body); n != 0 {
		t.Fatalf("cards before receiving the library = %d, want 0", n)
	}
	picker := ed.get("/admin/articles/new")
	expectStatus(t, picker, http.StatusOK)
	expectContains(t, picker.Body, `id="media-picker-preview-pending"`, `id="media-picker-selected-pending"`)

	ready := ed.mustUpload("ready.png", "このPCの写真", "")
	releaseList()
	var list mediaListResponse
	expectStatus(t, ed.getJSON("/admin/api/media", &list), http.StatusOK)
	var pending mediaItem
	for _, item := range list.Items {
		if item.ID == id {
			pending = item
		}
	}
	if !list.Syncing || !pending.Syncing || pending.URL == "" || pending.Markdown == "" {
		t.Fatalf("API should return the pending item and its insertion details: %+v", list)
	}

	page = ed.get("/admin/media")
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page.Body, `data-media-id="`+id+`"`, `data-syncing="true"`, "準備中…",
		`<img src="`+ready.SmallURL+`"`)
	expectNotContains(t, page.Body, `<img src="`+pending.ThumbnailURL+`"`)

	releaseUploads()
	waitMedia(t, e)
	page = ed.get("/admin/media")
	expectStatus(t, page, http.StatusOK)
	expectContains(t, tagWithID(t, page.Body, "media-sync-status"), "hidden")
	expectContains(t, page.Body, `<img src="`+pending.ThumbnailURL+`"`)
}

// この PC の AI アプリ（MCP）で直したタグの無い画像の説明は、公開サーバーで直された説明で上書きせず、メディアライブラリの
// 取り込みで公開サーバーへ送る（送れたら印を外す）。
func TestMediaUIMCPEditSurvivesRemotePull(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "sato", auth.RoleEditor)
	id, _ := seedRemoteMedia(t, e, "公開サーバーで登録した説明", "最初のキャプション", "")
	s := e.local.server
	if _, err := s.SyncMediaFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitMedia(t, e)

	alt, caption := "PCで直した説明", "PCで直したキャプション"
	if _, err := s.mcpUpdateMedia(t.Context(), id, mcp.MediaUpdate{Alt: &alt, Caption: &caption}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.remote.db.Exec(`UPDATE media SET alt = ?, caption = ? WHERE id = ?`,
		"公開サーバーで直した説明", "公開サーバーで直したキャプション", id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncMediaFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	if local, ok := localMedia(t, e, id); !ok || local.Dirty != 0 || local.Alt != alt || local.Caption != caption {
		t.Fatalf("media after the remote pull = %+v, want the local alt and caption sent", local)
	}
	if remote := remoteMedia(t, e, id); remote.Alt != alt || remote.Caption != caption {
		t.Fatalf("publish server media after the pull = %+v, want the PC's alt and caption", remote)
	}
}
