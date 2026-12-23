package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// mediaProxy は公開サーバーの同期 API の前に置くプロキシ。sync_media の要求を数え、old なら sync_media を
// 400 で断る。ほかの要求はそのまま公開サーバーに渡す。
type mediaProxy struct {
	srv        *httptest.Server
	mediaCalls atomic.Int32
}

// useMediaProxy はローカル CMS の接続先を、公開サーバーの前に置いた mediaProxy にする（トークンは sub・role で発行する）。
func (e *remoteEnv) useMediaProxy(sub string, role auth.Role, old bool) *mediaProxy {
	e.local.t.Helper()
	p := &mediaProxy{}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte(`"action":"`+SyncActionSyncMedia+`"`)) {
			p.mediaCalls.Add(1)
			if old {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"message":"未対応の action です: \"sync_media\""}`))
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		e.remote.server.Handler().ServeHTTP(w, r)
	}))
	onCleanup(e.local.t, p.srv.Close)
	cfg := remoteConfig{URL: p.srv.URL, SyncPath: e.remote.server.cfg.SyncAPIPath, Token: e.remote.token(sub, role)}
	if err := e.local.server.saveRemoteConfig(cfg); err != nil {
		e.local.t.Fatal(err)
	}
	return p
}

// tagMedia はローカルのメディアライブラリの画像 id にタグを付ける。
func (e *testEnv) tagMedia(id, tags string) {
	e.t.Helper()
	if _, err := e.db.Exec(`UPDATE media SET ai_tags = ? WHERE id = ?`, tags, id); err != nil {
		e.t.Fatal(err)
	}
}

// mediaCreatedAt は media の行の created_at を、保存した形の文字列で返す（PC と公開サーバーの比較用）。
func mediaCreatedAt(t *testing.T, e *testEnv, id string) string {
	t.Helper()
	var v string
	if err := e.db.Get(&v, `SELECT strftime('%Y-%m-%d %H:%M:%S', created_at) FROM media WHERE id = ?`, id); err != nil {
		t.Fatalf("created_at of %s: %v", id, err)
	}
	return v
}

func TestGalleryTagsIn(t *testing.T) {
	t.Parallel()
	text := ":::gallery tag=\"学校\"\n:::\n\n" +
		"```\n:::gallery tag=\"コード\"\n:::\n```\n\n" +
		"本文の :::gallery tag=\"文中\" は記法ではない。\n\n" +
		":::gallery tag=\"行事\" limit=\"3\" sort=\"random\"\n:::\n\n" +
		":::gallery tag=\"学校\"\n:::\n\n" +
		":::gallery\n![写真](/uploads/a.webp)\n:::\n"
	if got, want := galleryTagsIn(text), []string{"学校", "行事"}; !reflect.DeepEqual(got, want) {
		t.Errorf("galleryTagsIn = %q, want %q", got, want)
	}
	if got := galleryTagsIn("ギャラリーの無い本文"); len(got) != 0 {
		t.Errorf("galleryTagsIn(no gallery) = %q", got)
	}
}

func TestRemoteGalleryTagsIncludesAllFrontGalleries(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	seedArticle(t, env.db, article.Article{
		Title: "写真付きの記事", Slug: "gallery-article", Status: article.StatusPublished, PublishedAt: ago(time.Hour),
		ContentMarkdown: ":::gallery tag=\"行事\"\n:::\n\n:::gallery tag=\"記事\"\n:::\n",
	})
	sections := []FrontSection{
		{Type: FrontSectionGallery, Tag: " "},
		{Type: FrontSectionGallery, Tag: " 学校 "},
		{Type: FrontSectionArticleList, Tag: "一覧"},
		{Type: FrontSectionGallery, Tag: "行事"},
		{Type: FrontSectionGallery, Tag: "学校"},
	}
	if err := env.server.saveSiteStructure(t.Context(), SiteStructure{FrontSections: sections}); err != nil {
		t.Fatal(err)
	}
	tags, err := env.server.remoteGalleryTags(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"学校", "行事", "記事"}; !slices.Equal(tags, want) {
		t.Errorf("remoteGalleryTags = %q, want %q", tags, want)
	}
}

// 「公開サーバーへ反映する」は、トップページのフォトギャラリーのタグの画像の記録とファイルも送る。以前は記事の添付画像しか
// 送らなかったため、公開サーバーの media が空のままでギャラリーが出なかった（再現: 反映前の公開トップにギャラリーが無い）。
func TestRemoteSettingsPushSyncsTopGalleryMedia(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	adm := env.local.loggedIn(admin)
	gate := adm.mustUpload("gate.png", "正門", "春の正門")
	hall := adm.mustUpload("hall.png", "講堂", "")
	other := adm.mustUpload("other.png", "別の写真", "")
	env.local.tagMedia(gate.ID, "学校, 景色")
	env.local.tagMedia(hall.ID, "学校")
	env.local.tagMedia(other.ID, "風景")
	// 画像ファイルがローカルに無い記録（公開サーバーから取り込んだ記事の画像など）は送らない。
	env.local.insertMedia("0000000000000000000000000000beef", "lost.webp", "ファイルの無い画像", "", "学校")

	form := structureForm(nil, "")
	setGalleryFormField(form, "tag", "学校")
	setGalleryFormField(form, "limit", "6")
	setGalleryFormField(form, "title", "学校の写真")
	expectRedirect(t, adm.postForm("/admin/settings/structure", form), "/admin/settings/structure")
	expectNotContains(t, env.remote.get("/").Body.String(), `data-gallery-tag="学校"`)

	if msg := pushRemoteSettings(t, adm, http.StatusOK); strings.Contains(msg, "フォトギャラリー") {
		t.Fatalf("push = %q", msg)
	}
	if got := frontSectionGalleryTags(env.remote.server.loadSiteStructure(t.Context()).FrontSections); !slices.Equal(got, []string{"学校"}) {
		t.Fatalf("remote gallery tags = %v", got)
	}
	for _, m := range []mediaResponse{gate, hall} {
		if n := env.remote.countRows(`SELECT COUNT(*) FROM media WHERE id = ?`, m.ID); n != 1 {
			t.Errorf("remote media %s rows = %d, want 1", m.ID, n)
		}
		if got, want := mediaCreatedAt(t, env.remote.testEnv, m.ID), mediaCreatedAt(t, env.local, m.ID); got != want {
			t.Errorf("remote created_at of %s = %q, want %q", m.ID, got, want)
		}
		for _, f := range env.remote.mediaFiles(m) {
			if _, err := os.Stat(f); err != nil {
				t.Errorf("remote file: %v", err)
			}
		}
	}
	if n := env.remote.countRows(`SELECT COUNT(*) FROM media`); n != 2 {
		t.Errorf("remote media rows = %d, want 2 (untagged and file-less images are not sent)", n)
	}
	front := env.remote.get("/")
	expectSyncStatus(t, front, http.StatusOK)
	expectContains(t, front.Body.String(), `<h2 id="front-gallery-title" class="page-title">学校の写真</h2>`,
		`data-gallery-tag="学校"`, `alt="正門"`, `alt="講堂"`, `春の正門`, gate.LargeURL)
	expectNotContains(t, front.Body.String(), `alt="別の写真"`, `ファイルの無い画像`)
	expectSyncStatus(t, env.remote.get(gate.LargeURL), http.StatusOK)
	// 反映したらサイト構成は未反映でなくなる。
	if dirty := env.local.server.remoteDirty(t.Context()); slices.Contains(dirty, remoteDirtyStructure) {
		t.Errorf("remote dirty = %v after a successful push", dirty)
	}

	// 2回目からは、公開サーバーにある画像ファイルを送らない。変えた説明だけが届く。
	editMedia(t, env, adm, gate.ID, url.Values{"alt": {"新しい正門"}})
	pushRemoteSettings(t, adm, http.StatusOK)
	expectContains(t, env.remote.get("/").Body.String(), `alt="新しい正門"`)
	res, err := env.local.server.pushRemoteMedia(t.Context(), env.local.server.loadRemoteConfig(), []string{"学校"}, maxRemoteMediaItems, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Records != 2 || res.Files != 0 {
		t.Errorf("second push = %+v, want 2 records and no files", res)
	}

	// 公開サーバーから画像ファイルだけが無くなっていても、反映で送り直す。
	lost := env.remote.mediaFiles(gate)[0]
	if err := os.Remove(lost); err != nil {
		t.Fatal(err)
	}
	pushRemoteSettings(t, adm, http.StatusOK)
	if _, err := os.Stat(lost); err != nil {
		t.Errorf("a gallery file lost on the server was not sent again: %v", err)
	}
}

// 画像が多いときは、1回の要求のファイル数（maxSyncImages）を超えないように分けて送る。
func TestRemotePushMediaInBatches(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	proxy := env.useMediaProxy("root", auth.RoleAdmin, false)
	adm := env.local.loggedIn(admin)
	const count = 20 // 1枚4ファイルで80ファイル。maxSyncImages（64）を超える。
	for i := range count {
		m := adm.mustUpload(fmt.Sprintf("photo-%d.png", i), fmt.Sprintf("写真%d", i), "")
		env.local.tagMedia(m.ID, "行事")
	}
	res, err := env.local.server.pushRemoteMedia(t.Context(), env.local.server.loadRemoteConfig(), []string{"行事"}, maxRemoteMediaItems, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Records != count || res.Files != count*4 {
		t.Errorf("push = %+v, want %d records and %d files", res, count, count*4)
	}
	// 記録だけの1回と、ファイルを付けた2回以上。
	if calls := proxy.mediaCalls.Load(); calls < 3 {
		t.Errorf("sync_media calls = %d, want at least 3 (records, then files in batches)", calls)
	}
	if n := env.remote.countRows(`SELECT COUNT(*) FROM media WHERE ai_tags = '行事'`); n != count {
		t.Errorf("remote media rows = %d, want %d", n, count)
	}
	if files := env.remote.uploadedFiles(); len(files) != count*4 {
		t.Errorf("remote files = %d, want %d", len(files), count*4)
	}
}

func TestRemoteSettingsPushAndBulkSyncSendAllGalleryMedia(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	adm := env.local.loggedIn(admin)
	const schoolCount = 306
	const schoolTag, eventTag = "学校", "行事"
	sections := []FrontSection{{Type: FrontSectionGallery, Tag: schoolTag}, {Type: FrontSectionGallery, Tag: eventTag}}
	if err := env.local.server.saveSiteStructure(t.Context(), SiteStructure{FrontSections: sections}); err != nil {
		t.Fatal(err)
	}

	imageData := localImages(t, 16, 16)[0].Data
	start := time.Date(2020, 4, 1, 9, 30, 0, 0, time.UTC)
	photoID := func(i int) string { return fmt.Sprintf("%032x", i+1) }
	for i := range schoolCount + 1 {
		id := photoID(i)
		tag := schoolTag
		switch i {
		case 0:
			tag = ""
		case schoolCount:
			tag = eventTag
		}
		env.local.insertMedia(id, "photo.webp", "写真", "", tag)
		if err := os.WriteFile(filepath.Join(env.local.uploadDir, id+"-original.webp"), imageData, 0o600); err != nil {
			t.Fatal(err)
		}
		takenAt := start.Add(time.Duration(i) * time.Minute).Format(time.DateTime)
		if _, err := env.local.db.Exec(`UPDATE media SET taken_at = ? WHERE id = ?`, takenAt, id); err != nil {
			t.Fatal(err)
		}
	}

	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, nil), http.StatusOK)
	if got := env.remote.countRows(`SELECT COUNT(*) FROM media`); got != schoolCount {
		t.Errorf("settings push saved %d records, want %d", got, schoolCount)
	}
	if row, ok := env.remote.mediaRow(photoID(schoolCount)); !ok || row.AITags != eventTag {
		t.Errorf("settings push did not save the photo for the second gallery tag %q", eventTag)
	}
	if _, ok := env.remote.mediaRow(photoID(0)); ok {
		t.Fatal("settings push sent the untagged photo")
	}

	// 既に300枚以上あるギャラリーに、撮影日時が最も古い写真を追加する。
	expectStatus(t, bulkTags(t, adm, fmt.Sprintf(`{"media_ids":[%q],"add_tags":[%q]}`, photoID(0), schoolTag)), http.StatusOK)
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, nil), http.StatusOK)
	if row, ok := env.remote.mediaRow(photoID(0)); !ok || row.AITags != schoolTag {
		t.Errorf("settings push after tagging the oldest photo: media exists = %t, tags = %q, want %q", ok, row.AITags, schoolTag)
	}
	if _, err := os.Stat(filepath.Join(env.remote.uploadDir, photoID(0)+"-original.webp")); err != nil {
		t.Error(err)
	}
	if _, err := env.local.db.Exec(`UPDATE media SET alt = '更新した写真' WHERE id = ?`, photoID(schoolCount-1)); err != nil {
		t.Fatal(err)
	}

	expectStatus(t, adm.postJSON("/admin/remote/bulk-sync", nil, nil), http.StatusAccepted)
	st := waitRemoteBulk(t, adm)
	if st.Outcome != remoteBulkOK || st.Media != schoolCount+1 || len(st.Failures) != 0 {
		t.Fatalf("bulk sync = %+v, want %d records and no failures", st, schoolCount+1)
	}
	if got := env.remote.countRows(`SELECT COUNT(*) FROM media WHERE ai_tags = ?`, schoolTag); got != schoolCount {
		t.Errorf("remote school photos = %d, want %d", got, schoolCount)
	}
	for _, photo := range []struct {
		index             int
		tag, alt, takenAt string
	}{
		{0, schoolTag, "写真", start.Format(time.DateTime)},
		{schoolCount - 1, schoolTag, "更新した写真", start.Add((schoolCount - 1) * time.Minute).Format(time.DateTime)},
		{schoolCount, eventTag, "写真", start.Add(schoolCount * time.Minute).Format(time.DateTime)},
	} {
		id := photoID(photo.index)
		row, ok := env.remote.mediaRow(id)
		if !ok || row.AITags != photo.tag || row.Alt != photo.alt || !row.TakenAt.Valid || row.TakenAt.String != photo.takenAt {
			t.Errorf("remote photo %s = %+v, want tag %q, alt %q and taken_at %s", id, row, photo.tag, photo.alt, photo.takenAt)
		}
		if _, err := os.Stat(filepath.Join(env.remote.uploadDir, id+"-original.webp")); err != nil {
			t.Error(err)
		}
	}
	waitMedia(t, env) // この PC に無いサイズの受け取りが、一時フォルダを片付けた後まで残らないようにする。
}

func TestRemoteBulkSyncReportsGalleryProgress(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	writer := env.local.loggedIn(studentA)
	id := writer.createArticle("写真付きの記事", ":::gallery tag=\"行事\"\n:::\n")
	writer.mustAttach(id, "資料.pdf", pdfData)
	expectStatus(t, writer.postAPI("/admin/articles/"+id+"/unlock", "", nil), http.StatusNoContent)
	env.local.publish(id, "gallery-progress")

	imageData := localImages(t, 16, 16)[0].Data
	for i := range maxSyncImages + 2 {
		id := fmt.Sprintf("%032x", i+1)
		env.local.insertMedia(id, "photo.webp", "写真", "", "行事")
		name := id + "-original.webp"
		if err := os.WriteFile(filepath.Join(env.local.uploadDir, name), imageData, 0o600); err != nil {
			t.Fatal(err)
		}
		// 公開サーバーに画像ファイルがある1枚は、記録だけの要求で保存できる。
		if i == 0 {
			if err := os.WriteFile(filepath.Join(env.remote.uploadDir, name), imageData, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet { // この PC に無いサイズの画像の取得。
			env.remote.server.Handler().ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		var req SyncRequest
		if err != nil || json.Unmarshal(body, &req) != nil {
			t.Error("could not read sync request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Action == SyncActionSyncMedia {
			st := env.local.server.remoteBulk.snapshot()
			if !st.Running || st.Articles != 1 || st.Attachments != 1 || st.Current != "" {
				t.Errorf("gallery request started before the article and attachment finished: %+v", st)
			}
			wantMedia := 0
			switch len(req.Images) {
			case maxSyncImages:
				wantMedia = 1
			case 1:
				wantMedia = 1 + maxSyncImages
			}
			if st.Media != wantMedia {
				t.Errorf("progress before batch with %d files = %d, want %d", len(req.Images), st.Media, wantMedia)
			}
			if len(req.Images) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		env.remote.server.Handler().ServeHTTP(w, r)
	}))
	onCleanup(t, proxy.Close)
	cfg := remoteConfig{URL: proxy.URL, SyncPath: env.remote.server.cfg.SyncAPIPath, Token: env.remote.token("root", auth.RoleAdmin)}
	if err := env.local.server.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}

	adm := env.local.loggedIn(admin)
	expectStatus(t, adm.postJSON("/admin/remote/bulk-sync", nil, nil), http.StatusAccepted)
	st := waitRemoteBulk(t, adm)
	if st.Outcome != remoteBulkPartial || st.Media != 1+maxSyncImages || st.Articles != 1 || st.Attachments != 1 ||
		len(st.Failures) != 1 || st.Failures[0].Kind != "gallery" {
		t.Fatalf("bulk sync after failed gallery batch = %+v", st)
	}
}

// sync_media を断る公開サーバーには、サイト基本設定とサイト構成は反映するが、フォトギャラリーの画像を
// 送れなかったことを失敗としてはっきり知らせる。「フォトギャラリー／メディア」だけを未反映のまま残し、
// もう一度押せるようにする（サイト構成は反映できているため未反映にしない）。
func TestRemoteSettingsPushGalleryMediaRefused(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	proxy := env.useMediaProxy("root", auth.RoleAdmin, true)
	adm := env.local.loggedIn(admin)
	m := adm.mustUpload("gate.png", "正門", "")
	// メディアライブラリでタグを付けると「フォトギャラリー／メディア」が未反映になる。
	expectStatus(t, adm.postAPI("/admin/api/media/bulk-tags", "application/json",
		strings.NewReader(`{"media_ids":["`+m.ID+`"],"add_tags":["学校"]}`)), http.StatusOK)
	form := structureForm(nil, "")
	setGalleryFormField(form, "tag", "学校")
	expectRedirect(t, adm.postForm("/admin/settings/structure", form), "/admin/settings/structure")

	var out struct {
		Message string `json:"message"`
	}
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, &out), http.StatusBadGateway)
	if !strings.Contains(out.Message, "フォトギャラリーの画像を反映できませんでした") {
		t.Errorf("message = %q", out.Message)
	}
	if proxy.mediaCalls.Load() == 0 {
		t.Error("sync_media was not tried")
	}
	if got, want := frontSectionGalleryTags(env.remote.server.loadSiteStructure(t.Context()).FrontSections), []string{"学校"}; !slices.Equal(got, want) {
		t.Errorf("remote top gallery tags = %q, want %q", got, want)
	}
	if dirty := env.local.server.remoteDirty(t.Context()); !reflect.DeepEqual(dirty, []string{remoteDirtyMedia}) {
		t.Errorf("remote dirty = %v, want only media kept", dirty)
	}
}

// 記事の直接公開では、本文の :::gallery のタグの画像を、記事より先に公開サーバーへ送る。送れなかったときは
// 記事の公開ごと失敗として止める（記事だけを公開して済ませない）。
func TestRemoteDirectPublishSyncsArticleGalleryMedia(t *testing.T) {
	t.Parallel()
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("refused=%v", refused), func(t *testing.T) {
			env := newRemoteEnv(t)
			env.useMediaProxy("editor", auth.RoleEditor, refused)
			ed := env.local.loggedIn(chief)
			m := ed.mustUpload("festival.png", "文化祭", "模擬店の様子")
			env.local.tagMedia(m.ID, "文化祭")

			form := articleFormFor("文化祭の記録", "festival-gallery", "publish")
			form.Set("content_markdown", "当日の写真です。\n\n:::gallery tag=\"文化祭\"\n:::\n")
			loc := expectRedirect(t, ed.postForm("/admin/articles/new", form), "/admin/articles/")
			id := editPathPattern.FindStringSubmatch(loc)[1]
			if refused {
				expectFlash(t, loc, "remote_publish_failed")
				return
			}
			expectFlash(t, loc, "remote_published")
			if a := env.remote.mustGetArticle(id); a.Status != article.StatusPublished {
				t.Fatalf("remote article = %+v", a)
			}

			page := env.remote.get("/articles/festival-gallery")
			expectSyncStatus(t, page, http.StatusOK)
			rows := env.remote.countRows(`SELECT COUNT(*) FROM media WHERE id = ?`, m.ID)
			if rows != 1 {
				t.Fatalf("remote media rows = %d, want 1", rows)
			}
			expectContains(t, page.Body.String(), `data-gallery-tag="文化祭"`, `alt="文化祭"`, m.LargeURL)
			if _, err := os.Stat(filepath.Join(env.remote.uploadDir, strings.TrimPrefix(m.LargeURL, UploadURLPrefix))); err != nil {
				t.Errorf("remote file: %v", err)
			}
		})
	}
}
