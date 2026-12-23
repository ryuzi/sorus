package server

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// F10 §4-1: 保存済みの行だけが変わった（更新日時が進まない直接更新）とき、期待指紋での
// 受け取りは置き換えず、この PC の行も基準も変えない。送信中の保存を見る既存の試験は
// 更新日時が進むため旧実装でも止まるが、この試験は新しい照合（保存済みの行の指紋）だけが効く。
func TestRemoteReceiveRefusesStoredRowChange(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	c := e.local.loggedIn(studentA)
	id := c.createArticle("指紋の記事", "最初の本文")
	expectStatus(t, c.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil), http.StatusOK)
	base := e.local.mustGetArticle(id)
	if base.RemoteFingerprint == "" || base.RemoteUpdatedAt == nil {
		t.Fatalf("submit left no baseline: %+v", base)
	}

	// 更新日時を進めずに保存済みの行だけを変える（Save では再現できない経路）。
	if _, err := e.local.db.Exec(`UPDATE articles SET excerpt = ? WHERE id = ?`, "直接変えた抜粋", id); err != nil {
		t.Fatal(err)
	}
	changed := e.local.mustGetArticle(id)
	if changed.Excerpt != "直接変えた抜粋" || !changed.UpdatedAt.Equal(base.UpdatedAt) {
		t.Fatalf("direct update did not apply as intended: %+v", changed)
	}

	ra := e.remote.getArticle(id)
	w, err := e.remote.server.remoteSyncArticle(t.Context(), ra)
	if err != nil {
		t.Fatal(err)
	}
	p := &SyncPendingArticle{SyncArticle: w}
	p.UpdatedAt = ra.UpdatedAt
	fp := base.RemoteFingerprint
	// 取り込みの呼び出し側と同じく、置き換える前に編集ロックを獲得しておく。
	if _, err := e.local.server.locker.Acquire(t.Context(), id, studentA.ID); err != nil {
		t.Fatal(err)
	}
	err = e.local.server.receiveArticle(t.Context(), e.local.server.loadRemoteConfig(), p, changed, studentA.ID, "公開サーバーから取り込み", &fp)
	if !errors.Is(err, errLocalUnsent) {
		t.Fatalf("receiveArticle = %v, want errLocalUnsent", err)
	}
	got := e.local.mustGetArticle(id)
	if got.Excerpt != "直接変えた抜粋" {
		t.Fatalf("PC copy was replaced: %+v", got)
	}
	if got.RemoteFingerprint != base.RemoteFingerprint || !sameInstant(got.RemoteUpdatedAt, *base.RemoteUpdatedAt) {
		t.Fatalf("baseline advanced despite the stored change: %+v (was %+v)", got, base)
	}
}

// F10 §4-2: 提出の応答の後に公開サーバーが変わっていたら、置き換えずに平易な案内だけ足す。
// この PC は送った内容のまま、基準は進まない。
func TestRemoteSubmitAfterResponseChangeKeepsPCCopy(t *testing.T) {
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	c := e.local.loggedIn(studentA)
	id := c.createArticle("提出する記事", "最初の本文")

	// 提出と取り込みの間に公開サーバーが変わったことにする（pull の直前で直接更新）。
	orig := remoteHTTPClient
	onCleanup(t, func() { remoteHTTPClient = orig })
	fallback := orig.Transport
	if fallback == nil {
		fallback = http.DefaultTransport
	}
	var bumped atomic.Bool
	clone := *orig
	clone.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			body, err := io.ReadAll(req.Body)
			if err == nil {
				req.Body = io.NopCloser(bytes.NewReader(body))
				req.ContentLength = int64(len(body))
				if !bumped.Load() && strings.Contains(string(body), `"pull_article"`) {
					at := e.remote.getArticle(id).UpdatedAt.Add(time.Hour).UTC()
					if _, err := e.remote.db.Exec(`UPDATE articles SET title = ?, content_markdown = ?, updated_at = ? WHERE id = ?`,
						"応答の後に変わった題", "応答の後に変わった本文", at, id); err != nil {
						t.Errorf("bump remote: %v", err)
						return nil, err
					}
					bumped.Store(true)
				}
			}
		}
		return fallback.RoundTrip(req)
	})
	remoteHTTPClient = &clone

	var out struct {
		Message  string `json:"message"`
		Replaced bool   `json:"replaced"`
	}
	expectStatus(t, c.postJSON("/admin/remote/articles/"+id+"/submit", nil, &out), http.StatusOK)
	if !bumped.Load() {
		t.Fatalf("pull after submit was not intercepted")
	}
	if out.Replaced {
		t.Fatalf("submit reported a replace despite the newer server copy: %+v", out)
	}
	if !strings.Contains(out.Message, "次に送るとき") {
		t.Fatalf("submit after response change message = %q", out.Message)
	}
	// この PC は送った内容のまま、基準は進まない。公開サーバーは新しい内容を持っている。
	if got := e.local.mustGetArticle(id); got.ContentMarkdown != "最初の本文" {
		t.Fatalf("PC copy was replaced: %+v", got)
	}
	if got := e.local.mustGetArticle(id); got.RemoteFingerprint != "" || got.RemoteUpdatedAt != nil {
		t.Fatalf("baseline advanced despite the newer server copy: %+v", got)
	}
	if got := e.remote.getArticle(id); got.ContentMarkdown != "応答の後に変わった本文" {
		t.Fatalf("remote copy lost: %+v", got)
	}
}

// F10 §4-4: 下書きに残った過去の公開日時は、提出の取り込みで公開サーバーの値（なし）に
// 置き換わる（R3・R4 の丸ごと反映。ナビゲーターの決定を固定する）。
func TestRemoteSubmitReplacesPastPublishDate(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	c := e.local.loggedIn(studentA)
	id := c.createArticle("公開日時つき下書き", "本文")
	// 置き換わりが版の検査（秒単位）に進むよう、作成時刻を少し前にずらす。
	past := time.Now().UTC().Add(-5 * time.Second)
	if _, err := e.local.db.Exec(`UPDATE articles SET updated_at = ?, created_at = ? WHERE id = ?`, past, past, id); err != nil {
		t.Fatal(err)
	}
	// 下書きに残った過去の公開日時。
	published := time.Date(2020, 5, 6, 12, 0, 0, 0, time.UTC)
	if _, err := e.local.db.Exec(`UPDATE articles SET published_at = ? WHERE id = ?`, published, id); err != nil {
		t.Fatal(err)
	}

	var out struct {
		Message  string `json:"message"`
		Replaced bool   `json:"replaced"`
	}
	expectStatus(t, c.postJSON("/admin/remote/articles/"+id+"/submit", nil, &out), http.StatusOK)
	if !out.Replaced {
		t.Fatalf("submit did not replace the PC copy: %+v", out)
	}
	got := e.local.mustGetArticle(id)
	if got.PublishedAt != nil {
		t.Fatalf("PC draft kept its past publish date: %+v", got.PublishedAt)
	}
	if got.Status != article.StatusReview {
		t.Fatalf("PC copy status = %q", got.Status)
	}
	if err := e.local.server.checkSynced(t.Context(), got); err != nil {
		t.Fatalf("submit left no baseline: %v", err)
	}
	if rg := e.remote.getArticle(id); rg.PublishedAt != nil {
		t.Fatalf("publish server kept the past publish date: %+v", rg.PublishedAt)
	}
}
