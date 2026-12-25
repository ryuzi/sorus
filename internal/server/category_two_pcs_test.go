package server

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
)

// 2台の PC（A・B）を同じ公開サーバーにつなぎ、片方で変えた・消したカテゴリがもう片方にも届くことを確かめる。

// joinPC は e の公開サーバーに、管理者の招待でもう1台の PC をつなぐ。
func joinPC(t *testing.T, e *remoteEnv) (*remoteEnv, *client) {
	t.Helper()
	b := &remoteEnv{local: newTestEnvWith(t, Config{ThemesDir: t.TempDir()}, nil), remote: e.remote}
	b.configure("hanako", auth.RoleAdmin)
	return b, b.local.loggedIn(admin)
}

// syncPC は PC の定期の同期を行い、写せなかった記事が無いことを確かめる。
func syncPC(t *testing.T, e *remoteEnv) RemotePublishedSyncResult {
	t.Helper()
	res, err := e.local.server.SyncPublishedFromRemote(t.Context(), authUser(admin))
	if err != nil || len(res.Failed) != 0 {
		t.Fatalf("published sync = %+v, %v", res, err)
	}
	return res
}

func expectArticleCategory(t *testing.T, e *testEnv, where, id, want string) {
	t.Helper()
	if got := articleCategory(t, e.db, id); got != want {
		t.Errorf("%s: article %s is in %q, want %q", where, id, got, want)
	}
}

// seedDraftOnPC は PC だけにある（公開サーバーへ送っていない）下書きを作る。
func seedDraftOnPC(t *testing.T, e *remoteEnv, title, slug, category string) string {
	t.Helper()
	return seedArticle(t, e.local.db, article.Article{Title: title, Slug: slug, ContentMarkdown: "本文",
		Status: article.StatusDraft, CategoryID: categoryID(t, e.local.db, category)})
}

// PC A で変えた・足した・消したカテゴリは、PC B の定期の同期で届く。写した記事は「送っていない変更あり」にならず、B で続けて
// 編集して公開できる。
func TestCategorySyncReachesOtherPC(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", "新着情報"))
	createCategoryOnPC(t, admA, categoryValues("古い話", "old", ""))
	pushToServer(t, admA)
	news := savePCArticle(t, a, admA, "", "お知らせの記事", "news-post", "news", "publish")
	old := savePCArticle(t, a, admA, "", "古い話の記事", "old-post", "old", "publish")

	b, admB := joinPC(t, a)
	syncPC(t, b)
	expectCategories(t, b.local.db, categoryLine("news", "お知らせ", "新着情報", "", ""), categoryLine("old", "古い話", "", "", ""))
	expectDirty(t, b, "")

	editCategoryOnPC(t, admA, a.local.db, "news", fullCategoryValues("ニュース", "news", "話題", "Topics", "Our topics"))
	deleteCategoryOnPC(t, admA, a.local.db, "old")
	createCategoryOnPC(t, admA, fullCategoryValues("催し", "events", "", "Events", ""))
	pushToServer(t, admA)
	expectDirty(t, a, "")

	syncPC(t, b)
	want := []string{categoryLine("events", "催し", "", "Events", ""), categoryLine("news", "ニュース", "話題", "Topics", "Our topics")}
	expectCategories(t, b.local.db, want...)
	expectArticleCategory(t, b.local, "PC B", news, "news")
	expectArticleCategory(t, b.local, "PC B", old, "uncategorized")
	for _, id := range []string{news, old} {
		expectInSync(t, b, id)
	}
	expectDirty(t, b, "")
	if res := syncPC(t, b); len(res.Received) != 0 || len(res.Kept) != 0 {
		t.Errorf("the next sync = %+v, want no changes", res)
	}

	savePCArticle(t, b, admB, news, "PC B で直した", "news-post", "news", "publish")
	savePCArticle(t, b, admB, old, "PC B で直した2", "old-post", "uncategorized", "publish")
	pushToServer(t, admB)
	expectCategories(t, a.remote.db, want...)
	expectCategories(t, a.local.db, want...)
}

// 変更・消去を受け取る前の PC B が記事を送っても、変えたカテゴリに入り、消したカテゴリは作り直されない。どちらも食い違いに
// ならない。
func TestCategorySyncStalePCSendsArticles(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", ""))
	createCategoryOnPC(t, admA, categoryValues("古い話", "old", ""))
	pushToServer(t, admA)
	renamed := savePCArticle(t, a, admA, "", "改名するカテゴリの記事", "in-news", "news", "publish")
	removed := savePCArticle(t, a, admA, "", "消すカテゴリの記事", "in-old", "old", "publish")
	b, admB := joinPC(t, a)
	syncPC(t, b)

	editCategoryOnPC(t, admA, a.local.db, "news", categoryValues("ニュース", "news", ""))
	deleteCategoryOnPC(t, admA, a.local.db, "old")
	pushToServer(t, admA)

	savePCArticle(t, b, admB, renamed, "PC B で直した", "in-news", "news", "publish")
	savePCArticle(t, b, admB, removed, "PC B で直した2", "in-old", "old", "publish")
	freshNews := savePCArticle(t, b, admB, "", "PC B の新しい記事", "fresh-news", "news", "publish")
	freshOld := savePCArticle(t, b, admB, "", "PC B の新しい記事2", "fresh-old", "old", "publish")
	draft := seedDraftOnPC(t, b, "PC B の下書き", "fresh-draft", "old")
	if res, err := b.local.server.SyncLocalDraftToRemote(t.Context(), draft); err != nil || !res.Sent {
		t.Fatalf("draft sync = %+v, %v", res, err)
	}
	want := categoryLine("news", "ニュース", "", "", "")
	check := func(when string) {
		t.Helper()
		expectCategories(t, a.remote.db, want)
		for _, id := range []string{renamed, freshNews} {
			expectArticleCategory(t, a.remote.testEnv, when+", server", id, "news")
			expectInSync(t, b, id)
		}
		for _, id := range []string{removed, freshOld, draft} {
			expectArticleCategory(t, a.remote.testEnv, when+", server", id, "uncategorized")
			expectArticleCategory(t, b.local, when+", PC B", id, "uncategorized")
			expectInSync(t, b, id)
		}
	}
	check("before the sync")
	syncPC(t, b)
	check("after the sync")
	expectCategories(t, b.local.db, want)
	expectArticleCategory(t, b.local, "PC B", freshNews, "news")
	expectDirty(t, b, "")
}

// ほかの PC で別のカテゴリへ移してから、もとのカテゴリを消した記事は、それを知らない PC から公開・取り下げ・ゴミ箱への移動をしても、
// 確かめずに変えない。違いを見て選べる。
func TestCategorySyncMovedArticleIsNotOverwritten(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	createCategoryOnPC(t, admA, categoryValues("古い話", "old", ""))
	createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", ""))
	pushToServer(t, admA)
	ids := map[string]string{}
	for _, name := range []string{"publish", "unpublish", "trash"} {
		ids[name] = savePCArticle(t, a, admA, "", "移す記事", "moved-"+name, "old", "publish")
	}
	b, admB := joinPC(t, a)
	syncPC(t, b)
	for name, id := range ids {
		savePCArticle(t, a, admA, id, "移す記事", "moved-"+name, "news", "publish")
	}
	deleteCategoryOnPC(t, admA, a.local.db, "old")
	pushToServer(t, admA)

	before := map[string]string{}
	for _, id := range ids {
		before[id] = remoteFingerprint(t, a, id)
	}
	touchArticle(t, b, ids["publish"], "PC B で直した本文")
	expectStatus(t, pressPushButton(t, admB), http.StatusOK)
	waitSending(t, admB)
	form := articleFormFor("移す記事", "moved-unpublish", "draft")
	form.Set("category_id", strconv.FormatInt(categoryID(t, b.local.db, "old"), 10))
	expectStatus(t, admB.postForm("/admin/articles/"+ids["unpublish"], form), http.StatusBadGateway)
	expectStatus(t, admB.postForm("/admin/articles/"+ids["trash"]+"/delete", nil), http.StatusBadGateway)
	for name, id := range ids {
		if got := remoteFingerprint(t, a, id); got != before[id] {
			t.Errorf("%s: PC B changed the article that was moved to another category: %+v", name, a.remote.mustGetArticle(id))
		}
		expectArticleCategory(t, a.remote.testEnv, name+", server", id, "news")
	}
	if got := choicesIn(t, articleWarning(t, openArticle(t, b, admB, ids["publish"]))); !slices.Equal(got, []string{compareVersions}) {
		t.Errorf("choices for the article that was not sent = %q", got)
	}
}

// 編集中（送っていない変更あり）の記事のカテゴリがほかの PC で改名・消去されても、食い違いにならずに送れる。送れずに待っている
// 操作（ゴミ箱への移動）も同じ。
func TestCategorySyncOtherPCKeepsUnsentEdits(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", ""))
	createCategoryOnPC(t, admA, categoryValues("古い話", "old", ""))
	pushToServer(t, admA)
	ids := map[string]string{}
	for _, name := range []string{"news", "old", "trash"} {
		category := name
		if name == "trash" {
			category = "old"
		}
		ids[name] = savePCArticle(t, a, admA, "", "記事 "+name, "post-"+name, category, "publish")
	}
	b, admB := joinPC(t, a)
	syncPC(t, b)
	for _, id := range ids {
		if _, err := b.local.db.Exec(`UPDATE articles SET content_markdown = '送っていない編集', version = version + 1 WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}
	s := b.local.server
	destination, ok := s.remoteDestination(s.loadRemoteConfig())
	if !ok {
		t.Fatal("not connected")
	}
	item := remoteTrashItem(b.local.mustGetArticle(ids["trash"]), false)
	if _, err := b.local.db.Exec(`UPDATE articles SET status = ? WHERE id = ?`, article.StatusDeleted, ids["trash"]); err != nil {
		t.Fatal(err)
	}
	s.recordRemoteArticleResult(destination, item, &remoteError{Code: remoteCodeUnreachable})

	editCategoryOnPC(t, admA, a.local.db, "news", categoryValues("ニュース", "news", ""))
	deleteCategoryOnPC(t, admA, a.local.db, "old")
	pushToServer(t, admA)
	syncPC(t, b)
	for _, name := range []string{"news", "old"} {
		if got, want := b.local.mustGetArticle(ids[name]).RemoteFingerprint, remoteFingerprint(t, b, ids[name]); got != want {
			t.Errorf("article %s would conflict: baseline %s, server %s", name, got, want)
		}
	}
	savePCArticle(t, b, admB, ids["news"], "編集を送る", "post-news", "news", "publish")
	savePCArticle(t, b, admB, ids["old"], "編集を送る2", "post-old", "uncategorized", "publish")
	pushToServer(t, admB)
	if items := s.remoteDirtyArticles(); len(items) != 0 {
		t.Errorf("pending actions = %+v", items)
	}
	if got := a.remote.getArticle(ids["trash"]).Status; got != article.StatusDeleted {
		t.Errorf("status of the trashed article on the public server = %q", got)
	}
	expectCategories(t, a.remote.db, categoryLine("news", "ニュース", "", "", ""))
}

// PC B で変えてまだ反映していないカテゴリは上書きしない。A も変えていた・消していたら、反映するときに、カテゴリ1つにつき1回、どちらに
// するかを尋ね、違う項目だけを並べて見せる（受け取る前に反映しても同じ）。
func TestCategorySyncOtherPCKeepsPendingChanges(t *testing.T) {
	t.Parallel()
	for name, syncFirst := range map[string]bool{"sync before the push": true, "push before the sync": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, admA := newCategoryEnv(t)
			createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", "前の説明"))
			createCategoryOnPC(t, admA, categoryValues("古い話", "old", ""))
			createCategoryOnPC(t, admA, categoryValues("消す", "gone", ""))
			pushToServer(t, admA)
			b, admB := joinPC(t, a)
			syncPC(t, b)

			editCategoryOnPC(t, admB, b.local.db, "news", categoryValues("お知らせ", "news", "PC B の説明"))
			editCategoryOnPC(t, admB, b.local.db, "old", categoryValues("昔の話", "old", "PC B で直した"))
			deleteCategoryOnPC(t, admB, b.local.db, "gone")
			editCategoryOnPC(t, admA, a.local.db, "news", categoryValues("ニュース", "news", "前の説明"))
			deleteCategoryOnPC(t, admA, a.local.db, "old")
			pushToServer(t, admA)

			if syncFirst {
				syncPC(t, b)
				expectCategories(t, b.local.db, categoryLine("news", "お知らせ", "PC B の説明", "", ""), categoryLine("old", "昔の話", "PC B で直した", "", ""))
				expectDirty(t, b, "category")
			}
			conflicts := pushResult(t, admB, nil, http.StatusConflict).Conflicts
			if got := conflictLabels(conflicts); !slices.Equal(got, []string{"カテゴリ「ニュース」", "カテゴリ「昔の話」"}) {
				t.Fatalf("conflicts = %q", got)
			}
			if server, local := conflicts[0].Server.Text, conflicts[0].Local.Text; server != "名前：ニュース\n説明：前の説明" || local != "名前：お知らせ\n説明：PC B の説明" {
				t.Errorf("the choice shows %q and %q", server, local)
			}
			if server, local := conflicts[1].Server.Text, conflicts[1].Local.Text; server != "削除した" || local != "残っている" {
				t.Errorf("the choice about the deleted category shows %q and %q", server, local)
			}
			pushResult(t, admB, choose(conflicts, "カテゴリ「ニュース」"), http.StatusOK)
			syncPC(t, b)
			want := []string{categoryLine("news", "ニュース", "前の説明", "", ""), categoryLine("old", "昔の話", "PC B で直した", "", "")}
			expectDirty(t, b, "")
			expectCategories(t, a.remote.db, want...)
			expectCategories(t, b.local.db, want...)
			syncPC(t, a)
			expectCategories(t, a.local.db, want...)
			expectDirty(t, a, "")
		})
	}
}

// ほかの PC で消したカテゴリに、この PC だけの下書きがあれば、公開サーバーに無いカテゴリとして残す（公開サーバーの記事は未分類へ
// 移る）。その下書きを送ると、公開サーバーにもカテゴリができる。ゴミ箱の下書きだけなら残さない。
func TestCategorySyncDeletedCategoryWithLocalDrafts(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	createCategoryOnPC(t, admA, categoryValues("研究", "research", "説明"))
	createCategoryOnPC(t, admA, categoryValues("旅行", "travel", ""))
	pushToServer(t, admA)
	live := savePCArticle(t, a, admA, "", "公開中の記事", "live", "research", "publish")
	b, admB := joinPC(t, a)
	syncPC(t, b)
	draft := seedDraftOnPC(t, b, "PC B だけの下書き", "local-draft", "research")
	trashed := seedDraftOnPC(t, b, "捨てた下書き", "trashed", "travel")
	if err := b.local.server.articles.SoftDelete(trashed); err != nil {
		t.Fatal(err)
	}

	deleteCategoryOnPC(t, admA, a.local.db, "research")
	deleteCategoryOnPC(t, admA, a.local.db, "travel")
	pushToServer(t, admA)
	syncPC(t, b)
	kept := categoryLine("research", "研究", "説明", "", "")
	expectCategories(t, b.local.db, kept)
	expectArticleCategory(t, b.local, "PC B", draft, "research")
	expectArticleCategory(t, b.local, "PC B", live, "uncategorized")
	expectArticleCategory(t, b.local, "PC B", trashed, "uncategorized")
	expectInSync(t, b, live)
	expectDirty(t, b, "category")
	expectCategories(t, a.remote.db)

	savePCArticle(t, b, admB, draft, "PC B の記事になった", "local-draft", "research", "publish")
	expectCategories(t, a.remote.db, kept)
	expectArticleCategory(t, a.remote.testEnv, "server", draft, "research")
	expectArticleCategory(t, a.remote.testEnv, "server", live, "uncategorized")
	expectInSync(t, b, draft)
	expectDirty(t, b, "")
	syncPC(t, a)
	expectCategories(t, a.local.db, kept)
}

// 記事を別のカテゴリへ移してから元のカテゴリを消す（よくある整理）と、ほかの PC でも記事は移した先に入り、元のカテゴリは残らない。
func TestCategorySyncReorganizedCategories(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	createCategoryOnPC(t, admA, categoryValues("メモ", "memo", ""))
	createCategoryOnPC(t, admA, categoryValues("日記", "diary", ""))
	pushToServer(t, admA)
	id := savePCArticle(t, a, admA, "", "移す記事", "moving", "memo", "publish")
	b, _ := joinPC(t, a)
	syncPC(t, b)

	savePCArticle(t, a, admA, id, "移した記事", "moving", "diary", "publish")
	deleteCategoryOnPC(t, admA, a.local.db, "memo")
	pushToServer(t, admA)
	syncPC(t, b)
	expectCategories(t, b.local.db, categoryLine("diary", "日記", "", "", ""))
	expectArticleCategory(t, b.local, "PC B", id, "diary")
	expectInSync(t, b, id)
	expectDirty(t, b, "")

	// 消して同じスラッグで作り直したカテゴリは、記事が付いてこない別のカテゴリとして届く。
	deleteCategoryOnPC(t, admA, a.local.db, "diary")
	createCategoryOnPC(t, admA, categoryValues("新しい日記", "diary", "作り直し"))
	pushToServer(t, admA)
	syncPC(t, b)
	expectCategories(t, b.local.db, categoryLine("diary", "新しい日記", "作り直し", "", ""))
	expectArticleCategory(t, b.local, "PC B", id, "uncategorized")
	expectInSync(t, b, id)
	expectDirty(t, b, "")
}

// 公開サーバーを前のバックアップに戻した・作り直したときは、消したとは扱わない。公開サーバーの連番が別のカテゴリに使われても、同じ
// カテゴリと誤らず、PC のカテゴリは公開サーバーに無いカテゴリとして残り、もう一度反映すれば元に戻る。同じスラッグのカテゴリは、
// 作り直されていても1つにする。
func TestCategorySyncRestoredServer(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", "新着情報"))
	createCategoryOnPC(t, admA, categoryValues("研究", "research", ""))
	pushToServer(t, admA)
	id := savePCArticle(t, a, admA, "", "お知らせの記事", "news-post", "news", "publish")
	b, _ := joinPC(t, a)
	syncPC(t, b)

	// 2つのカテゴリを作る前のバックアップに戻し、その後に、ほかの人が同じ連番の別のカテゴリと、同じスラッグのカテゴリを作った。
	news, research := categoryID(t, a.remote.db, "news"), categoryID(t, a.remote.db, "research")
	for _, q := range []string{`DELETE FROM articles`, `DELETE FROM categories WHERE slug <> 'uncategorized'`} {
		if _, err := a.remote.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.remote.db.Exec(`INSERT INTO categories (id, name, slug) VALUES (?, '旅行', 'travel'), (?, '研究', 'research')`, news, research+10); err != nil {
		t.Fatal(err)
	}
	syncPC(t, a)
	want := []string{categoryLine("news", "お知らせ", "新着情報", "", ""), categoryLine("research", "研究", "", "", ""), categoryLine("travel", "旅行", "", "", "")}
	expectCategories(t, a.local.db, want...)
	expectArticleCategory(t, a.local, "PC A", id, "news")
	expectDirty(t, a, "category")
	pushToServer(t, admA)
	expectDirty(t, a, "")
	expectCategories(t, a.remote.db, want...)
	syncPC(t, b)
	expectCategories(t, b.local.db, want...)
	expectDirty(t, b, "")
}

// 2台で別々に作ったカテゴリがぶつかったときは、公開サーバーのカテゴリを変えない。同じスラッグなら1つのカテゴリにし（内容が違えば
// 反映するときに尋ねる）、名前だけが同じなら、まだ反映していない PC のカテゴリの名前を変える。
func TestCategorySyncCollidingCategories(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	b, admB := joinPC(t, a)
	syncPC(t, b)

	createCategoryOnPC(t, admB, categoryValues("研究", "kenkyu", "PC B の研究"))
	createCategoryOnPC(t, admB, categoryValues("旅の記録", "travel", ""))
	draft := seedDraftOnPC(t, b, "旅の下書き", "trip", "travel")
	createCategoryOnPC(t, admA, categoryValues("研究", "research", ""))
	createCategoryOnPC(t, admA, categoryValues("旅行", "travel", "PC A の旅行"))
	pushToServer(t, admA)

	syncPC(t, b)
	want := []string{categoryLine("kenkyu", "研究 (kenkyu)", "PC B の研究", "", ""), categoryLine("research", "研究", "", "", ""),
		categoryLine("travel", "旅の記録", "", "", "")}
	expectCategories(t, b.local.db, want...)
	expectArticleCategory(t, b.local, "PC B", draft, "travel")
	expectDirty(t, b, "category")
	pushChoosingThisPC(t, admB, "カテゴリ「旅行」")
	expectDirty(t, b, "")
	expectCategories(t, a.remote.db, want...)
	syncPC(t, a)
	expectCategories(t, a.local.db, want...)
	expectDirty(t, a, "")
}

// 公開サーバーにあるカテゴリを消して同じスラッグで作り直し、反映の前に記事を送っても、記事は新しいカテゴリに入る。
func TestCategorySyncReusesFreedSlug(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	createCategoryOnPC(t, adm, categoryValues("催し", "events", ""))
	pushToServer(t, adm)
	first := savePCArticle(t, e, adm, "", "前からの記事", "first", "events", "publish")

	deleteCategoryOnPC(t, adm, e.local.db, "events")
	createCategoryOnPC(t, adm, categoryValues("行事", "events", ""))
	second := savePCArticle(t, e, adm, "", "新しい行事", "second", "events", "publish")
	pushToServer(t, adm)
	expectDirty(t, e, "")
	for _, db := range []*sqlx.DB{e.remote.db, e.local.db} {
		expectCategories(t, db, categoryLine("events", "行事", "", "", ""))
	}
	for id, category := range map[string]string{first: "uncategorized", second: "events"} {
		expectArticleCategory(t, e.remote.testEnv, "server", id, category)
		expectInSync(t, e, id)
	}
}

// remoteAnswerProxy は PC と公開サーバーの間に入り、操作 action の応答を作ってから PC に渡すまでの間に during を呼ぶ。
func remoteAnswerProxy(t *testing.T, e *remoteEnv, action string, during func()) {
	t.Helper()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		rec := httptest.NewRecorder()
		e.remote.server.Handler().ServeHTTP(rec, r)
		if bytes.Contains(body, []byte(`"action":"`+action+`"`)) {
			during()
		}
		maps.Copy(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	onCleanup(t, proxy.Close)
	cfg := e.local.server.loadRemoteConfig()
	cfg.URL = proxy.URL
	if err := e.local.server.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
}

// 一覧を読んでいる間に反映・送信したカテゴリを、読み終わった古い一覧で戻さない。
func TestCategorySyncIgnoresOutdatedList(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	var during func()
	remoteAnswerProxy(t, e, SyncActionFetchPublished, func() {
		if run := during; run != nil {
			during = nil
			run()
		}
	})
	createCategoryOnPC(t, adm, categoryValues("お知らせ", "news", ""))
	pushToServer(t, adm)
	pushed := false
	during = func() {
		editCategoryOnPC(t, adm, e.local.db, "news", categoryValues("ニュース", "news", ""))
		pushToServer(t, adm)
		pushed = true
	}
	syncPC(t, e)
	want := categoryLine("news", "ニュース", "", "", "")
	expectCategories(t, e.local.db, want)
	syncPC(t, e)
	expectCategories(t, e.local.db, want)
	expectCategories(t, e.remote.db, want)
	expectDirty(t, e, "")
	if !pushed {
		t.Fatal("the list was not requested")
	}
}

// 書き手の PC にも、公開サーバーの管理画面でのカテゴリの変更が届く。
func TestCategorySyncReachesWriterPC(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "yamada", auth.RoleWriter)
	news := seedCategory(t, e.remote.db, "お知らせ", "news", "")
	id := seedArticle(t, e.remote.db, article.Article{Title: "公開中", Slug: "live", Status: article.StatusPublished, CategoryID: news, PublishedAt: ago(time.Hour)})
	seedArticle(t, e.remote.db, article.Article{Title: "ほかの人の下書き", Slug: "secret", Status: article.StatusDraft, CategoryID: news})
	sync := func() {
		t.Helper()
		if res, err := e.local.server.SyncPublishedFromRemote(t.Context(), authUser(studentA)); err != nil || len(res.Failed)+len(res.Kept) != 0 {
			t.Fatalf("published sync = %+v, %v", res, err)
		}
	}
	sync()
	root := e.remote.loggedIn(admin)
	editCategoryOnPC(t, root, e.remote.db, "news", categoryValues("ニュース", "news", ""))
	sync()
	expectCategories(t, e.local.db, categoryLine("news", "ニュース", "", "", ""))
	expectInSync(t, e, id)
	deleteCategoryOnPC(t, root, e.remote.db, "news")
	sync()
	expectCategories(t, e.local.db)
	expectArticleCategory(t, e.local, "PC", id, "uncategorized")
	expectInSync(t, e, id)
	expectDirty(t, e, "")
	if n := e.local.countRows(`SELECT COUNT(*) FROM articles`); n != 1 {
		t.Errorf("the PC has %d articles, want only the published one", n)
	}
}

// 接続をやめてつなぎ直した PC は、その間に公開サーバーで消したカテゴリを復活させない。先に同期しても反映しても同じで、公開サーバーに
// あった記事は未分類へ移る。この PC だけの記事が入っていれば、別の新しいカテゴリとして残り、反映すると届く。
func TestCategorySyncReconnectedPCKeepsCategoryDeleted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		syncFirst, drafts bool
	}{{"sync first", true, false}, {"push first", false, false}, {"sync first with a local draft", true, true}, {"push first with a local draft", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			a, admA := newCategoryEnv(t)
			createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", ""))
			id := savePCArticle(t, a, admA, "", "公開した記事", "live", "news", "publish")
			pushToServer(t, admA)
			uid := categoryUID(t, a.remote.db, "news")
			b, admB := joinPC(t, a)
			syncPC(t, b)
			var draft string
			if tc.drafts {
				draft = seedDraftOnPC(t, b, "PC B だけの下書き", "only-b", "news")
			}
			cfg := b.local.server.loadRemoteConfig()
			if err := b.local.server.saveRemoteConfig(remoteConfig{}); err != nil {
				t.Fatal(err)
			}
			deleteCategoryOnPC(t, admA, a.local.db, "news")
			pushToServer(t, admA)
			expectCategories(t, a.remote.db)
			if err := b.local.server.saveRemoteConfig(cfg); err != nil {
				t.Fatal(err)
			}

			if tc.syncFirst {
				syncPC(t, b)
			} else {
				pushToServer(t, admB)
			}
			expectCategories(t, a.remote.db)
			expectArticleCategory(t, b.local, "PC B", id, "uncategorized")
			expectInSync(t, b, id)
			if !tc.drafts {
				expectCategories(t, b.local.db)
				expectDirty(t, b, "")
				return
			}
			expectArticleCategory(t, b.local, "PC B", draft, "news")
			expectDirty(t, b, "category")
			pushToServer(t, admB)
			expectDirty(t, b, "")
			syncPC(t, a)
			for _, db := range []*sqlx.DB{a.remote.db, a.local.db, b.local.db} {
				expectCategories(t, db, categoryLine("news", "お知らせ", "", "", ""))
				if got := categoryUID(t, db, "news"); got == uid {
					t.Error("the deleted category came back with the same id")
				}
			}
			expectArticleCategory(t, a.remote.testEnv, "public server", id, "uncategorized")
		})
	}
}

// 接続をやめている間に、この PC でも公開サーバーでも同じカテゴリを消していた。つなぎ直すと、送っていない変更のある記事も、公開サーバー
// での変更と食い違わずに送れる。
func TestCategorySyncDeletedOnBothSidesWhileDisconnected(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", ""))
	id := savePCArticle(t, a, admA, "", "公開した記事", "live", "news", "publish")
	b, admB := joinPC(t, a)
	syncPC(t, b)
	cfg := b.local.server.loadRemoteConfig()
	if err := b.local.server.saveRemoteConfig(remoteConfig{}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.local.db.Exec(`UPDATE articles SET title = 'B で書き直した' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	deleteCategoryOnPC(t, admB, b.local.db, "news")
	deleteCategoryOnPC(t, admA, a.local.db, "news")
	pushToServer(t, admA)
	if err := b.local.server.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	syncPC(t, b)
	expectDirty(t, b, "")
	if got, want := b.local.mustGetArticle(id).RemoteFingerprint, remoteFingerprint(t, b, id); got != want {
		t.Errorf("baseline = %s, server %s", got, want)
	}
	if n := b.local.countRows(`SELECT COUNT(*) FROM deleted_categories`); n != 0 {
		t.Errorf("PC B still asks about %d deleted categories", n)
	}
	savePCArticle(t, b, admB, id, "B で書き直した", "live", "uncategorized", "publish")
	expectInSync(t, b, id)
}

// 接続をやめている間にこの PC だけで消したカテゴリは、公開サーバーにあれば、つなぎ直すと戻る（記録が無く、公開サーバーのどのカテゴリを
// 消したのか確かめられないので、ほかの人のカテゴリを消さない）。先に同期しても反映しても同じで、もう一度消せば公開サーバーからも消える。
func TestCategorySyncDeletedWhileDisconnectedComesBack(t *testing.T) {
	t.Parallel()
	for name, syncFirst := range map[string]bool{"sync first": true, "push first": false} {
		t.Run(name, func(t *testing.T) {
			a, admA := newCategoryEnv(t)
			createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", ""))
			id := savePCArticle(t, a, admA, "", "公開した記事", "live", "news", "publish")
			pushToServer(t, admA)
			uid := categoryUID(t, a.remote.db, "news")
			b, admB := joinPC(t, a)
			syncPC(t, b)
			cfg := b.local.server.loadRemoteConfig()
			if err := b.local.server.saveRemoteConfig(remoteConfig{}); err != nil {
				t.Fatal(err)
			}
			deleteCategoryOnPC(t, admB, b.local.db, "news")
			if err := b.local.server.saveRemoteConfig(cfg); err != nil {
				t.Fatal(err)
			}

			if syncFirst {
				syncPC(t, b)
			} else {
				pushToServer(t, admB)
			}
			for _, db := range []*sqlx.DB{b.local.db, a.remote.db} {
				expectCategories(t, db, categoryLine("news", "お知らせ", "", "", ""))
				if got := categoryUID(t, db, "news"); got != uid {
					t.Errorf("category id = %s, want %s", got, uid)
				}
			}
			expectArticleCategory(t, a.remote.testEnv, "public server", id, "news")
			expectDirty(t, b, "")

			deleteCategoryOnPC(t, admB, b.local.db, "news")
			expectDirty(t, b, "category")
			pushToServer(t, admB)
			for _, db := range []*sqlx.DB{b.local.db, a.remote.db} {
				expectCategories(t, db)
			}
			expectArticleCategory(t, a.remote.testEnv, "public server", id, "uncategorized")
			expectDirty(t, b, "")
			expectInSync(t, b, id)
		})
	}
}

// openCategory は PC のカテゴリ slug の編集画面を開き、変えた欄 changes だけを直して保存する関数を返す。
func openCategory(t *testing.T, e *remoteEnv, adm *client, slug string) (save func(changes url.Values)) {
	t.Helper()
	path := categorySettingsPath + "/" + strconv.FormatInt(categoryID(t, e.local.db, slug), 10) + "/edit"
	page := openSettings(t, adm, path)
	return func(changes url.Values) {
		t.Helper()
		postOpenedForm(t, adm, page, path, changes)
	}
}

// カテゴリの編集画面を開いている間に、もう1台が説明と英語の欄を空にしても、名前だけを直した保存では前の文が戻らない。
func TestStaleCategoryScreenKeepsClearedFields(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	saveGeneral(t, admA, url.Values{settingMultilingualEnabled: {"1"}})
	// 改行は、ブラウザから送ると CRLF になる。画面から保存した説明も、AI アプリなどが改行を LF で書いた説明も、触らなければ変えたことに
	// ならない。
	createCategoryOnPC(t, admA, fullCategoryValues("お知らせ", "news", "案内\r\n2行目", "News", "Notice\r\nline 2"))
	if _, _, _, err := a.local.server.createCategory(t.Context(), categoryForm{Name: "行事", Slug: "events", Description: "案内\n2行目"}); err != nil {
		t.Fatal(err)
	}
	pushToServer(t, admA)
	b, admB := joinPC(t, a)
	syncPC(t, b)

	saveNews, saveEvents := openCategory(t, b, admB, "news"), openCategory(t, b, admB, "events")
	openCategory(t, a, admA, "news")(url.Values{"description": {""}, "name_en": {""}, "description_en": {""}})
	openCategory(t, a, admA, "events")(url.Values{"description": {""}})
	pushToServer(t, admA)
	syncPC(t, b)
	saveNews(url.Values{"name": {"ニュース"}})
	saveEvents(url.Values{"name": {"イベント"}})
	want := []string{categoryLine("events", "イベント", "", "", ""), categoryLine("news", "ニュース", "", "", "")}
	expectCategories(t, b.local.db, want...)
	pushToServer(t, admB)
	expectCategories(t, a.remote.db, want...)
	syncPC(t, a)
	expectCategories(t, a.local.db, want...)
	expectDirty(t, a, "")
	expectDirty(t, b, "")
}

// 開いている間にもう1台が変えた欄を、取り込んだ内容を見ないまま変えて保存したら、反映するときに尋ねる。片方が空にした欄も同じ。
func TestStaleCategoryScreenAsksAboutTheSameField(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ theirs, mine string }{
		"the other PC cleared it": {"", "案内（改訂）"}, "this PC cleared it": {"案内（改訂）", ""}, "both changed it": {"案内 1", "案内 2"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, admA := newCategoryEnv(t)
			createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", "案内"))
			pushToServer(t, admA)
			b, admB := joinPC(t, a)
			syncPC(t, b)

			save := openCategory(t, b, admB, "news")
			openCategory(t, a, admA, "news")(url.Values{"description": {tc.theirs}})
			pushToServer(t, admA)
			syncPC(t, b)
			save(url.Values{"description": {tc.mine}})
			theirs, mine := categoryLine("news", "お知らせ", tc.theirs, "", ""), categoryLine("news", "お知らせ", tc.mine, "", "")
			syncPC(t, b) // 反映する前の取り込みで、この PC の変更は消えない。
			expectCategories(t, b.local.db, mine)
			expectDirty(t, b, remoteDirtyCategory)
			conflicts := pushResult(t, admB, nil, http.StatusConflict).Conflicts
			if len(conflicts) != 1 || conflicts[0].Key != conflictCategory+categoryUID(t, b.local.db, "news") {
				t.Fatalf("conflicts = %+v, want only the category", conflicts)
			}
			expectCategories(t, a.remote.db, theirs)
			pushResult(t, admB, choose(conflicts), http.StatusOK)
			expectCategories(t, a.remote.db, mine)
			expectDirty(t, b, "")
		})
	}
}

// 公開サーバーの応答を待っている間に接続先を変えたら、前の公開サーバーの応答から何も記録しない。
func TestAnswerOfPreviousServerIsNotRecorded(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		action string
		run    func(t *testing.T, e *remoteEnv, adm *client)
	}{
		"settings": {SyncActionFetchSettings, func(t *testing.T, e *remoteEnv, _ *client) {
			if err := e.local.server.SyncSettingsFromRemote(t.Context()); !errors.Is(err, errRemoteChanged) {
				t.Errorf("pull = %v, want errRemoteChanged", err)
			}
		}},
		"articles": {SyncActionFetchPublished, func(t *testing.T, e *remoteEnv, _ *client) {
			if _, err := e.local.server.SyncPublishedFromRemote(t.Context(), authUser(admin)); !errors.Is(err, errRemoteChanged) {
				t.Errorf("sync = %v, want errRemoteChanged", err)
			}
		}},
		"push": {SyncActionSyncSettings, func(t *testing.T, e *remoteEnv, adm *client) {
			if got := pushResult(t, adm, nil, http.StatusConflict); got.Message != i18n.Translate("ja", "remote_error_server_changed") {
				t.Errorf("push = %+v", got)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, adm := newCategoryEnv(t)
			if err := upsertSetting(e.remote.db, "copyright", "(c) 前の公開サーバー"); err != nil {
				t.Fatal(err)
			}
			next, called := newSyncEnv(t), false
			remoteAnswerProxy(t, e, tc.action, func() {
				if called {
					return
				}
				called = true
				cfg := remoteConfig{URL: next.srv.URL, SyncPath: next.server.cfg.SyncAPIPath, Token: next.token("root", auth.RoleAdmin)}
				if err := e.local.server.saveRemoteConfig(cfg); err != nil {
					t.Error(err)
				}
			})
			copyright := "(未設定)"
			if name == "push" { // 反映するのは、比べ終えた PC。
				if err := e.local.server.SyncSettingsFromRemote(t.Context()); err != nil {
					t.Fatal(err)
				}
				copyright = "(c) 前の公開サーバー"
			}
			changeSetting(t, e.local.server, "site_name", "新聞部")
			tc.run(t, e, adm)
			if !called {
				t.Fatalf("no %s request", tc.action)
			}
			if e.local.server.remoteSync.hasCompared(remoteJobSettingsPull) {
				t.Error("the answer of the previous server counts as compared with the new one")
			}
			if n := e.local.countRows(`SELECT COUNT(*) FROM remote_settings`); n != 0 {
				t.Errorf("%d settings are recorded for the new server", n)
			}
			expectSettings(t, "PC", e.local, map[string]string{"site_name": "新聞部", "copyright": copyright})
		})
	}
}

// 最後にそろった内容が分からないカテゴリ（前の版から上げた・つないだばかり）は、公開サーバーの内容が消えるときだけ尋ねる。この PC に
// 足りない内容は公開サーバーから受け取り、公開サーバーに足りない内容は、尋ねずに送る。
func TestCategorySyncAsksOnlyWhenContentWouldBeLost(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		server, local string // 公開サーバーとこの PC の説明。
		want          string
		dirty, asks   bool
	}{
		"same":                    {server: "案内", local: "案内", want: "案内"},
		"only on the server":      {server: "案内", want: "案内"},
		"only on this PC":         {local: "案内", want: "案内", dirty: true},
		"different on both sides": {server: "案内", local: "ご案内", want: "ご案内", dirty: true, asks: true},
	} {
		for _, syncFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, sync first %t", name, syncFirst), func(t *testing.T) {
				t.Parallel()
				e, adm := newCategoryEnv(t)
				seedCategory(t, e.remote.db, "お知らせ", "news", tc.server)
				seedCategory(t, e.local.db, "お知らせ", "news", tc.local)
				if syncFirst {
					syncPC(t, e)
					want := ""
					if tc.dirty {
						want = "category"
					}
					expectDirty(t, e, want)
				}
				if tc.asks {
					pushChoosingThisPC(t, adm, "カテゴリ「お知らせ」")
				} else {
					pushToServer(t, adm)
				}
				expectDirty(t, e, "")
				for _, db := range []*sqlx.DB{e.remote.db, e.local.db} {
					expectCategories(t, db, categoryLine("news", "お知らせ", tc.want, "", ""))
				}
			})
		}
	}
}
