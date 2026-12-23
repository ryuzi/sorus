package database

import (
	"slices"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
)

// remoteSettings は最後にそろった値の記録を「キー=値」の形でキーの順に返す。
func remoteSettings(t *testing.T, db *sqlx.DB) []string {
	t.Helper()
	rows := []string{}
	if err := db.Select(&rows, `SELECT key || '=' || value FROM remote_settings ORDER BY key`); err != nil {
		t.Fatal(err)
	}
	return rows
}

// v25 は、公開サーバーに接続しているサイトで、未反映の印が無かった種類の設定だけを、そろっているものとして記録する。印のあった種類は
// 記録せず（公開サーバーと違えば尋ねる）、印は消す。同期しない設定は記録しない。
func TestMigrateV25RecordsUnmarkedSettings(t *testing.T) {
	for _, tc := range []struct {
		name, url, dirty string
		want             []string
	}{
		{name: "no marks", url: "https://pub.example.jp",
			want: []string{`site_menu=[{"type":"articles"}]`, "site_name=名前", "theme=docs"}},
		{name: "general and media", url: "https://pub.example.jp", dirty: `["general","media"]`,
			want: []string{`site_menu=[{"type":"articles"}]`, "theme=docs"}},
		{name: "every kind", url: "https://pub.example.jp", dirty: `["general","theme","structure"]`, want: []string{}},
		{name: "not connected", want: []string{}},
		// 読めない形の印は、すべてが未反映かもしれないものとして扱う（そろっているとみなして、変更を黙って消さない）。
		{name: "truncated marks", url: "https://pub.example.jp", dirty: `["general"`, want: []string{}},
		{name: "comma separated marks", url: "https://pub.example.jp", dirty: `general,theme`, want: []string{}},
		{name: "marks of another shape", url: "https://pub.example.jp", dirty: `{"general":true}`, want: []string{}},
		{name: "empty list", url: "https://pub.example.jp", dirty: `[]`, want: []string{`site_menu=[{"type":"articles"}]`, "site_name=名前", "theme=docs"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openMigratedTo(t, "v24.db", 24)
			mustExec(t, db, `INSERT INTO settings (key, value) VALUES ('site_name', '名前'), ('site_menu', '[{"type":"articles"}]'), ('favicon_url', '/uploads/favicon-1.svg')`)
			mustExec(t, db, `UPDATE settings SET value = 'docs' WHERE key = 'theme'`)
			if tc.url != "" {
				mustExec(t, db, `INSERT INTO settings (key, value) VALUES ('remote_server_url', ?)`, tc.url)
			}
			if tc.dirty != "" {
				mustExec(t, db, `INSERT INTO settings (key, value) VALUES ('remote_dirty_settings', ?)`, tc.dirty)
			}
			if err := MigrateTo(db, 25); err != nil {
				t.Fatalf("Migrate v24 -> v25: %v", err)
			}
			if got := remoteSettings(t, db); !slices.Equal(got, tc.want) {
				t.Errorf("remote_settings = %q, want %q", got, tc.want)
			}
			var marks int
			if err := db.Get(&marks, `SELECT COUNT(*) FROM settings WHERE key = 'remote_dirty_settings'`); err != nil || marks != 0 {
				t.Errorf("remote_dirty_settings left = %d (%v)", marks, err)
			}
		})
	}
}

// v25 は、そろっているものとする種類の設定のうち、前の版が「一度も設定していない」の代わりに書いた行を消す。基本設定の画面は、入力しなかった
// 欄も空で保存し、公開サーバーからの取り込みは、設定していない項目にも既定の値を書いていた。招待コードで始めた PC の「はじめに」は、サイト名に
// 公開サーバーのホスト名を、サイト構成に空を入れていた。利用者が決めた値と、未反映の印のあった種類・接続していないサイトの行は、どれも変えない。
func TestMigrateV25RemovesRowsNobodySet(t *testing.T) {
	const url, latest, english = "https://pub.example.jp", `front_sections=[{"type":"article_list"}]`, `INSERT INTO articles (id, slug, title, lang, author_id, category_id) VALUES ('en', 'en', 'Hi', 'en', 'u1', (SELECT MIN(id) FROM categories))`
	unset := []string{"analytics_tag=", "base_url=", "copyright=", "front_page=", latest, "multilingual_enabled=0", "og_image_design=clean", "show_author=0",
		"site_description=", "site_description_en=", "site_footer_menu=[]", "site_menu=[]", "site_name_en="}
	chosen := []string{"copyright=(c) 名前", "front_sections=[]", "multilingual_enabled=1", "og_image_design=rich", "show_author=1", "site_name_en=Name"}
	named, always := []string{"site_name=名前"}, []string{"ai_enabled=0"}
	joined := []string{"front_sections=[]", "site_menu=[]", "site_name=pub.example.jp"}
	for _, tc := range []struct {
		name, url, dirty, article string
		rows, want                []string
	}{
		{name: "never set", url: url, rows: append(unset, named...), want: named},
		{name: "chosen", url: url, rows: append(chosen, named...), want: append(chosen, named...)},
		// 「トップに出すページ」を選んだサイトの既定の構成は、新着記事だけではない。
		{name: "chosen front page", url: url, rows: []string{"front_page=about", latest}, want: []string{"front_page=about", latest}},
		{name: "joined on setup", url: url, rows: joined},
		{name: "joined on setup, with a port", url: url + ":8443", rows: joined},
		{name: "joined on setup, unsent", url: url, dirty: `["general","structure"]`, rows: joined, want: joined},
		// 多言語対応の既定は、英語の記事があれば ON。
		{name: "multilingual by articles", url: url, article: english, rows: []string{"multilingual_enabled=1"}},
		{name: "multilingual turned off", url: url, article: english, rows: []string{"multilingual_enabled=0"}, want: []string{"multilingual_enabled=0"}},
		{name: "unsent kind", url: url, dirty: `["general","structure"]`, rows: unset, want: unset},
		{name: "not connected", rows: unset, want: unset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openMigratedTo(t, "v24.db", 24)
			insertUser(t, db, "u1", "alice")
			mustExec(t, db, `INSERT INTO categories (slug, name) VALUES ('uncategorized', '未分類')`)
			mustExec(t, db, `DELETE FROM settings`)
			for _, row := range append(slices.Clone(tc.rows), append(always, "remote_server_url="+tc.url, "remote_dirty_settings="+tc.dirty)...) {
				key, value, _ := strings.Cut(row, "=")
				mustExec(t, db, `INSERT INTO settings (key, value) VALUES (?, ?)`, key, value)
			}
			if tc.article != "" {
				mustExec(t, db, tc.article)
			}
			if err := MigrateTo(db, 25); err != nil {
				t.Fatalf("Migrate v24 -> v25: %v", err)
			}
			var rows []string
			if err := db.Select(&rows, `SELECT key || '=' || value FROM settings WHERE key NOT LIKE 'remote_%' ORDER BY key`); err != nil {
				t.Fatal(err)
			}
			want := slices.Sorted(slices.Values(append(slices.Clone(tc.want), always...)))
			if !slices.Equal(rows, want) {
				t.Errorf("settings = %q, want %q", rows, want)
			}
			recorded := want
			if tc.url == "" || tc.dirty != "" {
				recorded = []string{}
			}
			if got := remoteSettings(t, db); !slices.Equal(got, recorded) {
				t.Errorf("remote_settings = %q, want %q", got, recorded)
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
