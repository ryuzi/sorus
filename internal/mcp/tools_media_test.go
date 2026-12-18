package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// fakeMedia は画像の登録・変更・URL からの照合を記録する偽物（管理画面の処理は internal/server の結合テストで確かめる）。
type fakeMedia struct {
	mu      sync.Mutex
	uploads []MediaUpload
	updates map[string]MediaUpdate
	// known は MediaByURL がメディアライブラリの画像として返す URL と ID。
	known map[string]string
}

func newFakeMedia() *fakeMedia {
	return &fakeMedia{updates: map[string]MediaUpdate{}, known: map[string]string{"/uploads/known.webp": "media-1"}}
}

func (f *fakeMedia) configure(_ *testEnv, cfg *Config) {
	cfg.MaxMediaBytes = 64
	cfg.UploadMedia = func(_ context.Context, _ *auth.User, up MediaUpload) (MediaItem, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if strings.HasSuffix(up.Filename, ".gif") {
			return MediaItem{}, NewToolError("JPEG・PNG・WebP の画像をアップロードしてください")
		}
		f.uploads = append(f.uploads, up)
		return MediaItem{ID: "new-media", Filename: up.Filename, URL: "/uploads/new.webp", Alt: up.Alt, Width: 4, Height: 3,
			MimeType: "image/webp", Markdown: "![" + up.Alt + "](/uploads/new.webp)"}, nil
	}
	cfg.UpdateMedia = func(_ context.Context, id string, upd MediaUpdate) (MediaItem, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if id == "visible" {
			return MediaItem{}, ErrMediaReaderVisible
		}
		if id != "media-1" {
			return MediaItem{}, ErrMediaNotFound
		}
		f.updates[id] = upd
		it := MediaItem{ID: id, URL: "/uploads/known.webp"}
		if upd.Alt != nil {
			it.Alt = *upd.Alt
		}
		return it, nil
	}
	cfg.MediaByURL = func(_ context.Context, url string) (*MediaItem, error) {
		if id, ok := f.known[url]; ok {
			return &MediaItem{ID: id, URL: url}, nil
		}
		return nil, nil
	}
}

func (f *fakeMedia) uploadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.uploads)
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func TestUploadMediaBase64AndLimits(t *testing.T) {
	media := newFakeMedia()
	env := newTestEnv(t, Config{}, media.configure)

	// 執筆者も編集者・管理者も登録できる（管理画面のアップロードと同じ）。中身とファイル名・alt をそのまま渡す。
	for _, u := range []testUser{writerA, editor, admin} {
		var res uploadMediaResult
		env.toolOK(u.ID, "cms_upload_media", map[string]any{
			"filename": "photo.png", "data_base64": b64("PNGDATA"), "alt": "研究室の外観",
		}, &res)
		if res.ID != "new-media" || res.Bytes != len("PNGDATA") || res.Markdown == "" || res.URL == "" {
			t.Fatalf("%s: upload result = %+v", u.ID, res)
		}
	}
	media.mu.Lock()
	got := media.uploads[0]
	media.mu.Unlock()
	if got.Filename != "photo.png" || string(got.Data) != "PNGDATA" || got.Alt != "研究室の外観" {
		t.Errorf("upload passed = %+v", got)
	}
	// data: URL の形・改行入りの Base64 も読む。alt が空なら付けるよう案内する。
	var res uploadMediaResult
	env.toolOK(writerA.ID, "cms_upload_media", map[string]any{
		"filename": "a.png", "data_base64": "data:image/png;base64," + b64("ABCDEFGH")[:4] + "\n" + b64("ABCDEFGH")[4:],
	}, &res)
	expectContains(t, res.Message, "代替テキスト（alt）が空")

	before := media.uploadCount()
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"no content", map[string]any{"filename": "a.png"}, "data_base64（Base64）か url"},
		{"both", map[string]any{"filename": "a.png", "data_base64": b64("x"), "url": "https://example.com/a.png"}, "どちらか一方"},
		{"no filename", map[string]any{"data_base64": b64("x")}, "filename"},
		{"not base64", map[string]any{"filename": "a.png", "data_base64": "%%%%"}, "Base64 として読めません"},
		// 上限（MaxMediaBytes = 64 バイト）を超える画像は、管理画面と同じ上限で断る。
		{"too large", map[string]any{"filename": "a.png", "data_base64": b64(strings.Repeat("x", 65))}, "大きすぎます（64B まで"},
		{"http", map[string]any{"url": "http://example.com/a.png"}, "https://"},
		// 管理画面が受け付けない形式は、管理画面と同じ文で断る（検査は Config.UploadMedia）。
		{"type", map[string]any{"filename": "anim.gif", "data_base64": b64("GIF89a")}, "JPEG・PNG・WebP"},
	}
	for _, c := range cases {
		expectContains(t, env.toolErr(writerA.ID, "cms_upload_media", c.args), c.want)
	}
	if n := media.uploadCount(); n != before {
		t.Errorf("rejected uploads reached the media library: %d -> %d", before, n)
	}
}

func TestUploadMediaMessageInEnglish(t *testing.T) {
	media := newFakeMedia()
	env := newTestEnv(t, Config{}, media.configure)
	env.acceptLanguage = "en"
	for _, alt := range []string{"", "The outside of the lab"} {
		var out uploadMediaResult
		env.toolOK(writerA.ID, "cms_upload_media", map[string]any{
			"filename": "photo.png", "data_base64": b64("PNG"), "alt": alt,
		}, &out)
		expectContains(t, out.Message, "media library", "markdown", "featured_image_url")
		if alt == "" {
			expectContains(t, out.Message, "alt text", "cms_update_media")
		} else if strings.Contains(out.Message, "cms_update_media") {
			t.Errorf("message for image with alt text = %q", out.Message)
		}
	}
}

// formatMB の表記（上限の案内に使う）。
func TestFormatMB(t *testing.T) {
	for n, want := range map[int64]string{15 << 20: "15MB", 30 << 20: "30MB", 1536 << 10: "1.5MB", 64: "64B", 4096: "4KB"} {
		if got := formatMB(n); got != want {
			t.Errorf("formatMB(%d) = %q, want %q", n, got, want)
		}
	}
}

// URL からの取り込みは、インターネットに公開されていないアドレス（ループバック・私有・リンクローカル・localhost）を断る。
// 接続の前の名前の検査と、名前を解決した後の実際の接続先の検査（DNS リバインディング対策）の両方を確かめる。
func TestUploadMediaURLRejectsPrivateAddresses(t *testing.T) {
	media := newFakeMedia()
	env := newTestEnv(t, Config{}, media.configure)
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Write([]byte("PNG"))
	}))
	t.Cleanup(srv.Close)

	for _, u := range []string{
		"https://127.0.0.1/a.png", "https://localhost/a.png", "https://intranet.localhost/a.png", "https://10.0.0.5/a.png",
		"https://192.168.1.1/a.png", "https://169.254.169.254/latest/meta-data", "https://[::1]/a.png", srv.URL + "/a.png",
	} {
		expectContains(t, env.toolErr(writerA.ID, "cms_upload_media", map[string]any{"url": u}), "インターネットに公開されていないアドレス")
	}
	// 名前の検査を通っても（公開された名前が 127.0.0.1 を指すなど）、接続するアドレスを確かめて断る。
	orig := checkFetchHost
	checkFetchHost = func(string) error { return nil }
	t.Cleanup(func() { checkFetchHost = orig })
	expectContains(t, env.toolErr(writerA.ID, "cms_upload_media", map[string]any{"url": srv.URL + "/a.png"}), "インターネットに公開されていないアドレス")
	if hits.Load() != 0 || media.uploadCount() != 0 {
		t.Fatalf("private address was fetched: hits %d uploads %d", hits.Load(), media.uploadCount())
	}
}

// 公開されたアドレス（試験ではその判定を差し替える）からは取り込み、ファイル名は URL から決める。上限を超えれば断る。
func TestUploadMediaURLFetch(t *testing.T) {
	media := newFakeMedia()
	env := newTestEnv(t, Config{}, media.configure)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/images/%E5%86%99%E7%9C%9F.png", "/images/写真.png":
			w.Write([]byte("PNGBYTES"))
		case "/big.png":
			w.Write(bytes.Repeat([]byte("x"), 65))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	origHost, origClient := checkFetchHost, fetchClient
	checkFetchHost = func(string) error { return nil }
	fetchClient = func() *http.Client { c := srv.Client(); c.Timeout = 5 * time.Second; return c }
	t.Cleanup(func() { checkFetchHost, fetchClient = origHost, origClient })

	var res uploadMediaResult
	env.toolOK(writerA.ID, "cms_upload_media", map[string]any{"url": srv.URL + "/images/%E5%86%99%E7%9C%9F.png", "alt": "写真"}, &res)
	media.mu.Lock()
	got := media.uploads[len(media.uploads)-1]
	media.mu.Unlock()
	if got.Filename != "写真.png" || string(got.Data) != "PNGBYTES" {
		t.Errorf("fetched upload = %q %q", got.Filename, got.Data)
	}
	expectContains(t, env.toolErr(writerA.ID, "cms_upload_media", map[string]any{"url": srv.URL + "/big.png"}), "大きすぎます")
	expectContains(t, env.toolErr(writerA.ID, "cms_upload_media", map[string]any{"url": srv.URL + "/missing.png"}), "HTTP 404")
}

func TestUpdateMedia(t *testing.T) {
	media := newFakeMedia()
	env := newTestEnv(t, Config{}, media.configure)
	var res updateMediaResult
	env.toolOK(writerA.ID, "cms_update_media", map[string]any{"id": "media-1", "alt": "新しい説明"}, &res)
	if res.Alt != "新しい説明" || res.Tags == nil {
		t.Errorf("update result = %+v", res)
	}
	media.mu.Lock()
	upd := media.updates["media-1"]
	media.mu.Unlock()
	// 指定した項目だけを渡し、省略した項目（caption）は今の値のまま（nil）。
	if upd.Alt == nil || *upd.Alt != "新しい説明" || upd.Caption != nil {
		t.Errorf("update passed = %+v", upd)
	}
	expectContains(t, env.toolErr(writerA.ID, "cms_update_media", map[string]any{"id": "media-1"}), "変える項目")
	expectContains(t, env.toolErr(writerA.ID, "cms_update_media", map[string]any{"id": "nope", "alt": "x"}), "見つかりません")
	expectContains(t, env.toolErr(writerA.ID, "cms_update_media", map[string]any{"alt": "x"}), "id")
	// 読者に見えうる画像は Config.UpdateMedia が断り、管理画面で変えるよう案内する。
	expectContains(t, env.toolErr(writerA.ID, "cms_update_media", map[string]any{"id": "visible", "alt": "x"}), "管理画面のメディアライブラリで変えて")
}

// E1: タグは MCP では付けられない（登録・変更とも）。タグの画像は公開中の :::gallery にすぐ出るため、管理画面で付けるよう案内する。
func TestMediaTagsAreAdminOnly(t *testing.T) {
	media := newFakeMedia()
	env := newTestEnv(t, Config{}, media.configure)
	for _, args := range []map[string]any{
		{"filename": "a.png", "data_base64": b64("PNG"), "tags": []string{"風景"}},
		{"filename": "a.png", "data_base64": b64("PNG"), "tags": []string{}},
	} {
		expectContains(t, env.toolErr(writerA.ID, "cms_upload_media", args), "タグは AI アプリからは付けられません", "管理画面")
	}
	expectContains(t, env.toolErr(writerA.ID, "cms_update_media", map[string]any{"id": "media-1", "tags": []string{"風景"}}), "タグは AI アプリからは付けられません")
	expectContains(t, env.toolErr(writerA.ID, "cms_update_media", map[string]any{"id": "media-1", "alt": "x", "tags": []string{}}), "タグは AI アプリからは付けられません")
	if media.uploadCount() != 0 || len(media.updates) != 0 {
		t.Errorf("tags reached storage: uploads %d updates %v", media.uploadCount(), media.updates)
	}
	for _, tl := range env.server.tools {
		if name := tl.info.Name; name == "cms_upload_media" || name == "cms_update_media" {
			props, _ := tl.info.InputSchema["properties"].(map[string]any)
			if _, ok := props["tags"]; ok {
				t.Errorf("%s still offers tags", name)
			}
			expectContains(t, tl.info.Description, "タグ", "管理画面")
		}
	}
}

// cms_save_draft の featured_image_url: 下書きはそのまま保存し、公開中などの記事は変更案に入る。メディアライブラリの画像だけを受け付ける。
func TestSaveDraftFeaturedImage(t *testing.T) {
	media := newFakeMedia()
	env := newTestEnv(t, Config{}, media.configure)
	draft := env.seed(article.Article{Title: "下書き", Slug: "draft-fi", AuthorID: writerA.ID, Status: article.StatusDraft})
	published := env.seed(article.Article{Title: "公開中", Slug: "pub-fi", AuthorID: writerB.ID, Status: article.StatusPublished,
		ContentMarkdown: "本文", FeaturedImage: "/uploads/old.webp"})

	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": draft, "featured_image_url": " /uploads/known.webp "}, nil)
	if got := env.article(draft).FeaturedImage; got != "/uploads/known.webp" {
		t.Fatalf("draft featured image = %q", got)
	}
	expectContains(t, env.toolErr(writerA.ID, "cms_save_draft", map[string]any{"article_id": draft, "featured_image_url": "https://evil.example/x.png"}),
		"メディアライブラリの画像ではありません")
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": draft, "featured_image_url": ""}, nil)
	if got := env.article(draft).FeaturedImage; got != "" {
		t.Fatalf("cleared featured image = %q", got)
	}
	// 新規作成でも検査する。
	expectContains(t, env.toolErr(writerA.ID, "cms_save_draft", map[string]any{"title": "新規", "featured_image_url": "/uploads/unknown.webp"}),
		"メディアライブラリの画像ではありません")

	// 公開中の記事は記事を変えずに変更案として預かる。
	var res saveDraftResult
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": published, "featured_image_url": "/uploads/known.webp"}, &res)
	if !res.NeedsConfirmation || res.Proposal == nil || !strings.Contains(strings.Join(res.Proposal.ChangedFields, ","), "featured_image_url") {
		t.Fatalf("published featured image result = %+v", res)
	}
	if got := env.article(published).FeaturedImage; got != "/uploads/old.webp" {
		t.Fatalf("published featured image changed to %q before confirmation", got)
	}
	p, err := LoadProposal(context.Background(), env.db, published)
	if err != nil || p == nil || p.Changes.FeaturedImage == nil || *p.Changes.FeaturedImage != "/uploads/known.webp" {
		t.Fatalf("proposal = %+v, %v", p, err)
	}
	if next := p.Changes.Apply(*env.article(published)); next.FeaturedImage != "/uploads/known.webp" {
		t.Errorf("applied proposal featured image = %q", next.FeaturedImage)
	}
	// 公開中の記事でも、メディアライブラリに無い画像は案にしない。今と同じ値は案にならない。
	expectContains(t, env.toolErr(writerA.ID, "cms_save_draft", map[string]any{"article_id": published, "featured_image_url": "/uploads/nope.webp"}),
		"メディアライブラリの画像ではありません")
	var same saveDraftResult
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": published, "featured_image_url": "/uploads/old.webp"}, &same)
	if same.NeedsConfirmation {
		t.Errorf("unchanged featured image made a proposal: %+v", same)
	}
}

func TestSaveDraftFeaturedImageEquivalentURLs(t *testing.T) {
	cfg := Config{GetBaseURL: func() string { return "https://example.jp" }}
	const relative, absolute = "/uploads/old.webp", "https://example.jp/uploads/old.webp"
	for _, tc := range []struct{ name, current, requested string }{
		{"absolute request", relative, absolute},
		{"relative request", absolute, relative},
		{"encoded filename", relative, "https://EXAMPLE.JP/uploads/%6Fld.webp"},
	} {
		for _, status := range []article.Status{article.StatusDraft, article.StatusPublished} {
			t.Run(string(status)+"/"+tc.name, func(t *testing.T) {
				media := newFakeMedia()
				env := newTestEnv(t, cfg, media.configure)
				// ライブラリに登録されていない取り込み済みの画像でも、同じ配信パスなら検査し直さない。
				id := env.seed(article.Article{Title: "記事", AuthorID: writerA.ID, Status: status, FeaturedImage: tc.current})
				var out saveDraftResult
				env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": id, "featured_image_url": tc.requested}, &out)
				if out.NeedsConfirmation || out.Proposal != nil || env.article(id).FeaturedImage != tc.current {
					t.Fatalf("equivalent URL changed the article or made a proposal: %+v", out)
				}
				if p, err := LoadProposal(t.Context(), env.db, id); err != nil || p != nil {
					t.Errorf("proposal = %+v, %v", p, err)
				}
			})
		}
	}

	media := newFakeMedia()
	env := newTestEnv(t, cfg, media.configure)
	id := env.seed(article.Article{Title: "公開中", AuthorID: writerA.ID, Status: article.StatusPublished, FeaturedImage: relative})
	for _, requested := range []string{
		"https://other.example/uploads/old.webp", "//example.jp/uploads/old.webp", absolute + "?v=2", absolute + "#image",
	} {
		expectContains(t, env.toolErr(writerA.ID, "cms_save_draft", map[string]any{"article_id": id, "featured_image_url": requested}),
			"メディアライブラリの画像ではありません")
	}
}

// URL からの取り込みでは、リダイレクトの転送先も最初の URL と同じく、https で、ユーザー名・パスワードを含まず、公開されたアドレス
// であることを確かめる（https から http への転送で、暗号化されていない中身を取り込まない）。
func TestUploadMediaURLFetchRedirectsStayHTTPS(t *testing.T) {
	media := newFakeMedia()
	env := newTestEnv(t, Config{}, media.configure)
	var plainHits, secretHits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		plainHits.Add(1)
		w.Write([]byte("PNG"))
	}))
	t.Cleanup(plain.Close)
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.TrimPrefix(srv.URL, "https://")
		switch r.URL.Path {
		case "/to-http.png":
			http.Redirect(w, r, plain.URL+"/a.png", http.StatusFound)
		case "/to-userinfo.png":
			http.Redirect(w, r, "https://user:secret@"+host+"/secret.png", http.StatusFound)
		case "/to-localhost.png":
			_, port, _ := strings.Cut(host, ":")
			http.Redirect(w, r, "https://localhost:"+port+"/secret.png", http.StatusFound)
		case "/to-https.png":
			http.Redirect(w, r, srv.URL+"/ok.png", http.StatusFound)
		case "/secret.png":
			secretHits.Add(1)
			w.Write([]byte("SECRET"))
		case "/ok.png":
			w.Write([]byte("PNGBYTES"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	origHost, origClient := checkFetchHost, fetchClient
	// 試験のサーバー（127.0.0.1）だけを公開されたアドレスとみなし、ほかは本物の判定のまま。
	checkFetchHost = func(h string) error {
		if h == "127.0.0.1" {
			return nil
		}
		return origHost(h)
	}
	fetchClient = func() *http.Client { c := srv.Client(); c.Timeout = 5 * time.Second; return c }
	t.Cleanup(func() { checkFetchHost, fetchClient = origHost, origClient })

	expectContains(t, env.toolErr(writerA.ID, "cms_upload_media", map[string]any{"url": srv.URL + "/to-http.png"}), "転送先", "https")
	expectContains(t, env.toolErr(writerA.ID, "cms_upload_media", map[string]any{"url": srv.URL + "/to-userinfo.png"}), "ユーザー名・パスワード")
	expectContains(t, env.toolErr(writerA.ID, "cms_upload_media", map[string]any{"url": srv.URL + "/to-localhost.png"}), "インターネットに公開されていないアドレス")
	if plainHits.Load() != 0 || secretHits.Load() != 0 || media.uploadCount() != 0 {
		t.Fatalf("a refused redirect was followed: http %d, secret %d, uploads %d", plainHits.Load(), secretHits.Load(), media.uploadCount())
	}
	// https のままの転送はたどる。ファイル名は利用者が指定した URL から決める。
	env.toolOK(writerA.ID, "cms_upload_media", map[string]any{"url": srv.URL + "/to-https.png"}, nil)
	media.mu.Lock()
	got := media.uploads[len(media.uploads)-1]
	media.mu.Unlock()
	if got.Filename != "to-https.png" || string(got.Data) != "PNGBYTES" {
		t.Errorf("redirected upload = %q %q", got.Filename, got.Data)
	}
}
