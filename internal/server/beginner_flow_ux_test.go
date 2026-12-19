package server

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
)

// TestArticleListOpensFirstTabWithArticles は、状態を指定せずに記事一覧を開くと、下書き・公開中などに決め打ちせず、
// 記事のある最初のタブ（ゴミ箱は選ばない）を開くことを確かめる。どのタブにも無ければ下書きで、書き始め方を案内する。
func TestArticleListOpensFirstTabWithArticles(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := env.loggedIn(studentA)

	empty := writer.get("/admin/articles").Body
	expectContains(t, empty, `href="/admin/articles?status=draft" role="tab" aria-selected="true"`,
		`id="article-empty"`, "まだ記事がありません。")
	expectNotContains(t, empty, `id="article-empty-other-tabs"`)

	// 公開中の記事だけなら公開中のタブを開く。
	publishedArticle(t, env, "公開だけの記事", "only-published")
	only := writer.get("/admin/articles").Body
	expectContains(t, only, "公開だけの記事", `href="/admin/articles?status=published" role="tab" aria-selected="true"`)

	// ゴミ箱の記事は既定のタブにしない。
	seedArticle(t, env.db, article.Article{Title: "ゴミ箱の記事", Slug: "in-trash", ContentMarkdown: "x", Status: article.StatusDeleted})
	expectContains(t, writer.get("/admin/articles").Body, `href="/admin/articles?status=published" role="tab" aria-selected="true"`)

	// 下書きができれば、タブの並び順で先の下書きを開く。指定した状態はそのまま開く。
	writer.createArticle("書きかけの記事", "本文")
	expectContains(t, writer.get("/admin/articles").Body, "書きかけの記事", `href="/admin/articles?status=draft" role="tab" aria-selected="true"`)
	expectContains(t, writer.get("/admin/articles?status=published").Body, "公開だけの記事")
}

// TestArticleListEmptyTabLinksOtherTabs は、開いたタブが空でほかのタブに記事があるとき、「まだ記事がありません」と言わずに、
// 記事のあるタブを件数とリンクで案内することを確かめる（英語の画面でも）。
func TestArticleListEmptyTabLinksOtherTabs(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := env.loggedIn(studentA)
	publishedArticle(t, env, "公開記事1", "pub-1")
	publishedArticle(t, env, "公開記事2", "pub-2")

	body := writer.get("/admin/articles?status=review").Body
	expectContains(t, body, "校閲待ちの記事はありません。", `id="article-empty-other-tabs"`,
		`href="/admin/articles?status=published" data-other-tab="published"`, "公開中（2件）")
	expectNotContains(t, body, "まだ記事がありません")

	drafts := writer.get("/admin/articles?status=draft").Body
	expectContains(t, drafts, "下書きはありません。", `data-other-tab="published"`)
	expectNotContains(t, drafts, "まだ記事がありません", `data-other-tab="draft"`)

	writer.useEnglish()
	en := writer.get("/admin/articles?status=review").Body
	expectContains(t, en, "No articles are awaiting review.", "In other tabs:", "(2)")
}

func TestArticleListEmptyStatusWithArticlesLinksOnlyOtherStatuses(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := env.loggedIn(studentA)
	seedArticle(t, env.db, article.Article{Title: "書きかけの記事", Slug: "draft-post",
		ContentMarkdown: "本文", Status: article.StatusDraft})
	seedArticle(t, env.db, article.Article{Kind: article.KindPage, Title: "会社概要", Slug: "about",
		ContentMarkdown: "本文", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})

	res := writer.get("/admin/articles?status=published")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `id="article-empty"`, `id="article-empty-other-tabs"`,
		`href="/admin/articles?status=draft" data-other-tab="draft"`, "下書き（1件）")
	expectNotContains(t, res.Body, `id="article-empty-other-kind"`)
}

func TestArticleListEmptyArticlesLinkToPages(t *testing.T) {
	t.Setenv(AIEnvVar, "")
	env := newTestEnv(t)
	enableMultilingual(t, env.db)
	writer := env.loggedIn(studentA)
	const linkID = "article-empty-other-kind"

	empty := writer.get("/admin/articles")
	expectStatus(t, empty, http.StatusOK)
	expectContains(t, empty.Body, `id="article-empty"`)
	expectNotContains(t, empty.Body, `id="`+linkID+`"`)

	seedArticle(t, env.db, article.Article{Kind: article.KindPage, Title: "ゴミ箱のページ", Slug: "trashed-page",
		ContentMarkdown: "本文", Status: article.StatusDeleted})
	expectNotContains(t, writer.get("/admin/articles").Body, `id="`+linkID+`"`)

	pageID := seedArticle(t, env.db, article.Article{Kind: article.KindPage, Title: "会社概要", Slug: "about",
		ContentMarkdown: "本文", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	res := writer.get("/admin/articles")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `href="/admin/articles?kind=post" aria-current="page"`, `id="new-article-button"`)
	expectNotContains(t, res.Body, `id="new-page-button"`)
	_, emptyCell, _ := strings.Cut(res.Body, `id="article-empty"`)
	emptyCell, _, _ = strings.Cut(emptyCell, "</td>")
	link := tagWithID(t, emptyCell, linkID)
	expectContains(t, link, `href="/admin/articles?kind=page"`)
	expectContains(t, emptyCell, link+"ページ（1件）を見る</a>")

	pages := writer.get("/admin/articles?kind=page")
	expectStatus(t, pages, http.StatusOK)
	expectContains(t, pages.Body, "会社概要", `href="/admin/articles?status=published&kind=page" role="tab" aria-selected="true"`)
	expectNotContains(t, pages.Body, `id="`+linkID+`"`)

	seedProposalRow(t, env.db, mcp.Proposal{ID: proposalA, ArticleID: pageID, ProposedBy: studentA.ID,
		CreatedAt: time.Now().UTC(), Changes: mcp.ProposalChanges{Title: newTitle("会社案内")}})
	for _, path := range []string{
		"/admin/articles?q=見つからない題名",
		"/admin/articles?status=deleted",
		"/admin/articles?lang=en",
		"/admin/articles?kind=post&proposals=1",
	} {
		t.Run(path, func(t *testing.T) {
			res := writer.get(path)
			expectStatus(t, res, http.StatusOK)
			expectContains(t, res.Body, `id="article-empty"`)
			expectNotContains(t, res.Body, `id="`+linkID+`"`)
		})
	}

	seedArticle(t, env.db, article.Article{Kind: article.KindPage, Title: "アクセス", Slug: "access",
		ContentMarkdown: "本文", Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
	query := url.QueryEscape("会社概要")
	filtered := writer.get("/admin/articles?lang=ja&q=" + query + "&sort=title_asc")
	expectStatus(t, filtered, http.StatusOK)
	link = tagWithID(t, filtered.Body, linkID)
	expectContains(t, link, `href="/admin/articles?kind=page&amp;lang=ja&amp;q=`+query+`&amp;sort=title_asc"`)
	expectContains(t, filtered.Body, link+"ページ（1件）を見る</a>")

	matches := writer.get("/admin/articles?kind=page&lang=ja&q=" + query + "&sort=title_asc")
	expectStatus(t, matches, http.StatusOK)
	expectContains(t, matches.Body, "会社概要")
	expectNotContains(t, matches.Body, "アクセス", `id="article-empty"`)
}

func TestArticleListEmptyPagesLinkToArticles(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	enableMultilingual(t, env.db)
	writer := env.loggedIn(studentA)
	seedArticle(t, env.db, article.Article{Title: "お知らせ", Slug: "news",
		ContentMarkdown: "本文", Status: article.StatusDraft})

	res := writer.get("/admin/articles?kind=page")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `href="/admin/articles?kind=page" aria-current="page"`, `id="new-page-button"`)
	link := tagWithID(t, res.Body, "article-empty-other-kind")
	expectContains(t, link, `href="/admin/articles?kind=post"`)
	expectContains(t, res.Body, link+"記事（1件）を見る</a>")

	writer.useEnglish()
	en := writer.get("/admin/articles?kind=page&lang=ja&sort=title_asc")
	expectStatus(t, en, http.StatusOK)
	link = tagWithID(t, en.Body, "article-empty-other-kind")
	expectContains(t, link, `href="/admin/articles?kind=post&amp;lang=ja&amp;sort=title_asc"`)
	expectContains(t, en.Body, link+"View articles (1)</a>")
}

// TestArticleListAndEditHaveNoInlineHandlers は、記事一覧・編集画面のテンプレートにインラインのイベント属性（onclick= など）が
// 無く、並び順の自動送信・ロック喪失の読み直し・通知を閉じる操作が data-* で配線されていることを確かめる。
func TestArticleListAndEditHaveNoInlineHandlers(t *testing.T) {
	t.Parallel()
	inline := regexp.MustCompile(`\son[a-z]+="`)
	for _, name := range []string{"article_list.html", "article_edit.html", "dashboard.html", "partials/article_rows.html"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "templates", "admin", name))
		if err != nil {
			t.Fatal(err)
		}
		if m := inline.FindString(string(b)); m != "" {
			t.Errorf("%s has an inline event handler %q", name, m)
		}
	}
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	list := ed.get("/admin/articles").Body
	expectContains(t, list, `id="article-sort-select" data-auto-submit`)
	// 並び順の自動送信は admin.js の委譲だけで行う（一覧のテンプレートに同じ change の委譲を重ねると二重に送信される）。
	expectNotContains(t, list, "select[data-auto-submit]", "addEventListener('change'")
	expectContains(t, ed.get("/static/js/admin.js").Body, "hasAttribute('data-auto-submit')", "requestSubmit")
	id := ed.createArticle("配線の記事", "本文")
	edit := ed.get("/admin/articles/" + id + "/edit").Body
	expectContains(t, tagWithID(t, edit, "lock-lost-banner"), `id="lock-lost-banner"`)
	expectContains(t, edit, `data-reload-page`, `data-dismiss="translation-notification-banner"`)
	js := ed.get("/static/js/editor.js").Body
	expectContains(t, js, "[data-reload-page]", "[data-dismiss]")
}

// TestArticleEditPublishedActions は、公開中の記事の編集画面で「更新して公開」を主ボタンにし、「公開をやめる（下書きに戻す）」を
// 上の操作から外して画面の下に赤いボタン（確認付き）として分け、スマートフォンの下のバーにも出さないことを確かめる。
// 押したときは今までどおり下書きに戻る。
func TestArticleEditPublishedActions(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	id := ed.createArticle("公開中の記事", "本文")
	form := url.Values{"title": {"公開中の記事"}, "category_id": {"1"}, "content_markdown": {"本文"}, "action": {"publish"}}
	expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit?flash=published")

	body := ed.get("/admin/articles/" + id + "/edit").Body
	expectContains(t, tagWithID(t, body, "publish-button"), "btn-primary")
	expectContains(t, body, "更新して公開")
	unpublish := tagWithID(t, body, "unpublish-button")
	expectContains(t, unpublish, "btn-danger", `form="article-form"`, `name="action"`, `value="draft"`, "data-confirm=")
	expectContains(t, body, "公開をやめる（下書きに戻す）")
	expectNotContains(t, body, `id="save-button"`, `data-proxy-for="save-button"`)
	if indexOf(t, body, `id="unpublish-section"`) < indexOf(t, body, `id="content_markdown"`) {
		t.Error("the unpublish action should be placed below the editor")
	}

	// 下書きの記事では「保存」（下書きのまま保存）を上に並べ、下のバーにも出す。公開をやめる欄は出さない。
	draft := ed.createArticle("下書きの記事", "本文")
	dbody := ed.get("/admin/articles/" + draft + "/edit").Body
	expectContains(t, tagWithID(t, dbody, "save-button"), `value="draft"`)
	expectContains(t, dbody, `data-proxy-for="save-button"`)
	expectNotContains(t, dbody, `id="unpublish-section"`)

	form.Set("action", "draft")
	expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit?flash=unpublished")
	if a := env.mustGetArticle(id); a.Status != article.StatusDraft {
		t.Fatalf("status after unpublish = %s", a.Status)
	}
}

// TestArticleEditLabelsAndURLPreview は、タイトル・抜粋・URL の末尾（スラッグ）に見える見出しがあり、URL の末尾の下に
// 公開 URL の見本を出すことを確かめる（入力欄では「スラッグ」という言葉を使わない）。
func TestArticleEditLabelsAndURLPreview(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	id := ed.createArticle("見出しの記事", "本文")
	body := ed.get("/admin/articles/" + id + "/edit").Body
	for _, field := range []string{"title", "slug", "excerpt"} {
		label := regexp.MustCompile(`<label for="` + field + `"[^>]*>`).FindString(body)
		if label == "" || strings.Contains(label, "sr-only") {
			t.Errorf("label for %s = %q, want a visible label", field, label)
		}
	}
	expectContains(t, body, "URL の末尾", `id="slug-preview"`, `data-prefix-post="/articles/"`, `data-prefix-page="/"`,
		`<span id="slug-preview-prefix">/articles/</span>`)
	if m := regexp.MustCompile(`<label for="slug"[^>]*>([^<]*)</label>`).FindStringSubmatch(body); m == nil || m[1] != "URL の末尾" {
		t.Errorf("slug label = %q, want URL の末尾", m)
	}
	expectNotContains(t, tagWithID(t, body, "slug"), "スラッグ")
	expectContains(t, ed.get("/static/js/editor.js").Body, "slug-preview-value", "data-prefix-page")

	ed.useEnglish()
	expectContains(t, ed.get("/admin/articles/"+id+"/edit").Body, "End of the URL", "Leave blank to use the title")
}

// TestArticleEditStatusBarOnlyWhenNeeded は、編集画面のステータスバーを、ふだん（ほかの人の編集中でも公開サーバーにつないでも
// いない）は隠し、ほかの人が編集中のときは出すことを確かめる。保存していない入力の項目は offline_draft.js が下書きのあるときだけ出す。
func TestArticleEditStatusBarOnlyWhenNeeded(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	id := ed.createArticle("ステータスの記事", "本文")
	body := ed.get("/admin/articles/" + id + "/edit").Body
	bar := tagWithID(t, body, "edit-status-bar")
	expectContains(t, bar, " hidden")
	// hidden 属性で隠す要素に display のクラスが付くと、クラスが勝って空のバーが見えてしまう。
	expectNotContains(t, bar, "flex")
	expectContains(t, tagWithID(t, body, "edit-status-draft"), " hidden")
	expectNotContains(t, body, `id="edit-status-save"`, `id="edit-status-lock"`, `id="edit-status-remote"`)

	if err := env.server.articles.SetCheckout(t.Context(), id, "鈴木", "pc-other", time.Now()); err != nil {
		t.Fatal(err)
	}
	locked := ed.get("/admin/articles/" + id + "/edit").Body
	expectNotContains(t, tagWithID(t, locked, "edit-status-bar"), " hidden")
	expectContains(t, locked, `id="edit-status-lock"`, "鈴木さんが編集中")

	offline, err := os.ReadFile(filepath.Join("..", "..", "static", "js", "offline_draft.js"))
	if err != nil {
		t.Fatal(err)
	}
	expectContains(t, string(offline), "edit-status-draft", "statusBar.hidden", "sorus:browser-draft-cleared")
}

// TestArticleEditScheduleUsesSiteTimeZone は、予約の入力欄の見出し・最小値・予約の表示と、送った日時の解釈が、日本時間の
// 決め打ちではなくサイトのタイムゾーン（Config.Location）でそろうことを確かめる。
func TestArticleEditScheduleUsesSiteTimeZone(t *testing.T) {
	t.Parallel()
	pst := time.FixedZone("PST", -8*60*60)
	env := newTestEnvWithoutScheduler(t, Config{Location: pst})
	ed := env.loggedIn(chief)
	id := ed.createArticle("予約の記事", "本文")

	body := ed.get("/admin/articles/" + id + "/edit").Body
	expectContains(t, body, "公開する日時（PST）")
	expectNotContains(t, body, "日本時間")
	minAt := regexp.MustCompile(`id="schedule-publish-at" name="publish_at" type="datetime-local" min="([^"]+)"`).FindStringSubmatch(body)
	if minAt == nil {
		t.Fatal("schedule input is missing")
	}
	if want := minScheduleAt(time.Now(), pst); minAt[1] != want && minAt[1] != minScheduleAt(time.Now().Add(-time.Minute), pst) {
		t.Errorf("schedule min = %s, want about %s (PST)", minAt[1], want)
	}

	when := time.Now().Add(3 * time.Hour).In(pst).Truncate(time.Minute)
	res := ed.postForm("/admin/articles/"+id, scheduleForm("予約の記事", "本文", when.Format(datetimeLocalLayout)))
	expectRedirect(t, res, "/admin/articles/"+id+"/edit?flash=scheduled")
	a := env.mustGetArticle(id)
	if a.PublishedAt == nil || !a.PublishedAt.Equal(when) {
		t.Fatalf("published_at = %v, want %v (read as PST)", a.PublishedAt, when)
	}
	scheduled := ed.get("/admin/articles/" + id + "/edit?flash=scheduled").Body
	shown := when.Format(displayTimeLayout)
	expectContains(t, scheduled, `id="schedule-banner"`, shown+"（PST）", shown+" に公開するよう予約しました")
}

// TestDashboardOnboardingSteps は、新しいサイトのダッシュボードの最上段に「1. 記事を書く → 2. 公開先を選ぶ → 3. サイトに反映」
// を管理者にだけ出し、次にするステップだけを主ボタンにし、3つとも済むと消えることを確かめる。
func TestDashboardOnboardingSteps(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{Desktop: true}, nil)
	c := env.loggedIn(admin)
	step := func(body, n, done string) {
		t.Helper()
		expectContains(t, body, `data-onboarding-step="`+n+`" data-done="`+done+`"`)
	}

	body := c.get("/admin").Body
	expectContains(t, body, `id="dashboard-onboarding"`, "サイトを公開するまでの3ステップ")
	step(body, "1", "false")
	step(body, "2", "false")
	step(body, "3", "false")
	expectContains(t, tagWithID(t, body, "onboarding-write"), "btn-primary")
	expectContains(t, tagWithID(t, body, "onboarding-destination"), "btn-secondary")
	if indexOf(t, body, `id="dashboard-onboarding"`) > indexOf(t, body, `id="analytics"`) {
		t.Error("onboarding should appear above analytics")
	}
	// 公開先を選べない編集者には出さない。
	expectNotContains(t, env.loggedIn(chief).get("/admin").Body, `id="dashboard-onboarding"`)

	publishedArticle(t, env, "最初の記事", "first")
	body = c.get("/admin").Body
	step(body, "1", "true")
	expectContains(t, body, "完了")
	expectContains(t, tagWithID(t, body, "onboarding-destination"), "btn-primary")

	saveFolderDestination(t, c, filepath.Join(t.TempDir(), "out"))
	body = c.get("/admin").Body
	step(body, "2", "true")
	reflect := tagWithID(t, body, "onboarding-reflect")
	expectContains(t, reflect, "btn-primary", `href="/admin/publish"`)
	expectContains(t, body, reflect+"公開画面を開く</a>")
	expectStatus(t, c.get("/admin/publish"), http.StatusOK)
	step(c.get("/admin").Body, "3", "false")

	c.useEnglish()
	body = c.get("/admin").Body
	reflect = tagWithID(t, body, "onboarding-reflect")
	expectContains(t, body, reflect+"Open the publishing page</a>")

	if out := c.reflectAndWait(); !out.OK {
		t.Fatalf("reflect failed: %s", out.Error)
	}
	expectNotContains(t, c.get("/admin").Body, `id="dashboard-onboarding"`)

	fresh := newTestEnvWith(t, Config{Desktop: true}, nil).loggedIn(admin)
	fresh.useEnglish()
	expectContains(t, fresh.get("/admin").Body, "Three steps to publish your site", "Write an article", "Choose a destination")
	expectStatus(t, fresh.get("/admin"), http.StatusOK)
}

func setupOnboardingStarter(t *testing.T, starter string) (*testEnv, *client) {
	t.Helper()
	env, _ := newDesktopEnv(t)
	c := env.newClient()
	c.setupCSRF()
	form := setupForm()
	form.Set("site_starter", starter)
	expectRedirect(t, c.postForm(SetupPath, form), "/admin")
	return env, c
}

func TestDashboardOnboardingStarterPagesLink(t *testing.T) {
	t.Parallel()
	for _, starter := range []string{"docs", "site"} {
		t.Run(starter, func(t *testing.T) {
			_, c := setupOnboardingStarter(t, starter)
			check := func(label, description string) {
				t.Helper()
				dashboard := c.get("/admin")
				expectStatus(t, dashboard, http.StatusOK)
				expectContains(t, dashboard.Body, `data-onboarding-step="1" data-done="false"`, label+"</p>", description)
				link := tagWithID(t, dashboard.Body, "onboarding-write")
				expectContains(t, link, "btn-primary", `href="/admin/articles?kind=page"`)
				expectContains(t, dashboard.Body, link+label+"</a>")
			}
			check("ページを編集する", "見本のページを書き換えて、「公開デザインで確認」で見られます。")
			c.useEnglish()
			check("Edit pages", "Edit the starter pages and use View in site design to preview them.")
			expectStatus(t, c.get("/admin/articles?kind=page"), http.StatusOK)
		})
	}
}

func TestDashboardOnboardingEditedStarterPage(t *testing.T) {
	t.Parallel()
	env, c := setupOnboardingStarter(t, "docs")
	var id string
	if err := env.db.Get(&id, `SELECT id FROM articles WHERE kind = ? AND slug = ?`, article.KindPage, "guide"); err != nil {
		t.Fatal(err)
	}
	form := articleFormFor("編集したガイド", "guide", "publish")
	form.Set("kind", string(article.KindPage))
	expectRedirect(t, c.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit?flash=published")

	dashboard := c.get("/admin")
	expectStatus(t, dashboard, http.StatusOK)
	expectContains(t, dashboard.Body, `data-onboarding-step="1" data-done="true"`, "ページを編集する</p>")
	expectNotContains(t, dashboard.Body, `id="onboarding-write"`)
	expectContains(t, tagWithID(t, dashboard.Body, "onboarding-destination"), "btn-primary")
}

func TestDashboardOnboardingNewPage(t *testing.T) {
	t.Parallel()
	for _, starter := range []string{"docs", "empty"} {
		t.Run(starter, func(t *testing.T) {
			env, c := setupOnboardingStarter(t, starter)
			if starter == "empty" && env.countRows(`SELECT COUNT(*) FROM settings WHERE key = ?`, "starter_page_ids") != 0 {
				t.Fatal("empty setup saved starter page IDs")
			}
			form := articleFormFor("新しいページ", "new-page", "draft")
			form.Set("kind", string(article.KindPage))
			expectRedirect(t, c.postForm("/admin/articles/new", form), "/admin/articles/")
			if env.countRows(`SELECT COUNT(*) FROM articles WHERE kind = ? AND slug = ?`, article.KindPage, "new-page") != 1 {
				t.Fatal("the new article was not saved as a page")
			}

			dashboard := c.get("/admin")
			expectStatus(t, dashboard, http.StatusOK)
			expectContains(t, dashboard.Body, `data-onboarding-step="1" data-done="true"`)
		})
	}
}

func TestDashboardOnboardingReflectedStarterPages(t *testing.T) {
	t.Parallel()
	_, c := setupOnboardingStarter(t, "docs")
	saveFolderDestination(t, c, filepath.Join(t.TempDir(), "out"))
	dashboard := c.get("/admin")
	expectStatus(t, dashboard, http.StatusOK)
	expectContains(t, dashboard.Body, `data-onboarding-step="1" data-done="false"`, `data-onboarding-step="2" data-done="true"`,
		"見本のページを書き換えるか、新しいページを作ります。")

	if out := c.reflectAndWait(); !out.OK {
		t.Fatalf("reflect failed: %s", out.Error)
	}
	dashboard = c.get("/admin")
	expectStatus(t, dashboard, http.StatusOK)
	expectNotContains(t, dashboard.Body, `id="dashboard-onboarding"`)
}

func TestDashboardOnboardingExistingPage(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{Desktop: true}, nil)
	c := env.loggedIn(admin)
	id := seedArticle(t, env.db, article.Article{Title: "既存ページ", Slug: "existing-page", Kind: article.KindPage, Status: article.StatusDraft})

	check := func() {
		t.Helper()
		dashboard := c.get("/admin")
		expectStatus(t, dashboard, http.StatusOK)
		expectContains(t, dashboard.Body, `data-onboarding-step="1" data-done="true"`, "記事を書く</p>")
	}
	check()

	// 型の異なる要素があると、デコードに失敗しても先頭の ID は取り出される。
	// 壊れた設定を部分的に適用すると、既存ページが未編集の見本と誤判定される。
	if err := upsertSetting(env.db, "starter_page_ids", `["`+id+`",42]`); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestDashboardOnboardingTrashedStarterPages(t *testing.T) {
	t.Parallel()
	env, c := setupOnboardingStarter(t, "docs")
	var ids []string
	if err := env.db.Select(&ids, `SELECT id FROM articles WHERE kind = ?`, article.KindPage); err != nil {
		t.Fatal(err)
	}
	if len(ids) == 0 {
		t.Fatal("no starter pages")
	}
	for _, id := range ids {
		expectRedirect(t, c.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted&kind=page")
	}

	dashboard := c.get("/admin")
	expectStatus(t, dashboard, http.StatusOK)
	expectContains(t, dashboard.Body, `data-onboarding-step="1" data-done="false"`, "記事を書く</p>")
	link := tagWithID(t, dashboard.Body, "onboarding-write")
	expectContains(t, link, "btn-primary", `href="/admin/articles/new"`)
	expectContains(t, dashboard.Body, link+"記事を書く</a>")
}

// TestLogoutConfirmsBeforeDeletingBrowserDrafts は、ログアウトで保存していない入力を黙って消さず、下書きがあれば件数を示して
// 確かめてから消す配線になっていることを確かめる（英語の画面の文も）。
func TestLogoutConfirmsBeforeDeletingBrowserDrafts(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	c := env.loggedIn(studentA)
	body := c.get("/admin").Body
	logout := tagWithID(t, body, "logout-form")
	expectContains(t, logout, "data-drafts-confirm=", "ログアウトすると消えます", "data-drafts-ok=")
	expectContains(t, body, "window.sorusConfirm({", "HTMLFormElement.prototype.submit.call(logout)")
	c.useEnglish()
	expectContains(t, tagWithID(t, c.get("/admin").Body, "logout-form"), "Logging out deletes them")
}

// TestWriterRevisionScriptsSendInputWithoutSaving は、変更案の提出（data-remote-revision）が、保存（sorusEnsureSaved）を
// 通さずに編集欄の入力を revision=1 で送り、提出できたらこのブラウザの下書きを消す配線を確かめる。
func TestWriterRevisionScriptsSendInputWithoutSaving(t *testing.T) {
	t.Parallel()
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "static", "js", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	remote := read("remote_sync.js")
	expectContains(t, remote, "data-remote-revision", "body.set('revision', '1')",
		"'title', 'excerpt', 'content_markdown', 'featured_image_url'", "isRevision(submit) ? Promise.resolve(true) : ensureSaved()",
		"sorus:revision-submitted", "pull.hidden = isRevision(button)")
	editor := read("editor.js")
	expectContains(t, editor, "form.dataset.revision === 'true'", "if (!revision) setupLock();", "sorus:revision-submitted")
}

// TestWriterRevisionSubmitOverHTTP は、公開の権限の無いライターが公開中の記事を変更案（revision=1 の POST）として提出したとき、
// この PC の公開記事の行（版・更新日時を含む）も公開サーバーの公開記事も変わらず、変更案だけが届くこと、
// 検証エラーは 422、変更案にできない場合（公開の権限がある人・公開中でない記事）は 409 で、どれも何も送らないことを確かめる。
func TestWriterRevisionSubmitOverHTTP(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "花子", auth.RoleWriter)
	pubID := seedArticle(t, e.remote.db, article.Article{
		Title: "公開元記事", Slug: "revision-http-pub", ContentMarkdown: "公開本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: studentA.ID,
	})
	w := e.local.loggedIn(studentA)
	expectStatus(t, w.postJSON("/admin/remote/published/"+pubID+"/import", nil, nil), http.StatusOK)
	before := e.local.mustGetArticle(pubID)
	submit := "/admin/remote/articles/" + pubID + "/submit"

	assertUntouched := func(label string) {
		t.Helper()
		if got := e.local.mustGetArticle(pubID); got.Status != article.StatusPublished || got.Title != before.Title ||
			got.ContentMarkdown != before.ContentMarkdown || got.Excerpt != before.Excerpt || got.FeaturedImage != before.FeaturedImage ||
			got.Version != before.Version || !got.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("%s: local published row changed: before %+v, after %+v", label, before, got)
		}
		if rem := e.remote.getArticle(pubID); rem.Title != "公開元記事" || rem.ContentMarkdown != "公開本文" {
			t.Fatalf("%s: remote live article mutated: %+v", label, rem)
		}
	}
	noProposal := func(label string) {
		t.Helper()
		if prop, err := mcp.LoadProposal(t.Context(), e.remote.db, pubID); err != nil || prop != nil {
			t.Fatalf("%s: remote proposal = (%+v, %v), want none", label, prop, err)
		}
	}

	// 検証エラー（422）と競合（409）は、何も送らない。
	expectStatus(t, w.postJSON(submit, url.Values{"revision": {"1"}, "title": {"  "}, "content_markdown": {"本文"}}, nil), http.StatusUnprocessableEntity)
	expectStatus(t, w.postJSON(submit, url.Values{"revision": {"1"}, "title": {"改訂"}, "content_markdown": {"本文"},
		"featured_image_url": {"javascript:alert(1)"}}, nil), http.StatusUnprocessableEntity)
	expectStatus(t, e.local.loggedIn(chief).postJSON(submit,
		url.Values{"revision": {"1"}, "title": {"編集者の改訂"}, "content_markdown": {"本文"}}, nil), http.StatusConflict)
	draftID := seedArticle(t, e.local.db, article.Article{Title: "書きかけ", Slug: "revision-http-draft", ContentMarkdown: "下書き",
		Status: article.StatusDraft, AuthorID: studentA.ID})
	expectStatus(t, w.postJSON("/admin/remote/articles/"+draftID+"/submit",
		url.Values{"revision": {"1"}, "title": {"改訂"}, "content_markdown": {"本文"}}, nil), http.StatusConflict)
	assertUntouched("rejected revisions")
	noProposal("rejected revisions")
	if got := e.local.mustGetArticle(draftID); got.Title != "書きかけ" || got.ContentMarkdown != "下書き" || got.Status != article.StatusDraft {
		t.Fatalf("rejected draft revision changed the local draft: %+v", got)
	}

	// 正しい変更案は変更案として届き、この PC の公開記事の行も公開サーバーの公開記事も変わらない。
	var out struct {
		Code     string `json:"code"`
		Proposed bool   `json:"proposed"`
	}
	expectStatus(t, w.postJSON(submit, url.Values{"revision": {"1"}, "title": {"改訂したタイトル"}, "excerpt": {"改訂した抜粋"},
		"content_markdown": {"改訂した本文"}, "featured_image_url": {before.FeaturedImage}}, &out), http.StatusOK)
	if !out.Proposed || out.Code != "remote_proposal_submitted" {
		t.Fatalf("revision submit response = %+v, want remote_proposal_submitted", out)
	}
	prop, err := mcp.LoadProposal(t.Context(), e.remote.db, pubID)
	if err != nil || prop == nil {
		t.Fatalf("remote revision proposal = (%+v, %v)", prop, err)
	}
	if c := prop.Changes; c.Title == nil || *c.Title != "改訂したタイトル" || c.Excerpt == nil || *c.Excerpt != "改訂した抜粋" ||
		c.ContentMarkdown == nil || *c.ContentMarkdown != "改訂した本文" {
		t.Fatalf("revision proposal changes = %+v, want the edited title, excerpt and body", prop.Changes)
	}
	assertUntouched("accepted revision")
}

// TestWriterSubmitIsTheOnlyPrimaryAction は、この PC の書き手（公開の権限なし）が公開サーバーに執筆者として参加しているとき、
// この PC の中だけの「校閲を申請」とメモの欄を出さず、主ボタンを「公開サーバーへ提出」（新しい記事は「保存して提出」）の1つに
// することを確かめる。スマートフォンの下の操作バーの主ボタンも同じボタンを押す。
func TestWriterSubmitIsTheOnlyPrimaryAction(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "花子", auth.RoleWriter)
	w := e.local.loggedIn(studentA)

	newPage := w.get("/admin/articles/new").Body
	expectContains(t, tagWithID(t, newPage, "remote-submit-button"), `data-remote-submit=""`, "btn btn-primary btn-md")
	expectContains(t, newPage, "保存して提出", `data-proxy-for="remote-submit-button"`, `id="publish-scope-note"`)
	expectNotContains(t, newPage, `id="publish-button"`, `id="review-note"`, `data-proxy-for="publish-button"`)

	draftID := seedArticle(t, e.local.db, article.Article{Title: "書きかけ", Slug: "writer-primary-draft", ContentMarkdown: "下書き",
		Status: article.StatusDraft, AuthorID: studentA.ID})
	draft := w.get("/admin/articles/" + draftID + "/edit").Body
	expectContains(t, tagWithID(t, draft, "remote-submit-button"), `data-remote-submit="`+draftID+`"`, "btn btn-primary btn-md")
	expectContains(t, draft, "公開サーバーへ提出", `id="remote-conflict-modal"`)
	expectContains(t, tagWithID(t, draft, "save-button"), `name="action" value="draft"`)
	expectNotContains(t, draft, `id="publish-button"`, `id="review-note"`, `formaction="/admin/articles/`+draftID+`/submit-review"`)

	// 公開サーバーに参加していない書き手には、今まで通りこの PC の「校閲を申請」を出す。
	plain := newTestEnv(t)
	pw := plain.loggedIn(studentA)
	page := pw.get("/admin/articles/new").Body
	expectContains(t, tagWithID(t, page, "publish-button"), `name="action" value="review"`)
	expectContains(t, page, `id="review-note"`, `data-proxy-for="publish-button"`)
	expectNotContains(t, page, `id="remote-submit-button"`)
}

// TestWriterSaveAndSubmitNewArticle は、新しい記事の「保存して提出」の配線（editor.js が下書きとして裏で保存し、remote_sync.js が
// 続けて提出してから保存した記事の編集画面を開く）と、それが頼るサーバーの応答（作成後に移る編集画面の URL）を確かめる。
func TestWriterSaveAndSubmitNewArticle(t *testing.T) {
	t.Parallel()
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "static", "js", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	editor := read("editor.js")
	expectContains(t, editor, "window.sorusCreateDraft = function", "body.set('action', 'draft')",
		`/^\/admin\/articles\/([^/]+)\/edit$/`, "url.searchParams.delete('flash')", "quietSaveError(r.html)")
	remote := read("remote_sync.js")
	expectContains(t, remote, "if (!submit.getAttribute('data-remote-submit')) { submitNew(submit); return; }",
		"window.sorusCreateDraft().then", "sendArticle(button, saved.id, 'submit', {}, saved.url)",
		"reopenWith(err.message, 'error', next)", "JSON.stringify({ message: message, kind: kind })")

	// 作成した下書きは、その記事の編集画面（/admin/articles/{id}/edit）へ移り、このブラウザの下書きを消す印を付ける。
	// 続けて提出すると、公開サーバーに届く。
	e := newPCUXEnv(t, "花子", auth.RoleWriter)
	w := e.local.loggedIn(studentA)
	form := articleFormFor("保存して提出", "save-and-submit", "draft")
	form.Set("draft_token", "tok-123")
	loc := expectRedirect(t, w.postForm("/admin/articles/new", form), "/admin/articles/")
	m := regexp.MustCompile(`^/admin/articles/([^/?]+)/edit\?(.*)$`).FindStringSubmatch(loc)
	if m == nil {
		t.Fatalf("redirect after creating = %q, want /admin/articles/{id}/edit?...", loc)
	}
	q, err := url.ParseQuery(m[2])
	if err != nil {
		t.Fatal(err)
	}
	if q.Get("saved_draft_token") != "tok-123" || q.Get("flash") != "created" {
		t.Errorf("redirect query = %v, want saved_draft_token=tok-123 and flash=created", q)
	}
	var out struct {
		Message string `json:"message"`
	}
	expectStatus(t, w.postJSON("/admin/remote/articles/"+m[1]+"/submit", nil, &out), http.StatusOK)
	if out.Message == "" {
		t.Error("submit response has no message for the notification")
	}
	if rem := e.remote.getArticle(m[1]); rem.Title != "保存して提出" {
		t.Errorf("remote article title = %q, want the submitted draft", rem.Title)
	}
}

// TestAdminDatesUseSiteTimeZone は、管理画面の JS が出す日時（sorus.fmtDate）が Asia/Tokyo 決め打ちではなく、ページの
// data-time-zone（無ければ Asia/Tokyo）で表し、このブラウザの保存していない入力の保存日時も同じ書式・タイムゾーンで出すことを確かめる。
func TestAdminDatesUseSiteTimeZone(t *testing.T) {
	t.Parallel()
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "static", "js", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	common := read("sorus_common.js")
	expectContains(t, common, "var defaultTimeZone = 'Asia/Tokyo';", "getAttribute('data-time-zone')", "dateParts(d, siteTimeZone())",
		"dateParts(d, defaultTimeZone)")
	expectNotContains(t, common, "timeZone: 'Asia/Tokyo'")
	draft := read("offline_draft.js")
	expectContains(t, draft, "time.textContent = window.sorus.fmtDate(Number(draft.savedAt))")
	expectNotContains(t, draft, "new Date(Number(draft.savedAt)).toLocaleString()")
}
