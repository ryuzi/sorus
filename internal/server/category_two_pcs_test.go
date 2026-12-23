package server

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// PC A で変えた・足した・消したカテゴリは、PC B の定期の同期で届く。写した記事は「送っていない変更あり」にならず、サイト構成の
// リンクも直り、B で続けて編集して公開できる。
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
	structure := func(slug string) SiteStructure {
		return SiteStructure{Menu: []MenuItem{{Type: MenuItemCategory, Target: slug}, {Type: MenuItemURL, Label: "英語", Target: "/en/categories/" + slug}},
			FrontSections: []FrontSection{{Type: FrontSectionArticleList, ArticleTag: slug}}}
	}
	if err := b.local.server.saveSiteStructure(t.Context(), structure("news")); err != nil {
		t.Fatal(err)
	}

	editCategoryOnPC(t, admA, a.local.db, "news", fullCategoryValues("ニュース", "topics", "話題", "Topics", "Our topics"))
	deleteCategoryOnPC(t, admA, a.local.db, "old")
	createCategoryOnPC(t, admA, fullCategoryValues("催し", "events", "", "Events", ""))
	pushToServer(t, admA)
	expectDirty(t, a, "")

	syncPC(t, b)
	want := []string{categoryLine("events", "催し", "", "Events", ""), categoryLine("topics", "ニュース", "話題", "Topics", "Our topics")}
	expectCategories(t, b.local.db, want...)
	expectArticleCategory(t, b.local, "PC B", news, "topics")
	expectArticleCategory(t, b.local, "PC B", old, "uncategorized")
	for _, id := range []string{news, old} {
		expectInSync(t, b, id)
	}
	expectDirty(t, b, "structure") // PC B で変えて、まだ反映していないサイト構成。
	if got, want := mustJSON(t, b.local.server.loadSiteStructure(t.Context()).Menu), mustJSON(t, structure("topics").Menu); got != want {
		t.Errorf("menu on PC B = %s, want %s", got, want)
	}
	if got := b.local.server.loadSiteStructure(t.Context()).FrontSections[0].ArticleTag; got != "topics" {
		t.Errorf("article_tag on PC B = %q", got)
	}
	if res := syncPC(t, b); len(res.Received) != 0 || len(res.Kept) != 0 {
		t.Errorf("the next sync = %+v, want no changes", res)
	}

	savePCArticle(t, b, admB, news, "PC B で直した", "news-post", "topics", "publish")
	savePCArticle(t, b, admB, old, "PC B で直した2", "old-post", "uncategorized", "publish")
	pushToServer(t, admB)
	expectCategories(t, a.remote.db, want...)
	expectCategories(t, a.local.db, want...)
}

// 改名・消去を受け取る前の PC B が記事を送っても、改名は今のカテゴリに入り、消したカテゴリは作り直されない。どちらも食い違いに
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

	editCategoryOnPC(t, admA, a.local.db, "news", categoryValues("ニュース", "topics", ""))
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
	want := categoryLine("topics", "ニュース", "", "", "")
	check := func(when string) {
		t.Helper()
		expectCategories(t, a.remote.db, want)
		for _, id := range []string{renamed, freshNews} {
			expectArticleCategory(t, a.remote.testEnv, when+", server", id, "topics")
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
	expectArticleCategory(t, b.local, "PC B", freshNews, "topics")
	expectDirty(t, b, "")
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

	editCategoryOnPC(t, admA, a.local.db, "news", categoryValues("ニュース", "topics", ""))
	deleteCategoryOnPC(t, admA, a.local.db, "old")
	pushToServer(t, admA)
	syncPC(t, b)
	for _, name := range []string{"news", "old"} {
		if got, want := b.local.mustGetArticle(ids[name]).RemoteFingerprint, remoteFingerprint(t, b, ids[name]); got != want {
			t.Errorf("article %s would conflict: baseline %s, server %s", name, got, want)
		}
	}
	savePCArticle(t, b, admB, ids["news"], "編集を送る", "post-news", "topics", "publish")
	savePCArticle(t, b, admB, ids["old"], "編集を送る2", "post-old", "uncategorized", "publish")
	pushToServer(t, admB)
	if items := s.remoteDirtyArticles(); len(items) != 0 {
		t.Errorf("pending actions = %+v", items)
	}
	if got := a.remote.getArticle(ids["trash"]).Status; got != article.StatusDeleted {
		t.Errorf("status of the trashed article on the public server = %q", got)
	}
	expectCategories(t, a.remote.db, categoryLine("topics", "ニュース", "", "", ""))
}

// PC B で変えてまだ反映していないカテゴリは上書きしない。B が変えていない項目は A の変更を受け取り、B の反映でも古い値に戻らない
// （受け取る前に反映しても同じ）。A が消したカテゴリを B で変えていれば、反映するときにどちらにするかを尋ねる。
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
			editCategoryOnPC(t, admA, a.local.db, "news", categoryValues("ニュース", "topics", "前の説明"))
			deleteCategoryOnPC(t, admA, a.local.db, "old")
			pushToServer(t, admA)

			if syncFirst {
				syncPC(t, b)
				expectCategories(t, b.local.db, categoryLine("old", "昔の話", "PC B で直した", "", ""), categoryLine("topics", "ニュース", "PC B の説明", "", ""))
				expectDirty(t, b, "category")
			}
			pushChoosingThisPC(t, admB, "カテゴリ「昔の話」")
			syncPC(t, b)
			want := []string{categoryLine("old", "昔の話", "PC B で直した", "", ""), categoryLine("topics", "ニュース", "PC B の説明", "", "")}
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

// ほかの PC の改名をまだ受け取っていない PC がサイト構成を反映しても、公開サーバーのリンクは今のスラッグを指し、その PC のリンクも直る。
func TestCategorySyncStalePCPushesStructure(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", ""))
	pushToServer(t, admA)
	b, admB := joinPC(t, a)
	syncPC(t, b)
	if err := b.local.server.saveSiteStructure(t.Context(), SiteStructure{Menu: []MenuItem{{Type: MenuItemCategory, Target: "news"}}}); err != nil {
		t.Fatal(err)
	}
	editCategoryOnPC(t, admA, a.local.db, "news", categoryValues("お知らせ", "topics", ""))
	pushToServer(t, admA)
	pushToServer(t, admB)
	for where, s := range map[string]*Server{"PC B": b.local.server, "public server": a.remote.server} {
		if got := s.loadSiteStructure(t.Context()).Menu[0].Target; got != "topics" {
			t.Errorf("the menu of %s links to %q", where, got)
		}
	}
	expectCategories(t, b.local.db, categoryLine("topics", "お知らせ", "", "", ""))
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

// 2台で別々に作ったカテゴリがぶつかったときは、公開サーバーのカテゴリを変えない。同じスラッグなら1つのカテゴリにし（PC で空の項目は
// 公開サーバーの値にする）、名前だけが同じなら、まだ反映していない PC のカテゴリの名前を変える。まだ反映していない改名先のスラッグが先に使われたら、改名した方に番号を付ける。
func TestCategorySyncCollidingCategories(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", ""))
	pushToServer(t, admA)
	b, admB := joinPC(t, a)
	syncPC(t, b)

	createCategoryOnPC(t, admB, categoryValues("研究", "kenkyu", "PC B の研究"))
	createCategoryOnPC(t, admB, categoryValues("旅の記録", "travel", ""))
	draft := seedDraftOnPC(t, b, "旅の下書き", "trip", "travel")
	if err := b.local.server.saveSiteStructure(t.Context(), SiteStructure{Menu: []MenuItem{{Type: MenuItemCategory, Target: "news"}}}); err != nil {
		t.Fatal(err)
	}
	editCategoryOnPC(t, admB, b.local.db, "news", categoryValues("ニュース", "topics", ""))
	createCategoryOnPC(t, admA, categoryValues("研究", "research", ""))
	createCategoryOnPC(t, admA, categoryValues("旅行", "travel", "PC A の旅行"))
	createCategoryOnPC(t, admA, categoryValues("話題", "topics", ""))
	pushToServer(t, admA)

	syncPC(t, b)
	expectCategories(t, b.local.db, categoryLine("kenkyu", "研究 (kenkyu)", "PC B の研究", "", ""), categoryLine("research", "研究", "", "", ""),
		categoryLine("topics", "話題", "", "", ""), categoryLine("topics-2", "ニュース", "", "", ""), categoryLine("travel", "旅の記録", "PC A の旅行", "", ""))
	if got := b.local.server.loadSiteStructure(t.Context()).Menu[0].Target; got != "topics-2" {
		t.Errorf("the menu on PC B links to %q", got)
	}
	expectArticleCategory(t, b.local, "PC B", draft, "travel")
	expectDirty(t, b, "category,structure")
	pushChoosingThisPC(t, admB, "カテゴリ「旅の記録」の名前")
	expectDirty(t, b, "")
	want := []string{categoryLine("kenkyu", "研究 (kenkyu)", "PC B の研究", "", ""), categoryLine("research", "研究", "", "", ""),
		categoryLine("topics", "話題", "", "", ""), categoryLine("topics-2", "ニュース", "", "", ""), categoryLine("travel", "旅の記録", "PC A の旅行", "", "")}
	expectCategories(t, a.remote.db, want...)
	if got := a.remote.server.loadSiteStructure(t.Context()).Menu[0].Target; got != "topics-2" {
		t.Errorf("the menu on the public server links to %q", got)
	}
	syncPC(t, a)
	expectCategories(t, a.local.db, want...)
	expectDirty(t, a, "")
}

// スラッグを変えて空いた前のスラッグで新しいカテゴリを作り、反映の前に記事を送っても、記事は新しいカテゴリに入る。
func TestCategorySyncReusesFreedSlug(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	createCategoryOnPC(t, adm, categoryValues("お知らせ", "news", ""))
	createCategoryOnPC(t, adm, categoryValues("催し", "events", ""))
	pushToServer(t, adm)
	first := savePCArticle(t, e, adm, "", "前からの記事", "first", "news", "publish")

	editCategoryOnPC(t, adm, e.local.db, "news", categoryValues("前のお知らせ", "archive", ""))
	deleteCategoryOnPC(t, adm, e.local.db, "events")
	createCategoryOnPC(t, adm, categoryValues("お知らせ", "news", "新しい方"))
	createCategoryOnPC(t, adm, categoryValues("行事", "events", ""))
	second := savePCArticle(t, e, adm, "", "新しいお知らせ", "second", "news", "publish")
	third := savePCArticle(t, e, adm, "", "新しい行事", "third", "events", "publish")
	pushToServer(t, adm)
	expectDirty(t, e, "")
	want := []string{categoryLine("archive", "前のお知らせ", "", "", ""), categoryLine("events", "行事", "", "", ""), categoryLine("news", "お知らせ", "新しい方", "", "")}
	expectCategories(t, e.remote.db, want...)
	expectCategories(t, e.local.db, want...)
	for id, category := range map[string]string{first: "archive", second: "news", third: "events"} {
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
		editCategoryOnPC(t, adm, e.local.db, "news", categoryValues("ニュース", "topics", ""))
		pushToServer(t, adm)
		pushed = true
	}
	syncPC(t, e)
	want := categoryLine("topics", "ニュース", "", "", "")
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
	editCategoryOnPC(t, root, e.remote.db, "news", categoryValues("ニュース", "topics", ""))
	sync()
	expectCategories(t, e.local.db, categoryLine("topics", "ニュース", "", "", ""))
	expectInSync(t, e, id)
	deleteCategoryOnPC(t, root, e.remote.db, "topics")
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
// あった記事は未分類へ移る。この PC だけの記事が入っていれば、別の新しいカテゴリとして残り、反映すると届く（反映は、先に比べてから送る）。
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
			if tc.syncFirst || !tc.drafts {
				expectCategories(t, a.remote.db)
			}
			expectArticleCategory(t, b.local, "PC B", id, "uncategorized")
			expectInSync(t, b, id)
			if !tc.drafts {
				expectCategories(t, b.local.db)
				expectDirty(t, b, "")
				return
			}
			expectArticleCategory(t, b.local, "PC B", draft, "news")
			if tc.syncFirst {
				expectDirty(t, b, "category")
				pushToServer(t, admB)
			}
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
			if len(conflicts) != 1 || conflicts[0].Key != conflictKey(conflictCategory, categoryUID(t, b.local.db, "news"), "description") {
				t.Fatalf("conflicts = %+v, want only the description", conflicts)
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
			if got := pushResult(t, adm, nil, http.StatusConflict); got.Message != i18n.Translate("ja", "remote_push_server_changed") {
				t.Errorf("push = %+v", got)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, adm := newCategoryEnv(t)
			if err := upsertSetting(e.remote.db, settingAIEnabled, "0"); err != nil {
				t.Fatal(err)
			}
			if err := upsertSetting(e.remote.db, "copyright", "(c) 前の公開サーバー"); err != nil {
				t.Fatal(err)
			}
			if err := e.local.server.setRemoteRevokeMCPPending(true); err != nil {
				t.Fatal(err)
			}
			next, called := newSyncEnv(t), false
			remoteAnswerProxy(t, e, tc.action, func() {
				if called {
					return
				}
				called = true
				cfg := remoteConfig{URL: next.srv.URL, SyncPath: next.server.cfg.SyncAPIPath, Token: next.token("root", auth.RoleAdmin)}
				if err := errors.Join(e.local.server.saveRemoteConfig(cfg), e.local.server.setRemoteRevokeMCPPending(true)); err != nil {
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
			if st := e.local.server.remoteAIStateSaved(); st != nil {
				t.Errorf("AI state of the new server = %+v, want unknown", *st)
			}
			if !e.local.server.remoteRevokeMCPPending() {
				t.Error("the request to revoke the AI apps on the new server is gone")
			}
			if n := e.local.countRows(`SELECT COUNT(*) FROM remote_settings`); n != 0 {
				t.Errorf("%d settings are recorded for the new server", n)
			}
			expectSettings(t, "PC", e.local, map[string]string{"site_name": "新聞部", "copyright": copyright})
		})
	}
}
