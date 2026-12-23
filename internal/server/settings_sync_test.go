package server

import (
	"cmp"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/static"
)

// 複数の管理者・PC で設定を変えるときの決まり（docs/architecture/sync.md §3）を、2台の PC と公開サーバーで確かめる。

// settingValues は e の項目 keys の保存した値。設定していない項目は "(未設定)"。
func settingValues(t *testing.T, e *testEnv, keys ...string) map[string]string {
	t.Helper()
	out := make(map[string]string, len(keys))
	for _, key := range keys {
		value := "(未設定)"
		if err := e.db.Get(&value, `SELECT value FROM settings WHERE key = ?`, key); err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		out[key] = value
	}
	return out
}

func expectSettings(t *testing.T, where string, e *testEnv, want map[string]string) {
	t.Helper()
	for key, value := range want {
		if got := settingValues(t, e, key)[key]; got != value {
			t.Errorf("%s: %s = %q, want %q", where, key, got, value)
		}
	}
}

// settingLabel は項目 key の、設定の画面の見出し。
func settingLabel(key string) string {
	item, _ := siteSettingFor(key)
	return i18n.Translate("ja", item.label)
}

// seedPageOnBoth は PC と公開サーバーの両方に、同じ固定ページを置く。
func seedPageOnBoth(t *testing.T, e *remoteEnv, title, slug string) {
	t.Helper()
	page := article.Article{Title: title, Slug: slug, ContentMarkdown: "本文", Status: article.StatusPublished, PublishedAt: ago(time.Hour)}
	page.ID = seedPage(t, e.local.db, page)
	seedPage(t, e.remote.db, page)
}

// saveSiteImage は PC の基本設定の画面で、欄 field に画像 data を選んで保存する。
func saveSiteImage(t *testing.T, adm *client, field, filename, contentType string, data []byte) {
	t.Helper()
	form := formValues(t, openSettings(t, adm, generalPath).Body, generalPath)
	form.Del(CSRFFormField)
	expectStatus(t, adm.postSettingsWithFile(form, field, filename, contentType, data), http.StatusSeeOther)
}

// siteImageFiles は e の uploads にある、画像のファイルを持つ設定（Favicon・SNS 共有用サムネイル）のファイルの URL。
func siteImageFiles(t *testing.T, e *testEnv) []string {
	t.Helper()
	urls := []string{}
	entries, err := os.ReadDir(e.uploadDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "favicon-") || strings.Contains(entry.Name(), "site-og-") {
			urls = append(urls, UploadURLPrefix+entry.Name())
		}
	}
	return urls
}

func uploadPath(e *testEnv, u string) string {
	return filepath.Join(e.uploadDir, strings.TrimPrefix(u, UploadURLPrefix))
}

// openSettings は PC の設定の画面 path を開いて、そのときの画面を返す。
func openSettings(t *testing.T, adm *client, path string) *response {
	t.Helper()
	page := adm.get(path)
	expectStatus(t, page, http.StatusOK)
	return page
}

const (
	generalPath    = "/admin/settings/general"
	themePath      = "/admin/settings/theme"
	cardImagesPath = "/admin/settings/theme/card-images"
	structurePath  = "/admin/settings/structure"
)

// 別々の項目を変えた2台が続けて反映すると、確認なしにどちらの変更も公開サーバーに残り、もう一方の PC にも届く。
func TestSettingsSeparateItemsAreBothKept(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	saveGeneral(t, admA, url.Values{"site_name": {"名前"}, "copyright": {"(c) 初め"}, "site_description": {"説明"}})
	saveStructure(t, admA, "メニュー")
	pushToServer(t, admA)
	b, admB := joinPC(t, a)
	syncPC(t, b)

	saveGeneral(t, admA, url.Values{"site_name": {"A の名前"}, "og_image_design": {"rich"}})
	postOpenedForm(t, admA, openSettings(t, admA, themePath), cardImagesPath, url.Values{settingShowFrontCardImages: {"1"}})
	saveStructure(t, admA, "A のメニュー")
	pushToServer(t, admA)

	changeSetting(t, b.local.server, "copyright", "(c) B")
	changeSetting(t, b.local.server, settingShowRelatedCardImages, "false")
	changeSetting(t, b.local.server, settingFrontSections, frontSectionsValue(FrontSection{Type: FrontSectionArticleList, Title: "新しい記事"}))
	pushToServer(t, admB)
	syncPC(t, a)

	menu := a.remote.setting(settingSiteMenu)
	if !strings.Contains(menu, "A のメニュー") {
		t.Errorf("site_menu on the server = %s", menu)
	}
	want := map[string]string{
		"site_name": "A の名前", "copyright": "(c) B", "site_description": "説明", settingOGImageDesign: "rich",
		settingShowFrontCardImages: "true", settingShowRelatedCardImages: "false",
		settingSiteMenu: menu, settingFrontSections: frontSectionsValue(FrontSection{Type: FrontSectionArticleList, Title: "新しい記事"}),
	}
	expectSettings(t, "server", a.remote.testEnv, want)
	expectSettings(t, "PC A", a.local, want)
	expectSettings(t, "PC B", b.local, want)
	expectDirty(t, a, "")
	expectDirty(t, b, "")
}

// 空にした・OFF にした・メニューを空にした変更も届き、起動し直さなくても公開ページに出る。
func TestSettingsClearedValuesReachOtherPC(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	seedPageOnBoth(t, a, "会社概要", "about")
	saveGeneral(t, admA, url.Values{"site_description": {"消す説明"}, "copyright": {"(c) 消す"}, settingShowAuthor: {"1"}, settingMultilingualEnabled: {"1"}})
	saveStructure(t, admA, "消すメニュー")
	changeSetting(t, a.local.server, settingFrontPage, "about")
	changeSetting(t, a.local.server, settingShowArticleCardImages, "true")
	pushToServer(t, admA)
	b, _ := joinPC(t, a)
	syncPC(t, b)
	expectContains(t, b.local.newClient().get("/articles").Body, "消すメニュー")
	expectSettings(t, "PC B before", b.local, map[string]string{"site_description": "消す説明", settingShowAuthor: "1", settingMultilingualEnabled: "1", settingFrontPage: "about"})

	saveGeneral(t, admA, url.Values{"site_description": {""}, "copyright": {""}, settingShowAuthor: nil, settingMultilingualEnabled: nil})
	expectRedirect(t, admA.postForm(structurePath, structureForm(nil, "")), structurePath+"?flash=structure_saved")
	postOpenedForm(t, admA, openSettings(t, admA, themePath), cardImagesPath, url.Values{settingShowArticleCardImages: nil})
	pushToServer(t, admA)
	syncPC(t, b)

	want := map[string]string{"site_description": "", "copyright": "", settingShowAuthor: "0", settingMultilingualEnabled: "0",
		settingSiteMenu: "[]", settingFrontPage: "", settingShowArticleCardImages: "false"}
	expectSettings(t, "server", a.remote.testEnv, want)
	expectSettings(t, "PC B", b.local, want)
	if s := b.local.server; s.getSiteDescription() != "" || s.getShowAuthor() || s.isMultilingualEnabled() {
		t.Error("cleared settings are not used until a restart")
	}
	expectNotContains(t, b.local.newClient().get("/articles").Body, "消すメニュー")
	expectDirty(t, b, "")
}

// 独自テーマのファイルと共有画像の実体も届き、もう一方の PC の公開ページに出る。同じ ID のまま中身を変えたテーマも届く。
func TestSettingsThemeFilesAndImageReachOtherPC(t *testing.T) {
	t.Parallel()
	a, _, _ := newRemoteThemeEnv(t, false)
	admA := a.local.loggedIn(admin)
	install := func(name string) {
		t.Helper()
		res := admA.postThemeZip("paper.zip", testThemeZip(t, "paper", testThemeFiles("paper", name)))
		expectStatus(t, res, http.StatusSeeOther)
	}
	install("ペーパー")
	postOpenedForm(t, admA, openSettings(t, admA, themePath), themePath, url.Values{"theme": {"paper"}})
	saveSiteImage(t, admA, "site_og_image", "banner.png", "image/png", pngBytes(t, 64, 64))
	pushToServer(t, admA)

	b, admB := joinPC(t, a)
	syncPC(t, b)
	b.local.server.WaitForMediaSync(t.Context()) // ファイルは記事の取り込みと別に受け取る。
	image := a.remote.setting(settingSiteOGImage)
	if image == "" {
		t.Fatal("the site image did not reach the server")
	}
	expectSettings(t, "PC B", b.local, map[string]string{"theme": "paper", settingSiteOGImage: image})
	if _, err := os.Stat(uploadPath(b.local, image)); err != nil {
		t.Errorf("site image file on PC B: %v", err)
	}
	reader := b.local.newClient()
	remoteThemeStylesheet(t, reader, "paper")
	if got := metaContent(reader.get("/").Body, "og:image"); !strings.HasSuffix(got, image) {
		t.Errorf("og:image on PC B = %q, want %s", got, image)
	}
	expectDirty(t, b, "")

	// 中身だけを変えても、テーマの変更として届く。
	install("新しいペーパー")
	expectDirty(t, a, remoteDirtyTheme)
	pushToServer(t, admA)
	syncPC(t, b)
	b.local.server.WaitForMediaSync(t.Context())
	if th, ok := b.local.server.themeCatalog().Get("paper"); !ok || th.Label("ja") != "新しいペーパー" {
		t.Errorf("theme on PC B = %v %q", ok, th.Label("ja"))
	}
	expectDirty(t, b, "")
	expectContains(t, openSettings(t, admB, themePath).Body, "新しいペーパー")

	// 共有画像を自動生成に戻した変更も届く。
	saveGeneral(t, admA, url.Values{"site_og_image_reset": {"1"}})
	pushToServer(t, admA)
	syncPC(t, b)
	b.local.server.WaitForMediaSync(t.Context())
	expectSettings(t, "PC B after the reset", b.local, map[string]string{settingSiteOGImage: ""})
}

// 設定の画面を開くと、定期の同期を待たずに、ほかの PC の変更が出る。続けて開いた画面では読み直さない。
func TestSettingsScreenShowsOtherPCsChange(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	b, admB := joinPC(t, a)
	saveGeneral(t, admA, url.Values{"site_name": {"A が変えた名前"}})
	pushToServer(t, admA)
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(openSettings(t, admB, generalPath).Body, "A が変えた名前") {
		if time.Now().After(deadline) {
			t.Fatal("the general settings screen never shows the other PC's change")
		}
		time.Sleep(50 * time.Millisecond)
	}
	saveGeneral(t, admA, url.Values{"site_name": {"次の名前"}})
	pushToServer(t, admA)
	openSettings(t, admB, generalPath)
	b.local.server.WaitForMediaSync(t.Context())
	expectSettings(t, "PC B within the interval", b.local, map[string]string{"site_name": "A が変えた名前"})
}

// 同じ項目を両方で変えていたら、何も変えずに重なりの一覧を返し、選んだ方の内容になる。重なっていない変更も、選ぶまで送らない。
func TestSettingsConflictAsksAndAppliesTheChoice(t *testing.T) {
	t.Parallel()
	const hookA, hookB = "https://hooks.example.com/secret-a", "https://hooks.example.com/secret-b"
	a, admA := newCategoryEnv(t)
	saveGeneral(t, admA, url.Values{"site_name": {"名前"}, "copyright": {"(c) 初め"}, "site_description": {"説明"}})
	saveStructure(t, admA, "メニュー")
	changeSetting(t, a.local.server, settingDeployHookURL, "https://hooks.example.com/first")
	createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", "説明"))
	createCategoryOnPC(t, admA, categoryValues("消す", "old", ""))
	pushToServer(t, admA)
	b, admB := joinPC(t, a)
	syncPC(t, b)

	saveGeneral(t, admA, url.Values{"site_name": {"A の名前"}, "copyright": {"(c) A"}})
	saveStructure(t, admA, "A のメニュー")
	changeSetting(t, a.local.server, settingDeployHookURL, hookA)
	editCategoryOnPC(t, admA, a.local.db, "news", categoryValues("A のカテゴリ", "news", "説明"))
	editCategoryOnPC(t, admA, a.local.db, "old", categoryValues("残す", "old", ""))
	pushToServer(t, admA)

	saveOnB := func() {
		t.Helper()
		s := b.local.server
		changeSetting(t, s, "site_name", "B の名前")
		changeSetting(t, s, "copyright", "(c) B")
		changeSetting(t, s, "site_description", "B だけが変えた説明")
		changeSetting(t, s, settingDeployHookURL, hookB)
		changeSetting(t, s, settingSiteMenu, menuValue([]MenuItem{{Type: MenuItemURL, Label: "B のメニュー", Target: "https://b.example.jp/"}}))
	}
	saveOnB()
	editCategoryOnPC(t, admB, b.local.db, "news", categoryValues("B のカテゴリ", "news", "B の説明"))
	deleteCategoryOnPC(t, admB, b.local.db, "old")

	state := func() map[string]string {
		values := settingValues(t, a.remote.testEnv, "site_name", "copyright", "site_description", settingDeployHookURL, settingSiteMenu)
		values["categories"] = strings.Join(categoryLines(t, a.remote.db), "\n")
		return values
	}
	before := state()
	res := admB.postJSON(testPushPath, nil, nil)
	expectStatus(t, res, http.StatusConflict)
	expectNotContains(t, res.Body, "secret-a", "secret-b")
	if after := state(); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("the server changed before the choice:\n%v\n%v", before, after)
	}
	conflicts := pushResult(t, admB, nil, http.StatusConflict).Conflicts
	labels := conflictLabels(conflicts)
	for _, key := range []string{"site_name", "copyright", settingDeployHookURL, settingSiteMenu} {
		if label := settingLabel(key); !slices.Contains(labels, label) {
			t.Errorf("conflicts = %q, want %q", labels, label)
		}
	}
	if len(labels) != 6 {
		t.Errorf("conflicts = %q, want 6 items (the description that only B changed is not asked)", labels)
	}
	for _, at := range conflicts {
		if at.Label == settingLabel("site_name") && (at.Server.Text != "A の名前" || at.Local.Text != "B の名前") {
			t.Errorf("site name conflict = %+v", at)
		}
	}
	expectDirty(t, b, "general,category,structure")

	// サイト名だけは公開サーバーの内容にし、ほかはこの PC の内容にする。
	pushResult(t, admB, choose(conflicts, settingLabel("site_name")), http.StatusOK)
	want := map[string]string{"site_name": "A の名前", "copyright": "(c) B", "site_description": "B だけが変えた説明", settingDeployHookURL: hookB}
	expectSettings(t, "server", a.remote.testEnv, want)
	expectSettings(t, "PC B", b.local, want)
	expectCategories(t, a.remote.db, categoryLine("news", "B のカテゴリ", "B の説明", "", ""))
	if got := a.remote.setting(settingSiteMenu); !strings.Contains(got, "B のメニュー") {
		t.Errorf("site_menu on the server = %s", got)
	}
	expectDirty(t, b, "")
	syncPC(t, a)
	expectSettings(t, "PC A", a.local, want)
	expectDirty(t, a, "")
}

// 選んでいる間に公開サーバーの内容がさらに変わったら、選んだ結果を使わずに、もう一度尋ねる。この PC の内容を変えていても同じ。
func TestSettingsConflictAsksAgainWhenChanged(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	saveGeneral(t, admA, url.Values{"site_name": {"名前"}})
	pushToServer(t, admA)
	b, admB := joinPC(t, a)
	syncPC(t, b)
	saveGeneral(t, admA, url.Values{"site_name": {"A の名前"}})
	pushToServer(t, admA)
	changeSetting(t, b.local.server, "site_name", "B の名前")

	first := pushResult(t, admB, nil, http.StatusConflict).Conflicts
	saveGeneral(t, admA, url.Values{"site_name": {"A の次の名前"}})
	pushToServer(t, admA)
	second := pushResult(t, admB, choose(first), http.StatusConflict).Conflicts
	if len(second) != 1 || second[0].Server.Text != "A の次の名前" {
		t.Fatalf("second question = %+v", second)
	}
	expectSettings(t, "server", a.remote.testEnv, map[string]string{"site_name": "A の次の名前"})

	changeSetting(t, b.local.server, "site_name", "B の次の名前")
	third := pushResult(t, admB, choose(second), http.StatusConflict).Conflicts
	if len(third) != 1 || third[0].Local.Text != "B の次の名前" {
		t.Fatalf("third question = %+v", third)
	}
	pushResult(t, admB, choose(third), http.StatusOK)
	expectSettings(t, "server", a.remote.testEnv, map[string]string{"site_name": "B の次の名前"})
	expectDirty(t, b, "")
}

// 両方で同じ値に変えていれば尋ねない。元の値に戻した項目も、送るものが無いので尋ねない。
func TestSettingsSameValueIsNotAsked(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	saveGeneral(t, admA, url.Values{"site_name": {"名前"}, "copyright": {"(c) 初め"}})
	createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", ""))
	pushToServer(t, admA)
	b, admB := joinPC(t, a)
	syncPC(t, b)
	saveGeneral(t, admA, url.Values{"site_name": {"同じ名前"}, "copyright": {"(c) A"}})
	editCategoryOnPC(t, admA, a.local.db, "news", categoryValues("ニュース", "news", ""))
	pushToServer(t, admA)

	changeSetting(t, b.local.server, "site_name", "同じ名前")
	changeSetting(t, b.local.server, "copyright", "(c) B")
	changeSetting(t, b.local.server, "copyright", "(c) 初め")
	editCategoryOnPC(t, admB, b.local.db, "news", categoryValues("ニュース", "news", ""))
	pushToServer(t, admB)
	want := map[string]string{"site_name": "同じ名前", "copyright": "(c) A"}
	expectSettings(t, "server", a.remote.testEnv, want)
	expectSettings(t, "PC B", b.local, want)
	expectDirty(t, b, "")
}

// 反映の途中でこの PC に保存した変更は、反映が終わっても未反映のまま残り、次の反映で届く。
func TestSettingsChangedDuringPushStayPending(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	during := func() {}
	lost := false
	categorySyncProxy(t, e, func() { during() }, &lost)
	changeSetting(t, e.local.server, "site_name", "送った名前")
	changeSetting(t, e.local.server, "copyright", "(c) 送った")
	during = func() {
		changeSetting(t, e.local.server, "site_name", "後から変えた名前")
		changeSetting(t, e.local.server, settingShowAuthor, "1")
	}
	pushToServer(t, adm)
	expectSettings(t, "server", e.remote.testEnv, map[string]string{"site_name": "送った名前", "copyright": "(c) 送った", settingShowAuthor: "(未設定)"})
	expectSettings(t, "PC", e.local, map[string]string{"site_name": "後から変えた名前", settingShowAuthor: "1"})
	expectDirty(t, e, "general")
	during = func() {}
	pushToServer(t, adm)
	expectSettings(t, "server", e.remote.testEnv, map[string]string{"site_name": "後から変えた名前", settingShowAuthor: "1"})
	expectDirty(t, e, "")
}

// 公開サーバーが受け取った後に応答が届かなくても、もう一度押せば同じ結果になる。重なりで選んだ後でも、同じことを尋ね直さない。
func TestSettingsPushAgainAfterLostResponse(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	lost := false
	categorySyncProxy(t, e, func() {}, &lost)
	saveGeneral(t, adm, url.Values{"site_name": {"名前"}, "copyright": {"(c) 初め"}})
	saveStructure(t, adm, "メニュー")
	pushToServer(t, adm)

	saveGeneral(t, adm, url.Values{"site_name": {"次の名前"}, "copyright": {""}})
	saveStructure(t, adm, "次のメニュー")
	changeSetting(t, e.remote.server, "site_name", "ほかの管理者の名前")
	conflicts := pushResult(t, adm, nil, http.StatusConflict).Conflicts
	lost = true
	pushResult(t, adm, choose(conflicts), http.StatusBadGateway)
	expectDirty(t, e, "general,structure")
	lost = false
	pushToServer(t, adm)
	expectSettings(t, "server", e.remote.testEnv, map[string]string{"site_name": "次の名前", "copyright": ""})
	if got := e.remote.setting(settingSiteMenu); !strings.Contains(got, "次のメニュー") {
		t.Errorf("site_menu on the server = %s", got)
	}
	expectDirty(t, e, "")
}

// 初めて公開サーバーを作った人が、使い込んだ PC から反映しても、質問を並べない。
func TestSettingsFirstPushToNewServerAsksNothing(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t)
	adm := e.local.loggedIn(admin)
	saveGeneral(t, adm, url.Values{"site_name": {"使い込んだサイト"}, "copyright": {"(c) 初め"}, settingShowAuthor: {"1"}})
	saveStructure(t, adm, "メニュー")
	postOpenedForm(t, adm, openSettings(t, adm, themePath), themePath, url.Values{"theme": {"magazine"}})
	postOpenedForm(t, adm, openSettings(t, adm, themePath), cardImagesPath, url.Values{settingShowFrontCardImages: {"1"}})
	createCategoryOnPC(t, adm, categoryValues("お知らせ", "news", ""))
	editCategoryOnPC(t, adm, e.local.db, "uncategorized", categoryValues("その他", "other", ""))
	e.configure("root", auth.RoleAdmin)
	expectDirty(t, e, "general,category,theme,structure")
	pushToServer(t, adm)
	expectSettings(t, "server", e.remote.testEnv, map[string]string{"site_name": "使い込んだサイト", "copyright": "(c) 初め",
		settingShowAuthor: "1", "theme": "magazine", settingShowFrontCardImages: "true"})
	expectDirty(t, e, "")
}

// 同じ公開サーバーにつなぎ直しても、最後にそろった値を覚えている。別の公開サーバーにつないだら、違う項目だけを尋ねる（だれも決めていない
// 項目は、公開サーバーが使っている初期値と比べる）。
func TestSettingsReconnectAndOtherServer(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	saveGeneral(t, adm, url.Values{"site_name": {"名前"}, "copyright": {"(c) 初め"}, "site_description": {"説明"}})
	pushToServer(t, adm)
	changeSetting(t, e.remote.server, "copyright", "(c) ほかの管理者")
	e.configure("root2", auth.RoleAdmin) // 同じ公開サーバーの、新しい招待。
	expectDirty(t, e, "")
	syncPC(t, e)
	expectSettings(t, "PC after reconnecting", e.local, map[string]string{"site_name": "名前", "copyright": "(c) ほかの管理者"})

	next := newSyncEnv(t)
	changeSetting(t, next.server, "site_name", "別のサイト")
	changeSetting(t, next.server, "copyright", "(c) ほかの管理者")
	if err := e.local.server.saveRemoteConfig(remoteConfig{URL: next.srv.URL, SyncPath: next.server.cfg.SyncAPIPath, Token: next.token("root", auth.RoleAdmin)}); err != nil {
		t.Fatal(err)
	}
	pushChoosingThisPC(t, adm, settingLabel("site_name"), settingLabel("site_description"))
	expectSettings(t, "other server", next.testEnv, map[string]string{"site_name": "名前", "copyright": "(c) ほかの管理者", "site_description": "説明"})
	expectDirty(t, e, "")
}

// 開いたままの画面を保存しても、その間に取り込んだ値を古い値に戻さず、利用者がその画面で変えた項目だけを保存する。
func TestStaleSettingsScreensKeepReceivedValues(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	saveGeneral(t, admA, url.Values{"site_name": {"名前"}, "copyright": {"(c) 初め"}, "site_description": {"1行目\n2行目"}})
	saveStructure(t, admA, "メニュー")
	postOpenedForm(t, admA, openSettings(t, admA, themePath), themePath, url.Values{"theme": {"docs"}})
	createCategoryOnPC(t, admA, fullCategoryValues("お知らせ", "news", "説明", "News", "About"))
	pushToServer(t, admA)
	b, admB := joinPC(t, a)
	syncPC(t, b)
	editPath := fmt.Sprintf("%s/%d/edit", categorySettingsPath, categoryID(t, b.local.db, "news"))
	general, appearance, structure, category := openSettings(t, admB, generalPath), openSettings(t, admB, themePath), openSettings(t, admB, structurePath), openSettings(t, admB, editPath)
	b.local.server.WaitForMediaSync(t.Context())

	saveGeneral(t, admA, url.Values{"site_name": {"A の名前"}, settingShowAuthor: {"1"}, "site_description": {"A の説明"}})
	saveStructure(t, admA, "A のメニュー")
	postOpenedForm(t, admA, openSettings(t, admA, themePath), themePath, url.Values{"theme": {"magazine"}})
	postOpenedForm(t, admA, openSettings(t, admA, themePath), cardImagesPath, url.Values{settingShowFrontCardImages: {"1"}})
	editCategoryOnPC(t, admA, a.local.db, "news", fullCategoryValues("A のカテゴリ", "news", "説明", "News", "About"))
	pushToServer(t, admA)
	syncPC(t, b)

	postOpenedForm(t, admB, general, generalPath, url.Values{"copyright": {"(c) B"}})
	postOpenedForm(t, admB, appearance, themePath, nil)
	postOpenedForm(t, admB, appearance, cardImagesPath, url.Values{settingShowRelatedCardImages: nil})
	postOpenedForm(t, admB, structure, structurePath, nil)
	postOpenedForm(t, admB, category, editPath, url.Values{"description": {"B の説明"}})

	want := map[string]string{"site_name": "A の名前", "copyright": "(c) B", "site_description": "A の説明", settingShowAuthor: "1",
		"theme": "magazine", settingShowFrontCardImages: "true", settingShowRelatedCardImages: "false",
		settingSiteMenu: a.remote.setting(settingSiteMenu)}
	expectSettings(t, "PC B", b.local, want)
	expectCategories(t, b.local.db, categoryLine("news", "A のカテゴリ", "B の説明", "News", "About"))
	expectDirty(t, b, "general,category,theme")
	pushToServer(t, admB)
	expectSettings(t, "server", a.remote.testEnv, want)
	expectCategories(t, a.remote.db, categoryLine("news", "A のカテゴリ", "B の説明", "News", "About"))
}

// 開いた画面を何も変えずに保存しても、どの項目も変えたことにならない（前の版で保存した、欄の少ない値でも）。
func TestUnchangedSettingsScreensSaveNothing(t *testing.T) {
	t.Parallel()
	e, adm := newCategoryEnv(t)
	seedPageOnBoth(t, e, "会社概要", "about")
	createCategoryOnPC(t, adm, categoryValues("お知らせ", "news", ""))
	for key, value := range map[string]string{
		"site_name": " 前後に空白 ", "site_description": "1行目\n2行目", "analytics_tag": "<script>\n  a()\n</script>\n",
		settingSiteMenu:       `[{"type":"page","target":"about"},{"type":"group","label":"まとめ","children":[{"type":"category","target":"news","label":"新着"},{"type":"url","target":"https://example.com/","label":"外部","label_en":"Out"}]},{"type":"articles"}]`,
		settingSiteFooterMenu: `[{"type":"group","label":"案内","children":[{"type":"page","target":"about"}]}]`,
		settingFrontPage:      "about",
		settingFrontSections: `[{"type":"hero","link_url":"/articles","link_label":"読む"},{"type":"gallery","tag":"風景"},` +
			`{"type":"article_list","article_tag":"news","title":"新着"},{"type":"cards","pages":["about"]}]`,
	} {
		if err := upsertSetting(e.local.db, key, value); err != nil {
			t.Fatal(err)
		}
	}
	e.local.server.reloadSiteInfo()
	read := func() []string {
		var rows []string
		for _, item := range siteSettings {
			rows = append(rows, item.key+"="+settingValues(t, e.local, item.key)[item.key])
		}
		return rows
	}
	before := read()
	postOpenedForm(t, adm, openSettings(t, adm, generalPath), generalPath, nil)
	postOpenedForm(t, adm, openSettings(t, adm, themePath), themePath, nil)
	postOpenedForm(t, adm, openSettings(t, adm, themePath), cardImagesPath, nil)
	postOpenedForm(t, adm, openSettings(t, adm, structurePath), structurePath, nil)
	for i, line := range read() {
		if line != before[i] {
			t.Errorf("saving unchanged screens wrote %s", line)
		}
	}
}

// AI 機能の ON/OFF は PC ごとの使い方でもあるため、ほかの PC には取り込まない。この PC で変えたときだけ公開サーバーへ送る。
func TestAIEnabledIsNotReceivedByOtherPCs(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	b, admB := joinPC(t, a)
	expectStatus(t, admA.postForm("/admin/settings/ai-integrations", url.Values{"ai_enabled": {"0"}}), http.StatusSeeOther)
	expectDirty(t, a, "general")
	pushToServer(t, admA)
	syncPC(t, b)
	expectSettings(t, "server", a.remote.testEnv, map[string]string{settingAIEnabled: "0"})
	expectSettings(t, "PC B", b.local, map[string]string{settingAIEnabled: "(未設定)"})
	expectDirty(t, b, "")
	changeSetting(t, b.local.server, "copyright", "(c) B")
	pushToServer(t, admB)
	expectSettings(t, "server after B pushed", a.remote.testEnv, map[string]string{settingAIEnabled: "0", "copyright": "(c) B"})
}

// upgradeSite は env を、設定が rows（「キー, 値」の並び）の、前の版（v23 の DB。設定の表は v0.25.0 と同じ）から上げた sorus にする。cfg があれば、前の版の
// うちから、その公開サーバーにつないでいる。画像は env にあるものを、そのまま持つ。
func upgradeSite(t *testing.T, env *testEnv, cfg remoteConfig, rows ...string) {
	t.Helper()
	db := newDBAt(t, env, 23)
	if cfg.URL != "" {
		rows = append(slices.Clone(rows), remoteSettingURL, cfg.URL, remoteSettingSyncPath, cfg.SyncPath, remoteSettingToken, cfg.Token)
	}
	for i := 0; i < len(rows); i += 2 {
		if err := upsertSetting(db, rows[i], rows[i+1]); err != nil {
			t.Fatal(err)
		}
	}
	copyMedia(t, env.db, db)
	restoreInto(t, env, db)
}

// copyMedia は from の画像の記録を、前の版の DB to に写す（前の版の、送っていない説明の印は付けない）。
func copyMedia(t *testing.T, from, to *sqlx.DB) {
	t.Helper()
	var file string
	if err := from.Get(&file, `SELECT file FROM pragma_database_list WHERE name = 'main'`); err != nil {
		t.Fatal(err)
	}
	conn, err := to.Connx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	const columns = `id, filename, path_original, path_large, path_medium, path_small, width, height, mime_type, alt, caption, ai_tags, created_at, taken_at`
	for _, st := range [][]any{{`ATTACH DATABASE ? AS site`, file}, {`INSERT INTO media (` + columns + `) SELECT ` + columns + ` FROM site.media ORDER BY rowid`}, {`DETACH DATABASE site`}} {
		if _, err := conn.ExecContext(t.Context(), st[0].(string), st[1:]...); err != nil {
			t.Fatalf("%s: %v", st[0], err)
		}
	}
}

// expectBanner は、ダッシュボードを開いて、未反映のバナーと「反映待ち」が出るかを確かめる。上げた直後の最初の画面でも、公開サーバーと
// 比べてから出す。
func expectBanner(t *testing.T, adm *client, want bool) {
	t.Helper()
	body := adm.get("/admin").Body
	for _, mark := range []string{`id="remote-dirty-banner"`, `data-publish-state="remote_pending"`} {
		if got := strings.Contains(body, mark); got != want {
			t.Errorf("%s on the first screen = %v, want %v", mark, got, want)
		}
	}
}

// 前の版から上げた PC では、公開サーバーと値の違う設定を、黙って置き換えずに1度だけ尋ねる。前の版の未反映の印があったか・接続していたかに
// よらない（印が無くても、ほかの PC の反映で公開サーバーの値が変わったことは、この PC に届いていなかった）。
func TestSettingsUpgradeFromPreviousVersion(t *testing.T) {
	t.Parallel()
	menu := func(label string) string { return menuValue([]MenuItem{{Type: MenuItemArticles, Label: label}}) }
	for _, tc := range []struct{ name, marks string }{{"no marks", ""}, {"marked", `["general","theme","structure"]`}, {"not connected", "-"}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, _ := newCategoryEnv(t)
			cfg := e.local.server.loadRemoteConfig()
			upgradeSite(t, e.remote.testEnv, remoteConfig{}, "site_name", "公開中の名前", "copyright", "", "theme", "magazine", settingSiteMenu, menu("公開中"), settingShowAuthor, "1")
			want := map[string]string{"site_name": "PC の名前", "copyright": "(c) PC", "site_description": "PC だけの説明", "theme": "docs", settingSiteMenu: menu("PC"), settingShowAuthor: "1"}
			rows := []string{"analytics_dashboard_url", ""} // 基本設定の画面で保存した。
			for key, value := range want {
				rows = append(rows, key, value)
			}
			if tc.marks == "-" {
				upgradeSite(t, e.local, remoteConfig{}, rows...)
				expectDirty(t, e, "")
				if err := e.local.server.saveRemoteConfig(cfg); err != nil {
					t.Fatal(err)
				}
			} else {
				upgradeSite(t, e.local, cfg, append(rows, "remote_dirty_settings", tc.marks)...)
			}
			adm := e.local.loggedIn(admin)
			expectBanner(t, adm, true)
			syncPC(t, e)
			expectSettings(t, "PC before the choice", e.local, want)
			pushChoosingThisPC(t, adm, settingLabel("site_name"), settingLabel("site_description"), settingLabel("copyright"), settingLabel("theme"), settingLabel(settingSiteMenu))
			expectSettings(t, "PC", e.local, want)
			expectSettings(t, "server", e.remote.testEnv, want)
			expectDirty(t, e, "")
			pushToServer(t, adm)
		})
	}
}

// 前の版では、設定を1つ変えた PC の反映が、その PC の初期値で公開サーバーのすべての設定を上書きし、ほかの PC には知らされなかった。その後に
// 上げたら、先に使っていた PC で違う項目だけを尋ね、その PC の値を選べば公開サイトに戻り、上書きした PC にも届く。設定を反映できない招待の
// PC には尋ねず、公開サーバーの値にする。
func TestSettingsUpgradeAfterAnotherPCOverwroteTheSite(t *testing.T) {
	t.Parallel()
	a, _ := newCategoryEnv(t)
	b, _ := joinPC(t, a)
	c, _ := joinPC(t, a)
	c.configure("editor", auth.RoleEditor)
	form := []string{"analytics_dashboard_url", "", "site_name_en", "", "site_description_en", "", "analytics_tag", "", "base_url", "", settingOGImageDesign, "clean",
		settingMultilingualEnabled, "0", settingShowFrontCardImages, "true", settingFrontPage, "", settingSiteFooterMenu, "[]"}
	school := []string{"site_name", "学校", "site_description", "学校の案内", "copyright", "(c) 学校", settingShowAuthor, "1", "theme", "docs",
		settingSiteMenu, menuValue([]MenuItem{{Type: MenuItemArticles, Label: "記事"}}), settingFrontSections, `[{"type":"hero"},{"type":"article_list"}]`}
	initial := []string{"site_name", "2台目", "site_description", "", "copyright", "", settingShowAuthor, "0", "theme", "blog",
		settingSiteMenu, "[]", settingFrontSections, `[{"type":"article_list"}]`}
	upgradeSite(t, a.remote.testEnv, remoteConfig{}, append(slices.Clone(initial), form...)...)
	upgradeSite(t, b.local, b.local.server.loadRemoteConfig(), append(slices.Clone(initial), form...)...)
	upgradeSite(t, c.local, c.local.server.loadRemoteConfig(), append(slices.Clone(school), form...)...)
	upgradeSite(t, a.local, a.local.server.loadRemoteConfig(), append(slices.Clone(school), form...)...)
	admA, admB, admC := a.local.loggedIn(admin), b.local.loggedIn(admin), c.local.loggedIn(admin)
	expectBanner(t, admB, false)
	expectBanner(t, admC, false)
	expectBanner(t, admA, true)

	want := make(map[string]string)
	for i := 0; i < len(school); i += 2 {
		want[school[i]] = school[i+1]
	}
	syncPC(t, a)
	expectSettings(t, "PC A before the choice", a.local, want)
	pushChoosingThisPC(t, admA, settingLabel("site_name"), settingLabel(settingShowAuthor), settingLabel("site_description"), settingLabel("copyright"),
		settingLabel("theme"), settingLabel(settingSiteMenu), settingLabel(settingFrontSections))
	expectDirty(t, a, "")
	for where, e := range map[string]*remoteEnv{"PC B": b, "editor PC": c} {
		syncPC(t, e)
		expectSettings(t, where, e.local, want)
		expectDirty(t, e, "")
	}
	expectSettings(t, "server", a.remote.testEnv, want)
}

// 前の版は、画面を保存するたびに、その画面のすべての項目を、変えていなければ初期値で書いていた。その行は、公開サーバーが使っている初期値と同じ
// なので、未反映も重なりも出さない。項目を siteSettings に足したら、前の版が書いた値をここにも足す。
func TestSettingsUpgradeIgnoresEveryDefault(t *testing.T) {
	t.Parallel()
	defaults := map[string]string{
		"site_name": DefaultSiteName, settingMultilingualEnabled: "0", "site_name_en": "", settingShowAuthor: "0", "site_description": "", "site_description_en": "",
		"base_url": "", settingFavicon: "", settingSiteOGImage: "", settingOGImageDesign: "clean", "copyright": "", "analytics_tag": "", settingAIEnabled: "1",
		settingDeployHookURL: "", settingExternalSiteURL: "", settingTheme: "", settingShowFrontCardImages: "false", settingShowArticleCardImages: "true",
		settingShowRelatedCardImages: "true", settingSiteMenu: "[]", settingSiteFooterMenu: "[]", settingFrontPage: "", settingFrontSections: `[{"type":"article_list"}]`,
	}
	rows := []string{"analytics_dashboard_url", "", settingExternalPreviewURL, ""}
	for _, item := range siteSettings {
		value, ok := defaults[item.key]
		if !ok {
			t.Errorf("%s: the value the previous version wrote by default is not listed", item.key)
		}
		rows = append(rows, item.key, value)
	}
	e, _ := newCategoryEnv(t)
	upgradeSite(t, e.remote.testEnv, remoteConfig{}, v0250Server...)
	upgradeSite(t, e.local, e.local.server.loadRemoteConfig(), rows...)
	syncPC(t, e)
	pending, err := e.local.server.pendingRemoteChanges(t.Context(), e.local.server.loadRemoteConfig())
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range pending.settings {
		t.Errorf("%s = %q is unsent, though nobody set it", ch.Key, ch.Value)
	}
	// その後に公開サーバーで決めた値は、尋ねずに受け取る（AI 機能の ON/OFF は受け取らない）。
	saveSettings(t, e.remote.testEnv, map[string]string{"site_name": "公開中の名前", settingShowAuthor: "1", settingShowArticleCardImages: "false", settingAIEnabled: "0"})
	syncPC(t, e)
	expectSettings(t, "PC", e.local, map[string]string{"site_name": "公開中の名前", settingShowAuthor: "1", settingShowArticleCardImages: "false"})
	expectDirty(t, e, "")
}

// 編集者の招待の PC は、上げた後の取り込みで、違う設定も尋ねずに公開サーバーの値になる。
func TestSettingsUpgradeOnEditorPCTakesTheServer(t *testing.T) {
	t.Parallel()
	e, _ := newCategoryEnv(t)
	e.configure("editor", auth.RoleEditor)
	want := map[string]string{"site_name": "公開中の名前", "theme": "magazine", settingShowAuthor: "1"}
	upgradeSite(t, e.remote.testEnv, remoteConfig{}, "site_name", "公開中の名前", "theme", "magazine", settingShowAuthor, "1")
	upgradeSite(t, e.local, e.local.server.loadRemoteConfig(), "site_name", "PC の名前", "theme", "docs", settingShowAuthor, "0", "analytics_dashboard_url", "")
	expectBanner(t, e.local.loggedIn(admin), false)
	syncPC(t, e)
	expectSettings(t, "editor PC", e.local, want)
	expectDirty(t, e, "")
}

// 独自テーマは、ID が同じでも、ファイルの中身が違えば尋ねる。中身まで同じなら何も出さない。
func TestSettingsUpgradeCustomTheme(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, server, label string
		ask                 bool
	}{{"same files", "paper", "ペーパー", false}, {"other files", "paper", "公開中のペーパー", true}, {"another theme", "magazine", "公開中のペーパー", true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, pcThemes, vpsThemes := newRemoteThemeEnv(t, false)
			writeTestTheme(t, vpsThemes, "paper", tc.label)
			writeTestTheme(t, pcThemes, "paper", "ペーパー")
			for _, s := range []*Server{e.remote.server, e.local.server} {
				if err := s.themeCatalog().Reload(static.FS); err != nil {
					t.Fatal(err)
				}
			}
			upgradeSite(t, e.remote.testEnv, remoteConfig{}, "theme", tc.server)
			upgradeSite(t, e.local, e.local.server.loadRemoteConfig(), "theme", "paper")
			adm := e.local.loggedIn(admin)
			syncPC(t, e)
			expectBanner(t, adm, tc.ask)
			if tc.ask {
				pushChoosingThisPC(t, adm, settingLabel("theme"))
			}
			e.local.server.WaitForMediaSync(t.Context())
			expectDirty(t, e, "")
			for where, env := range map[string]*testEnv{"PC": e.local, "server": e.remote.testEnv} {
				expectSettings(t, where, env, map[string]string{"theme": "paper"})
				if th, ok := env.server.themeCatalog().Get("paper"); !ok || th.Label("ja") != "ペーパー" {
					t.Errorf("%s: theme = %v %q, want the files of this PC", where, ok, th.Label("ja"))
				}
			}
		})
	}
}

// 前の版（v0.25.0）で反映し終えてから上げたサイトは、公開サーバーが使っている値と同じなら、どの PC にも未反映を出さない。違う項目は、だれが
// 書いた行かを推し量らずに、1度だけ尋ねる（「はじめに」での参加が書いた空の構成・その後に公開サーバーで変わった項目・前の版が送らなかった
// 英語のサイト名）。公開サーバーの内容を選べば、その値になる。
func TestSettingsUpgradeShowsOnlyWhatIsUnsent(t *testing.T) {
	t.Parallel()
	sent := []string{"site_name", "学校", "site_description", "学校の案内", "copyright", "", "analytics_tag", "", settingShowAuthor, "1", settingMultilingualEnabled, "0"}
	form := append([]string{"analytics_dashboard_url", "", "site_name_en", "", "site_description_en", "", "base_url", "", settingDeployHookURL, "", settingExternalSiteURL, ""}, sent...)
	joined := []string{settingSiteMenu, "[]", settingFrontSections, "[]", settingOGImageDesign, "clean"}
	structure := append(slices.Clone(sent), settingFrontSections, `[{"type":"hero"},{"type":"article_list"}]`)
	for _, tc := range []struct {
		name       string
		server, pc []string
		dirty      string
		asked      []string
	}{
		{name: "saved the form", server: sent, pc: form},
		{name: "joined on setup, then saved the form", server: sent, pc: append(slices.Clone(joined), form...), dirty: "structure", asked: []string{settingLabel(settingFrontSections)}},
		{name: "joined on setup, then saved the form, chosen sections", server: structure, pc: append(slices.Clone(joined), form...),
			dirty: "structure", asked: []string{settingLabel(settingFrontSections)}},
		{name: "joined on setup, then the site changed", server: append(slices.Clone(structure), settingDeployHookURL, "https://hook.example.jp/new", "theme", "magazine"),
			pc:    append(slices.Clone(joined), settingShowAuthor, "0", "site_name", "前の名前", "site_description", "学校の案内", settingDeployHookURL, "https://hook.example.jp/old"),
			dirty: "general,structure", asked: []string{settingLabel("site_name"), settingLabel(settingShowAuthor), settingLabel(settingDeployHookURL), settingLabel(settingFrontSections)}},
		{name: "english name", server: sent, pc: append(slices.Clone(form), "site_name_en", "School"), dirty: "general", asked: []string{settingLabel("site_name_en")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, adm := newCategoryEnv(t)
			openSettings(t, adm, generalPath) // 上げる前に公開サーバーを確かめていても、上げた後にもう一度確かめる。
			upgradeSite(t, e.remote.testEnv, remoteConfig{}, tc.server...)
			upgradeSite(t, e.local, e.local.server.loadRemoteConfig(), tc.pc...)
			adm = e.local.loggedIn(admin)
			expectBanner(t, adm, tc.dirty != "")
			syncPC(t, e)
			expectDirty(t, e, tc.dirty)
			if tc.asked != nil {
				conflicts := pushResult(t, adm, nil, http.StatusConflict).Conflicts
				if got := conflictLabels(conflicts); !slices.Equal(got, tc.asked) {
					t.Fatalf("conflicts = %q, want %q", got, tc.asked)
				}
				pushResult(t, adm, choose(conflicts, tc.asked...), http.StatusOK)
			}
			pushToServer(t, adm)
			expectDirty(t, e, "")
			want := make(map[string]string)
			if slices.Contains(tc.asked, settingLabel(settingFrontSections)) {
				want[settingFrontSections] = `[{"type":"article_list"}]`
			}
			for i := 0; i < len(tc.server); i += 2 {
				want[tc.server[i]] = tc.server[i+1]
			}
			expectSettings(t, "PC", e.local, want)
			expectSettings(t, "server", e.remote.testEnv, want)
		})
	}
}

// 設定を反映できない編集者の招待の PC では、公開サイトの設定を変える画面・直接の POST・MCP のどれでも、届かない変更ができない。
// この PC だけの設定と、公開サーバーにまだ無いカテゴリは変えられる。
func TestEditorPCCannotChangeSiteSettings(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	saveGeneral(t, admA, url.Values{"site_name": {"公開中の名前"}, "copyright": {"(c) 公開中"}})
	saveStructure(t, admA, "メニュー")
	createCategoryOnPC(t, admA, categoryValues("お知らせ", "news", ""))
	pushToServer(t, admA)
	b, admB := joinPC(t, a)
	b.local.allowMCPReaderActions("cms_update_site_structure", "cms_activate_theme", "cms_install_theme", "cms_uninstall_theme")
	// 前の版で残った届かない変更は、次の取り込みで公開サーバーの値にそろう。
	changeSetting(t, b.local.server, "site_name", "届かない名前")
	changeSetting(t, b.local.server, "site_description", "届かない説明")
	changeSetting(t, b.local.server, "theme", "docs")
	b.configure("hanako", auth.RoleEditor)
	expectDirty(t, b, "")
	syncPC(t, b)
	want := settingValues(t, a.remote.testEnv, "site_name", "copyright", settingSiteMenu, settingFrontSections)
	want["site_description"], want["theme"] = "届かない説明", "docs" // 公開サーバーで一度も設定していない項目は、この PC の値のまま。
	expectSettings(t, "PC B after the sync", b.local, want)

	general := openSettings(t, admB, generalPath)
	expectNotContains(t, general.Body, `name="site_name"`, `name="copyright"`, `name="site_og_image"`)
	for name, form := range map[string]url.Values{
		"every item": {"site_name": {"届かない名前"}, "copyright": {""}}, "one item": {settingShowAuthor: {"1"}},
		"reset the image": {"site_og_image_reset": {"1"}}, "reset the favicon": {"favicon_reset": {"1"}},
	} {
		if res := admB.postForm(generalPath, form); res.StatusCode != http.StatusForbidden {
			t.Errorf("POST general settings (%s): status %d, want 403", name, res.StatusCode)
		}
	}
	for _, field := range []string{"site_og_image", "favicon"} {
		if res := admB.postSettingsWithFile(url.Values{}, field, "image.png", "image/png", pngBytes(t, 64, 64)); res.StatusCode != http.StatusForbidden {
			t.Errorf("POST %s: status %d, want 403", field, res.StatusCode)
		}
	}
	if files := siteImageFiles(t, b.local); len(files) != 0 {
		t.Errorf("image files left by refused changes: %q", files)
	}
	for _, path := range []string{themePath, structurePath, "/admin/settings/theme/preview"} {
		expectStatus(t, admB.get(path), http.StatusForbidden)
	}
	for path, form := range map[string]url.Values{
		themePath: {"theme": {"docs"}}, cardImagesPath: {settingShowFrontCardImages: {"1"}}, structurePath: structureForm(nil, ""),
		"/admin/settings/theme/uninstall": {"theme_id": {"paper"}}, "/admin/settings/theme/install-url": {"url": {"https://example.com/a.zip"}},
		"/admin/publish/headless": {"external_site_url": {"https://reader.example.jp"}},
	} {
		if res := admB.postForm(path, form); res.StatusCode != http.StatusForbidden {
			t.Errorf("POST %s: status %d, want 403", path, res.StatusCode)
		}
	}
	hub := admB.get("/admin/settings")
	expectNotContains(t, hub.Body, `href="`+themePath+`"`, `href="`+structurePath+`"`, i18n.Translate("ja", "hub_general_desc"))
	expectContains(t, hub.Body, i18n.Translate("ja", "general_settings_intro_local"))

	token := issueMCPToken(admB, "editor PC", "30")
	refused := i18n.Translate("ja", "site_settings_read_only")
	for name, args := range map[string]map[string]any{
		"cms_update_site_structure": {"site_menu": []any{}}, "cms_activate_theme": {"theme_id": "docs"},
		"cms_uninstall_theme": {"theme_id": "docs"}, "cms_install_theme": {"url": "https://example.com/a.zip"},
	} {
		if isErr, text := b.local.mcpToolJSON(token, name, args, nil); !isErr || !strings.Contains(text, refused) {
			t.Errorf("%s = %v %q, want the change refused", name, isErr, text)
		}
	}
	expectSettings(t, "PC B after refused changes", b.local, want)
	expectDirty(t, b, "")

	// この PC にだけあるカテゴリは、追加・編集・削除できる。
	createCategoryOnPC(t, admB, categoryValues("自分の", "mine", ""))
	editCategoryOnPC(t, admB, b.local.db, "mine", categoryValues("自分用", "mine", ""))
	deleteCategoryOnPC(t, admB, b.local.db, "mine")
	expectCategories(t, b.local.db, categoryLine("news", "お知らせ", "", "", ""))

	// 公開サーバーにつないでいない PC の動きは変わらない。
	if err := b.local.server.saveRemoteConfig(remoteConfig{}); err != nil {
		t.Fatal(err)
	}
	saveGeneral(t, admB, url.Values{"site_name": {"この PC の名前"}})
	saveStructure(t, admB, "この PC のメニュー")
	editCategoryOnPC(t, admB, b.local.db, "news", categoryValues("ニュース", "news", ""))
	expectSettings(t, "disconnected PC", b.local, map[string]string{"site_name": "この PC の名前"})
}

// 公開サーバーで一度も設定していない項目は、設定を反映できない PC でも、この PC の値（画像はファイルも）を消さず、未反映にも数えない。
func TestSettingsReadOnlyPCKeepsWhatServerNeverSet(t *testing.T) {
	t.Parallel()
	a, _ := newCategoryEnv(t)
	b, admB := joinPC(t, a)
	saveGeneral(t, admB, url.Values{"site_name": {"この PC の名前"}, "analytics_tag": {"<script>/* PC */</script>"}})
	saveSiteImage(t, admB, "site_og_image", "banner.png", "image/png", pngBytes(t, 64, 64))
	saveSiteImage(t, admB, "favicon", "icon.png", "image/png", pngBytes(t, 32, 32))
	keys := []string{"site_name", "analytics_tag", settingSiteOGImage, settingFavicon}
	want, files := settingValues(t, b.local, keys...), siteImageFiles(t, b.local)
	if len(files) != 2 {
		t.Fatalf("image files = %q, want 2", files)
	}
	b.configure("hanako", auth.RoleEditor)
	for range 2 {
		syncPC(t, b)
		b.local.server.WaitForMediaSync(t.Context())
	}
	expectSettings(t, "editor PC", b.local, want)
	if got := siteImageFiles(t, b.local); !slices.Equal(got, files) {
		t.Errorf("image files = %q, want %q", got, files)
	}
	expectDirty(t, b, "")
}

// 「トップに出すページ」だけを変えたら、その項目だけが保存・反映される。トップの構成を一度も設定していないサイトの見え方は、PC・公開
// サーバー・ほかの PC のどこでも同じ（選んだページと新着記事）。
func TestSettingsFrontPageAloneIsSavedAlone(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	b, _ := joinPC(t, a)
	page := article.Article{Title: "会社概要", Slug: "about", ContentMarkdown: "トップに出す本文です。", Status: article.StatusPublished, PublishedAt: ago(time.Hour)}
	page.ID = seedPage(t, a.local.db, page)
	seedPage(t, a.remote.db, page)
	seedPage(t, b.local.db, page)

	postOpenedForm(t, admA, openSettings(t, admA, structurePath), structurePath, url.Values{"op": {"save"}, settingFrontPage: {"about"}})
	want := map[string]string{settingFrontPage: "about", settingFrontSections: "(未設定)", settingSiteMenu: "(未設定)", settingSiteFooterMenu: "(未設定)"}
	expectSettings(t, "PC A", a.local, want)
	pending, err := a.local.server.pendingRemoteChanges(t.Context(), a.local.server.loadRemoteConfig())
	if err != nil || len(pending.settings) != 1 || pending.settings[0].Key != settingFrontPage {
		t.Fatalf("pending = %+v (%v), want only %s", pending.settings, err, settingFrontPage)
	}
	pushToServer(t, admA)
	syncPC(t, b)
	expectSettings(t, "server", a.remote.testEnv, want)
	expectSettings(t, "PC B", b.local, want)
	for where, e := range map[string]*testEnv{"PC A": a.local, "server": a.remote.testEnv, "PC B": b.local} {
		if body := e.newClient().get("/").Body; !strings.Contains(body, "トップに出す本文です。") {
			t.Errorf("%s: the chosen page is not on the top page", where)
		}
	}
	// 開いて保存し直しても、画面に出ている既定の構成は保存されない。
	postOpenedForm(t, admA, openSettings(t, admA, structurePath), structurePath, url.Values{"op": {"save"}})
	expectSettings(t, "PC A after saving again", a.local, want)
	expectDirty(t, a, "")
}

// 画像のファイルだけが無くなったら、値が同じでも置き直す。PC で無くなれば公開サーバーから受け取り、公開サーバーで無くなれば PC で未反映に
// 戻って、反映すると直る。
func TestSettingsMissingImageFilesComeBack(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	saveSiteImage(t, admA, "site_og_image", "banner.png", "image/png", pngBytes(t, 64, 64))
	saveSiteImage(t, admA, "favicon", "icon.png", "image/png", pngBytes(t, 32, 32))
	pushToServer(t, admA)
	b, _ := joinPC(t, a)
	syncPC(t, b)
	b.local.server.WaitForMediaSync(t.Context())
	files := siteImageFiles(t, a.local)
	if len(files) != 2 {
		t.Fatalf("image files on PC A = %q, want 2", files)
	}
	remove := func(e *testEnv) {
		t.Helper()
		for _, u := range files {
			if err := os.Remove(uploadPath(e, u)); err != nil {
				t.Fatal(err)
			}
		}
	}
	expectFiles := func(where string, e *testEnv) {
		t.Helper()
		if got := siteImageFiles(t, e); !slices.Equal(got, files) {
			t.Fatalf("%s: image files = %q, want %q", where, got, files)
		}
	}
	expectFiles("server", a.remote.testEnv)
	expectFiles("PC B", b.local)

	remove(b.local)
	expectDirty(t, b, "")
	syncPC(t, b)
	b.local.server.WaitForMediaSync(t.Context())
	expectFiles("PC B after the sync", b.local)
	expectDirty(t, b, "")

	remove(a.remote.testEnv)
	syncPC(t, a)
	expectDirty(t, a, remoteDirtyGeneral)
	pushToServer(t, admA)
	expectFiles("server after the push", a.remote.testEnv)
	expectFiles("PC A after the push", a.local)
	expectDirty(t, a, "")
}

// Favicon も共有画像と同じく、未反映として出て、反映でファイルごと公開サーバーに届き、ほかの PC と、Favicon を描く OGP 画像にも出る。
// 既定に戻した変更も届く。
func TestSettingsFaviconReachesServerAndOtherPC(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	b, _ := joinPC(t, a)
	expectDirty(t, a, "")
	card := func(e *testEnv) string { return e.newClient().get("/og-image/site.png").Header.Get("ETag") }
	plain := card(a.remote.testEnv)
	expectIcon := func(where, want, mimeType string) {
		t.Helper()
		expectDirty(t, a, "")
		expectDirty(t, b, "")
		for name, e := range map[string]*testEnv{"PC A": a.local, "server": a.remote.testEnv, "PC B": b.local} {
			if got := e.setting(settingFavicon); got != want {
				t.Errorf("%s: %s: favicon_url = %q, want %q", where, name, got, want)
			}
			files := siteImageFiles(t, e)
			if want == "" && len(files) != 0 || want != "" && !slices.Equal(files, []string{want}) {
				t.Errorf("%s: %s: image files = %q, want only %q", where, name, files, want)
			}
			href := cmp.Or(want, static.URL("icon.svg"))
			expectFaviconLinks(t, e.newClient().get("/").Body, href, mimeType)
		}
		if got := card(b.local); got != card(a.remote.testEnv) {
			t.Errorf("%s: the generated image on PC B differs from the server", where)
		}
		// 受け取った PC の静的な書き出しにも同じ画像が入る。
		out := t.TempDir()
		rep, err := b.local.server.Export(t.Context(), ExportOptions{OutDir: out})
		if err != nil || strings.Contains(strings.Join(rep.Warnings, "\n"), "Favicon") {
			t.Fatalf("%s: export from PC B: %v, %+v", where, err, rep)
		}
		html, err := os.ReadFile(filepath.Join(out, "index.html"))
		if err != nil {
			t.Fatal(err)
		}
		icon := strings.TrimPrefix(cmp.Or(want, static.URL("icon.svg")), "/")
		expectContains(t, string(html), icon)
		if want != "" {
			if _, err := os.Stat(filepath.Join(out, filepath.FromSlash(icon))); err != nil {
				t.Errorf("%s: the export has no favicon file: %v", where, err)
			}
		}
	}
	spread := func() {
		t.Helper()
		expectDirty(t, a, remoteDirtyGeneral)
		expectContains(t, admA.get(generalPath).Body, `data-remote-dirty-item="general"`)
		pushToServer(t, admA)
		syncPC(t, b)
		b.local.server.WaitForMediaSync(t.Context())
	}

	saveSiteImage(t, admA, "favicon", "icon.png", "image/png", pngBytes(t, 64, 64))
	png := a.local.setting(settingFavicon)
	spread()
	expectIcon("png", png, "image/png")
	if card(a.remote.testEnv) == plain {
		t.Error("the generated image on the server does not show the favicon")
	}
	saveSiteImage(t, admA, "favicon", "icon.svg", "image/svg+xml", []byte(testFaviconSVG))
	spread()
	expectIcon("svg", a.local.setting(settingFavicon), "image/svg+xml")

	saveGeneral(t, admA, url.Values{"favicon_reset": {"1"}})
	spread()
	expectIcon("reset", "", "image/svg+xml")
	if got := card(a.remote.testEnv); got != plain {
		t.Errorf("generated image after the reset = %s, want %s", got, plain)
	}
}

// 反映の応答を待っている間に、定期の取り込みがほかの PC の変更を先に受け取っても、反映は終わり、どちらの変更も残る。
func TestSettingsReceivedDuringPush(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	b, admB := joinPC(t, a)
	received := false
	remoteAnswerProxy(t, a, SyncActionSyncSettings, func() {
		if received {
			return
		}
		received = true
		saveGeneral(t, admB, url.Values{"site_name": {"B の名前"}})
		pushToServer(t, admB)
		if err := a.local.server.SyncSettingsFromRemote(t.Context()); err != nil {
			t.Error(err)
		}
	})
	saveGeneral(t, admA, url.Values{"copyright": {"(c) A"}})
	done := make(chan struct{})
	go func() {
		defer close(done)
		pushToServer(t, admA)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the push does not finish")
	}
	want := map[string]string{"site_name": "B の名前", "copyright": "(c) A"}
	expectSettings(t, "PC A", a.local, want)
	expectSettings(t, "server", a.remote.testEnv, want)
	expectDirty(t, a, "")
	expectDirty(t, b, "")
}

// 2台で違う Favicon を選んだら、どちらも画像を見せて尋ねる。既定に戻した側は、既定のアイコンを見せる。選ばなかった画像のファイルは残さない。
func TestSettingsFaviconConflictShowsImages(t *testing.T) {
	t.Parallel()
	a, admA := newCategoryEnv(t)
	b, admB := joinPC(t, a)
	png := pngBytes(t, 32, 32)
	dataURI := func(mimeType string, data []byte) string {
		return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)
	}
	conflict := func(server, local settingsConflictSide) []settingsConflict {
		t.Helper()
		conflicts := pushResult(t, admB, nil, http.StatusConflict).Conflicts
		if len(conflicts) != 1 {
			t.Fatalf("conflicts = %+v, want only the favicon", conflicts)
		}
		at := conflicts[0]
		if at.Label != settingLabel(settingFavicon) || at.Server != server || at.Local != local || !at.Icon || at.Note != "" {
			t.Errorf("conflict = %+v, want server %.60v and local %.60v", at, server, local)
		}
		return conflicts
	}
	expectOnly := func(e *testEnv, where, want string) {
		t.Helper()
		if got, files := e.setting(settingFavicon), siteImageFiles(t, e); got != want || !slices.Equal(files, []string{want}) {
			t.Errorf("%s: favicon = %q, files = %q, want only %q", where, got, files, want)
		}
	}

	saveSiteImage(t, admA, "favicon", "a.svg", "image/svg+xml", []byte(testFaviconSVG))
	saveSiteImage(t, admB, "favicon", "b.png", "image/png", png)
	pushToServer(t, admA)
	svgURL, svg := a.local.setting(settingFavicon), settingsConflictSide{Text: "選んだ画像", Image: dataURI("image/svg+xml", []byte(testFaviconSVG))}
	conflicts := conflict(svg, settingsConflictSide{Text: "選んだ画像", Image: dataURI("image/png", png)})
	pushResult(t, admB, choose(conflicts, settingLabel(settingFavicon)), http.StatusOK)
	b.local.server.WaitForMediaSync(t.Context())
	expectOnly(a.remote.testEnv, "server", svgURL)
	expectOnly(b.local, "PC B", svgURL)
	expectDirty(t, b, "")

	saveSiteImage(t, admA, "favicon", "c.ico", "image/x-icon", testFaviconICO)
	pushToServer(t, admA)
	saveGeneral(t, admB, url.Values{"favicon_reset": {"1"}})
	conflicts = conflict(settingsConflictSide{Text: "選んだ画像", Image: dataURI("image/x-icon", testFaviconICO)},
		settingsConflictSide{Text: "既定の Favicon", Image: static.URL("icon.svg")})
	pushResult(t, admB, choose(conflicts), http.StatusOK)
	if got := a.remote.setting(settingFavicon); got != "" || len(siteImageFiles(t, a.remote.testEnv)) != 0 {
		t.Errorf("server after choosing the default: %q, files %q", got, siteImageFiles(t, a.remote.testEnv))
	}
}

// 前の版では Favicon を送っていなかった。上げた PC に設定してある Favicon は、公開サーバーのもの（無ければ既定の画像）と違えば尋ねる。
// 知らせずに消えも、届きもしない。
func TestSettingsUpgradeKeepsFavicon(t *testing.T) {
	t.Parallel()
	mine := siteImageOf("favicon-", ".png", pngBytes(t, 32, 32))
	theirs := siteImageOf("favicon-", ".svg", []byte(testFaviconSVG))
	for _, tc := range []struct {
		name   string
		server *SyncImage
	}{{"not set on the server", nil}, {"another on the server", &theirs}, {"same on the server", &mine}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, _ := newCategoryEnv(t)
			put := func(env *testEnv, cfg remoteConfig, img SyncImage) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(env.uploadDir, img.Name), img.Data, 0o644); err != nil {
					t.Fatal(err)
				}
				upgradeSite(t, env, cfg, settingFavicon, UploadURLPrefix+img.Name)
			}
			if tc.server != nil {
				put(e.remote.testEnv, remoteConfig{}, *tc.server)
			} else {
				upgradeSite(t, e.remote.testEnv, remoteConfig{}, v0250Server...)
			}
			put(e.local, e.local.server.loadRemoteConfig(), mine)
			adm := e.local.loggedIn(admin)
			expectBanner(t, adm, tc.server != &mine)
			syncPC(t, e)
			want := UploadURLPrefix + mine.Name
			expectSettings(t, "PC", e.local, map[string]string{settingFavicon: want})
			if tc.server != &mine {
				expectDirty(t, e, remoteDirtyGeneral)
				pushChoosingThisPC(t, adm, settingLabel(settingFavicon))
			}
			expectDirty(t, e, "")
			for where, env := range map[string]*testEnv{"PC": e.local, "server": e.remote.testEnv} {
				if files := siteImageFiles(t, env); env.setting(settingFavicon) != want || !slices.Equal(files, []string{want}) {
					t.Errorf("%s: favicon = %q, files = %q, want %q", where, env.setting(settingFavicon), files, want)
				}
			}
		})
	}
}

// PC は、公開サーバーから届いた画像も同じ検査を通し、使えないものは置かずに、この項目だけをそろえないまま残す。
func TestReceivedSettingImagesAreChecked(t *testing.T) {
	t.Parallel()
	e, _ := newCategoryEnv(t)
	s := e.local.server
	unsafe := siteImageOf("favicon-", ".svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"></svg>`))
	other := SyncImage{Name: "site-og-0123456789abcdef.webp", Data: localImages(t, 100, 60)[1].Data}
	records, err := s.loadRemoteRecords(t.Context(), s.db)
	if err != nil {
		t.Fatal(err)
	}
	state := &SyncSiteState{Settings: map[string]string{"site_name": "公開中の名前", settingFavicon: UploadURLPrefix + unsafe.Name, settingSiteOGImage: UploadURLPrefix + other.Name},
		Categories: SyncCategories{All: []SyncCategory{{UID: defaultCategoryUID, Slug: "uncategorized", Name: "未分類", NameEn: "Uncategorized"}}}}
	missing, err := s.alignSite(t.Context(), s.loadRemoteConfig(), state, siteAlignment{records: records,
		images: map[string]SyncImage{settingFavicon: unsafe, settingSiteOGImage: other}})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{settingFavicon, settingSiteOGImage}; !slices.Equal(missing, want) {
		t.Errorf("missing = %q, want %q", missing, want)
	}
	expectSettings(t, "PC", e.local, map[string]string{"site_name": "公開中の名前", settingFavicon: "(未設定)", settingSiteOGImage: "(未設定)"})
	if files := siteImageFiles(t, e.local); len(files) != 0 {
		t.Errorf("rejected images are stored: %q", files)
	}
}
