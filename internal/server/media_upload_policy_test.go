package server

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"sorus/internal/video"
)

// MOV・M4V・MKV・AVI の動画は、このパソコンに ffmpeg が無ければ、動画を読み込む前に断って MP4 に変換してから選ぶよう
// 案内する（中身を確かめる前に断るため、読めないファイルでも同じ案内）。MP4・WebM はそのまま受け付ける。メディアライブラリには、
// 選ぶ前にその旨を出す。PATH を変えるため並列にしない。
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
}

// 公開先が Cloudflare（Pages・Workers）のとき、そこへ置ける1ファイルの上限（25MB）を超える動画をアップロードしたら、
// 保存したうえで、公開できないことをその場で知らせる（レスポンスの warning）。ほかの公開先と、上限以下の動画では知らせない。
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

	for _, kind := range []string{publishKindCloudflare, publishKindCloudflareWorkers} {
		if err := env.server.savePublishConfig(publishConfig{Kind: kind,
			Cloudflare:        publishCloudflareConfig{AccountID: testCFAccount, Project: "my-site", APIToken: testCFToken},
			CloudflareWorkers: publishCloudflareWorkersConfig{AccountID: testCFAccount, Script: "my-site", APIToken: testCFWToken},
		}); err != nil {
			t.Fatal(err)
		}
		m := decodeMedia(t, c.upload("大きな動画.mp4", big, ""))
		want := "Cloudflare では 25 MB を超えるファイルは公開できません。「大きな動画.mp4」（" + formatFileSize(int64(len(big))) + "）"
		if !strings.HasPrefix(m.Warning, want) {
			t.Errorf("%s: warning = %q, want prefix %q", kind, m.Warning, want)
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
	if w := p.cloudflareWarning("ja", "a.mp4", video.CloudflareMaxFileSize); w != "" {
		t.Errorf("warning at the limit = %q, want none", w)
	}
	if w := p.cloudflareWarning("en", "a.mp4", video.CloudflareMaxFileSize+1); !strings.HasPrefix(w, "Cloudflare cannot publish files larger than 25 MB.") {
		t.Errorf("English warning = %q", w)
	}
	for name, want := range map[string]bool{"a.mov": true, "a.MOV": true, "a.m4v": true, "a.mkv": true, "a.avi": true,
		"a.mp4": false, "a.webm": false, "a.png": false, "mov": false} {
		if got := needsVideoTranscode(name); got != want {
			t.Errorf("needsVideoTranscode(%q) = %v, want %v", name, got, want)
		}
	}
}
