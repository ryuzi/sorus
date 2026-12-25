package server

import (
	"crypto/ed25519"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/backup"
)

// 公開サーバーを作り直した・別の公開サーバーへ移った・招待を入れ直したときに、この PC の記事が消えず、前の公開サーバーの同期の基準が
// 残らないこと（remote_site.go）。

// serverFront は、同じ URL のまま、うしろの公開サーバーを取り替えられる入口。
type serverFront struct {
	*httptest.Server
	behind atomic.Pointer[syncEnv]
}

func newServerFront(t *testing.T, e *syncEnv) *serverFront {
	t.Helper()
	f := &serverFront{}
	f.behind.Store(e)
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.behind.Load().server.echo.ServeHTTP(w, r)
	}))
	onCleanup(t, f.Close)
	return f
}

// connectTo は PC を、入口 url の公開サーバー e に、sub の新しい招待でつなぐ。
func connectTo(t *testing.T, pc *testEnv, url string, e *syncEnv, sub string) {
	t.Helper()
	cfg := remoteConfig{URL: url, SyncPath: e.server.cfg.SyncAPIPath, Token: e.token(sub, auth.RoleAdmin)}
	if err := pc.server.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
}

// baselines は、公開サーバーと最後にそろえた記録（同期の基準）のある記事の数。
func baselines(e *remoteEnv) int {
	return e.local.countRows(`SELECT COUNT(*) FROM articles WHERE remote_fingerprint != '' OR remote_updated_at IS NOT NULL OR remote_author_id != ''`)
}

// ownAndMirror は、この PC で書いて公開した記事（添付つき）と、ほかの執筆者の公開中の記事を受け取った写しを1件ずつ用意する。
func ownAndMirror(t *testing.T, e *remoteEnv, adm *client) (own, mirror string) {
	t.Helper()
	own = savePCArticle(t, e, adm, "", "この PC の記事", "own", "uncategorized", "publish")
	adm.mustAttach(own, "資料.pdf", pdfData)
	mirror = seedArticle(t, e.remote.db, article.Article{Title: "ほかの人の記事", Slug: "others", ContentMarkdown: "本文",
		Status: article.StatusPublished, AuthorID: studentB.ID})
	if res := syncPC(t, e); !slices.Equal(res.Received, []string{mirror}) {
		t.Fatalf("first sync = %+v, want %s received", res, mirror)
	}
	return own, mirror
}

func TestPCArticlesSurviveRebuiltServer(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"new invite at the same URL", "another URL", "same invite with an empty database"} {
		for _, upgraded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/upgraded PC=%t", how, upgraded), func(t *testing.T) {
				t.Parallel()
				e, adm := newCategoryEnv(t)
				front := newServerFront(t, e.remote)
				connectTo(t, e.local, front.URL, e.remote, "root")
				own, mirror := ownAndMirror(t, e, adm)
				if upgraded {
					forgetSiteID(t, e)
				}

				rebuilt := newSyncEnv(t)
				switch how {
				case "new invite at the same URL":
					front.behind.Store(rebuilt)
					connectTo(t, e.local, front.URL, rebuilt, "root")
				case "another URL":
					connectTo(t, e.local, rebuilt.srv.URL, rebuilt, "root")
				default:
					rebuilt = &syncEnv{testEnv: newTestEnv(t), priv: e.remote.priv}
					if err := rebuilt.server.RegisterSyncAPI(e.remote.priv.Public().(ed25519.PublicKey)); err != nil {
						t.Fatal(err)
					}
					front.behind.Store(rebuilt)
				}
				e.remote = rebuilt

				for range 2 { // 次の同期でも消えない。
					syncPC(t, e)
					for _, id := range []string{own, mirror} {
						if got := e.local.mustGetArticle(id); got.Status != article.StatusPublished {
							t.Fatalf("article %s has status %s after connecting to the rebuilt server", id, got.Status)
						}
					}
					if n := e.local.countRows(`SELECT COUNT(*) FROM attachments WHERE article_id = ?`, own); n != 1 {
						t.Fatalf("the article has %d attachments, want 1", n)
					}
					if n := baselines(e); n != 0 {
						t.Fatalf("%d articles keep the record of the previous server", n)
					}
				}
			})
		}
	}
}

// 設定の取り込みが記事の同期より先に、作り直した公開サーバーだと気づいても、前の公開サーバーの記録で PC の設定やカテゴリを変えず、記事の
// 同期の基準も戻す。PC の設定・カテゴリは、新しい公開サーバーへ未反映になる。
func TestSettingsPullNoticesRebuiltServer(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	createCategoryOnPC(t, adm, categoryValues("お知らせ", "news", "新着情報"))
	pushToServer(t, adm)
	own, mirror := ownAndMirror(t, e, adm)
	expectDirty(t, e, "")

	e.remote = newSyncEnv(t)
	connectTo(t, e.local, e.remote.srv.URL, e.remote, "root")
	if err := e.local.server.SyncSettingsFromRemote(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := baselines(e); n != 0 {
		t.Errorf("%d articles keep the record of the previous server", n)
	}
	expectCategories(t, e.local.db, categoryLine("news", "お知らせ", "新着情報", "", ""))
	expectDirty(t, e, "category")
	syncPC(t, e)
	for _, id := range []string{own, mirror} {
		if got := e.local.mustGetArticle(id); got.Status != article.StatusPublished {
			t.Errorf("article %s has status %s", id, got.Status)
		}
	}
}

// 同じ公開サーバーのままなら、招待を入れ直しても、DB ごと別の URL へ移しても、前の版から上げた直後（覚えた ID が無い）でも、同期の基準は
// 変わらない。送っていない変更もそのまま残る。
func TestSameServerKeepsBaselines(t *testing.T) {
	t.Parallel()
	for how, change := range map[string]func(t *testing.T, e *remoteEnv){
		"renewed invite": func(t *testing.T, e *remoteEnv) { connectTo(t, e.local, e.remote.srv.URL, e.remote, "renewed") },
		"moved with its database": func(t *testing.T, e *remoteEnv) {
			connectTo(t, e.local, newServerFront(t, e.remote).URL, e.remote, "root")
		},
		"upgraded PC":              forgetSiteID,
		"disconnected in between":  func(t *testing.T, e *remoteEnv) { reconnect(t, e, "root") },
		"upgraded, then reconnect": func(t *testing.T, e *remoteEnv) { forgetSiteID(t, e); reconnect(t, e, "renewed") },
	} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			e, adm := newCategoryEnv(t)
			ownAndMirror(t, e, adm)
			edited := savePCArticle(t, e, adm, "", "直す記事", "edited", "uncategorized", "publish")
			a := e.local.mustGetArticle(edited)
			a.ContentMarkdown = "まだ送っていない本文"
			if err := e.local.server.articles.Save(a); err != nil {
				t.Fatal(err)
			}
			receipts := func() (out []string) {
				t.Helper()
				if err := e.local.db.Select(&out, `SELECT id || ' ' || remote_fingerprint || ' ' || content_markdown FROM articles ORDER BY id`); err != nil {
					t.Fatal(err)
				}
				return out
			}
			before := receipts()

			change(t, e)
			res := syncPC(t, e)
			if len(res.Received) != 0 || !slices.Equal(before, receipts()) {
				t.Errorf("sync = %+v, articles\n%s\nwant\n%s", res, strings.Join(receipts(), "\n"), strings.Join(before, "\n"))
			}
			if got, want := e.local.server.getSetting(remoteSettingSiteID, ""), e.remote.setting(settingSiteID); got == "" || got != want {
				t.Errorf("remembered server = %q, want %q", got, want)
			}
		})
	}
}

// 招待を入れ直した後に、ほかの人が公開サーバーで取り下げても、この PC で書いた記事は残る。ほかの人の記事の写しは今までどおり片付け、
// 公開し直されたら受け取る。
func TestOwnArticleSurvivesWithdrawalAfterNewInvite(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"draft", "trash", "purge"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			e, adm := newCategoryEnv(t)
			own, mirror := ownAndMirror(t, e, adm)
			connectTo(t, e.local, e.remote.srv.URL, e.remote, "renewed")
			syncPC(t, e)
			for _, id := range []string{own, mirror} {
				switch how {
				case "draft":
					a := e.remote.getArticle(id)
					a.Status = article.StatusDraft
					if err := e.remote.server.articles.Save(a); err != nil {
						t.Fatal(err)
					}
				case "trash":
					if err := e.remote.server.articles.SoftDelete(id); err != nil {
						t.Fatal(err)
					}
				default:
					if _, err := e.remote.db.Exec(`DELETE FROM articles WHERE id = ?`, id); err != nil {
						t.Fatal(err)
					}
				}
			}
			for range 2 {
				syncPC(t, e)
				if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, own); n != 1 {
					t.Fatal("the background sync deleted an article written on this PC")
				}
				if n := e.local.countRows(`SELECT COUNT(*) FROM attachments WHERE article_id = ?`, own); n != 1 {
					t.Fatalf("the article has %d attachments, want 1", n)
				}
				if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, mirror); n != 0 {
					t.Fatal("the withdrawn article of another writer is still on this PC")
				}
			}
			if how == "purge" {
				return
			}
			a := e.remote.getArticle(mirror)
			a.Status = article.StatusPublished
			if err := e.remote.server.articles.Save(a); err != nil {
				t.Fatal(err)
			}
			if res := syncPC(t, e); !slices.Equal(res.Received, []string{mirror}) {
				t.Errorf("sync after republication = %+v, want %s received", res, mirror)
			}
		})
	}
}

// 公開サーバーの固有の ID は、公開一覧と設定の状態に入り、起動し直しても変わらない。同期する設定・画面に出す設定には混ざらない。
func TestSiteIDIsStableAndNotASetting(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t)
	tok := e.configure("root", auth.RoleAdmin)
	id := e.remote.setting(settingSiteID)
	if len(id) != 32 {
		t.Fatalf("site ID = %q", id)
	}
	cfg := e.local.server.loadRemoteConfig()
	_, state, err := e.local.server.listRemotePublished(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	state2, err := e.remote.server.readSiteState(t.Context(), e.remote.claimsOf(tok), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*SyncSiteState{state, state2} {
		if s.SiteID != id {
			t.Errorf("state has the site ID %q, want %q", s.SiteID, id)
		}
		if _, ok := s.Settings[settingSiteID]; ok {
			t.Error("the site ID is one of the synced settings")
		}
	}
	restarted := newTestServer(t, Config{DB: e.remote.db})
	if got := restarted.getSetting(settingSiteID, ""); got != id {
		t.Errorf("site ID after a restart = %q, want %q", got, id)
	}
	// PC は自分の ID を、公開サーバーの ID にしない。
	syncPC(t, e)
	if got := e.local.server.getSetting(settingSiteID, ""); got == id {
		t.Error("the PC took the server's site ID as its own")
	}
}

// 公開一覧に出ない予約中の記事しか届けていない PC は、公開サーバーの ID を覚えていなくても、同じ公開サーバーを別のものと取り違えない
// （届いている予約を、届いていないことにしない）。
func TestScheduledArticlesDoNotLookLikeAnotherServer(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "desk", auth.RoleEditor)
	at := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
	newLivePairWith(t, e, article.Article{ID: "scheduled", Title: "予約", Slug: "scheduled", ContentMarkdown: "本文", AuthorID: chief.ID,
		Status: article.StatusPublished, PublishedAt: &at})
	seedArticle(t, e.remote.db, article.Article{Title: "ほかの人の記事", Slug: "other", ContentMarkdown: "本文", Status: article.StatusPublished})
	want := e.local.mustGetArticle("scheduled").RemoteFingerprint
	syncPC(t, e)
	if got := e.local.mustGetArticle("scheduled").RemoteFingerprint; got != want {
		t.Errorf("baseline after the first sync = %q, want %q", got, want)
	}
}

// forgetSiteID は、公開サーバーの ID を覚える前の版（v0.27.0）から上げた直後の PC にする。
func forgetSiteID(t *testing.T, e *remoteEnv) {
	t.Helper()
	if _, err := e.local.db.Exec(`DELETE FROM settings WHERE key IN (?, ?)`, remoteSettingSiteID, remoteSettingAlignedWith); err != nil {
		t.Fatal(err)
	}
}

// reconnect は、接続をやめてから、同じ公開サーバーに sub の招待でつなぎ直す。
func reconnect(t *testing.T, e *remoteEnv, sub string) {
	t.Helper()
	if err := e.local.server.saveRemoteConfig(remoteConfig{}); err != nil {
		t.Fatal(err)
	}
	connectTo(t, e.local, e.remote.srv.URL, e.remote, sub)
}

// ほかの人の記事を受け取った写しでも、この PC で直して送ったものと、別の公開サーバーへ送り直したものは、この PC の記事として扱う。
// 公開サーバーで取り下げられても、裏の同期は消さない。
func TestSentCopyOfAnotherWriterIsKept(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"edited and sent", "sent to another server"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			e, adm := newCategoryEnv(t)
			_, mirror := ownAndMirror(t, e, adm)
			if how == "edited and sent" {
				savePCArticle(t, e, adm, mirror, "この PC で直した記事", "others", "uncategorized", "publish")
				expectStatus(t, adm.postAPI("/admin/articles/"+mirror+"/unlock", "", nil), http.StatusNoContent)
			} else {
				e.remote = newSyncEnv(t)
				connectTo(t, e.local, e.remote.srv.URL, e.remote, "root")
				syncPC(t, e)
				if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE remote_mirror = 1`); n != 0 {
					t.Errorf("%d articles are still copies of the previous server", n)
				}
				if _, err := e.local.server.sendTrackedRemoteArticle(t.Context(), e.local.server.loadRemoteConfig(), e.local.mustGetArticle(mirror), remoteSendOptions{}, t.Logf); err != nil {
					t.Fatal(err)
				}
				// 記事を引き継いだ人の記事になった（執筆者の ID は、この PC の招待のものではない）。
				if _, err := e.remote.db.Exec(`UPDATE articles SET author_id = ? WHERE id = ?`, studentB.ID, mirror); err != nil {
					t.Fatal(err)
				}
			}
			syncPC(t, e)
			if _, err := e.remote.db.Exec(`DELETE FROM articles WHERE id = ?`, mirror); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				syncPC(t, e)
				if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, mirror); n != 1 {
					t.Fatal("the background sync deleted an article this PC sent")
				}
			}
		})
	}
}

// 同じ URL で公開サーバーを作り直したとき、どの経路でつなぎ直しても、次に開いた画面が、届いていない記事を数える（前の公開サーバーの
// 記録で「届いている」と言わない）。ボタン1つで届く。
func TestReconnectedPageCountsArticlesMissingFromRebuiltServer(t *testing.T) {
	t.Parallel()
	for _, route := range []string{"invite code", "advanced settings", "advanced settings with another path", "restored backup", "backup restored while stopped"} {
		t.Run(route, func(t *testing.T) {
			t.Parallel()
			e, adm := newCategoryEnv(t)
			front := newServerFront(t, e.remote)
			connectTo(t, e.local, front.URL, e.remote, "root")
			id := savePCArticle(t, e, adm, "", "前の公開サーバーに届いた記事", "sent-before", "uncategorized", "publish")
			syncPC(t, e)
			expectUnsent(t, "before", adm, 0)
			file := adm.downloadBackup()

			rebuilt := newSyncEnv(t)
			if route == "restored backup" || route == "backup restored while stopped" { // 前の招待が、作り直した公開サーバーでも使える。
				rebuilt = &syncEnv{testEnv: newTestEnv(t), priv: e.remote.priv}
				if err := rebuilt.server.RegisterSyncAPI(e.remote.priv.Public().(ed25519.PublicKey)); err != nil {
					t.Fatal(err)
				}
			}
			front.behind.Store(rebuilt)
			e.remote = rebuilt
			syncURL := front.URL + rebuilt.server.cfg.SyncAPIPath
			var page string
			switch route {
			case "invite code":
				code, err := EncodeInviteCode(syncURL, rebuilt.token("root", auth.RoleAdmin))
				if err != nil {
					t.Fatal(err)
				}
				page = savedPage(t, adm, adm.postForm("/admin/settings/remote/join", url.Values{"invite_code": {code}}))
			case "advanced settings":
				page = savedPage(t, adm, adm.postForm("/admin/settings/remote", url.Values{"remote_url": {syncURL}, "remote_token": {rebuilt.token("root", auth.RoleAdmin)}}))
			case "advanced settings with another path":
				cfg := e.local.server.loadRemoteConfig()
				cfg.Token, cfg.SyncPath = rebuilt.token("root", auth.RoleAdmin), "/api/old-path"
				if err := e.local.server.saveRemoteConfig(cfg); err != nil {
					t.Fatal(err)
				}
				page = savedPage(t, adm, adm.postForm("/admin/settings/remote", url.Values{"remote_url": {syncURL}}))
			case "restored backup":
				expectStatus(t, adm.postRestore(readFile(t, file)), http.StatusOK)
				adm = e.local.loggedIn(admin)
				page = adm.get("/admin").Body
			case "backup restored while stopped":
				restored := newTestEnv(t)
				if err := backup.RestoreLiveWith(restored.db, file, backup.RestoreTargets{UploadDir: restored.uploadDir, AttachmentDir: restored.attachmentDir}); err != nil {
					t.Fatal(err)
				}
				e.local = restored
				adm = restored.loggedIn(admin)
				page = adm.get("/admin").Body
			}
			if !bannerShown(page) || !strings.Contains(page, "記事・固定ページ 1 件が未反映") {
				t.Errorf("the first page after reconnecting does not count the article that is missing from the rebuilt server")
			}
			expectUnsent(t, "next page", adm, 1)
			sendUnsent(t, adm)
			expectOnServer(t, e, article.StatusPublished, id)
			expectUnsent(t, "sent", adm, 0)
		})
	}
}

// 接続を替えた直後、公開サーバーを確かめ終える前に公開した記事は、届いた記録が前の公開サーバーの記録といっしょに消えても、失われない。次の
// 同期で同じ内容と分かれば届いたものとし、その間に直していれば、この PC の内容を残して、どちらにするかを尋ねる。
func TestSendBeforeServerIsConfirmedLosesNothing(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	savePCArticle(t, e, adm, "", "前の公開サーバーに届いた記事", "sent-before", "uncategorized", "publish")
	syncPC(t, e)
	e.remote = newSyncEnv(t)
	gate := useRemoteGate(e, "root", auth.RoleAdmin)
	checking, release := holdRequests(gate, func(_, action string) bool { return action == SyncActionFetchSettings })
	e.local.server.startSettingsPull()
	awaitRequests(t, checking, 1)

	same := savePCArticle(t, e, adm, "", "つなぎ直した直後の記事", "right-after", "uncategorized", "publish")
	edited := savePCArticle(t, e, adm, "", "続けて直した記事", "edited-after", "uncategorized", "publish")
	expectOnServer(t, e, article.StatusPublished, same, edited)
	const mine = "送った後に直した本文"
	a := e.local.mustGetArticle(edited)
	a.ContentMarkdown = mine
	if err := e.local.server.articles.Save(a); err != nil {
		t.Fatal(err)
	}
	release()
	waitMedia(t, e)
	syncPC(t, e)
	expectInSync(t, e, same)
	expectUnsent(t, "the edited article and the article of the previous server", adm, 2)
	expectStatus(t, pressPushButton(t, adm), http.StatusOK)
	waitSending(t, adm)
	if got := e.local.mustGetArticle(edited).ContentMarkdown; got != mine {
		t.Errorf("the edited text on the PC = %q", got)
	}
	if item := e.local.server.remoteDirtyArticles()[edited]; !item.Conflict() {
		t.Errorf("record of the edited article = %+v, want to ask which text to keep", item)
	}
}

// 起動した直後に公開サーバーへつながらなくても、前に確かめた接続なら、届いていない記事を数える。確かめる前の接続では、数えない。
func TestOfflineStartCountsAgainstConfirmedServer(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t)
	gate := useRemoteGate(e, "root", auth.RoleAdmin)
	syncPC(t, e)
	publishedArticle(t, e.local, "まだ送っていない記事", "waiting")
	gate.down.Store(true)
	expectUnsent(t, "confirmed", e.local.loggedIn(admin), 1)
	e.local.server.remoteSync.forgetPulls() // 起動し直した後と同じく、メモリの記録は無い。
	expectUnsent(t, "started offline", e.local.loggedIn(admin), 1)
	cfg := e.local.server.loadRemoteConfig()
	cfg.Token = e.remote.token("renewed", auth.RoleAdmin)
	if err := e.local.server.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	expectUnsent(t, "reconnected offline", e.local.loggedIn(admin), 0)
	gate.down.Store(false)
	syncPC(t, e)
	expectUnsent(t, "confirmed again", e.local.loggedIn(admin), 1)
}
