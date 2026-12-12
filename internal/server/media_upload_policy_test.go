package server

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"sorus/internal/video"
)

// MOV・M4V・MKV・AVI の動画は、このパソコンに ffmpeg が無ければ、動画を読み込む前に断って MP4 に変換してから選ぶよう
// 案内する（中身を確かめる前に断るため、読めないファイルでも同じ案内）。MP4・WebM はそのまま受け付ける。メディアライブラリには、
// 選ぶ前にその旨を出し、メディアライブラリと記事の編集画面のファイルの欄には、送る前に同じ案内で断るための条件
// （data-needs-mp4）を出す。PATH を変えるため並列にしない。
func TestMediaUploadNeedsMP4WithoutFFmpeg(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if video.HasFFmpeg() {
		t.Fatal("ffmpeg is still found on PATH")
	}
	env := newTestEnv(t)
	c := env.loggedIn(studentA)
	for _, name := range []string{"phone.mov", "clip.M4V", "movie.mkv", "old.avi"} {
		res := c.upload(name, []byte("not a real video"), "")
		expectStatus(t, res, http.StatusUnprocessableEntity)
		expectContains(t, res.Body, "MP4 に変換してからアップロードしてください")
	}
	if entries := uploadDirEntries(t, env); len(entries) != 0 {
		t.Errorf("upload dir after refused uploads = %q, want empty", entries)
	}
	decodeMedia(t, c.upload("ok.mp4", testMP4, ""))
	decodeMedia(t, c.upload("ok.webm", testWebM(), ""))

	page := c.get("/admin/media")
	expectStatus(t, page, http.StatusOK)
	_, formats, ok := strings.Cut(page.Body, `<span id="media-upload-formats"`)
	if !ok {
		t.Fatalf("media page has no upload formats:\n%s", page.Body)
	}
	formats, _, _ = strings.Cut(formats, `<input id="media-upload-input"`)
	expectContains(t, formats, `id="media-upload-needs-mp4"`, "MOV・M4V・MKV・AVI の動画は、MP4 に変換してからアップロードしてください。")
	expectNotContainsAny(t, "upload formats without ffmpeg", formats, "MOV などの動画はアップロード時に自動で変換します。")

	needsMP4 := `data-needs-mp4="この形式の動画はそのまま再生できません。MP4 に変換してからアップロードしてください。`
	expectContains(t, uploadInputTag(t, page.Body, "media-upload-input"), needsMP4)
	editor := c.get("/admin/articles/new")
	expectStatus(t, editor, http.StatusOK)
	expectContains(t, uploadInputTag(t, editor.Body, "image-input"), needsMP4)
}

// ffmpeg があれば MOV なども受け付けるので、ファイルの欄に断る条件（data-needs-mp4）を出さない。ffmpeg の有無は PATH で
// 見つかるかで決まる（video.HasFFmpeg）ため、PATH に ffmpeg という名前の実行ファイルだけを置いて確かめる（並列にしない）。
func TestMediaUploadInputsAcceptMOVWithFFmpeg(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if !video.HasFFmpeg() {
		t.Fatal("ffmpeg on PATH is not found")
	}
	env := newTestEnv(t)
	c := env.loggedIn(studentA)
	expectNotContainsAny(t, "media upload input", uploadInputTag(t, c.get("/admin/media").Body, "media-upload-input"), "data-needs-mp4")
	expectNotContainsAny(t, "editor upload input", uploadInputTag(t, c.get("/admin/articles/new").Body, "image-input"), "data-needs-mp4")
}

// uploadInputTag は body から id のファイルの欄（<input ...>）のタグを返す。
func uploadInputTag(t *testing.T, body, id string) string {
	t.Helper()
	_, rest, ok := strings.Cut(body, `<input id="`+id+`"`)
	if !ok {
		t.Fatalf("page has no #%s:\n%s", id, body)
	}
	tag, _, _ := strings.Cut(rest, ">")
	return tag
}

// 公開先が Cloudflare（Pages・Workers）のとき、そこへ置ける1ファイルの上限（25MB）を超える動画をアップロードしたら、
// 保存したうえで、公開できないことを知らせる（レスポンスの warning）。メディアライブラリと記事の編集画面のファイルの欄には、
// 選んだその場で注意を出すための上限と文（data-cloudflare-*）を出す。ほかの公開先と、上限以下の動画では知らせない。
func TestMediaUploadWarnsWhenCloudflareCannotPublishIt(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	c := env.loggedIn(studentA)
	big := append(slices.Clone(testMP4), make([]byte, video.CloudflareMaxFileSize)...)

	if err := env.server.savePublishConfig(publishConfig{Kind: publishKindFolder, Folder: publishFolderConfig{Path: t.TempDir()}}); err != nil {
		t.Fatal(err)
	}
	if m := decodeMedia(t, c.upload("big.mp4", big, "")); m.Warning != "" {
		t.Errorf("warning for a folder destination = %q, want none", m.Warning)
	}
	expectNotContainsAny(t, "media upload input for a folder", uploadInputTag(t, c.get("/admin/media").Body, "media-upload-input"), "data-cloudflare")
	expectNotContainsAny(t, "editor upload input for a folder", uploadInputTag(t, c.get("/admin/articles/new").Body, "image-input"), "data-cloudflare")

	for _, kind := range []string{publishKindCloudflare, publishKindCloudflareWorkers} {
		if err := env.server.savePublishConfig(publishConfig{Kind: kind,
			Cloudflare:        publishCloudflareConfig{AccountID: testCFAccount, Project: "my-site", APIToken: testCFToken},
			CloudflareWorkers: publishCloudflareWorkersConfig{AccountID: testCFAccount, Script: "my-site", APIToken: testCFWToken},
		}); err != nil {
			t.Fatal(err)
		}
		m := decodeMedia(t, c.upload("大きな動画.mp4", big, ""))
		const notice = "Cloudflare では 25 MB を超えるファイルは公開できません。"
		const want = "アップロードは完了しましたが、" + notice
		if !strings.HasPrefix(m.Warning, want) {
			t.Errorf("%s: warning = %q, want prefix %q", kind, m.Warning, want)
		}
		for _, input := range []string{
			uploadInputTag(t, c.get("/admin/media").Body, "media-upload-input"),
			uploadInputTag(t, c.get("/admin/articles/new").Body, "image-input"),
		} {
			expectContains(t, input, `data-cloudflare-max-bytes="26214400"`, `data-cloudflare-warning="`+notice)
		}
		// 保存はする（ほかの公開先に切り替えれば使える）。
		if n := env.countRows(`SELECT COUNT(*) FROM media WHERE id = ?`, m.ID); n != 1 {
			t.Errorf("%s: the large video was not saved", kind)
		}
		if small := decodeMedia(t, c.upload("small.mp4", testMP4, "")); small.Warning != "" {
			t.Errorf("%s: warning for a small video = %q", kind, small.Warning)
		}
	}
}

// アップロードで知らせる条件（mediaUploadPolicy）は、公開先が Cloudflare のときだけ上限を持ち、上限ちょうどまでは知らせない。
// 変換が要る動画は MOV・M4V・MKV・AVI（大文字の拡張子も）で、MP4・WebM と画像は変換しない。
func TestMediaUploadPolicyRules(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	if p := env.server.mediaUploadPolicy(); p.CloudflareMaxBytes != 0 {
		t.Errorf("limit without a destination = %d, want 0", p.CloudflareMaxBytes)
	}
	if err := env.server.savePublishConfig(publishConfig{Kind: publishKindCloudflareWorkers,
		CloudflareWorkers: publishCloudflareWorkersConfig{AccountID: testCFAccount, Script: "s", APIToken: testCFWToken}}); err != nil {
		t.Fatal(err)
	}
	p := env.server.mediaUploadPolicy()
	if p.CloudflareMaxBytes != video.CloudflareMaxFileSize || p.CanTranscode != video.HasFFmpeg() {
		t.Errorf("policy = %+v", p)
	}
	if w := p.cloudflareWarning("ja", video.CloudflareMaxFileSize); w != "" {
		t.Errorf("warning at the limit = %q, want none", w)
	}
	if w := p.cloudflareWarning("en", video.CloudflareMaxFileSize+1); !strings.HasPrefix(w, "Upload complete. Cloudflare cannot publish files larger than 25 MB.") {
		t.Errorf("English warning = %q", w)
	}
	for name, want := range map[string]bool{"a.mov": true, "a.MOV": true, "a.m4v": true, "a.mkv": true, "a.avi": true,
		"a.mp4": false, "a.webm": false, "a.png": false, "mov": false} {
		if got := needsVideoTranscode(name); got != want {
			t.Errorf("needsVideoTranscode(%q) = %v, want %v", name, got, want)
		}
	}
}

// メディアライブラリ（media.js）と記事の編集画面（editor.js）は、選んだファイルをファイルの欄の条件で送る前に確かめ、
// アップロードの結果の注意（warning）も出す。
func TestMediaUploadScriptsCheckBeforeSending(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	c := env.loggedIn(studentA)
	for _, path := range []string{"/static/js/media.js", "/static/js/editor.js"} {
		js := c.get(path)
		expectStatus(t, js, http.StatusOK)
		expectContains(t, js.Body, "function uploadNotice(", "'data-needs-mp4'", "'data-cloudflare-max-bytes'",
			"'data-cloudflare-warning'", "json.warning")
	}
}

func TestMediaUploadScriptsShowCloudflareWarnings(t *testing.T) {
	t.Parallel()
	c := newTestEnv(t).loggedIn(studentA)
	media := c.get("/static/js/media.js")
	expectStatus(t, media, http.StatusOK)
	expectContains(t, media.Body, "window.cmsToast(text, 'warn')", "warn(entry.label + json.warning)")
	expectNotContainsAny(t, "media upload warnings", media.Body, "window.cmsToast(text, 'error')")
	editor := c.get("/static/js/editor.js")
	expectStatus(t, editor, http.StatusOK)
	expectContains(t, editor.Body, "window.cmsToast(label + json.warning, 'warn')")
}

// 画面に出す ffmpeg の有無（hasFFmpegCached）は少しのあいだ覚えておくが、PATH が変われば探し直す。PATH を変えるため
// 並列にしない。
func TestMediaUploadFFmpegCheckFollowsPATH(t *testing.T) {
	withFFmpeg := t.TempDir()
	if err := os.WriteFile(filepath.Join(withFFmpeg, "ffmpeg"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	without := t.TempDir()
	for _, step := range []struct {
		path string
		want bool
	}{{withFFmpeg, true}, {without, false}, {withFFmpeg, true}, {withFFmpeg, true}} {
		t.Setenv("PATH", step.path)
		if got := hasFFmpegCached(); got != step.want {
			t.Errorf("PATH=%s: hasFFmpegCached() = %v, want %v", step.path, got, step.want)
		}
	}
}

// PATH が同じでも、期限が切れたら新たにインストールされた ffmpeg を見つける。
func TestMediaUploadFFmpegCheckExpires(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if hasFFmpegCached() {
		t.Fatal("found ffmpeg in an empty PATH directory")
	}
	name := "ffmpeg"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if hasFFmpegCached() {
		t.Fatal("did not reuse the cached miss before expiry")
	}
	ffmpegCheck.Lock()
	ffmpegCheck.checked = time.Now().Add(-ffmpegCheckTTL - time.Second)
	ffmpegCheck.Unlock()
	if !hasFFmpegCached() {
		t.Error("did not find ffmpeg after the cached miss expired")
	}
}
