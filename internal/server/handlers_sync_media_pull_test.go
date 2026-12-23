package server

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/image"
)

// pullHash は試験の画像 n のハッシュ（32桁の16進数）を返す。
func pullHash(n int) string { return fmt.Sprintf("%032x", 0xa000+n) }

// pullImageNames は画像 n の原寸・大・中・小のファイル名を返す（image.Process が作る名前の形）。
func pullImageNames(n int) []string {
	h := pullHash(n)
	return []string{h + "-original.webp", h + "-1200.webp", h + "-800.webp", h + "-400.webp"}
}

// seedPullMedia は公開サーバーに画像 n の記録（ID は pullHash(n)）を直接保存し、4つのファイルを uploads/ に置く。
// uploadedBy が空なら登録者は NULL。
func seedPullMedia(t *testing.T, env *syncEnv, n int, uploadedBy, tags string) string {
	t.Helper()
	id := pullHash(n)
	names := pullImageNames(n)
	paths := make([]string, len(names))
	for i, name := range names {
		env.writeUpload(name, "webp-"+name)
		paths[i] = filepath.ToSlash(filepath.Join(env.server.cfg.UploadDir, name))
	}
	var by any
	if uploadedBy != "" {
		by = uploadedBy
	}
	created := time.Date(2026, 1, 1, 0, 0, n, 0, time.UTC).Format(image.TakenAtLayout)
	if _, err := env.db.Exec(`INSERT INTO media (id, filename, path_original, path_large, path_medium, path_small,
			width, height, mime_type, uploaded_by, alt, caption, ai_tags, created_at, taken_at)
		VALUES (?, ?, ?, ?, ?, ?, 64, 48, 'image/webp', ?, ?, ?, ?, ?, NULL)`,
		id, fmt.Sprintf("photo-%d.jpg", n), paths[0], paths[1], paths[2], paths[3], by, fmt.Sprintf("代替%d", n),
		fmt.Sprintf("説明%d", n), tags, created); err != nil {
		t.Fatalf("seed media %d: %v", n, err)
	}
	return id
}

// fetchMediaPage は fetch_media を1回呼び、応答を返す。
func fetchMediaPage(t *testing.T, env *syncEnv, token string, limit, offset int) SyncMediaListResponse {
	t.Helper()
	rec := env.call(token, SyncRequest{Action: SyncActionFetchMedia, Limit: limit, Offset: offset})
	expectSyncStatus(t, rec, http.StatusOK)
	return decodeSync[SyncMediaListResponse](t, rec)
}

// fetchAllMediaIDs は fetch_media を最後のページまで読み、記録の ID を受け取った順に返す。
func fetchAllMediaIDs(t *testing.T, env *syncEnv, token string, limit int) []string {
	t.Helper()
	var ids []string
	for offset := 0; ; {
		res := fetchMediaPage(t, env, token, limit, offset)
		for _, m := range res.Items {
			ids = append(ids, m.ID)
		}
		offset += len(res.Items)
		if !res.HasMore {
			if res.Total != len(ids) {
				t.Fatalf("fetch_media total = %d, read %d", res.Total, len(ids))
			}
			return ids
		}
		if len(res.Items) == 0 {
			t.Fatal("fetch_media has_more without items")
		}
	}
}

// 編集者以上は公開サーバーのすべての画像の記録を、保存した順に Limit 件ずつ受け取る。ファイルの場所は uploads/ 直下の
// ファイル名だけで、説明・寸法・日時もそのまま受け取る。Limit を省くと上限（maxSyncMediaItems）件まで返す。
func TestFetchMediaPagesAllRecordsForEditors(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	var want []string
	for n := 1; n <= 5; n++ {
		want = append(want, seedPullMedia(t, env, n, chief.ID, ""))
	}
	for _, role := range []auth.Role{auth.RoleEditor, auth.RoleAdmin} {
		tok := env.token("pc-"+string(role), role)
		first := fetchMediaPage(t, env, tok, 2, 0)
		if first.Action != SyncActionFetchMedia || first.Total != 5 || !first.HasMore || len(first.Items) != 2 {
			t.Fatalf("%s first page = %+v", role, first)
		}
		if got := fetchAllMediaIDs(t, env, tok, 2); !slices.Equal(got, want) {
			t.Errorf("%s paged ids = %v, want %v", role, got, want)
		}
		last := fetchMediaPage(t, env, tok, 2, 4)
		if last.HasMore || len(last.Items) != 1 {
			t.Errorf("%s last page = %+v", role, last)
		}
		if past := fetchMediaPage(t, env, tok, 2, 10); past.HasMore || len(past.Items) != 0 || past.Total != 5 {
			t.Errorf("%s page past the end = %+v", role, past)
		}
		all := fetchMediaPage(t, env, tok, 0, 0)
		if len(all.Items) != 5 || all.HasMore {
			t.Errorf("%s without limit = %d items (has_more %v), want 5", role, len(all.Items), all.HasMore)
		}
	}

	m := fetchMediaPage(t, env, env.token("pc", auth.RoleEditor), 1, 2).Items[0]
	names := pullImageNames(3)
	wantCreated := time.Date(2026, 1, 1, 0, 0, 3, 0, time.UTC)
	if m.ID != pullHash(3) || m.Filename != "photo-3.jpg" || m.PathOriginal != names[0] || m.PathLarge != names[1] ||
		m.PathMedium != names[2] || m.PathSmall != names[3] || m.Width != 64 || m.Height != 48 || m.MimeType != "image/webp" ||
		m.Alt != "代替3" || m.Caption != "説明3" || !m.CreatedAt.Equal(wantCreated) || m.TakenAt != nil {
		t.Errorf("fetched media = %+v", m)
	}
	// 保存先のパス（公開サーバーのフォルダ）は返さない。
	rec := env.call(env.token("pc", auth.RoleEditor), SyncRequest{Action: SyncActionFetchMedia})
	if strings.Contains(rec.Body.String(), filepath.ToSlash(env.server.cfg.UploadDir)) {
		t.Errorf("fetch_media leaked the upload directory: %s", rec.Body.String())
	}

	// 動画は動画の名前の形のファイルを返し、撮影日時も返す。同期の名前の形でないファイル名は空にする（記録は返す）。
	const videoID, videoName = "0123456789abcdef0123456789abcdef", "abcdefghijklmnopqrstuvwxyz.mp4"
	taken := time.Date(2025, 8, 15, 10, 30, 0, 0, time.UTC)
	if _, err := env.db.Exec(`INSERT INTO media (id, filename, path_original, path_large, mime_type, uploaded_by, created_at, taken_at)
		VALUES (?, 'clip.mp4', ?, ?, 'video/mp4', NULL, ?, ?)`, videoID,
		filepath.ToSlash(filepath.Join(env.server.cfg.UploadDir, videoName)), "uploads/legacy photo.jpg",
		taken.Format(image.TakenAtLayout), taken.Format(image.TakenAtLayout)); err != nil {
		t.Fatal(err)
	}
	video := fetchMediaPage(t, env, env.token("pc", auth.RoleAdmin), 1, 5)
	if len(video.Items) != 1 || video.Total != 6 || video.HasMore {
		t.Fatalf("video page = %+v", video)
	}
	if v := video.Items[0]; v.ID != videoID || v.PathOriginal != videoName || v.PathLarge != "" || v.MimeType != "video/mp4" ||
		v.TakenAt == nil || !v.TakenAt.Equal(taken) {
		t.Errorf("fetched video = %+v", v)
	}
}

// 書き手が受け取れるのは、自分のトークンで登録した画像・読者に見えている記事の本文かアイキャッチで使われている画像・
// タグの付いた画像だけ。ほかの人の公開前の記事（下書き・校閲待ち・予約中）だけで使われている画像と、どこにも使われていない
// ほかの人の画像は、ID も説明も返さない。ID を知っていて尋ねた画像は、あることだけを答える（PC が、無い画像と見分ける）。編集者はすべてを
// 受け取る。
func TestFetchMediaWriterSeesOnlyOwnOrPublic(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	f := newPullMediaFixture(t, env)

	if got := fetchAllMediaIDs(t, env, f.writer, 2); !slices.Equal(got, f.writerSees) {
		t.Fatalf("writer fetch_media = %v, want %v", got, f.writerSees)
	}
	rec := env.call(f.writer, SyncRequest{Action: SyncActionFetchMedia})
	for _, leak := range append(slices.Clone(f.hidden), "代替5", "代替6", "代替7", "代替8", "代替9") {
		if strings.Contains(rec.Body.String(), leak) {
			t.Errorf("writer fetch_media leaked %q", leak)
		}
	}
	deleted, never := pullHash(98), pullHash(99)
	if _, err := env.db.Exec(`INSERT INTO media_tombstones (media_id) VALUES (?)`, deleted); err != nil {
		t.Fatal(err)
	}
	rec = env.call(f.writer, SyncRequest{Action: SyncActionFetchMedia, MediaIDs: append([]string{f.writerSees[0], deleted, never}, f.hidden...)})
	expectSyncStatus(t, rec, http.StatusOK)
	asked := decodeSync[SyncMediaListResponse](t, rec)
	if len(asked.Items) != 1 || asked.Items[0].ID != f.writerSees[0] || !slices.Equal(asked.Hidden, f.hidden) || !slices.Equal(asked.Deleted, []string{deleted}) {
		t.Errorf("asked by ID = %+v, want one item, hidden %v, deleted %v", asked, f.hidden, deleted)
	}
	for _, leak := range []string{"代替5", "代替6", "代替7", "代替8", "代替9"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Errorf("writer fetch_media by ID leaked %q", leak)
		}
	}
	// ほかの書き手は、自分の画像が無くても公開されている画像とタグの付いた画像は受け取る。
	if got := fetchAllMediaIDs(t, env, env.token("太郎", auth.RoleWriter), 0); !slices.Equal(got, f.writerSees[1:]) {
		t.Errorf("another writer fetch_media = %v", got)
	}
	editorIDs := fetchAllMediaIDs(t, env, env.token("編集長", auth.RoleEditor), 0)
	if len(editorIDs) != 9 {
		t.Errorf("editor fetch_media = %v, want all 9", editorIDs)
	}
}

// pullMediaFixture は書き手と、画像 1〜9 の記録（ID は pullHash(n)）と、それを使う状態の違う記事を用意する。
type pullMediaFixture struct {
	// writer は書き手のトークン、writerID はその同期ユーザーの ID。
	writer, writerID string
	// writerSees は書き手が fetch_media で受け取れる記録（自分の画像1・公開記事の本文の画像2・公開記事のアイキャッチの画像3・
	// タグの付いた画像4）、hidden は受け取れない記録（ほかの人の下書き5・校閲待ち6・予約7だけで使う画像、どこにも使わない
	// ほかの人の画像8、ゴミ箱の記事だけで使う画像9）。
	writerSees, hidden []string
}

func newPullMediaFixture(t *testing.T, env *syncEnv) pullMediaFixture {
	t.Helper()
	writer, writerID := env.syncMember("花子", auth.RoleWriter)
	past, future := time.Now().UTC().Add(-time.Hour), time.Now().UTC().Add(time.Hour)

	own := seedPullMedia(t, env, 1, writerID, "")
	inBody := seedPullMedia(t, env, 2, chief.ID, "")
	inFeatured := seedPullMedia(t, env, 3, chief.ID, "")
	tagged := seedPullMedia(t, env, 4, chief.ID, "学校, 景色")
	inDraft := seedPullMedia(t, env, 5, chief.ID, "")
	inReview := seedPullMedia(t, env, 6, chief.ID, "")
	inScheduled := seedPullMedia(t, env, 7, chief.ID, "")
	unused := seedPullMedia(t, env, 8, "", "   ")
	inTrash := seedPullMedia(t, env, 9, chief.ID, "")

	img := func(n, variant int) string { return UploadURLPrefix + pullImageNames(n)[variant] }
	seedArticle(t, env.db, article.Article{Title: "公開記事", Status: article.StatusPublished, PublishedAt: &past,
		ContentMarkdown: "![校舎](" + img(2, 1) + ")"})
	seedArticle(t, env.db, article.Article{Title: "アイキャッチの記事", Status: article.StatusPublished, PublishedAt: &past,
		FeaturedImage: "https://media.example.jp" + img(3, 0)})
	seedArticle(t, env.db, article.Article{Title: "人の下書き", Status: article.StatusDraft, ContentMarkdown: "![](" + img(5, 1) + ")"})
	seedArticle(t, env.db, article.Article{Title: "人の校閲待ち", Status: article.StatusReview, ContentMarkdown: "![](" + img(6, 2) + ")"})
	seedArticle(t, env.db, article.Article{Title: "人の予約", Status: article.StatusPublished, PublishedAt: &future,
		ContentMarkdown: "![](" + img(7, 1) + ")"})
	trashed := seedArticle(t, env.db, article.Article{Title: "ゴミ箱", Status: article.StatusPublished, PublishedAt: &past,
		ContentMarkdown: "![](" + img(9, 1) + ")"})
	if _, err := env.db.Exec(`UPDATE articles SET status = 'deleted' WHERE id = ?`, trashed); err != nil {
		t.Fatal(err)
	}
	return pullMediaFixture{writer: writer, writerID: writerID, writerSees: []string{own, inBody, inFeatured, tagged},
		hidden: []string{inDraft, inReview, inScheduled, unused, inTrash}}
}

// getMediaFile は記録 id のファイル name の取得（handleSyncMediaFile）を、authorization（空なら付けない）を付けて GET する。
func getMediaFile(env *syncEnv, id, name, authorization string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, syncMediaFileURLPath(env.server.cfg.SyncAPIPath, id, name), nil)
	if authorization != "" {
		req.Header.Set(echo.HeaderAuthorization, authorization)
	}
	return env.serve(req)
}

// expectMediaFile は rec が画像 name のファイル（seedPullMedia が置いた中身）を返したことを確かめる。
func expectMediaFile(t *testing.T, rec *httptest.ResponseRecorder, name, what string) {
	t.Helper()
	if rec.Code != http.StatusOK || rec.Body.String() != "webp-"+name {
		t.Errorf("%s: status %d, body %.200q, want the file %s", what, rec.Code, rec.Body.String(), name)
	}
}

// 同期 API のトークンで、メディアライブラリの記録のファイルを取得できる（GET <同期 API のパス>/media/<ID>/<ファイル名>）。
// 取得できるのは fetch_media と同じ境界の記録のファイルだけ: 書き手は fetch_media で受け取れる記録のファイルを取得でき、
// ほかの人の公開前の画像・どこにも使われていないほかの人の画像は 403（中身を返さない）。編集者はすべてを取得できる。
// 記録の無い ID・その記録のファイルでない名前・無いファイルは 404。応答は共有のキャッシュに残させない。
func TestFetchMediaFileFollowsFetchMediaBoundary(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	f := newPullMediaFixture(t, env)
	writer, editor := "Bearer "+f.writer, "Bearer "+env.token("編集長", auth.RoleEditor)
	// 書き手が fetch_media で受け取る記録だけを、ファイルでも取得できる（一覧と同じ境界）。
	listed := fetchAllMediaIDs(t, env, f.writer, 0)
	for n := 1; n <= 9; n++ {
		id := pullHash(n)
		for _, name := range []string{pullImageNames(n)[0], pullImageNames(n)[3]} {
			rec := getMediaFile(env, id, name, writer)
			if slices.Contains(listed, id) {
				expectMediaFile(t, rec, name, fmt.Sprintf("writer media %d", n))
			} else {
				if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "webp-") {
					t.Errorf("writer media %d %s: status %d, body %.200q, want 403 without the file", n, name, rec.Code, rec.Body.String())
				}
			}
			expectMediaFile(t, getMediaFile(env, id, name, editor), name, fmt.Sprintf("editor media %d", n))
		}
	}
	if !slices.Equal(listed, f.writerSees) {
		t.Fatalf("writer fetch_media = %v, want %v", listed, f.writerSees)
	}

	own, ownName := pullHash(1), pullImageNames(1)[2]
	rec := getMediaFile(env, own, ownName, writer)
	expectMediaFile(t, rec, ownName, "headers")
	h := rec.Header()
	if h.Get(echo.HeaderContentType) != "image/webp" || h.Get(echo.HeaderXContentTypeOptions) != "nosniff" ||
		h.Get("Cache-Control") != "no-store" || !strings.Contains(h.Get(echo.HeaderContentSecurityPolicy), "sandbox") {
		t.Errorf("media file headers = %v", h)
	}

	// 動画の記録は動画のファイルを返す。
	const videoID, videoName = "clip-1", "abcdefghijklmnopqrstuvwxyz.mp4"
	env.writeUpload(videoName, string(testMP4))
	if _, err := env.db.Exec(`INSERT INTO media (id, filename, path_original, mime_type, uploaded_by)
		VALUES (?, 'clip.mp4', ?, 'video/mp4', ?)`, videoID, filepath.ToSlash(filepath.Join(env.server.cfg.UploadDir, videoName)),
		f.writerID); err != nil {
		t.Fatal(err)
	}
	rec = getMediaFile(env, videoID, videoName, writer)
	expectSyncStatus(t, rec, http.StatusOK)
	if !bytes.Equal(rec.Body.Bytes(), testMP4) || rec.Header().Get(echo.HeaderContentType) != "video/mp4" {
		t.Errorf("video file = %d bytes, Content-Type %q", rec.Body.Len(), rec.Header().Get(echo.HeaderContentType))
	}

	// 記録の無い ID・ほかの記録のファイル・名前の形の違うファイル・無いファイルは 404（JSON）。
	if err := os.Remove(filepath.Join(env.uploadDir, pullImageNames(1)[3])); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ id, name string }{
		{pullHash(99), pullImageNames(1)[0]},
		{own, pullImageNames(2)[0]},
		{own, "photo.png"},
		{own, pullImageNames(1)[3]},
	} {
		rec := getMediaFile(env, c.id, c.name, editor)
		expectSyncStatus(t, rec, http.StatusNotFound)
		if ct := rec.Header().Get(echo.HeaderContentType); !strings.HasPrefix(ct, echo.MIMEApplicationJSON) {
			t.Errorf("404 for %s/%s Content-Type = %q, want JSON", c.id, c.name, ct)
		}
	}

	// トークンが無い・無効・取り消し済みは 401、無効にされた同期ユーザーは 403。
	for _, authorization := range []string{"", "Bearer not-a-token"} {
		rec := getMediaFile(env, own, ownName, authorization)
		expectSyncStatus(t, rec, http.StatusUnauthorized)
		if strings.Contains(rec.Body.String(), "webp-") {
			t.Errorf("unauthorized request %q got the file", authorization)
		}
	}
	revoked, claims, err := auth.IssueTokenClaims(env.priv, "取り消し", string(auth.RoleEditor), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	expectMediaFile(t, getMediaFile(env, own, ownName, "Bearer "+revoked), ownName, "before revoking")
	if _, err := env.db.Exec(`UPDATE sync_tokens SET revoked_at = CURRENT_TIMESTAMP WHERE jti = ?`, claims.ID); err != nil {
		t.Fatal(err)
	}
	rec = getMediaFile(env, own, ownName, "Bearer "+revoked)
	expectSyncStatus(t, rec, http.StatusUnauthorized)
	if code := decodeSync[struct{ Code string }](t, rec).Code; code != "token_revoked" {
		t.Errorf("revoked token code = %q", code)
	}
	if _, err := env.db.Exec(`UPDATE users SET is_active = 0 WHERE id = ?`, f.writerID); err != nil {
		t.Fatal(err)
	}
	expectSyncStatus(t, getMediaFile(env, own, ownName, writer), http.StatusForbidden)
}

// 閲覧制限（Basic 認証）・メンテナンス表示を有効にした公開サーバーでも、書き手のトークンで、自分の画像・公開されている画像の
// ファイルを同期のメディアのファイルの取得から受け取れる（PC のメディアライブラリの取り込み）。ほかの人の公開前の画像は
// 403 で、中身を返さない。トークンの無い要求・無効なトークン、ルートそのものでないパスは今までどおり閲覧制限・メンテナンス
// 表示の対象で、書き手のトークンで /uploads/ は開けないまま。
func TestFetchMediaFileThroughBasicAuthAndMaintenance(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	f := newPullMediaFixture(t, env)
	writer, editor := "Bearer "+f.writer, "Bearer "+env.token("編集長", auth.RoleEditor)
	own, published, othersDraft := pullHash(1), pullHash(2), pullHash(5)
	name := func(n int) string { return pullImageNames(n)[0] }
	denied := func(rec *httptest.ResponseRecorder, what string) {
		t.Helper()
		if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "webp-") {
			t.Errorf("%s: status %d, body %.200q, want 403 without the file", what, rec.Code, rec.Body.String())
		}
	}
	uploadGet := func(authorization string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, UploadURLPrefix+name(1), nil)
		req.Header.Set(echo.HeaderAuthorization, authorization)
		return env.serve(req)
	}
	rawGet := func(p, authorization string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		if authorization != "" {
			req.Header.Set(echo.HeaderAuthorization, authorization)
		}
		return env.serve(req)
	}
	ownPath := syncMediaFileURLPath(env.server.cfg.SyncAPIPath, own, name(1))
	odd := []string{ownPath + "/", strings.Replace(ownPath, own, "x/../"+own, 1),
		strings.Replace(ownPath, name(1), strings.Replace(name(1), "-", "%2D", 1), 1)}

	hash, err := auth.HashPassword(testBasicAuthPass)
	if err != nil {
		t.Fatal(err)
	}
	env.server.setBasicAuth(basicAuthSettings{Enabled: true, User: testBasicAuthUser, PassHash: hash})
	if !env.server.basicAuthActive() {
		t.Fatal("basic auth is not active")
	}
	challenged := func(rec *httptest.ResponseRecorder, what string) {
		t.Helper()
		if rec.Code != http.StatusUnauthorized || !isBasicChallenge(rec.Header()) {
			t.Errorf("%s: status %d (WWW-Authenticate %q), want the Basic challenge", what, rec.Code, rec.Header().Get(echo.HeaderWWWAuthenticate))
		}
	}
	for _, id := range []int{1, 2} {
		rec := getMediaFile(env, pullHash(id), name(id), writer)
		expectMediaFile(t, rec, name(id), fmt.Sprintf("writer media %d through basic auth", id))
		if got := rec.Header().Get("Cache-Control"); got != basicAuthCacheControl {
			t.Errorf("Cache-Control = %q, want %q", got, basicAuthCacheControl)
		}
	}
	denied(getMediaFile(env, othersDraft, name(5), writer), "writer others' draft media through basic auth")
	expectMediaFile(t, getMediaFile(env, othersDraft, name(5), editor), name(5), "editor through basic auth")
	challenged(getMediaFile(env, own, name(1), ""), "no token")
	challenged(getMediaFile(env, own, name(1), "Bearer not-a-token"), "invalid token")
	for _, p := range odd {
		challenged(rawGet(p, writer), "writer GET "+p)
	}
	challenged(uploadGet(writer), "writer upload")
	expectSyncStatus(t, uploadGet(editor), http.StatusOK)

	// メンテナンス表示の間も同じ。
	env.server.setBasicAuth(basicAuthSettings{})
	env.server.maintenance.Store(true)
	if !env.server.maintenanceActive() {
		t.Fatal("maintenance is not active")
	}
	inMaintenance := func(rec *httptest.ResponseRecorder, what string) {
		t.Helper()
		if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "webp-") {
			t.Errorf("%s: status %d, want the maintenance page", what, rec.Code)
		}
	}
	expectMediaFile(t, getMediaFile(env, own, name(1), writer), name(1), "writer own media in maintenance")
	expectMediaFile(t, getMediaFile(env, published, name(2), writer), name(2), "writer published media in maintenance")
	denied(getMediaFile(env, othersDraft, name(5), writer), "writer others' draft media in maintenance")
	inMaintenance(getMediaFile(env, own, name(1), ""), "no token in maintenance")
	for _, p := range odd {
		inMaintenance(rawGet(p, writer), "writer GET "+p+" in maintenance")
	}
	inMaintenance(uploadGet(writer), "writer upload in maintenance")
}

// 管理者は delete_media で公開サーバーの画像の記録を消せる。ファイルは、ほかの記録もゴミ箱にない記事も使っていなければ
// 消し、公開中・書きかけの記事やほかの記録が使っているファイルは残す。無い ID は消し済みとして成功し、同じ要求を
// 送り直しても結果は変わらない。編集者・書き手は消せない。
func TestDeleteMediaRemovesRecordsAndUnusedFiles(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	owner := env.token("owner", auth.RoleAdmin)
	past := time.Now().UTC().Add(-time.Hour)

	unused := seedPullMedia(t, env, 1, chief.ID, "学校")
	published := seedPullMedia(t, env, 2, chief.ID, "")
	draft := seedPullMedia(t, env, 3, chief.ID, "")
	shared := seedPullMedia(t, env, 4, chief.ID, "")
	keep := seedPullMedia(t, env, 5, chief.ID, "")
	// 5番の記録は、4番の原寸のファイルも使っている（取り込みで同じファイルを共有した場合）。
	if _, err := env.db.Exec(`UPDATE media SET path_original = ? WHERE id = ?`,
		filepath.ToSlash(filepath.Join(env.server.cfg.UploadDir, pullImageNames(4)[0])), keep); err != nil {
		t.Fatal(err)
	}
	seedArticle(t, env.db, article.Article{Title: "公開記事", Status: article.StatusPublished, PublishedAt: &past,
		ContentMarkdown: "![](" + UploadURLPrefix + pullImageNames(2)[1] + ")"})
	seedArticle(t, env.db, article.Article{Title: "下書き", Status: article.StatusDraft,
		FeaturedImage: UploadURLPrefix + pullImageNames(3)[0]})

	for _, role := range []auth.Role{auth.RoleWriter, auth.RoleEditor} {
		rec := env.call(env.token("pc", role), SyncRequest{Action: SyncActionDeleteMedia, MediaIDs: []string{unused}})
		expectSyncStatus(t, rec, http.StatusForbidden)
	}
	if n := env.countRows(`SELECT COUNT(*) FROM media WHERE id = ?`, unused); n != 1 {
		t.Fatalf("a forbidden delete removed the record (%d)", n)
	}
	for _, ids := range [][]string{nil, {"../etc"}, slices.Repeat([]string{unused}, maxSyncMediaItems+1)} {
		rec := env.call(owner, SyncRequest{Action: SyncActionDeleteMedia, MediaIDs: ids})
		expectSyncStatus(t, rec, http.StatusUnprocessableEntity)
	}

	const gone = "ffffffffffffffffffffffffffffffff"
	req := SyncRequest{Action: SyncActionDeleteMedia, MediaIDs: []string{unused, published, gone, draft, shared, unused}}
	rec := env.call(owner, req)
	expectSyncStatus(t, rec, http.StatusOK)
	out := decodeSync[SyncDeleteMediaResponse](t, rec)
	if out.Action != SyncActionDeleteMedia || !slices.Equal(out.Deleted, []string{unused, published, draft, shared}) ||
		!slices.Equal(out.NotFound, []string{gone}) {
		t.Fatalf("delete_media = %+v", out)
	}
	if n := env.countRows(`SELECT COUNT(*) FROM media WHERE id IN (?, ?, ?, ?)`, unused, published, draft, shared); n != 0 {
		t.Errorf("deleted records remain (%d)", n)
	}
	if n := env.countRows(`SELECT COUNT(*) FROM media WHERE id = ?`, keep); n != 1 {
		t.Errorf("an unrelated record was deleted (%d)", n)
	}
	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(env.uploadDir, name))
		return err == nil
	}
	for _, name := range pullImageNames(1) {
		if exists(name) {
			t.Errorf("unused file %s remains", name)
		}
	}
	// 公開中の記事・下書きが使っている画像は、記事が参照していないサイズのファイルも残す。
	for _, n := range []int{2, 3} {
		for _, name := range pullImageNames(n) {
			if !exists(name) {
				t.Errorf("file %s used by an article was removed", name)
			}
		}
	}
	shared4 := pullImageNames(4)
	if !exists(shared4[0]) {
		t.Errorf("file %s shared with another record was removed", shared4[0])
	}
	for _, name := range shared4[1:] {
		if exists(name) {
			t.Errorf("unshared file %s remains", name)
		}
	}

	// 送り直しても、消し済みとして成功する。
	rec = env.call(owner, req)
	expectSyncStatus(t, rec, http.StatusOK)
	again := decodeSync[SyncDeleteMediaResponse](t, rec)
	if len(again.Deleted) != 0 || !slices.Equal(again.NotFound, []string{unused, published, gone, draft, shared}) {
		t.Errorf("repeated delete_media = %+v", again)
	}
}

// seedPullAttachment は記事 articleID に添付資料 id（PDF）の記録を直接保存し、ファイルを AttachmentDir に置く。
func seedPullAttachment(t *testing.T, env *syncEnv, articleID, id, filename string, data []byte, created time.Time) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(env.attachmentDir, id+".pdf"), data, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.Exec(`INSERT INTO attachments (id, article_id, filename, file_path, file_size, mime_type, uploaded_by, created_at)
		VALUES (?, ?, ?, ?, ?, 'application/pdf', ?, ?)`, id, articleID, filename, id+".pdf", len(data), chief.ID, created); err != nil {
		t.Fatalf("seed attachment %s: %v", id, err)
	}
}

// pullAttachmentFixture は書き手と、状態の違う記事と、その添付資料を用意する。
type pullAttachmentFixture struct {
	env                                                 *syncEnv
	writer                                              string
	ownDraft, othersDraft, othersLive, othersScheduled  string
	trashed                                             string
	ownAtt, othersDraftAtt, othersLiveAtt, scheduledAtt string
	trashedAtt                                          string
}

func newPullAttachmentFixture(t *testing.T, env *syncEnv) pullAttachmentFixture {
	t.Helper()
	writer, writerID := env.syncMember("花子", auth.RoleWriter)
	past, future := time.Now().UTC().Add(-time.Hour), time.Now().UTC().Add(time.Hour)
	f := pullAttachmentFixture{env: env, writer: writer}
	f.ownDraft = seedArticle(t, env.db, article.Article{Title: "花子の下書き", Status: article.StatusDraft, AuthorID: writerID})
	f.othersDraft = seedArticle(t, env.db, article.Article{Title: "人の下書き", Status: article.StatusDraft})
	f.othersLive = seedArticle(t, env.db, article.Article{Title: "人の公開記事", Status: article.StatusPublished, PublishedAt: &past})
	f.othersScheduled = seedArticle(t, env.db, article.Article{Title: "人の予約", Status: article.StatusPublished, PublishedAt: &future})
	f.trashed = seedArticle(t, env.db, article.Article{Title: "ゴミ箱", Status: article.StatusPublished, PublishedAt: &past, AuthorID: writerID})
	if _, err := env.db.Exec(`UPDATE articles SET status = 'deleted' WHERE id = ?`, f.trashed); err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 4, 1, 9, 0, 0, 0, time.UTC)
	f.ownAtt, f.othersDraftAtt, f.othersLiveAtt = pullHash(101), pullHash(102), pullHash(103)
	f.scheduledAtt, f.trashedAtt = pullHash(104), pullHash(105)
	seedPullAttachment(t, env, f.ownDraft, f.ownAtt, "自分の資料.pdf", pdfData, created)
	seedPullAttachment(t, env, f.othersDraft, f.othersDraftAtt, "人の下書きの資料.pdf", pdfData, created)
	seedPullAttachment(t, env, f.othersLive, f.othersLiveAtt, "公開資料.pdf", pdfData, created)
	seedPullAttachment(t, env, f.othersScheduled, f.scheduledAtt, "予約の資料.pdf", pdfData, created)
	seedPullAttachment(t, env, f.trashed, f.trashedAtt, "ゴミ箱の資料.pdf", pdfData, created)
	return f
}

// fetch_attachments は記事の添付資料の記録を、ファイルの中身を付けずに返す。書き手が読めるのは自分の記事と読者に見えている
// 記事の資料だけで、ほかの人の公開前の記事（下書き・予約中）は 403、記事が無い・ゴミ箱なら 404。編集者は誰の記事でも読める。
func TestFetchAttachmentsListsWithinWriterBoundary(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	f := newPullAttachmentFixture(t, env)
	list := func(token, articleID string) *httptest.ResponseRecorder {
		return env.call(token, SyncRequest{Action: SyncActionFetchAttachments, ArticleID: articleID})
	}
	// 2件目は先に添付した日時にし、添付した日時の古い順に返すことを確かめる。
	older := pullHash(106)
	seedPullAttachment(t, env, f.ownDraft, older, "先の資料.pdf", []byte("%PDF-1.4\nold\n%%EOF\n"), time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))

	rec := list(f.writer, f.ownDraft)
	expectSyncStatus(t, rec, http.StatusOK)
	out := decodeSync[SyncAttachmentListResponse](t, rec)
	if out.Action != SyncActionFetchAttachments || out.ArticleID != f.ownDraft || len(out.Attachments) != 2 {
		t.Fatalf("own draft attachments = %+v", out)
	}
	if out.Attachments[0].ID != older || out.Attachments[1].ID != f.ownAtt {
		t.Errorf("attachments order = %s, %s; want %s, %s", out.Attachments[0].ID, out.Attachments[1].ID, older, f.ownAtt)
	}
	a := out.Attachments[1]
	if a.ArticleID != f.ownDraft || a.Filename != "自分の資料.pdf" || a.Size != int64(len(pdfData)) || a.MimeType != "application/pdf" ||
		!a.CreatedAt.Equal(time.Date(2026, 4, 1, 9, 0, 0, 0, time.UTC)) || a.Data != nil || a.SHA256 != "" {
		t.Errorf("attachment = %+v", a)
	}
	if strings.Contains(rec.Body.String(), `"data"`) || strings.Contains(rec.Body.String(), f.ownAtt+".pdf") {
		t.Errorf("fetch_attachments returned file contents or the stored path: %s", rec.Body.String())
	}

	rec = list(f.writer, f.othersLive)
	expectSyncStatus(t, rec, http.StatusOK)
	if out := decodeSync[SyncAttachmentListResponse](t, rec); len(out.Attachments) != 1 || out.Attachments[0].ID != f.othersLiveAtt {
		t.Errorf("published article attachments = %+v", out)
	}
	for _, id := range []string{f.othersDraft, f.othersScheduled} {
		rec := list(f.writer, id)
		expectSyncStatus(t, rec, http.StatusForbidden)
		if strings.Contains(rec.Body.String(), "資料.pdf") {
			t.Errorf("forbidden fetch_attachments leaked a filename: %s", rec.Body.String())
		}
	}
	for _, id := range []string{f.trashed, "no-such-article"} {
		rec := list(f.writer, id)
		expectSyncStatus(t, rec, http.StatusNotFound)
		if code := decodeSync[struct{ Code string }](t, rec).Code; code != SyncArticleNotFoundCode {
			t.Errorf("fetch_attachments %s code = %q, want %q", id, code, SyncArticleNotFoundCode)
		}
	}
	expectSyncStatus(t, list(f.writer, ""), http.StatusBadRequest)

	editor := env.token("編集長", auth.RoleEditor)
	for id, att := range map[string]string{f.othersDraft: f.othersDraftAtt, f.othersScheduled: f.scheduledAtt} {
		rec := list(editor, id)
		expectSyncStatus(t, rec, http.StatusOK)
		if out := decodeSync[SyncAttachmentListResponse](t, rec); len(out.Attachments) != 1 || out.Attachments[0].ID != att {
			t.Errorf("editor attachments of %s = %+v", id, out)
		}
	}
	// 添付資料の無い記事は空の配列。
	empty := seedArticle(t, env.db, article.Article{Title: "資料なし", Status: article.StatusDraft})
	rec = list(editor, empty)
	expectSyncStatus(t, rec, http.StatusOK)
	if !strings.Contains(rec.Body.String(), `"attachments":[]`) {
		t.Errorf("no attachments = %s, want []", rec.Body.String())
	}
}

// getAttachment は添付資料 id のダウンロードを、authorization（空なら付けない）を付けて GET する。
func getAttachment(env *syncEnv, id, authorization string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, AttachmentURLPrefix+id+"/download", nil)
	if authorization != "" {
		req.Header.Set(echo.HeaderAuthorization, authorization)
	}
	return env.serve(req)
}

// 同期 API のトークンで、公開サイトのダウンロード URL から添付資料のファイルを取得できる（公開前の記事の資料も、トークンの
// 立場で読めるものなら返す）。書き手はほかの人の公開前の記事の資料を読めない（fetch_attachments と同じ境界）。トークンでの
// 取得はダウンロード数に数えない。トークンの無い要求は今までどおり公開中の記事の資料だけを返し、数える。
func TestFetchAttachmentDownloadWithSyncToken(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	f := newPullAttachmentFixture(t, env)
	writer := "Bearer " + f.writer
	editor := "Bearer " + env.token("編集長", auth.RoleEditor)
	downloads := func(id string) int {
		return env.countRows(`SELECT download_count FROM attachments WHERE id = ?`, id)
	}
	expectFile := func(rec *httptest.ResponseRecorder, what string) {
		t.Helper()
		expectSyncStatus(t, rec, http.StatusOK)
		if !bytes.Equal(rec.Body.Bytes(), pdfData) {
			t.Errorf("%s body = %q", what, rec.Body.Bytes())
		}
		if got := rec.Header().Get(echo.HeaderContentType); got != "application/pdf" {
			t.Errorf("%s Content-Type = %q", what, got)
		}
	}

	expectFile(getAttachment(env, f.ownAtt, writer), "writer own draft")
	expectFile(getAttachment(env, f.othersLiveAtt, writer), "writer published")
	expectFile(getAttachment(env, f.othersDraftAtt, editor), "editor others' draft")
	expectFile(getAttachment(env, f.scheduledAtt, editor), "editor scheduled")
	for _, id := range []string{f.ownAtt, f.othersLiveAtt, f.othersDraftAtt, f.scheduledAtt} {
		if n := downloads(id); n != 0 {
			t.Errorf("sync download of %s counted as a reader download (%d)", id, n)
		}
	}
	for _, id := range []string{f.othersDraftAtt, f.scheduledAtt} {
		rec := getAttachment(env, id, writer)
		expectSyncStatus(t, rec, http.StatusForbidden)
		if bytes.Contains(rec.Body.Bytes(), pdfData) {
			t.Errorf("writer read another person's unpublished attachment %s", id)
		}
	}
	for _, id := range []string{f.trashedAtt, pullHash(199)} {
		rec := getAttachment(env, id, editor)
		expectSyncStatus(t, rec, http.StatusNotFound)
		if ct := rec.Header().Get(echo.HeaderContentType); !strings.HasPrefix(ct, echo.MIMEApplicationJSON) {
			t.Errorf("sync download 404 Content-Type = %q, want JSON", ct)
		}
	}

	// 無効なトークン・取り消したトークンは 401（公開サイトのダウンロードに回さない）。
	rec := getAttachment(env, f.othersLiveAtt, "Bearer not-a-token")
	expectSyncStatus(t, rec, http.StatusUnauthorized)
	if code := decodeSync[struct{ Code string }](t, rec).Code; code != remoteCodeUnauthorized {
		t.Errorf("invalid token code = %q", code)
	}
	revoked, claims, err := auth.IssueTokenClaims(env.priv, "取り消し", string(auth.RoleEditor), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	expectFile(getAttachment(env, f.othersLiveAtt, "Bearer "+revoked), "before revoking")
	if _, err := env.db.Exec(`UPDATE sync_tokens SET revoked_at = CURRENT_TIMESTAMP WHERE jti = ?`, claims.ID); err != nil {
		t.Fatal(err)
	}
	rec = getAttachment(env, f.othersLiveAtt, "Bearer "+revoked)
	expectSyncStatus(t, rec, http.StatusUnauthorized)
	if code := decodeSync[struct{ Code string }](t, rec).Code; code != "token_revoked" {
		t.Errorf("revoked token code = %q", code)
	}

	// トークンの無い要求は公開サイトのダウンロード: 公開前の記事の資料は無いものとし、公開中の資料は数える。
	expectSyncStatus(t, getAttachment(env, f.othersDraftAtt, ""), http.StatusNotFound)
	expectFile(getAttachment(env, f.othersLiveAtt, ""), "public download")
	if n := downloads(f.othersLiveAtt); n != 1 {
		t.Errorf("public download count = %d, want 1", n)
	}
}

// 閲覧制限（Basic 認証）を有効にした公開サーバーでも、PC は閲覧用のパスワードの代わりに同期 API のトークンで添付資料を
// 取得できる（書き手のトークンも、読める資料なら）。トークンが通るのはダウンロードのルートそのものだけで、書き手の
// トークンで画像（/uploads/）やほかのページは開けない（今までどおり）。
func TestFetchAttachmentDownloadThroughBasicAuth(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	f := newPullAttachmentFixture(t, env)
	hash, err := auth.HashPassword(testBasicAuthPass)
	if err != nil {
		t.Fatal(err)
	}
	env.server.setBasicAuth(basicAuthSettings{Enabled: true, User: testBasicAuthUser, PassHash: hash})
	if !env.server.basicAuthActive() {
		t.Fatal("basic auth is not active")
	}
	env.writeUpload(pullImageNames(1)[0], "image-bytes")
	writer := "Bearer " + f.writer
	editor := "Bearer " + env.token("編集長", auth.RoleEditor)
	challenged := func(rec *httptest.ResponseRecorder, what string) {
		t.Helper()
		if rec.Code != http.StatusUnauthorized || !isBasicChallenge(rec.Header()) {
			t.Errorf("%s: status %d (WWW-Authenticate %q), want the Basic challenge", what, rec.Code, rec.Header().Get(echo.HeaderWWWAuthenticate))
		}
	}

	rec := getAttachment(env, f.ownAtt, writer)
	expectSyncStatus(t, rec, http.StatusOK)
	if !bytes.Equal(rec.Body.Bytes(), pdfData) {
		t.Errorf("writer download through basic auth = %q", rec.Body.Bytes())
	}
	if got := rec.Header().Get("Cache-Control"); got != basicAuthCacheControl {
		t.Errorf("Cache-Control = %q, want %q", got, basicAuthCacheControl)
	}
	expectSyncStatus(t, getAttachment(env, f.othersDraftAtt, writer), http.StatusForbidden)
	expectSyncStatus(t, getAttachment(env, f.othersDraftAtt, editor), http.StatusOK)
	challenged(getAttachment(env, f.othersLiveAtt, ""), "no token")
	challenged(getAttachment(env, f.othersLiveAtt, "Bearer not-a-token"), "invalid token")

	for _, p := range []string{AttachmentURLPrefix + f.ownAtt + "/download/", AttachmentURLPrefix + "x/../" + f.ownAtt + "/download", "/"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set(echo.HeaderAuthorization, writer)
		challenged(env.serve(req), "writer GET "+p)
	}
	upload := func(authorization string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, UploadURLPrefix+pullImageNames(1)[0], nil)
		req.Header.Set(echo.HeaderAuthorization, authorization)
		return env.serve(req)
	}
	challenged(upload(writer), "writer upload")
	expectSyncStatus(t, upload(editor), http.StatusOK)
}
