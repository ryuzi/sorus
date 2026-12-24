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
	"strconv"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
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
		settingDeployHookURL: "https://hook.example.org/changed", settingExternalSiteURL: "https://other-readers.example.org",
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

// markReflected は、今の内容を反映したことにする。
func markReflected(t *testing.T, s *Server) {
	t.Helper()
	content, err := s.readerContent(t.Context(), s.loadPublishConfig().destinationID(), s.getBaseURL())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.saveReflectSucceeded(time.Now(), content); err != nil {
		t.Fatal(err)
	}
}

// expectStaticPending は、静的サイトに「まだ反映していない変更」があるか（want）を確かめる。
func expectStaticPending(t *testing.T, s *Server, want bool, step string) {
	t.Helper()
	if pending, err := s.staticChangesPending(t.Context(), time.Now()); err != nil || pending != want {
		t.Errorf("%s: 未反映 = %t, %v, want %t", step, pending, err, want)
	}
}

// staticChange は、読者に見えるかもしれない変更1つ。change の後は undo（SQL）で元に戻す。
type staticChange struct {
	name, change, undo string
	// broad は、読者に見えなくても未反映になる変更か。タグの付いた画像（どのギャラリーに出るかを見分けない）と、記事の無いカテゴリ（ほかの
	// サイトが表示するかを見分けない）。
	broad bool
}

// staticChanges は、サイトの設定のほかに、書き出すサイトのもとになるものを、足す・変える・消す変更。同じ種類の、読者に見えるものと見えない
// ものを並べる。
func staticChanges() []staticChange {
	update := func(name, table, id, column, value, old string) staticChange {
		stmt := func(v string) string {
			return "UPDATE " + table + " SET " + column + " = '" + v + "' WHERE id = '" + id + "'"
		}
		return staticChange{name: name + "の" + column, change: stmt(value), undo: stmt(old), broad: table == "media" && id != "other"}
	}
	media := func(id, tags string) string {
		return `INSERT INTO media (id, filename, mime_type, path_original, alt, ai_tags, taken_at) VALUES ('` + id + `', '` + id + `.webp', 'image/webp', 'uploads/` + id +
			`.webp', '` + id + `', '` + tags + `', '2020-01-01 00:00:00');`
	}
	return []staticChange{
		{"記事のあるカテゴリの名前", "UPDATE categories SET name = '変えた名前' WHERE slug = 'used'", "UPDATE categories SET name = '使用中' WHERE slug = 'used'", false},
		{"記事のあるカテゴリのスラッグ", "UPDATE categories SET slug = 'moved' WHERE slug = 'used'", "UPDATE categories SET slug = 'used' WHERE slug = 'moved'", false},
		{"記事のあるカテゴリの説明", "UPDATE categories SET description = '変えた説明' WHERE slug = 'used'", "UPDATE categories SET description = '' WHERE slug = 'used'", false},
		{"記事のあるカテゴリの英語の名前", "UPDATE categories SET name_en = 'Changed' WHERE slug = 'used'", "UPDATE categories SET name_en = '' WHERE slug = 'used'", false},
		{"記事の無いカテゴリの名前", "UPDATE categories SET name = '変えた名前' WHERE slug = 'empty'", "UPDATE categories SET name = '空' WHERE slug = 'empty'", true},
		{"記事の無いカテゴリを消す", "DELETE FROM categories WHERE slug = 'empty'", "INSERT INTO categories (id, name, slug) VALUES (902, '空', 'empty')", true},
		{"記事の無いカテゴリを足す", "INSERT INTO categories (name, slug) VALUES ('新しい', 'new')", "DELETE FROM categories WHERE slug = 'new'", true},
		{"メニューにあるカテゴリの名前", "UPDATE categories SET name = '変えた名前' WHERE slug = 'linked'", "UPDATE categories SET name = 'リンク' WHERE slug = 'linked'", false},
		{"メニューにあるカテゴリを消す", "DELETE FROM categories WHERE slug = 'linked'", "INSERT INTO categories (id, name, slug) VALUES (903, 'リンク', 'linked')", false},

		update("トップのギャラリーの画像", "media", "top-1", "alt", "変えた代替", "top-1"),
		update("トップのギャラリーの画像", "media", "top-1", "caption", "変えた説明", ""),
		update("トップのギャラリーの画像", "media", "top-1", "ai_tags", "", "トップ"),
		update("トップのギャラリーの画像の、ギャラリーに関わらないタグ:", "media", "top-1", "ai_tags", "トップ, 2020年", "トップ"),
		update("トップのギャラリーの枚数より後の画像", "media", "top-9", "alt", "変えた代替", "top-9"),
		update("記事のギャラリーの画像", "media", "in-article", "alt", "変えた代替", "in-article"),
		update("記事のギャラリーの画像の、ギャラリーに関わらないタグ:", "media", "in-article", "ai_tags", "記事, 2020年", "記事"),
		update("年別の記事のギャラリーの画像", "media", "by-year", "ai_tags", "年別, 2021年", "年別, 2020年"),
		update("並びがばらばらのギャラリーの画像", "media", "shuffled", "alt", "変えた代替", "shuffled"),
		update("下書きのギャラリーの画像", "media", "in-draft", "alt", "変えた代替", "in-draft"),
		update("ギャラリーに出ない画像", "media", "other", "alt", "変えた代替", "other"),
		{"ギャラリーに出ない画像にタグを付ける", "UPDATE media SET ai_tags = 'ほか' WHERE id = 'other'", "UPDATE media SET ai_tags = '' WHERE id = 'other'", true},
		{"ギャラリーのタグの画像を足す", media("added", "記事"), "DELETE FROM media WHERE id = 'added'", true},
		{"タグの無い画像を足す", media("added", ""), "DELETE FROM media WHERE id = 'added'", false},
		{"ギャラリーの画像を消す", "DELETE FROM media WHERE id = 'in-article'", media("in-article", "記事"), true},

		{"公開中の記事を直す", "UPDATE articles SET title = '変えた題', version = version + 1 WHERE id = 'shown'", "UPDATE articles SET title = '見える記事', version = version - 1 WHERE id = 'shown'", false},
		{"公開をやめる", "UPDATE articles SET status = 'draft' WHERE id = 'shown'", "UPDATE articles SET status = 'published' WHERE id = 'shown'", false},
		{"下書きを直す", "UPDATE articles SET title = '変えた題', version = version + 1 WHERE id = 'hidden'", "UPDATE articles SET version = version - 1 WHERE id = 'hidden'", false},
		{"公開中の記事の添付資料の名前", "UPDATE attachments SET filename = '変えた資料.pdf' WHERE id = 'paper'", "UPDATE attachments SET filename = '資料.pdf' WHERE id = 'paper'", false},
		{"著者の表示名", "UPDATE users SET display_name = '変えた著者' WHERE id = 'author'", "UPDATE users SET display_name = '' WHERE id = 'author'", false},
		{"記事の無い人の表示名", "UPDATE users SET display_name = '変えた人' WHERE id = 'nobody'", "UPDATE users SET display_name = '' WHERE id = 'nobody'", false},
	}
}

// seedStaticChanges は staticChanges が変えるものを入れる。
func seedStaticChanges(t *testing.T, env *testEnv) {
	t.Helper()

	stmts := []string{
		`INSERT INTO categories (id, name, slug) VALUES (901, '使用中', 'used'), (902, '空', 'empty'), (903, 'リンク', 'linked')`,
		`INSERT INTO users (id, username, password_hash, role) VALUES ('author', 'author', '!', 'editor'), ('nobody', 'nobody', '!', 'editor')`,
	}
	image := func(id, tags, taken string) {
		stmts = append(stmts, `INSERT INTO media (id, filename, mime_type, path_original, alt, ai_tags, taken_at) VALUES ('`+id+`', '`+id+`.webp', 'image/webp', 'uploads/`+id+`.webp', '`+
			id+`', '`+tags+`', '`+taken+` 00:00:00')`)
	}
	for i := range 9 {
		image("top-"+strconv.Itoa(i+1), "トップ", "2020-02-"+strconv.Itoa(28-i))
	}
	image("in-article", "記事", "2020-01-01")
	image("in-draft", "下書き", "2020-01-01")
	image("by-year", "年別, 2020年", "2020-01-01")
	image("shuffled", "ばらばら", "2020-01-01")
	image("other", "", "2020-01-01")
	for _, stmt := range stmts {
		if _, err := env.db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	category := func(slug string) (id int64) {
		if err := env.db.Get(&id, "SELECT id FROM categories WHERE slug = ?", slug); err != nil {
			t.Fatal(err)
		}
		return id
	}
	for _, a := range []struct {
		id, status, title, gallery string
	}{{"shown", "published", "見える記事", `tag="記事" limit="4"`}, {"hidden", "draft", "下書き", `tag="下書き"`},
		{"years", "published", "年別", `tag="年別" year_filter="true"`}, {"random", "published", "ばらばら", `tag="ばらばら" sort="random"`}} {
		if _, err := env.db.Exec(`INSERT INTO articles (id, title, slug, content_markdown, author_id, category_id, status, published_at)
			VALUES (?, ?, ?, ?, 'author', ?, ?, '2024-01-01 00:00:00')`, a.id, a.title, a.id, ":::gallery "+a.gallery+"\n:::\n", category("used"), a.status); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := env.db.Exec(`INSERT INTO attachments (id, article_id, filename, file_path, file_size, mime_type, uploaded_by)
		VALUES ('paper', 'shown', '資料.pdf', 'paper.pdf', 3, 'application/pdf', 'author')`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.server.cfg.AttachmentDir, "paper.pdf"), []byte("pdf"), 0o600); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		settingSiteMenu:      `[{"type":"category","target":"linked","label":"リンク先"}]`,
		settingFrontSections: `[{"type":"gallery","tag":"トップ","limit":8},{"type":"cards","pages":["contact","research"]}]`,
	} {
		if err := env.server.putSetting(key, value); err != nil {
			t.Fatal(err)
		}
	}
}

// TestStaticPendingFollowsWhatReadersSee は、静的サイトの「まだ反映していない変更」が、書き出したサイトの中身が変わるとき（と、staticChange.broad の変更のとき）だけ出ることを、
// サイトの設定・カテゴリ・画像・記事を1つずつ変えて、実際の書き出しと比べて確かめる。元に戻せば、また未反映でなくなる。
func TestStaticPendingFollowsWhatReadersSee(t *testing.T) {
	t.Parallel()
	for _, mode := range []struct{ name, readers string }{{"SORUS が表示", ""}, {"ほかのサイトが表示", "https://readers.example.org"}} {
		t.Run(mode.name, func(t *testing.T) {
			t.Parallel()
			env := newHeadlessTestSite(t, Config{SiteName: "はじめのサイト名", BaseURL: "https://data.example.org", ShowAuthor: true}, true).env
			s := env.server
			if err := s.savePublishConfig(publishConfig{Kind: publishKindFolder, Folder: publishFolderConfig{Path: t.TempDir()}}); err != nil {
				t.Fatal(err)
			}
			setReaderSite(t, s, mode.readers)
			s.setRAGService(rag.NewService(env.db, nil))
			for _, slug := range []string{"related-1", "related-2"} { // 関連記事のカードを出す2つ。
				id := seedArticle(t, env.db, article.Article{Title: slug, Slug: slug, ContentMarkdown: "本文です。",
					Status: article.StatusPublished, PublishedAt: ago(time.Hour)})
				setEmbedding(t, env.db, id, []float32{1, 0})
			}
			seedStaticChanges(t, env)
			changed := changedSettings(t, env)
			markReflected(t, s)
			before := exportedFiles(t, s)
			check := func(name string, broad bool, change, undo func() error) {
				t.Helper()
				expectStaticPending(t, s, false, name+"を変える前")
				if err := change(); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				s.reloadSiteInfo()
				visible := !maps.Equal(before, exportedFiles(t, s))
				expectStaticPending(t, s, visible || broad, name)
				if err := undo(); err != nil {
					t.Fatalf("%s: undo: %v", name, err)
				}
				s.reloadSiteInfo()
				expectStaticPending(t, s, false, name+"を元に戻した後")
			}
			for _, item := range siteSettings {
				value, ok := changed[item.key]
				if !ok {
					t.Errorf("%s: 変えた値が無い。changedSettings に足す", item.key)
					continue
				}
				old, set := s.getSetting(item.key, ""), true
				if err := s.db.Get(&set, "SELECT count(*) > 0 FROM settings WHERE key = ?", item.key); err != nil {
					t.Fatal(err)
				}
				check(item.key, false, func() error { return s.putSetting(item.key, value) }, func() error {
					if set {
						return s.putSetting(item.key, old)
					}
					_, err := s.db.Exec("DELETE FROM settings WHERE key = ?", item.key)
					return err
				})
			}
			exec := func(stmt string) func() error {
				return func() error { _, err := s.db.Exec(stmt); return err }
			}
			for _, ch := range staticChanges() {
				check(ch.name, ch.broad, exec(ch.change), exec(ch.undo))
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
	markReflected(t, s)
	expectRedirect(t, adm.postForm("/admin/publish", form), "/admin/publish?flash=publish_saved")
	expectStaticPending(t, s, false, "変えずに保存")
	form.Set("folder_site_url", "https://moved.example.org")
	expectRedirect(t, adm.postForm("/admin/publish", form), "/admin/publish?flash=publish_saved")
	expectStaticPending(t, s, true, "公開サイトの URL")
}

// TestReflectedSiteURLIsNotPending は、公開先が教えた URL を反映が公開サイトの URL に入れても、反映を終えた直後に「まだ反映していない変更」に
// ならず、その後に利用者が変えた URL はなることを確かめる。
func TestReflectedSiteURLIsNotPending(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{"id": "site-1", "ssl_url": "https://site-1.netlify.app"}
		if strings.Contains(r.URL.Path, "/deploys") {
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
		expectStaticPending(t, s, false, "反映の直後")
	}
	if err := s.saveBaseURL("https://mine.example.org"); err != nil {
		t.Fatal(err)
	}
	expectStaticPending(t, s, true, "利用者が変えた URL")
}
