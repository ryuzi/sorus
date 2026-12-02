package mcp

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/theme"
)

// Base64 は空白・改行（LF・CRLF・タブ・空白）を挟んでも、data: URL の形でも、パディングが無くても読む。上限を超える長さ・
// Base64 でない文字・空は断る。
func TestDecodeBase64Forms(t *testing.T) {
	data := []byte("SORUS の画像のつもりのデータ 0123456789")
	std := base64.StdEncoding.EncodeToString(data)
	raw := base64.RawStdEncoding.EncodeToString(data)
	wrap := func(s, sep string, n int) string {
		var b strings.Builder
		for i := 0; i < len(s); i += n {
			b.WriteString(s[i:min(i+n, len(s))])
			b.WriteString(sep)
		}
		return b.String()
	}
	for name, in := range map[string]string{
		"plain":    std,
		"lf":       wrap(std, "\n", 8),
		"crlf":     wrap(std, "\r\n", 5),
		"spaces":   wrap(std, " \t ", 3),
		"data url": "data:image/png;base64," + wrap(std, "\n", 16),
		"raw":      raw,
		"raw lf":   wrap(raw, "\n", 7),
	} {
		got, err := decodeBase64(in, 1<<10, "画像")
		if err != nil || !bytes.Equal(got, data) {
			t.Errorf("%s: got %q, %v", name, got, err)
		}
	}
	for name, c := range map[string]struct{ in, want string }{
		"invalid":       {"%%%%", "Base64 として読めません"},
		"bad padding":   {std + "==", "Base64 として読めません"},
		"empty":         {" \n\t", "中身が空"},
		"too long":      {base64.StdEncoding.EncodeToString(make([]byte, 100)), "大きすぎます"},
		"too long data": {wrap(base64.StdEncoding.EncodeToString(make([]byte, 65)), "\n", 4), "大きすぎます"},
	} {
		_, err := decodeBase64(c.in, 64, "画像")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

// 大きな Base64 は、空白を除いた写しを作らずに読み進め、受け取った中身の分だけを確保する（数十 MB の資料でも本文の何倍も使わない）。
func TestDecodeBase64DoesNotCopyInput(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), 3<<20/16) // 3MB
	in := base64.StdEncoding.EncodeToString(data)
	var lines strings.Builder
	for i := 0; i < len(in); i += 76 {
		lines.WriteString(in[i:min(i+76, len(in))])
		lines.WriteString("\r\n")
	}
	s := lines.String()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	got, err := decodeBase64(s, 4<<20, "資料")
	runtime.ReadMemStats(&after)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("decode: %v (len %d)", err, len(got))
	}
	if used := after.TotalAlloc - before.TotalAlloc; used > uint64(len(data))*3/2 {
		t.Errorf("decoding %d bytes allocated %d bytes (want at most 1.5x the decoded size)", len(data), used)
	}
}

// 画像・資料を受け取る道具は、同時に maxFileCalls 件まで。超えたら待たずに、少し待って送り直すよう案内する。
func TestFileCallsAreLimited(t *testing.T) {
	media := newFakeMedia()
	atts := &fakeAttachments{}
	env := newTestEnv(t, Config{}, media.configure, atts.configure)
	id := env.seed(article.Article{Title: "添付の記事", Slug: "busy-att", AuthorID: writerA.ID, Status: article.StatusDraft})
	ctx := context.Background()
	var releases []func()
	for range maxFileCalls {
		_, release, ok := env.server.tryFileSlot(ctx)
		if !ok {
			t.Fatal("could not take a free slot")
		}
		releases = append(releases, release)
	}
	expectContains(t, env.toolErr(writerA.ID, "cms_upload_media", map[string]any{"filename": "a.png", "data_base64": b64("PNG")}),
		"別の画像・資料を受け取っています", "もう一度")
	expectContains(t, env.toolErr(writerA.ID, "cms_add_attachment", map[string]any{"article_id": id, "filename": "a.pdf", "data_base64": b64("PDF")}),
		"別の画像・資料を受け取っています")
	if media.uploadCount() != 0 || atts.count(id) != 0 {
		t.Fatal("a busy call reached storage")
	}
	// 本文の小さい要求（画像・資料を受け取らない道具）は、受け取りが混んでいても使える。
	if r := env.post(writerA.ID, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, nil); r.Status != http.StatusOK {
		t.Errorf("ping while busy = %d %s", r.Status, r.Body)
	}
	releases[0]()
	releases[0]() // 2回呼んでも1つだけ空く。
	env.toolOK(writerA.ID, "cms_upload_media", map[string]any{"filename": "a.png", "data_base64": b64("PNG")}, nil)
	_, again, ok1 := env.server.tryFileSlot(ctx)
	if _, _, ok2 := env.server.tryFileSlot(ctx); !ok1 || ok2 {
		t.Errorf("after one double release: first %v second %v (want exactly one free slot)", ok1, ok2)
	}
	again()
	for _, r := range releases[1:] {
		r()
	}
}

// 本文の大きな上限（画像・資料の Base64 の分）は、本文が通常の上限（maxRequestBytes）を超えたときだけ、受け取りの枠を取って使う。
// 枠が無ければ 503 で、少し待って送り直すよう案内する。画像・資料の道具が無いサーバーでは大きな上限を使わない。
func TestLargeBodiesNeedFileSlot(t *testing.T) {
	env := newTestEnv(t, Config{}, func(_ *testEnv, cfg *Config) {
		cfg.MaxMediaBytes = 8 << 20
		cfg.UploadMedia = func(context.Context, *auth.User, MediaUpload) (MediaItem, error) { return MediaItem{}, nil }
	})
	// 大きな本文は画像・資料を受け取る道具だけが使える（TestLargeBodiesOnlyForFileTools）。
	big := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cms_upload_media","arguments":{"filename":"a.png","data_base64":"` +
		strings.Repeat("A", maxRequestBytes+1024) + `"}}}`
	if r := env.post(writerA.ID, big, nil); r.Status != http.StatusOK || strings.Contains(r.Body, `"isError":true`) {
		t.Fatalf("large body with a free slot = %d %s", r.Status, r.Body)
	}
	ctx := context.Background()
	var releases []func()
	for range maxFileCalls {
		_, release, _ := env.server.tryFileSlot(ctx)
		releases = append(releases, release)
	}
	r := env.post(writerA.ID, big, nil)
	if r.Status != http.StatusServiceUnavailable || !strings.Contains(r.Body, "busy") || r.Header.Get("Retry-After") == "" {
		t.Errorf("large body while busy = %d %v %s", r.Status, r.Header, r.Body)
	}
	if r := env.post(writerA.ID, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, nil); r.Status != http.StatusOK {
		t.Errorf("small body while busy = %d", r.Status)
	}
	for _, rel := range releases {
		rel()
	}

	// 画像・資料の道具が無ければ、上限は通常のまま。
	plain, err := New(Config{DB: env.db, MaxMediaBytes: 8 << 20, MaxAttachmentBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if plain.MaxRequestBytes() != maxRequestBytes {
		t.Errorf("max request bytes without file tools = %d", plain.MaxRequestBytes())
	}
}

// 本文の大きな上限は、画像・資料を受け取る道具（cms_upload_media・cms_add_attachment）を呼ぶ1件の要求だけに使う。ほかの道具
// （変更案になる cms_save_draft を含む）・メソッド・バッチは、従来の上限（maxRequestBytes）を超えたら 413 で断る。
func TestLargeBodiesOnlyForFileTools(t *testing.T) {
	var uploads atomic.Int32
	env := newTestEnv(t, Config{}, func(_ *testEnv, cfg *Config) {
		cfg.MaxMediaBytes = 8 << 20
		cfg.UploadMedia = func(context.Context, *auth.User, MediaUpload) (MediaItem, error) {
			uploads.Add(1)
			return MediaItem{ID: "m1"}, nil
		}
	})
	published := env.seed(article.Article{Title: "公開中", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusPublished})
	huge := strings.Repeat("あ", (5<<20)/3)
	call := func(name string, args map[string]any) string {
		b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, tc := range []struct{ name, body string }{
		{"new draft", call("cms_save_draft", map[string]any{"title": "大きな下書き", "content_markdown": huge})},
		{"proposal", call("cms_save_draft", map[string]any{"article_id": published, "content_markdown": huge})},
		{"ping", `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":"` + huge + `"}}`},
		{"batch with an upload", "[" + call("cms_upload_media", map[string]any{"filename": "a.png", "data_base64": strings.Repeat("A", 5<<20)}) + "]"},
	} {
		if len(tc.body) <= maxRequestBytes {
			t.Fatalf("%s: body is only %d bytes", tc.name, len(tc.body))
		}
		r := env.post(writerA.ID, tc.body, nil)
		if r.Status != http.StatusRequestEntityTooLarge || !strings.Contains(r.Body, "cms_upload_media") {
			t.Errorf("%s: status %d %s, want 413 naming the file tools", tc.name, r.Status, r.Body)
		}
	}
	var n int
	if err := env.db.Get(&n, `SELECT COUNT(*) FROM articles WHERE title = '大きな下書き'`); err != nil || n != 0 {
		t.Errorf("an oversized draft was saved: %d, %v", n, err)
	}
	if p, err := LoadProposal(context.Background(), env.db, published); err != nil || p != nil {
		t.Errorf("an oversized proposal was stored: %+v, %v", p, err)
	}
	if uploads.Load() != 0 {
		t.Fatal("an oversized batch reached the upload")
	}

	// 画像を受け取る道具は、従来の上限を超える本文も受け付ける。
	r := env.post(writerA.ID, call("cms_upload_media", map[string]any{"filename": "a.png", "data_base64": strings.Repeat("A", 5<<20)}), nil)
	if r.Status != http.StatusOK || strings.Contains(r.Body, `"isError":true`) || uploads.Load() != 1 {
		t.Errorf("large upload = %d %s (uploads %d)", r.Status, r.Body, uploads.Load())
	}
}

// 上限の判定と実行は同じ解析を使う: 大文字小文字だけ違うキーを重ねて、判定にはファイルの道具、実行には通常の道具を見せる要求は、
// 通常の道具の上限で 413 になり、大きな下書きは保存されない。
func TestLargeBodyLimitAndExecutionReadTheSameTool(t *testing.T) {
	env := newTestEnv(t, Config{}, func(_ *testEnv, cfg *Config) {
		cfg.MaxMediaBytes = 8 << 20
		cfg.UploadMedia = func(context.Context, *auth.User, MediaUpload) (MediaItem, error) { return MediaItem{ID: "m1"}, nil }
	})
	huge := strings.Repeat("あ", (5<<20)/3)
	draft, err := json.Marshal(map[string]any{"name": "cms_save_draft", "arguments": map[string]any{"title": "大きな下書き", "content_markdown": huge}})
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"Params after params": `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":` + string(draft) + `,"Params":{"name":"cms_upload_media"}}`,
		"Method and Params":   `{"jsonrpc":"2.0","id":1,"method":"tools/call","Method":"tools/call","params":` + string(draft) + `,"PARAMS":{"name":"cms_upload_media"}}`,
	} {
		r := env.post(writerA.ID, body, nil)
		if r.Status != http.StatusRequestEntityTooLarge {
			t.Errorf("%s: status %d %.200s, want 413", name, r.Status, r.Body)
		}
	}
	var n int
	if err := env.db.Get(&n, `SELECT COUNT(*) FROM articles WHERE title = '大きな下書き'`); err != nil || n != 0 {
		t.Errorf("an oversized draft was saved through a case-variant key: %d, %v", n, err)
	}
}

// テーマの Zip（上限 theme.MaxArchiveSize）は、圧縮後 4MB を超えても Base64 で HTTP の入口から取り込める。テーマの枠は画像・資料の
// 道具が無くても認める。上限を超える Zip は、道具が断る。
func TestInstallLargeThemeZipThroughHTTP(t *testing.T) {
	env := newThemeTestEnv(t)
	noise := make([]byte, 5<<20)
	if _, err := rand.Read(noise); err != nil {
		t.Fatal(err)
	}
	zipOf := func(noise []byte) string {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for name, body := range map[string][]byte{
			"big/theme.json":      []byte(`{"name": {"ja": "大きなテーマ", "en": "Big"}, "description": {"ja": "大きな独自テーマ", "en": "Big theme"}, "color_scheme": "light"}`),
			"big/theme.css":       []byte(":root { --bg: #fff; }\n"),
			"big/assets/hero.jpg": noise,
		} {
			w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write(body); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return base64.StdEncoding.EncodeToString(buf.Bytes())
	}
	body := func(zipB64 string) string {
		b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "cms_install_theme", "arguments": map[string]any{"zip_base64": zipB64}}})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	ok := body(zipOf(noise))
	if len(ok) <= maxRequestBytes {
		t.Fatalf("body is only %d bytes", len(ok))
	}
	r := env.post(admin.ID, ok, nil)
	if r.Status != http.StatusOK || strings.Contains(r.Body, `"isError":true`) || !strings.Contains(r.Body, "installed") {
		t.Fatalf("large theme zip = %d %.300s", r.Status, r.Body)
	}
	if _, ok := env.catalog.Get("big"); !ok {
		t.Error("the large theme is not in the catalog")
	}

	tooBig := make([]byte, theme.MaxArchiveSize+1)
	if r := env.post(admin.ID, body(zipOf(tooBig)), nil); r.Status != http.StatusOK || !strings.Contains(r.Body, "大きすぎます") {
		t.Errorf("over the theme limit = %d %.200s, want the tool to refuse it", r.Status, r.Body)
	}
}
