package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

const testReaderSite = "https://readers.example.org/magazine"

func setReaderSite(t *testing.T, s *Server, site string) {
	t.Helper()
	if err := s.putSetting(settingExternalSiteURL, site); err != nil {
		t.Fatal(err)
	}
}

func TestExternalSiteAdminLinks(t *testing.T) {
	t.Parallel()
	env := newPublicEnv(t)
	c := env.loggedIn(admin)
	s := env.server
	id := env.articleIDBySlug("keion-live")
	seedViews(t, env, id, 0, 20, 15)
	saveFolderDestination(t, c, t.TempDir())
	last := publishOutcome{OK: true, SiteURL: testBaseURL, Message: "反映結果"}
	if err := s.saveLastOutcome(last); err != nil {
		t.Fatal(err)
	}
	// 保存した前回の結果とメモリ上の結果のどちらでも、表示するときの設定を使う。
	for i, site := range []string{testReaderSite, "https://other.example.org/news/ja", "javascript:invalid", ""} {
		setReaderSite(t, s, site)
		markReflected(t, s) // 未反映のあいだは、前回の結果を出さない。
		if i == 1 {
			st := s.publishState()
			st.mu.Lock()
			st.last = &last
			st.mu.Unlock()
		}
		dashboard := withoutJSDictionary(c.get("/admin").Body)
		structure := withoutJSDictionary(c.get("/admin/settings/structure").Body)
		result := between(t, c.get("/admin/publish").Body, `id="publish-status"`, "</section>")
		var status publishStatus
		expectStatus(t, c.getJSON("/admin/publish/status", &status), http.StatusOK)
		if status.Last == nil || !status.Last.OK || status.Last.ExternalSite != (site != "") {
			t.Fatalf("missing result: %+v", status)
		}
		popular := between(t, dashboard, `id="popular-articles"`, "</section>")
		if site == "" {
			expectNotContains(t, dashboard, "読者のサイトを開く")
			expectContains(t, structure, `href="/" target="_blank"`, "公開サイトで確かめる")
			expectContains(t, dashboard, `href="/manifest.json"`, "register('/sw.js')")
			expectContains(t, popular, `href="`+testBaseURL+`/articles/keion-live"`, "↗")
			expectContains(t, result, `href="`+testBaseURL+`"`, "公開サイトを開く")
			if status.Last.SiteURL != testBaseURL {
				t.Errorf("restored URL = %q", status.Last.SiteURL)
			}
			continue
		}
		expectNotContains(t, dashboard, "/manifest.json", "/sw.js")
		expectNotContains(t, structure, `href="/" target="_blank"`, "公開サイトで確かめる")
		expectContains(t, popular, `href="/admin/articles/`+id+`" class="popular-title`, `href="/admin/articles/`+id+`/edit" class="popular-edit`)
		expectNotContains(t, popular, "↗", "未公開", "target=", "/articles/keion-live")
		expectNotContains(t, result, testBaseURL)
		if site == "javascript:invalid" {
			expectNotContains(t, dashboard+structure+result, `href="javascript:`, "#ZgotmplZ", ">読者のサイトを開く ↗")
			if status.Last.SiteURL != "" {
				t.Errorf("invalid reader site fell back to %q", status.Last.SiteURL)
			}
			continue
		}
		for _, html := range []string{structure, dashboard, result} {
			expectContains(t, html, `href="`+site+`"`, ">読者のサイトを開く ↗")
		}
		if status.Last.SiteURL != site || strings.Count(dashboard, `href="`+site+`"`) != 1 || strings.Count(result, site) != 2 {
			t.Errorf("wrong status or repeated/missing destination for %q: %+v", site, status.Last)
		}
		if last.SiteURL != testBaseURL || s.loadLastOutcome().SiteURL != testBaseURL {
			t.Fatal("display changed publish history")
		}
	}
	setReaderSite(t, s, testReaderSite)
	markReflected(t, s)
	st := s.publishState()
	st.mu.Lock()
	st.last = &publishOutcome{OK: false, Message: "反映失敗", FixSiteURL: "/admin/publish#publish-folder-site-url"}
	st.mu.Unlock()
	failure := between(t, c.get("/admin/publish").Body, `id="publish-status"`, "</section>")
	expectContains(t, failure, "反映失敗", "data-publish-fix-site-url")
	expectNotContains(t, failure, testReaderSite, "読者のサイトを開く")
}

func TestExternalSiteArticleLinksAndSocial(t *testing.T) {
	t.Parallel()
	env := newPublicEnv(t)
	c := env.loggedIn(admin)
	setReaderSite(t, env.server, testReaderSite)
	pageID := seedArticle(t, env.db, article.Article{Title: "固定ページ", Kind: article.KindPage, Slug: "our-team", Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: admin.ID})
	for _, tc := range []struct{ id, kind, slug, path string }{
		{env.articleIDBySlug("keion-live"), "post", "keion-live", "/articles/keion-live"},
		{pageID, "page", "our-team", "/our-team"},
	} {
		list := c.get("/admin/articles?status=published&kind=" + tc.kind).Body
		row := rowHTML(t, list, tc.id)
		expectContains(t, row, `href="/admin/articles/`+tc.id+`/edit"`, ">"+tc.slug+"</div>", "data-social-open")
		expectNotContains(t, row, "target=", "/"+tc.slug, testReaderSite)
		view := c.get("/admin/articles/" + tc.id).Body
		expectContains(t, view, "article-view-edit", "article-view-body")
		expectNotContains(t, view, "article-view-public", tc.path)
		edit := c.get("/admin/articles/" + tc.id + "/edit").Body
		expectContains(t, edit, "識別名（スラッグ）", `data-summary-slug-value>`+tc.slug+"</span>", `data-design-preview="`+tc.id+`"`)
		expectNotContains(t, edit, tc.path, "URL の末尾", "data-prefix-post=", "data-prefix-page=")
		res, out := postSocial(c, url.Values{"article_id": {tc.id}})
		expectStatus(t, res, http.StatusOK)
		if out.URL != "" || out.OGImage != ogImagePath(tc.slug) || len(out.XThread) == 0 || out.LINE == "" {
			t.Errorf("social posts = %+v", out)
		}
		expectNotContains(t, strings.Join(out.XThread, " ")+out.LINE+out.Instagram, testReaderSite, testBaseURL, tc.path)
		expectContains(t, res.Body, `"external_site":true`)
		expectContains(t, list, "必要に応じて記事のリンクを追加")
		setReaderSite(t, env.server, "")
		row = rowHTML(t, c.get("/admin/articles?status=published&kind="+tc.kind).Body, tc.id)
		expectContains(t, row, `href="`+tc.path+`"`, ">/"+tc.slug+"</div>")
		expectContains(t, c.get("/admin/articles/"+tc.id).Body, `href="`+tc.path+`" id="article-view-public"`)
		setReaderSite(t, env.server, testReaderSite)
	}
}

func TestExternalSiteMediaUsage(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	setReaderSite(t, env.server, testReaderSite)
	if _, err := env.db.Exec(`INSERT INTO media (id, filename, path_original, mime_type, width, height, uploaded_by)
		VALUES ('photo', 'a.webp', 'uploads/a.webp', 'image/webp', 100, 100, ?)`, admin.ID); err != nil {
		t.Fatal(err)
	}
	seedArticle(t, env.db, article.Article{Title: "画像つき", Slug: "photo-post", FeaturedImage: "/uploads/a.webp", Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: studentA.ID})
	for _, role := range []auth.Role{auth.RoleReader, auth.RoleWriter, auth.RoleAdmin} {
		rec := httptest.NewRecorder()
		c := env.server.echo.NewContext(httptest.NewRequest("GET", "/", nil), rec)
		c.SetParamNames("id")
		c.SetParamValues("photo")
		auth.SetUser(c, &auth.User{ID: studentB.ID, Role: role})
		if err := env.server.handleMediaArticlesAPI(c); err != nil {
			t.Fatal(err)
		}
		var usage MediaUsageResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &usage); err != nil || len(usage.Articles) != 1 {
			t.Fatalf("usage = %+v, %v", usage, err)
		}
		if a := usage.Articles[0]; !a.Published || a.PublicURL != "" || a.CanOpen != (role != auth.RoleReader) {
			t.Errorf("%s: %+v", role, a)
		}
	}
}

func TestExternalSiteRemoteLinks(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("編集長", auth.RoleAdmin)
	c := env.local.loggedIn(admin)
	newLivePair(t, env, "live-post", "掲載中", "本文")
	for _, tc := range []struct{ pc, server, slug string }{
		{"", testReaderSite, "on-server"}, {testReaderSite, "", "on-pc"}, {"", "", "off"},
	} {
		setReaderSite(t, env.local.server, tc.pc)
		setReaderSite(t, env.remote.server, tc.server)
		row := rowHTML(t, c.get("/admin/articles?scope=published").Body, "live-post")
		id := seedArticle(t, env.remote.db, article.Article{Title: "校閲待ち", Slug: tc.slug, Status: article.StatusReview, AuthorID: studentA.ID, ContentMarkdown: "本文"})
		var out struct{ Message, URL string }
		form := url.Values{"base_updated_at": {env.remote.getArticle(id).UpdatedAt.Format(time.RFC3339Nano)}}
		expectStatus(t, c.postJSON("/admin/remote/pending/"+id+"/publish", form, &out), http.StatusOK)
		want := ""
		if tc.pc == "" && tc.server == "" {
			expectContains(t, row, `href="`+env.remote.srv.URL+`/articles/live-post"`)
			want = env.remote.srv.URL + "/articles/" + tc.slug
		} else {
			expectNotContains(t, row, "target=", `href="/articles/live-post"`, ">/live-post<")
			res, post := postSocial(c, url.Values{"article_id": {"live-post"}})
			expectStatus(t, res, http.StatusOK)
			if !post.ExternalSite || post.URL != "" {
				t.Errorf("%s: social post contains a guessed URL: %+v", tc.slug, post)
			}
		}
		if out.URL != want || out.Message == "" {
			t.Errorf("%s: response = %+v", tc.slug, out)
		}
	}
}

func TestExternalSiteRemotePopularPages(t *testing.T) {
	t.Parallel()
	base := analyticsClockBase()
	e := newAnalyticsRemoteEnv(t, func() time.Time { return base })
	setReaderSite(t, e.remote.server, testReaderSite)
	pop := between(t, e.pc.get("/admin").Body, `id="popular-articles"`, "</section>")
	expectContains(t, pop, `href="/admin/articles/`+e.localIDs["keion-live"]+`" class="popular-title`, "公開サーバーで書いた記事", "/articles/server-only")
	expectNotContains(t, pop, "↗", "未公開", "target=", `href="/admin/articles/"`, `href="/articles/`)
}
