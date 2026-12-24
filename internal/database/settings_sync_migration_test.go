package database

import (
	"slices"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
)

// v25 は、前の版の設定の行を、だれかの決めた値か初期値かを推し量らずにそのまま残し、最後にそろった値も記録しない（比べて決める）。比べれば
// 分かるようになった未反映の印と、前の版が残した公開サーバーの状態だけを消す。
func TestMigrateV25KeepsEveryRowAndRecordsNothing(t *testing.T) {
	kept := []string{"ai_enabled=1", "base_url=", "front_sections=[]", "multilingual_enabled=0", "remote_server_url=https://pub.example.jp", "show_author=0",
		"site_menu=[]", "site_name=pub.example.jp", "theme=docs"}
	for _, marks := range []string{"", `["general","media"]`, `["general"`} {
		db := settingsAtV24(t, append(slices.Clone(kept), "remote_dirty_settings="+marks, `remote_ai_state={"enabled":true}`, "remote_revoke_mcp_pending=1"))
		if err := MigrateTo(db, 25); err != nil {
			t.Fatalf("Migrate v24 -> v25: %v", err)
		}
		if got := selectLines(t, db, `SELECT key || '=' || value FROM settings ORDER BY key`); !slices.Equal(got, kept) {
			t.Errorf("marks %q: settings = %q, want %q", marks, got, kept)
		}
		if got := selectLines(t, db, `SELECT key FROM remote_settings`); len(got) != 0 {
			t.Errorf("marks %q: remote_settings = %q, want none", marks, got)
		}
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
