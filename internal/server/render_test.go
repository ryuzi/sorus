package server

import (
	"html"
	"regexp"
	"testing"
	"time"

	"sorus/internal/i18n"
)

// 管理画面の日時（formatTime・formatTimePtr）は、予約の入力欄（page.TimeZone）と同じサイトのタイムゾーン
// （Config.Location）で出す。指定しないサイトは日本時間。
func TestAdminFormatTimeUsesSiteTimeZone(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 3, 1, 3, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		loc       *time.Location
		want, not string
	}{
		{"site time zone", time.FixedZone("EST", -5*60*60), "2026/02/28 22:00", "2026/03/01 12:00"},
		{"default JST", nil, "2026/03/01 12:00", "2026/02/28 22:00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnvWithoutScheduler(t, Config{Location: tc.loc})
			ed := env.loggedIn(chief)
			id := ed.createArticle("時刻の記事", "本文")
			if _, err := env.db.Exec(`UPDATE articles SET updated_at = ? WHERE id = ?`, at, id); err != nil {
				t.Fatal(err)
			}
			body := ed.get("/admin/articles/" + id).Body
			expectContains(t, body, tc.want)
			expectNotContains(t, body, tc.not)
		})
	}

	funcs := adminTemplateFuncs(time.FixedZone("EST", -5*60*60))
	formatTime := funcs["formatTime"].(func(time.Time) string)
	formatTimePtr := funcs["formatTimePtr"].(func(*time.Time) string)
	if got := formatTime(at); got != "2026/02/28 22:00" {
		t.Errorf("formatTime = %q, want 2026/02/28 22:00", got)
	}
	if got := formatTimePtr(&at); got != "2026/02/28 22:00" {
		t.Errorf("formatTimePtr = %q, want 2026/02/28 22:00", got)
	}
	if formatTime(time.Time{}) != "" || formatTimePtr(nil) != "" || formatTimePtr(&time.Time{}) != "" {
		t.Error("formatTime/formatTimePtr of the zero time must be empty")
	}
}

// 通知（?flash=）の文言は辞書（internal/i18n）から表示言語で引き、英語の画面に日本語を出さない。日本語の既定の文言も
// 辞書の文言で、コードに直書きした文言と食い違わない。
func TestEnglishFlashesComeFromCatalog(t *testing.T) {
	t.Parallel()
	for key, target := range flashKeys {
		if !i18n.Has(target) {
			t.Errorf("flash %q: catalog key %q is missing", key, target)
			continue
		}
		if ja := japaneseIn(i18n.Translate("en", target)); ja != "" {
			t.Errorf("flash %q: English text %q contains Japanese %q", key, i18n.Translate("en", target), ja)
		}
	}
	for _, key := range adminFlashKeys {
		if flashKeys[key] != key {
			t.Errorf("flash %q is not translated through the catalog (flashKeys = %q)", key, flashKeys[key])
		}
		if flashMessages[key] != i18n.Translate("ja", key) {
			t.Errorf("flash %q: default text %q, want the catalog text %q", key, flashMessages[key], i18n.Translate("ja", key))
		}
	}
}

// 反映の状態の文と、「今すぐサイトに反映」・完了の見届け（admin.js が data-flash-key で決める）は、反映の画面を使える管理者にだけ出す。
// 編集者の画面で見届けると、反映の状態を読めずに、保存や公開ができたのにエラーの通知が出る。
func TestReflectActionsOnlyForAdmin(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	configureFolderReflect(t, env)
	form := articleFormFor("公開した記事", "flash-role", "publish")
	article := expectRedirect(t, env.loggedIn(chief).postForm("/admin/articles/new", form), "/admin/articles/")
	category := categorySettingsPath + "?flash=category_saved&reflect=" + flashPublishedReflecting
	for _, tc := range []struct {
		user           testUser
		url, text, key string
	}{
		{chief, article, "記事を公開しました。公開先への反映を開始しました", ""},
		{admin, article, "記事を公開しました。公開先への反映を開始しました", flashPublishedReflecting},
		{chief, category, "カテゴリを更新しました", ""},
		{admin, category, "カテゴリを更新しました。公開サイトへの反映を始めました", flashPublishedReflecting},
	} {
		expectContains(t, env.loggedIn(tc.user).get(tc.url).Body, `data-flash="`+tc.text+`" data-flash-key="`+tc.key+`"`)
	}
}

// カテゴリの追加・保存・削除の通知は、サイトへの反映の状態も続けて、画面の表示言語で出す。
func TestCategoryFlashesFollowDisplayLanguage(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(admin)
	flashOf := func(query string) string {
		t.Helper()
		body := ed.get(categorySettingsPath + "?flash=" + query).Body
		m := regexp.MustCompile(`data-flash="([^"]*)"`).FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("no flash in page:\n%.2000s", body)
		}
		return html.UnescapeString(m[1])
	}

	ed.useEnglish()
	expectRedirect(t, ed.postForm(categorySettingsPath, categoryValues("News", "news", "")), categorySettingsPath+"?flash=category_created")
	for _, lang := range []string{"en", "ja"} {
		if lang == "ja" {
			ed.useJapanese()
		}
		for _, key := range []string{"category_created", "category_saved", "category_deleted"} {
			if got, want := flashOf(key), i18n.Translate(lang, key); got != want {
				t.Errorf("%s flash %q = %q, want %q", lang, key, got, want)
			}
			for reflect, note := range flashReflectNotes {
				got, want := flashOf(key+"&reflect="+reflect), i18n.Translate(lang, key)+i18n.Translate(lang, note)
				if got != want {
					t.Errorf("%s flash %q after %s = %q, want %q", lang, key, reflect, got, want)
				}
				if lang == "en" {
					expectNoJapanese(t, "English flash "+key, got)
				}
			}
		}
	}
}
