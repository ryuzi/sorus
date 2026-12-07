package templates

import (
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
		"data-dirty-guard", "data-history-back", "data-reload", "data-confirm-enter", "data-confirm-leave")

	users := readTemplate(t, "admin", "users.html")
	expectAll(t, "users.html", users, `id="add-user-open" data-dialog-open="add-user-modal"`, `data-dialog-open="password-modal-{{.ID}}"`,
		`data-dialog-open="reassign-modal-{{.ID}}"`, "data-dialog-close", "<noscript>",
		// 権限は選ぶだけでは変えず、「変更」を押して保存する。管理者にする・外すときは確認を挟む。
		"data-confirm-enter=", "data-confirm-leave=", `aria-label="{{$.T "users_change_role_for" .Username}}"`)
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
