package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/mcp"
)

// 公開サーバーの応答を待っている間・応答を書き込んでいる間に接続を変えたら、前の公開サーバーの応答からは何も取り込まず、何も記録しない
// （whileConnected・whileSameServer）。設定・カテゴリ・反映の応答は TestAnswerOfPreviousServerIsNotRecorded で確かめる。

// pcArticles は PC の記事の内容と同期の記録を、1件1行で返す。
func pcArticles(t *testing.T, e *remoteEnv) []string {
	t.Helper()
	var rows []struct {
		Slug        string `db:"slug"`
		Title       string `db:"title"`
		Version     int    `db:"version"`
		Author      string `db:"remote_author_id"`
		Fingerprint string `db:"remote_fingerprint"`
		UpdatedAt   string `db:"updated"`
	}
	if err := e.local.db.Select(&rows, `SELECT slug, title, version, remote_author_id, remote_fingerprint,
		COALESCE(CAST(remote_updated_at AS TEXT), '') AS updated FROM articles ORDER BY slug`); err != nil {
		t.Fatal(err)
	}
	lines := make([]string, len(rows))
	for i, r := range rows {
		lines[i] = fmt.Sprintf("%s %s v%d %s %s %s", r.Slug, r.Title, r.Version, r.Author, r.Fingerprint, r.UpdatedAt)
	}
	return lines
}

// changeConnectionOn は、公開サーバー e.remote の action の応答がこの PC に届く直前に1度だけ、PC の接続を change の結果に変える。
func changeConnectionOn(t *testing.T, e *remoteEnv, action string, change func(remoteConfig) remoteConfig) {
	t.Helper()
	changed := false
	remoteAnswerProxy(t, e, action, func() {
		if changed {
			return
		}
		changed = true
		if err := e.local.server.saveRemoteConfig(change(e.local.server.loadRemoteConfig())); err != nil {
			t.Error(err)
		}
	})
	onCleanup(t, func() {
		if !changed {
			t.Errorf("no %s request", action)
		}
	})
}

func toOtherServer(t *testing.T) func(remoteConfig) remoteConfig {
	t.Helper()
	next := newSyncEnv(t)
	cfg := remoteConfig{URL: next.srv.URL, SyncPath: next.server.cfg.SyncAPIPath, Token: next.token("yamada", auth.RoleEditor)}
	return func(remoteConfig) remoteConfig { return cfg }
}

func TestArticleListOfPreviousServerIsNotUsed(t *testing.T) {
	t.Parallel()
	otherInvitation := func(e *remoteEnv) func(remoteConfig) remoteConfig {
		token := e.remote.token("suzuki", auth.RoleWriter)
		return func(cfg remoteConfig) remoteConfig { cfg.Token = token; return cfg }
	}
	// afterWrite は、PC の表 table への最初の書き込みと同時に接続先を変える（応答の書き込みの途中で変わったことにする）。
	afterWrite := func(table string) func(*testing.T, *remoteEnv) {
		return func(t *testing.T, e *remoteEnv) {
			t.Helper()
			next := toOtherServer(t)(remoteConfig{})
			if _, err := e.local.db.Exec(`CREATE TRIGGER connection_changed AFTER ` + table + `
				BEGIN UPDATE settings SET value = '` + next.URL + `' WHERE key = '` + remoteSettingURL + `'; END`); err != nil {
				t.Fatal(err)
			}
		}
	}
	during := func(action string) func(*testing.T, *remoteEnv) {
		return func(t *testing.T, e *remoteEnv) { changeConnectionOn(t, e, action, toOtherServer(t)) }
	}
	for name, tc := range map[string]struct {
		change func(t *testing.T, e *remoteEnv)
		// nothingWithdrawn なら、公開サーバーで取り下げた記事は無い。
		nothingWithdrawn bool
		// tidied は、接続が変わる前に、取り下げた記事の片づけと執筆者の記録を終えていたか。received は、記事を1件受け取り終えていたか。
		tidied, received bool
	}{
		"while listing":                        {change: during(SyncActionFetchPublished)},
		"while listing with nothing withdrawn": {change: during(SyncActionFetchPublished), nothingWithdrawn: true},
		"other invitation while listing": {change: func(t *testing.T, e *remoteEnv) {
			changeConnectionOn(t, e, SyncActionFetchPublished, otherInvitation(e))
		}},
		"while checking a withdrawn article": {change: during(SyncActionPullArticle)},
		"after aligning the settings":        {change: afterWrite(`INSERT ON remote_settings`), tidied: true},
		"after the first article":            {change: afterWrite(`UPDATE OF title ON articles`), tidied: true, received: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newPCUXEnv(t, "yamada", auth.RoleEditor)
			s, user := e.local.server, authUser(chief)
			seed := func(slug string) string {
				return seedArticle(t, e.remote.db, article.Article{Title: slug, Slug: slug, ContentMarkdown: "公開記事の本文",
					Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: studentB.ID})
			}
			withdrawn, moved := seed("withdrawn"), seed("moved")
			revised := []string{seed("first"), seed("second")}
			if res, err := s.SyncPublishedFromRemote(t.Context(), user); err != nil || len(res.Received) != 4 {
				t.Fatalf("initial sync = %+v, %v", res, err)
			}
			waitMedia(t, e)
			before := pcArticles(t, e)

			// 公開サーバーで、取り下げた・執筆者が変わった・直した・新しく公開した記事と、新しい画像・変えた設定。
			if !tc.nothingWithdrawn {
				if err := e.remote.server.articles.SoftDelete(withdrawn); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := e.remote.db.Exec(`UPDATE articles SET author_id = ? WHERE id = ?`, chief.ID, moved); err != nil {
				t.Fatal(err)
			}
			for _, id := range revised {
				bumpRemote(t, e, id, "直した記事", "直した本文")
			}
			seed("added")
			media, _ := seedRemoteMedia(t, e, "前の公開サーバーの写真", "", "")
			changeSetting(t, e.remote.server, "copyright", "(c) 前の公開サーバー")

			tc.change(t, e)
			res, err := s.SyncPublishedFromRemote(t.Context(), user)
			if !errors.Is(err, errRemoteChanged) || len(res.Failed) != 0 {
				t.Errorf("sync = %+v, %v; want errRemoteChanged and no failed articles", res, err)
			}
			waitMedia(t, e)
			count := func(query string, args ...any) int { t.Helper(); return e.local.countRows(query, args...) }
			if !tc.tidied {
				if after := pcArticles(t, e); !slices.Equal(after, before) {
					t.Errorf("articles on this PC = %q, want %q", after, before)
				}
				if n := count(`SELECT COUNT(*) FROM settings WHERE key = 'copyright'`); n != 0 {
					t.Error("a setting of the previous server was taken")
				}
			} else if n := count(`SELECT COUNT(*) FROM articles WHERE id = ? OR id = ? AND remote_author_id != ?`, withdrawn, moved, chief.ID); n != 0 {
				t.Error("the steps finished before the change were lost")
			}
			// メディアライブラリは別に取り込むため、一覧を待つ間に接続が変わったときだけ、前の公開サーバーの画像が無いことを確かめられる。
			if strings.Contains(name, "while listing") && !strings.Contains(name, "invitation") {
				if n := count(`SELECT COUNT(*) FROM media WHERE id = ?`, media); n != 0 {
					t.Error("an image of the previous server was taken")
				}
			}
			want := 0
			if tc.received {
				want = 1
			}
			if n := count(`SELECT COUNT(*) FROM articles WHERE title = '直した記事'`); n != want {
				t.Errorf("revised articles received = %d, want %d", n, want)
			}
		})
	}
}

// 記事を開く瞬間の受け取りも同じ。この PC の記事をそのまま開く。
func TestOpenedArticleOfPreviousServerIsNotReceived(t *testing.T) {
	t.Parallel()
	for _, local := range []string{"new", "older", "same"} {
		t.Run(local, func(t *testing.T) {
			t.Parallel()
			e := newPCUXEnv(t, "yamada", auth.RoleEditor)
			s, user := e.local.server, authUser(chief)
			id := seedArticle(t, e.remote.db, article.Article{Title: "開く記事", Slug: "opened", ContentMarkdown: "本文",
				Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: studentB.ID})
			if local != "new" {
				if res, err := s.SyncPublishedFromRemote(t.Context(), user); err != nil || len(res.Received) != 1 {
					t.Fatalf("initial sync = %+v, %v", res, err)
				}
				waitMedia(t, e)
			}
			switch local {
			case "older":
				bumpRemote(t, e, id, "直した記事", "直した本文")
			case "same": // 内容は同じで、同期の記録だけが無い。
				if _, err := e.local.db.Exec(`UPDATE articles SET remote_fingerprint = '', remote_updated_at = NULL`); err != nil {
					t.Fatal(err)
				}
			}
			before := pcArticles(t, e)
			changeConnectionOn(t, e, SyncActionPullArticle, toOtherServer(t))
			res, err := s.AutoReceiveForEdit(t.Context(), id, user)
			if !errors.Is(err, errRemoteChanged) || res.Received {
				t.Errorf("open = %+v, %v; want errRemoteChanged", res, err)
			}
			if after := pcArticles(t, e); !slices.Equal(after, before) {
				t.Errorf("articles on this PC = %q, want %q", after, before)
			}
		})
	}
}

// メディアライブラリと添付資料の取り込みも同じ。記録・「送った」「消した」の印のどれも、新しい接続先のものとして残さない。
func TestMediaOfPreviousServerIsNotRecorded(t *testing.T) {
	t.Parallel()
	pull := func(t *testing.T, e *remoteEnv) {
		t.Helper()
		if _, err := e.local.server.SyncMediaFromRemote(t.Context()); err != nil && !errors.Is(err, errRemoteChanged) {
			t.Errorf("media sync = %v", err)
		}
	}
	expectNone := func(t *testing.T, e *remoteEnv, what, query string, args ...any) {
		t.Helper()
		if n := e.local.countRows(query, args...); n != 0 {
			t.Errorf("%s: %d rows from the previous server", what, n)
		}
	}
	t.Run("records", func(t *testing.T) {
		t.Parallel()
		e := newPCUXEnv(t, "root", auth.RoleAdmin)
		seedRemoteMedia(t, e, "前の公開サーバーの写真", "", "")
		changeConnectionOn(t, e, SyncActionFetchMedia, toOtherServer(t))
		pull(t, e)
		expectNone(t, e, "media", `SELECT COUNT(*) FROM media`)
	})
	t.Run("sent descriptions", func(t *testing.T) {
		t.Parallel()
		e := newPCUXEnv(t, "root", auth.RoleAdmin)
		id, _ := seedRemoteMedia(t, e, "写真", "元の代替", "")
		changeConnectionOn(t, e, SyncActionSyncSettings, toOtherServer(t))
		pull(t, e)
		waitMedia(t, e)
		expectStatus(t, e.local.loggedIn(admin).postJSON("/admin/media/"+id, map[string][]string{"alt": {"PC で直した代替"}, "caption": {""},
			"ai_tags": {""}}, nil), 200)
		expectStatus(t, e.local.loggedIn(admin).postJSON("/admin/remote/settings/push", nil, nil), http.StatusConflict)
		expectNone(t, e, "remote_media", `SELECT COUNT(*) FROM remote_media WHERE on_server IS NOT NULL`)
	})
	t.Run("deleted images", func(t *testing.T) {
		t.Parallel()
		e := newPCUXEnv(t, "root", auth.RoleAdmin)
		if _, err := e.local.db.Exec(`INSERT INTO media_tombstones (media_id) VALUES ('0123456789abcdef0123456789abcdef')`); err != nil {
			t.Fatal(err)
		}
		changeConnectionOn(t, e, SyncActionDeleteMedia, toOtherServer(t))
		pull(t, e)
		expectNone(t, e, "deleted", `SELECT COUNT(*) FROM media_tombstones WHERE remote_deleted_at IS NOT NULL`)
	})
	t.Run("attachments", func(t *testing.T) {
		t.Parallel()
		e := newPCUXEnv(t, "root", auth.RoleAdmin)
		s := e.local.server
		id := seedArticle(t, e.remote.db, article.Article{Title: "資料のある記事", Slug: "with-files", ContentMarkdown: "本文",
			Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: studentA.ID})
		if _, err := s.SyncPublishedFromRemote(t.Context(), authUser(admin)); err != nil {
			t.Fatal(err)
		}
		waitMedia(t, e)
		seedAttachmentRow(t, e.remote.testEnv, id, "0123456789abcdef0123456789abcdef", "0123456789abcdef0123456789abcdef.pdf", pdfData)
		changeConnectionOn(t, e, SyncActionFetchAttachments, toOtherServer(t))
		if _, err := s.SyncAttachmentsFromRemote(t.Context(), s.loadRemoteConfig(), id, admin.ID); !errors.Is(err, errRemoteChanged) {
			t.Errorf("attachments = %v, want errRemoteChanged", err)
		}
		expectNone(t, e, "attachments", `SELECT COUNT(*) FROM attachments`)
		expectNone(t, e, "shared attachments", `SELECT COUNT(*) FROM settings WHERE key = ?`, remoteSettingSharedAttachments)
	})
	t.Run("external site", func(t *testing.T) {
		t.Parallel()
		e := newPCUXEnv(t, "root", auth.RoleAdmin)
		s := e.local.server
		previous := s.loadRemoteConfig()
		next := toOtherServer(t)(previous)
		if err := s.saveRemoteConfig(next); err != nil {
			t.Fatal(err)
		}
		s.rememberRemoteSite(next, true)
		s.rememberRemoteSite(previous, true)
		if !s.externalArticleSite() {
			t.Error("a late answer of the previous server hid that the new server shows its articles elsewhere")
		}
	})
}

// 取り下げた記事のカテゴリも公開サーバーで消えていたとき、カテゴリをそろえる取り込み（設定の画面・反映）が先でも、記事の同期が先でも、
// 記事の片づけの結果は同じ。
func TestWithdrawnArticleOfDeletedCategoryIsRemoved(t *testing.T) {
	t.Parallel()
	for _, role := range []auth.Role{auth.RoleAdmin, auth.RoleWriter} {
		for name, alignedFirst := range map[string]bool{"articles first": false, "categories first": true} {
			t.Run(string(role)+" "+name, func(t *testing.T) {
				t.Parallel()
				b, admB := newCategoryEnv(t)
				createCategoryOnPC(t, admB, categoryValues("お知らせ", "news", ""))
				pushToServer(t, admB)
				seed := func(slug string) string {
					return seedArticle(t, b.remote.db, article.Article{Title: slug, Slug: slug, ContentMarkdown: "本文", Status: article.StatusPublished,
						PublishedAt: ago(time.Hour), AuthorID: studentB.ID, CategoryID: categoryID(t, b.remote.db, "news")})
				}
				withdrawn, revised, deleted, kept := seed("withdrawn"), seed("revised"), seed("deleted"), seed("kept")
				e, _ := joinPC(t, b)
				e.configure("yamada", role)
				if res := syncPC(t, e); len(res.Received) != 4 {
					t.Fatalf("initial sync = %+v", res)
				}
				syncPC(t, b)
				bumpRemote(t, b, revised, "直してから取り下げた記事", "直した本文")
				for _, id := range []string{withdrawn, revised} {
					a := b.remote.getArticle(id)
					a.Status = article.StatusDraft
					if err := b.remote.server.articles.Save(a); err != nil {
						t.Fatal(err)
					}
				}
				if err := b.remote.server.articles.SoftDelete(deleted); err != nil {
					t.Fatal(err)
				}
				deleteCategoryOnPC(t, admB, b.local.db, "news")
				pushToServer(t, admB)
				expectCategories(t, b.remote.db)

				if alignedFirst {
					if err := e.local.server.SyncSettingsFromRemote(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				syncPC(t, e)
				for id, want := range map[string]int{withdrawn: 0, revised: 0, deleted: 0, kept: 1} {
					if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, id); n != want {
						t.Errorf("article %s on this PC = %d, want %d", b.remote.getArticle(id).Slug, n, want)
					}
				}
			})
		}
	}
}

// 裏で動く取り込みは、終了・時間切れで途中のどこでも取り消される。取り消しがトランザクションの始まり・途中・確定のどこに当たっても、
// 書き込みのロックを持ったままの接続を残さず（残すと、以後の書き込みがすべて SQLITE_BUSY になる）、返した結果と書いた内容が食い違わない。
func TestCanceledRemoteTxLeavesNothingBehind(t *testing.T) {
	t.Parallel()
	s := newTestEnv(t).server
	cfg := s.loadRemoteConfig()
	write := func(ctx context.Context, key string, done func()) error {
		return s.inRemoteTx(ctx, cfg, func(q *sqlx.Conn) error {
			_, err := q.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, 'x')`, key)
			done()
			return err
		})
	}
	expectWritten := func(key string, want bool, err error) {
		t.Helper()
		var got bool
		if e := s.db.Get(&got, `SELECT EXISTS (SELECT 1 FROM settings WHERE key = ?)`, key); e != nil {
			t.Fatal(e)
		}
		if got != want {
			t.Fatalf("%s is written = %t, but the transaction returned %v", key, got, err)
		}
	}

	// 書いた後・確定する前に取り消されたら、書いた内容を残さない。
	ctx, cancel := context.WithCancel(t.Context())
	err := write(ctx, "canceled-before-commit", cancel)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("canceled before the commit = %v, want context.Canceled", err)
	}
	expectWritten("canceled-before-commit", false, err)

	start := time.Now()
	for i := range 20 {
		if err := write(t.Context(), fmt.Sprint("warm-", i), func() {}); err != nil {
			t.Fatal(err)
		}
	}
	whole := time.Since(start) / 20
	var kept, dropped int
	for i := range 300 {
		ctx, cancel := context.WithCancel(t.Context())
		wait := whole * time.Duration(i%100) / 80 // 始める前から、確定した後まで。
		go func() {
			for start := time.Now(); time.Since(start) < wait; {
			}
			cancel()
		}()
		key := fmt.Sprint("swept-", i)
		err := write(ctx, key, func() {})
		cancel()
		if err == nil {
			kept++
		} else {
			dropped++
		}
		expectWritten(key, err == nil, err)
		if _, err := s.db.Exec(`UPDATE settings SET value = ? WHERE key = 'warm-0'`, i); err != nil {
			t.Fatalf("a write after cancellation %d: %v", i, err)
		}
	}
	if kept == 0 || dropped == 0 {
		t.Errorf("committed %d, canceled %d; want the cancellations to land on both sides of the commit", kept, dropped)
	}
}

// 利用者がボタンで取り込んでいる間に接続を変えたら、前の公開サーバーの記事はこの PC に取り込まず、そのことを伝える。
func TestImportOfPreviousServerIsNotReceived(t *testing.T) {
	t.Parallel()
	const id = "imported"
	seed := func(t *testing.T, e *remoteEnv, status article.Status, onPC bool) {
		t.Helper()
		a := article.Article{ID: id, Title: "前の公開サーバーの記事", Slug: id, ContentMarkdown: "本文", Status: status, AuthorID: studentA.ID}
		if onPC {
			newLivePairWith(t, e, a)
			return
		}
		if status == article.StatusPublished {
			a.PublishedAt = ago(time.Hour)
		}
		seedArticle(t, e.remote.db, a)
	}
	// shown は、公開サーバーの今の版を画面で確かめて選んだときに送る値。
	shown := func(t *testing.T, e *remoteEnv) url.Values {
		t.Helper()
		p, err := storedSyncArticle(t.Context(), e.remote.db, id)
		if err != nil {
			t.Fatal(err)
		}
		return url.Values{"overwrite": {"1"}, "base_updated_at": {p.UpdatedAt.Format(time.RFC3339Nano)}, "base_fingerprint": {p.fingerprint()}}
	}
	// press は path へ form を送り、結果が 409 で、接続先が変わったことを伝えているかを確かめる。
	press := func(path string, form func(*testing.T, *remoteEnv) url.Values) func(*testing.T, *remoteEnv, *client) {
		return func(t *testing.T, e *remoteEnv, ed *client) {
			t.Helper()
			var values url.Values
			if form != nil {
				values = form(t, e)
			}
			changeConnectionOn(t, e, SyncActionPullArticle, toOtherServer(t))
			var out struct {
				Message string `json:"message"`
			}
			res := ed.postJSON(path, values, &out)
			if want := i18n.Translate("ja", "remote_error_server_changed"); res.StatusCode != http.StatusConflict || out.Message != want {
				t.Errorf("POST %s = %d %q, want 409 %q", path, res.StatusCode, out.Message, want)
			}
		}
	}
	pending, latest := "/admin/remote/pending/"+id+"/import", "/admin/remote/pending/"+id+"/pull-latest"
	for name, tc := range map[string]struct {
		seed func(t *testing.T, e *remoteEnv)
		act  func(t *testing.T, e *remoteEnv, ed *client)
	}{
		"new draft": {
			func(t *testing.T, e *remoteEnv) { seed(t, e, article.StatusDraft, false) },
			press(latest, shown),
		},
		"revised draft": {
			func(t *testing.T, e *remoteEnv) {
				seed(t, e, article.StatusDraft, true)
				bumpRemote(t, e, id, "直した記事", "直した本文")
			},
			press(latest, shown),
		},
		"draft with the same content": {
			func(t *testing.T, e *remoteEnv) {
				seed(t, e, article.StatusReview, true)
				if _, err := e.local.db.Exec(`UPDATE articles SET remote_fingerprint = '', remote_updated_at = NULL`); err != nil {
					t.Fatal(err)
				}
			},
			func(t *testing.T, e *remoteEnv, ed *client) {
				// 届いた原稿の取り込みは一覧（fetch_pending）か1件（pull_article）で読む。編集中の印の応答のときに変える。
				changeConnectionOn(t, e, SyncActionCheckout, toOtherServer(t))
				var out struct {
					Message string `json:"message"`
				}
				res := ed.postJSON(pending, nil, &out)
				if want := i18n.Translate("ja", "remote_error_server_changed"); res.StatusCode != http.StatusConflict || out.Message != want {
					t.Errorf("import = %d %q, want 409 %q", res.StatusCode, out.Message, want)
				}
			},
		},
		"new published article": {
			func(t *testing.T, e *remoteEnv) { seed(t, e, article.StatusPublished, false) },
			press("/admin/remote/published/"+id+"/import", nil),
		},
		"new published article on the difference page": {
			func(t *testing.T, e *remoteEnv) { seed(t, e, article.StatusPublished, false) },
			press(latest, shown),
		},
		"revised published article": {
			func(t *testing.T, e *remoteEnv) {
				seed(t, e, article.StatusPublished, true)
				bumpRemote(t, e, id, "直した記事", "直した本文")
			},
			press(latest, shown),
		},
		"after submitting": { // 提出のあと、公開サーバーの版をこの PC に写す（refreshAfterPartial）。
			func(t *testing.T, e *remoteEnv) { seed(t, e, article.StatusDraft, true) },
			func(t *testing.T, e *remoteEnv, ed *client) {
				changeConnectionOn(t, e, SyncActionPullArticle, toOtherServer(t))
				var out struct {
					Message string `json:"message"`
				}
				expectStatus(t, ed.postJSON("/admin/remote/articles/"+id+"/submit", nil, &out), http.StatusOK)
				if want := i18n.Translate("ja", "remote_error_server_changed"); !strings.HasSuffix(out.Message, want) {
					t.Errorf("submit message = %q, want it to end with %q", out.Message, want)
				}
			},
		},
		"after applying a proposal": {
			func(t *testing.T, e *remoteEnv) {
				seed(t, e, article.StatusPublished, true)
				seedRemoteLiveProposal(t, e, id, proposalA, mcp.ProposalChanges{Title: newTitle("AI の題")})
			},
			func(t *testing.T, e *remoteEnv, ed *client) {
				_, action, form := openRemoteProposal(t, ed, id)
				changeConnectionOn(t, e, SyncActionResolveProposal, toOtherServer(t))
				expectFlash(t, expectRedirect(t, submitProposal(ed, action, form, SyncProposalAccept), "/admin/manuscripts"), flashRemoteProposalServerChanged)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newPCUXEnv(t, "yamada", auth.RoleEditor)
			tc.seed(t, e)
			ed := e.local.loggedIn(chief)
			before := pcArticles(t, e)
			tc.act(t, e, ed)
			if after := pcArticles(t, e); !slices.Equal(after, before) {
				t.Errorf("articles on this PC = %q, want %q", after, before)
			}
			if items, err := remoteCheckoutsIn(t.Context(), e.local.db); err != nil || len(items) != 0 {
				t.Errorf("editing marks on this PC = %v, %v; want none", items, err)
			}
			if a := e.remote.getArticle(id); a.CheckedOutBy != "" {
				t.Errorf("the previous server still shows the article as being edited by %q", a.CheckedOutBy)
			}
		})
	}
}

// 編集画面を開いて前の公開サーバーに付けた編集中の印を、今の公開サーバーの印として記録しない。
func TestEditingMarkOfPreviousServerIsNotRecorded(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleEditor)
	newLivePairWith(t, e, article.Article{ID: "opened", Title: "下書き", Slug: "opened", ContentMarkdown: "本文", Status: article.StatusDraft, AuthorID: studentA.ID})
	ed := e.local.loggedIn(chief)
	changeConnectionOn(t, e, SyncActionCheckout, toOtherServer(t))
	expectStatus(t, ed.get("/admin/articles/opened/edit"), http.StatusOK)
	if items, err := remoteCheckoutsIn(t.Context(), e.local.db); err != nil || len(items) != 0 {
		t.Errorf("editing marks on this PC = %v, %v; want none", items, err)
	}
}

// 送っている間に接続先を変えたら、前の公開サーバーへ送った版を、今の公開サーバーへ次に送るときの照合の基準にしない。招待だけを
// 変えたときは、送った先が同じ公開サーバーなので基準にし、次に送っても自分が送った内容との食い違いにしない。
func TestSentArticleIsRecordedForItsServer(t *testing.T) {
	t.Parallel()
	const id = "sent"
	resend := func(t *testing.T, e *remoteEnv, ed *client) (int, string) {
		t.Helper()
		var out struct {
			Message string `json:"message"`
		}
		return ed.postJSON("/admin/remote/articles/"+id+"/publish", nil, &out).StatusCode, out.Message
	}
	for name, tc := range map[string]struct {
		status article.Status
		action string
		send   func(t *testing.T, e *remoteEnv, ed *client, changed bool)
	}{
		"publish": {article.StatusPublished, SyncActionPublishArticle, func(t *testing.T, e *remoteEnv, ed *client, changed bool) {
			status, message := resend(t, e, ed)
			want, wantMessage := http.StatusOK, i18n.Translate("ja", "remote_resent")
			if changed {
				want, wantMessage = http.StatusConflict, i18n.Translate("ja", "remote_error_server_changed")
			}
			if status != want || message != wantMessage {
				t.Errorf("publish = %d %q, want %d %q", status, message, want, wantMessage)
			}
		}},
		"save a draft": {article.StatusDraft, SyncActionSaveDraft, func(t *testing.T, e *remoteEnv, ed *client, changed bool) {
			_, err := e.local.server.SyncLocalDraftToRemote(t.Context(), id)
			if changed != errors.Is(err, errRemoteChanged) || !changed && err != nil {
				t.Errorf("draft sync = %v, connection changed %t", err, changed)
			}
		}},
		"unpublish": {article.StatusPublished, SyncActionUnpublishArticle, func(t *testing.T, e *remoteEnv, ed *client, _ bool) {
			if err := e.local.server.sendRemoteUnpublish(t.Context(), e.local.server.loadRemoteConfig(), e.local.mustGetArticle(id)); err != nil {
				t.Errorf("unpublish = %v", err)
			}
		}},
		"restore": {article.StatusDraft, SyncActionRestoreArticle, func(t *testing.T, e *remoteEnv, ed *client, changed bool) {
			err := e.local.server.restoreRemoteArticle(t.Context(), e.local.server.loadRemoteConfig(), e.local.mustGetArticle(id))
			if changed != errors.Is(err, errRemoteChanged) || !changed && err != nil {
				t.Errorf("restore = %v, connection changed %t", err, changed)
			}
		}},
		"restore a missing article": {article.StatusDraft, SyncActionRestoreArticle, func(t *testing.T, e *remoteEnv, ed *client, changed bool) {
			err := e.local.server.restoreRemoteArticle(t.Context(), e.local.server.loadRemoteConfig(), e.local.mustGetArticle(id))
			if changed != errors.Is(err, errRemoteChanged) || !changed && err != nil {
				t.Errorf("restore = %v, connection changed %t", err, changed)
			}
		}},
	} {
		for _, changed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/other server %t", name, changed), func(t *testing.T) {
				t.Parallel()
				e := newPCUXEnv(t, "yamada", auth.RoleEditor)
				ed := e.local.loggedIn(chief)
				newLivePairWith(t, e, article.Article{ID: id, Title: "送る記事", Slug: id, ContentMarkdown: "本文", Status: tc.status, AuthorID: chief.ID})
				switch name {
				case "restore":
					if err := e.remote.server.articles.SoftDelete(id); err != nil {
						t.Fatal(err)
					}
				case "restore a missing article":
					if _, err := e.remote.db.Exec(`DELETE FROM articles WHERE id = ?`, id); err != nil {
						t.Fatal(err)
					}
				case "publish", "save a draft":
					if _, err := e.local.db.Exec(`UPDATE articles SET title = '直した記事', version = version + 1`); err != nil {
						t.Fatal(err)
					}
				}
				before := pcArticles(t, e)
				change := toOtherServer(t)
				if !changed {
					token := e.remote.token("suzuki", auth.RoleEditor)
					change = func(cfg remoteConfig) remoteConfig { cfg.Token = token; return cfg }
				}
				changeConnectionOn(t, e, tc.action, change)
				tc.send(t, e, ed, changed)
				after := pcArticles(t, e)
				if recorded := !slices.Equal(after, before); recorded == changed {
					t.Errorf("sync records on this PC = %q, before %q; connected to another server %t", after, before, changed)
				}
				if changed || name != "publish" {
					return
				}
				if status, message := resend(t, e, ed); status != http.StatusOK {
					t.Errorf("sending again = %d %q, want no conflict with this PC's own article", status, message)
				}
			})
		}
	}
}
