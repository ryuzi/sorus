package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestApplyCardDisplaySettingsArticleCardView は、記事カードの表示設定（画像の枠・著者名）を、記事のデータを書き換えずに
// ページの設定から受け取ることを確かめる（publicPage.ArticleCard）。論文記事の著者は執筆者名を出さない設定でも出す。
func TestApplyCardDisplaySettingsArticleCardView(t *testing.T) {
	t.Parallel()
	normal := publicArticle{Title: "合宿", AuthorName: "山田"}
	paper := publicArticle{Title: "量子計算", AuthorName: "山田", DOI: "10.1234/qc"}

	off := publicPage{ShowArticleCardImages: false, ShowAuthor: false}
	card := off.ArticleCard(normal)
	if card.ShowMedia || card.ShowAuthor {
		t.Errorf("card with settings off = media %v author %v, want both false", card.ShowMedia, card.ShowAuthor)
	}
	// 記事のデータは書き換えない（同じ記事を別の設定のカードやページで描いても影響しない）。
	if card.Title != "合宿" || card.AuthorName != "山田" || normal.AuthorName != "山田" {
		t.Errorf("article data changed: card %+v, article %+v", card.publicArticle, normal)
	}
	if !off.ArticleCard(paper).ShowAuthor || !off.ShowsAuthor(paper) || off.ShowsAuthor(normal) {
		t.Error("a scholarly article must show its author while show_author is off; other articles must not")
	}

	on := publicPage{ShowArticleCardImages: true, ShowAuthor: true}
	if card := on.ArticleCard(normal); !card.ShowMedia || !card.ShowAuthor {
		t.Errorf("card with settings on = media %v author %v, want both true", card.ShowMedia, card.ShowAuthor)
	}
	// 記事カードの画像はトップのページカード・関連記事の設定に左右されない。
	if (publicPage{ShowFrontCardImages: true, ShowRelatedCardImages: true}).ArticleCard(normal).ShowMedia {
		t.Error("article cards must follow ShowArticleCardImages only")
	}
}

// TestApplyCardDisplaySettingsOnArticleTagSections は、カテゴリを指定した記事一覧のセクション（article_tag）を置いた
// トップページでも、記事カードの画像を出さない・執筆者名を出さない設定が効くことを HTTP で確かめる。トップに固定ページを
// 出すトップ（front.html）と、出さないトップ（index.html。セクションが1つのときと複数のとき）の3通り。固定ページのカードは
// 記事カードの設定ではなく、トップのページカードの設定に従う。
func TestApplyCardDisplaySettingsOnArticleTagSections(t *testing.T) {
	t.Parallel()
	env := newFrontEnv(t)
	for slug, img := range map[string]string{"keion-live": "/uploads/keion.webp", "access": "/uploads/access.webp"} {
		if _, err := env.db.Exec(`UPDATE articles SET featured_image_url = ? WHERE slug = ?`, img, slug); err != nil {
			t.Fatal(err)
		}
	}
	c := env.newClient()
	frontNews := func(body string) string {
		t.Helper()
		_, section, ok := strings.Cut(body, `<section class="front-news"`)
		if !ok {
			t.Fatalf("front page has no article list section:\n%s", body)
		}
		section, _, _ = strings.Cut(section, "</section>")
		return section
	}
	mainContent := func(body string) string {
		t.Helper()
		_, main, ok := strings.Cut(body, "<main")
		if !ok {
			t.Fatalf("page has no <main>:\n%s", body)
		}
		main, _, _ = strings.Cut(main, "</main>")
		return main
	}

	for _, tc := range []struct {
		name      string
		structure SiteStructure
		section   func(string) string
	}{
		{"front page", SiteStructure{FrontPage: "research", FrontSections: []FrontSection{
			{Type: FrontSectionHero}, {Type: FrontSectionCards, Pages: []string{"access"}},
			{Type: FrontSectionArticleList, ArticleTag: "circle"},
		}}, frontNews},
		{"top list only", SiteStructure{FrontSections: []FrontSection{
			{Type: FrontSectionArticleList, ArticleTag: "circle"},
		}}, mainContent},
		{"top list with other sections", SiteStructure{FrontSections: []FrontSection{
			{Type: FrontSectionGallery, Tag: "no-such-tag"}, {Type: FrontSectionArticleList, ArticleTag: "サークル"},
		}}, mainContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := env.server.saveSiteStructure(t.Context(), tc.structure); err != nil {
				t.Fatal(err)
			}
			env.setCardImageSetting(settingShowArticleCardImages, "true")
			env.server.setShowAuthor(true)
			res := c.get("/")
			expectStatus(t, res, http.StatusOK)
			section := tc.section(res.Body)
			// カテゴリで絞り込んだ記事だけが並ぶ。
			expectContains(t, section, `<article class="card">`, `href="/articles/keion-live"`, `src="/uploads/keion.webp"`,
				"・"+studentA.DisplayName)
			expectNotContainsAny(t, tc.name+" filter", section, "お知らせ1", "図書館の新しい自習室")

			env.setCardImageSetting(settingShowArticleCardImages, "false")
			env.server.setShowAuthor(false)
			res = c.get("/")
			expectStatus(t, res, http.StatusOK)
			section = tc.section(res.Body)
			expectContains(t, section, `<article class="card card--no-media">`, `href="/articles/keion-live"`)
			expectNotContainsAny(t, tc.name+" settings off", section, `class="card-media`, "/uploads/keion.webp", studentA.DisplayName)
		})
	}

	// トップのページカードは、記事カードの画像の設定ではなく、トップのページカードの設定に従う。
	if err := env.server.saveSiteStructure(t.Context(), SiteStructure{FrontPage: "research", FrontSections: []FrontSection{
		{Type: FrontSectionCards, Pages: []string{"access"}}, {Type: FrontSectionArticleList, ArticleTag: "circle"},
	}}); err != nil {
		t.Fatal(err)
	}
	env.setCardImageSetting(settingShowFrontCardImages, "true")
	env.setCardImageSetting(settingShowArticleCardImages, "false")
	body := c.get("/").Body
	expectContains(t, body, `<li class="front-card">`, `src="/uploads/access.webp"`, `<article class="card card--no-media">`)
	expectNotContainsAny(t, "article images off", body, "/uploads/keion.webp")

	env.setCardImageSetting(settingShowFrontCardImages, "false")
	env.setCardImageSetting(settingShowArticleCardImages, "true")
	body = c.get("/").Body
	expectContains(t, body, `<li class="front-card front-card--no-media">`, `<article class="card">`, `src="/uploads/keion.webp"`)
	expectNotContainsAny(t, "front images off", body, "/uploads/access.webp")
}

// TestHideArticleAuthorExceptScholarly は、執筆者名を表示しない設定で、記事ページの署名・記事カード・検索結果（全体のページと
// 検索窓の部分更新）のどこにも通常の記事の著者名を出さず、論文記事の著者名は書誌情報として出すことを確かめる（authorShown）。
// 検索が論文記事だけを著者名で一致させる規則（search.Options.HideAuthor）と表示をそろえる。
func TestHideArticleAuthorExceptScholarly(t *testing.T) {
	t.Parallel()
	env, _, _, _ := newHiddenAuthorSearchEnv(t)
	c := env.newClient()
	const author = "山田" // studentA。通常の記事 camp と論文記事 paper の著者。
	byline := `<span class="author">` + author + `</span>`
	searchBodies := func(q string) map[string]string {
		t.Helper()
		bodies := map[string]string{}
		for _, htmx := range []bool{false, true} {
			req, _ := http.NewRequest(http.MethodGet, env.srv.URL+"/search?q="+url.QueryEscape(q), nil)
			label := "page"
			if htmx {
				req.Header.Set("HX-Request", "true")
				label = "htmx"
			}
			res := c.do(req)
			expectStatus(t, res, http.StatusOK)
			bodies[label] = res.Body
		}
		return bodies
	}

	if body := c.get("/articles/camp").Body; strings.Contains(body, author) {
		t.Errorf("the byline of a normal article shows the hidden author:\n%s", body)
	}
	expectContains(t, c.get("/articles/paper").Body, byline)

	list := c.get("/articles").Body
	if card := cardFor(t, list, "/articles/camp"); strings.Contains(card, author) {
		t.Errorf("the card of a normal article shows the hidden author: %s", card)
	}
	expectContains(t, cardFor(t, list, "/articles/paper"), "・"+author)

	for label, body := range searchBodies("合宿") {
		expectContains(t, body, `href="/articles/camp"`)
		if strings.Contains(body, author) {
			t.Errorf("%s: search result of a normal article shows the hidden author:\n%s", label, body)
		}
	}
	for label, body := range searchBodies(author) {
		// 論文記事は著者名で一致し、著者名も出す。著者名ではなくタイトルで一致した記事（鈴木の記事）の著者は出さない。
		expectContains(t, body, `href="/articles/paper"`, "文: "+author, `href="/articles/town"`)
		if strings.Contains(body, studentB.DisplayName) {
			t.Errorf("%s: search result shows the hidden author %q:\n%s", label, studentB.DisplayName, body)
		}
	}

	env.server.setShowAuthor(true)
	expectContains(t, c.get("/articles/camp").Body, byline)
	expectContains(t, cardFor(t, c.get("/articles").Body, "/articles/camp"), "・"+author)
	for _, body := range searchBodies("合宿") {
		expectContains(t, body, "文: "+author)
	}
}

// cardFor は body の記事カード（partials/article_card.html）のうち、href へリンクするものを返す。
func cardFor(t *testing.T, body, href string) string {
	t.Helper()
	for _, part := range strings.Split(body, `<article class="card`)[1:] {
		card, _, _ := strings.Cut(part, "</article>")
		if strings.Contains(card, `href="`+href+`"`) {
			return card
		}
	}
	t.Fatalf("no card links to %s:\n%s", href, body)
	return ""
}
