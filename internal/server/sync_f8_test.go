package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// F8 3-2: 基準なしで同内容を全文送信したら競合にならず基準ができる。内容が違えば 409。
func TestF8BaselessIdenticalFullSendCreatesBaseline(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	const id = "live-baseless"
	newLivePair(t, e, id, "公開中の記事", "同じ本文")
	if _, err := e.local.db.Exec(`UPDATE articles SET remote_fingerprint='' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	a := e.local.mustGetArticle(id)
	if a.RemoteFingerprint != "" {
		t.Fatalf("setup did not clear fingerprint: %+v", a)
	}
	if _, err := e.local.server.sendRemoteArticle(t.Context(), e.local.server.loadRemoteConfig(), a, remoteSendOptions{}, t.Logf); err != nil {
		t.Fatalf("identical baseless full send: %v", err)
	}
	got := e.local.mustGetArticle(id)
	if got.RemoteFingerprint == "" || got.RemoteUpdatedAt == nil || e.local.server.checkSynced(t.Context(), got) != nil {
		t.Fatalf("baseline was not created: %+v", got)
	}
	// 内容が違えば 409 のまま。
	if _, err := e.local.db.Exec(`UPDATE articles SET remote_fingerprint='' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	diff := e.local.mustGetArticle(id)
	diff.ContentMarkdown = "PC で変えた本文"
	if err := e.local.server.articles.Save(diff); err != nil {
		t.Fatal(err)
	}
	if _, err := e.local.server.sendRemoteArticle(t.Context(), e.local.server.loadRemoteConfig(), e.local.mustGetArticle(id), remoteSendOptions{}, t.Logf); !isRemoteConflict(err) {
		t.Fatalf("different baseless send = %v, want conflict", err)
	}
}

// F8: 予約の取り消しも基準と同じときだけ丸ごと取り込む。
func TestF8UnschedulePullsBaselineWhenClean(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	at := time.Now().UTC().Add(48 * time.Hour)
	newLivePairWith(t, e, article.Article{ID: "sched-u", Title: "予約", Slug: "sched-u", ContentMarkdown: "PC", AuthorID: chief.ID, Status: article.StatusPublished, PublishedAt: &at})
	// 予約を取り消す。PC が基準と同じなら校閲待ちを丸ごと取り込む。
	expectStatus(t, ed.postJSON("/admin/remote/scheduled/sched-u/unschedule", nil, nil), http.StatusOK)
	got := e.local.mustGetArticle("sched-u")
	remote := e.remote.getArticle("sched-u")
	if got.Status != article.StatusReview || got.ContentMarkdown != remote.ContentMarkdown || !sameInstant(got.RemoteUpdatedAt, remote.UpdatedAt) || e.local.server.checkSynced(t.Context(), got) != nil {
		t.Fatalf("unschedule did not pull: %+v remote %+v", got, remote)
	}
	// PC を変えてから予約・取り消しをすると取り込まない。
	schedAt := time.Now().In(jst).Add(72 * time.Hour).Format("2006-01-02T15:04")
	expectStatus(t, ed.postJSON("/admin/remote/pending/sched-u/schedule", url.Values{"publish_at": {schedAt}}, nil), http.StatusOK)
	dirty := e.local.mustGetArticle("sched-u")
	dirty.ContentMarkdown = "PC only edit"
	if err := e.local.server.articles.Save(dirty); err != nil {
		t.Fatal(err)
	}
	before := e.local.mustGetArticle("sched-u")
	expectStatus(t, ed.postJSON("/admin/remote/scheduled/sched-u/unschedule", nil, nil), http.StatusOK)
	after := e.local.mustGetArticle("sched-u")
	if after.ContentMarkdown != "PC only edit" || after.RemoteFingerprint != before.RemoteFingerprint {
		t.Fatalf("unschedule overwrote unsent edits: %+v", after)
	}
}

// F8 3-5: 受理後の PC 側の記録失敗は 409 の plain メッセージ。
func TestF8AcceptSendConflictMessage(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	const id = "live-accept"
	newLivePair(t, e, id, "公開中", "本文")
	a := e.local.mustGetArticle(id)
	w, err := e.local.server.remoteSyncArticle(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	// 送っている間にこの PC でも保存された場合。
	stale := *a
	stale.ContentMarkdown = "送った後に保存"
	if err := e.local.server.articles.Save(&stale); err != nil {
		t.Fatal(err)
	}
	fresh := e.local.mustGetArticle(id)
	res := SyncSubmitResponse{Fingerprint: "fp", Article: SyncArticleRef{ID: id, Slug: fresh.Slug, UpdatedAt: fresh.UpdatedAt}}
	if err := e.local.server.acceptSend(t.Context(), e.local.server.loadRemoteConfig(), a, w, res); err == nil {
		t.Fatal("acceptSend with concurrent save succeeded, want conflict")
	} else if he := httpErrorOf(err); he == nil || he.Code != http.StatusConflict || !strings.Contains(he.Message.(string), "公開サーバーへは送れました") {
		t.Fatalf("acceptSend err = %v, want 409 with sent message", err)
	}
	// 付け直したスラッグが PC の別記事と重なる場合。
	base := e.local.mustGetArticle(id)
	other := article.Article{Title: "別記事", Slug: "taken-in-pc", ContentMarkdown: "別", Status: article.StatusDraft, AuthorID: base.AuthorID, CategoryID: base.CategoryID}
	if err := e.local.server.articles.Save(&other); err != nil {
		t.Fatal(err)
	}
	clean := e.local.mustGetArticle(id)
	cleanWire, err := e.local.server.remoteSyncArticle(t.Context(), clean)
	if err != nil {
		t.Fatal(err)
	}
	clashRes := SyncSubmitResponse{Fingerprint: "fp2", Article: SyncArticleRef{ID: id, Slug: "taken-in-pc", UpdatedAt: time.Now().UTC()}}
	if err := e.local.server.acceptSend(t.Context(), e.local.server.loadRemoteConfig(), clean, cleanWire, clashRes); err == nil {
		t.Fatal("acceptSend with slug clash succeeded, want conflict")
	} else if he := httpErrorOf(err); he == nil || he.Code != http.StatusConflict || !strings.Contains(he.Message.(string), "公開サーバーへは送れました") {
		t.Fatalf("slug clash err = %v, want 409 with sent message", err)
	}
}

func httpErrorOf(err error) *echo.HTTPError {
	var he *echo.HTTPError
	if errors.As(err, &he) {
		return he
	}
	return nil
}

// F8 2-1: 「届いた原稿」の上書きプレビューは変わる wire 項目を汎用に出し、表示した版を送る。変わっていれば最新の差分に戻す。
func TestF8OverwriteImportShowsFieldsAndStaleBase(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	id := e.remote.seedReview("サーバー題", "server-slug")
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/import", nil, nil), http.StatusOK)
	// PC とサーバーでカテゴリー・抜粋・スラッグを変える。
	if _, err := e.local.db.Exec(`INSERT INTO categories (name, slug) VALUES ('お知らせ', 'news')`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.remote.db.Exec(`INSERT INTO categories (name, slug) VALUES ('お知らせ', 'news'), ('ブログ', 'blog')`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.local.db.Exec(`INSERT INTO categories (name, slug) VALUES ('ブログ', 'blog')`); err != nil {
		// 既にあれば無視（重複）。
		if !strings.Contains(err.Error(), "UNIQUE") {
			t.Fatal(err)
		}
	}
	la := e.local.mustGetArticle(id)
	if err := e.local.db.Get(&la.CategoryID, `SELECT id FROM categories WHERE slug='news'`); err != nil {
		t.Fatal(err)
	}
	la.Title, la.ContentMarkdown, la.Excerpt, la.Slug = "PC題", "PC本文", "PC抜粋", "pc-slug"
	if err := e.local.server.articles.Save(la); err != nil {
		t.Fatal(err)
	}
	var newsID int64
	if err := e.remote.db.Get(&newsID, `SELECT id FROM categories WHERE slug='blog'`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.remote.db.Exec(`UPDATE articles SET title=?, content_markdown=?, excerpt=?, slug=?, category_id=? WHERE id=?`,
		"サーバー題2", "サーバー本文2", "サーバー抜粋2", "server-slug2", newsID, id); err != nil {
		t.Fatal(err)
	}
	var preview manuscriptPreview
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/preview", nil, &preview), http.StatusOK)
	if preview.ServerUpdatedAt.IsZero() || preview.ServerFingerprint == "" {
		t.Fatalf("preview has no base: %+v", preview)
	}
	ex := preview.Existing
	if ex == nil || !ex.Changed || !ex.NeedConfirm {
		t.Fatalf("preview existing = %+v", preview.Existing)
	}
	labels := map[string]bool{}
	for _, f := range ex.Fields {
		labels[f.Label] = true
	}
	for _, want := range []string{"抜粋", "カテゴリー", "スラッグ（URL）"} {
		if !labels[want] {
			t.Fatalf("preview fields miss %q: %+v", want, ex.Fields)
		}
	}
	// 表示した版で上書きすると取り込める。
	base := preview.ServerUpdatedAt.Format(time.RFC3339Nano)
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/import",
		url.Values{"overwrite": {"1"}, "base_updated_at": {base}, "base_fingerprint": {preview.ServerFingerprint}}, nil), http.StatusOK)
	if got := e.local.mustGetArticle(id); got.Title != "サーバー題2" || got.Excerpt != "サーバー抜粋2" || got.Slug != "server-slug2" {
		t.Fatalf("overwrite did not apply: %+v", got)
	}
	// 公開サーバーで再変更した後に古い版で上書きすると、最新の差分に戻して何も変えない。
	bumpRemote(t, e, id, "サーバー題3", "サーバー本文3")
	stale := ed.postJSON("/admin/remote/pending/"+id+"/import",
		url.Values{"overwrite": {"1"}, "base_updated_at": {base}, "base_fingerprint": {preview.ServerFingerprint}}, nil)
	expectStatus(t, stale, http.StatusConflict)
	var staleBody struct {
		Preview manuscriptPreview `json:"preview"`
	}
	if err := json.Unmarshal([]byte(stale.Body), &staleBody); err != nil {
		t.Fatal(err)
	}
	if staleBody.Preview.Title != "サーバー題3" {
		t.Fatalf("stale overwrite did not return latest diff: %+v", staleBody.Preview)
	}
	if got := e.local.mustGetArticle(id); got.Title != "サーバー題2" {
		t.Fatalf("stale overwrite changed the PC copy: %+v", got)
	}
	if res := ed.postJSON("/admin/remote/pending/"+id+"/import", url.Values{"overwrite": {"1"}, "base_updated_at": {"yesterday"}}, nil); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad base = %d, want 400", res.StatusCode)
	}
}

// F8: 分けて送る全文送信でスラッグと基準が各回で一致する。
func TestF8SplitFullSendKeepsSlugAndBaseline(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	seedArticle(t, e.remote.db, article.Article{Title: "先にある記事", Slug: "taken", ContentMarkdown: "x", Status: article.StatusPublished})
	ed := e.local.loggedIn(chief)
	const count = 17 // 17枚×4ファイル=68ファイルで maxSyncImages(64) を超え、2回以上に分かれる。
	var parts []string
	for i := 0; i < count; i++ {
		m := ed.mustUpload(strings.Repeat("a", 3)+string(rune('a'+i%26))+string(rune('0'+i/26))+".png", "写真", "")
		parts = append(parts, m.Markdown)
	}
	id := ed.createArticle("分割する記事", "")
	a := e.local.mustGetArticle(id)
	a.Slug = "taken"
	a.Status = article.StatusPublished
	past := time.Date(2024, 5, 1, 9, 0, 0, 0, time.UTC)
	a.PublishedAt = &past
	a.ContentMarkdown = "分割の本文\n\n" + strings.Join(parts, "\n\n")
	if err := e.local.server.articles.Save(a); err != nil {
		t.Fatal(err)
	}
	a = e.local.mustGetArticle(id)
	out, err := e.local.server.sendRemoteArticle(t.Context(), e.local.server.loadRemoteConfig(), a, remoteSendOptions{}, t.Logf)
	if err != nil {
		t.Fatalf("split full send: %v", err)
	}
	if out.Requests < 2 {
		t.Fatalf("split send used %d requests, want at least 2 (68 files)", out.Requests)
	}
	remoteSlug := e.remote.getArticle(id).Slug
	if remoteSlug == "taken" {
		t.Fatal("public server kept the duplicate slug")
	}
	got := e.local.mustGetArticle(id)
	if got.Slug != remoteSlug || e.local.server.checkSynced(t.Context(), got) != nil || !sameInstant(got.RemoteUpdatedAt, e.remote.getArticle(id).UpdatedAt) {
		t.Fatalf("split send baseline: %+v remote %+v", got, e.remote.getArticle(id))
	}
}

// F8 3-6/3-7: 予約語の案内と、この PC に無いカテゴリの受け取り。
func TestF8ReservedSlugAndMissingCategory(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	id := e.remote.seedReview("予約語", "reserved-test")
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/import", nil, nil), http.StatusOK)
	// 受信側の予約語は具体的に案内する。
	p := SyncPendingArticle{SyncArticle: SyncArticle{ID: "page-reserved", Title: "t", Slug: "search", Category: "uncategorized", Kind: article.KindPage, Status: article.StatusDraft, Lang: "ja"}}
	p.FeaturedImageURL = strPtr("")
	p.ParentID = strPtr("")
	zero := 0
	p.SortOrder = &zero
	if err := e.local.server.receiveArticle(t.Context(), e.local.server.loadRemoteConfig(), &p, nil, chief.ID, "test", nil); err == nil {
		t.Fatal("reserved slug receive succeeded, want 422")
	} else if he := httpErrorOf(err); he == nil || he.Code != http.StatusUnprocessableEntity || !strings.Contains(he.Message.(string), "スラッグ") {
		t.Fatalf("reserved err = %v, want slug guidance", err)
	}
	// この PC に無いカテゴリは、公開サーバーの内容で作って受け取る。
	missing := SyncPendingArticle{SyncArticle: SyncArticle{ID: "cat-missing", Title: "t", Slug: "cat-missing", Category: "new-category-id", Kind: article.KindPost, TranslationGroupID: "cat-missing", Status: article.StatusDraft, Lang: "ja"}}
	missing.CategoryContent = SyncCategory{UID: "new-category-id", Slug: "no-such-cat", Name: "新しいカテゴリ", NameEn: "New"}
	missing.FeaturedImageURL = strPtr("")
	missing.ParentID = strPtr("")
	missing.SortOrder = &zero
	missing.UpdatedAt = time.Now().UTC()
	if err := e.local.server.receiveArticle(t.Context(), e.local.server.loadRemoteConfig(), &missing, nil, chief.ID, "test", nil); err != nil {
		t.Fatalf("receive an article in a missing category: %v", err)
	}
	var got SyncCategory
	if err := e.local.db.Get(&got, `SELECT c.uid, c.slug, c.name, c.description, c.name_en, c.description_en FROM categories c
		JOIN articles a ON a.category_id = c.id WHERE a.id = 'cat-missing'`); err != nil || got != missing.CategoryContent {
		t.Fatalf("received category = %+v, %v", got, err)
	}
}

// F8 3-8: 公開済みを未来日時で予約に戻さない（サーバー全文送信だけ）。
func TestF8PublishedToScheduledRefused(t *testing.T) {
	t.Parallel()
	e := newSyncEnv(t)
	token := e.token("desk", auth.RoleEditor)
	id := e.seedReview("公開中", "live-pub")
	a := e.getArticle(id)
	a.Status = article.StatusPublished
	past := time.Date(2024, 1, 1, 9, 0, 0, 0, time.UTC)
	a.PublishedAt = &past
	if err := e.server.articles.Save(a); err != nil {
		t.Fatal(err)
	}
	future := time.Now().UTC().Add(48 * time.Hour)
	wire, err := e.server.remoteSyncArticle(t.Context(), e.getArticle(id))
	if err != nil {
		t.Fatal(err)
	}
	wire.Status = article.StatusPublished
	wire.PublishedAt = &future
	base := e.getArticle(id).UpdatedAt
	if rec := e.call(token, SyncRequest{Action: SyncActionPublishArticle, Article: &wire, BaseUpdatedAt: &base}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("published->scheduled full send = %d, want 422", rec.Code)
	}
}
