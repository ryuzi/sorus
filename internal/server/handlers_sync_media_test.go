package server

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/markdown"
	"sorus/internal/video"
)

// syncMediaFor は localImages の4ファイル（原寸・大・中・小）を参照する sync_media の記録を作る。
func syncMediaFor(id string, images []SyncImage, alt, caption, tags string, created time.Time) SyncMedia {
	return SyncMedia{ID: id, Filename: id + ".jpg", PathOriginal: images[0].Name, PathLarge: images[1].Name,
		PathMedium: images[2].Name, PathSmall: images[3].Name, Width: 64, Height: 48, MimeType: "image/jpeg",
		Alt: alt, Caption: caption, AITags: tags, CreatedAt: created}
}

// syncMediaRow は公開サーバーの media の1行（検査用）。
type syncMediaRow struct {
	Filename   string         `db:"filename"`
	PathLarge  string         `db:"path_large"`
	PathSmall  string         `db:"path_small"`
	Alt        string         `db:"alt"`
	Caption    string         `db:"caption"`
	AITags     string         `db:"ai_tags"`
	MimeType   string         `db:"mime_type"`
	CreatedAt  string         `db:"created_at"`
	TakenAt    sql.NullString `db:"taken_at"`
	UploadedBy *string        `db:"uploaded_by"`
}

func (e *syncEnv) mediaRow(id string) (syncMediaRow, bool) {
	e.t.Helper()
	var row syncMediaRow
	err := e.db.Get(&row, `SELECT filename, path_large, path_small, alt, caption, ai_tags, mime_type,
		strftime('%Y-%m-%d %H:%M:%S', created_at) AS created_at,
		CAST(taken_at AS TEXT) AS taken_at, uploaded_by FROM media WHERE id = ?`, id)
	if err != nil {
		return syncMediaRow{}, false
	}
	return row, true
}

// 公開サーバーのフォトギャラリーは media の行をタグで引く。sync_media は記録だけを先に受け取り、無い画像ファイルを
// Missing で返し、ファイルとともに送り直された記録を同じ ID で保存（追加・更新）する。保存した画像はトップページの
// ギャラリーに出る。
func TestSyncAPISyncMedia(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	tok := env.token("chief", auth.RoleEditor)
	images := localImages(t, 64, 48)
	created := time.Date(2024, 4, 1, 9, 30, 0, 0, time.UTC)
	m := syncMediaFor("0123456789abcdef0123456789abcdef", images, "校舎", "春の校舎", "学校， 景色", created)

	// 1. 記録だけでは、画像ファイルが無いため保存せず、無いファイル名を返す。
	rec := env.call(tok, SyncRequest{Action: SyncActionSyncMedia, Media: []SyncMedia{m}})
	expectSyncStatus(t, rec, http.StatusOK)
	out := decodeSync[SyncMediaResponse](t, rec)
	if out.Action != SyncActionSyncMedia || len(out.Saved) != 0 || len(out.Missing) != 4 {
		t.Fatalf("records only: %+v", out)
	}
	if _, ok := env.mediaRow(m.ID); ok {
		t.Fatal("media row was saved without its files")
	}

	// 2. ファイルを付けて送り直すと、公開サーバーのアップロード先のパスで保存する。
	rec = env.call(tok, SyncRequest{Action: SyncActionSyncMedia, Media: []SyncMedia{m}, Images: images})
	expectSyncStatus(t, rec, http.StatusOK)
	out = decodeSync[SyncMediaResponse](t, rec)
	if len(out.Saved) != 1 || out.Saved[0] != m.ID || len(out.Missing) != 0 {
		t.Fatalf("with files: %+v", out)
	}
	row, ok := env.mediaRow(m.ID)
	if !ok {
		t.Fatal("media row was not saved")
	}
	wantLarge := filepath.ToSlash(filepath.Join(env.uploadDir, images[1].Name))
	if row.PathLarge != wantLarge || row.Alt != "校舎" || row.Caption != "春の校舎" || row.AITags != "学校, 景色" ||
		row.MimeType != "image/jpeg" || row.CreatedAt != "2024-04-01 09:30:00" {
		t.Errorf("saved row = %+v, want path_large %q", row, wantLarge)
	}
	if row.TakenAt.Valid {
		t.Errorf("insert: taken_at = %v, want NULL", row.TakenAt)
	}
	if row.UploadedBy == nil || !strings.HasPrefix(*row.UploadedBy, syncUserIDPrefix) {
		t.Errorf("uploaded_by = %v, want the sync user", row.UploadedBy)
	}
	for _, img := range images {
		if _, err := os.Stat(filepath.Join(env.uploadDir, img.Name)); err != nil {
			t.Errorf("file %s: %v", img.Name, err)
		}
	}

	// 3. ファイルがそろっていれば、記録だけで更新できる。撮影日時を省略すると既存の撮影日時が消える。
	const taken = "2020-09-08 07:06:05"
	if _, err := env.db.Exec(`UPDATE media SET taken_at = ? WHERE id = ?`, taken, m.ID); err != nil {
		t.Fatal(err)
	}
	m.Alt, m.Caption, m.AITags = "新校舎", "夏の校舎", "学校"
	rec = env.call(tok, SyncRequest{Action: SyncActionSyncMedia, Media: []SyncMedia{m}})
	expectSyncStatus(t, rec, http.StatusOK)
	out = decodeSync[SyncMediaResponse](t, rec)
	if len(out.Saved) != 1 || len(out.Missing) != 0 {
		t.Fatalf("update: %+v", out)
	}
	if row, _ = env.mediaRow(m.ID); row.Alt != "新校舎" || row.Caption != "夏の校舎" || row.AITags != "学校" {
		t.Errorf("updated row = %+v", row)
	}
	if row.TakenAt.Valid {
		t.Errorf("update: taken_at = %v, want NULL", row.TakenAt)
	}
	if n := env.countRows(`SELECT COUNT(*) FROM media`); n != 1 {
		t.Errorf("media rows = %d, want 1", n)
	}

	// 4. 公開サーバーのトップページのギャラリーに出る。
	rec = env.call(env.token("root", auth.RoleAdmin), SyncRequest{Action: SyncActionSyncSettings,
		Settings: changeSettings(t, env.server, settingFrontSections, frontSectionsValue(FrontSection{Type: FrontSectionGallery, Tag: "学校", Title: "学校の写真"}))})
	expectSyncStatus(t, rec, http.StatusOK)
	front := env.get("/")
	expectSyncStatus(t, front, http.StatusOK)
	expectContains(t, front.Body.String(), `<h2 id="front-gallery-title" class="page-title">学校の写真</h2>`,
		`data-gallery-tag="学校"`, `alt="新校舎"`, `夏の校舎`, UploadURLPrefix+images[1].Name)
	expectSyncStatus(t, env.get(UploadURLPrefix+images[1].Name), http.StatusOK)
}

func TestSyncAPISyncMediaAdminRemovesUnlistedTagsAcrossUploaders(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	const tag = "実験風景"
	const restoredID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1"
	const keptID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2"
	if _, err := env.db.Exec(`INSERT INTO users (id, username, password_hash, role)
		VALUES ('admin-default', 'restored-admin', ?, 'admin')`, unusablePasswordHash); err != nil {
		t.Fatal(err)
	}
	env.insertMedia(restoredID, "restored.webp", "", "", tag)
	env.insertMedia(keptID, "kept.webp", "", "", tag)
	if _, err := env.db.Exec(`UPDATE media SET uploaded_by = 'admin-default' WHERE id IN (?, ?)`, restoredID, keptID); err != nil {
		t.Fatal(err)
	}

	images := localImages(t, 40, 30)
	other := syncMediaFor("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1", images, "", "", tag+", 学校", time.Now())
	rec := env.call(env.token("別の招待", auth.RoleEditor), SyncRequest{
		Action: SyncActionSyncMedia, Media: []SyncMedia{other}, Images: images,
	})
	expectSyncStatus(t, rec, http.StatusOK)

	rec = env.call(env.token("サイト管理者", auth.RoleAdmin), SyncRequest{
		Action: SyncActionSyncMedia, TagMediaIDs: map[string][]string{tag: {keptID}},
	})
	expectSyncStatus(t, rec, http.StatusOK)
	out := decodeSync[SyncMediaResponse](t, rec)
	if want := []string{restoredID, other.ID}; !slices.Equal(out.Untagged, want) {
		t.Errorf("untagged = %v, want %v", out.Untagged, want)
	}
	for id, want := range map[string]string{restoredID: "", keptID: tag, other.ID: "学校"} {
		row, ok := env.mediaRow(id)
		if !ok || row.AITags != want {
			t.Errorf("media %s exists = %t, tags = %q, want existing row with tags %q", id, ok, row.AITags, want)
		}
	}
}

func TestSyncAPISyncMediaTakenAt(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	tok := env.token("chief", auth.RoleEditor)
	images := localImages(t, 64, 48)
	created := time.Date(2024, 4, 1, 9, 30, 0, 0, time.UTC)
	m := syncMediaFor("0123456789abcdef0123456789abcdef", images, "", "", "", created)

	zone := time.FixedZone("UTC+9", 9*60*60)
	first := time.Date(2020, 9, 8, 7, 6, 5, 0, zone)
	second := time.Date(2021, 9, 8, 7, 6, 5, 0, zone)
	zero := time.Time{}
	for _, step := range []struct {
		name    string
		takenAt *time.Time
		images  []SyncImage
		want    sql.NullString
	}{
		{"insert in UTC", &first, images, sql.NullString{String: "2020-09-07 22:06:05", Valid: true}},
		{"overwrite in UTC", &second, nil, sql.NullString{String: "2021-09-07 22:06:05", Valid: true}},
		{"zero clears taken_at", &zero, nil, sql.NullString{}},
	} {
		t.Run(step.name, func(t *testing.T) {
			m.TakenAt = step.takenAt
			rec := env.call(tok, SyncRequest{Action: SyncActionSyncMedia, Media: []SyncMedia{m}, Images: step.images})
			expectSyncStatus(t, rec, http.StatusOK)
			row, ok := env.mediaRow(m.ID)
			if !ok {
				t.Fatal("media row was not saved")
			}
			if row.TakenAt != step.want {
				t.Errorf("taken_at = %v, want %v", row.TakenAt, step.want)
			}
		})
	}
}

func TestNormalizeSyncMediaTakenAt(t *testing.T) {
	t.Parallel()
	zeroTime := time.Time{}
	zero := SyncMedia{
		ID:           "0123456789abcdef0123456789abcdef",
		PathOriginal: "0123456789abcdef0123456789abcdef-original.webp",
		MimeType:     "image/webp",
		CreatedAt:    time.Date(2024, 4, 1, 9, 30, 0, 0, time.UTC),
		TakenAt:      &zeroTime,
	}
	withOffset := zero
	withOffset.ID = "abcdefabcdefabcdefabcdefabcdef01"
	offsetTime := time.Date(2020, 9, 8, 7, 6, 5, 0, time.FixedZone("UTC+9", 9*60*60))
	withOffset.TakenAt = &offsetTime

	got, err := normalizeSyncMedia([]SyncMedia{zero, withOffset}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("normalized %d records, want 2", len(got))
	}
	if got[0].TakenAt != nil {
		t.Errorf("zero taken_at = %v, want nil", got[0].TakenAt)
	}
	if actual, want := got[1].TakenAt, offsetTime.UTC(); actual == nil || *actual != want {
		t.Errorf("taken_at = %v, want %v", actual, want)
	}
}

func TestSyncMediaGallerySortByTakenAt(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("chief", auth.RoleEditor)
	adm := env.local.loggedIn(admin)
	const tag = "album"
	old := adm.mustUpload("old.png", "古い写真", "")
	newer := adm.mustUpload("newer.png", "新しい写真", "")
	undated := adm.mustUpload("undated.png", "撮影日不明の写真", "")
	for _, photo := range []struct {
		id      string
		created string
		taken   any
	}{
		{old.ID, "2025-04-01 09:30:00", "2018-04-01 09:30:00"},
		{newer.ID, "2020-04-01 09:30:00", "2023-04-01 09:30:00"},
		{undated.ID, "2021-04-01 09:30:00", nil},
	} {
		if _, err := env.local.db.Exec(`UPDATE media SET ai_tags = ?, created_at = ?, taken_at = ? WHERE id = ?`,
			tag, photo.created, photo.taken, photo.id); err != nil {
			t.Fatal(err)
		}
	}
	records, _, err := env.local.server.remoteMediaFor(t.Context(), []string{tag}, maxRemoteMediaItems)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.ID == undated.ID && record.TakenAt != nil {
			t.Errorf("remoteMediaFor sent a shooting date for NULL: %v", record.TakenAt)
		}
	}
	push := func() remoteMediaResult {
		t.Helper()
		res, err := env.local.server.pushRemoteMedia(t.Context(), env.local.server.loadRemoteConfig(), []string{tag}, maxRemoteMediaItems)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	assertOrder := func(s *Server, want []string) {
		t.Helper()
		page, err := s.resolveGalleryPage(markdown.GalleryQuery{Tag: tag, Sort: "latest"}, true)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, img := range page.Images {
			got = append(got, img.Alt)
		}
		if !slices.Equal(got, want) {
			t.Errorf("gallery order = %v, want %v", got, want)
		}
	}
	want := []string{"新しい写真", "撮影日不明の写真", "古い写真"}
	assertOrder(env.local.server, want)
	if res := push(); res.Records != 3 || res.Files == 0 {
		t.Fatalf("first push = %+v, want 3 records with files", res)
	}
	assertOrder(env.remote.server, want)

	if _, err := env.local.db.Exec(`UPDATE media SET taken_at = ? WHERE id = ?`, "2024-04-01 09:30:00", old.ID); err != nil {
		t.Fatal(err)
	}
	if res := push(); res.Records != 3 || res.Files != 0 {
		t.Fatalf("second push = %+v, want 3 records and no files", res)
	}
	assertOrder(env.remote.server, []string{"古い写真", "新しい写真", "撮影日不明の写真"})
}

func TestSyncAPISyncMediaValidation(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	tok := env.token("chief", auth.RoleEditor)
	images := localImages(t, 40, 30)
	valid := func() SyncMedia {
		return syncMediaFor("abcdefabcdefabcdefabcdefabcdef01", images, "", "", "学校", time.Now())
	}
	other := localImages(t, 20, 10)

	// 記録の追加・更新は公開サイトのギャラリーを変えるため、ライターのトークンでは断る。
	expectSyncStatus(t, env.call(env.token("yamada", auth.RoleWriter),
		SyncRequest{Action: SyncActionSyncMedia, Media: []SyncMedia{valid()}}), http.StatusForbidden)

	cases := []struct {
		name   string
		req    func() SyncRequest
		status int
	}{
		{"no media", func() SyncRequest { return SyncRequest{Action: SyncActionSyncMedia} }, http.StatusUnprocessableEntity},
		{"bad id", func() SyncRequest {
			m := valid()
			m.ID = "../etc"
			return SyncRequest{Action: SyncActionSyncMedia, Media: []SyncMedia{m}}
		}, http.StatusUnprocessableEntity},
		{"duplicate id", func() SyncRequest {
			return SyncRequest{Action: SyncActionSyncMedia, Media: []SyncMedia{valid(), valid()}}
		}, http.StatusUnprocessableEntity},
		{"path with directory", func() SyncRequest {
			m := valid()
			m.PathLarge = "../" + m.PathLarge
			return SyncRequest{Action: SyncActionSyncMedia, Media: []SyncMedia{m}}
		}, http.StatusUnprocessableEntity},
		{"no files", func() SyncRequest {
			m := valid()
			m.PathOriginal, m.PathLarge, m.PathMedium, m.PathSmall = "", "", "", ""
			return SyncRequest{Action: SyncActionSyncMedia, Media: []SyncMedia{m}}
		}, http.StatusUnprocessableEntity},
		{"not an image mime type", func() SyncRequest {
			m := valid()
			m.MimeType = "text/html"
			return SyncRequest{Action: SyncActionSyncMedia, Media: []SyncMedia{m}}
		}, http.StatusUnprocessableEntity},
		{"too long alt", func() SyncRequest {
			m := valid()
			m.Alt = strings.Repeat("あ", maxMediaAltRunes+1)
			return SyncRequest{Action: SyncActionSyncMedia, Media: []SyncMedia{m}}
		}, http.StatusUnprocessableEntity},
		{"too many records", func() SyncRequest {
			media := make([]SyncMedia, maxSyncMediaItems+1)
			return SyncRequest{Action: SyncActionSyncMedia, Media: media}
		}, http.StatusUnprocessableEntity},
		{"unreferenced image", func() SyncRequest {
			return SyncRequest{Action: SyncActionSyncMedia, Media: []SyncMedia{valid()}, Images: other[:1]}
		}, http.StatusUnprocessableEntity},
		{"not webp", func() SyncRequest {
			return SyncRequest{Action: SyncActionSyncMedia, Media: []SyncMedia{valid()},
				Images: []SyncImage{{Name: images[0].Name, Data: pngBytes(t, 4, 4)}}}
		}, http.StatusUnsupportedMediaType},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := env.call(tok, tc.req())
			expectSyncStatus(t, rec, tc.status)
		})
	}
	// 断った要求では、記録もファイルも保存しない。
	if n := env.countRows(`SELECT COUNT(*) FROM media`); n != 0 {
		t.Errorf("media rows = %d, want 0", n)
	}
	if files := env.uploadedFiles(); len(files) != 0 {
		t.Errorf("uploaded files = %v, want none", files)
	}
}

// testSyncVideoName は video.Process が生成する形の動画のファイル名（syncVideoNamePattern）。
const testSyncVideoName = "abcdefghijklmnopqrstuvwxyz.mp4"

// sync_media は動画（MP4・WebM）の記録とファイルも、管理画面のアップロードと同じ検査（コンテナの形式・拡張子との一致・
// 上限）で受け取り、公開サーバーのアップロード先のパスで保存する。記録の MIME タイプとファイル名の形が合わないものや、
// 検査を通らないファイルは何も保存せずに断る。
func TestSyncMediaAcceptsVideo(t *testing.T) {
	t.Parallel()
	env := newSyncEnvWith(t, Config{MaxVideoUploadSize: 1024}, nil)
	tok := env.token("chief", auth.RoleEditor)
	const id = "0123456789abcdef0123456789abcdef"
	created := time.Date(2025, 5, 1, 10, 0, 0, 0, time.UTC)
	record := func(name, mime string) SyncMedia {
		return SyncMedia{ID: id, Filename: "hike.mov", PathOriginal: name, PathLarge: name, PathMedium: name, PathSmall: name,
			MimeType: mime, Alt: "山歩き", AITags: "山", CreatedAt: created}
	}
	webm := strings.Replace(testSyncVideoName, ".mp4", ".webm", 1)

	for _, tc := range []struct {
		name  string
		media SyncMedia
		file  SyncImage
		want  int
	}{
		{"video record with an image file name", record("0123456789abcdef0123456789abcdef-1200.webp", video.MimeMP4),
			SyncImage{Name: "0123456789abcdef0123456789abcdef-1200.webp", Data: testMP4}, http.StatusUnprocessableEntity},
		{"image record with a video file name", record(testSyncVideoName, "image/jpeg"),
			SyncImage{Name: testSyncVideoName, Data: testMP4}, http.StatusUnprocessableEntity},
		{"unsupported video type", record(testSyncVideoName, "video/quicktime"),
			SyncImage{Name: testSyncVideoName, Data: testMP4}, http.StatusUnprocessableEntity},
		{"not a video", record(testSyncVideoName, video.MimeMP4),
			SyncImage{Name: testSyncVideoName, Data: pngBytes(t, 8, 8)}, http.StatusUnsupportedMediaType},
		{"webm content named mp4", record(testSyncVideoName, video.MimeMP4),
			SyncImage{Name: testSyncVideoName, Data: testWebM()}, http.StatusUnsupportedMediaType},
		{"too large", record(testSyncVideoName, video.MimeMP4),
			SyncImage{Name: testSyncVideoName, Data: append(slices.Clone(testMP4), make([]byte, 1025-len(testMP4))...)}, http.StatusRequestEntityTooLarge},
		{"uppercase name", record(strings.ToUpper(testSyncVideoName), video.MimeMP4),
			SyncImage{Name: strings.ToUpper(testSyncVideoName), Data: testMP4}, http.StatusUnprocessableEntity},
	} {
		rec := env.call(tok, SyncRequest{Action: SyncActionSyncMedia, Media: []SyncMedia{tc.media}, Images: []SyncImage{tc.file}})
		if rec.Code != tc.want {
			t.Errorf("%s: status %d, want %d (%s)", tc.name, rec.Code, tc.want, rec.Body.String())
		}
	}
	if entries, _ := os.ReadDir(env.uploadDir); len(entries) != 0 {
		t.Errorf("rejected videos left %d files", len(entries))
	}
	if _, ok := env.mediaRow(id); ok {
		t.Fatal("a rejected video record was saved")
	}

	// 記録だけなら無いファイルを返し、ファイルを付けて送り直すと保存する。
	m := record(testSyncVideoName, video.MimeMP4)
	out := decodeSync[SyncMediaResponse](t, env.call(tok, SyncRequest{Action: SyncActionSyncMedia, Media: []SyncMedia{m}}))
	if len(out.Saved) != 0 || !slices.Equal(out.Missing, []string{testSyncVideoName}) {
		t.Fatalf("records only: %+v", out)
	}
	rec := env.call(tok, SyncRequest{Action: SyncActionSyncMedia, Media: []SyncMedia{m}, Images: []SyncImage{{Name: testSyncVideoName, Data: testMP4}}})
	expectSyncStatus(t, rec, http.StatusOK)
	if out = decodeSync[SyncMediaResponse](t, rec); !slices.Equal(out.Saved, []string{id}) {
		t.Fatalf("with file: %+v", out)
	}
	row, ok := env.mediaRow(id)
	if !ok || row.MimeType != video.MimeMP4 || row.PathLarge != filepath.ToSlash(filepath.Join(env.uploadDir, testSyncVideoName)) || row.AITags != "山" {
		t.Errorf("saved video row = %+v (%v)", row, ok)
	}
	got := env.get(UploadURLPrefix + testSyncVideoName)
	expectSyncStatus(t, got, http.StatusOK)
	if got.Header().Get("Content-Type") != video.MimeMP4 || got.Body.String() != string(testMP4) {
		t.Errorf("served video: %q %q", got.Header().Get("Content-Type"), got.Body.String())
	}

	// WebM の記録とファイルも受け取る。
	w := record(webm, video.MimeWebM)
	w.ID = strings.Repeat("ab", 16)
	rec = env.call(tok, SyncRequest{Action: SyncActionSyncMedia, Media: []SyncMedia{w}, Images: []SyncImage{{Name: webm, Data: testWebM()}}})
	expectSyncStatus(t, rec, http.StatusOK)
	if out = decodeSync[SyncMediaResponse](t, rec); !slices.Equal(out.Saved, []string{w.ID}) {
		t.Fatalf("webm: %+v", out)
	}
}

// 記事の本文の動画は、PC で公開すると（publish_article）画像とは別の要求で1つずつ、書き手の提出（submit_draft）では
// 記事と同じ要求で公開サーバーへ送られ、公開サーバーの公開ページで再生できる。
func TestSyncMediaArticleVideoReachesPublishServer(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	writer := env.local.loggedIn(studentA)
	img := writer.mustUpload("summit.png", "山頂", "")
	v := decodeMedia(t, writer.upload("hike.mp4", testMP4, "山歩き"))
	name := strings.TrimPrefix(v.URL, UploadURLPrefix)

	// 送る組: 画像の4ファイルの組の後に、動画だけの組。
	a := &article.Article{ContentMarkdown: img.Markdown + "\n\n" + v.Markdown + "\n\n" + v.Markdown}
	batches, err := env.local.server.collectRemoteImageBatches(a)
	if err != nil {
		t.Fatal(err)
	}
	if len(batches) != 2 || len(batches[0]) != 4 || len(batches[1]) != 1 || batches[1][0].Name != name || hasSyncVideo(batches[0]) {
		t.Fatalf("batches = %d groups: %v", len(batches), batchNames(batches))
	}
	// 提出は1回の要求で、画像と動画をまとめて送る。
	images, err := env.local.server.collectRemoteImages(a)
	if err != nil || len(images) != 5 || images[4].Name != name {
		t.Fatalf("submit images = %v (%v)", batchNames([][]SyncImage{images}), err)
	}

	// 書き手の提出。
	env.configure("yamada", auth.RoleWriter)
	id := writer.createArticle("山歩きの記録", "朝の山道\n\n"+v.Markdown)
	expectStatus(t, writer.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil), http.StatusOK)
	got := env.remote.get(v.URL)
	expectSyncStatus(t, got, http.StatusOK)
	if got.Body.String() != string(testMP4) {
		t.Errorf("submitted video on the publish server = %q", got.Body.String())
	}

	// 編集者の公開。動画のファイルを公開サーバーから消しておき、公開で送り直されることを確かめる。
	if err := os.Remove(filepath.Join(env.remote.uploadDir, name)); err != nil {
		t.Fatal(err)
	}
	env.configure("editor", auth.RoleEditor)
	expectStatus(t, writer.postAPI("/admin/articles/"+id+"/unlock", "", nil), http.StatusNoContent)
	ed := env.local.loggedIn(chief)
	a = env.local.mustGetArticle(id)
	form := url.Values{"title": {a.Title}, "slug": {"hike-record"}, "category_id": {"1"},
		"content_markdown": {a.ContentMarkdown}, "action": {"publish"}}
	loc := expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit")
	expectFlash(t, loc, "remote_published")
	if got := env.remote.get(v.URL); got.Code != http.StatusOK || got.Body.String() != string(testMP4) {
		t.Errorf("published video on the publish server: status %d", got.Code)
	}
	page := env.remote.get("/articles/hike-record")
	expectSyncStatus(t, page, http.StatusOK)
	expectContains(t, page.Body.String(), `<figure class="video-figure"><video `, `src="`+v.URL+`"`)
}

// 動画を含む要求の大きさの上限: 1つの動画が maxRemoteVideoBytes を超えると、公開の組を作る前に 413 で断る。
// ローカルに無い動画は公開サーバーにあるものとして送らない。
func TestSyncMediaRemoteVideoLimits(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	if err := os.MkdirAll(env.uploadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(env.uploadDir, testSyncVideoName)
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(int64(maxRemoteVideoBytes) + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	a := &article.Article{ContentMarkdown: "![動画](" + UploadURLPrefix + testSyncVideoName + ")"}
	for name, collect := range map[string]func(*article.Article) ([][]SyncImage, error){
		"publish": env.server.collectRemoteImageBatches,
		"submit": func(a *article.Article) ([][]SyncImage, error) {
			images, err := env.server.collectRemoteImages(a)
			return [][]SyncImage{images}, err
		},
	} {
		if _, err := collect(a); !isHTTPStatus(err, http.StatusRequestEntityTooLarge) {
			t.Errorf("%s: err = %v, want 413", name, err)
		}
	}
	missing := &article.Article{ContentMarkdown: "![動画](" + UploadURLPrefix + "bcdefghijklmnopqrstuvwxyza.webm)"}
	if batches, err := env.server.collectRemoteImageBatches(missing); err != nil || len(batches) != 0 {
		t.Errorf("missing video batches = %v (%v)", batchNames(batches), err)
	}
}

func batchNames(batches [][]SyncImage) [][]string {
	out := make([][]string, len(batches))
	for i, b := range batches {
		for _, img := range b {
			out[i] = append(out[i], img.Name)
		}
	}
	return out
}

func isHTTPStatus(err error, code int) bool {
	var he *echo.HTTPError
	return errors.As(err, &he) && he.Code == code
}
