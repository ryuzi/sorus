package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
)

func TestOwnArticlesRetainCheckoutsAfterListTimeout(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	var stall atomic.Bool
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !stall.Load() {
			e.remote.server.Handler().ServeHTTP(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	onCleanup(t, slow.Close)
	cfg := e.local.server.loadRemoteConfig()
	cfg.URL = slow.URL
	if err := e.local.server.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	ids := map[article.Kind]string{}
	for _, kind := range []article.Kind{article.KindPost, article.KindPage} {
		id := seedArticle(t, e.remote.db, article.Article{Title: "引き継いだ " + string(kind), Kind: kind,
			Status: article.StatusDraft, ContentMarkdown: "本文", AuthorID: studentB.ID})
		expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/import", nil, nil), http.StatusOK)
		ids[kind] = id
	}
	stall.Store(true)
	for kind, id := range ids {
		start := time.Now()
		d := renderedPage[listData](t, e.local, ed, "/admin/articles?kind="+string(kind)+"&status=draft")
		if !d.RemoteListOffline || time.Since(start) < articleListSyncTimeout {
			t.Fatalf("expected the article list to time out after %v", articleListSyncTimeout)
		}
		if !slices.Equal(listRowIDs(d), []string{id}) || kindTabCount(d, article.KindPage) != 1 || kindTabCount(d, article.KindPost) != 1 {
			t.Errorf("checked out %s after timeout = %v, want %s and one entry in each tab", kind, listRowIDs(d), id)
		}
	}
}

func TestOwnArticlesRecoverExistingCheckoutsForOneLocalUser(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	s := e.local.server
	ed, boss := e.local.loggedIn(chief), e.local.loggedIn(admin)
	checkout := func(slug string, kind article.Kind) string {
		t.Helper()
		id := seedArticle(t, e.remote.db, article.Article{Title: slug, Kind: kind,
			Status: article.StatusDraft, ContentMarkdown: "本文", AuthorID: studentB.ID})
		if err := e.remote.server.articles.SetCheckout(t.Context(), id, "佐藤", s.remoteClientID(t.Context()), s.now()); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// 古い PC で受け取った下書きと、印だけあってまだこの PC に写していないページ。
	post := checkout("legacy-post", article.KindPost)
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+post+"/import", nil, nil), http.StatusOK)
	s.noteRemoteCheckout(t.Context(), s.loadRemoteConfig(), post, "", false, time.Time{})
	page := checkout("legacy-page", article.KindPage)
	other := checkout("other-editor", article.KindPost)
	s.noteRemoteCheckout(t.Context(), s.loadRemoteConfig(), other, admin.ID, true, s.now())
	expectOwnList(t, e.local, ed, []string{post}, []string{page})
	expectOwnList(t, e.local, boss, []string{other}, nil)
	if held := s.heldRemoteCheckouts(t.Context(), chief.ID); len(held) != 2 || !slices.Contains(held, post) || !slices.Contains(held, page) {
		t.Errorf("recovered checkouts = %v, want %s and %s", held, post, page)
	}
}

// 公開サーバー接続中の「自分の記事」の範囲（自分が書いた記事と、この PC で編集中の印を持つ記事）を、記事一覧・ダッシュボード・
// ゴミ箱・変更案の件数でそろえる。

// renderedPage は c で path を開き、描いた画面のデータ（page.Data）を T として返す。
func renderedPage[T any](t *testing.T, e *testEnv, c *client, path string) T {
	t.Helper()
	orig := e.server.echo.Renderer
	capRend := &captureRenderer{inner: orig}
	e.server.echo.Renderer = capRend
	res := c.get(path)
	e.server.echo.Renderer = orig
	expectStatus(t, res, http.StatusOK)
	p, ok := capRend.last.(page)
	if !ok {
		t.Fatalf("%s rendered %T, want page", path, capRend.last)
	}
	d, ok := p.Data.(T)
	if !ok {
		t.Fatalf("%s rendered page.Data %T", path, p.Data)
	}
	return d
}

func listRowIDs(d listData) []string {
	ids := make([]string, 0, len(d.Rows))
	for _, r := range d.Rows {
		ids = append(ids, r.ID)
	}
	return ids
}

func kindTabCount(d listData, k article.Kind) int {
	for _, tab := range d.KindTabs {
		if tab.Kind == k {
			return tab.Count
		}
	}
	return -1
}

func statusTabCount(d listData, st article.Status) int {
	for _, tab := range d.Tabs {
		if tab.Status == st {
			return tab.Count
		}
	}
	return -1
}

// expectOwnList は c の「自分の記事」の記事タブ・ページタブ（すべて・下書き）に、記事 posts・ページ pages がちょうど並び、
// 種類と状態のタブの件数も同じ数になることを確かめる。
func expectOwnList(t *testing.T, e *testEnv, c *client, posts, pages []string) {
	t.Helper()
	for _, tc := range []struct {
		kind article.Kind
		want []string
	}{{article.KindPost, posts}, {article.KindPage, pages}} {
		want := slices.Sorted(slices.Values(tc.want))
		for _, path := range []string{"/admin/articles?kind=" + string(tc.kind), "/admin/articles?status=draft&kind=" + string(tc.kind)} {
			d := renderedPage[listData](t, e, c, path)
			if got := slices.Sorted(slices.Values(listRowIDs(d))); !slices.Equal(got, want) {
				t.Errorf("%s rows = %v, want %v", path, got, want)
			}
			if got := kindTabCount(d, tc.kind); got != len(want) {
				t.Errorf("%s %s tab count = %d, want %d", path, tc.kind, got, len(want))
			}
			if got := statusTabCount(d, article.StatusDraft); got != len(want) {
				t.Errorf("%s draft tab count = %d, want %d", path, got, len(want))
			}
			if d.KindTotal != len(want) {
				t.Errorf("%s KindTotal = %d, want %d", path, d.KindTotal, len(want))
			}
		}
	}
}

// 公開サーバーに接続した PC でほかの人の記事・ページの編集を引き継ぐ（「届いた原稿」・編集画面の「引き継ぐ」、編集画面を開いて
// 編集中の印を付ける）と、その記事は「自分の記事」の記事タブ・ページタブ・状態のタブ・件数に並ぶ。「編集を返す」で印を外す、
// 別の PC が引き継ぐと外れる。公開サーバーにつながらないときも、最後に分かった印で同じ一覧になる。同じ PC のほかの利用者の
// 「自分の記事」には出ない。
func TestOwnArticlesIncludeTakenOverArticlesAndPages(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	seed := func(title, slug string, kind article.Kind, checkedOut bool) string {
		t.Helper()
		id := seedArticle(t, e.remote.db, article.Article{Title: title, Slug: slug, Kind: kind, ContentMarkdown: "本文",
			Status: article.StatusDraft, AuthorID: studentB.ID})
		if checkedOut {
			if err := e.remote.server.articles.SetCheckout(t.Context(), id, "鈴木", "suzuki-pc", time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	post := seed("引き継ぐ記事", "taken-post", article.KindPost, true)
	page := seed("引き継ぐページ", "taken-page", article.KindPage, true)
	returned := seed("返す記事", "returned-post", article.KindPost, true)
	lost := seed("別の PC に移る記事", "lost-post", article.KindPost, true)
	opened := seed("開いたページ", "opened-page", article.KindPage, false)

	expectOwnList(t, e.local, ed, nil, nil)
	for _, id := range []string{post, page, returned, lost} {
		expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/import", url.Values{"force": {"1"}}, nil), http.StatusOK)
	}
	// 編集画面を開くと、ほかの PC が編集中でない記事には、この PC の編集中の印が付く。
	expectStatus(t, ed.get("/admin/articles/"+opened+"/edit"), http.StatusOK)
	clientID := e.local.server.remoteClientID(t.Context())
	for _, id := range []string{post, page, returned, lost, opened} {
		if got := e.remote.getArticle(id).CheckedOutClient; got != clientID {
			t.Fatalf("checkout of %s belongs to %q, want this PC", id, got)
		}
	}
	expectOwnList(t, e.local, ed, []string{post, returned, lost}, []string{page, opened})
	// 同じ PC のほかの利用者の「自分の記事」には出ない。ほかの編集者が編集画面を開いても、引き継いだ人の記事のまま。
	expectOwnList(t, e.local, e.local.loggedIn(studentA), nil, nil)
	boss := e.local.loggedIn(admin)
	expectStatus(t, boss.get("/admin/articles/"+post+"/edit"), http.StatusOK)
	expectOwnList(t, e.local, boss, nil, nil)
	expectOwnList(t, e.local, ed, []string{post, returned, lost}, []string{page, opened})

	// 「編集を返す」で外した記事と、別の PC が引き継いだ記事は、元の執筆者の記事に戻る。
	expectStatus(t, ed.postJSON("/admin/remote/articles/"+returned+"/release-checkout", url.Values{"force": {"1"}}, nil), http.StatusOK)
	if err := e.remote.server.articles.SetCheckout(t.Context(), lost, "鈴木", "suzuki-pc", time.Now()); err != nil {
		t.Fatal(err)
	}
	expectOwnList(t, e.local, ed, []string{post}, []string{page, opened})

	// 公開サーバーにつながらなくても、最後に分かった印で同じ一覧になる。
	e.remote.srv.Close()
	if d := renderedPage[listData](t, e.local, ed, "/admin/articles"); !d.RemoteListOffline {
		t.Fatal("article list did not report the offline server")
	}
	expectOwnList(t, e.local, ed, []string{post}, []string{page, opened})
}

// ダッシュボードの下書きの件数、ゴミ箱の件数（「ゴミ箱を空にする」の対象）、「変更案あり」の件数は、公開サーバー接続中は
// 「自分の記事」と同じ記事を数える。「ゴミ箱を空にする」も、ゴミ箱のタブに並んだ記事だけを消す。
func TestDashboardTrashAndProposalCountsMatchOwnArticles(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	ownDraft := ed.createArticle("自分の下書き", "本文")
	ownTrash := ed.createArticle("自分のゴミ箱の記事", "本文")
	receive := func(title, slug string, release bool) string {
		t.Helper()
		id := seedArticle(t, e.remote.db, article.Article{Title: title, Slug: slug, ContentMarkdown: "本文",
			Status: article.StatusDraft, AuthorID: studentB.ID})
		expectStatus(t, ed.postJSON("/admin/remote/pending/"+id+"/import", nil, nil), http.StatusOK)
		if release {
			expectStatus(t, ed.postJSON("/admin/remote/articles/"+id+"/release-checkout", nil, nil), http.StatusOK)
		}
		return id
	}
	held := receive("編集中のほかの人の下書き", "held-draft", false)
	otherCopy := receive("返したほかの人の下書き", "other-copy", true)
	otherTrash := receive("返してゴミ箱に入れた下書き", "other-trash", true)
	if _, err := e.local.db.Exec(`UPDATE articles SET status = ? WHERE id IN (?, ?)`, article.StatusDeleted, ownTrash, otherTrash); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{ownDraft, held, otherCopy} {
		seedProposalRow(t, e.local.db, mcp.Proposal{ID: "p-" + id, ArticleID: id, ProposedBy: chief.ID, CreatedAt: time.Now().UTC()})
	}

	check := func() {
		t.Helper()
		post := renderedPage[listData](t, e.local, ed, "/admin/articles?status=draft")
		pages := renderedPage[listData](t, e.local, ed, "/admin/articles?status=draft&kind=page")
		listed := statusTabCount(post, article.StatusDraft) + statusTabCount(pages, article.StatusDraft)
		if want := []string{held, ownDraft}; !slices.Equal(slices.Sorted(slices.Values(listRowIDs(post))), slices.Sorted(slices.Values(want))) {
			t.Errorf("own drafts = %v, want %v", listRowIDs(post), want)
		}
		dash := renderedPage[dashboardData](t, e.local, ed, "/admin")
		if dash.Drafts != listed || dash.Drafts != 2 {
			t.Errorf("dashboard drafts = %d, own list drafts = %d, want 2", dash.Drafts, listed)
		}
		if post.ProposalTotal != 2 {
			t.Errorf("ProposalTotal = %d, want 2 (own draft and the draft edited here)", post.ProposalTotal)
		}
		trash := renderedPage[listData](t, e.local, ed, "/admin/articles?status=deleted")
		if !slices.Equal(listRowIDs(trash), []string{ownTrash}) || trash.TrashTotal != 1 {
			t.Errorf("trash rows = %v, TrashTotal = %d, want only %s", listRowIDs(trash), trash.TrashTotal, ownTrash)
		}
	}
	check()
	clientID := e.local.server.remoteClientID(t.Context())
	if got := e.remote.getArticle(held).CheckedOutClient; got != clientID {
		t.Fatalf("checkout of the held draft belongs to %q", got)
	}

	// 公開サーバーにつながらないときも同じ数になる。「ゴミ箱を空にする」は並んでいた記事だけを消す。
	e.remote.srv.Close()
	check()
	expectRedirect(t, ed.postForm("/admin/articles/trash/empty", url.Values{"kind": {"post"}}), "/admin/articles?status=deleted")
	if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, ownTrash); n != 0 {
		t.Error("empty trash kept the own trashed article")
	}
	if n := e.local.countRows(`SELECT COUNT(*) FROM articles WHERE id = ?`, otherTrash); n != 1 {
		t.Error("empty trash deleted an article that the trash tab did not list")
	}
}

// listItemHTML は body から記事 id の1行（data-id="id" から </li> まで）を切り出す。
func listItemHTML(t *testing.T, body, id string) string {
	t.Helper()
	start := strings.Index(body, `data-id="`+id+`"`)
	if start < 0 {
		t.Fatalf("item %s not found", id)
	}
	end := strings.Index(body[start:], "</li>")
	if end < 0 {
		t.Fatalf("item %s is not closed", id)
	}
	return body[start : start+end]
}

// 「届いた原稿」の校閲待ち・下書き・予約中・変更案・公開済みの一覧で、固定ページに「ページ」の印を付け、記事と見分けられる。
func TestManuscriptsMarkPages(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	future := time.Now().UTC().Add(48 * time.Hour)
	seed := func(title, slug string, kind article.Kind, st article.Status, at *time.Time) string {
		t.Helper()
		return seedArticle(t, e.remote.db, article.Article{Title: title, Slug: slug, Kind: kind, ContentMarkdown: "本文",
			Status: st, PublishedAt: at, AuthorID: studentB.ID})
	}
	reviewPage := seed("校閲待ちのページ", "review-page", article.KindPage, article.StatusReview, nil)
	reviewPost := seed("校閲待ちの記事", "review-post", article.KindPost, article.StatusReview, nil)
	draftPage := seed("下書きのページ", "draft-page", article.KindPage, article.StatusDraft, nil)
	scheduledPage := seed("予約中のページ", "scheduled-page", article.KindPage, article.StatusPublished, &future)
	livePage := seed("公開中のページ", "live-page", article.KindPage, article.StatusPublished, ago(time.Hour))
	livePost := seed("公開中の記事", "live-post", article.KindPost, article.StatusPublished, ago(time.Hour))
	for _, id := range []string{livePage, livePost} {
		seedProposalRow(t, e.remote.db, mcp.Proposal{ID: "p-" + id, ArticleID: id, ProposedBy: studentB.ID, CreatedAt: time.Now().UTC(),
			Changes: mcp.ProposalChanges{Title: new("案のタイトル")}})
	}

	res := ed.get("/admin/manuscripts")
	expectStatus(t, res, http.StatusOK)
	for _, tc := range []struct {
		section, id string
		page        bool
	}{
		{"manuscript-inbox-list", reviewPage, true},
		{"manuscript-inbox-list", reviewPost, false},
		{"manuscript-drafts", draftPage, true},
		{"manuscript-scheduled", scheduledPage, true},
		{"manuscript-proposals", livePage, true},
		{"manuscript-proposals", livePost, false},
	} {
		item := listItemHTML(t, sectionHTML(t, res.Body, tc.section), tc.id)
		if got := strings.Contains(item, `data-pill="page"`) && strings.Contains(item, ">ページ<"); got != tc.page {
			t.Errorf("%s item %s has the page badge = %v, want %v:\n%s", tc.section, tc.id, got, tc.page, item)
		}
	}

	var published struct {
		Articles []struct {
			ID   string       `json:"id"`
			Kind article.Kind `json:"kind"`
		} `json:"articles"`
	}
	expectStatus(t, ed.getJSON("/admin/remote/published", &published), http.StatusOK)
	kinds := map[string]article.Kind{}
	for _, a := range published.Articles {
		kinds[a.ID] = a.Kind
	}
	if kinds[livePage] != article.KindPage || kinds[livePost] != article.KindPost {
		t.Errorf("published list kinds = %v", kinds)
	}
	// 公開済みのタブ（manuscript.js が描く）も、kind が page の行に同じ印を付ける。印の文言は画面の言葉（data 属性）で渡す。
	expectContains(t, res.Body, `data-kind-page-label="ページ"`)
	js, err := os.ReadFile(filepath.Join("..", "..", "static", "js", "manuscript.js"))
	if err != nil {
		t.Fatal(err)
	}
	expectContains(t, string(js), "a.kind === 'page'", "'data-pill', 'page'", "data-kind-page-label")
	// 行の「受け取る」ボタンの登録で例外が出ると、公開済みのタブは1件も並ばない（印も出ない）。
	expectContains(t, string(js), "receive.addEventListener('click', ")
}
