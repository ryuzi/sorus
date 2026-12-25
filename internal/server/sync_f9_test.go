package server

import (
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// editBaseUpdatedAt は編集画面の HTML から隠し欄 base_updated_at（Unix 秒）を読む。
func editBaseUpdatedAt(t *testing.T, body string) string {
	t.Helper()
	m := regexp.MustCompile(`name="base_updated_at" value="([0-9]+)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("edit page has no base_updated_at")
	}
	return m[1]
}

// F9 3-1: 提出で置き換わった後は、同じ画面のまま保存すると 409 になる。提出の応答は置き換わったことを
// 伝え、編集画面を開き直せば（新しい版で）保存できる。
func TestRemoteSubmitReplacesEditorPage(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	c := e.local.loggedIn(studentA)
	id := c.createArticle("提出する記事", "本文")
	// 置き換わりが版の検査（秒単位）に進むよう、作成時刻を少し前にずらす。
	past := time.Now().UTC().Add(-5 * time.Second)
	if _, err := e.local.db.Exec(`UPDATE articles SET updated_at = ?, created_at = ? WHERE id = ?`, past, past, id); err != nil {
		t.Fatal(err)
	}
	before := e.local.mustGetArticle(id)

	var out struct {
		Message  string         `json:"message"`
		Created  bool           `json:"created"`
		Article  SyncArticleRef `json:"article"`
		Replaced bool           `json:"replaced"`
	}
	expectStatus(t, c.postJSON("/admin/remote/articles/"+id+"/submit", nil, &out), http.StatusOK)
	if !out.Replaced {
		t.Fatalf("submit did not report the PC replacement: %+v", out)
	}
	if out.Article.Status != article.StatusReview || out.Article.UpdatedAt.IsZero() {
		t.Fatalf("submit response lacks the new state: %+v", out.Article)
	}

	// 古い版のまま保存すると 409（置き換わりで更新日時が進んでいるため）。
	res := c.postForm("/admin/articles/"+id, staleFormFor(t, before))
	expectStatus(t, res, http.StatusConflict)
	if !strings.Contains(res.Body, "他の端末またはユーザーによって記事が更新されています") {
		t.Fatalf("stale save message = %q", res.Body)
	}

	// 開き直した画面の版で保存すると通る。
	edit := c.get("/admin/articles/" + id + "/edit")
	expectStatus(t, edit, http.StatusOK)
	fresh := articleFormFor("直した題", before.Slug, "save")
	fresh.Set("base_updated_at", editBaseUpdatedAt(t, edit.Body))
	expectRedirect(t, c.postForm("/admin/articles/"+id, fresh), "/admin/articles/"+id+"/edit")
	if got := e.local.mustGetArticle(id); got.Title != "直した題" {
		t.Fatalf("save after reopen = %q", got.Title)
	}

	// 提出のスクリプトは、置き換わったら編集画面を開き直す（古い版の保存の 409 を防ぐ）。
	// 成功の通知は開き直した後に出す（TestStaticJSBehaviorReopenWithMessage）。
	js := c.get("/static/js/remote_sync.js").Body
	expectContains(t, js, "data.replaced", "reopenWith(data.message || T('js_submitted_draft'), 'success', next)")
}

// staleFormFor は提出前の版（base_updated_at が古い）の保存フォームを作る。
func staleFormFor(t *testing.T, a *article.Article) url.Values {
	t.Helper()
	form := articleFormFor("直した題", a.Slug, "save")
	form.Set("base_updated_at", strconv.FormatInt(a.UpdatedAt.Unix(), 10))
	return form
}

// F9 3-2: 提出は送られた翻訳の要更新の印を公開サーバーに残し、取り込みでこの PC にも戻る。
func TestSyncSubmitDraftKeepsOutdatedMark(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	c := e.local.loggedIn(studentA)
	id := c.createArticle("翻訳記事", "English body")
	if _, err := e.local.db.Exec(`UPDATE articles SET is_outdated=1 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, c.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil), http.StatusOK)
	if got := e.remote.getArticle(id); !got.IsOutdated {
		t.Fatalf("publish server lost the outdated mark: %+v", got)
	}
	got := e.local.mustGetArticle(id)
	if !got.IsOutdated {
		t.Fatalf("PC copy lost the outdated mark: %+v", got)
	}
	if err := e.local.server.checkSynced(t.Context(), got); err != nil {
		t.Fatalf("submit did not leave a baseline: %v", err)
	}
}

// F9 3-3: 提出の取り込み中にこの PC で保存されたら、置き換えず・基準を進めず、平易な案内で残す。
func TestRemoteSubmitDuringSendKeepsPCCopy(t *testing.T) {
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	c := e.local.loggedIn(studentA)
	id := c.createArticle("競合する記事", "最初の本文")
	expectStatus(t, c.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil), http.StatusOK)
	base := e.local.mustGetArticle(id)
	if base.RemoteFingerprint == "" || base.RemoteUpdatedAt == nil {
		t.Fatalf("first submit left no baseline: %+v", base)
	}

	la := e.local.mustGetArticle(id)
	la.ContentMarkdown = "送る直前の本文"
	if err := e.local.server.articles.Save(la); err != nil {
		t.Fatal(err)
	}
	// 提出の受理と取り込みの間に、この PC で保存が入る。
	setSyncWriteHook(t, func(got string) {
		if got != id {
			return
		}
		a := e.local.mustGetArticle(id)
		a.ContentMarkdown = "送信中に保存した本文"
		if err := e.local.server.articles.Save(a); err != nil {
			t.Errorf("save during send: %v", err)
		}
	})
	var out struct {
		Message string `json:"message"`
	}
	expectStatus(t, c.postJSON("/admin/remote/articles/"+id+"/submit", nil, &out), http.StatusOK)
	if !strings.Contains(out.Message, "次に送るとき") {
		t.Fatalf("submit during send message = %q", out.Message)
	}
	// 公開サーバーは送られた内容を受けている。
	if got := e.remote.getArticle(id).ContentMarkdown; got != "送る直前の本文" {
		t.Fatalf("publish server content = %q", got)
	}
	// この PC は送信中の保存のまま、基準は動かさない。
	got := e.local.mustGetArticle(id)
	if got.ContentMarkdown != "送信中に保存した本文" {
		t.Fatalf("PC copy was replaced: %+v", got)
	}
	if got.RemoteFingerprint != base.RemoteFingerprint || !sameInstant(got.RemoteUpdatedAt, *base.RemoteUpdatedAt) {
		t.Fatalf("baseline advanced despite the concurrent save: %+v (was %+v)", got, base)
	}
}

// F9 2-1: 上書き取り込みは表示した版（更新日時と指紋の両方）が要る。無ければ 400 で開き直してもらう。
// 指紋だけが違う（更新日時が同じ）ときは 409 で最新の差分に戻し、何も変えない。
func TestRemoteImportRequiresDisplayedVersion(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	id := e.remote.seedReview("サーバーの題", "versioned")
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/import", nil, nil), http.StatusOK)

	la := e.local.mustGetArticle(id)
	la.Title, la.ContentMarkdown, la.Excerpt = "PC の題", "PC の本文", "PC の抜粋"
	if err := e.local.server.articles.Save(la); err != nil {
		t.Fatal(err)
	}
	var preview manuscriptPreview
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/preview", nil, &preview), http.StatusOK)
	if preview.ServerFingerprint == "" {
		t.Fatalf("preview has no fingerprint: %+v", preview)
	}
	// 確認文は、履歴に残るタイトル・本文と、戻せない項目を食い違いの画面と同じ文言で伝える。
	if ex := preview.Existing; ex == nil || !strings.Contains(ex.Reason, "今のタイトル・本文は履歴に残ります") ||
		!strings.Contains(ex.Reason, "抜粋は履歴から戻せません") {
		t.Fatalf("preview reason = %q", ex.Reason)
	}

	// 版を付けない上書きは 400。
	for _, form := range []url.Values{
		{"overwrite": {"1"}},
		{"overwrite": {"1"}, "base_updated_at": {preview.ServerUpdatedAt.Format(time.RFC3339Nano)}},
		{"overwrite": {"1"}, "base_fingerprint": {preview.ServerFingerprint}},
	} {
		res := ed.postJSON("/admin/remote/pending/"+id+"/import", form, nil)
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("versionless overwrite = %d, want 400", res.StatusCode)
		}
		if !strings.Contains(res.Body, "画面を開き直して") {
			t.Fatalf("versionless message = %s", res.Body)
		}
	}
	if got := e.local.mustGetArticle(id); got.Title != "PC の題" {
		t.Fatalf("versionless overwrite changed the PC copy: %+v", got)
	}

	// 指紋だけが違う（更新日時が同じ）ときは 409 で最新の差分に戻す。
	if _, err := e.remote.db.Exec(`UPDATE articles SET title = ? WHERE id = ?`, "指紋だけ変わった題", id); err != nil {
		t.Fatal(err)
	}
	before := e.local.mustGetArticle(id)
	base := url.Values{"overwrite": {"1"},
		"base_updated_at":  {preview.ServerUpdatedAt.Format(time.RFC3339Nano)},
		"base_fingerprint": {preview.ServerFingerprint}}
	var stale struct {
		Preview manuscriptPreview `json:"preview"`
	}
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/import", base, &stale), http.StatusConflict)
	if stale.Preview.Title != "指紋だけ変わった題" {
		t.Fatalf("stale overwrite did not return the latest diff: %+v", stale.Preview)
	}
	if got := e.local.mustGetArticle(id); got.Title != before.Title || got.ContentMarkdown != before.ContentMarkdown {
		t.Fatalf("stale overwrite changed the PC copy: %+v", got)
	}
}

// F9 3-4: 「届いた原稿」の項目表に列見出し（項目・この PC・届いた原稿）が出る。
func TestRemoteManuscriptFieldTableHeaders(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	js := ed.get("/static/js/manuscript.js").Body
	expectContains(t, js, "js_ms_field", "thead")
}

// F9 §4: 取り込みは取得した編集ロックの列を巻き戻さない。
func TestRemoteImportKeepsEditLock(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	id := e.remote.seedReview("ロックの記事", "lock-keep")
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/import", nil, nil), http.StatusOK)
	if _, err := e.local.server.locker.Acquire(t.Context(), id, chief.ID); err != nil {
		t.Fatal(err)
	}
	before := e.local.mustGetArticle(id)
	if before.LockedBy == nil || *before.LockedBy != chief.ID || before.LockedAt == nil {
		t.Fatalf("lock not held: %+v", before)
	}
	bumpRemote(t, e, id, "サーバー題2", "サーバー本文2")
	var preview manuscriptPreview
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/preview", nil, &preview), http.StatusOK)
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/import", url.Values{"overwrite": {"1"},
		"base_updated_at":  {preview.ServerUpdatedAt.Format(time.RFC3339Nano)},
		"base_fingerprint": {preview.ServerFingerprint}}, nil), http.StatusOK)
	after := e.local.mustGetArticle(id)
	if after.LockedBy == nil || *after.LockedBy != chief.ID || after.LockedAt == nil || after.LockedAt.Before(*before.LockedAt) {
		t.Fatalf("edit lock was rewound: before %+v after %+v", before, after)
	}
	if info, err := e.local.server.locker.Check(t.Context(), id, chief.ID); err != nil || !info.IsLocked || !info.IsOwnLock {
		t.Fatalf("edit lock lost after import: %+v, %v", info, err)
	}
	if after.Title != "サーバー題2" {
		t.Fatalf("overwrite did not apply: %+v", after)
	}
}

// F9 §4: 受理後の PC 側の記録失敗の後は、基準が動かない。送った本文が基準と違えば、公開サーバーの内容が進んでいるため、次の送信は 409 に
// なる。本文が基準と同じ（公開サーバーの内容は変わっていない）なら、次の送信は届く。どちらでも、送信中に保存した本文は失われない。
func TestSyncAcceptSendFailureNextSendConflicts(t *testing.T) {
	for _, changed := range []bool{true, false} {
		t.Run(map[bool]string{true: "sent a changed body", false: "sent the same body"}[changed], func(t *testing.T) {
			testSendAfterLostReceipt(t, changed)
		})
	}
}

func testSendAfterLostReceipt(t *testing.T, changed bool) {
	const during = "送信中に保存した本文"
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	const id = "live-accept-next"
	newLivePair(t, e, id, "公開中", "本文")
	base := e.local.mustGetArticle(id)
	if base.RemoteFingerprint == "" || base.RemoteUpdatedAt == nil {
		t.Fatalf("live pair has no baseline: %+v", base)
	}
	sent := "本文"
	if changed {
		sent = "この PC で直した本文"
		touchArticle(t, e, id, sent)
	}
	// 送信の受理と記録の間に、この PC で保存が入る。
	setSyncWriteHook(t, func(got string) {
		if got != id {
			return
		}
		a := e.local.mustGetArticle(id)
		a.ContentMarkdown = during
		if err := e.local.server.articles.Save(a); err != nil {
			t.Errorf("save during send: %v", err)
		}
	})
	_, err := e.local.server.sendRemoteArticle(t.Context(), e.local.server.loadRemoteConfig(), e.local.mustGetArticle(id), remoteSendOptions{}, t.Logf)
	he := httpErrorOf(err)
	if he == nil || he.Code != http.StatusConflict || !strings.Contains(he.Message.(string), "公開サーバーへは送れました") {
		t.Fatalf("first send err = %v, want 409 with sent message", err)
	}
	got := e.local.mustGetArticle(id)
	if got.RemoteFingerprint != base.RemoteFingerprint || !sameInstant(got.RemoteUpdatedAt, *base.RemoteUpdatedAt) {
		t.Fatalf("baseline advanced despite the failed receipt: %+v (was %+v)", got, base)
	}
	if got := e.remote.mustGetArticle(id); got.ContentMarkdown != sent || got.UpdatedAt.Equal(*base.RemoteUpdatedAt) {
		t.Fatalf("the public server has %q (updated at %v), want the first send", got.ContentMarkdown, got.UpdatedAt)
	}
	_, err = e.local.server.sendRemoteArticle(t.Context(), e.local.server.loadRemoteConfig(), e.local.mustGetArticle(id), remoteSendOptions{}, t.Logf)
	if changed && !isRemoteConflict(err) || !changed && err != nil {
		t.Fatalf("next send = %v, want a conflict = %t", err, changed)
	}
	want := during
	if changed {
		want = sent // 上書きせず、利用者が違いを見て選ぶ。
	}
	if got := e.remote.mustGetArticle(id).ContentMarkdown; got != want {
		t.Errorf("body on the public server = %q, want %q", got, want)
	}
	if got := e.local.mustGetArticle(id).ContentMarkdown; got != during {
		t.Errorf("body on the PC = %q, want %q", got, during)
	}
}

// F9 §4: 書き手のトークンでは公開サーバーの記事の承認・予約は 403。
func TestRemoteWriterApproveScheduleForbidden(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	c := e.local.loggedIn(studentA)
	id := c.createArticle("書き手の記事", "本文")
	expectStatus(t, c.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil), http.StatusOK)

	at := time.Now().In(jst).Add(48 * time.Hour).Format("2006-01-02T15:04")
	for _, path := range []struct {
		name string
		form url.Values
	}{
		{"publish", nil},
		{"schedule", url.Values{"publish_at": {at}}},
	} {
		res := c.postJSON("/admin/remote/pending/"+id+"/"+path.name, path.form, nil)
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("writer %s = %d, want 403", path.name, res.StatusCode)
		}
	}
	if got := e.remote.getArticle(id); got.Status != article.StatusReview {
		t.Fatalf("writer changed the remote article: %+v", got)
	}
}
