package server

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
)

func TestExportDocsUX_SearchSections(t *testing.T) {
	t.Parallel()
	var withdrawn, trashed string
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL}, func(db *sqlx.DB) {
		seedCategory(t, db, "未分類", "uncategorized", "")
		published := ago(time.Hour)
		future := published.Add(48 * time.Hour)
		content := "# Installation\n\n" + strings.Repeat("あ", 2300) + "\n\n" +
			"## 詳細設定\n\n公開先を設定するには Deploy Hook を使います。\n\n" +
			"### Network\n\nCORS\n\n" +
			"## 詳細設定\n\n```yaml\nyear_filter: true\n```\n"
		seedArticle(t, db, article.Article{
			Title: "使い方", Slug: "guide", Kind: article.KindPage, ContentMarkdown: content,
			Status: article.StatusPublished, PublishedAt: published,
		})
		seedArticle(t, db, article.Article{
			Title: "English Guide", Slug: "guide-en", Lang: "en", Kind: article.KindPage, ContentMarkdown: "## Deploy Hook\n\nEnglish configuration",
			Status: article.StatusPublished, PublishedAt: published,
		})
		for _, a := range []article.Article{
			{Slug: "draft", Status: article.StatusDraft},
			{Slug: "review", Status: article.StatusReview},
			{Slug: "scheduled", Status: article.StatusPublished, PublishedAt: &future},
			{Slug: "withdrawn", Status: article.StatusPublished, PublishedAt: published},
			{Slug: "trashed", Status: article.StatusPublished, PublishedAt: published},
		} {
			a.Title = "hidden-title-" + a.Slug
			a.ContentMarkdown = "## hidden-heading-" + a.Slug + "\n\nhidden-body-" + a.Slug
			id := seedArticle(t, db, a)
			switch a.Slug {
			case "withdrawn":
				withdrawn = id
			case "trashed":
				trashed = id
			}
		}
	})
	unpublish(t, env, withdrawn)
	if _, err := env.db.Exec(`UPDATE articles SET status = ? WHERE id = ?`, article.StatusDeleted, trashed); err != nil {
		t.Fatal(err)
	}

	checkIndex := func(t *testing.T, multilingual bool) {
		t.Helper()
		out := filepath.Join(t.TempDir(), "dist")
		if _, err := env.server.Export(t.Context(), ExportOptions{OutDir: out}); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(out, "search-index.json"))
		if err != nil {
			t.Fatal(err)
		}
		expectNotContainsAny(t, "search index", string(data), "hidden-title-", "hidden-heading-", "hidden-body-")
		var index struct {
			Articles []struct {
				URL      string
				Lang     string
				Text     string
				Sections []struct{ ID, Heading, Text string }
			}
		}
		if err := json.Unmarshal(data, &index); err != nil {
			t.Fatal(err)
		}
		wantCount := 1
		if multilingual {
			wantCount++
		}
		if len(index.Articles) != wantCount {
			t.Errorf("index has %d entries, want %d", len(index.Articles), wantCount)
		}
		for _, entry := range index.Articles {
			if multilingual && entry.URL == "/en/guide-en" {
				if entry.Lang != "en" || len(entry.Sections) != 1 || entry.Sections[0].ID != "deploy-hook" {
					t.Errorf("unexpected English entry: %+v", entry)
				}
				continue
			}
			if entry.URL != "/guide" || entry.Lang != "ja" {
				t.Errorf("unexpected index entry: %s (%s)", entry.URL, entry.Lang)
				continue
			}
			expectNotContainsAny(t, "guide summary", entry.Text, "公開先を設定", "Deploy Hook", "CORS", "year_filter")
			page, err := os.ReadFile(filepath.Join(out, "guide", "index.html"))
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []struct{ id, heading, text string }{
				{"installation", "Installation", "あ"},
				{"詳細設定", "詳細設定", "公開先を設定するには Deploy Hook"},
				{"network", "Network", "CORS"},
				{"詳細設定-1", "詳細設定", "year_filter"},
			} {
				found := false
				for _, section := range entry.Sections {
					if section.ID == want.id {
						found = true
						if section.Heading != want.heading || !strings.Contains(section.Text, want.text) {
							t.Errorf("section %q = %+v, want heading %q and text %q", want.id, section, want.heading, want.text)
						}
					}
				}
				if !found {
					t.Errorf("search index is missing section %q", want.id)
				}
				expectContains(t, string(page), `id="`+want.id+`"`)
			}
		}
	}

	if err := env.server.putSetting(settingMultilingualEnabled, "false"); err != nil {
		t.Fatal(err)
	}
	checkIndex(t, false)
	if err := env.server.putSetting(settingMultilingualEnabled, "true"); err != nil {
		t.Fatal(err)
	}
	checkIndex(t, true)
}

func TestExportDocsUX_NotFound(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL}, nil)
	out := filepath.Join(t.TempDir(), "dist")
	opts := ExportOptions{OutDir: out, Theme: "docs", Clean: true}
	if _, err := env.server.Export(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	page, err := os.ReadFile(filepath.Join(out, "404.html"))
	if err != nil {
		t.Error(err)
	} else {
		expectContains(t, string(page), `data-theme="docs"`, "/static/themes/docs/theme.css?v=", "/static/css/public.css?v=",
			`<meta name="robots" content="noindex">`, "ページが見つかりません",
			`<a href="/">トップページへ戻る</a>`, `<a href="/search">サイト内を検索する</a>`)
	}
	if err := env.server.putSetting(settingExternalSiteURL, "https://reader.example"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.server.Export(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"404.html", "search-index.json"} {
		if _, err := os.Stat(filepath.Join(out, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("external export %s: stat error = %v, want file to be absent", name, err)
		}
	}
}

func TestPublicDocsUX_SearchWording(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL}, nil)
	if err := env.server.putSetting(settingMultilingualEnabled, "true"); err != nil {
		t.Fatal(err)
	}
	c := env.newClient()
	for _, tc := range []struct {
		path   string
		status int
		wants  []string
	}{
		{"/search", http.StatusOK, []string{`id="site-search" type="search" name="q" value="" placeholder="サイト内を検索"`, "キーワードを入力してサイト内を検索できます。"}},
		{"/en/search", http.StatusOK, []string{`id="site-search" type="search" name="q" value="" placeholder="Search site"`, "Enter keywords to search this site."}},
		{"/missing", http.StatusNotFound, []string{`<a href="/search">サイト内を検索する</a>`}},
		{"/en/missing", http.StatusNotFound, []string{`<a href="/en/search">Search this site</a>`}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			res := c.get(tc.path)
			expectStatus(t, res, tc.status)
			expectContains(t, res.Body, tc.wants...)
			expectNotContainsAny(t, tc.path, strings.ToLower(res.Body), "記事を検索", "search articles")
		})
	}
}
