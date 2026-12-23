package database

import (
	"slices"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
)

// v25 は、前の版の「未反映の印が無い」を、公開サーバーと同じ証拠とはしない（ほかの PC の反映で公開サーバーの値が変わっても、この PC には届かず、
// 印も付かなかった）。最後にそろった値を記録するのは、参加したときに受け取ったままの値（画面で保存すれば必ず書かれる行が無い）だけ。印の
// 無いテーマは、中身の分からない記録（ID の後に @）にする。印は消す。
func TestMigrateV25RecordsOnlyReceivedSettings(t *testing.T) {
	const url = "remote_server_url=https://pub.example.jp"
	own := []string{url, "site_name=名前", `site_menu=[{"type":"articles"}]`, "favicon_url=/uploads/favicon-1.svg"}
	received := append(slices.Clone(own), "site_description=説明", "show_author=1", "deploy_hook_url=https://hook.example.jp/x", "ai_enabled=0", "show_front_card_images=false")
	general := []string{"show_author=1", "site_description=説明", "site_name=名前"}
	hook := "deploy_hook_url=https://hook.example.jp/x"
	for _, tc := range []struct {
		name       string
		rows, want []string
	}{
		{name: "own values", rows: append(own, "theme=docs"), want: []string{"theme=docs@"}},
		{name: "unsent theme", rows: append(own, "theme=docs", `remote_dirty_settings=["theme"]`)},
		{name: "unsent, another kind", rows: append(own, "theme=docs", `remote_dirty_settings=["general","media"]`), want: []string{"theme=docs@"}},
		// 読めない形の印は、すべてが未反映かもしれないものとして扱う。
		{name: "truncated marks", rows: append(own, "theme=docs", `remote_dirty_settings=["general"`)},
		{name: "comma separated marks", rows: append(own, "theme=docs", "remote_dirty_settings=general,media")},
		{name: "marks of another shape", rows: append(own, "theme=docs", `remote_dirty_settings={"general":true}`)},
		{name: "not connected", rows: append(received[1:], "theme=docs")},
		{name: "received on joining", rows: received, want: append([]string{hook}, general...)},
		{name: "received, then saved the general settings", rows: append(received, "analytics_dashboard_url=")},
		{name: "received, then saved the hook", rows: append(received, "external_preview_url="), want: general},
		{name: "received, with unsent changes of another screen", rows: append(received, "external_preview_url=", `remote_dirty_settings=["general"]`), want: general},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := settingsAtV24(t, tc.rows)
			if err := MigrateTo(db, 25); err != nil {
				t.Fatalf("Migrate v24 -> v25: %v", err)
			}
			if got := selectLines(t, db, `SELECT key || '=' || value FROM remote_settings ORDER BY key`); !slices.Equal(got, tc.want) {
				t.Errorf("remote_settings = %q, want %q", got, tc.want)
			}
			if marks := selectLines(t, db, `SELECT value FROM settings WHERE key = 'remote_dirty_settings'`); len(marks) != 0 {
				t.Errorf("remote_dirty_settings left = %q", marks)
			}
		})
	}
}

// settingsAtV24 は、v24 の DB の settings を rows（「キー=値」）だけにして返す。
func settingsAtV24(t *testing.T, rows []string) *sqlx.DB {
	t.Helper()
	db := openMigratedTo(t, "v24.db", 24)
	mustExec(t, db, `DELETE FROM settings`)
	for _, row := range rows {
		key, value, _ := strings.Cut(row, "=")
		mustExec(t, db, `INSERT INTO settings (key, value) VALUES (?, ?)`, key, value)
	}
	return db
}

func selectLines(t *testing.T, db *sqlx.DB, query string) []string {
	t.Helper()
	var lines []string
	if err := db.Select(&lines, query); err != nil {
		t.Fatal(err)
	}
	return lines
}

// v25 は、接続して使っているサイトの、印の無い種類の設定のうち、前の版が「一度も設定していない」の代わりに書いた行を消す。基本設定の画面は、
// 入力しなかった欄も空で保存し、公開サーバーからの取り込みは、設定していない項目にも既定の値を書いていた。招待コードで始めた PC の「はじめに」は、
// サイト名に公開サーバーのホスト名を、サイト構成に空を入れていた。利用者が決めた値と、未反映の印のあった種類・接続していないサイトの行は、
// どれも変えない。
func TestMigrateV25RemovesRowsNobodySet(t *testing.T) {
	const url, latest, english = "https://pub.example.jp", `front_sections=[{"type":"article_list"}]`, `INSERT INTO articles (id, slug, title, lang, author_id, category_id) VALUES ('en', 'en', 'Hi', 'en', 'u1', (SELECT MIN(id) FROM categories))`
	unset := []string{"ai_enabled=1", "analytics_tag=", "base_url=", "copyright=", "front_page=", latest, "multilingual_enabled=0", "og_image_design=clean", "show_author=0",
		"show_article_card_images=true", "show_front_card_images=false", "show_related_card_images=true",
		"site_description=", "site_description_en=", "site_footer_menu=[]", "site_menu=[]", "site_name_en="}
	chosen := []string{"ai_enabled=0", "copyright=(c) 名前", "front_sections=[]", "multilingual_enabled=1", "og_image_design=rich", "show_author=1",
		"show_article_card_images=false", "show_front_card_images=true", "show_related_card_images=false", "site_name_en=Name"}
	saved, named := "analytics_dashboard_url=", []string{"site_name=名前"} // 基本設定の画面で保存した。
	joined := []string{"front_sections=[]", "site_menu=[]", "site_name=pub.example.jp"}
	received := []string{"front_sections=[]", "og_image_design=clean", "show_author=1", "site_menu=[]", "site_name=名前"}
	for _, tc := range []struct {
		name, url, dirty, article string
		rows, want                []string
	}{
		{name: "never set", url: url, rows: append(unset, saved, named[0]), want: append(named, saved)},
		{name: "default site name", url: url, rows: []string{"site_name=sorus"}},
		{name: "chosen", url: url, rows: append(chosen, saved, named[0]), want: append(chosen, saved, named[0])},
		// 「トップに出すページ」を選んだサイトの既定の構成は、新着記事だけではない。
		{name: "chosen front page", url: url, rows: []string{"front_page=about", latest}, want: []string{"front_page=about", latest}},
		{name: "joined on setup", url: url, rows: joined},
		{name: "joined on setup, with a port", url: url + ":8443", rows: joined},
		{name: "joined on setup, unsent", url: url, dirty: `["general","structure"]`, rows: joined, want: joined},
		{name: "joined on setup and received", url: url, rows: received, want: []string{"show_author=1", "site_name=名前"}},
		// 多言語対応の既定は、英語の記事があれば ON。
		{name: "multilingual by articles", url: url, article: english, rows: []string{"multilingual_enabled=1"}},
		{name: "multilingual turned off", url: url, article: english, rows: []string{"multilingual_enabled=0"}, want: []string{"multilingual_enabled=0"}},
		{name: "unsent kind", url: url, dirty: `["general","theme","structure"]`, rows: unset, want: unset},
		{name: "not connected", rows: unset, want: unset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := settingsAtV24(t, append(slices.Clone(tc.rows), "remote_server_url="+tc.url, "remote_dirty_settings="+tc.dirty))
			insertUser(t, db, "u1", "alice")
			mustExec(t, db, `INSERT INTO categories (slug, name) VALUES ('uncategorized', '未分類')`)
			if tc.article != "" {
				mustExec(t, db, tc.article)
			}
			if err := MigrateTo(db, 25); err != nil {
				t.Fatalf("Migrate v24 -> v25: %v", err)
			}
			want := slices.Sorted(slices.Values(tc.want))
			if rows := selectLines(t, db, `SELECT key || '=' || value FROM settings WHERE key NOT LIKE 'remote_%' ORDER BY key`); !slices.Equal(rows, want) {
				t.Errorf("settings = %q, want %q", rows, want)
			}
			if stale := selectLines(t, db, `SELECT key FROM remote_settings WHERE key NOT IN (SELECT key FROM settings)`); len(stale) != 0 {
				t.Errorf("records of removed settings = %q", stale)
			}
		})
	}
}

// v25 は、最初の利用者より前からある blog（だれも選んでいない）だけを消す。利用者が保存した blog と、ほかのテーマは残す。
func TestMigrateV25RemovesOnlyUnchosenTheme(t *testing.T) {
	for _, tc := range []struct{ name, theme, updated, want string }{
		{"unchosen", "blog", "2026-01-01 00:00:00", ""},
		{"chosen blog", "blog", "2026-03-01 00:00:00", "blog"},
		{"other theme", "docs", "2026-01-01 00:00:00", "docs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openMigratedTo(t, "v24.db", 24)
			mustExec(t, db, `INSERT INTO users (id, username, display_name, password_hash, role, created_at) VALUES ('u', 'u', 'u', 'x', 'admin', '2026-02-01 00:00:00+00:00')`)
			mustExec(t, db, `UPDATE settings SET value = ?, updated_at = ? WHERE key = 'theme'`, tc.theme, tc.updated)
			if err := Migrate(db); err != nil {
				t.Fatalf("Migrate v24 -> v%d: %v", SchemaVersion(), err)
			}
			var got string
			if err := db.Get(&got, `SELECT COALESCE((SELECT value FROM settings WHERE key = 'theme'), '')`); err != nil || got != tc.want {
				t.Errorf("theme = %q (%v), want %q", got, err, tc.want)
			}
		})
	}
}

// v25 は、カテゴリの記録の「分からない」を空文字から NULL にする。空のままの記録は、この PC に内容がある項目だけを分からないものとする。
// 「未分類」の記録は、どの公開サーバーにもある初めの内容なので変えない。
func TestMigrateV25MarksUnknownCategoryFields(t *testing.T) {
	db := openMigratedTo(t, "v24.db", 24)
	mustExec(t, db, `INSERT INTO categories (uid, slug, name, description, name_en) VALUES
		('uncategorized', 'uncategorized', '未分類', 'その他の記事', 'Uncategorized'),
		('news', 'news', 'お知らせ', '', 'News'), ('events', 'events', '行事', '案内', '')`)
	mustExec(t, db, `INSERT INTO remote_categories (uid, slug, name, description, name_en) VALUES
		('uncategorized', 'uncategorized', '未分類', '', 'Uncategorized'),
		('news', 'news', '', '', 'News'), ('events', 'events', '行事', '', ''), ('deleted-here', 'old', '前', '', '')`)
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
	var rows []string
	if err := db.Select(&rows, `SELECT uid || '|' || COALESCE(slug, '?') || '|' || COALESCE(name, '?') || '|' || COALESCE(description, '?') || '|' ||
		COALESCE(name_en, '?') || '|' || COALESCE(description_en, '?') FROM remote_categories ORDER BY uid`); err != nil {
		t.Fatal(err)
	}
	want := []string{"deleted-here|old|前|||", "events|events|行事|?||", "news|news|?||News|", "uncategorized|uncategorized|未分類||Uncategorized|"}
	if !slices.Equal(rows, want) {
		t.Errorf("remote_categories = %q, want %q", rows, want)
	}
}
