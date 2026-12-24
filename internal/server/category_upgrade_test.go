package server

import (
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/backup"
	"sorus/internal/database"
)

// カテゴリの ID が無かった版（v23）から上げた後と、バックアップを復元した後のカテゴリの同期を確かめる。v23 の DB は、画面の「復元」と
// 同じ経路（backup.RestoreLiveWith と reloadAfterRestore）で PC・公開サーバーに入れ、本物の移行を通す。

// newDBAt は env と同じユーザーと、初めからある未分類を持つ、前の版 version の DB を返す。
func newDBAt(t *testing.T, env *testEnv, version int) *sqlx.DB {
	t.Helper()
	db, err := database.Connect(filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	onCleanup(t, func() { db.Close() })
	if err := database.MigrateTo(db, version); err != nil {
		t.Fatal(err)
	}
	var users []auth.User
	if err := env.db.Select(&users, `SELECT id, username, display_name, password_hash, role, created_at FROM users`); err != nil {
		t.Fatal(err)
	}
	// 最初の利用者は DB を作った後、設定の前に登録される。
	execAll(t, db, [][]any{{`UPDATE settings SET updated_at = '2026-01-01 00:00:00'`}})
	for _, u := range users {
		execAll(t, db, [][]any{{`INSERT INTO users (id, username, display_name, password_hash, role, created_at) VALUES (?, ?, ?, ?, ?, '2026-02-01 00:00:00+00:00')`,
			u.ID, u.Username, u.DisplayName, u.PasswordHash, u.Role}})
	}
	execAll(t, db, [][]any{{`INSERT INTO categories (name, slug, name_en) VALUES ('未分類', 'uncategorized', 'Uncategorized')`}})
	return db
}

func execAll(t *testing.T, db *sqlx.DB, statements [][]any) {
	t.Helper()
	for _, s := range statements {
		if _, err := db.Exec(s[0].(string), s[1:]...); err != nil {
			t.Fatalf("%s: %v", s[0], err)
		}
	}
}

// restoreInto は db のバックアップを作り、稼働中の env に復元する。
func restoreInto(t *testing.T, env *testEnv, db *sqlx.DB) {
	t.Helper()
	restoreBackupFile(t, env, createBackupFile(t, env, db))
}

func createBackupFile(t *testing.T, env *testEnv, db *sqlx.DB) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "backup.zip")
	if err := backup.CreateWith(db, file, backup.CreateOptions{UploadDir: env.uploadDir, AttachmentDir: env.attachmentDir}); err != nil {
		t.Fatalf("create backup: %v", err)
	}
	return file
}

func restoreBackupFile(t *testing.T, env *testEnv, file string) {
	t.Helper()
	if err := backup.RestoreLiveWith(env.db, file, backup.RestoreTargets{UploadDir: env.uploadDir, AttachmentDir: env.attachmentDir}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if err := env.server.reloadAfterRestore(t.Context()); err != nil {
		t.Fatalf("reloadAfterRestore: %v", err)
	}
}

// v23Fingerprint は v23 の DB の記事 id の、その版での印（カテゴリはスラッグ）。
func v23Fingerprint(t *testing.T, db *sqlx.DB, id string) string {
	t.Helper()
	var p SyncPendingArticle
	if err := db.Get(&p, strings.ReplaceAll(syncPendingSelect, "c.uid", "c.slug")+` WHERE a.id = ?`, id); err != nil {
		t.Fatalf("v23 article %s: %v", id, err)
	}
	return p.fingerprint()
}

// setV23Baseline は、v23 の PC の記事 id が、公開サーバー server の今の版と同じと分かっている状態にする。
func setV23Baseline(t *testing.T, pc, server *sqlx.DB, id string) {
	t.Helper()
	var at time.Time
	if err := server.Get(&at, `SELECT updated_at FROM articles WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	execAll(t, pc, [][]any{{`UPDATE articles SET remote_updated_at = ?, remote_fingerprint = ? WHERE id = ?`, at.UTC(), v23Fingerprint(t, server, id), id}})
}

// v23Sites は、同じ記事を持つ v23 の PC と公開サーバーを作り、上げる前の中身を seed で変えてから、両方をこの版に上げる。
type v23Sites struct {
	t          *testing.T
	e          *remoteEnv
	pc, server *sqlx.DB
}

func newV23Sites(t *testing.T) (*v23Sites, *remoteEnv) {
	t.Helper()
	e, _ := newCategoryEnv(t)
	v := &v23Sites{t: t, e: e, pc: newDBAt(t, e.local, 23), server: newDBAt(t, e.remote.testEnv, 23)}
	cfg := e.local.server.loadRemoteConfig()
	for key, value := range map[string]string{remoteSettingURL: cfg.URL, remoteSettingSyncPath: cfg.SyncPath, remoteSettingToken: cfg.Token} {
		execAll(t, v.pc, [][]any{{`INSERT INTO settings (key, value) VALUES (?, ?)`, key, value}})
	}
	return v, e
}

// share は、公開サーバーの serverCategory と PC の pcCategory にある同じ記事を作り、PC が公開サーバーの版を知っている状態にする。
func (v *v23Sites) share(title, slug, serverCategory, pcCategory string, status article.Status) string {
	v.t.Helper()
	a := article.Article{ID: hex.EncodeToString([]byte(slug + strings.Repeat("-", 16-len(slug)))), Title: title, Slug: slug, ContentMarkdown: "本文 <b>&</b> \"引用\"", Status: status}
	if status == article.StatusPublished {
		a.PublishedAt = ago(time.Hour)
	}
	a.CategoryID = categoryID(v.t, v.server, serverCategory)
	seedArticle(v.t, v.server, a)
	a.CategoryID = categoryID(v.t, v.pc, pcCategory)
	seedArticle(v.t, v.pc, a)
	setV23Baseline(v.t, v.pc, v.server, a.ID)
	return a.ID
}

// upgrade は両方をこの版に上げ、PC の管理者の画面を返す。
func (v *v23Sites) upgrade() *client {
	v.t.Helper()
	restoreInto(v.t, v.e.remote.testEnv, v.server)
	restoreInto(v.t, v.e.local, v.pc)
	return v.e.local.loggedIn(admin)
}

const renameDefaultCategory = `UPDATE categories SET name = 'その他', slug = 'misc', name_en = 'Other' WHERE slug = 'uncategorized'`

// 上げた後も、保存済みの照合の基準は計算し直した印と同じ。基準は、接続の有無にかかわらず PC に残っている。上げる前から送っていない
// 変更のある記事だけが、上げた後も送っていない変更のある記事のまま。
func TestUpgradeKeepsSyncBaselines(t *testing.T) {
	t.Parallel()
	for name, connected := range map[string]bool{"connected PC": true, "disconnected PC": false} {
		t.Run(name, func(t *testing.T) {
			v, e := newV23Sites(t)
			for _, db := range []*sqlx.DB{v.pc, v.server} {
				execAll(t, db, [][]any{{`INSERT INTO categories (name, slug) VALUES ('お知らせ', 'news')`}})
			}
			ids := []string{v.share("未分類の記事", "plain", "uncategorized", "uncategorized", article.StatusPublished), v.share("下書き", "draft", "uncategorized", "uncategorized", article.StatusDraft),
				v.share("お知らせの記事", "in-news", "news", "news", article.StatusPublished)}
			edited := v.share("書きかけ", "edited", "uncategorized", "uncategorized", article.StatusPublished)
			// 印に入る項目（アイキャッチ・抜粋・固定ページの並び順・翻訳元）を持つ記事。
			full := v.share("印の項目がそろう記事", "full", "uncategorized", "uncategorized", article.StatusPublished)
			for _, db := range []*sqlx.DB{v.pc, v.server} {
				execAll(t, db, [][]any{{`UPDATE articles SET featured_image_url = '/uploads/a.webp', excerpt = '抜粋', kind = 'page', sort_order = 3,
					lang = 'en', source_article_id = ?, is_outdated = 1, published_at = '2026-01-02T03:04:05.678Z' WHERE id = ?`, ids[0], full}})
			}
			setV23Baseline(t, v.pc, v.server, full)
			ids = append(ids, full)
			execAll(t, v.pc, [][]any{{`UPDATE articles SET title = '書きかけの続き' WHERE id = ?`, edited}})
			if !connected {
				execAll(t, v.pc, [][]any{{`DELETE FROM settings WHERE key = ?`, remoteSettingURL}})
			}
			v.upgrade()
			for _, id := range ids {
				expectInSync(t, e, id)
			}
			if err := e.local.server.checkSynced(t.Context(), e.local.mustGetArticle(edited)); err == nil {
				t.Error("the article edited before the upgrade has no unsent changes")
			}
		})
	}
}

// 上げる前に未分類のスラッグを変えていても、PC と公開サーバーの未分類は1つのカテゴリのまま。記事は、同期すると送って
// いない変更でなくなり、同期の前に送っても食い違いにならない。
func TestUpgradeWithRenamedDefaultCategory(t *testing.T) {
	t.Parallel()
	other := categoryLine("misc", "その他", "", "Other", "")
	expectOne := func(t *testing.T, e *remoteEnv, want string) {
		t.Helper()
		expectCategories(t, e.remote.db, want)
		expectCategories(t, e.local.db, want)
		expectDirty(t, e, "")
	}
	edit := func(t *testing.T, e *remoteEnv, adm *client, id, slug string) {
		t.Helper()
		savePCArticle(t, e, adm, id, "書き直した記事", slug, "misc", "publish")
		expectInSync(t, e, id)
	}

	t.Run("PC only", func(t *testing.T) {
		v, e := newV23Sites(t)
		execAll(t, v.pc, [][]any{{renameDefaultCategory}})
		live := v.share("公開中", "live", "uncategorized", "misc", article.StatusPublished)
		draft := v.share("下書き", "draft", "uncategorized", "misc", article.StatusDraft)
		adm := v.upgrade()
		expectInSync(t, e, live)
		expectInSync(t, e, draft)
		// 変えた名前とスラッグだけが未反映。記事を公開しても増えず、反映すると公開サーバーの未分類が同じ名前になる。
		added := savePCArticle(t, e, adm, "", "上げた後の記事", "added", "misc", "publish")
		expectCategories(t, e.remote.db)
		expectDirty(t, e, "category")
		pushToServer(t, adm)
		expectOne(t, e, other)
		syncPC(t, e)
		expectOne(t, e, other)
		for _, id := range []string{live, draft, added} {
			expectInSync(t, e, id)
		}
	})

	for name, syncFirst := range map[string]bool{"both, sync first": true, "both, send first": false} {
		t.Run(name, func(t *testing.T) {
			v, e := newV23Sites(t)
			execAll(t, v.pc, [][]any{{renameDefaultCategory}})
			execAll(t, v.server, [][]any{{renameDefaultCategory}})
			live := v.share("公開中", "live", "misc", "misc", article.StatusPublished)
			edited := v.share("書きかけ", "edited", "misc", "misc", article.StatusPublished)
			execAll(t, v.pc, [][]any{{`UPDATE articles SET title = '書きかけの続き' WHERE id = ?`, edited}})
			adm := v.upgrade()
			if syncFirst {
				syncPC(t, e)
				expectOne(t, e, other)
				expectInSync(t, e, live)
				if got, want := e.local.mustGetArticle(edited).RemoteFingerprint, remoteFingerprint(t, e, edited); got != want {
					t.Errorf("baseline of the article with unsent changes = %s, server %s", got, want)
				}
			}
			edit(t, e, adm, edited, "edited")
			edit(t, e, adm, live, "live")
			syncPC(t, e)
			expectOne(t, e, other)
		})
	}

	for name, syncFirst := range map[string]bool{"server only, sync first": true, "server only, send first": false} {
		t.Run(name, func(t *testing.T) {
			v, e := newV23Sites(t)
			execAll(t, v.server, [][]any{{renameDefaultCategory}})
			// 前の版は、公開サーバーから写した記事のカテゴリを、同じスラッグの別のカテゴリとして PC に作った。
			execAll(t, v.pc, [][]any{{`INSERT INTO categories (name, slug) VALUES ('その他', 'misc')`}})
			mirrored := v.share("写した記事", "mirrored", "misc", "misc", article.StatusPublished)
			// 下書きの同期は、公開サーバーの未分類に入った版を基準にした。
			draft := v.share("下書き", "draft", "misc", "uncategorized", article.StatusDraft)
			adm := v.upgrade()
			if !syncFirst {
				if res, err := e.local.server.SyncLocalDraftToRemote(t.Context(), draft); err != nil {
					t.Fatalf("draft sync = %+v, %v", res, err)
				}
				edit(t, e, adm, mirrored, "mirrored")
			}
			syncPC(t, e)
			expectOne(t, e, other)
			for _, id := range []string{mirrored, draft} {
				expectArticleCategory(t, e.local, "PC", id, "misc")
				expectArticleCategory(t, e.remote.testEnv, "public server", id, "misc")
				expectInSync(t, e, id)
			}
			edit(t, e, adm, mirrored, "mirrored")
		})
	}
}

// 接続して使っている PC に v23 のバックアップを戻しても、その間に公開サーバーで消したカテゴリは復活せず、増えたカテゴリは届く。
// PC だけのカテゴリは未反映になり、反映すると届く。
func TestRestoreV23BackupOnConnectedPC(t *testing.T) {
	t.Parallel()
	v, a := newV23Sites(t)
	for _, db := range []*sqlx.DB{v.pc, v.server} {
		execAll(t, db, [][]any{{`INSERT INTO categories (name, slug) VALUES ('お知らせ', 'news'), ('古い話題', 'old')`}})
	}
	execAll(t, v.pc, [][]any{{`INSERT INTO categories (name, slug) VALUES ('研究室', 'lab')`}})
	news := v.share("お知らせの記事", "in-news", "news", "news", article.StatusPublished)
	old := v.share("古い記事", "in-old", "old", "old", article.StatusPublished)
	file := createBackupFile(t, a.local, v.pc)
	adm := v.upgrade()
	syncPC(t, a)
	pushToServer(t, adm)
	expectDirty(t, a, "")

	b, admB := joinPC(t, a)
	syncPC(t, b)
	editCategoryOnPC(t, admB, b.local.db, "news", categoryValues("お知らせ", "news", "新着情報"))
	deleteCategoryOnPC(t, admB, b.local.db, "old")
	deleteCategoryOnPC(t, admB, b.local.db, "lab")
	createCategoryOnPC(t, admB, categoryValues("旅行", "travel", ""))
	pushToServer(t, admB)

	restoreBackupFile(t, a.local, file)
	adm = a.local.loggedIn(admin)
	expectInSync(t, a, news)
	want := []string{categoryLine("news", "お知らせ", "新着情報", "", ""), categoryLine("travel", "旅行", "", "", "")}
	syncPC(t, a)
	expectCategories(t, a.local.db, want...)
	expectDirty(t, a, "")
	expectArticleCategory(t, a.local, "PC", old, "uncategorized")
	createCategoryOnPC(t, adm, categoryValues("戻した後", "after", ""))
	pushToServer(t, adm)
	expectDirty(t, a, "")
	want = append([]string{categoryLine("after", "戻した後", "", "", "")}, want...)
	expectCategories(t, a.remote.db, want...)
	expectCategories(t, a.local.db, want...)
	for _, id := range []string{news, old} {
		expectInSync(t, a, id)
	}
}

// 別の公開サーバーにつないでいたときのこの版のバックアップを戻すと、接続先もカテゴリの記録もそのときのものに戻り、今の接続先の
// カテゴリを前の接続先へ送らない。その間に前の接続先で変わった・消えたカテゴリも、次の同期で揃う。
func TestRestoreBackupOfAnotherConnection(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", ""))
	createCategoryOnPC(t, admA, categoryValues("古い話題", "old", ""))
	pushToServer(t, admA)
	id := savePCArticle(t, a, admA, "", "お知らせの記事", "in-news", "news", "publish")
	old := savePCArticle(t, a, admA, "", "古い記事", "in-old", "old", "publish")
	createCategoryOnPC(t, admA, categoryValues("まだ送っていない", "unsent", ""))
	file := createBackupFile(t, a.local, a.local.db)

	b, admB := joinPC(t, a)
	syncPC(t, b)
	editCategoryOnPC(t, admB, b.local.db, "news", categoryValues("トピックス", "news", ""))
	deleteCategoryOnPC(t, admB, b.local.db, "old")
	pushToServer(t, admB)

	next := newSyncEnv(t)
	if err := a.local.server.saveRemoteConfig(remoteConfig{URL: next.srv.URL, SyncPath: next.server.cfg.SyncAPIPath, Token: next.token("root", auth.RoleAdmin)}); err != nil {
		t.Fatal(err)
	}
	createCategoryOnPC(t, admA, categoryValues("次の接続先だけ", "next-only", ""))
	deleteCategoryOnPC(t, admA, a.local.db, "news")
	pushToServer(t, admA)
	onNext := categoryLines(t, next.db)

	restoreBackupFile(t, a.local, file)
	admA = a.local.loggedIn(admin)
	expectDirty(t, a, "category")
	syncPC(t, a)
	want := []string{categoryLine("news", "トピックス", "", "", ""), categoryLine("unsent", "まだ送っていない", "", "", "")}
	expectCategories(t, a.local.db, want...)
	expectArticleCategory(t, a.local, "PC", id, "news")
	expectArticleCategory(t, a.local, "PC", old, "uncategorized")
	pushToServer(t, admA)
	expectDirty(t, a, "")
	expectCategories(t, a.remote.db, want...)
	expectCategories(t, next.db, onNext...)
	for _, id := range []string{id, old} {
		expectInSync(t, a, id)
	}
}
