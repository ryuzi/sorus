package server

import (
	"context"
	"encoding/xml"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
)

// readFeed は RSS の channel の言語・題名・説明・リンク・自身の URL（atom:link）と、記事のリンクを返す。
func readFeed(t *testing.T, body string) (channel []string, items []string) {
	t.Helper()
	var feed struct {
		Channel struct {
			Title       string `xml:"title"`
			Description string `xml:"description"`
			Language    string `xml:"language"`
			Links       []struct {
				Href string `xml:"href,attr"`
				Text string `xml:",chardata"`
			} `xml:"link"`
			Items []struct {
				Link string `xml:"link"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal([]byte(body), &feed); err != nil {
		t.Fatalf("parse feed: %v\n%s", err, body)
	}
	ch := feed.Channel
	channel = []string{ch.Language, ch.Title, ch.Description}
	for _, l := range ch.Links {
		channel = append(channel, l.Href+l.Text)
	}
	for _, it := range ch.Items {
		items = append(items, it.Link)
	}
	return channel, items
}

func newFeedEnv(t *testing.T, posts ...article.Article) *testEnv {
	t.Helper()
	return newTestEnvWith(t, Config{BaseURL: testBaseURL, SiteName: "研究室", SiteDescription: "説明文"}, func(db *sqlx.DB) {
		category := seedCategory(t, db, "未分類", "uncategorized", "")
		for i, a := range posts {
			a.CategoryID = category
			a.Title, a.Status, a.PublishedAt = a.Slug, article.StatusPublished, ago(time.Duration(i+1)*time.Hour)
			seedArticle(t, db, a)
		}
		enableMultilingual(t, db)
	})
}

// フィードは言語ごと。/feed.xml は日本語の記事、/en/feed.xml は英語の記事で、題名・リンク・atom:link もその言語のもの。
// 公開ページの alternate とフッターの RSS は表示中の言語のフィードを指し、静的な書き出しにも同じ内容を出す。
func TestFeedPerLanguage(t *testing.T) {
	t.Parallel()
	const (
		jaLink = `<a href="/feed.xml">RSS</a>`
		enLink = `<a href="/en/feed.xml">RSS</a>`
		jaHead = `<link rel="alternate" type="application/rss+xml" title="研究室" href="/feed.xml">`
		enHead = `<link rel="alternate" type="application/rss+xml" title="Lab" href="/en/feed.xml">`
	)
	for _, tc := range []struct {
		name    string
		posts   []article.Article
		enItems []string
	}{
		{"日英の記事", []article.Article{{Slug: "ja-post", Lang: "ja"}, {Slug: "en-post", Lang: "en"}},
			[]string{testBaseURL + "/en/articles/en-post"}},
		// 英語の記事が無くても、英語のトップと同じく英語のフィードは開ける（0件）。
		{"英語の記事が0件", []article.Article{{Slug: "ja-post", Lang: "ja"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newFeedEnv(t, tc.posts...)
			env.server.setSiteNameEn("Lab")
			outDir := filepath.Join(t.TempDir(), "dist")
			if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: outDir}); err != nil {
				t.Fatalf("Export: %v", err)
			}
			checkExportedLinks(t, outDir, testBaseURL)
			c := env.newClient()
			for _, lang := range []struct {
				feed, top    string
				channel      []string
				items        []string
				head, footer string
			}{
				{"/feed.xml", "/", []string{"ja", "研究室", "説明文", testBaseURL + "/", testBaseURL + "/feed.xml"},
					[]string{testBaseURL + "/articles/ja-post"}, jaHead, jaLink},
				{"/en/feed.xml", "/en/", []string{"en", "Lab", "説明文", testBaseURL + "/en/", testBaseURL + "/en/feed.xml"},
					tc.enItems, enHead, enLink},
			} {
				res := c.get(lang.feed)
				expectStatus(t, res, http.StatusOK)
				channel, items := readFeed(t, res.Body)
				if !slices.Equal(channel, lang.channel) {
					t.Errorf("%s channel = %q, want %q", lang.feed, channel, lang.channel)
				}
				if !slices.Equal(items, lang.items) {
					t.Errorf("%s items = %v, want %v", lang.feed, items, lang.items)
				}
				exported, err := os.ReadFile(exportedFile(outDir, lang.feed))
				if err != nil {
					t.Errorf("%s was not exported: %v", lang.feed, err)
				} else if string(exported) != res.Body {
					t.Errorf("exported %s differs from the server:\n%s", lang.feed, exported)
				}
				top := c.get(lang.top)
				expectStatus(t, top, http.StatusOK)
				expectContains(t, top.Body, lang.head, lang.footer)
			}
			expectNotContainsAny(t, "English top", c.get("/en/").Body, `href="/feed.xml"`)
			expectNotContainsAny(t, "Japanese top", c.get("/").Body, `href="/en/feed.xml"`)
		})
	}
}

// 多言語対応が OFF なら、/en/feed.xml はほかの /en のページと同じく無く、書き出しにも出さない。
func TestFeedEnglishOffWithoutMultilingual(t *testing.T) {
	t.Parallel()
	env := newFeedEnv(t, article.Article{Slug: "ja-post", Lang: "ja"}, article.Article{Slug: "en-post", Lang: "en"})
	setSettingForTest(t, env.db, settingMultilingualEnabled, "0")
	c := env.newClient()
	expectStatus(t, c.get("/en/feed.xml"), http.StatusNotFound)
	_, items := readFeed(t, c.get("/feed.xml").Body)
	if want := []string{testBaseURL + "/articles/ja-post"}; !slices.Equal(items, want) {
		t.Errorf("items = %v, want %v", items, want)
	}
	outDir := filepath.Join(t.TempDir(), "dist")
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: outDir}); err != nil {
		t.Fatalf("Export: %v", err)
	}
	if _, err := os.Stat(exportedFile(outDir, "/en/feed.xml")); !os.IsNotExist(err) {
		t.Errorf("en/feed.xml must not be exported: %v", err)
	}
}
