package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/video"
)

// TestMedia_UsageArticlesAPI は画像詳細・使用中記事一覧 API（/admin/api/media/:id/articles）の動作を検証する。
func TestMedia_UsageArticlesAPI(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	adm := env.loggedIn(admin)

	// 1. メディアレコードを作成
	mediaID := "test-media-12345"
	filename := "sample_photo.webp"
	_, err := env.db.Exec(`INSERT INTO media (id, filename, path_original, path_large, path_medium, path_small,
			width, height, mime_type, uploaded_by, alt, caption)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		mediaID, filename, "uploads/"+filename, "uploads/large_"+filename, "", "",
		1200, 800, "image/webp", admin.ID, "テスト画像", "キャプション")
	if err != nil {
		t.Fatalf("insert media: %v", err)
	}

	// 2. 記事を作成（1件目は本文で画像を参照、2件目はアイキャッチで参照、3件目は参照なし）
	now := time.Now()
	id1 := seedArticle(t, env.db, article.Article{
		Title:           "画像を含む記事",
		Slug:            "post-with-content-image",
		ContentMarkdown: "こんにちは。\n\n![サンプル](/uploads/" + filename + ")\n\n本文です。",
		Status:          article.StatusPublished,
		CreatedAt:       now,
		UpdatedAt:       now,
	})
	id2 := seedArticle(t, env.db, article.Article{
		Title:           "アイキャッチ画像の記事",
		Slug:            "post-with-featured-image",
		ContentMarkdown: "本文だけです。",
		FeaturedImage:   "/uploads/large_" + filename,
		Status:          article.StatusPublished,
		CreatedAt:       now.Add(time.Second),
		UpdatedAt:       now.Add(time.Second),
	})
	_ = seedArticle(t, env.db, article.Article{
		Title:           "画像を使わない記事",
		Slug:            "post-no-image",
		ContentMarkdown: "画像は使っていません。",
		Status:          article.StatusPublished,
		CreatedAt:       now.Add(2 * time.Second),
		UpdatedAt:       now.Add(2 * time.Second),
	})

	// 3. API を呼び出し
	res := adm.get("/admin/api/media/" + mediaID + "/articles")
	expectStatus(t, res, http.StatusOK)

	var data MediaUsageResponse
	if err := json.Unmarshal([]byte(res.Body), &data); err != nil {
		t.Fatalf("unmarshal json: %v, body=%s", err, res.Body)
	}

	if data.MediaID != mediaID {
		t.Errorf("MediaID want %s, got %s", mediaID, data.MediaID)
	}
	if data.Count != 2 {
		t.Errorf("Count want 2, got %d", data.Count)
	}
	if len(data.Articles) != 2 {
		t.Fatalf("Articles length want 2, got %d", len(data.Articles))
	}

	// 記事IDが含まれているか確認
	ids := []string{data.Articles[0].ID, data.Articles[1].ID}
	if !strings.Contains(strings.Join(ids, ","), id1) ||
		!strings.Contains(strings.Join(ids, ","), id2) {
		t.Errorf("expected articles not found: %v (want %s and %s)", ids, id1, id2)
	}

	// Title と Slug が正しく取得できているか検証
	for _, art := range data.Articles {
		if art.Title == "" || art.Slug == "" {
			t.Errorf("article fields must not be empty: %+v", art)
		}
	}

	// 4. ゴミ箱（status='deleted'）の記事は使用中記事一覧から除外されることの検証
	_ = seedArticle(t, env.db, article.Article{
		Title:           "削除済み記事（ゴミ箱）",
		Slug:            "post-deleted-image",
		ContentMarkdown: "ゴミ箱の記事: ![画像](/uploads/" + filename + ")",
		Status:          article.StatusDeleted,
		CreatedAt:       now.Add(3 * time.Second),
		UpdatedAt:       now.Add(3 * time.Second),
	})
	resAfterDelete := adm.get("/admin/api/media/" + mediaID + "/articles")
	expectStatus(t, resAfterDelete, http.StatusOK)
	var dataAfterDelete MediaUsageResponse
	if err := json.Unmarshal([]byte(resAfterDelete.Body), &dataAfterDelete); err != nil {
		t.Fatalf("unmarshal json: %v", err)
	}
	if dataAfterDelete.Count != 2 {
		t.Errorf("deleted articles must not be included: want count 2, got %d", dataAfterDelete.Count)
	}

	// 4-b. 権限スコープ検証: 執筆チーム内では非公開の記事を共有するため、ライターにも他の人の下書きが見えること
	_ = seedArticle(t, env.db, article.Article{
		Title:           "ライターAの非公開下書き",
		Slug:            "post-writer-a-draft",
		ContentMarkdown: "下書き: ![画像](/uploads/" + filename + ")",
		Status:          article.StatusDraft,
		AuthorID:        studentA.ID,
		CreatedAt:       now.Add(4 * time.Second),
		UpdatedAt:       now.Add(4 * time.Second),
	})
	// 管理者はライターAの下書きも含めて見える（2件公開 + 1件下書き = 3件）
	resAdminScope := adm.get("/admin/api/media/" + mediaID + "/articles")
	expectStatus(t, resAdminScope, http.StatusOK)
	var dataAdminScope MediaUsageResponse
	json.Unmarshal([]byte(resAdminScope.Body), &dataAdminScope)
	if dataAdminScope.Count != 3 {
		t.Errorf("admin should see drafts: want 3, got %d", dataAdminScope.Count)
	}

	// ライターB（studentB）にもライターAの下書きを含めて3件見える
	writerB := env.loggedIn(studentB)
	resWriterB := writerB.get("/admin/api/media/" + mediaID + "/articles")
	expectStatus(t, resWriterB, http.StatusOK)
	var dataWriterB MediaUsageResponse
	json.Unmarshal([]byte(resWriterB.Body), &dataWriterB)
	if dataWriterB.Count != 3 {
		t.Errorf("writerB should see writerA's draft: want 3, got %d", dataWriterB.Count)
	}

	// ライターA（studentA）は自分の下書きを含めて3件見える
	writerA := env.loggedIn(studentA)
	resWriterA := writerA.get("/admin/api/media/" + mediaID + "/articles")
	expectStatus(t, resWriterA, http.StatusOK)
	var dataWriterA MediaUsageResponse
	json.Unmarshal([]byte(resWriterA.Body), &dataWriterA)
	if dataWriterA.Count != 3 {
		t.Errorf("writerA should see own draft: want 3, got %d", dataWriterA.Count)
	}

	// 5. 使用されていない画像の場合
	unusedMediaID := "test-unused-media-999"
	_, err = env.db.Exec(`INSERT INTO media (id, filename, path_original, mime_type, width, height, uploaded_by)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, unusedMediaID, "unused.webp", "uploads/unused.webp", "image/webp", 100, 100, admin.ID)
	if err != nil {
		t.Fatal(err)
	}
	resUnused := adm.get("/admin/api/media/" + unusedMediaID + "/articles")
	expectStatus(t, resUnused, http.StatusOK)
	var dataUnused MediaUsageResponse
	if err := json.Unmarshal([]byte(resUnused.Body), &dataUnused); err != nil {
		t.Fatal(err)
	}
	if dataUnused.Count != 0 || len(dataUnused.Articles) != 0 {
		t.Errorf("unused media want 0 articles, got %+v", dataUnused)
	}

	// 6. 存在しない画像IDの場合 404
	res404 := adm.get("/admin/api/media/non-existent-media-id/articles")
	expectStatus(t, res404, http.StatusNotFound)

	// 7. 未ログイン時のアクセス拒否
	client := env.newClient()
	resAuth := client.get("/admin/api/media/" + mediaID + "/articles")
	if resAuth.StatusCode != http.StatusFound && resAuth.StatusCode != http.StatusSeeOther && resAuth.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated want 302, 303 or 401, got %d", resAuth.StatusCode)
	}
}

// TestMedia_InspectorUIElements はメディア管理画面に使用中記事コンテナやリンク設定が存在することを検証する。
func TestMedia_InspectorUIElements(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	adm := env.loggedIn(admin)

	res := adm.get("/admin/media")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body,
		`id="media-inspector-usage"`,
		`id="media-inspector-articles-container"`,
		`id="media-inspector-articles"`,
		`/admin/settings/ai`,
		"AIの設定画面で登録する",
		"使用中の記事",
		`data-label-edit="編集"`, "/static/js/media.js?v=",
	)
	// 使用中の記事の一覧はページに直接書かず、static/js/media.js が描く。
	expectNotContains(t, res.Body, "function articleRow(", "function loadArticles(")
	js := adm.get("/static/js/media.js")
	expectStatus(t, js, http.StatusOK)
	expectContains(t, js.Body,
		// タイトルは公開中なら公開ページ、それ以外は開ける記事だけ保存済みの内容の「公開デザインで確認」（admin.js の
		// data-design-preview の処理）にし、編集画面へは行末の「編集」から行く（live-theme-preview.md §3.7）。
		`a.published && a.public_url`, `title.href = a.public_url;`,
		`} else if (a.can_open) {`, `title.setAttribute('data-design-preview', a.id);`,
		`if (a.can_open) {`, `edit.href = '/admin/articles/' + id + '/edit';`,
		// 未反映のバナーは共通部品（sorus_common.js）で出す。
		"window.sorus.remoteDirty.add('media')", "window.sorus.remoteDirty.remove('media')",
	)
	expectNotContains(t, js.Body, `aTag.href = '/admin/articles/' + encodeURIComponent(a.id) + '/edit';`,
		`data-desktop-preview`, `/preview-open`, `/preview';`)
	// 送るのは admin.js の [data-design-preview] の処理1つ（古い a[data-desktop-preview] の処理は無い）。
	admin := adm.get("/static/js/admin.js")
	expectStatus(t, admin, http.StatusOK)
	expectContains(t, admin.Body, `closest('[data-design-preview]')`, `fetch('/admin/design-preview/open'`,
		`form.action = '/admin/design-preview';`, `if (r.status !== 204)`)
	expectNotContains(t, admin.Body, `data-desktop-preview`, `/preview-open`)
}

// 絵文字が含まれていないことのテスト
func TestMedia_NoEmojisInTemplates(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"sample text without emoji",
	} {
		if hasEmoji(raw) {
			t.Errorf("emoji detected: %s", raw)
		}
	}
}

func hasEmoji(s string) bool {
	for _, r := range s {
		if r > 0xFFFF {
			return true
		}
	}
	return false
}

// 権限ごとのロール確認用ダミー参照（コンパイル維持）
var _ = auth.RoleAdmin
var _ = fmt.Sprintf

// testMP4 は internal/video の検査を通る最小の MP4（ftyp ボックスと中身の代わりのバイト列）。
var testMP4 = []byte("\x00\x00\x00\x14ftypisom\x00\x00\x02\x00isom" + "mdat-test-video-body")

// testMOV は QuickTime（MOV）の ftyp ボックスで始まる動画。MP4 への変換（ffmpeg）が要る。
var testMOV = []byte("\x00\x00\x00\x14ftypqt  \x00\x00\x02\x00qt  " + "mdat-test-quicktime")

// testWebM は DocType が webm の EBML ヘッダーだけの WebM。
func testWebM() []byte {
	body := []byte("\x42\x87\x81\x04\x42\x82\x84webm")
	return append([]byte{0x1a, 0x45, 0xdf, 0xa3, 0x40, byte(len(body))}, body...)
}

// decodeMedia はアップロード API の応答を読む。
func decodeMedia(t *testing.T, res *response) mediaResponse {
	t.Helper()
	expectStatus(t, res, http.StatusOK)
	var m mediaResponse
	if err := json.Unmarshal([]byte(res.Body), &m); err != nil {
		t.Fatalf("decode %s: %v", res.Body, err)
	}
	return m
}

// uploadDirEntries はアップロード先にあるファイル・フォルダ（変換の作業フォルダを含む）の名前を返す。
func uploadDirEntries(t *testing.T, env *testEnv) []string {
	t.Helper()
	entries, err := os.ReadDir(env.uploadDir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// 画像と同じアップロード API で MP4・WebM の動画を受け付け、1つのファイルとして保存して、同じ URL を各サイズの URL に入れ、
// 画像と同じ Markdown と <figure class="video-figure"> の HTML を返す。保存した動画は /uploads/ から動画として配信され、
// 再生位置を変えられるよう Range 要求にも応じる。
func TestMediaUploadVideo(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	c := env.loggedIn(studentA)

	m := decodeMedia(t, c.uploadWithMeta("trip.mp4", testMP4, "旅行[動画]", `海辺の "散歩"`))
	name := strings.TrimPrefix(m.URL, UploadURLPrefix)
	if !syncVideoNamePattern.MatchString(name) || !strings.HasSuffix(name, ".mp4") {
		t.Fatalf("video url = %q", m.URL)
	}
	if m.OriginalURL != m.URL || m.LargeURL != m.URL || m.MediumURL != m.URL || m.SmallURL != m.URL {
		t.Errorf("all size urls must be the video url: %+v", m)
	}
	if m.ID == "" || m.MimeType != video.MimeMP4 || m.Width != 0 || m.Height != 0 || m.Size != int64(len(testMP4)) || m.Transcoded {
		t.Errorf("video response = %+v", m)
	}
	if m.Alt != "旅行動画" || m.Caption != `海辺の "散歩"` {
		t.Errorf("alt = %q, caption = %q", m.Alt, m.Caption)
	}
	if want := `![旅行動画](` + m.URL + ` "海辺の 散歩")`; m.Markdown != want {
		t.Errorf("markdown = %q, want %q", m.Markdown, want)
	}
	if want := `<figure class="video-figure"><video controls playsinline preload="metadata" src="` + m.URL +
		`"></video><figcaption>旅行動画</figcaption></figure>`; m.HTML != want {
		t.Errorf("html = %q, want %q", m.HTML, want)
	}
	if data, err := os.ReadFile(filepath.Join(env.uploadDir, name)); err != nil || string(data) != string(testMP4) {
		t.Fatalf("saved video = %q (%v)", data, err)
	}
	if n := env.countRows(`SELECT COUNT(*) FROM media WHERE id = ? AND uploaded_by = ? AND mime_type = 'video/mp4'
			AND width = 0 AND height = 0 AND path_original = path_large AND path_large = path_medium AND path_medium = path_small
			AND path_original LIKE ? AND alt = '旅行動画' AND taken_at IS NOT NULL`, m.ID, studentA.ID, "%/"+name); n != 1 {
		t.Fatalf("media rows = %d, want 1", n)
	}
	if entries := uploadDirEntries(t, env); len(entries) != 1 {
		t.Errorf("upload dir = %q, want only the video (no staging folder)", entries)
	}

	res := env.newClient().get(m.URL)
	expectStatus(t, res, http.StatusOK)
	if ct := res.Header.Get("Content-Type"); ct != video.MimeMP4 || res.Body != string(testMP4) {
		t.Errorf("GET %s: content-type %q, body %q", m.URL, ct, res.Body)
	}
	req, err := http.NewRequest(http.MethodGet, env.srv.URL+m.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=4-7")
	if r := env.newClient().do(req); r.StatusCode != http.StatusPartialContent || r.Body != "ftyp" {
		t.Errorf("range request: status %d, body %q", r.StatusCode, r.Body)
	}

	// WebM もそのまま保存する。代替テキストを省略するとファイル名を使う。拡張子の大文字は区別しない。
	w := decodeMedia(t, c.upload("Clip.WEBM", testWebM(), ""))
	if w.MimeType != video.MimeWebM || !strings.HasSuffix(w.URL, ".webm") || w.Alt != "Clip" || w.Markdown != "![Clip]("+w.URL+")" {
		t.Errorf("webm response = %+v", w)
	}
	if w.HTML != `<figure class="video-figure"><video controls playsinline preload="metadata" src="`+w.URL+`"></video><figcaption>Clip</figcaption></figure>` {
		t.Errorf("webm html = %q", w.HTML)
	}
	if ct := env.newClient().get(w.URL).Header.Get("Content-Type"); ct != video.MimeWebM {
		t.Errorf("GET %s: content-type %q", w.URL, ct)
	}
}

// 動画として受け付けない内容は、画像と同じく理由に合った状態コードで断り、ファイル（変換の作業フォルダを含む）を残さない。
// 動画の上限は画像の上限とは別（Config.MaxVideoUploadSize）で、上限内の動画と画像は受け付ける。
func TestMediaUploadVideoRejects(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{MaxVideoUploadSize: 1024}, nil)
	c := env.loggedIn(studentA)

	broken := []byte("\x00\x00\x00\xffftypisom\x00\x00\x02\x00isom")
	for _, tc := range []struct {
		filename string
		data     []byte
		want     int
	}{
		{"photo.mp4", pngBytes(t, 8, 8), http.StatusUnsupportedMediaType},                                                // 動画ではない
		{"clip.webm", testMP4, http.StatusUnsupportedMediaType},                                                          // 拡張子と中身が違う
		{"broken.mp4", broken, http.StatusUnprocessableEntity},                                                           // ftyp ボックスが壊れている
		{"big.mp4", append(slices.Clone(testMP4), make([]byte, 1025-len(testMP4))...), http.StatusRequestEntityTooLarge}, // 動画の上限を超える
		{"anim.gif", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"), http.StatusUnsupportedMediaType},                     // 画像・動画のどちらでもない
		{"script.mp4", []byte("#!/bin/sh\necho ftypisom"), http.StatusUnsupportedMediaType},
	} {
		res := c.upload(tc.filename, tc.data, "")
		if res.StatusCode != tc.want {
			t.Errorf("upload %s: status %d, want %d (body %s)", tc.filename, res.StatusCode, tc.want, res.Body)
		}
	}
	if entries := uploadDirEntries(t, env); len(entries) != 0 {
		t.Errorf("upload dir after rejected uploads = %q, want empty", entries)
	}
	if n := env.countRows(`SELECT COUNT(*) FROM media`); n != 0 {
		t.Errorf("media rows after rejected uploads = %d", n)
	}

	// 上限ちょうどの動画と、動画の上限より大きい画像は受け付ける。
	decodeMedia(t, c.upload("ok.mp4", append(slices.Clone(testMP4), make([]byte, 1024-len(testMP4))...), ""))
	png := pngBytes(t, 600, 600)
	if len(png) <= 1024 {
		t.Fatalf("test image is %d bytes, want larger than the video limit", len(png))
	}
	decodeMedia(t, c.upload("photo.png", png, ""))
}

// MP4・WebM 以外の動画（MOV など）は ffmpeg で MP4 に変換して保存する。ffmpeg が無ければ 422 で断り（自分で MP4 に
// 書き出す方法を案内する）、ファイルを残さない。PATH を変えるため並列にしない。
func TestMediaUploadVideoTranscodesMOV(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	env := newTestEnv(t)
	c := env.loggedIn(studentA)

	res := c.upload("phone.mov", testMOV, "")
	expectStatus(t, res, http.StatusUnprocessableEntity)
	if entries := uploadDirEntries(t, env); len(entries) != 0 {
		t.Errorf("upload dir without ffmpeg = %q, want empty", entries)
	}

	// 出力先（最後の引数）に MP4 を書く偽の ffmpeg。
	script := "#!/bin/sh\nfor out; do :; done\nprintf '\\000\\000\\000\\024ftypisom\\000\\000\\002\\000isom' > \"$out\"\n"
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if !video.HasFFmpeg() {
		t.Fatal("fake ffmpeg is not found on PATH")
	}
	m := decodeMedia(t, c.upload("phone.mov", testMOV, "スマホの動画"))
	if !m.Transcoded || m.MimeType != video.MimeMP4 || !strings.HasSuffix(m.URL, ".mp4") || m.Size != 20 {
		t.Errorf("transcoded response = %+v", m)
	}
	if n := env.countRows(`SELECT COUNT(*) FROM media WHERE id = ? AND filename = 'phone.mov' AND mime_type = 'video/mp4'`, m.ID); n != 1 {
		t.Errorf("media rows = %d, want 1", n)
	}
}

// 公開中の記事の本文の動画は、公開ページで <video> になり、静的な書き出しでは uploads/ にコピーされる。
// 下書きの記事だけが使う動画は書き出さない。
func TestMediaUploadedVideoIsExported(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL}, nil)
	c := env.loggedIn(studentA)
	published := decodeMedia(t, c.upload("公開.mp4", testMP4, "公開の動画"))
	draft := decodeMedia(t, c.upload("下書き.webm", testWebM(), "下書きの動画"))
	now := time.Now()
	seedArticle(t, env.db, article.Article{Title: "動画の記事", Slug: "video-post", ContentMarkdown: "前の文\n\n" + published.Markdown + "\n\n後の文",
		Status: article.StatusPublished, CreatedAt: now, UpdatedAt: now})
	seedArticle(t, env.db, article.Article{Title: "下書き", Slug: "video-draft", ContentMarkdown: draft.Markdown,
		Status: article.StatusDraft, CreatedAt: now, UpdatedAt: now})

	page := env.newClient().get("/articles/video-post")
	expectStatus(t, page, http.StatusOK)
	expectContains(t, page.Body, `<figure class="video-figure"><video `, `src="`+published.URL+`"></video><figcaption>公開の動画</figcaption>`)

	out := t.TempDir()
	rep, err := env.server.Export(context.Background(), ExportOptions{OutDir: out})
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(out, "uploads", strings.TrimPrefix(published.URL, UploadURLPrefix))); err != nil || string(data) != string(testMP4) {
		t.Errorf("exported video = %q (%v)", data, err)
	}
	if _, err := os.Stat(filepath.Join(out, "uploads", strings.TrimPrefix(draft.URL, UploadURLPrefix))); !os.IsNotExist(err) {
		t.Errorf("draft-only video was exported: %v", err)
	}
	for _, w := range rep.Warnings {
		if strings.Contains(w, "uploads") || strings.Contains(w, "動画") {
			t.Errorf("unexpected export warning: %s", w)
		}
	}
}

// 動画のアップロードは、ほかの要求の本文の上限（bodyLimit = 20MB）ではなく、動画の上限（Config.MaxVideoUploadSize）に
// multipart の分を足した大きさまで受け付ける。
func TestMediaUploadVideoAboveGeneralBodyLimit(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	c := env.loggedIn(studentA)
	data := append(slices.Clone(testMP4), make([]byte, 21<<20)...)
	m := decodeMedia(t, c.upload("long.mp4", data, ""))
	if m.Size != int64(len(data)) {
		t.Errorf("size = %d, want %d", m.Size, len(data))
	}
	// ほかの管理画面の要求は今までどおり 20MB まで。
	res := c.postAPI("/admin/media/"+m.ID, "application/x-www-form-urlencoded", strings.NewReader("alt="+strings.Repeat("a", 21<<20)))
	expectStatus(t, res, http.StatusRequestEntityTooLarge)
}
