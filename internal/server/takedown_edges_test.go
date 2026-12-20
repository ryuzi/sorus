package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// 公開をやめる（takeDown）の境目（docs/specs/article-lifecycle-ux.md §3.6）。公開先を先に変え、公開先で取り下げられなかったら
// PC の記事も変えない。どの公開先を変えるかは、記事を公開するときと同じく「いま使う公開方式」で決める。

// publishForTakeDown は公開サーバー方式で記事を公開し、両方で公開中になったことを確かめて ID を返す。
func publishForTakeDown(t *testing.T, env *remoteEnv, ed *client, slug string) string {
	t.Helper()
	loc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("取り下げの確認", slug, "publish")), "/admin/articles/")
	expectFlash(t, loc, "remote_published")
	id := editPathPattern.FindStringSubmatch(loc)[1]
	if a := env.remote.mustGetArticle(id); a.Status != article.StatusPublished {
		t.Fatalf("remote status after publish = %q", a.Status)
	}
	return id
}

// takeDownVia は「公開をやめる（下書きに戻す）」（action=draft）か「ゴミ箱へ」（delete）で記事 id を取り下げる。
func takeDownVia(ed *client, action, id, slug string) *response {
	if action == "delete" {
		return ed.postForm("/admin/articles/"+id+"/delete", nil)
	}
	return ed.postForm("/admin/articles/"+id, articleFormFor("取り下げの確認", slug, "draft"))
}

// expectStillPublished は PC と公開サーバーの記事が、どちらも取り下げる前のまま公開中であることを確かめる。
func expectStillPublished(t *testing.T, env *remoteEnv, id string, local, remote *article.Article) {
	t.Helper()
	if a := env.local.mustGetArticle(id); a.Status != article.StatusPublished || a.Version != local.Version {
		t.Errorf("local article changed: status=%s version=%d, want published version=%d", a.Status, a.Version, local.Version)
	}
	if a := env.remote.mustGetArticle(id); a.Status != article.StatusPublished || a.Version != remote.Version {
		t.Errorf("remote article changed: status=%s version=%d, want published version=%d", a.Status, a.Version, remote.Version)
	}
}

func TestTakeDownRetryDeleteUsesOriginalBaseline(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "管理者", auth.RoleAdmin)
	ed := e.local.loggedIn(admin)
	fail, _ := remoteArticleFailureProxy(t, e, SyncActionDeleteArticle, http.StatusServiceUnavailable, "")
	id := publishForTakeDown(t, e, ed, "delete-baseline")
	local := e.local.mustGetArticle(id)
	fail.Store(true)
	expectStatus(t, ed.postForm("/admin/articles/"+id+"/delete", nil), http.StatusBadGateway)
	item := e.local.server.remoteDirtyArticles()[id]
	if !equalSyncDate(item.Base, local.RemoteUpdatedAt) || item.Fingerprint != local.RemoteFingerprint {
		t.Errorf("pending take-down lost its baseline: %+v", item)
	}
	// 更新された写しの受領だけが先に記録されても、削除時に見た版は変わらない。
	at := bumpRemote(t, e, id, "別端末の題", "別端末の本文")
	p, err := storedSyncArticle(t.Context(), e.remote.db, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.local.db.Exec("UPDATE articles SET remote_updated_at = ?, remote_fingerprint = ? WHERE id = ?", at, p.fingerprint(), id); err != nil {
		t.Fatal(err)
	}
	fail.Store(false)
	remote := e.remote.getArticle(id)
	expectStatus(t, ed.postJSON("/admin/remote/settings/push", nil, nil), http.StatusOK)
	expectStillPublished(t, e, id, local, remote)
	if !e.local.server.remoteDirtyArticles()[id].Conflict() {
		t.Error("missing conflict for the original take-down")
	}
}

// 同期 API のパス違い・公開サーバーの設定違いの 404 は「記事が無い（取り下げ済み）」ではない。PC も公開サーバーも公開中のまま止め、
// 理由（同期 API が見つからない）を知らせる。
func TestRemoteTakeDownStopsOnUnrelated404(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"draft", "delete"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			env := newRemoteEnv(t)
			env.configure("editor", auth.RoleEditor)
			ed := env.local.loggedIn(chief)
			slug := "takedown-404-" + action
			id := publishForTakeDown(t, env, ed, slug)
			local, remote := env.local.mustGetArticle(id), env.remote.mustGetArticle(id)
			cfg := env.local.server.loadRemoteConfig()
			cfg.SyncPath = "/api/sync-0123456789abcdef0123456789abcdef"
			if err := env.local.server.saveRemoteConfig(cfg); err != nil {
				t.Fatal(err)
			}
			res := takeDownVia(ed, action, id, slug)
			expectStatus(t, res, http.StatusBadGateway)
			expectContains(t, res.Body, "公開サーバーで公開をやめられなかったため、記事は公開中のままです。", "公開サーバーで同期 API が見つかりません")
			expectStillPublished(t, env, id, local, remote)
		})
	}
}

// 取り下げの 200 の応答でも、この記事が下書きになった（ゴミ箱へ移すときはゴミ箱に入った）と書かれていなければ取り下げたとみなさない
// （空の {}・別の記事の応答・取り下げていない応答・別の操作の応答）。PC も公開サーバーも公開中のまま止め、応答を読み取れなかったことを知らせる。
func TestRemoteTakeDownRejectsMismatched200(t *testing.T) {
	t.Parallel()
	const otherID = "0123456789abcdef0123456789abcdef"
	// 公開をやめる（draft）ときは unpublish_article、ゴミ箱へ移す（delete）ときは delete_article の応答を差し替える。
	syncActions := map[string]string{"draft": SyncActionUnpublishArticle, "delete": SyncActionDeleteArticle}
	responses := map[string]map[string]func(id string) string{
		"empty json": {
			"draft":  func(string) string { return `{}` },
			"delete": func(string) string { return `{}` },
		},
		"other article": {
			"draft": func(string) string {
				return `{"action":"unpublish_article","article":{"id":"` + otherID + `","status":"draft","updated_at":"2026-01-02T03:04:05Z"},"fingerprint":"x"}`
			},
			"delete": func(string) string {
				return `{"action":"delete_article","article_id":"` + otherID + `","changed":true,"status":"deleted"}`
			},
		},
		"not taken down": {
			"draft": func(id string) string {
				return `{"action":"unpublish_article","article":{"id":"` + id + `","status":"published","updated_at":"2026-01-02T03:04:05Z"},"fingerprint":"x"}`
			},
			"delete": func(id string) string {
				return `{"action":"delete_article","article_id":"` + id + `","changed":false,"status":"published"}`
			},
		},
		"other action": {
			"draft": func(id string) string {
				return `{"action":"publish_article","article":{"id":"` + id + `","status":"draft","updated_at":"2026-01-02T03:04:05Z"},"fingerprint":"x"}`
			},
			"delete": func(id string) string {
				return `{"action":"restore_article","article_id":"` + id + `","changed":true,"status":"deleted"}`
			},
		},
	}
	for name, bodies := range responses {
		for _, action := range []string{"draft", "delete"} {
			body := bodies[action]
			t.Run(name+"/"+action, func(t *testing.T) {
				t.Parallel()
				env := newRemoteEnv(t)
				env.configure("editor", auth.RoleEditor)
				ed := env.local.loggedIn(chief)
				slug := "takedown-200-" + action
				id := publishForTakeDown(t, env, ed, slug)
				local, remote := env.local.mustGetArticle(id), env.remote.mustGetArticle(id)
				// 取り下げの要求にだけ、公開サーバーに届けずに 200 と body を返す中継。ほかの要求は公開サーバーへ渡す。
				var answered atomic.Int32
				proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					req, _ := io.ReadAll(r.Body)
					if bytes.Contains(req, []byte(`"action":"`+syncActions[action]+`"`)) {
						answered.Add(1)
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(body(id)))
						return
					}
					r.Body = io.NopCloser(bytes.NewReader(req))
					env.remote.server.Handler().ServeHTTP(w, r)
				}))
				onCleanup(t, proxy.Close)
				cfg := env.local.server.loadRemoteConfig()
				cfg.URL = proxy.URL
				if err := env.local.server.saveRemoteConfig(cfg); err != nil {
					t.Fatal(err)
				}
				res := takeDownVia(ed, action, id, slug)
				if answered.Load() == 0 {
					t.Fatal("the take-down request did not reach the publish server")
				}
				expectStatus(t, res, http.StatusBadGateway)
				expectContains(t, res.Body, "公開サーバーで公開をやめられなかったため、記事は公開中のままです。", "公開サーバーの応答を読み取れませんでした")
				expectStillPublished(t, env, id, local, remote)
				if a := env.local.mustGetArticle(id); !sameTimePtr(a.RemoteUpdatedAt, local.RemoteUpdatedAt) || a.RemoteFingerprint != local.RemoteFingerprint {
					t.Errorf("baseline moved by a mismatched response: %v %q, want %v %q", a.RemoteUpdatedAt, a.RemoteFingerprint, local.RemoteUpdatedAt, local.RemoteFingerprint)
				}
			})
		}
	}
}

// 公開サーバーにこの記事が無いことは、同期 API の応答の code（SyncArticleNotFoundCode）で伝える。パスの違う 404 には付かない。
func TestSyncArticleNotFoundCode(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	tok := env.token("editor", auth.RoleEditor)
	for _, action := range []string{SyncActionUnpublishArticle, SyncActionPullArticle, SyncActionFetchProposal} {
		res := env.call(tok, SyncRequest{Action: action, ArticleID: "0123456789abcdef0123456789abcdef"})
		if res.Code != http.StatusNotFound {
			t.Fatalf("%s of a missing article: %d %s", action, res.Code, res.Body)
		}
		var body struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil || body.Code != "article_not_found" {
			t.Errorf("%s of a missing article: code = %q (%v), want article_not_found", action, body.Code, err)
		}
	}
	res := env.callPath("/api/sync-0123456789abcdef0123456789abcdef", "Bearer "+tok, "application/json", []byte(`{"action":"unpublish_article","article_id":"x"}`))
	if res.Code != http.StatusNotFound || remoteErrorCode(res.Body.Bytes()) == "article_not_found" {
		t.Fatalf("wrong sync path: %d %s, want a 404 without article_not_found", res.Code, res.Body)
	}
}

// 公開サーバー方式のまま招待の期限が切れたときは、公開サーバーで取り下げられない。PC だけを下書き・ゴミ箱にせず、
// 招待を新しくするよう知らせる。
func TestRemoteTakeDownStopsWhenInviteExpired(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"draft", "delete"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			env := newRemoteEnv(t)
			env.configure("editor", auth.RoleEditor)
			ed := env.local.loggedIn(chief)
			slug := "takedown-expired-" + action
			id := publishForTakeDown(t, env, ed, slug)
			local, remote := env.local.mustGetArticle(id), env.remote.mustGetArticle(id)
			// 保存した招待（1時間）が切れた後の PC。公開サーバー側は今の時刻のまま（要求が届けば受け付ける）。
			env.local.setClockFunc(func() time.Time { return time.Now().Add(2 * time.Hour) })
			if got := env.local.server.activePublishMethod(); got != publishMethodRemote {
				t.Fatalf("active publish method = %q, want remote", got)
			}
			res := takeDownVia(ed, action, id, slug)
			expectStatus(t, res, http.StatusBadGateway)
			expectContains(t, res.Body, "公開サーバーで公開をやめられなかったため、記事は公開中のままです。", "招待の有効期限が切れています")
			expectStillPublished(t, env, id, local, remote)
		})
	}
}

// 執筆者の招待では、この PC から公開サーバーへ公開しない（公開はこの PC の中だけ）。公開をやめるのも PC の中だけにする。
func TestTakeDownWithWriterInviteStaysLocal(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("writer", auth.RoleWriter)
	ed := env.local.loggedIn(chief)
	loc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("この PC だけの公開", "takedown-writer", "publish")), "/admin/articles/")
	id := editPathPattern.FindStringSubmatch(loc)[1]
	loc = expectRedirect(t, ed.postForm("/admin/articles/"+id, articleFormFor("この PC だけの公開", "takedown-writer", "draft")), "/admin/articles/"+id+"/edit")
	expectFlash(t, loc, "unpublished")
	if a := env.local.mustGetArticle(id); a.Status != article.StatusDraft {
		t.Fatalf("local status = %q, want draft", a.Status)
	}
}

// 両方の公開先を設定し、静的サイトを使っているときは、待機中の公開サーバーに触れない。取り下げたあとは、公開したときと同じく
// 静的サイトへの反映を知らせる（自動反映がオフなら「サイトに反映」を案内する）。
func TestTakeDownFollowsActivePublishMethod(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"draft", "delete"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			env := newRemoteEnv(t)
			env.configure("editor", auth.RoleEditor)
			ed := env.local.loggedIn(chief)
			slug := "takedown-standby-" + action
			id := publishForTakeDown(t, env, ed, slug)
			remote := env.remote.mustGetArticle(id)
			expectRedirect(t, env.local.loggedIn(admin).postForm("/admin/publish", url.Values{"kind": {"folder"},
				"folder_path": {t.TempDir() + "/site-export"}, "folder_site_url": {testBaseURL}}), "/admin/publish?view=static&flash=publish_saved")
			for key, value := range map[string]string{publishSettingAutoReflect: "0", settingPublishActiveMethod: publishMethodStatic} {
				if err := upsertSetting(env.local.db, key, value); err != nil {
					t.Fatal(err)
				}
			}
			loc := expectRedirect(t, takeDownVia(ed, action, id, slug), "/admin/articles")
			expectFlash(t, loc, "unpublished_manual")
			want := article.StatusDraft
			if action == "delete" {
				want = article.StatusDeleted
			}
			if a := env.local.mustGetArticle(id); a.Status != want {
				t.Errorf("local status = %q, want %q", a.Status, want)
			}
			if a := env.remote.mustGetArticle(id); a.Status != article.StatusPublished || a.Version != remote.Version {
				t.Errorf("standby publish server changed: status=%s version=%d, want published version=%d", a.Status, a.Version, remote.Version)
			}
		})
	}
}

// 自分で取り下げたあとは、公開サーバーの応答（取り下げた後の更新日時と印）を次の照合の基準にする。直後に直して公開し直しても
// 食い違いにならない。ほかの人がその後に公開サーバーで記事を変えたときは、今までどおり食い違いとして上書きしない。
func TestRemoteRepublishAfterTakeDown(t *testing.T) {
	t.Parallel()
	for _, changedByOthers := range []bool{false, true} {
		name := "own take-down"
		if changedByOthers {
			name = "changed by someone else"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newRemoteEnv(t)
			env.configure("editor", auth.RoleEditor)
			ed := env.local.loggedIn(chief)
			slug := "takedown-republish"
			id := publishForTakeDown(t, env, ed, slug)
			loc := expectRedirect(t, takeDownVia(ed, "draft", id, slug), "/admin/articles/"+id+"/edit")
			expectFlash(t, loc, "remote_unpublished")
			local, remote := env.local.mustGetArticle(id), env.remote.mustGetArticle(id)
			if remote.Status != article.StatusDraft {
				t.Fatalf("remote status after take-down = %q", remote.Status)
			}
			if local.RemoteUpdatedAt == nil || !local.RemoteUpdatedAt.Equal(remote.UpdatedAt) {
				t.Fatalf("baseline after take-down = %v, want the publish server's %v", local.RemoteUpdatedAt, remote.UpdatedAt)
			}
			if changedByOthers {
				if _, err := env.remote.db.Exec(`UPDATE articles SET title = ?, updated_at = ?, version = version + 1 WHERE id = ?`,
					"ほかの人が直した題", remote.UpdatedAt.Add(time.Second), id); err != nil {
					t.Fatal(err)
				}
			}
			form := articleFormFor("取り下げの確認", slug, "publish")
			form.Set("content_markdown", "直してから公開し直す本文")
			loc = expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit")
			got := env.remote.mustGetArticle(id)
			if changedByOthers {
				expectFlash(t, loc, flashRemotePublishConflict)
				if got.Status != article.StatusDraft || got.Title != "ほかの人が直した題" {
					t.Fatalf("publish server overwritten after someone else's change: status=%s title=%q", got.Status, got.Title)
				}
				return
			}
			expectFlash(t, loc, "remote_published")
			if got.Status != article.StatusPublished || got.ContentMarkdown != "直してから公開し直す本文" {
				t.Fatalf("publish server after republish: status=%s content=%q", got.Status, got.ContentMarkdown)
			}
		})
	}
}
