package templates

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// CSP のため、画面のテンプレートに onclick= / onchange= / onsubmit= などのインラインイベント属性は書かない。
// 代わりに admin.js（管理画面）と public.js（公開サイト）の data 属性の委譲を使う。
var inlineEventAttr = regexp.MustCompile(`(?i)\son[a-z]+\s*=`)

func TestTemplatesHaveNoInlineEventAttributes(t *testing.T) {
	for _, parts := range [][]string{
		{"admin", "users.html"}, {"admin", "media.html"}, {"admin", "settings_backup.html"}, {"admin", "setup.html"},
		{"admin", "login.html"}, {"admin", "offline.html"}, {"public", "articles.html"},
		{"admin", "settings_structure.html"}, {"admin", "settings_general.html"}, {"admin", "settings_hub.html"},
		{"admin", "partials", "settings_subnav.html"},
	} {
		name := parts[len(parts)-1]
		if m := inlineEventAttr.FindString(readTemplate(t, parts...)); m != "" {
			t.Errorf("%s uses the inline event attribute %q; use a data-* attribute handled in static/js", name, m)
		}
	}
}

// 管理画面の委譲（data-dialog-open / data-dialog-close / data-auto-submit / data-submit-lock / data-dirty-guard など）が
// admin.js にあり、画面がそれを使っている。
func TestAdminDelegatedAttributes(t *testing.T) {
	js := readTemplate(t, "..", "static", "js", "admin.js")
	expectAll(t, "admin.js", js, "[data-dialog-open]", "[data-dialog-close]", "data-auto-submit", "data-submit-lock",
		"data-dirty-guard", "data-history-back", "data-reload", "window.sorusConfirmFor", "chosen.getAttribute('data-confirm')")

	users := readTemplate(t, "admin", "users.html")
	expectAll(t, "users.html", users, `id="add-user-open" data-dialog-open="add-user-modal"`, `data-dialog-open="password-modal-{{.ID}}"`,
		`data-dialog-open="reassign-modal-{{.ID}}"`, "data-dialog-close", "<noscript>",
		// 権限は選ぶだけでは変えず、「変更」を押して保存する。管理者にする・外すときは確認を挟む。
		`data-confirm="{{$.T "users_make"}}`, `data-confirm="{{$.T "users_remove_administrator_access_from"}}`,
		`aria-label="{{$.T "users_change_role_for" .Username}}"`)
	expectAll(t, "media.html", readTemplate(t, "admin", "media.html"), `name="sort" data-auto-submit`, "<noscript>")
	expectAll(t, "settings_backup.html", readTemplate(t, "admin", "settings_backup.html"), "data-submit-lock", "<noscript>")
	expectAll(t, "setup.html", readTemplate(t, "admin", "setup.html"), "data-submit-lock", "<noscript>")
	expectAll(t, "login.html", readTemplate(t, "admin", "login.html"), "data-submit-lock")
	expectAll(t, "offline.html", readTemplate(t, "admin", "offline.html"), "data-reload", "data-history-back")
	expectAll(t, "settings_general.html", readTemplate(t, "admin", "settings_general.html"), "data-dirty-guard", `<details id="analytics-advanced"`)

	public := readTemplate(t, "..", "static", "js", "public.js")
	expectAll(t, "public.js", public, "data-nav-select")
	expectAll(t, "articles.html", readTemplate(t, "public", "articles.html"), `id="year-filter"`, "data-nav-select")
}

// 公開後の反映の通知（*_reflecting は完了・失敗まで見届け、*_manual は「今すぐサイトに反映」、*_no_target は公開先の画面へ
// 進む操作を添える）と、閉じるボタン付きで自動では消えないトースト。
func TestAdminToastFollowsPublishFlashes(t *testing.T) {
	js := readTemplate(t, "..", "static", "js", "admin.js")
	expectAll(t, "admin.js", js, `/_reflecting$/`, `/_manual$/`, `/_no_target$/`, "watchPublish(false, progress)", "watchPublish(true)",
		"T('js_reflect_now')", "'/admin/publish'", "T('js_close')", "sorusDismiss", "mouseenter", "focusin", "sticky")
	// 設定・サイト構成の保存だけに限らず、公開・復元・カテゴリの *_reflecting も同じ扱いにする。
	expectNone(t, "admin.js", js, "flashKey === 'settings_saved_reflecting'", "flashKey === 'structure_saved_manual'")
}

// 確認のモーダルは data-confirm（と data-confirm-title・data-confirm-ok・data-confirm-danger）ひとつで決め、画面のスクリプトが
// 文を組み立てる・一部の状態でだけ確かめるときだけ data-confirm-template を使う。以前の別名（data-confirm-message など）は使わない。
func TestConfirmAttributesAreUnified(t *testing.T) {
	retired := regexp.MustCompile(`data-confirm-(message|one|leave|enter|run)\b|confirmFirst\(`)
	allowed := regexp.MustCompile(`data-confirm(-title|-ok|-danger|-template)?\b`)
	confirmAttr := regexp.MustCompile(`data-confirm(-[a-z-]+)?`)
	var files []string
	for _, pattern := range []string{"admin/*.html", "admin/partials/*.html", "../static/js/*.js"} {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, matches...)
	}
	if len(files) < 20 {
		t.Fatalf("found only %d files", len(files))
	}
	for _, path := range files {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if m := retired.FindString(string(b)); m != "" {
			t.Errorf("%s uses the retired confirm attribute %q", path, m)
		}
		for _, m := range confirmAttr.FindAllString(string(b), -1) {
			if allowed.FindString(m) != m {
				t.Errorf("%s uses %q; confirm with data-confirm (-title, -ok, -danger, -template)", path, m)
			}
		}
	}
}
