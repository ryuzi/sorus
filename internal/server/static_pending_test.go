package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/publish"
	"sorus/internal/rag"
)

// changedSettings は、サイトの設定（siteSettings）を1つずつ変えるときの、headlessTestSite の値とは違う値。
func changedSettings(t *testing.T, env *testEnv) map[string]string {
	t.Helper()
	adm := env.loggedIn(admin)
	image := func(key string) string {
		item, _ := siteImageFor(key)
		saveSiteImage(t, adm, item.field, "image.png", "image/png", pngBytes(t, 1200, 630))
		u := env.setting(key)
		if _, err := env.db.Exec("DELETE FROM settings WHERE key = ?", key); err != nil {
			t.Fatal(err)
		}
		return u
	}
	return map[string]string{
		"site_name": "変えたサイト名", "site_name_en": "Changed site name",
		"site_description": "変えた説明", "site_description_en": "Changed description",
		"base_url": "https://changed.example.org", "copyright": "変えた表記", "analytics_tag": `<script src="https://stats.example.org/changed.js"></script>`,
		settingMultilingualEnabled: "0", settingShowAuthor: "0",
		settingFavicon: image(settingFavicon), settingSiteOGImage: image(settingSiteOGImage), settingOGImageDesign: "rich",
		settingAIEnabled: "0", settingDeployHookURL: "https://hook.example.org/changed", settingExternalSiteURL: "https://other-readers.example.org",
		settingTheme: "magazine", settingShowFrontCardImages: "true", settingShowArticleCardImages: "false", settingShowRelatedCardImages: "false",
		settingSiteMenu:       `[{"type":"page","target":"contact","label":"変えたメニュー"}]`,
		settingSiteFooterMenu: `[{"type":"page","target":"about","label":"変えたフッター"}]`,
		settingFrontPage:      "research",
		settingFrontSections:  `[{"type":"cards","pages":["contact"]}]`,
	}
}

// exportedFiles は今のサイトを書き出したときの、ファイルごとの内容の印（読者に見えない、配信の設定の _headers を除く）。
func exportedFiles(t *testing.T, s *Server) map[string][32]byte {
	t.Helper()
	dir, _, err := s.ExportToTemp(context.Background(), ExportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	files := map[string][32]byte{}
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		files[p[len(dir):]] = sha256.Sum256(data)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	delete(files, "/_headers")
	return files
}

// TestStaticPendingFollowsWhatReadersSee は、静的サイトの「まだ反映していない変更」が、サイトの設定のうち、書き出したサイトの中身が
// 変わる項目のときだけ出ることを、項目を1つずつ変えて実際の書き出しと比べて確かめる。
func TestStaticPendingFollowsWhatReadersSee(t *testing.T) {
	t.Parallel()
	for _, mode := range []struct{ name, readers, entry string }{
		{"SORUS が表示", "", "index.html"},
		{"ほかのサイトが表示", "https://readers.example.org", "api-data/site.json"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			env := newHeadlessTestSite(t, Config{SiteName: "はじめのサイト名", BaseURL: "https://data.example.org", ShowAuthor: true}, true).env
			s := env.server
			cfg := publishConfig{Kind: publishKindFolder, Folder: publishFolderConfig{Path: t.TempDir()}}
			if err := s.savePublishConfig(cfg); err != nil {
				t.Fatal(err)
			}
			setReaderSite(t, s, mode.readers)
			s.setRAGService(rag.NewService(env.db, nil))
			for _, slug := range []string{"related-1", "related-2"} { // 関連記事のカードを出す2つ。
				id := seedArticle(t, env.db, article.Article{Title: slug, Slug: slug, ContentMarkdown: "本文です。",
					Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
				setEmbedding(t, env.db, id, []float32{1, 0})
			}
			if _, err := s.db.Exec("UPDATE articles SET updated_at = published_at WHERE published_at IS NOT NULL"); err != nil {
				t.Fatal(err)
			}
			if err := s.savePublishManifest(cfg.destinationID(), publish.Manifest{mode.entry: {}}); err != nil {
				t.Fatal(err)
			}
			changed := changedSettings(t, env)
			for _, item := range siteSettings {
				value, ok := changed[item.key]
				if !ok {
					t.Errorf("%s: 変えた値が無い。changedSettings に足す", item.key)
					continue
				}
				baseline := time.Now().Add(-time.Minute).UTC()
				if _, err := s.db.Exec("UPDATE settings SET updated_at = ?", baseline); err != nil {
					t.Fatal(err)
				}
				if err := s.saveReflectSucceeded(baseline, ""); err != nil {
					t.Fatal(err)
				}
				if pending, err := s.staticChangesPending(t.Context(), time.Now()); err != nil || pending {
					t.Fatalf("%s: pending before the change = %t, %v", item.key, pending, err)
				}
				before := exportedFiles(t, s)
				old, set := s.getSetting(item.key, ""), true
				if err := s.db.Get(&set, "SELECT count(*) > 0 FROM settings WHERE key = ?", item.key); err != nil {
					t.Fatal(err)
				}
				if err := s.putSetting(item.key, value); err != nil {
					t.Fatal(err)
				}
				s.reloadSiteInfo()
				visible := !maps.Equal(before, exportedFiles(t, s))
				if pending, err := s.staticChangesPending(t.Context(), time.Now()); err != nil || pending != visible {
					t.Errorf("%s: 未反映 = %t, %v。書き出したサイトが変わったか = %t", item.key, pending, err, visible)
				}
				if set {
					err := s.putSetting(item.key, old)
					if err != nil {
						t.Fatal(err)
					}
				} else if _, err := s.db.Exec("DELETE FROM settings WHERE key = ?", item.key); err != nil {
					t.Fatal(err)
				}
				s.reloadSiteInfo()
			}
		})
	}
}

// TestSavingPublishPageUnchangedIsNotPending は、公開先の画面を変えずに保存しても、公開サイトの URL が未反映の変更にならないことを確かめる。
func TestSavingPublishPageUnchangedIsNotPending(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	s := env.server
	adm := env.loggedIn(admin)
	form := url.Values{"kind": {publishKindFolder}, "folder_path": {t.TempDir()}, "folder_site_url": {"https://site.example.org"}}
	expectRedirect(t, adm.postForm("/admin/publish", form), "/admin/publish?flash=publish_saved_first")
	baseline := time.Now().Add(-time.Minute).UTC()
	if _, err := s.db.Exec("UPDATE settings SET updated_at = ?", baseline); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE articles SET updated_at = ?, published_at = ? WHERE published_at IS NOT NULL", baseline, baseline); err != nil {
		t.Fatal(err)
	}
	if err := s.savePublishManifest(s.loadPublishConfig().destinationID(), publish.Manifest{"index.html": {}}); err != nil {
		t.Fatal(err)
	}
	if err := s.saveReflectSucceeded(baseline, ""); err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		if pending, err := s.staticChangesPending(t.Context(), time.Now()); err != nil || pending != want {
			t.Errorf("staticChangesPending() = %t, %v, want %t", pending, err, want)
		}
	}
	expectRedirect(t, adm.postForm("/admin/publish", form), "/admin/publish?flash=publish_saved")
	check(false)
	form.Set("folder_site_url", "https://moved.example.org")
	expectRedirect(t, adm.postForm("/admin/publish", form), "/admin/publish?flash=publish_saved")
	check(true)
}

// TestReflectedSiteURLIsNotPending は、公開先が教えた URL を反映が公開サイトの URL に入れても、反映を終えた直後に「まだ反映していない変更」に
// ならず、その後に利用者が変えた URL はなることを確かめる。
func TestReflectedSiteURLIsNotPending(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{"id": "site-1", "ssl_url": "https://site-1.netlify.app"}
		if strings.Contains(r.URL.Path, "/deploys") {
			time.Sleep(1100 * time.Millisecond) // 設定を保存した日時は秒の単位。URL を、反映を始めたのと違う秒に入れさせる。
			body = map[string]any{"id": "dep-1", "state": "ready", "required": []string{}, "ssl_url": "https://site-1.netlify.app"}
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer api.Close()
	oldAPI := publishNetlifyAPI
	publishNetlifyAPI = api.URL + "/api/v1"
	defer func() { publishNetlifyAPI = oldAPI }()

	env := newTestEnv(t)
	s := env.server
	if err := s.savePublishConfig(publishConfig{Kind: publishKindNetlify, Netlify: publishNetlifyConfig{SiteID: "site-1", Token: "token-secret"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.putSetting(settingPublishActiveMethod, publishMethodStatic); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		out, err := s.mcpPublishSite(t.Context(), false, time.Minute)
		if err != nil {
			t.Fatalf("publish %d = %+v, %v", i, out, err)
		}
		if got := env.setting("base_url"); got != "https://site-1.netlify.app" {
			t.Fatalf("base_url = %q", got)
		}
		if pending, err := s.staticChangesPending(t.Context(), time.Now()); err != nil || pending {
			t.Errorf("publish %d: staticChangesPending() = %t, %v, want false", i, pending, err)
		}
	}
	time.Sleep(1100 * time.Millisecond)
	if err := s.saveBaseURL("https://mine.example.org"); err != nil {
		t.Fatal(err)
	}
	if pending, err := s.staticChangesPending(t.Context(), time.Now()); err != nil || !pending {
		t.Errorf("after the user changed the URL: staticChangesPending() = %t, %v, want true", pending, err)
	}
}
