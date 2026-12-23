package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/image"
	"sorus/internal/mcp"
)

// syncEnv は同期 API を登録したテスト用サーバーと、ケーパビリティ・トークンの署名鍵。
type syncEnv struct {
	*testEnv
	priv ed25519.PrivateKey
}

// newSyncEnv は同期 API を登録したサーバーを用意する。要求はテストの goroutine で Handler に直接渡し、
// ルートの登録と処理を同じ goroutine に揃える。
func newSyncEnv(t *testing.T) *syncEnv {
	t.Helper()
	return registerSyncEnv(t, newTestEnv(t))
}

// newSyncEnvTLS は newSyncEnv と同じサーバーを、sorus が TLS を直接受ける形で起動する（startTestEnv）。
// 閲覧制限の変更（set_site_access）を HTTP で送る試験で使う。
func newSyncEnvTLS(t *testing.T) *syncEnv {
	t.Helper()
	return registerSyncEnv(t, startTestEnv(t, Config{}, nil, true))
}

// registerSyncEnv は env のサーバーに、新しい署名鍵の公開鍵で同期 API を登録する。
func registerSyncEnv(t *testing.T, env *testEnv) *syncEnv {
	t.Helper()
	pub, priv, err := auth.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	if err := env.server.RegisterSyncAPI(pub); err != nil {
		t.Fatalf("RegisterSyncAPI: %v", err)
	}
	return &syncEnv{testEnv: env, priv: priv}
}

// newSyncEnvWith は cfg（PublicOnly・SyncAPIPath など）に新しい署名鍵の公開鍵を渡し、同期 API を New で登録した
// サーバーを起動する。seed はサーバー起動前に呼ぶ。
func newSyncEnvWith(t *testing.T, cfg Config, seed func(db *sqlx.DB)) *syncEnv {
	t.Helper()
	return startSyncEnv(t, cfg, seed, false)
}

// startSyncEnv は newSyncEnvWith と同じサーバーを起動する。useTLS なら sorus が TLS を直接受ける（startTestEnv）。
func startSyncEnv(t *testing.T, cfg Config, seed func(db *sqlx.DB), useTLS bool) *syncEnv {
	t.Helper()
	return launchSyncEnv(t, cfg, envOptions{seed: seed, tls: useTLS})
}

// launchSyncEnv は newSyncEnvWith と同じサーバーを、opts（予約投稿のワーカーを動かさないなど）で起動する。
func launchSyncEnv(t *testing.T, cfg Config, opts envOptions) *syncEnv {
	t.Helper()
	pub, priv, err := auth.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	cfg.SyncPublicKey = pub
	return &syncEnv{testEnv: launchTestEnv(t, cfg, opts), priv: priv}
}

// newSecretSyncAPIPath は NewSyncAPIPath で推測できない同期 API のパスを生成する。
func newSecretSyncAPIPath(t *testing.T) string {
	t.Helper()
	p, err := NewSyncAPIPath()
	if err != nil {
		t.Fatalf("NewSyncAPIPath: %v", err)
	}
	return p
}

// token は sub・role の有効なトークンを発行する。
func (e *syncEnv) token(sub string, role auth.Role) string {
	e.t.Helper()
	tok, err := auth.IssueToken(e.priv, sub, string(role), time.Hour)
	if err != nil {
		e.t.Fatalf("IssueToken: %v", err)
	}
	return tok
}

// syncMember は sub・role の有効なトークンと、そのトークンの同期ユーザーの ID（記事の author_id になる。syncUser と同じ）を
// 用意する。公開サーバーで初めて使う前から記事を持たせられるよう、同期ユーザーを先に作っておく。
func (e *syncEnv) syncMember(sub string, role auth.Role) (token, userID string) {
	e.t.Helper()
	tok, claims, err := auth.IssueTokenClaims(e.priv, sub, string(role), time.Hour)
	if err != nil {
		e.t.Fatalf("IssueTokenClaims: %v", err)
	}
	id, err := e.server.syncUser(context.Background(), claims)
	if err != nil {
		e.t.Fatalf("syncUser: %v", err)
	}
	return tok, id
}

// call は body を JSON にして token で同期 API に送る。
func (e *syncEnv) call(token string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		e.t.Fatalf("marshal: %v", err)
	}
	return e.callRaw("Bearer "+token, echo.MIMEApplicationJSON, b)
}

// callRaw は Authorization・Content-Type・ボディをそのまま指定して同期 API（サーバーに設定したパス）に送る。
// 空のヘッダーは付けない。
func (e *syncEnv) callRaw(authorization, contentType string, body []byte) *httptest.ResponseRecorder {
	return e.callPath(e.server.cfg.SyncAPIPath, authorization, contentType, body)
}

// callPath は callRaw と同じ要求を path に送る（設定していないパスが同期 API として応じないことの確認用）。
// PC の SORUS と同じく、この SORUS の版を付ける（setSyncAppVersion）。
func (e *syncEnv) callPath(path, authorization, contentType string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	setSyncAppVersion(req.Header)
	if authorization != "" {
		req.Header.Set(echo.HeaderAuthorization, authorization)
	}
	if contentType != "" {
		req.Header.Set(echo.HeaderContentType, contentType)
	}
	return e.serve(req)
}

// get は path を GET する（公開ページ・アップロード画像の確認用）。
func (e *syncEnv) get(path string) *httptest.ResponseRecorder {
	return e.serve(httptest.NewRequest(http.MethodGet, path, nil))
}

func (e *syncEnv) serve(req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.server.Handler().ServeHTTP(rec, req)
	return rec
}

func expectSyncStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status %d, want %d\nbody: %.2000s", rec.Code, want, rec.Body.String())
	}
}

func decodeSync[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %T: %v\nbody: %.2000s", v, err, rec.Body.String())
	}
	return v
}

// syncErrorMessage は Echo のエラー応答 {"message": ...} の本文を返す。
func syncErrorMessage(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	return decodeSync[struct {
		Message string `json:"message"`
	}](t, rec).Message
}

func submitRequest(a SyncArticle, images ...SyncImage) SyncRequest {
	return SyncRequest{Action: SyncActionSubmitDraft, Article: &a, Images: images}
}

// latest は記事の内容を送る要求 req に、公開サーバーの今の記事の更新日時を base_updated_at として付ける（PC が最後に
// 送った・取り込んだ版が今の版であるときと同じ）。公開サーバーに記事が無ければ付けない。
func (e *syncEnv) latest(req SyncRequest) SyncRequest {
	e.t.Helper()
	id := req.ArticleID
	if req.Article != nil && req.Article.ID != "" {
		id = req.Article.ID
	}
	if a, err := e.server.articles.GetByID(id); err == nil {
		t := a.UpdatedAt
		req.BaseUpdatedAt = &t
	}
	return req
}

func publishRequest(id string) SyncRequest {
	return SyncRequest{Action: SyncActionPublishArticle, ArticleID: id}
}

func strPtr(s string) *string { return &s }

func TestSyncUnpublishArticle(t *testing.T) {
	t.Parallel()
	e := newSyncEnv(t)
	id := seedArticle(t, e.db, article.Article{Title: "取り下げ", Slug: "unpublish-sync", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	request := SyncRequest{Action: SyncActionUnpublishArticle, ArticleID: id}
	expectSyncStatus(t, e.call(e.token("writer", auth.RoleWriter), request), http.StatusForbidden)
	for _, role := range []auth.Role{auth.RoleEditor, auth.RoleAdmin} {
		rec := e.call(e.token(string(role), role), e.latest(request))
		expectSyncStatus(t, rec, http.StatusOK)
		out := decodeSync[SyncPublishResponse](t, rec)
		if out.Action != SyncActionUnpublishArticle || out.Article.Status != article.StatusDraft {
			t.Fatalf("response = %+v", out)
		}
		a := e.mustGetArticle(id)
		if a.Status != article.StatusDraft || a.PublishedAt == nil {
			t.Fatalf("unpublished article = %+v", a)
		}
	}
	// Draft repeat is idempotent.
	expectSyncStatus(t, e.call(e.token("editor2", auth.RoleEditor), e.latest(request)), http.StatusOK)
	for _, id := range []string{"", "bad/id"} {
		req := request
		req.ArticleID = id
		expectSyncStatus(t, e.call(e.token("editor3", auth.RoleEditor), req), http.StatusBadRequest)
	}
	expectSyncStatus(t, e.call(e.token("editor4", auth.RoleEditor), SyncRequest{Action: SyncActionUnpublishArticle, ArticleID: "missing-id"}), http.StatusNotFound)
	expectSyncStatus(t, e.get("/articles/unpublish-sync"), http.StatusNotFound)

	t.Run("locked by another user", func(t *testing.T) {
		lockedID := seedArticle(t, e.db, article.Article{Title: "編集中の公開記事", Slug: "unpublish-locked", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
		if _, err := e.server.locker.Acquire(context.Background(), lockedID, studentB.ID); err != nil {
			t.Fatal(err)
		}
		onCleanup(t, func() { _ = e.server.locker.Release(context.Background(), lockedID, studentB.ID) })
		rec := e.call(e.token("editor5", auth.RoleEditor), e.latest(SyncRequest{Action: SyncActionUnpublishArticle, ArticleID: lockedID}))
		expectSyncStatus(t, rec, http.StatusConflict)
		if st := e.mustGetArticle(lockedID).Status; st != article.StatusPublished {
			t.Errorf("locked article status = %s, want published", st)
		}
		expectSyncStatus(t, e.get("/articles/unpublish-locked"), http.StatusOK)
	})
}

func TestSyncUnpublishClearsScheduledPublishedAt(t *testing.T) {
	t.Parallel()
	e := newSyncEnv(t)
	future := time.Now().UTC().Add(time.Hour)
	id := seedArticle(t, e.db, article.Article{Title: "予約取り下げ", Slug: "unpublish-scheduled", Status: article.StatusPublished, PublishedAt: &future})
	expectSyncStatus(t, e.call(e.token("editor", auth.RoleEditor), e.latest(SyncRequest{Action: SyncActionUnpublishArticle, ArticleID: id})), http.StatusOK)
	if a := e.mustGetArticle(id); a.Status != article.StatusDraft || a.PublishedAt != nil {
		t.Fatalf("scheduled article after unpublish = %+v", a)
	}
}

// localImages はローカル CMS と同じく image.Process で PNG を WebP に変換し、転送する画像を返す。
func localImages(t *testing.T, w, h int) []SyncImage {
	t.Helper()
	dir := t.TempDir()
	img, err := image.Process(bytes.NewReader(pngBytes(t, w, h)), "photo.png", image.ProcessOptions{OutputDir: dir})
	if err != nil {
		t.Fatalf("image.Process: %v", err)
	}
	var images []SyncImage
	for _, p := range []string{img.OriginalPath, img.LargePath, img.MediumPath, img.SmallPath} {
		data, err := os.ReadFile(filepath.FromSlash(p))
		if err != nil {
			t.Fatal(err)
		}
		images = append(images, SyncImage{Name: filepath.Base(p), Data: data})
	}
	return images
}

// signedToken は任意の header・payload に正しい署名を付けたトークンを作る（期限切れのトークンの再現用）。
func signedToken(priv ed25519.PrivateKey, header, payload string) string {
	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString([]byte(header)) + "." + enc.EncodeToString([]byte(payload))
	return signingInput + "." + enc.EncodeToString(ed25519.Sign(priv, []byte(signingInput)))
}

// seedReview は校閲待ちの記事を直接保存し、ID を返す。
func (e *syncEnv) seedReview(title, slug string) string {
	e.t.Helper()
	return seedArticle(e.t, e.db, article.Article{Title: title, Slug: slug, ContentMarkdown: title + "の本文", Status: article.StatusReview})
}

func (e *syncEnv) setting(key string) string {
	e.t.Helper()
	var v string
	if err := e.db.Get(&v, `SELECT value FROM settings WHERE key = ?`, key); err != nil {
		e.t.Fatalf("setting %s: %v", key, err)
	}
	return v
}

func (e *syncEnv) uploadedFiles() []string {
	e.t.Helper()
	entries, err := os.ReadDir(e.uploadDir)
	if err != nil {
		e.t.Fatal(err)
	}
	var names []string
	for _, ent := range entries {
		names = append(names, ent.Name())
	}
	return names
}

func TestNewSyncAPIPath(t *testing.T) {
	t.Parallel()
	pattern := regexp.MustCompile(`^/api/sync-[0-9a-f]{32}$`)
	seen := map[string]bool{}
	for range 20 {
		p := newSecretSyncAPIPath(t)
		if !pattern.MatchString(p) {
			t.Fatalf("NewSyncAPIPath() = %q, want /api/sync-<32 hex digits>", p)
		}
		if seen[p] {
			t.Fatalf("NewSyncAPIPath() returned %q twice", p)
		}
		seen[p] = true
		if got, err := NormalizeSyncAPIPath(p); err != nil || got != p {
			t.Errorf("NormalizeSyncAPIPath(%q) = %q, %v; want it unchanged", p, got, err)
		}
	}
}

func TestNormalizeSyncAPIPath(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"/api/sync":                            "/api/sync",
		"/api/sync-0123456789abcdef":           "/api/sync-0123456789abcdef",
		"  api/sync-abc/  ":                    "/api/sync-abc",
		"/hidden/Sync_Endpoint.v2~x":           "/hidden/Sync_Endpoint.v2~x",
		"/api/sync-abc//":                      "/api/sync-abc",
		"/api/mcpx":                            "/api/mcpx",
		"/administration-sync":                 "/administration-sync",
		"/api/sync-" + strings.Repeat("a", 32): "/api/sync-" + strings.Repeat("a", 32),
	} {
		if got, err := NormalizeSyncAPIPath(in); err != nil || got != want {
			t.Errorf("NormalizeSyncAPIPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", " ", "/", "//", "/api//sync", "/api/./sync", "/api/../sync", "/api/sync/..", "/api/:id", "/api/sync*",
		"/api/sync?x=1", "/api/sync#x", "/api/sync x", "/api/同期", "https://example.com/api/sync", "/api/sync%2F",
		"/admin", "/admin/sync", "/static/sync", "/uploads/sync", "/attachments/sync", "/og-image/sync", "/api/mcp",
		"/api/mcp/sync", "/" + strings.Repeat("a", maxSyncAPIPathLength),
	} {
		got, err := NormalizeSyncAPIPath(in)
		if err == nil {
			t.Errorf("NormalizeSyncAPIPath(%q) = %q, want error", in, got)
			continue
		}
		if !errors.Is(err, ErrInvalidSyncAPIPath) {
			t.Errorf("NormalizeSyncAPIPath(%q) err = %v, want ErrInvalidSyncAPIPath", in, err)
		}
	}
}

func TestNewValidatesSyncAPIPath(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	newWithPath := func(p string) (*Server, error) {
		pub, _, err := auth.GenerateKeyPair()
		if err != nil {
			t.Fatal(err)
		}
		return New(Config{DB: env.db, UploadDir: t.TempDir(), AttachmentDir: t.TempDir(), SyncPublicKey: pub, SyncAPIPath: p})
	}
	for in, want := range map[string]string{"": DefaultSyncAPIPath, " api/sync-abc/ ": "/api/sync-abc"} {
		srv, err := newWithPath(in)
		if err != nil {
			t.Fatalf("New(SyncAPIPath=%q): %v", in, err)
		}
		if srv.cfg.SyncAPIPath != want {
			t.Errorf("New(SyncAPIPath=%q) path = %q, want %q", in, srv.cfg.SyncAPIPath, want)
		}
		srv.Shutdown(context.Background())
	}
	for _, in := range []string{"/admin/sync", "/api/:id", "/api/../sync"} {
		if _, err := newWithPath(in); !errors.Is(err, ErrInvalidSyncAPIPath) {
			t.Errorf("New(SyncAPIPath=%q) err = %v, want ErrInvalidSyncAPIPath", in, err)
		}
	}
}

// 秘匿パスを設定すると、同期 API はそのパスだけで応じ、固定の /api/sync は存在しないパスと同じ 404 になる。
// 正しいトークンを付けても固定のパスでは受け付けず、トークンが無くても 401 ではなく 404 を返して API の存在を悟らせない。
func TestSyncAPISecretPath(t *testing.T) {
	t.Parallel()
	for name, publicOnly := range map[string]bool{"normal": false, "public-only": true} {
		t.Run(name, func(t *testing.T) {
			secret := newSecretSyncAPIPath(t)
			env := newSyncEnvWith(t, Config{PublicOnly: publicOnly, SyncAPIPath: secret}, nil)
			editor := env.token("sato", auth.RoleEditor)
			body, err := json.Marshal(SyncRequest{Action: SyncActionFetchPending})
			if err != nil {
				t.Fatal(err)
			}

			ok := env.call(editor, SyncRequest{Action: SyncActionFetchPending})
			expectSyncStatus(t, ok, http.StatusOK)
			if cc := ok.Header().Get("Cache-Control"); cc != "no-store" {
				t.Errorf("secret path Cache-Control = %q, want no-store", cc)
			}
			expectSyncStatus(t, env.callRaw("", echo.MIMEApplicationJSON, body), http.StatusUnauthorized)

			unknown := env.callPath("/no-such-api", "", echo.MIMEApplicationJSON, body)
			for _, p := range []string{DefaultSyncAPIPath, DefaultSyncAPIPath + "/", secret + "/", secret[:len(secret)-1], strings.ToUpper(secret)} {
				for label, authz := range map[string]string{"valid token": "Bearer " + editor, "no token": ""} {
					rec := env.callPath(p, authz, echo.MIMEApplicationJSON, body)
					expectSyncStatus(t, rec, http.StatusNotFound)
					if rec.Body.String() != unknown.Body.String() {
						t.Errorf("POST %s (%s) body = %q, want the same as an unknown path %q", p, label, rec.Body.String(), unknown.Body.String())
					}
					if h := rec.Header().Get(echo.HeaderWWWAuthenticate); h != "" {
						t.Errorf("POST %s (%s) WWW-Authenticate = %q, want none", p, label, h)
					}
				}
			}
			// 読者向けの GET も、存在しないページと同じ 404 ページになる。
			page := env.get(DefaultSyncAPIPath)
			expectSyncStatus(t, page, http.StatusNotFound)
			if !strings.Contains(page.Body.String(), "ページが見つかりません") {
				t.Errorf("GET %s body is not the reader 404 page: %.500s", DefaultSyncAPIPath, page.Body.String())
			}
		})
	}
}

// 同期 API のパスは公開ページ用のキャッシュ（Cache-Control: s-maxage・ETag）の対象にしない。
// /api の外に置いた秘匿パスでも、CDN に応答を残させない。
func TestSyncAPIPathIsNotCached(t *testing.T) {
	t.Parallel()
	const secret = "/hidden-sync-0123456789abcdef"
	for _, p := range []string{secret, secret + "/x", DefaultSyncAPIPath, "/api/sync-0123"} {
		if isPublicHTMLCachePath(p, secret) {
			t.Errorf("isPublicHTMLCachePath(%q, %q) = true, want false", p, secret)
		}
	}
	for _, p := range []string{"/", "/articles/a", secret + "x", "/hidden-sync"} {
		if !isPublicHTMLCachePath(p, secret) {
			t.Errorf("isPublicHTMLCachePath(%q, %q) = false, want true", p, secret)
		}
	}
	if !isPublicHTMLCachePath(secret) || !isPublicHTMLCachePath(secret, "") {
		t.Errorf("isPublicHTMLCachePath(%q) without exclusion = false, want true", secret)
	}

	e := newCacheTestEcho(PublicHTMLCacheMiddleware(secret))
	e.GET(secret, func(c echo.Context) error { return c.HTML(http.StatusOK, "sync") })
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, secret, nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "" || rec.Header().Get("ETag") != "" {
		t.Errorf("GET %s: status %d Cache-Control %q ETag %q, want 200 without cache headers",
			secret, rec.Code, rec.Header().Get("Cache-Control"), rec.Header().Get("ETag"))
	}
}

func TestSyncAPIRegisterRejectsInvalidKey(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	if err := env.server.RegisterSyncAPI(ed25519.PublicKey("short")); err == nil {
		t.Fatal("RegisterSyncAPI accepted a malformed public key")
	}
}

func TestSyncAPIAuthentication(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	_, otherPriv, err := auth.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := auth.IssueToken(otherPriv, "intruder", "admin", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	valid := env.token("writer-1", auth.RoleWriter)
	parts := strings.Split(valid, ".")
	// 署名はそのままに payload だけを admin へ書き換えたトークン。
	escalated := parts[0] + "." + base64.RawURLEncoding.EncodeToString(
		[]byte(`{"sub":"writer-1","role":"admin","exp":4102444800,"iat":1700000000}`)) + "." + parts[2]
	now := time.Now().Unix()
	expired := signedToken(env.priv, `{"alg":"EdDSA","typ":"sorus-cap"}`,
		fmt.Sprintf(`{"sub":"writer-1","role":"writer","exp":%d,"iat":%d}`, now-60, now-3600))

	body, err := json.Marshal(submitRequest(SyncArticle{Title: "認証されない提出", ContentMarkdown: "本文"}, localImages(t, 32, 24)...))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name          string
		authorization string
		wantChallenge string
		wantMessage   string
	}{
		{"missing header", "", "Bearer", "Bearer トークン"},
		{"basic scheme", "Basic d3JpdGVyOnB3", `Bearer error="invalid_request"`, "Bearer トークン"},
		{"empty bearer", "Bearer ", `Bearer error="invalid_request"`, "Bearer トークン"},
		{"garbage token", "Bearer not-a-token", `Bearer error="invalid_token"`, "無効"},
		{"signed by another key", "Bearer " + foreign, `Bearer error="invalid_token"`, "無効"},
		{"tampered role", "Bearer " + escalated, `Bearer error="invalid_token"`, "無効"},
		{"expired", "Bearer " + expired, `Bearer error="invalid_token"`, "有効期限"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := env.callRaw(tt.authorization, echo.MIMEApplicationJSON, body)
			expectSyncStatus(t, rec, http.StatusUnauthorized)
			if got := rec.Header().Get(echo.HeaderWWWAuthenticate); got != tt.wantChallenge {
				t.Errorf("WWW-Authenticate = %q, want %q", got, tt.wantChallenge)
			}
			if msg := syncErrorMessage(t, rec); !strings.Contains(msg, tt.wantMessage) {
				t.Errorf("message = %q, want it to contain %q", msg, tt.wantMessage)
			}
		})
	}
	if n := env.countRows(`SELECT COUNT(*) FROM articles`); n != 0 {
		t.Errorf("rejected requests saved %d articles", n)
	}
	if files := env.uploadedFiles(); len(files) != 0 {
		t.Errorf("rejected requests saved images: %v", files)
	}

	// 同じボディでも、正しいトークンなら受け付ける（上の拒否がボディのせいではないことの確認）。
	expectSyncStatus(t, env.callRaw("bearer "+valid, echo.MIMEApplicationJSON, body), http.StatusOK)
}

func TestSyncAPIPermissions(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	// 書き手も公開前の記事の一覧（fetch_pending）を読める（自分の記事だけ。TestSyncWriterSeesOnlyOwnUnpublished）。
	allowed := map[auth.Role]map[string]bool{
		auth.RoleWriter: {SyncActionSubmitDraft: true, SyncActionFetchPending: true},
		auth.RoleEditor: {SyncActionSubmitDraft: true, SyncActionFetchPending: true, SyncActionPublishArticle: true},
		auth.RoleAdmin: {SyncActionSubmitDraft: true, SyncActionFetchPending: true, SyncActionPublishArticle: true,
			SyncActionSyncSettings: true},
	}
	actions := []string{SyncActionSubmitDraft, SyncActionFetchPending, SyncActionPublishArticle, SyncActionSyncSettings}

	for _, role := range []auth.Role{auth.RoleWriter, auth.RoleEditor, auth.RoleAdmin} {
		for _, action := range actions {
			t.Run(string(role)+"/"+action, func(t *testing.T) {
				reviewID := env.seedReview("権限確認 "+string(role)+" "+action, "")
				siteName := env.server.cfg.SiteName
				var req SyncRequest
				switch action {
				case SyncActionSubmitDraft:
					req = submitRequest(SyncArticle{Title: "提出 " + string(role), ContentMarkdown: "本文"})
				case SyncActionFetchPending:
					req = SyncRequest{Action: action}
				case SyncActionPublishArticle:
					req = env.latest(publishRequest(reviewID))
				case SyncActionSyncSettings:
					req = SyncRequest{Action: action, Settings: &SyncSettings{SiteName: strPtr("変更後 " + string(role))}}
				}
				rec := env.call(env.token("member-"+string(role), role), req)

				if allowed[role][action] {
					expectSyncStatus(t, rec, http.StatusOK)
					return
				}
				expectSyncStatus(t, rec, http.StatusForbidden)
				if msg := syncErrorMessage(t, rec); !strings.Contains(msg, action) {
					t.Errorf("message = %q, want it to name the action", msg)
				}
				// 拒否した操作は何も変更しない。
				if st := env.mustGetArticle(reviewID).Status; st != article.StatusReview {
					t.Errorf("forbidden %s changed article status to %s", action, st)
				}
				if env.server.cfg.SiteName != siteName {
					t.Errorf("forbidden %s changed site name to %q", action, env.server.cfg.SiteName)
				}
			})
		}
	}
}

func TestSyncAPIRequestValidation(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	admin := env.token("chief-admin", auth.RoleAdmin)
	draftID := seedArticle(t, env.db, article.Article{Title: "下書き", Status: article.StatusDraft})

	t.Run("content type", func(t *testing.T) {
		rec := env.callRaw("Bearer "+admin, "text/plain", []byte(`{"action":"fetch_pending"}`))
		expectSyncStatus(t, rec, http.StatusUnsupportedMediaType)
		// charset 付きの application/json は受け付ける。
		rec = env.callRaw("Bearer "+admin, "application/json; charset=utf-8", []byte(`{"action":"fetch_pending"}`))
		expectSyncStatus(t, rec, http.StatusOK)
	})

	raw := []struct {
		name string
		body string
		want int
	}{
		{"empty body", ``, http.StatusBadRequest},
		{"invalid json", `{"action":`, http.StatusBadRequest},
		{"trailing data", `{"action":"fetch_pending"} {}`, http.StatusBadRequest},
		{"invalid base64 image", `{"action":"submit_draft","article":{"title":"t"},"images":[{"name":"a","data":"%%%"}]}`, http.StatusBadRequest},
	}
	for _, tt := range raw {
		t.Run(tt.name, func(t *testing.T) {
			expectSyncStatus(t, env.callRaw("Bearer "+admin, echo.MIMEApplicationJSON, []byte(tt.body)), tt.want)
		})
	}

	tests := []struct {
		name string
		req  SyncRequest
		want int
	}{
		{"missing action", SyncRequest{}, http.StatusBadRequest},
		{"unknown action", SyncRequest{Action: "delete_everything"}, http.StatusBadRequest},
		{"submit without article", SyncRequest{Action: SyncActionSubmitDraft}, http.StatusBadRequest},
		{"submit with blank title", submitRequest(SyncArticle{Title: "  ", ContentMarkdown: "本文"}), http.StatusUnprocessableEntity},
		{"submit with malformed id", submitRequest(SyncArticle{ID: "../../etc", Title: "t"}), http.StatusBadRequest},
		{"publish without id", SyncRequest{Action: SyncActionPublishArticle}, http.StatusBadRequest},
		{"publish malformed id", publishRequest("a b"), http.StatusBadRequest},
		{"publish unknown id", publishRequest("0123456789abcdef0123456789abcdef"), http.StatusNotFound},
		{"publish draft", publishRequest(draftID), http.StatusConflict},
		{"settings missing", SyncRequest{Action: SyncActionSyncSettings}, http.StatusBadRequest},
		{"settings empty", SyncRequest{Action: SyncActionSyncSettings, Settings: &SyncSettings{}}, http.StatusBadRequest},
		{"settings base url scheme", SyncRequest{Action: SyncActionSyncSettings,
			Settings: &SyncSettings{BaseURL: strPtr("javascript:alert(1)")}}, http.StatusUnprocessableEntity},
		{"settings base url query", SyncRequest{Action: SyncActionSyncSettings,
			Settings: &SyncSettings{BaseURL: strPtr("https://example.com/?a=b")}}, http.StatusUnprocessableEntity},
		{"settings unknown theme", SyncRequest{Action: SyncActionSyncSettings,
			Settings: &SyncSettings{Theme: strPtr("no-such-theme")}}, http.StatusUnprocessableEntity},
		{"settings too long", SyncRequest{Action: SyncActionSyncSettings,
			Settings: &SyncSettings{SiteName: strPtr(strings.Repeat("長", maxSettingRunes+1))}}, http.StatusUnprocessableEntity},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expectSyncStatus(t, env.call(admin, tt.req), tt.want)
		})
	}
	if st := env.mustGetArticle(draftID).Status; st != article.StatusDraft {
		t.Errorf("draft status = %s after rejected publish", st)
	}
}

func TestSyncAPISubmitDraft(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	catID := seedCategory(t, env.db, "研究", "research", "")
	writer := env.token("tanaka", auth.RoleWriter)
	const id = "0123456789abcdef0123456789abcdef"

	rec := env.call(writer, submitRequest(SyncArticle{
		ID: id, Title: "  写真部の秋季展示会 ", Slug: "photo-exhibition", Category: categoryUID(t, env.db, "research"),
		ContentMarkdown: "# 展示会\r\n\r\n体育館で秋季展示会が開かれた。", Excerpt: " 写真部の展示 ",
	}))
	expectSyncStatus(t, rec, http.StatusOK)
	if cc := rec.Header().Get(echo.HeaderCacheControl); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	res := decodeSync[SyncSubmitResponse](t, rec)
	if res.Action != SyncActionSubmitDraft || !res.Created {
		t.Errorf("response = %+v, want created submit_draft", res)
	}
	want := SyncArticleRef{ID: id, Slug: "photo-exhibition", Status: article.StatusReview, Category: "research",
		URL: "/articles/photo-exhibition"}
	if got := res.Article; got.ID != want.ID || got.Slug != want.Slug || got.Status != want.Status ||
		got.Category != want.Category || got.URL != want.URL || got.PublishedAt != nil {
		t.Errorf("article = %+v, want %+v", got, want)
	}
	if res.Images == nil || len(res.Images) != 0 {
		t.Errorf("images = %#v, want empty list", res.Images)
	}

	a := env.mustGetArticle(id)
	if a.Status != article.StatusReview || a.Title != "写真部の秋季展示会" || a.Excerpt != "写真部の展示" ||
		a.CategoryID != catID || strings.Contains(a.ContentMarkdown, "\r") || !strings.Contains(a.ContentHTML, "<h1") {
		t.Errorf("saved article = %+v", a)
	}

	// トークンの sub に対応するユーザーがいなければ、ログインできない同期用のユーザーを作成する。
	var author auth.User
	if err := env.db.Get(&author, `SELECT id, username, display_name, password_hash, role, created_at FROM users WHERE id = ?`,
		a.AuthorID); err != nil {
		t.Fatalf("author: %v", err)
	}
	if !strings.HasPrefix(author.ID, syncUserIDPrefix) || author.DisplayName != "tanaka" || author.Role != auth.RoleWriter {
		t.Errorf("author = %+v", author)
	}
	if auth.CheckPassword("", author.PasswordHash) || auth.CheckPassword("tanaka", author.PasswordHash) {
		t.Error("sync user must not be able to log in")
	}

	// 校閲待ちの記事は公開ページに出さない。
	expectSyncStatus(t, env.get("/articles/photo-exhibition"), http.StatusNotFound)

	t.Run("resubmit updates own article and keeps slug", func(t *testing.T) {
		rec := env.call(writer, env.latest(submitRequest(SyncArticle{ID: id, Title: "写真部の秋季展示会（改訂）", ContentMarkdown: "改訂した本文"})))
		expectSyncStatus(t, rec, http.StatusOK)
		res := decodeSync[SyncSubmitResponse](t, rec)
		if res.Created || res.Article.Slug != "photo-exhibition" || res.Article.Category != "research" {
			t.Errorf("response = %+v, want update keeping slug and category", res)
		}
		a := env.mustGetArticle(id)
		if a.Title != "写真部の秋季展示会（改訂）" || a.ContentMarkdown != "改訂した本文" || a.AuthorID != author.ID {
			t.Errorf("updated article = %+v", a)
		}
		// 更新の間だけ獲得した編集ロックは、保存後に解放する。
		if a.LockedBy != nil {
			t.Errorf("lock left after resubmission: locked_by = %q", *a.LockedBy)
		}
		if n := env.countRows(`SELECT COUNT(*) FROM users WHERE id LIKE 'sync-%'`); n != 1 {
			t.Errorf("sync users = %d, want 1 (reused)", n)
		}
		if n := env.countRows(`SELECT COUNT(*) FROM article_revisions WHERE article_id = ?`, id); n != 2 {
			t.Errorf("revisions = %d, want 2", n)
		}
	})

	// ほかの書き手は、人の公開前の記事を提出で書き換えられない。今の本文も編集ロックも渡さない（TestSyncWriterCannotTouchOthersUnpublished）。
	t.Run("another writer cannot update", func(t *testing.T) {
		before := env.mustGetArticle(id)
		rec := env.call(env.token("someone-else", auth.RoleWriter), env.latest(submitRequest(SyncArticle{ID: id, Title: "共同で直した見出し", ContentMarkdown: "本文"})))
		expectSyncStatus(t, rec, http.StatusForbidden)
		if strings.Contains(rec.Body.String(), before.ContentMarkdown) {
			t.Errorf("forbidden response leaked the article: %s", rec.Body.String())
		}
		if a := env.mustGetArticle(id); a.Title != before.Title || a.AuthorID != author.ID || !a.UpdatedAt.Equal(before.UpdatedAt) || a.LockedBy != nil {
			t.Errorf("article after another writer's update = %+v, want unchanged and unlocked", a)
		}
	})

	t.Run("editor can update", func(t *testing.T) {
		rec := env.call(env.token("desk", auth.RoleEditor), env.latest(submitRequest(SyncArticle{ID: id, Title: "編集者が整えた見出し", ContentMarkdown: "本文"})))
		expectSyncStatus(t, rec, http.StatusOK)
		if a := env.mustGetArticle(id); a.Title != "編集者が整えた見出し" || a.AuthorID != author.ID {
			t.Errorf("article after editor update = %+v, want title changed and author kept", a)
		}
	})

	t.Run("locked by another user", func(t *testing.T) {
		if _, err := env.server.locker.Acquire(context.Background(), id, chief.ID); err != nil {
			t.Fatal(err)
		}
		onCleanup(t, func() { _ = env.server.locker.Release(context.Background(), id, chief.ID) })
		rec := env.call(writer, submitRequest(SyncArticle{ID: id, Title: "編集中に提出"}))
		expectSyncStatus(t, rec, http.StatusConflict)
		if !strings.Contains(syncErrorMessage(t, rec), chief.DisplayName) {
			t.Errorf("message does not name the lock holder: %s", rec.Body.String())
		}
	})

	t.Run("published article cannot be resubmitted", func(t *testing.T) {
		pubID := seedArticle(t, env.db, article.Article{Title: "公開済み", Slug: "already-live", Status: article.StatusPublished,
			AuthorID: author.ID})
		rec := env.call(writer, submitRequest(SyncArticle{ID: pubID, Title: "公開済みを差し替え"}))
		expectSyncStatus(t, rec, http.StatusConflict)
		if a := env.mustGetArticle(pubID); a.Status != article.StatusPublished || a.Title != "公開済み" {
			t.Errorf("published article changed: %+v", a)
		}
		expectSyncStatus(t, env.get("/articles/already-live"), http.StatusOK)
	})

	t.Run("token isolation prevents impersonating existing users", func(t *testing.T) {
		// 既存ユーザーと同じ sub であっても、jti ベースの独立した同期ユーザーになりすましを防ぐ
		for sub, existingID := range map[string]string{studentA.ID: studentA.ID, studentB.Username: studentB.ID} {
			req := submitRequest(SyncArticle{Title: "提出 " + sub, Category: "new-category-id"})
			req.Category = &SyncCategory{UID: "new-category-id", Slug: "new-category", Name: "新しいカテゴリ"}
			rec := env.call(env.token(sub, auth.RoleWriter), req)
			expectSyncStatus(t, rec, http.StatusOK)
			res := decodeSync[SyncSubmitResponse](t, rec)
			a := env.mustGetArticle(res.Article.ID)
			if a.AuthorID == existingID {
				t.Errorf("sub %q must not impersonate existing user %q", sub, existingID)
			}
			if !strings.HasPrefix(a.AuthorID, syncUserIDPrefix+"tok-") {
				t.Errorf("author ID = %q, want sync-tok- prefix", a.AuthorID)
			}
			// 公開サーバーに無いカテゴリは、届いた内容で作る。
			var category string
			if err := env.db.Get(&category, `SELECT slug || '/' || name FROM categories WHERE id = ?`, a.CategoryID); err != nil {
				t.Fatal(err)
			}
			if category != "new-category/新しいカテゴリ" || res.Article.Category != "new-category" {
				t.Errorf("sub %q: category = %q (%q), want a new category", sub, category, res.Article.Category)
			}
			if len(res.Article.ID) != 32 {
				t.Errorf("generated id = %q", res.Article.ID)
			}
		}
	})
}

// 複数の人が同じ新しい記事 ID で同時に提出しても、作成できるのは最初の1件だけで、
// 後から来た提出が存在確認と保存の間に作成された記事を作成で上書きしない（作成済みの記事への提出は更新になる）。
// 作成済みのほかの人の記事を更新できる立場で確かめるため、提出するのは編集者にする（書き手がほかの人の公開前の記事に
// 送れば 403。TestSyncWriterCannotTouchOthersUnpublished）。
func TestSyncAPISubmitDraftConcurrentSameNewID(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	const id = "fedcba9876543210fedcba9876543210"
	const writers = 8
	tokens := make([]string, writers)
	for i := range tokens {
		tokens[i] = env.token(fmt.Sprintf("writer-%d", i), auth.RoleEditor)
	}
	// 全員が同じ画像を添える。作成に負けた提出が、勝った提出の参照する画像を削除しないことも確かめる。
	images := localImages(t, 1300, 700)

	recs := make([]*httptest.ResponseRecorder, writers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range tokens {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			recs[i] = env.call(tokens[i], submitRequest(SyncArticle{ID: id, Title: fmt.Sprintf("同時提出 %d", i)}, images...))
		}(i)
	}
	close(start)
	wg.Wait()

	winner := -1
	saved := map[string]bool{}
	for i, rec := range recs {
		switch rec.Code {
		case http.StatusOK:
			saved[fmt.Sprintf("同時提出 %d", i)] = true
			if res := decodeSync[SyncSubmitResponse](t, rec); res.Created {
				if winner >= 0 {
					t.Errorf("writers %d and %d both created article %s", winner, i, id)
				}
				winner = i
			}
		case http.StatusConflict:
		default:
			t.Errorf("writer %d: status %d, want 200 or 409\nbody: %s", i, rec.Code, rec.Body.String())
		}
	}
	if winner < 0 {
		t.Fatal("no submission created the article")
	}
	a := env.mustGetArticle(id)
	if !saved[a.Title] {
		t.Errorf("title = %q, want one of the saved submissions %v", a.Title, saved)
	}
	var author string
	if err := env.db.Get(&author, `SELECT display_name FROM users WHERE id = ?`, a.AuthorID); err != nil || author != fmt.Sprintf("writer-%d", winner) {
		t.Errorf("author = %q (%v), want writer-%d", author, err, winner)
	}
	if n := env.countRows(`SELECT COUNT(*) FROM article_revisions WHERE article_id = ?`, id); n != len(saved) {
		t.Errorf("revisions = %d, want %d (one per saved submission)", n, len(saved))
	}
	for _, img := range images {
		if got, err := os.ReadFile(filepath.Join(env.uploadDir, img.Name)); err != nil || !bytes.Equal(got, img.Data) {
			t.Errorf("image %s of the saved submission: %v", img.Name, err)
		}
	}
}

func TestSyncAPISubmitDraftImages(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	writer := env.token("tanaka", auth.RoleWriter)
	images := localImages(t, 64, 48)
	large := images[1].Name
	const id = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	req := submitRequest(SyncArticle{ID: id, Title: "画像付きの記事", ContentMarkdown: "![写真](/uploads/" + large + ")"}, images...)

	rec := env.call(writer, req)
	expectSyncStatus(t, rec, http.StatusOK)
	res := decodeSync[SyncSubmitResponse](t, rec)
	if len(res.Images) != len(images) {
		t.Fatalf("images = %v, want %d", res.Images, len(images))
	}
	for i, img := range images {
		if res.Images[i] != UploadURLPrefix+img.Name {
			t.Errorf("images[%d] = %q, want %q", i, res.Images[i], UploadURLPrefix+img.Name)
		}
		got, err := os.ReadFile(filepath.Join(env.uploadDir, img.Name))
		if err != nil {
			t.Fatalf("saved image %s: %v", img.Name, err)
		}
		if !bytes.Equal(got, img.Data) {
			t.Errorf("saved image %s differs from the submitted data", img.Name)
		}
	}
	if files := env.uploadedFiles(); len(files) != len(images) {
		t.Errorf("upload dir = %v, want only the %d images (no temp files)", files, len(images))
	}
	served := env.get(UploadURLPrefix + large)
	expectSyncStatus(t, served, http.StatusOK)
	if !bytes.Equal(served.Body.Bytes(), images[1].Data) {
		t.Error("served image differs from the submitted data")
	}

	t.Run("identical resubmission is accepted", func(t *testing.T) {
		expectSyncStatus(t, env.call(writer, env.latest(req)), http.StatusOK)
		if files := env.uploadedFiles(); len(files) != len(images) {
			t.Errorf("upload dir = %v after resubmission", files)
		}
	})

	t.Run("different content under an existing name is rejected", func(t *testing.T) {
		other := localImages(t, 40, 30)
		fresh := SyncImage{Name: strings.Repeat("b", 32) + "-1200.webp", Data: other[1].Data}
		clash := SyncImage{Name: large, Data: other[1].Data}
		rec := env.call(writer, submitRequest(SyncArticle{ID: id, Title: "差し替えの試み"}, fresh, clash))
		expectSyncStatus(t, rec, http.StatusConflict)
		got, err := os.ReadFile(filepath.Join(env.uploadDir, large))
		if err != nil || !bytes.Equal(got, images[1].Data) {
			t.Errorf("existing image was overwritten (err=%v)", err)
		}
		// 同じ要求で先に保存した画像も消し、記事も更新しない。
		if _, err := os.Stat(filepath.Join(env.uploadDir, fresh.Name)); !os.IsNotExist(err) {
			t.Errorf("image saved before the conflict was not removed: %v", err)
		}
		if a := env.mustGetArticle(id); a.Title != "画像付きの記事" {
			t.Errorf("article updated despite image conflict: %q", a.Title)
		}
	})

	pngData := pngBytes(t, 8, 8)
	corrupt := append([]byte("RIFF\x10\x00\x00\x00WEBPVP8 "), bytes.Repeat([]byte{0xff}, 32)...)
	bad := []struct {
		name  string
		image SyncImage
		want  int
	}{
		{"path traversal", SyncImage{Name: "../" + large, Data: images[1].Data}, http.StatusUnprocessableEntity},
		{"nested path", SyncImage{Name: "sub/" + large, Data: images[1].Data}, http.StatusUnprocessableEntity},
		{"unexpected name", SyncImage{Name: "evil.webp", Data: images[1].Data}, http.StatusUnprocessableEntity},
		{"other extension", SyncImage{Name: strings.Repeat("c", 32) + "-1200.html", Data: images[1].Data}, http.StatusUnprocessableEntity},
		{"png disguised as webp", SyncImage{Name: strings.Repeat("d", 32) + "-1200.webp", Data: pngData}, http.StatusUnsupportedMediaType},
		{"corrupt webp", SyncImage{Name: strings.Repeat("e", 32) + "-1200.webp", Data: corrupt}, http.StatusUnprocessableEntity},
		{"empty data", SyncImage{Name: strings.Repeat("f", 32) + "-1200.webp"}, http.StatusUnsupportedMediaType},
	}
	for _, tt := range bad {
		t.Run(tt.name, func(t *testing.T) {
			before := env.uploadedFiles()
			rec := env.call(writer, submitRequest(SyncArticle{Title: "不正な画像 " + tt.name}, tt.image))
			expectSyncStatus(t, rec, tt.want)
			if after := env.uploadedFiles(); len(after) != len(before) {
				t.Errorf("upload dir changed: %v -> %v", before, after)
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(env.uploadDir), large)); !os.IsNotExist(err) {
				t.Errorf("image escaped the upload dir: %v", err)
			}
		})
	}
	if n := env.countRows(`SELECT COUNT(*) FROM articles WHERE title LIKE '不正な画像%'`); n != 0 {
		t.Errorf("articles with rejected images were saved: %d", n)
	}

	t.Run("duplicate and too many images", func(t *testing.T) {
		rec := env.call(writer, submitRequest(SyncArticle{Title: "重複"}, images[0], images[0]))
		expectSyncStatus(t, rec, http.StatusUnprocessableEntity)
		many := make([]SyncImage, maxSyncImages+1)
		for i := range many {
			many[i] = SyncImage{Name: fmt.Sprintf("%032x-400.webp", i), Data: images[3].Data}
		}
		rec = env.call(writer, submitRequest(SyncArticle{Title: "多すぎる画像"}, many...))
		expectSyncStatus(t, rec, http.StatusUnprocessableEntity)
		if files := env.uploadedFiles(); len(files) != len(images) {
			t.Errorf("upload dir = %d files, want %d", len(files), len(images))
		}
	})
}

func TestSyncAPIFetchPending(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	editor := env.token("desk", auth.RoleEditor)

	rec := env.call(editor, SyncRequest{Action: SyncActionFetchPending})
	expectSyncStatus(t, rec, http.StatusOK)
	if !strings.Contains(rec.Body.String(), `"articles":[]`) {
		t.Errorf("empty queue must be an empty array: %s", rec.Body.String())
	}

	catID := seedCategory(t, env.db, "研究", "research", "")
	seedArticle(t, env.db, article.Article{Title: "下書きの記事", Status: article.StatusDraft})
	seedArticle(t, env.db, article.Article{Title: "公開中の記事", Status: article.StatusPublished})
	first := seedArticle(t, env.db, article.Article{Title: "先に提出した記事", Slug: "first", ContentMarkdown: "一つ目の本文",
		Excerpt: "抜粋", Status: article.StatusReview, CategoryID: catID, AuthorID: studentA.ID})
	if _, err := env.db.Exec(`UPDATE articles SET updated_at = ? WHERE id = ?`, time.Now().UTC().Add(-time.Hour), first); err != nil {
		t.Fatal(err)
	}
	submitted := decodeSync[SyncSubmitResponse](t, env.call(env.token("tanaka", auth.RoleWriter),
		submitRequest(SyncArticle{Title: "後から提出した記事", ContentMarkdown: "二つ目の本文"})))

	for _, role := range []auth.Role{auth.RoleEditor, auth.RoleAdmin} {
		t.Run(string(role), func(t *testing.T) {
			rec := env.call(env.token("reviewer", role), SyncRequest{Action: SyncActionFetchPending})
			expectSyncStatus(t, rec, http.StatusOK)
			res := decodeSync[SyncPendingResponse](t, rec)
			if res.Action != SyncActionFetchPending || len(res.Articles) != 2 {
				t.Fatalf("response = %+v, want 2 pending articles", res)
			}
			got := res.Articles[0]
			if got.ID != first || got.Title != "先に提出した記事" || got.Slug != "first" || got.ContentMarkdown != "一つ目の本文" ||
				got.Excerpt != "抜粋" || got.Status != article.StatusReview || got.Category != got.CategoryContent.UID ||
				got.CategoryContent.Slug != "research" || got.CategoryContent.Name != "研究" || got.AuthorID != studentA.ID || got.AuthorName != studentA.DisplayName {
				t.Errorf("articles[0] = %+v", got)
			}
			if second := res.Articles[1]; second.ID != submitted.Article.ID || second.ContentMarkdown != "二つ目の本文" ||
				second.AuthorName != "tanaka" {
				t.Errorf("articles[1] = %+v", second)
			}
		})
	}
}

func TestSyncAPIPublishArticle(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	searchCount := func(q string) string {
		t.Helper()
		rec := env.get("/search?q=" + url.QueryEscape(q))
		expectSyncStatus(t, rec, http.StatusOK)
		m := regexp.MustCompile(`の検索結果: (\d+)件`).FindStringSubmatch(rec.Body.String())
		if m == nil {
			t.Fatalf("result count not found: %.1000s", rec.Body.String())
		}
		return m[1]
	}

	// ライターが提出し、編集者が承認して公開する（仕様書の検証手順 3）。
	submitted := decodeSync[SyncSubmitResponse](t, env.call(env.token("tanaka", auth.RoleWriter), submitRequest(SyncArticle{
		Title: "吹奏楽部の定期演奏会", Slug: "brass-concert", ContentMarkdown: "ホールで定期演奏会が開かれた。",
	})))
	id := submitted.Article.ID
	expectSyncStatus(t, env.get("/articles/brass-concert"), http.StatusNotFound)
	if n := searchCount("定期演奏会"); n != "0" {
		t.Fatalf("pending article is searchable: %s hits", n)
	}

	rec := env.call(env.token("tanaka", auth.RoleWriter), publishRequest(id))
	expectSyncStatus(t, rec, http.StatusForbidden)

	before := time.Now().UTC().Add(-time.Second)
	rec = env.call(env.token("desk", auth.RoleEditor), env.latest(publishRequest(id)))
	expectSyncStatus(t, rec, http.StatusOK)
	res := decodeSync[SyncPublishResponse](t, rec)
	if res.Action != SyncActionPublishArticle || res.Article.ID != id || res.Article.Status != article.StatusPublished ||
		res.Article.URL != "/articles/brass-concert" || res.Article.PublishedAt == nil || res.Article.PublishedAt.Before(before) {
		t.Errorf("response = %+v", res)
	}
	a := env.mustGetArticle(id)
	if a.Status != article.StatusPublished || a.PublishedAt == nil || a.LockedBy != nil {
		t.Errorf("published article = %+v (lock must be released)", a)
	}
	page := env.get("/articles/brass-concert")
	expectSyncStatus(t, page, http.StatusOK)
	if !strings.Contains(page.Body.String(), "吹奏楽部の定期演奏会") {
		t.Error("public page does not show the published article")
	}
	if n := searchCount("定期演奏会"); n != "1" {
		t.Errorf("published article hits = %s, want 1", n)
	}

	t.Run("already published", func(t *testing.T) {
		rec := env.call(env.token("desk", auth.RoleEditor), env.latest(publishRequest(id)))
		expectSyncStatus(t, rec, http.StatusConflict)
		if !strings.Contains(syncErrorMessage(t, rec), "公開中") {
			t.Errorf("message does not show the current status: %s", rec.Body.String())
		}
	})

	t.Run("locked by another user", func(t *testing.T) {
		reviewID := env.seedReview("編集中の記事", "being-edited")
		if _, err := env.server.locker.Acquire(context.Background(), reviewID, studentB.ID); err != nil {
			t.Fatal(err)
		}
		rec := env.call(env.token("chief-admin", auth.RoleAdmin), env.latest(publishRequest(reviewID)))
		expectSyncStatus(t, rec, http.StatusConflict)
		if st := env.mustGetArticle(reviewID).Status; st != article.StatusReview {
			t.Errorf("locked article status = %s", st)
		}
	})
}

func TestSyncAPISyncSettings(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	adminToken := env.token("chief-admin", auth.RoleAdmin)

	rec := env.call(adminToken, SyncRequest{Action: SyncActionSyncSettings, Settings: &SyncSettings{
		SiteName:        strPtr("  同期したメディア "),
		SiteDescription: strPtr("学生が運営するメディア"),
		BaseURL:         strPtr("https://media.example.ac.jp/"),
		Copyright:       strPtr("(c) 2026 Example University"),
		AnalyticsTag:    strPtr(`<script async src="https://analytics.example.com/a.js"></script>`),
		Theme:           strPtr("magazine"),
	}})
	expectSyncStatus(t, rec, http.StatusOK)
	res := decodeSync[SyncSettingsResponse](t, rec)
	want := SyncSettingsValues{
		SiteName:        "同期したメディア",
		SiteDescription: "学生が運営するメディア",
		BaseURL:         "https://media.example.ac.jp",
		Copyright:       "(c) 2026 Example University",
		AnalyticsTag:    `<script async src="https://analytics.example.com/a.js"></script>`,
		Theme:           "magazine",
		SiteMenu:        []MenuItem{},
		// フッターのサイトマップは、知っていることを伝えるため空でも空の配列で返す。
		SiteFooterMenu: &[]MenuItem{},
		FrontSections:  []FrontSection{{Type: FrontSectionArticleList}},
		// 多言語対応は送っていないため、英語の記事の無い新しいサイトの既定（OFF）のまま返す。
		MultilingualEnabled: boolPtr(false),
		ShowAuthor:          boolPtr(false),
		// OGP 画像のデザインは送っていないため、既定（clean）のまま返す。
		OGImageDesign: strPtr("clean"),
		// AI 機能の ON/OFF は送っていないため、公開サーバーの既定（ON）のまま返す（受け取れる公開サーバーであることも伝わる）。
		AIEnabled: boolPtr(true),
		// 「読者が見るサイト」「公開したら知らせる URL」は送っていないため、未設定のまま返す（知らせる URL は有無だけ）。
		ExternalSiteURL: strPtr(""),
		DeployHookSet:   boolPtr(false),
	}
	if res.Action != SyncActionSyncSettings || !reflect.DeepEqual(res.Settings, want) {
		t.Errorf("response = %+v, want %+v", res, want)
	}
	for key, value := range map[string]string{"site_name": want.SiteName, "site_description": want.SiteDescription,
		"base_url": want.BaseURL, "copyright": want.Copyright, "analytics_tag": want.AnalyticsTag, "theme": want.Theme} {
		if got := env.setting(key); got != value {
			t.Errorf("settings[%s] = %q, want %q", key, got, value)
		}
	}
	if cfg := env.server.cfg; cfg.SiteName != want.SiteName || cfg.SiteDescription != want.SiteDescription || cfg.BaseURL != want.BaseURL {
		t.Errorf("in-memory config not updated: %q %q %q", cfg.SiteName, cfg.SiteDescription, cfg.BaseURL)
	}
	home := env.get("/")
	expectSyncStatus(t, home, http.StatusOK)
	expectContains(t, home.Body.String(), "同期したメディア")

	t.Run("partial update keeps other settings", func(t *testing.T) {
		rec := env.call(adminToken, SyncRequest{Action: SyncActionSyncSettings, Settings: &SyncSettings{Copyright: strPtr("(c) 2027")}})
		expectSyncStatus(t, rec, http.StatusOK)
		res := decodeSync[SyncSettingsResponse](t, rec)
		if res.Settings.Copyright != "(c) 2027" || res.Settings.SiteName != want.SiteName || res.Settings.Theme != want.Theme {
			t.Errorf("settings = %+v", res.Settings)
		}
	})

	t.Run("theme outside the catalog is rejected", func(t *testing.T) {
		// 廃止した mono も、管理画面・エクスポートと同じく 422 で拒否し、公開サーバーの更新を案内する。
		for _, bad := range []string{"mono", "minimal", "editorial", "../news", "NEWS"} {
			rec := env.call(adminToken, SyncRequest{Action: SyncActionSyncSettings, Settings: &SyncSettings{Theme: strPtr(bad)}})
			expectSyncStatus(t, rec, http.StatusUnprocessableEntity)
			if body := rec.Body.String(); !strings.Contains(body, "公開サーバーの SORUS を更新してください") {
				t.Errorf("theme %q error body = %s", bad, body)
			}
		}
		if got := env.setting("theme"); got != want.Theme {
			t.Errorf("theme after rejected sync = %q, want %q", got, want.Theme)
		}
	})

	t.Run("empty site name falls back to default", func(t *testing.T) {
		rec := env.call(adminToken, SyncRequest{Action: SyncActionSyncSettings, Settings: &SyncSettings{SiteName: strPtr(" ")}})
		expectSyncStatus(t, rec, http.StatusOK)
		if got := env.setting("site_name"); got != DefaultSiteName {
			t.Errorf("site_name = %q, want %q", got, DefaultSiteName)
		}
	})

	t.Run("invalid value changes nothing", func(t *testing.T) {
		rec := env.call(adminToken, SyncRequest{Action: SyncActionSyncSettings, Settings: &SyncSettings{
			Copyright: strPtr("(c) 2030"), BaseURL: strPtr("ftp://media.example.ac.jp"),
		}})
		expectSyncStatus(t, rec, http.StatusUnprocessableEntity)
		if got := env.setting("copyright"); got != "(c) 2027" {
			t.Errorf("copyright = %q after rejected update", got)
		}
	})
}

// sync_settings の SNS 共有用サムネイルは、検査した画像を uploads/ に置いて site_og_image にし、トップページなどの
// og:image に使う。差し替え・Name が空の指示（自動生成の画像に戻す）では前の画像のファイルを消す。名前・内容が不正なら
// 何も変えない。送らなければ変えない。
func TestSyncAPISyncSettingsSiteOGImage(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	adminToken := env.token("chief-admin", auth.RoleAdmin)
	sync := func(img *SyncSiteOGImage, other *SyncSettings) *httptest.ResponseRecorder {
		t.Helper()
		in := SyncSettings{}
		if other != nil {
			in = *other
		}
		in.SiteOGImage = img
		return env.call(adminToken, SyncRequest{Action: SyncActionSyncSettings, Settings: &in})
	}
	file := func(u string) string { return filepath.Join(env.uploadDir, strings.TrimPrefix(u, UploadURLPrefix)) }

	first := localImages(t, 1200, 630)[1].Data
	firstName := siteOGImageName(first)
	rec := sync(&SyncSiteOGImage{Name: firstName, Data: first}, nil)
	expectSyncStatus(t, rec, http.StatusOK)
	firstURL := UploadURLPrefix + firstName
	if got := decodeSync[SyncSettingsResponse](t, rec).Settings.SiteOGImage; got != firstURL {
		t.Errorf("response site_og_image = %q, want %q", got, firstURL)
	}
	if got := env.setting(settingSiteOGImage); got != firstURL {
		t.Errorf("site_og_image = %q, want %q", got, firstURL)
	}
	if got, err := os.ReadFile(file(firstURL)); err != nil || !bytes.Equal(got, first) {
		t.Fatalf("stored image: %v (equal %v)", err, bytes.Equal(got, first))
	}
	if got := metaContent(env.get("/").Body.String(), "og:image"); !strings.HasSuffix(got, firstURL) {
		t.Errorf("top og:image = %q, want the synced image", got)
	}

	// 同じ画像を送り直しても、ほかの設定だけを送っても変わらない。
	expectSyncStatus(t, sync(&SyncSiteOGImage{Name: firstName, Data: first}, nil), http.StatusOK)
	expectSyncStatus(t, sync(nil, &SyncSettings{Copyright: strPtr("(c) 2027")}), http.StatusOK)
	if got := env.setting(settingSiteOGImage); got != firstURL {
		t.Errorf("site_og_image = %q after a resend", got)
	}

	// 不正な画像は 422・415 で断り、何も変えない（ほかの項目も保存しない）。
	png := pngBytes(t, 8, 8)
	for name, tc := range map[string]struct {
		img  SyncSiteOGImage
		code int
	}{
		"article image name": {SyncSiteOGImage{Name: localImages(t, 8, 8)[0].Name, Data: first}, http.StatusUnprocessableEntity},
		"path traversal":     {SyncSiteOGImage{Name: "../site-og-0123456789abcdef.webp", Data: first}, http.StatusUnprocessableEntity},
		"name of other data": {SyncSiteOGImage{Name: "site-og-0123456789abcdef.webp", Data: first}, http.StatusUnprocessableEntity},
		"not webp":           {SyncSiteOGImage{Name: siteOGImageName(png), Data: png}, http.StatusUnsupportedMediaType},
		"reset with data":    {SyncSiteOGImage{Data: first}, http.StatusUnprocessableEntity},
	} {
		rec := sync(&tc.img, &SyncSettings{Copyright: strPtr("(c) 2030")})
		if rec.Code != tc.code {
			t.Errorf("%s: status %d, want %d: %s", name, rec.Code, tc.code, rec.Body.String())
		}
	}
	if got := env.setting(settingSiteOGImage); got != firstURL {
		t.Errorf("site_og_image = %q after rejected updates", got)
	}
	if got := env.setting("copyright"); got != "(c) 2027" {
		t.Errorf("copyright = %q after rejected updates", got)
	}
	if entries, _ := filepath.Glob(filepath.Join(env.uploadDir, "*site-og-*")); len(entries) != 1 {
		t.Errorf("site OGP image files = %v, want only the first image", entries)
	}

	// 差し替えると前の画像のファイルを消す。
	second := localImages(t, 1000, 600)[1].Data
	secondURL := UploadURLPrefix + siteOGImageName(second)
	expectSyncStatus(t, sync(&SyncSiteOGImage{Name: siteOGImageName(second), Data: second}, nil), http.StatusOK)
	if got := env.setting(settingSiteOGImage); got != secondURL {
		t.Errorf("site_og_image = %q, want %q", got, secondURL)
	}
	if _, err := os.Stat(file(firstURL)); !os.IsNotExist(err) {
		t.Errorf("previous image still exists: %v", err)
	}

	// Name が空なら設定とファイルを消し、自動生成の画像に戻す。
	rec = sync(&SyncSiteOGImage{}, nil)
	expectSyncStatus(t, rec, http.StatusOK)
	if got := decodeSync[SyncSettingsResponse](t, rec).Settings.SiteOGImage; got != "" {
		t.Errorf("response site_og_image after reset = %q", got)
	}
	if n := env.countRows(`SELECT COUNT(*) FROM settings WHERE key = ?`, settingSiteOGImage); n != 0 {
		t.Errorf("site_og_image remains after reset (%d rows)", n)
	}
	if _, err := os.Stat(file(secondURL)); !os.IsNotExist(err) {
		t.Errorf("image still exists after reset: %v", err)
	}
	if got := metaContent(env.get("/").Body.String(), "og:image"); !strings.HasSuffix(got, "/og-image/site.png") {
		t.Errorf("top og:image after reset = %q", got)
	}
}

// sync_settings の show_author（記事や一覧に執筆者名を表示する）は、管理画面のサイト基本設定と同じ形で保存し、
// 公開サイトの表示（メモリ上の設定）にもすぐ反映する。送らなければ変えない。
func TestSyncAPISyncSettingsShowAuthor(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	adminToken := env.token("chief-admin", auth.RoleAdmin)
	show := true
	rec := env.call(adminToken, SyncRequest{Action: SyncActionSyncSettings, Settings: &SyncSettings{ShowAuthor: &show}})
	expectSyncStatus(t, rec, http.StatusOK)
	res := decodeSync[SyncSettingsResponse](t, rec)
	if res.Settings.ShowAuthor == nil || !*res.Settings.ShowAuthor {
		t.Errorf("response show_author = %v, want true", res.Settings.ShowAuthor)
	}
	if got := env.setting(settingShowAuthor); got != "1" {
		t.Errorf("settings[show_author] = %q, want \"1\"", got)
	}
	if !env.server.getShowAuthor() {
		t.Error("in-memory ShowAuthor was not updated")
	}

	// ほかの項目だけを送っても変わらない。
	rec = env.call(adminToken, SyncRequest{Action: SyncActionSyncSettings, Settings: &SyncSettings{Copyright: strPtr("(c) 2027")}})
	expectSyncStatus(t, rec, http.StatusOK)
	if !env.server.getShowAuthor() || env.setting(settingShowAuthor) != "1" {
		t.Error("show_author changed by an update without show_author")
	}

	hide := false
	rec = env.call(adminToken, SyncRequest{Action: SyncActionSyncSettings, Settings: &SyncSettings{ShowAuthor: &hide}})
	expectSyncStatus(t, rec, http.StatusOK)
	if got := env.setting(settingShowAuthor); got != "0" || env.server.getShowAuthor() {
		t.Errorf("after hiding: settings = %q, in-memory = %v", got, env.server.getShowAuthor())
	}
}

// 同期 API は、1つの IP アドレスからの認証の失敗が続くと、期間が明けるまで正しいトークンの要求も 429 で断る。
// ほかの IP アドレスからの要求は断らない。
func TestSyncAPIRateLimitsAuthFailures(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	good := env.token("chief-admin", auth.RoleAdmin)
	body := []byte(`{"action":"fetch_pending"}`)
	send := func(ip, authorization string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, env.server.cfg.SyncAPIPath, bytes.NewReader(body))
		req.RemoteAddr = ip + ":40000"
		req.Header.Set(echo.HeaderAuthorization, authorization)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		setSyncAppVersion(req.Header)
		// 偽装した X-Forwarded-For では制限を逃れられない。
		req.Header.Set(echo.HeaderXForwardedFor, fmt.Sprintf("198.51.100.%d", len(authorization)%250))
		return env.serve(req)
	}
	for i := 0; i < syncAuthFailureLimit; i++ {
		expectSyncStatus(t, send("203.0.113.7", fmt.Sprintf("Bearer bad-token-%d", i)), http.StatusUnauthorized)
	}
	rec := send("203.0.113.7", "Bearer "+good)
	expectSyncStatus(t, rec, http.StatusTooManyRequests)
	if ra := rec.Header().Get("Retry-After"); ra == "" {
		t.Error("429 without Retry-After")
	}
	expectSyncStatus(t, send("203.0.113.8", "Bearer "+good), http.StatusOK)
}

// syncRateLimiter は期間の中の回数だけを数え、期間が明けたら数え直す。
func TestSyncRateLimiterWindow(t *testing.T) {
	t.Parallel()
	l := newSyncRateLimiter(2, time.Minute)
	start := time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC)
	if l.hit("a", start) != 0 || l.hit("a", start.Add(time.Second)) != 0 {
		t.Fatal("hits within the limit were refused")
	}
	if wait := l.hit("a", start.Add(2*time.Second)); wait != 58*time.Second {
		t.Errorf("wait = %v, want 58s", wait)
	}
	if l.blocked("a", start.Add(30*time.Second)) == 0 {
		t.Error("not blocked within the window")
	}
	if l.blocked("b", start) != 0 || l.hit("b", start) != 0 {
		t.Error("another client was limited")
	}
	if l.blocked("a", start.Add(time.Minute)) != 0 || l.hit("a", start.Add(time.Minute)) != 0 {
		t.Error("still limited after the window")
	}
}

// PC で「記事や一覧に執筆者名を表示する」を変えて「公開サーバーへ反映する」を押すと、公開サーバーにも保存され、
// 公開サーバーの表示（メモリ上の設定）も切り替わる。
func TestRemoteSettingsPushShowAuthor(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	adm := env.local.loggedIn(admin)
	for _, show := range []bool{true, false} {
		form := url.Values{"site_name": {"新聞部ウェブ"}, "site_description": {""}, "base_url": {""}, "copyright": {""}, "analytics_tag": {""}}
		if show {
			form.Set("show_author", "1")
		}
		expectRedirect(t, adm.postForm("/admin/settings/general", form), "/admin/settings/general")
		var out struct {
			Message  string             `json:"message"`
			Settings SyncSettingsValues `json:"settings"`
		}
		expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, &out), http.StatusOK)
		if out.Settings.ShowAuthor == nil || *out.Settings.ShowAuthor != show {
			t.Errorf("show=%v: pushed show_author = %v", show, out.Settings.ShowAuthor)
		}
		if strings.Contains(out.Message, "執筆者名") {
			t.Errorf("show=%v: message mentions an unsupported server: %q", show, out.Message)
		}
		if got := env.remote.server.getShowAuthor(); got != show {
			t.Errorf("show=%v: public server ShowAuthor = %v", show, got)
		}
		if got, want := env.remote.setting(settingShowAuthor), formatShowAuthor(show); got != want {
			t.Errorf("show=%v: public server settings[show_author] = %q, want %q", show, got, want)
		}
	}
}

// 記事・固定ページのアイキャッチ画像の URL を公開サーバーに保存する。項目が無い（古いローカル CMS）更新では今の値を保ち、
// 空文字なら外す。/ で始まるパスか http(s) の URL 以外は断る。
func TestSyncAPIFeaturedImageURL(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	editor := env.token("desk", auth.RoleEditor)
	const (
		postID = "0123456789abcdef0123456789abcd01"
		pageID = "0123456789abcdef0123456789abcd02"
		cover  = "/uploads/0123456789abcdef0123456789abcdef-1200.webp"
		other  = "https://cdn.example.jp/cover.webp"
	)
	featured := func(id string) string {
		t.Helper()
		return env.mustGetArticle(id).FeaturedImage
	}
	publishWith := func(a SyncArticle) *httptest.ResponseRecorder {
		t.Helper()
		return env.call(editor, env.latest(SyncRequest{Action: SyncActionPublishArticle, Article: &a}))
	}

	for _, tc := range []struct {
		name string
		id   string
		kind article.Kind
		slug string
	}{
		{"post", postID, article.KindPost, "featured-post"},
		{"page", pageID, article.KindPage, "featured-page"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := SyncArticle{ID: tc.id, Title: "アイキャッチの同期", Slug: tc.slug, Kind: tc.kind, ContentMarkdown: "本文"}

			// 提出（submit_draft）で新しく作るときに保存する。
			withCover := base
			withCover.FeaturedImageURL = strPtr("  " + cover + " ")
			expectSyncStatus(t, env.call(editor, submitRequest(withCover)), http.StatusOK)
			if got := featured(tc.id); got != cover {
				t.Fatalf("after submit: featured_image_url = %q, want %q", got, cover)
			}

			// 直接公開（publish_article）で別の画像に替える。
			withOther := base
			withOther.FeaturedImageURL = strPtr(other)
			expectSyncStatus(t, publishWith(withOther), http.StatusOK)
			if got := featured(tc.id); got != other {
				t.Fatalf("after publish: featured_image_url = %q, want %q", got, other)
			}

			// 項目の無い更新（古いローカル CMS）は今の値を保つ。JSON に featured_image_url が出ないことも確かめる。
			if b, _ := json.Marshal(base); strings.Contains(string(b), "featured_image_url") {
				t.Fatalf("nil FeaturedImageURL must be omitted: %s", b)
			}
			expectSyncStatus(t, publishWith(base), http.StatusOK)
			if got := featured(tc.id); got != other {
				t.Fatalf("update without the field: featured_image_url = %q, want %q (kept)", got, other)
			}

			// 空文字は外す。
			cleared := base
			cleared.FeaturedImageURL = strPtr("")
			expectSyncStatus(t, publishWith(cleared), http.StatusOK)
			if got := featured(tc.id); got != "" {
				t.Fatalf("after clear: featured_image_url = %q, want empty", got)
			}
		})
	}

	t.Run("invalid url is rejected", func(t *testing.T) {
		for _, bad := range []string{"javascript:alert(1)", "//evil.example/x.webp", "data:image/png;base64,AAAA", "/uploads/a b.webp"} {
			a := SyncArticle{ID: postID, Title: "アイキャッチの同期", Slug: "featured-post", ContentMarkdown: "本文", FeaturedImageURL: strPtr(bad)}
			rec := publishWith(a)
			expectSyncStatus(t, rec, http.StatusUnprocessableEntity)
			if !strings.Contains(syncErrorMessage(t, rec), "featured_image_url") {
				t.Errorf("%q: message = %s", bad, rec.Body.String())
			}
		}
		if got := featured(postID); got != "" {
			t.Errorf("rejected request changed featured_image_url to %q", got)
		}
	})
}

// sync_settings の og_image_design（自動生成の OGP 画像のデザイン）は基本設定と同じキーに保存し、応答で返す。
// 知らない値は clean にし、送らなければ変えない。
func TestSyncAPISyncSettingsOGImageDesign(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	adminToken := env.token("chief-admin", auth.RoleAdmin)
	rec := env.call(adminToken, SyncRequest{Action: SyncActionSyncSettings, Settings: &SyncSettings{OGImageDesign: strPtr("rich")}})
	expectSyncStatus(t, rec, http.StatusOK)
	res := decodeSync[SyncSettingsResponse](t, rec)
	if res.Settings.OGImageDesign == nil || *res.Settings.OGImageDesign != "rich" {
		t.Errorf("response og_image_design = %v, want rich", res.Settings.OGImageDesign)
	}
	if got := env.setting(settingOGImageDesign); got != "rich" {
		t.Errorf("settings[og_image_design] = %q", got)
	}

	rec = env.call(adminToken, SyncRequest{Action: SyncActionSyncSettings, Settings: &SyncSettings{Copyright: strPtr("(c) 2027")}})
	expectSyncStatus(t, rec, http.StatusOK)
	if got := env.setting(settingOGImageDesign); got != "rich" {
		t.Errorf("og_image_design changed by an update without it: %q", got)
	}

	rec = env.call(adminToken, SyncRequest{Action: SyncActionSyncSettings, Settings: &SyncSettings{OGImageDesign: strPtr("neon")}})
	expectSyncStatus(t, rec, http.StatusOK)
	if res := decodeSync[SyncSettingsResponse](t, rec); res.Settings.OGImageDesign == nil || *res.Settings.OGImageDesign != "clean" {
		t.Errorf("unknown design response = %v", res.Settings.OGImageDesign)
	}
	if got := env.setting(settingOGImageDesign); got != "clean" {
		t.Errorf("unknown design saved as %q", got)
	}
}

// pendingIDs は fetch_pending の一覧の記事 ID を並び順のまま返す。
func pendingIDs(list []SyncPendingArticle) []string {
	ids := []string{}
	for _, p := range list {
		ids = append(ids, p.ID)
	}
	return ids
}

// fetch_pending は書き手にも開くが、4つの一覧（校閲待ち・予約中・下書き・変更案のある公開中）のどれにも自分の記事だけを入れる。
// ほかの人の公開前の記事と、ほかの人の記事に届いた変更案は、本文はもちろん記事 ID も返さない。編集者以上は今までどおりすべてを受け取る。
func TestSyncWriterSeesOnlyOwnUnpublished(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	hanako, hanakoID := env.syncMember("花子", auth.RoleWriter)
	taro := env.token("太郎", auth.RoleWriter)
	editor := env.token("編集長", auth.RoleEditor)
	past, future := time.Now().UTC().Add(-time.Hour), time.Now().UTC().Add(time.Hour)

	// 花子の記事（提出した校閲待ち・下書き・予約中・変更案の届いた公開中）と、ほかの人の同じ状態の記事。
	ownReview := decodeSync[SyncSubmitResponse](t, env.call(hanako, submitRequest(SyncArticle{Title: "花子の提出", ContentMarkdown: "花子の提出の本文"}))).Article.ID
	ownDraft := seedArticle(t, env.db, article.Article{Title: "花子の下書き", ContentMarkdown: "花子の下書きの本文", Status: article.StatusDraft, AuthorID: hanakoID})
	ownScheduled := seedArticle(t, env.db, article.Article{Title: "花子の予約", ContentMarkdown: "花子の予約の本文", Status: article.StatusPublished,
		PublishedAt: &future, AuthorID: hanakoID})
	ownLive := seedArticle(t, env.db, article.Article{Title: "花子の公開記事", Status: article.StatusPublished, PublishedAt: &past, AuthorID: hanakoID})
	env.seedProposal(ownLive, "own-prop", mcp.ProposalChanges{Title: strPtr("花子の記事への案")})
	othersReview := seedArticle(t, env.db, article.Article{Title: "人の提出", ContentMarkdown: "人の提出の本文", Status: article.StatusReview})
	othersDraft := seedArticle(t, env.db, article.Article{Title: "人の下書き", ContentMarkdown: "人の下書きの本文", Status: article.StatusDraft})
	othersScheduled := seedArticle(t, env.db, article.Article{Title: "人の予約", ContentMarkdown: "人の予約の本文", Status: article.StatusPublished, PublishedAt: &future})
	othersLive := seedArticle(t, env.db, article.Article{Title: "人の公開記事", Status: article.StatusPublished, PublishedAt: &past})
	env.seedProposal(othersLive, "others-prop", mcp.ProposalChanges{Title: strPtr("人の記事への案")})

	rec := env.call(hanako, SyncRequest{Action: SyncActionFetchPending})
	expectSyncStatus(t, rec, http.StatusOK)
	res := decodeSync[SyncPendingResponse](t, rec)
	got := map[string][]string{"articles": pendingIDs(res.Articles), "scheduled": pendingIDs(res.Scheduled),
		"drafts": pendingIDs(res.Drafts), "proposals": pendingIDs(res.Proposals)}
	want := map[string][]string{"articles": {ownReview}, "scheduled": {ownScheduled}, "drafts": {ownDraft}, "proposals": {ownLive}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("writer fetch_pending = %v, want only own articles %v", got, want)
	}
	// 自分の公開前の記事は本文ごと受け取れる（別の PC で続きから書ける）。
	if res.Articles[0].ContentMarkdown != "花子の提出の本文" || res.Drafts[0].ContentMarkdown != "花子の下書きの本文" ||
		res.Scheduled[0].ContentMarkdown != "花子の予約の本文" || res.Proposals[0].PendingProposal == nil || res.Proposals[0].PendingProposal.ID != "own-prop" {
		t.Errorf("own articles = %+v", res)
	}
	body := rec.Body.String()
	for _, leak := range []string{othersReview, othersDraft, othersScheduled, othersLive, "others-prop",
		"人の提出の本文", "人の下書きの本文", "人の予約の本文"} {
		if strings.Contains(body, leak) {
			t.Errorf("writer fetch_pending leaked %q: %s", leak, body)
		}
	}

	// 記事の無い書き手には、4つの一覧を空の配列で返す（PC は欠けた一覧を応答の誤りとして扱う）。
	rec = env.call(taro, SyncRequest{Action: SyncActionFetchPending})
	expectSyncStatus(t, rec, http.StatusOK)
	for _, key := range []string{"articles", "scheduled", "drafts", "proposals"} {
		if !strings.Contains(rec.Body.String(), `"`+key+`":[]`) {
			t.Errorf("another writer's %s = %s, want []", key, rec.Body.String())
		}
	}

	// 編集者は、誰の記事でもすべて受け取る。
	res = decodeSync[SyncPendingResponse](t, env.call(editor, SyncRequest{Action: SyncActionFetchPending}))
	for _, c := range []struct {
		list []SyncPendingArticle
		ids  []string
	}{
		{res.Articles, []string{ownReview, othersReview}},
		{res.Scheduled, []string{ownScheduled, othersScheduled}},
		{res.Drafts, []string{ownDraft, othersDraft}},
		{res.Proposals, []string{ownLive, othersLive}},
	} {
		for _, id := range c.ids {
			if findPending(c.list, id) == nil {
				t.Errorf("editor fetch_pending lacks %s in %v", id, pendingIDs(c.list))
			}
		}
	}
}

// 書き手のトークンでは、ほかの人の公開前の記事（下書き・校閲待ち・予約中）を pull_article・checkout・release_checkout・
// submit_draft・save_draft・submit_proposal のどれで指しても 403 で断る。本文・編集中の印・編集ロック・変更案のどれにも触れさせず、
// 版を付けない送信に食い違いの 409（今の本文を返す）を返すこともない。自分の記事と公開中の記事は書き手でも扱え、編集者以上は
// ほかの人の公開前の記事も今までどおり扱える。
func TestSyncWriterCannotTouchOthersUnpublished(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	hanako, hanakoID := env.syncMember("花子", auth.RoleWriter)
	editor := env.token("編集長", auth.RoleEditor)
	past, future := time.Now().UTC().Add(-time.Hour), time.Now().UTC().Add(time.Hour)
	const secret = "人の原稿の秘密の本文"
	others := map[string]string{
		"draft":     seedArticle(t, env.db, article.Article{Title: "人の下書き", ContentMarkdown: secret, Status: article.StatusDraft}),
		"review":    seedArticle(t, env.db, article.Article{Title: "人の校閲待ち", ContentMarkdown: secret, Status: article.StatusReview}),
		"scheduled": seedArticle(t, env.db, article.Article{Title: "人の予約", ContentMarkdown: secret, Status: article.StatusPublished, PublishedAt: &future}),
	}
	// 編集者が PC で編集中の印を付けている記事でも、書き手はその印を外せない。
	if err := env.server.articles.SetCheckout(t.Context(), others["review"], "編集長", "pc-editor", time.Now()); err != nil {
		t.Fatal(err)
	}

	for state, id := range others {
		// ほかの人が管理画面で編集中（編集ロック）でも、書き手には「〇〇さんが編集中」の 409 ではなく 403 を返す
		// （編集ロックを取りにいく前・食い違いを確かめる前に断る）。
		if _, err := env.server.locker.Acquire(context.Background(), id, chief.ID); err != nil {
			t.Fatal(err)
		}
		before := env.getArticle(id)
		wire := SyncArticle{ID: id, Title: "書き手が上書き", ContentMarkdown: "上書きの本文"}
		latest := func(action string) SyncRequest {
			return env.latest(SyncRequest{Action: action, Article: &wire, ClientID: "pc-hanako"})
		}
		for name, req := range map[string]SyncRequest{
			"pull_article":     {Action: SyncActionPullArticle, ArticleID: id},
			"checkout":         {Action: SyncActionCheckout, ArticleID: id, ClientID: "pc-hanako"},
			"release_checkout": {Action: SyncActionReleaseCheckout, ArticleID: id, ClientID: "pc-hanako"},
			// 版を付けない送信は、通れば食い違いの 409 で今の本文を返してしまう。
			"submit_draft/no-base":    {Action: SyncActionSubmitDraft, Article: &wire, ClientID: "pc-hanako"},
			"save_draft/no-base":      {Action: SyncActionSaveDraft, Article: &wire, ClientID: "pc-hanako"},
			"submit_proposal/no-base": {Action: SyncActionSubmitProposal, Article: &wire, ClientID: "pc-hanako"},
			"submit_draft/latest":     latest(SyncActionSubmitDraft),
			"save_draft/latest":       latest(SyncActionSaveDraft),
			"submit_proposal/latest":  latest(SyncActionSubmitProposal),
		} {
			t.Run(state+"/"+name, func(t *testing.T) {
				rec := env.call(hanako, req)
				expectSyncStatus(t, rec, http.StatusForbidden)
				if body := rec.Body.String(); strings.Contains(body, secret) || strings.Contains(body, id) {
					t.Errorf("forbidden response leaked the article: %s", body)
				}
				a := env.getArticle(id)
				if a.Title != before.Title || a.ContentMarkdown != secret || a.Status != before.Status || !a.UpdatedAt.Equal(before.UpdatedAt) ||
					a.CheckedOutBy != before.CheckedOutBy || a.CheckedOutClient != before.CheckedOutClient ||
					a.LockedBy == nil || *a.LockedBy != chief.ID {
					t.Errorf("article after forbidden %s = %+v, want unchanged (checkout %q, lock %s)", name, a, before.CheckedOutBy, chief.ID)
				}
				if p, err := mcp.LoadProposal(t.Context(), env.db, id); err != nil || p != nil {
					t.Errorf("forbidden %s saved a proposal: %+v (%v)", name, p, err)
				}
			})
		}
		if err := env.server.locker.Release(context.Background(), id, chief.ID); err != nil {
			t.Fatal(err)
		}
	}

	// 自分の公開前の記事と、ほかの人の公開中の記事は、書き手でも本文を読み、編集中の印を付け外しできる。
	ownDraft := seedArticle(t, env.db, article.Article{Title: "花子の下書き", ContentMarkdown: "花子の本文", Status: article.StatusDraft, AuthorID: hanakoID})
	live := seedArticle(t, env.db, article.Article{Title: "人の公開記事", ContentMarkdown: "公開中の本文", Status: article.StatusPublished, PublishedAt: &past})
	for _, id := range []string{ownDraft, live} {
		rec := env.call(hanako, SyncRequest{Action: SyncActionPullArticle, ArticleID: id})
		expectSyncStatus(t, rec, http.StatusOK)
		if res := decodeSync[SyncPullArticleResponse](t, rec); res.Article.ID != id || res.Article.ContentMarkdown == "" {
			t.Errorf("writer pull_article %s = %+v", id, res)
		}
		expectSyncStatus(t, env.call(hanako, SyncRequest{Action: SyncActionCheckout, ArticleID: id, ClientID: "pc-hanako"}), http.StatusOK)
		if a := env.getArticle(id); a.CheckedOutBy != "花子" || a.CheckedOutClient != "pc-hanako" || a.LockedBy != nil {
			t.Errorf("writer checkout of %s = %+v", id, a)
		}
		expectSyncStatus(t, env.call(hanako, SyncRequest{Action: SyncActionReleaseCheckout, ArticleID: id, ClientID: "pc-hanako"}), http.StatusOK)
		if a := env.getArticle(id); a.CheckedOutBy != "" || a.CheckedOutAt != nil {
			t.Errorf("writer release of %s left the checkout: %+v", id, a)
		}
	}
	// 書き手が自分の下書きを続きから提出・保存するのは、今までどおりできる。
	expectSyncStatus(t, env.call(hanako, env.latest(submitRequest(SyncArticle{ID: ownDraft, Title: "花子の提出", ContentMarkdown: "仕上げた本文"}))), http.StatusOK)
	if a := env.getArticle(ownDraft); a.Status != article.StatusReview || a.ContentMarkdown != "仕上げた本文" {
		t.Errorf("own draft after submit = %+v", a)
	}

	// 編集者以上は、ほかの人の公開前の記事も読み、編集中の印を付け外しできる。
	for state, id := range others {
		rec := env.call(editor, SyncRequest{Action: SyncActionPullArticle, ArticleID: id})
		expectSyncStatus(t, rec, http.StatusOK)
		if res := decodeSync[SyncPullArticleResponse](t, rec); res.Article.ContentMarkdown != secret {
			t.Errorf("editor pull_article %s = %+v", state, res)
		}
		expectSyncStatus(t, env.call(editor, SyncRequest{Action: SyncActionCheckout, ArticleID: id, ClientID: "pc-editor"}), http.StatusOK)
		expectSyncStatus(t, env.call(editor, SyncRequest{Action: SyncActionReleaseCheckout, ArticleID: id, ClientID: "pc-editor"}), http.StatusOK)
	}
}

// release_checkout も checkout と同じく編集ロックを取ってから印を外す。ほかの人が管理画面で編集中（編集ロック）の間は、印を
// 外さずに 409 を返す（ほかの操作が印を確かめてから書き込むまでの間に外さない）。外した後に編集ロックを残さない。
func TestSyncReleaseCheckoutTakesEditLock(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	editor := env.token("編集長", auth.RoleEditor)
	id := env.seedReview("校閲待ちの原稿", "release-lock")
	release := SyncRequest{Action: SyncActionReleaseCheckout, ArticleID: id, ClientID: "pc-editor"}
	expectSyncStatus(t, env.call(editor, SyncRequest{Action: SyncActionCheckout, ArticleID: id, ClientID: "pc-editor"}), http.StatusOK)
	if _, err := env.server.locker.Acquire(t.Context(), id, chief.ID); err != nil {
		t.Fatal(err)
	}
	expectSyncStatus(t, env.call(editor, release), http.StatusConflict)
	if a := env.getArticle(id); a.CheckedOutClient != "pc-editor" || a.LockedBy == nil || *a.LockedBy != chief.ID {
		t.Fatalf("article after a release during another edit = %+v, want the checkout and the lock kept", a)
	}
	if err := env.server.locker.Release(t.Context(), id, chief.ID); err != nil {
		t.Fatal(err)
	}
	expectSyncStatus(t, env.call(editor, release), http.StatusOK)
	if a := env.getArticle(id); a.CheckedOutBy != "" || a.CheckedOutAt != nil || a.LockedBy != nil {
		t.Fatalf("article after the release = %+v, want no checkout and no lock", a)
	}
}

// fetch_pending に article_id を付けると、4つの一覧をその記事だけに絞る（PC が記事を開くときに、変更案の有無を1件だけ確かめる）。
// 書き手の絞り込み（自分の記事だけ）はそのままで、ほかの人の公開前の記事を指せば、どの一覧も空にする。
func TestSyncFetchPendingForOneArticle(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	hanako, hanakoID := env.syncMember("花子", auth.RoleWriter)
	editor := env.token("編集長", auth.RoleEditor)
	const secret = "ほかの人の原稿の本文"
	proposed := seedArticle(t, env.db, article.Article{Title: "花子の原稿", Slug: "hanako-review", ContentMarkdown: "元の本文",
		Status: article.StatusReview, AuthorID: hanakoID})
	env.seedProposal(proposed, "prop-one", mcp.ProposalChanges{ContentMarkdown: strPtr("AI が直した本文")})
	seedArticle(t, env.db, article.Article{Title: "花子の下書き", Slug: "hanako-draft", ContentMarkdown: "別の本文", Status: article.StatusDraft, AuthorID: hanakoID})
	others := seedArticle(t, env.db, article.Article{Title: "人の原稿", Slug: "others-review", ContentMarkdown: secret, Status: article.StatusReview})
	fetch := func(token, id string) SyncPendingResponse {
		t.Helper()
		rec := env.call(token, SyncRequest{Action: SyncActionFetchPending, ArticleID: id})
		expectSyncStatus(t, rec, http.StatusOK)
		if strings.Contains(rec.Body.String(), "AI が直した本文") {
			t.Errorf("fetch_pending for %s returned the proposal contents", id)
		}
		return decodeSync[SyncPendingResponse](t, rec)
	}
	for name, token := range map[string]string{"writer": hanako, "editor": editor} {
		res := fetch(token, proposed)
		if len(res.Articles) != 1 || res.Articles[0].ID != proposed || len(res.Drafts)+len(res.Scheduled)+len(res.Proposals) != 0 {
			t.Fatalf("%s fetch_pending for one article = %+v", name, res)
		}
		if pp := res.Articles[0].PendingProposal; pp == nil || pp.ID != "prop-one" || pp.ContentMarkdown != "" {
			t.Errorf("%s proposal summary = %+v", name, pp)
		}
	}
	rec := env.call(hanako, SyncRequest{Action: SyncActionFetchPending, ArticleID: others})
	expectSyncStatus(t, rec, http.StatusOK)
	expectNotContains(t, rec.Body.String(), others, secret)
	if res := decodeSync[SyncPendingResponse](t, rec); len(res.Articles)+len(res.Drafts)+len(res.Scheduled)+len(res.Proposals) != 0 {
		t.Errorf("writer fetch_pending for the other writer's article = %+v", res)
	}
	if res := fetch(editor, others); len(res.Articles) != 1 || res.Articles[0].ContentMarkdown != secret {
		t.Errorf("editor fetch_pending for the other writer's article = %+v", res)
	}
	expectSyncStatus(t, env.call(editor, SyncRequest{Action: SyncActionFetchPending, ArticleID: "../not an id"}), http.StatusBadRequest)
}

// save_draft（PC の下書き保存の自動同期）は、記事を下書きのまま公開サーバーへ預ける。校閲待ちにはせず、公開ページにも出さない。
// submit_draft は、送られた記事の状態（PC の記事の状態。提出する原稿はふつう下書き）に関わらず、今までどおり校閲待ちにする。
func TestSyncAPISaveDraft(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	hanako := env.token("花子", auth.RoleWriter)
	const id = "abcdefabcdefabcdefabcdefabcdef01"
	saveReq := func(a SyncArticle) SyncRequest { return SyncRequest{Action: SyncActionSaveDraft, Article: &a} }

	rec := env.call(hanako, saveReq(SyncArticle{ID: id, Title: "書きかけ", Slug: "wip", ContentMarkdown: "途中まで"}))
	expectSyncStatus(t, rec, http.StatusOK)
	res := decodeSync[SyncSubmitResponse](t, rec)
	if res.Action != SyncActionSaveDraft || !res.Created || res.Proposed || res.Article.Status != article.StatusDraft || res.Article.Slug != "wip" {
		t.Errorf("save_draft response = %+v, want a created draft", res)
	}
	a := env.mustGetArticle(id)
	if a.Status != article.StatusDraft || a.Title != "書きかけ" || a.ContentMarkdown != "途中まで" || !strings.HasPrefix(a.AuthorID, syncUserIDPrefix+"tok-") {
		t.Errorf("saved draft = %+v", a)
	}
	var comment string
	if err := env.db.Get(&comment, `SELECT comment FROM article_revisions WHERE article_id = ? ORDER BY revision_num DESC LIMIT 1`, id); err != nil || comment != "同期で下書きを保存" {
		t.Errorf("revision comment = %q (%v)", comment, err)
	}
	expectSyncStatus(t, env.get("/articles/wip"), http.StatusNotFound)

	// 続きを保存しても下書きのまま。
	rec = env.call(hanako, env.latest(saveReq(SyncArticle{ID: id, Title: "書きかけ（続き）", ContentMarkdown: "もう少し"})))
	expectSyncStatus(t, rec, http.StatusOK)
	if res := decodeSync[SyncSubmitResponse](t, rec); res.Created || res.Article.Status != article.StatusDraft || res.Article.Slug != "wip" {
		t.Errorf("second save_draft = %+v", res)
	}
	if a := env.mustGetArticle(id); a.Status != article.StatusDraft || a.Title != "書きかけ（続き）" || a.ContentMarkdown != "もう少し" || a.LockedBy != nil {
		t.Errorf("draft after second save = %+v", a)
	}

	// 公開サーバーの版を確かめない保存は上書きせず、食い違いとして今の内容を返す（submit_draft と同じ）。
	rec = env.call(hanako, saveReq(SyncArticle{ID: id, Title: "古い版", ContentMarkdown: "古い本文"}))
	expectSyncStatus(t, rec, http.StatusConflict)
	if c := decodeSync[SyncConflictResponse](t, rec); c.Code != SyncConflictCode || c.Article.ContentMarkdown != "もう少し" {
		t.Errorf("conflict = %+v", c)
	}
	if a := env.mustGetArticle(id); a.Title != "書きかけ（続き）" {
		t.Errorf("stale save_draft overwrote the article: %+v", a)
	}

	// submit_draft は、PC の記事の状態が下書きでも校閲待ちにする（下書きのまま預けるのは save_draft だけ）。
	rec = env.call(hanako, env.latest(submitRequest(SyncArticle{ID: id, Title: "提出する原稿", ContentMarkdown: "仕上げた本文", Status: article.StatusDraft})))
	expectSyncStatus(t, rec, http.StatusOK)
	if res := decodeSync[SyncSubmitResponse](t, rec); res.Action != SyncActionSubmitDraft || res.Article.Status != article.StatusReview {
		t.Errorf("submit_draft of a PC draft = %+v, want review", res)
	}
	if a := env.mustGetArticle(id); a.Status != article.StatusReview {
		t.Errorf("article after submit_draft = %+v", a)
	}

	// 校閲待ちの記事に save_draft を送ると、下書きに戻る（PC で下書きとして保存し直した）。
	rec = env.call(hanako, env.latest(saveReq(SyncArticle{ID: id, Title: "やっぱり直す", ContentMarkdown: "直す本文"})))
	expectSyncStatus(t, rec, http.StatusOK)
	if a := env.mustGetArticle(id); a.Status != article.StatusDraft || a.Title != "やっぱり直す" {
		t.Errorf("review article after save_draft = %+v, want draft", a)
	}

	// ほかの書き手は、人の下書きを save_draft で書き換えられない（TestSyncWriterCannotTouchOthersUnpublished）。
	before := env.mustGetArticle(id)
	expectSyncStatus(t, env.call(env.token("太郎", auth.RoleWriter), env.latest(saveReq(SyncArticle{ID: id, Title: "太郎が上書き"}))), http.StatusForbidden)
	if a := env.mustGetArticle(id); a.Title != before.Title || !a.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("another writer's save_draft changed the article: %+v", a)
	}

	// 書き手が公開中の記事に save_draft を送ると、記事を書き換えずに変更案になる（submit_draft と同じ）。
	past := time.Now().UTC().Add(-time.Hour)
	live := seedArticle(t, env.db, article.Article{Title: "公開中の記事", Slug: "live", ContentMarkdown: "公開中の本文", Status: article.StatusPublished, PublishedAt: &past})
	rec = env.call(hanako, env.latest(saveReq(SyncArticle{ID: live, Title: "公開中の記事（直した案）", ContentMarkdown: "直した本文"})))
	expectSyncStatus(t, rec, http.StatusOK)
	if res := decodeSync[SyncSubmitResponse](t, rec); res.Action != SyncActionSaveDraft || !res.Proposed || res.ProposalID == "" {
		t.Errorf("writer save_draft on a live article = %+v, want a proposal", res)
	}
	if a := env.mustGetArticle(live); a.Status != article.StatusPublished || a.Title != "公開中の記事" {
		t.Errorf("live article changed by a writer's save_draft: %+v", a)
	}
	// 編集者でも、save_draft で公開中の記事を下書きに戻すことはできない（取り下げは unpublish_article）。
	expectSyncStatus(t, env.call(env.token("編集長", auth.RoleEditor), env.latest(saveReq(SyncArticle{ID: live, Title: "下書きに戻す"}))), http.StatusConflict)
	if a := env.mustGetArticle(live); a.Status != article.StatusPublished || a.Title != "公開中の記事" {
		t.Errorf("live article changed by an editor's save_draft: %+v", a)
	}
	expectSyncStatus(t, env.get("/articles/live"), http.StatusOK)
}
