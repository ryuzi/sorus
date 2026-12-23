package server

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// 公開サーバーの応答を待っている間・応答を書き込んでいる間に接続を変えたら、前の公開サーバーの応答からは何も取り込まず、何も記録しない
// （whileConnected）。設定・カテゴリ・反映の応答は TestAnswerOfPreviousServerIsNotRecorded で確かめる。

// pcArticles は PC の記事の内容と同期の記録を、1件1行で返す。
func pcArticles(t *testing.T, e *remoteEnv) []string {
	t.Helper()
	var rows []struct {
		Slug        string `db:"slug"`
		Title       string `db:"title"`
		Version     int    `db:"version"`
		Author      string `db:"remote_author_id"`
		Fingerprint string `db:"remote_fingerprint"`
	}
	if err := e.local.db.Select(&rows, `SELECT slug, title, version, remote_author_id, remote_fingerprint FROM articles ORDER BY slug`); err != nil {
		t.Fatal(err)
	}
	lines := make([]string, len(rows))
	for i, r := range rows {
		lines[i] = fmt.Sprintf("%s %s v%d %s %s", r.Slug, r.Title, r.Version, r.Author, r.Fingerprint)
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
		pull(t, e)
		waitMedia(t, e)
		expectStatus(t, e.local.loggedIn(admin).postJSON("/admin/media/"+id, map[string][]string{"alt": {"PC で直した代替"}, "caption": {""},
			"ai_tags": {""}}, nil), 200)
		changeConnectionOn(t, e, SyncActionSyncMedia, toOtherServer(t))
		pull(t, e)
		if m, _ := localMedia(t, e, id); m.Dirty != 1 {
			t.Errorf("media = %+v, want the description still unsent to the new server", m)
		}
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
