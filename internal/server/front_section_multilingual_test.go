package server

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"

	"sorus/internal/article"
	"sorus/internal/auth"
)

func TestFrontSectionEnglishHTMLAndHeadlessLinks(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	enableMultilingual(t, env.db)
	env.insertMedia("front-photo", "front.webp", "Campus", "", "campus")
	news := seedCategory(t, env.db, "ニュース", "news", "")
	seedArticle(t, env.db, article.Article{Title: "News", Slug: "news-en", Lang: "en", CategoryID: news, Status: article.StatusPublished})
	for _, p := range []struct {
		slug, lang, group string
		status            article.Status
	}{
		{"home", "ja", "home", article.StatusPublished},
		{"home-en", "en", "home", article.StatusPublished},
		{"案内", "ja", "guide", article.StatusPublished},
		{"英語の案内", "en", "guide", article.StatusPublished},
		{"local", "ja", "", article.StatusPublished},
		{"draft-source", "ja", "draft", article.StatusPublished},
		{"draft-en", "en", "draft", article.StatusDraft},
		{"scheduled-source", "ja", "scheduled", article.StatusPublished},
		{"scheduled-en", "en", "scheduled", article.StatusPublished},
	} {
		at := ago(time.Hour)
		if p.slug == "scheduled-en" {
			future := time.Now().Add(time.Hour)
			at = &future
		}
		seedPage(t, env.db, article.Article{Title: p.slug, Slug: p.slug, Lang: p.lang, TranslationGroupID: p.group, Status: p.status, PublishedAt: at})
	}
	const sectionJSON = `[
		{"type":"hero","link_url":"/%E6%A1%88%E5%86%85?x=%2f&y=2#%E7%9B%AE","link_label":"案内","link_label_en":"Guide","secondary_url":"/home?back=1#top","secondary_label":"戻る"},
		{"type":"gallery","tag":"campus","title":"風景","title_en":"Scenery","link_url":"/categories/news?q=a+b#latest","link_label":"写真一覧","link_label_en":"Explore"},
		{"type":"hero","link_url":"/local","secondary_url":"/draft-source","secondary_label_en":"Draft fallback"},
		{"type":"hero","link_url":"/scheduled-source","secondary_url":"https://example.org/guide?q=1#top"},
		{"type":"hero","link_url":"/uploads/spec.pdf","secondary_url":"/en?x=1#top"},
		{"type":"hero","link_url":"/home-en","secondary_url":"/?x=1#top"},
		{"type":"hero","link_label_en":"Label without URL"},
		{"type":"article_list","title":"記事一覧","title_en":"News archive"}
	]`
	setSettingForTest(t, env.db, settingFrontPage, "home")
	setSettingForTest(t, env.db, settingFrontSections, sectionJSON)
	setSettingForTest(t, env.db, settingSiteMenu, `[{"type":"url","target":"/案内?x=1#map","label":"メニュー案内","label_en":"Menu guide"}]`)

	c := env.newClient()
	ja := c.get("/")
	expectStatus(t, ja, http.StatusOK)
	expectContains(t, ja.Body,
		`href="/%E6%A1%88%E5%86%85?x=%2f&amp;y=2#%E7%9B%AE" class="front-hero-btn">案内</a>`,
		`href="/home?back=1#top" class="front-hero-btn front-hero-btn--secondary">戻る</a>`,
		`href="/categories/news?q=a&#43;b#latest">写真一覧</a>`, `>風景</h2>`)
	en := c.get("/en/")
	expectStatus(t, en, http.StatusOK)
	guideURL := "/en/" + url.PathEscape("英語の案内")
	expectContains(t, en.Body,
		`href="`+guideURL+`?x=%2f&amp;y=2#%E7%9B%AE" class="front-hero-btn">Guide</a>`,
		`href="/en/?back=1#top" class="front-hero-btn front-hero-btn--secondary">戻る</a>`,
		`href="/en/categories/news?q=a&#43;b#latest">Explore</a>`, `>Scenery</h2>`,
		`href="/local" class="front-hero-btn">Learn more</a>`,
		`href="/draft-source" class="front-hero-btn front-hero-btn--secondary">Draft fallback</a>`,
		`href="https://example.org/guide?q=1#top" class="front-hero-btn front-hero-btn--secondary">View details</a>`,
		`href="`+guideURL+`?x=1#map">Menu guide</a>`)

	var before []map[string]string
	if err := json.Unmarshal([]byte(sectionJSON), &before); err != nil {
		t.Fatal(err)
	}
	before[1]["layout"] = galleryLayoutJustified
	englishURLs := [][2]string{
		{guideURL + "?x=%2f&y=2#%E7%9B%AE", "/en/?back=1#top"},
		{"/en/categories/news?q=a+b#latest", ""},
		{"/local", "/draft-source"},
		{"/scheduled-source", "https://example.org/guide?q=1#top"},
		{"/uploads/spec.pdf", "/en?x=1#top"},
		{"/en/", "/en/?x=1#top"},
		{"", ""},
		{"", ""},
	}
	for _, multilingual := range []bool{true, false} {
		if !multilingual {
			if err := env.server.putSetting(settingMultilingualEnabled, "0"); err != nil {
				t.Fatal(err)
			}
		}
		var got struct {
			Schema int
			Front  struct{ Sections []map[string]string }
		}
		decodeAPI(t, apiGet(t, env, "/api-data/site.json"), &got)
		if got.Schema != 1 || len(got.Front.Sections) != len(before) {
			t.Fatalf("site.json schema and sections = %+v", got)
		}
		for i, section := range got.Front.Sections {
			want := maps.Clone(before[i])
			if multilingual {
				for j, key := range []string{"link_url_en", "secondary_url_en"} {
					if value := englishURLs[i][j]; value != "" {
						want[key] = value
					}
				}
			} else {
				for _, key := range []string{"link_label_en", "secondary_label_en", "title_en"} {
					delete(want, key)
				}
			}
			if !maps.Equal(section, want) {
				t.Errorf("multilingual=%t section %d = %v, want %v", multilingual, i, section, want)
			}
		}
	}
	expectContains(t, c.get("/").Body, `class="front-hero-btn">案内</a>`, `>風景</h2>`)
}

func TestFrontSectionEnglishContentLinksOpenLiveAndExported(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL}, nil)
	enableMultilingual(t, env.db)
	now := time.Now()
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	for _, page := range []article.Article{
		{Slug: "links-home", Lang: "ja", TranslationGroupID: "links-home"},
		{Slug: "links-home-en", Lang: "en", TranslationGroupID: "links-home"},
		{Slug: "links-guide", Lang: "ja", TranslationGroupID: "links-guide"},
		{Slug: "guide-en", Lang: "en", TranslationGroupID: "links-guide"},
		{Slug: "links-local", Lang: "ja"},
	} {
		page.Title, page.Status, page.PublishedAt = page.Slug, article.StatusPublished, &past
		seedPage(t, env.db, page)
	}
	jaOnly := seedCategory(t, env.db, "和文", "ja-only", "")
	pagedJa := seedCategory(t, env.db, "記事", "paged-ja", "")
	pagedEn := seedCategory(t, env.db, "英語", "特集", "")
	for _, post := range []article.Article{
		{Slug: "記事の案内", Lang: "ja", TranslationGroupID: "post-guide", CategoryID: jaOnly},
		{Slug: "英語の記事案内", Lang: "en", TranslationGroupID: "post-guide", CategoryID: pagedEn},
		{Slug: "no-translation", Lang: "ja"},
		{Slug: "draft-original", Lang: "ja", TranslationGroupID: "draft-post"},
		{Slug: "draft-translation", Lang: "en", TranslationGroupID: "draft-post", Status: article.StatusDraft, CategoryID: jaOnly},
		{Slug: "scheduled-original", Lang: "ja", TranslationGroupID: "scheduled-post"},
		{Slug: "scheduled-translation", Lang: "en", TranslationGroupID: "scheduled-post", PublishedAt: &future, CategoryID: jaOnly},
		{Slug: "english-only", Lang: "en", CategoryID: pagedJa},
	} {
		post.Title = post.Slug
		if post.Status == "" {
			post.Status = article.StatusPublished
		}
		if post.PublishedAt == nil {
			post.PublishedAt = &past
		}
		seedArticle(t, env.db, post)
	}
	for i := 0; i < publicPerPage+1; i++ {
		for _, group := range []struct {
			lang       string
			categoryID int64
		}{
			{"ja", pagedJa}, {"en", pagedEn},
		} {
			slug := fmt.Sprintf("%s-page-post-%d", group.lang, i)
			seedArticle(t, env.db, article.Article{Slug: slug, Title: slug, Lang: group.lang, CategoryID: group.categoryID,
				Status: article.StatusPublished, PublishedAt: &past})
		}
	}
	category := categoryPath("特集")
	cases := []struct{ source, want string }{
		{articlePath("記事の案内") + "?x=%2f&y=2#%E7%9B%AE", "/en" + articlePath("英語の記事案内") + "?x=%2f&y=2#%E7%9B%AE"},
		{"/articles/english-only#intro", "/en/articles/english-only#intro"},
		{"/articles/no-translation", "/articles/no-translation"},
		{"/articles/draft-original", "/articles/draft-original"},
		{"/articles/scheduled-original", "/articles/scheduled-original"},
		{category + "?q=1#news", "/en" + category + "?q=1#news"},
		{"/categories/ja-only", "/categories/ja-only"},
		{category + "/page/2?x=1#next", "/en" + category + "/page/2?x=1#next"},
		{"/categories/paged-ja/page/2#next", "/categories/paged-ja/page/2#next"},
		{"/categories/paged-ja?page=2#next", "/categories/paged-ja?page=2#next"},
	}
	st := SiteStructure{FrontPage: "links-home"}
	for i, tc := range cases {
		label := fmt.Sprintf("Link %d", i)
		st.FrontSections = append(st.FrontSections, FrontSection{Type: FrontSectionHero, LinkURL: tc.source, LinkLabelEn: label})
		if i < maxMenuItems {
			st.Menu = append(st.Menu, MenuItem{Type: MenuItemURL, Target: tc.source, Label: label})
		}
	}
	typed := []struct {
		item MenuItem
		want string
	}{
		{MenuItem{Type: MenuItemPage, Target: "links-guide", LabelEn: "Guide"}, "/en/guide-en"},
		{MenuItem{Type: MenuItemPage, Target: "links-local", LabelEn: "Local page"}, "/links-local"},
		{MenuItem{Type: MenuItemCategory, Target: "特集", LabelEn: "Special topics"}, "/en" + category},
		{MenuItem{Type: MenuItemCategory, Target: "ja-only", LabelEn: "Local topics"}, "/categories/ja-only"},
	}
	var children []MenuItem
	for _, link := range typed {
		children = append(children, link.item)
	}
	st.Menu[0].Children = children
	st.FooterMenu = []MenuItem{
		{Type: MenuItemPage, Target: st.FrontPage, LabelEn: "Home in footer"},
		{Type: MenuItemGroup, Label: "案内", LabelEn: "Links in footer", Children: children},
	}
	if err := env.server.saveSiteStructure(t.Context(), st); err != nil {
		t.Fatal(err)
	}

	c := env.newClient()
	front := c.get("/en/")
	expectStatus(t, front, http.StatusOK)
	doc, err := html.Parse(strings.NewReader(front.Body))
	if err != nil {
		t.Fatal(err)
	}
	var buttonLinks []string
	htmlMenu, htmlFooter := map[string]string{}, map[string]string{}
	for n := range doc.Descendants() {
		if n.Data != "a" || n.FirstChild == nil {
			continue
		}
		for _, attr := range n.Attr {
			if attr.Key == "href" {
				switch {
				case structureUXHasAttr(n, "class", "front-hero-btn"):
					buttonLinks = append(buttonLinks, attr.Val)
				default:
					for parent := n.Parent; parent != nil; parent = parent.Parent {
						if structureUXHasAttr(parent, "class", "category-nav") {
							htmlMenu[n.FirstChild.Data] = attr.Val
						}
						if structureUXHasAttr(parent, "class", "footer-sitemap") {
							htmlFooter[n.FirstChild.Data] = attr.Val
						}
					}
				}
			}
		}
	}
	var site headlessSite
	decodeAPI(t, apiGet(t, env, "/api-data/site.json"), &site)
	var menuLinks []string
	for _, item := range site.Menu {
		if item.Lang == "en" {
			menuLinks = append(menuLinks, item.Path)
		}
	}
	if len(buttonLinks) != len(cases) || len(site.Front.Sections) != len(cases) || len(menuLinks) != maxMenuItems {
		t.Fatalf("link counts: buttons = %d, front JSON = %d, menu JSON = %d", len(buttonLinks), len(site.Front.Sections), len(menuLinks))
	}
	dist := t.TempDir()
	if _, err := env.server.Export(t.Context(), ExportOptions{OutDir: dist}); err != nil {
		t.Fatal(err)
	}
	checkTarget := func(t *testing.T, where, target, want string) {
		t.Helper()
		if target != want {
			t.Errorf("%s: got %q, want %q", where, target, want)
		}
		if target == "" {
			return
		}
		if res := c.get(target); res.StatusCode != http.StatusOK {
			t.Errorf("%s: GET %q = %d, want 200", where, target, res.StatusCode)
		}
		u, err := url.Parse(target)
		if err != nil {
			t.Fatal(err)
		}
		path := strings.TrimPrefix(u.Path, "/")
		// クエリで指定したページの静的なファイルは、パス形式のページ送りの下にある。
		if n := u.Query().Get("page"); n != "" {
			path = filepath.Join(path, "page", n)
		}
		if _, err := os.Stat(filepath.Join(dist, path, "index.html")); err != nil {
			t.Errorf("%s: export for %q: %v", where, target, err)
		}
	}
	for i, tc := range cases {
		t.Run(tc.source, func(t *testing.T) {
			checkTarget(t, "top HTML", buttonLinks[i], tc.want)
			checkTarget(t, "site.json link_url_en", site.Front.Sections[i].LinkURLEn, tc.want)
			if i < len(menuLinks) {
				checkTarget(t, "menu HTML", htmlMenu[fmt.Sprintf("Link %d", i)], tc.want)
				checkTarget(t, "site.json menu", menuLinks[i], tc.want)
			}
		})
	}
	jsonLinks := func(menu []headlessMenuItem) map[string]string {
		links := map[string]string{}
		for _, item := range menu {
			if item.Lang == "en" {
				links[item.Label] = item.Path
				for _, child := range item.Children {
					links[child.Label] = child.Path
				}
			}
		}
		return links
	}
	jsonMenu, jsonFooter := jsonLinks(site.Menu), jsonLinks(site.FooterMenu)
	for _, link := range typed {
		label := link.item.LabelEn
		t.Run(label, func(t *testing.T) {
			checkTarget(t, "menu HTML child", htmlMenu[label], link.want)
			checkTarget(t, "footer HTML child", htmlFooter[label], link.want)
			checkTarget(t, "site.json menu child", jsonMenu[label], link.want)
			checkTarget(t, "site.json footer_menu child", jsonFooter[label], link.want)
		})
	}
	checkTarget(t, "footer HTML", htmlFooter["Home in footer"], "/en/")
	checkTarget(t, "site.json footer_menu", jsonFooter["Home in footer"], "/en/")
	_, footer, err := env.server.publicNav(t.Context(), st, "/en/categories/特集", "en")
	if err != nil {
		t.Fatal(err)
	}
	if !footer[1].HasCurrent || !footer[1].Children[2].Current {
		t.Errorf("English category should be current in footer: %+v", footer[1])
	}
}

func TestFrontSectionEnglishFormRowOperations(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	const path = "/admin/settings/structure"
	const saved = path + "?flash=structure_saved"
	enableMultilingual(t, env.db)
	expectRedirect(t, adm.postForm(path, url.Values{
		"section_type":               {"hero", "gallery"},
		"section_link_label_en":      {" Explore ", " Photos "},
		"section_secondary_label_en": {" Details ", "Unused"},
		"section_title_en":           {"Unused", " Landscapes "},
	}), saved)

	res := adm.get(path)
	expectContains(t, res.Body,
		`id="section-link-label-en-0" name="section_link_label_en" maxlength="40" value="Explore" placeholder="Learn more"`,
		`id="section-link-label-en-1" name="section_link_label_en" maxlength="40" value="Photos" placeholder="View all"`,
		`id="section-secondary-label-en-0" name="section_secondary_label_en" maxlength="40" value="Details" placeholder="View details"`,
		`id="section-title-en-1"`, "見出し（英語）")

	for _, enabled := range []bool{true, false} {
		if !enabled {
			if err := env.server.putSetting(settingMultilingualEnabled, "0"); err != nil {
				t.Fatal(err)
			}
			res = adm.get(path)
			expectNotContainsAny(t, "monolingual form", res.Body, "見出し（英語）", "リンクの文言（英語）", "副ボタンの文言（英語）")
			expectContains(t, res.Body,
				`<input type="hidden" name="section_link_label_en" value="Explore">`,
				`<input type="hidden" name="section_secondary_label_en" value="Details">`,
				`<input type="hidden" name="section_title_en" value="Landscapes">`)
		}
		for _, op := range []string{"section-down:0", "section-add", "section-delete:2", "section-up:1"} {
			form := frontSectionInputs(t, res.Body)
			form.Set("op", op)
			res = adm.postForm(path, form)
			expectStatus(t, res, http.StatusOK)
			if op == "section-down:0" && !slices.Equal(frontSectionInputs(t, res.Body)["section_link_label_en"], []string{"Photos", "Explore"}) {
				t.Fatalf("labels did not move with rows: %v", frontSectionInputs(t, res.Body))
			}
		}
		form := frontSectionInputs(t, res.Body)
		want := url.Values{
			"section_link_label_en":      {"Explore", "Photos"},
			"section_secondary_label_en": {"Details", ""},
			"section_title_en":           {"", "Landscapes"},
		}
		for key, values := range want {
			if !slices.Equal(form[key], values) {
				t.Errorf("multilingual=%t %s = %v, want %v", enabled, key, form[key], values)
			}
		}
		expectRedirect(t, adm.postForm(path, form), saved)
		res = adm.get(path)
	}
	form := frontSectionInputs(t, res.Body)
	form["section_type"][0] = "article_list"
	expectRedirect(t, adm.postForm(path, form), saved)
	got := frontSectionInputs(t, adm.get(path).Body)
	if !slices.Equal(got["section_link_label_en"], []string{"", "Photos"}) ||
		!slices.Equal(got["section_secondary_label_en"], []string{"", ""}) ||
		!slices.Equal(got["section_title_en"], []string{"", "Landscapes"}) {
		t.Errorf("after changing hero to article_list: %v", got)
	}
}

func frontSectionInputs(t *testing.T, body string) url.Values {
	t.Helper()
	doc, err := html.Parse(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{}
	for n := range doc.Descendants() {
		for _, attr := range n.Attr {
			if attr.Key != "name" || !strings.HasPrefix(attr.Val, "section_") {
				continue
			}
			if n.Data == "input" {
				for _, val := range n.Attr {
					if val.Key == "value" {
						form.Add(attr.Val, val.Val)
					}
				}
			} else if n.Data == "select" {
				value := ""
				for opt := range n.Descendants() {
					if opt.Data == "option" && structureUXHasAttr(opt, "selected") {
						for _, val := range opt.Attr {
							if val.Key == "value" {
								value = val.Val
							}
						}
					}
				}
				form.Add(attr.Val, value)
			}
		}
	}
	return form
}

func TestFrontSectionEnglishSyncRoundTrip(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	token := env.token("chief-admin", auth.RoleAdmin)
	send := func(sections json.RawMessage) *httptest.ResponseRecorder {
		return env.call(token, map[string]any{"action": SyncActionSyncSettings, "settings": map[string]any{"front_sections": sections}})
	}
	res := send(json.RawMessage(`[{"type":"hero","link_label_en":" Open ","secondary_label_en":" Docs "},{"type":"gallery","title_en":" Photos ","link_label_en":" Album ","secondary_label_en":"Unused"},{"type":"article_list","title_en":" Posts ","link_label_en":"Unused"}]`))
	expectSyncStatus(t, res, http.StatusOK)
	var got struct {
		Settings struct {
			FrontSections []map[string]string `json:"front_sections"`
		}
	}
	if err := json.Unmarshal(res.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := []map[string]string{
		{"type": "hero", "link_label_en": "Open", "secondary_label_en": "Docs"},
		{"type": "gallery", "layout": "justified", "title_en": "Photos", "link_label_en": "Album"},
		{"type": "article_list", "title_en": "Posts"},
	}
	if !slices.EqualFunc(got.Settings.FrontSections, want, maps.Equal) {
		t.Errorf("sync response = %v, want %v", got.Settings.FrontSections, want)
	}
	for _, input := range []string{
		`[{"type":"hero","link_label_en":"bad\nlabel"}]`,
		`[{"type":"hero","secondary_label_en":"` + strings.Repeat("a", maxGalleryLinkLabelRunes+1) + `"}]`,
		`[{"type":"article_list","title_en":"bad\nheading"}]`,
	} {
		expectSyncStatus(t, send(json.RawMessage(input)), http.StatusUnprocessableEntity)
	}
}

func TestFrontSectionEnglishLoadIgnoresInvalidText(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	setSettingForTest(t, env.db, settingFrontSections,
		`[{"type":"hero","link_label_en":"bad\nlabel","secondary_label_en":"Docs"},`+
			`{"type":"gallery","title_en":"`+strings.Repeat("a", maxGalleryTitleRunes+1)+`","link_label_en":"Album","secondary_label_en":"Unused"}]`)
	sections := env.server.loadSiteStructure(t.Context()).FrontSections
	if len(sections) != 2 || sections[0].LinkLabelEn != "" || sections[0].SecondaryLabelEn != "Docs" ||
		sections[1].TitleEn != "" || sections[1].LinkLabelEn != "Album" || sections[1].SecondaryLabelEn != "" {
		t.Errorf("loaded sections = %+v", sections)
	}
}
