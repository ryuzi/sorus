package server

import (
	"context"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
	"sorus/internal/social"
)

const (
	ogJaName, ogJaDesc = "テスト研究室", "研究室のサイト"
	ogEnName, ogEnDesc = "Test Lab", "Website of the lab."
	jaSiteImage        = testBaseURL + "/og-image/site.png"
	enSiteImage        = testBaseURL + "/en/og-image/site.png"
)

// newEnglishOGEnv は英語のサイト名と説明を持つ、多言語対応が ON の日英のサイトを作る。記事とページはアイキャッチなし。
func newEnglishOGEnv(t *testing.T, cfg Config, more func(db *sqlx.DB)) *testEnv {
	t.Helper()
	cfg.BaseURL, cfg.SiteName, cfg.SiteDescription = testBaseURL, ogJaName, ogJaDesc
	return newTestEnvWith(t, cfg, func(db *sqlx.DB) {
		seedCategory(t, db, "未分類", "uncategorized", "")
		setCategoryEnglish(t, db, "uncategorized", "Uncategorized", "")
		setSettingForTest(t, db, "site_name_en", ogEnName)
		setSettingForTest(t, db, "site_description_en", ogEnDesc)
		enableMultilingual(t, db)
		for _, a := range []article.Article{
			{Title: "春の報告", Slug: "haru", Lang: "ja"},
			{Title: "Spring report", Slug: "spring", Lang: "en"},
		} {
			a.ContentMarkdown, a.Status, a.PublishedAt = "body", article.StatusPublished, ago(time.Hour)
			seedArticle(t, db, a)
		}
		seedPage(t, db, article.Article{Title: "Access", Slug: "access-en", Lang: "en", ContentMarkdown: "body",
			Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
		if more != nil {
			more(db)
		}
	})
}

// seedFrontPages は日英のトップに出す固定ページを作り、トップに設定する。
func seedFrontPages(t *testing.T, db *sqlx.DB) {
	t.Helper()
	for _, a := range []article.Article{
		{Title: "ようこそ", Slug: "home", Lang: "ja"}, {Title: "Welcome", Slug: "home-en", Lang: "en"},
	} {
		a.TranslationGroupID, a.ContentMarkdown, a.Status, a.PublishedAt = "home", "body", article.StatusPublished, ago(time.Hour)
		seedPage(t, db, a)
	}
	setSettingForTest(t, db, settingFrontPage, "home")
}

func expectOGImage(t *testing.T, c *client, path, want string) {
	t.Helper()
	res := c.get(path)
	expectStatus(t, res, http.StatusOK)
	if got := metaContent(res.Body, "og:image"); got != want {
		t.Errorf("%s: og:image = %q, want %q", path, got, want)
	}
}

// expectCard は path の画像が card を描いたものかを ETag で確かめる。
func expectCard(t *testing.T, env *testEnv, path string, card social.Card) {
	t.Helper()
	res := env.newClient().get(path)
	expectStatus(t, res, http.StatusOK)
	want := social.ETag(env.server.ogCard(card, env.server.ogImageDesign()))
	if got := res.Header.Get("ETag"); got != want || res.Header.Get("Content-Type") != "image/png" {
		t.Errorf("%s: ETag = %s (%s), want %s for %+v", path, got, res.Header.Get("Content-Type"), want, card)
	}
}

var ogTestPages = []string{"/", "/articles", "/categories/uncategorized", "/search"}

// 英語のトップ・一覧などの共有画像は英語のサイト名と説明で描き、記事と固定ページの画像に描くサイト名も言語に合わせる。
// 日本語のページは変わらない。公開専用モードでも同じ URL で開ける。
func TestEnglishPagesShareEnglishImage(t *testing.T) {
	t.Parallel()
	for name, cfg := range map[string]Config{"server": {}, "public-only": {PublicOnly: true}} {
		t.Run(name, func(t *testing.T) {
			env := newEnglishOGEnv(t, cfg, nil)
			c := env.newClient()
			for _, p := range ogTestPages {
				expectOGImage(t, c, p, jaSiteImage)
				expectOGImage(t, c, "/en"+p, enSiteImage)
			}
			expectCard(t, env, "/og-image/site.png", social.SiteCard(ogJaName, ogJaDesc))
			expectCard(t, env, "/en/og-image/site.png", social.SiteCard(ogEnName, ogEnDesc))
			footer := ago(time.Hour).In(jst).Format("2006.01.02")
			expectCard(t, env, "/og-image/haru.png", social.Card{Title: "春の報告", Category: "未分類", SiteName: ogJaName, Footer: footer})
			expectCard(t, env, "/og-image/spring.png", social.Card{Title: "Spring report", Category: "Uncategorized",
				ColorKey: "未分類", SiteName: ogEnName, Footer: footer})
			expectCard(t, env, "/og-image/access-en.png", social.Card{Title: "Access", SiteName: ogEnName})
		})
	}
}

// トップに固定ページを出すサイトも、英語のトップは英語の共有画像にする。
func TestEnglishFrontPageSharesEnglishImage(t *testing.T) {
	t.Parallel()
	env := newEnglishOGEnv(t, Config{}, func(db *sqlx.DB) { seedFrontPages(t, db) })
	c := env.newClient()
	expectOGImage(t, c, "/", jaSiteImage)
	expectOGImage(t, c, "/en/", enSiteImage)
	var page headlessPage
	decodeAPI(t, apiGet(t, env, "/api-data/pages/home-en.json"), &page)
	if page.SEO.Image.URL != enSiteImage {
		t.Errorf("home-en.json seo.image = %q, want %q", page.SEO.Image, enSiteImage)
	}
}

// 静的な書き出し（HTML のページを出さない外部表示の書き出しも）は、英語の共有画像を同じ URL で開けるように書き出す。
func TestExportWritesEnglishSiteImage(t *testing.T) {
	t.Parallel()
	for name, external := range map[string]string{"static": "", "headless": "https://www.example.com"} {
		t.Run(name, func(t *testing.T) {
			env := newEnglishOGEnv(t, Config{}, func(db *sqlx.DB) {
				seedFrontPages(t, db)
				if external != "" {
					setSettingForTest(t, db, settingExternalSiteURL, external)
				}
			})
			out := filepath.Join(t.TempDir(), "dist")
			if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: out}); err != nil {
				t.Fatalf("Export: %v", err)
			}
			for _, path := range []string{"/og-image/site.png", "/en/og-image/site.png"} {
				data, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(path)))
				if err != nil {
					t.Errorf("%s was not exported: %v", path, err)
					continue
				}
				if res := env.newClient().get(path); res.StatusCode != http.StatusOK || res.Body != string(data) {
					t.Errorf("%s differs from the server (status %d)", path, res.StatusCode)
				}
			}
			if external != "" {
				return
			}
			for file, want := range map[string]string{"en/index.html": enSiteImage, "en/articles/index.html": enSiteImage,
				"index.html": jaSiteImage, "articles/index.html": jaSiteImage} {
				data, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(file)))
				if err != nil {
					t.Fatal(err)
				}
				if got := metaContent(string(data), "og:image"); got != want {
					t.Errorf("%s: og:image = %q, want %q", file, got, want)
				}
			}
		})
	}
}

// 多言語対応が OFF のサイトは、英語の言語の記事の画像も日本語のサイト名で描き、英語の共有画像を出さない。
func TestEnglishSiteImageNeedsMultilingual(t *testing.T) {
	t.Parallel()
	env := newEnglishOGEnv(t, Config{}, func(db *sqlx.DB) {
		seedFrontPages(t, db)
		setSettingForTest(t, db, settingMultilingualEnabled, "0")
	})
	expectStatus(t, env.newClient().get("/en/og-image/site.png"), http.StatusNotFound)
	expectCard(t, env, "/og-image/access-en.png", social.Card{Title: "Access", SiteName: ogJaName})
	var page headlessPage
	decodeAPI(t, apiGet(t, env, "/api-data/pages/home.json"), &page)
	if page.SEO.Image.URL != jaSiteImage {
		t.Errorf("home.json seo.image = %q, want %q", page.SEO.Image, jaSiteImage)
	}
	out := filepath.Join(t.TempDir(), "dist")
	if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: out}); err != nil {
		t.Fatalf("Export: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "en")); !os.IsNotExist(err) {
		t.Errorf("en/ was exported: %v", err)
	}
}

// 共有画像を自分で設定したサイトは、英語のページもその画像を使う。英語のサイト名と説明が空なら日本語で描く。
func TestEnglishSiteImageFallbacks(t *testing.T) {
	t.Parallel()
	t.Run("custom image", func(t *testing.T) {
		const custom = UploadURLPrefix + "site-og-0123456789abcdef.webp"
		env := newEnglishOGEnv(t, Config{}, func(db *sqlx.DB) {
			seedFrontPages(t, db)
			setSettingForTest(t, db, settingSiteOGImage, custom)
		})
		c := env.newClient()
		for _, p := range ogTestPages {
			expectOGImage(t, c, "/en"+p, testBaseURL+custom)
		}
	})
	t.Run("no english values", func(t *testing.T) {
		env := newEnglishOGEnv(t, Config{}, func(db *sqlx.DB) {
			setSettingForTest(t, db, "site_name_en", "")
			setSettingForTest(t, db, "site_description_en", "")
		})
		expectCard(t, env, "/en/og-image/site.png", social.SiteCard(ogJaName, ogJaDesc))
	})
}

// headless の site.json の languages は、言語ごとのサイト全体の OGP 画像を持つ。どれも公開サーバーと静的な書き出しの
// 両方で開ける。
func TestHeadlessLanguagesCarrySiteImage(t *testing.T) {
	t.Parallel()
	const custom = UploadURLPrefix + "site-og-0123456789abcdef.webp"
	for _, tc := range []struct {
		name, external, custom, multilingual string
		want                                 map[string]string
	}{
		{name: "static", want: map[string]string{"ja": "/og-image/site.png", "en": "/en/og-image/site.png"}},
		{name: "headless", external: "https://www.example.com",
			want: map[string]string{"ja": "/og-image/site.png", "en": "/en/og-image/site.png"}},
		{name: "custom image", external: "https://www.example.com", custom: custom,
			want: map[string]string{"ja": custom, "en": custom}},
		{name: "multilingual off", multilingual: "0", want: map[string]string{"ja": "/og-image/site.png"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnglishOGEnv(t, Config{}, func(db *sqlx.DB) {
				for key, value := range map[string]string{settingExternalSiteURL: tc.external, settingSiteOGImage: tc.custom,
					settingMultilingualEnabled: tc.multilingual} {
					if value != "" {
						setSettingForTest(t, db, key, value)
					}
				}
			})
			if tc.custom != "" {
				if err := os.WriteFile(filepath.Join(env.uploadDir, path.Base(tc.custom)), testFaviconWebP, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			var site struct {
				Languages []struct {
					Lang  string       `json:"lang"`
					Image headlessLink `json:"image"`
				} `json:"languages"`
			}
			decodeAPI(t, apiGet(t, env, "/api-data/site.json"), &site)
			out := filepath.Join(t.TempDir(), "dist")
			if _, err := env.server.Export(context.Background(), ExportOptions{OutDir: out}); err != nil {
				t.Fatalf("Export: %v", err)
			}
			got := map[string]string{}
			for _, l := range site.Languages {
				got[l.Lang] = l.Image.Path
				if l.Image.URL != testBaseURL+l.Image.Path {
					t.Errorf("%s image url = %q", l.Lang, l.Image.URL)
				}
				res := env.newClient().get(l.Image.Path)
				expectStatus(t, res, http.StatusOK)
				file := l.Image.Path
				if tc.custom != "" {
					file = "/" + staticUploadDir + "/" + path.Base(tc.custom)
				}
				if data, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(file))); err != nil || string(data) != res.Body {
					t.Errorf("%s: exported %s differs from the server: %v", l.Lang, file, err)
				}
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("language images = %v, want %v", got, tc.want)
			}
		})
	}
}
