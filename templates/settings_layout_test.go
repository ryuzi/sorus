package templates

import (
	"errors"
	"html/template"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sorus/internal/i18n"
)

// TestSettingsLayout ensures that all admin settings pages adhere to the unified 2-pane layout:
// 1. Container with max-w-7xl
// 2. 2-column grid layout with md:grid-cols-[15rem_minmax(0,1fr)]
// 3. Inclusion of settings_subnav template
func TestSettingsLayout(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("admin", "settings_*.html"))
	if err != nil {
		t.Fatalf("failed to glob settings templates: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("no settings templates found matching admin/settings_*.html")
	}

	// 例外は設けない。サイトの一覧・削除（settings_sites*.html）も左メニュー付きの2ペインにする（admin_ux_polish_and_mcp_spec.md §2-3）。
	checked := map[string]bool{}
	checkedCount := 0
	for _, f := range files {
		checked[filepath.Base(f)] = true

		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("failed to read %s: %v", f, err)
		}
		content := string(data)

		if !strings.Contains(content, `max-w-7xl`) {
			t.Errorf("%s: missing 'max-w-7xl' container for unified layout", f)
		}
		if !strings.Contains(content, `settings_subnav`) {
			t.Errorf("%s: missing 'settings_subnav' inclusion", f)
		}
		if !strings.Contains(content, `md:grid-cols-[15rem_minmax(0,1fr)]`) {
			t.Errorf("%s: missing 2-pane grid specification md:grid-cols-[15rem_minmax(0,1fr)]", f)
		}
		checkedCount++
	}

	if checkedCount < 10 {
		t.Errorf("expected at least 10 settings templates to be verified, got %d", checkedCount)
	}
	for _, name := range []string{"settings_sites.html", "settings_sites_delete.html"} {
		if !checked[name] {
			t.Errorf("%s was not verified for the 2-pane layout", name)
		}
	}

	// Also verify publish.html which is part of the settings section
	publishFile := filepath.Join("admin", "publish.html")
	if data, err := os.ReadFile(publishFile); err == nil {
		content := string(data)
		if !strings.Contains(content, `max-w-7xl`) {
			t.Errorf("%s: missing 'max-w-7xl' container", publishFile)
		}
		if !strings.Contains(content, `settings_subnav`) {
			t.Errorf("%s: missing 'settings_subnav' inclusion", publishFile)
		}
	}
}

// TestSettingsSubnavStructure verifies that the settings subnav is organized into
// three distinct groups ("サイト", "コンテンツ", "管理") and enforces role-based visibility.
func TestSettingsSubnavStructure(t *testing.T) {
	subnavPath := filepath.Join("admin", "partials", "settings_subnav.html")
	data, err := os.ReadFile(subnavPath)
	if err != nil {
		t.Fatalf("failed to read %s: %v", subnavPath, err)
	}
	content := string(data)

	// Verify group headings
	// 見出しは辞書のキーで引く。日本語の文言は辞書の値で確かめる。
	requiredGroups := map[string]string{
		"settings_subnav_site":           "サイト",
		"settings_subnav_content":        "コンテンツ",
		"settings_subnav_administration": "管理",
	}
	for key, heading := range requiredGroups {
		if !strings.Contains(content, `"`+key+`"`) {
			t.Errorf("subnav missing required group heading key %q", key)
		}
		if got := i18n.Translate("ja", key); got != heading {
			t.Errorf("group heading %q is %q in Japanese, want %q", key, got, heading)
		}
	}

	// Verify required links
	requiredLinks := []string{
		"/admin/settings/general",
		"/admin/settings/theme",
		"/admin/publish",
		"/admin/settings/ai",
		"/admin/settings/backup",
		"/admin/settings/migration",
		"/admin/users",
		"/admin/settings/categories",
		"/admin/settings/operations",
	}
	for _, link := range requiredLinks {
		if !strings.Contains(content, `href="`+link+`"`) {
			t.Errorf("subnav missing required link %s", link)
		}
	}
	// 公開サーバーと静的サイトは「公開先」1項目にまとめ、公開サーバーの画面（/admin/settings/remote）でも選択中にする。
	if strings.Contains(content, `href="/admin/settings/remote"`) || strings.Contains(content, `"settings_nav_remote"`) {
		t.Errorf("subnav must not have a separate publish server item")
	}
	if got := strings.Count(content, `.AtPath "/admin/publish" "/admin/settings/remote"`); got != 2 {
		t.Errorf("publishing item must be current on both /admin/publish and /admin/settings/remote (found %d conditions, want 2)", got)
	}

	// AI のタブは左メニューの「AI」1項目にまとめ、どちらの画面でも選択中にする。
	// 個別の「AI設定」「MCP連携」の項目は出さない（画面の中のタブで切り替える）。
	if got := strings.Count(content, `.AtPath "/admin/settings/ai" "/admin/settings/mcp"`); got != 2 {
		t.Errorf("AI item must be current on both AI settings tabs (found %d conditions, want 2)", got)
	}
	if strings.Contains(content, `href="/admin/settings/ai-integrations"`) || strings.Contains(content, `href="/admin/settings/mcp"`) || strings.Contains(content, `.T "mcp"`) || strings.Contains(content, `.T "settings_nav_ai"`) {
		t.Errorf("subnav must not have separate AI settings / MCP items")
	}

	// 「スマートフォンで書く」はメニューから外した（admin_ux_redesign_spec.md §2-8）。
	if strings.Contains(content, "/admin/settings/mobile") || strings.Contains(content, "mobile_connect") {
		t.Errorf("subnav must not link to the removed mobile writing page")
	}

	// 左メニューの項目名は SPEC §2-5 の表どおりにする。設定の入口（handlers_settings_hub.go）と同じ辞書のキーで引き、
	// 入口と左メニューの名前がずれないようにする。
	navLabels := map[string]string{
		"settings_nav_publish": "公開先", "settings_nav_operations": "サイト運用", "settings_nav_ai_section": "AI",
		"settings_nav_backup": "バックアップと復元", "settings_nav_migration": "データの取り込み",
		"users": "", "sites_title": "",
	}
	for key, ja := range navLabels {
		if !strings.Contains(content, `.T "`+key+`"`) {
			t.Errorf("subnav missing menu label key %q", key)
		}
		if got := i18n.Translate("ja", key); ja != "" && got != ja {
			t.Errorf("menu label %q = %q, want %q", key, got, ja)
		}
	}

	// Verify role check guards
	if !strings.Contains(content, `.User.HasRole "admin"`) {
		t.Errorf("subnav missing admin role check")
	}
	if !strings.Contains(content, `.User.HasRole "admin" "editor"`) {
		t.Errorf("subnav missing editor/admin role check for categories")
	}
}

func TestThemeBadgesDoNotWrap(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("admin", "settings_theme.html"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	for _, class := range []string{
		`class="theme-applied-badge shrink-0 whitespace-nowrap`,
		`class="theme-custom-badge shrink-0 whitespace-nowrap`,
		`class="flex flex-wrap items-center justify-between gap-2"`,
		`class="min-w-0 break-words text-base text-neutral-900"`,
	} {
		if !strings.Contains(content, class) {
			t.Errorf("theme settings missing %q", class)
		}
	}
}

func readTemplate(t *testing.T, parts ...string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(parts...))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func expectAll(t *testing.T, name, content string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(content, w) {
			t.Errorf("%s missing %q", name, w)
		}
	}
}

func expectNone(t *testing.T, name, content string, unwanted ...string) {
	t.Helper()
	for _, u := range unwanted {
		if strings.Contains(content, u) {
			t.Errorf("%s must not contain %q", name, u)
		}
	}
}

// 「スマートフォンで書く」の画面は削除した（admin_ux_redesign_spec.md §2-8）。
func TestMobileSettingsPageRemoved(t *testing.T) {
	if _, err := os.Stat(filepath.Join("admin", "settings_mobile.html")); !os.IsNotExist(err) {
		t.Errorf("admin/settings_mobile.html should be removed, stat err = %v", err)
	}
}

// 管理画面の共通ボタン（.btn と、バリアント・サイズ）が admin.css に定義されている（§2-2）。
func TestAdminButtonClassesDefined(t *testing.T) {
	css := readTemplate(t, "..", "static", "css", "admin.css")
	for _, sel := range []string{".btn ", ".btn-primary", ".btn-secondary", ".btn-danger", ".btn-ghost", ".btn-sm", ".btn-md", "summary.btn", ".btn[hidden]"} {
		if !strings.Contains(css, sel) {
			t.Errorf("admin.css missing button selector %q", sel)
		}
	}
}

// 「日時を決めて予約」は、行の中では隣のボタンと同じ .btn-sm、モーダルのフッターでは .btn-md の高さにそろえる（§2-2）。
func TestSchedulePickerMatchesNeighbourButtons(t *testing.T) {
	modal := readTemplate(t, "admin", "partials", "remote_sync_modal.html")
	expectAll(t, "remote_sync_modal.html", modal,
		`<summary class="btn btn-secondary btn-sm">`,
		`data-remote-pending-refresh`+"\n"+`            class="btn btn-secondary btn-sm"`,
		`<div id="remote-sync-modal-schedule" class="btn-group-md" hidden>`,
		`id="remote-sync-modal-publish" class="btn btn-primary btn-md"`,
	)
	css := readTemplate(t, "..", "static", "css", "admin.css")
	expectAll(t, "admin.css", css, ".btn-group-md summary.btn-sm")
	js := readTemplate(t, "..", "static", "js", "remote_sync.js")
	expectAll(t, "remote_sync.js", js, "el('button', 'btn btn-primary btn-sm'", "el('button', 'btn btn-secondary btn-sm'")
	expectNone(t, "remote_sync.js", js, "px-2.5 py-1 text-xs font-medium hover:bg-neutral-50")
}

// 管理画面のテンプレートに、共通クラスを使わない従来の塗りボタン（bg-zinc-800 など）を残さない（§2-2）。
func TestAdminTemplatesUseButtonClasses(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("admin", "*.html"))
	if err != nil {
		t.Fatal(err)
	}
	partials, err := filepath.Glob(filepath.Join("admin", "partials", "*.html"))
	if err != nil {
		t.Fatal(err)
	}
	// aria-selected: などの状態つきの指定（タブ）は対象外にするため、クラス名の直前が空白か引用符のものだけを見る。
	legacy := regexp.MustCompile(`<(button|a|summary)\b[^>]*class="(?:[^"]*\s)?rounded-(?:lg|md)\s(?:[^"]*\s)?bg-(?:zinc|neutral)-[6-9]00\s(?:[^"]*\s)?text-white[\s"]`)
	for _, f := range append(files, partials...) {
		if m := legacy.FindString(readTemplate(t, f)); m != "" {
			t.Errorf("%s still has a button without the shared classes: %s", f, m)
		}
	}
}

// 「公開サーバーへ反映する」はレイアウトの共通バナーに1つだけ置き、各設定画面からは撤去する（§2-3）。
func TestRemotePushBannerInLayoutOnly(t *testing.T) {
	layout := readTemplate(t, "admin", "layout.html")
	expectAll(t, "layout.html", layout,
		`{{if or .RemoteDirty .RemoteDirtyArticles .RemoteBannerStandby}}`,
		`{{if .RemoteCanPush}}`,
		`id="remote-dirty-banner"`,
		`id="remote-push-settings" data-confirm="{{.RemotePushConfirm}}" data-confirm-ok="{{$.T "remote_push_settings"}}"`,
		`id="remote-push-result"`,
		`data-remote-dirty-label-general="{{$.RemoteDirtyLabel "general"}}"`, `data-remote-dirty-label-theme="{{$.RemoteDirtyLabel "theme"}}"`, `data-remote-dirty-label-structure="{{$.RemoteDirtyLabel "structure"}}"`,
		`js/remote_sync.js`,
	)
	if n := strings.Count(layout, `id="remote-push-settings"`); n != 1 {
		t.Errorf("layout.html has %d push buttons, want 1", n)
	}
	for _, name := range []string{"settings_remote.html", "settings_theme.html", "settings_structure.html"} {
		expectNone(t, name, readTemplate(t, "admin", name), `id="remote-push-settings"`, `id="remote-push-result"`)
	}
	js := readTemplate(t, "..", "static", "js", "remote_sync.js")
	expectAll(t, "remote_sync.js", js, "window.__sorusRemoteSyncLoaded", "/admin/remote/settings/push", "sorus.remoteDirty.clear()")
	common := readTemplate(t, "..", "static", "js", "sorus_common.js")
	expectAll(t, "sorus_common.js", common, "remote-dirty-items", "remote-dirty-banner", "data-remote-dirty-label-")
}

// 管理画面の共通部品（static/js/sorus_common.js の window.sorus）は、レイアウトが admin.js の後・各画面のスクリプトより前に
// 読み込み、差分の表・日時・要求・未反映のバナーは各スクリプトで作り直さず共通部品を使う。
func TestAdminScriptsUseSharedCommon(t *testing.T) {
	layout := readTemplate(t, "admin", "layout.html")
	admin, common, scripts := strings.Index(layout, `{{asset "js/admin.js"}}`), strings.Index(layout, `{{asset "js/sorus_common.js"}}`), strings.Index(layout, `{{block "scripts" .}}`)
	if admin < 0 || common < 0 || scripts < 0 || !(admin < common && common < scripts) {
		t.Errorf("layout.html must load sorus_common.js after admin.js and before the page scripts (admin=%d common=%d scripts=%d)", admin, common, scripts)
	}
	shared := readTemplate(t, "..", "static", "js", "sorus_common.js")
	expectAll(t, "sorus_common.js", shared, "window.sorus = {", "csrf: csrf", "el: el", "toast: toast", "requestJSON: requestJSON",
		"postJSON: postJSON", "fmtDate: fmtDate", "diffTable: diffTable", "confirmTakeover: confirmTakeover", "remoteDirty: remoteDirty")

	ms := readTemplate(t, "..", "static", "js", "manuscript.js")
	expectAll(t, "manuscript.js", ms, "sorus.diffTable(", "sorus.postJSON", "sorus.confirmTakeover(", "'btn btn-primary btn-md'", "'btn btn-secondary btn-md'")
	expectNone(t, "manuscript.js", ms, "bg-zinc-900", "rounded-lg border border-neutral-300 px-4", "function csrf(", "fetch(", "var opClass")
	expectAll(t, "manuscripts.html", readTemplate(t, "admin", "manuscripts.html"), `{{asset "js/manuscript.js"}}`)
	expectNone(t, "manuscripts.html", readTemplate(t, "admin", "manuscripts.html"), "/admin/manuscripts/manuscript.js")

	rs := readTemplate(t, "..", "static", "js", "remote_sync.js")
	expectAll(t, "remote_sync.js", rs, "sorus.diffTable(", "sorus.fmtDate", "sorus.postJSON(", "sorus.confirmTakeover(", "sorus.toast", "sorus.el")
	expectNone(t, "remote_sync.js", rs, "fetch(", "function fmtDate", "conflictClass", "Intl.DateTimeFormat")

	media := readTemplate(t, "..", "static", "js", "media.js")
	expectAll(t, "media.js", media, "window.sorus.remoteDirty.add('media')", "function articleRow(", "function loadArticles(")
	page := readTemplate(t, "admin", "media.html")
	expectNone(t, "media.html", page, "<script>", "function articleRow(")
}

// 公開サーバーの画面は接続・参加・招待・詳細設定に絞り、閲覧制限・メンテナンス表示は「サイト運用」へ移す（§2-6）。
func TestRemoteAndOperationsSeparated(t *testing.T) {
	remote := readTemplate(t, "admin", "settings_remote.html")
	expectAll(t, "settings_remote.html", remote, `id="remote-join-form"`, `data-remote-invites`, `id="remote-advanced"`, `.THtml "settings_remote_ops_note"`)
	for _, lang := range []string{"ja", "en"} {
		if note := string(i18n.TranslateHTML(lang, "settings_remote_ops_note")); !strings.Contains(note, `href="/admin/settings/operations"`) {
			t.Errorf("settings_remote_ops_note (%s) must link to /admin/settings/operations: %q", lang, note)
		}
	}
	expectNone(t, "settings_remote.html", remote, `id="remote-site-access"`, `id="remote-maintenance"`, `remote_pending_panel`, `site_access.js`, `site-access.js`, `remote_maintenance.js`)

	ops := readTemplate(t, "admin", "settings_operations.html")
	if got := i18n.Translate("ja", "operations_title"); got != "サイト運用（メンテナンス・閲覧制限・AI 連携）" {
		t.Errorf("operations_title = %q", got)
	}
	expectAll(t, "settings_operations.html", ops,
		`{{$.T "operations_title"}}`,
		`id="remote-site-access"`, `data-remote-site-access`, `id="remote-site-access-form"`, `id="remote_access_enabled"`,
		`id="remote-maintenance"`, `data-remote-maintenance`, `id="remote-maintenance-toggle"`, `id="remote-maintenance-local-form"`,
		`{{asset "js/remote_site_access.js"}}`, `js/remote_maintenance.js`, `id="remote-ai"`, `js/remote_ai.js`,
		`静的サイト公開`, `href="/admin/settings/remote"`,
	)
}

// 執筆者名の表示の説明に、特定分野の言葉（研究室）や存在しない「組織名」を出さない（§2-4）。
func TestShowAuthorDescription(t *testing.T) {
	general := readTemplate(t, "admin", "settings_general.html")
	expectNone(t, "settings_general.html", general, "研究室", "組織名")
	// 文言は辞書のキーで引く。日本語の文言は辞書の値で確かめる。
	expectAll(t, "settings_general.html", general, `{{$.T "settings_general_when_unchecked_author_names_are_hidden"}}`)
	ja := i18n.Translate("ja", "settings_general_when_unchecked_author_names_are_hidden")
	for _, want := range []string{"サイト名による公式発信", "構造化データの著者にもサイト名"} {
		if !strings.Contains(ja, want) {
			t.Errorf("show-author description %q missing %q", ja, want)
		}
	}
}

// AI設定はプロバイダーごとにキーを保存でき、メインAI・翻訳AIを選べる。記事エディタでも使うAIを切り替えられる（§2-7）。
func TestAISettingsPerProvider(t *testing.T) {
	ai := readTemplate(t, "admin", "settings_ai.html")
	expectAll(t, "settings_ai.html", ai,
		`range $d.ProviderConfigs`,
		`name="api_key_{{$key}}"`, `name="model_{{$key}}"`, `name="base_url_{{$key}}"`, `name="clear_key_{{$key}}"`,
		`name="provider"`, `name="translation_provider"`, `data-ai-test="{{$key}}"`,
	)
	expectAll(t, "settings_ai.js", readTemplate(t, "..", "static", "js", "settings_ai.js"), `test_provider`)
	// 環境変数の案内は、環境変数で設定しているときだけ出す（未設定のときに例外の案内を前面に出さない）。
	expectAll(t, "settings_ai.html", ai, `{{if and (not $d.HasSaved) $d.EnvKeys}}`)
	expectNone(t, "ai_modal.html", readTemplate(t, "admin", "partials", "ai_modal.html"), `AI_PROVIDER=`, `GEMINI_API_KEY=`)
	expectNone(t, "settings_ai.html", ai, `name="api_key"`, `name="deepl_api_key"`, `HasSavedDeepLKey`)

	modal := readTemplate(t, "admin", "partials", "ai_modal.html")
	expectAll(t, "ai_modal.html", modal, `.AIConfiguredProviders`, `id="ai-provider-select"`)
	editor := readTemplate(t, "..", "static", "js", "editor.js")
	expectAll(t, "editor.js", editor, `getElementById('ai-provider-select')`, `body.set('provider'`)
}

// MCP 連携は「1. 使いたいアプリを選ぶ → 2. 接続する」の2ステップを前面に出し、API トークン・127.0.0.1 などの
// 開発者向けの詳細は「PC のツール・CLI での接続」の折り畳みに収める。
func TestMCPPageLayers(t *testing.T) {
	mcp := readTemplate(t, "admin", "mcp_tokens.html")
	expectAll(t, "mcp_tokens.html", mcp,
		`id="mcp-intro"`, `id="mcp-connect-oauth"`, `id="mcp-connect-local"`,
		`{{$.T "mcp_tokens_connect_to_the_desktop_app_local"}}`, `{{$.T "mcp_tokens_connect_via_the_web_or_a"}}`,
		// ステップ1: アプリのカード（ChatGPT・Claude・その他）、ステップ2: 接続URL。
		`id="mcp-step-app"`, `{{template "mcp_step_badge" "1"}}`, `{{template "mcp_step_badge" "2"}}`, `id="mcp-link-other"`,
		`href="https://chatgpt.com/" target="_blank" rel="noopener noreferrer"`,
		`href="https://claude.ai/" target="_blank" rel="noopener noreferrer"`,
		`id="oauth-apps"`, `{{range $d.OAuthApps}}`, `{{.ClientName}}`, `action="/admin/settings/mcp/oauth/{{.ID}}/revoke"`,
		`data-copy-target="#mcp-endpoint"`,
		`<details id="mcp-local-settings"`, `{{define "mcp_advanced"}}`, `{{$.T "mcp_tokens_connect_from_pc_tools_or_the"}}`,
		`<section id="new-token"`, `<dialog id="new-token-dialog"`, `<dialog id="remote-new-token"`,
		`{{define "scripts"}}<script src="{{asset "js/mcp_tokens.js"}}"></script>`,
	)
	// 手順の長文・「?」ヘルプ・開発者向けの用語（OAuth 2.1 など）は前面に出さない。
	expectNone(t, "mcp_tokens.html", mcp, "開発者・エンジニア向け設定", "Settings for developers and engineers", "Skywork", `class="help-tip"`,
		`mcp_tokens_connect_web_and_mobile_ai_apps`, `mcp_tokens_connecting_chatgpt_claude_gemini_perplexity_or`,
		`mcp_tokens_see_sorus_docs_for_setup_instructions`, `<ol `)
	expectAll(t, "mcp_tokens.html", mcp,
		`{{$.T "mcp_tokens_url_for_this_pc_only_local"}}`, `{{$.T "mcp_tokens_url_that_works_from_anywhere_public"}}`,
		`id="mcp-endpoint-remote"`,
	)
	// 画面の文言は辞書の値で確かめる（テンプレートには日本語・英語の文言を直接書かない）。
	for lang, wants := range map[string]map[string]string{
		"ja": {
			"mcp_tokens_connect_to_the_desktop_app_local":    "アプリ版（ローカル）での接続",
			"mcp_tokens_connect_via_the_web_or_a":            "Web・公開サーバーでの接続",
			"mcp_tokens_url_for_this_pc_only_local":          "この PC 専用の接続URL（ローカル）",
			"mcp_tokens_url_that_works_from_anywhere_public": "どこからでも使える接続URL（公開サーバー）",
		},
		"en": {
			"mcp_tokens_connect_to_the_desktop_app_local":    "Connect to the desktop app (local)",
			"mcp_tokens_connect_via_the_web_or_a":            "Connect via the web or a publish server",
			"mcp_tokens_url_for_this_pc_only_local":          "URL for this PC only (local)",
			"mcp_tokens_url_that_works_from_anywhere_public": "URL that works from anywhere (publish server)",
		},
	} {
		for key, want := range wants {
			if got := string(i18n.TranslateHTML(lang, key, "https://sorus.app/ops-mcp")); !strings.Contains(got, want) {
				t.Errorf("%s %q = %q, want it to contain %q", lang, key, got, want)
			}
		}
	}
	expectNone(t, "mcp_tokens.html", mcp, `href="#mcp-developer"`, `id="mcp-setup"`, `id="snippet-codex"`, `data-mcp-url-switch`, "<script>", "onclick=")
	js := readTemplate(t, "..", "static", "js", "mcp_tokens.js")
	expectAll(t, "mcp_tokens.js", js, "localDialog.showModal()", "dialog.showModal()")
}

// 統一ヘルプポップオーバー（.help-tip）の見た目と動き（クリックで開閉・1つだけ開く・Esc と外側クリックで閉じる・
// 画面の端からはみ出さない）が admin.css・admin.js にある（admin_ux_polish_and_mcp_spec.md §2-1）。
func TestHelpTipComponent(t *testing.T) {
	css := readTemplate(t, "..", "static", "css", "admin.css")
	expectAll(t, "admin.css", css, ".help-tip {", ".help-tip-btn {", ".help-tip-btn[aria-expanded=\"true\"]", ".help-tip-pop {", ".help-tip-pop[hidden]")
	js := readTemplate(t, "..", "static", "js", "admin.js")
	expectAll(t, "admin.js", js,
		"closest('.help-tip-btn')", "setAttribute('aria-expanded', 'true')", "setAttribute('aria-expanded', 'false')",
		"aria-controls", "e.key === 'Escape'", "closeTip(false)", "function placeTip", "vw - w - TIP_MARGIN",
		"addEventListener('resize'",
	)
}

// helpTipBtn は「?」ボタンの決まった書き方。閉じた状態（aria-expanded="false"）で始め、読み上げ用の名前を付ける。
var (
	helpTipBtn = regexp.MustCompile(`<button type="button" class="help-tip-btn" aria-expanded="false" aria-label="[^"]+">\?</button>`)
	helpTipPop = regexp.MustCompile(`<span class="help-tip-pop"[^>]*>`)
)

// 各設定画面の長い説明は「?」のポップオーバーに入れ、画面にはラベルと最小限の文だけを出す（§2-1）。
func TestSettingsPagesUseHelpTips(t *testing.T) {
	pages := []string{
		"settings_general.html", "settings_ai.html", "settings_theme.html", "settings_structure.html", "settings_remote.html",
		"settings_operations.html", "settings_backup.html", "settings_import.html", "settings_categories.html",
		"users.html", "settings_sites.html",
	}
	for _, name := range pages {
		content := readTemplate(t, "admin", name)
		tips := strings.Count(content, `<span class="help-tip">`)
		if tips == 0 {
			t.Errorf("%s has no help tips", name)
			continue
		}
		if n := len(helpTipBtn.FindAllString(content, -1)); n != tips {
			t.Errorf("%s: %d help tips but %d well-formed ? buttons", name, tips, n)
		}
		pops := helpTipPop.FindAllString(content, -1)
		if len(pops) != tips {
			t.Errorf("%s: %d help tips but %d popovers", name, tips, len(pops))
		}
		for _, pop := range pops {
			if !strings.Contains(pop, " hidden>") {
				t.Errorf("%s: popover must start hidden: %s", name, pop)
			}
		}
		// 「?」の名前（$help）を、その画面で辞書から用意している。
		if !strings.Contains(content, `{{$help := $.T "help_show"}}`) {
			t.Errorf("%s does not prepare the language-aware $help name", name)
		}
	}

	// 項目の下に並んでいた長い説明の段落は残さない。
	for name, unwanted := range map[string][]string{
		"settings_general.html":    {`<p class="text-xs text-neutral-500">`, `<p class="mt-1 text-xs text-neutral-500">`},
		"settings_ai.html":         {`<p class="mt-0.5 text-xs text-neutral-500">`, `<p class="text-xs text-neutral-500 mb-1.5">`},
		"settings_remote.html":     {"<p class=\"text-xs text-neutral-500\">\n"},
		"settings_operations.html": {`id="remote-site-access-cache-note"`, `id="remote-maintenance-cache-note"`},
		"settings_import.html":     {`id="import-how-title"`},
		"mcp_tokens.html":          {`border-amber-200 bg-amber-50`},
	} {
		expectNone(t, name, readTemplate(t, "admin", name), unwanted...)
	}

	// 初心者向けの画面は「?」で説明せず、段階化・選択肢の絞り込みで迷わせない。公開先と AI/MCP 連携には「?」を置かない。
	for _, name := range []string{"publish.html", "mcp_tokens.html"} {
		expectNone(t, name, readTemplate(t, "admin", name), `class="help-tip"`, `help-tip-btn`)
	}
}

// 多言語対応を無効にしたときは、英語のサイト名・言語フィルター・翻訳の設定と操作を出さない（§2-5）。
// 値はページのデータ（render.go の page.MultilingualEnabled）から引く。
func TestMultilingualToggleUI(t *testing.T) {
	general := readTemplate(t, "admin", "settings_general.html")
	expectAll(t, "settings_general.html", general,
		`name="multilingual_enabled" value="1" {{if $.MultilingualEnabled}}checked{{end}}`,
		`<div id="site-name-en-field"{{if not $.MultilingualEnabled}} hidden{{end}}>`,
		// 公開サイトの多言語対応と管理画面の表示言語は別の設定であることを、ラベルと「?」で伝える（admin_ux_and_desktop_polish_spec.md §1-3）。
		`{{$.T "settings_general_multilingual_public_site_use_english_pages"}}`, `{{$.T "settings_general_this_does_not_change_the_language"}}`,
	)
	expectAll(t, "settings_general.js", readTemplate(t, "..", "static", "js", "settings_general.js"), "enField.hidden = !multi.checked")
	for lang, wants := range map[string][]string{
		"ja": {"公開サイトの多言語対応（英語ページ /en/ を使う）", "右上のアカウントメニュー"},
		"en": {"Multilingual public site (use English pages at /en/)", "account menu in the top right"},
	} {
		got := i18n.Translate(lang, "settings_general_multilingual_public_site_use_english_pages") + i18n.Translate(lang, "settings_general_this_does_not_change_the_language")
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("%s multilingual label text %q missing %q", lang, got, want)
			}
		}
	}
	expectNone(t, "settings_general.html", general, "多言語対応（英語ページ・翻訳機能）を有効にする")
	if i, j := strings.Index(general, `id="site-name-en-field"`), strings.Index(general, `name="site_name_en"`); i < 0 || j < i {
		t.Errorf("settings_general.html: the English site name must be inside #site-name-en-field")
	}

	list := readTemplate(t, "admin", "article_list.html")
	if i, j := strings.Index(list, `{{if $.MultilingualEnabled}}`), strings.Index(list, `id="lang-filter"`); i < 0 || j < i {
		t.Errorf("article_list.html: the language filter must be wrapped in {{if $.MultilingualEnabled}}")
	}

	ai := readTemplate(t, "admin", "settings_ai.html")
	expectAll(t, "settings_ai.html", ai,
		`{{if or (ne $key "deepl") $.MultilingualEnabled}}`,
		`<input type="hidden" name="translation_provider" value="{{$d.Form.TranslationProvider}}">`,
		`<input type="hidden" name="glossary" value="{{$d.Form.Glossary}}">`,
	)
	if i, j := strings.Index(ai, "{{if $.MultilingualEnabled}}\n      <div class=\"mb-4\">"), strings.Index(ai, `id="ai-trans-provider"`); i < 0 || j < i {
		t.Errorf("settings_ai.html: the translation engine must be wrapped in {{if $.MultilingualEnabled}}")
	}

	edit := readTemplate(t, "admin", "article_edit.html")
	expectAll(t, "article_edit.html", edit,
		`{{$ml := $.MultilingualEnabled}}`,
		`{{if and $d.IsOutdated $ml}}`,
		"{{if and $d.SourceArticle $ml}}\n    <div id=\"source-article-banner\"",
		"{{if and $d.SourceArticle $ml}}\n      <section id=\"split-source-pane\"",
		`{{if and $d.ShowSplitView $ml}}hidden{{else}}max-lg:hidden{{end}}`,
	)
}

// ユーザー管理は一覧を全幅にし、新規登録はボタンから開くモーダルで行う（§2-10）。
func TestUsersPageModal(t *testing.T) {
	users := readTemplate(t, "admin", "users.html")
	expectAll(t, "users.html", users, `id="add-user-open"`, `<dialog id="add-user-modal"`, `action="/admin/users" id="add-user-form"`, `whitespace-nowrap`, `w-full rounded-xl`)
	expectNone(t, "users.html", users, `lg:grid-cols-[minmax(0,1fr)_22rem]`)
}

// 管理画面のテンプレートは、サーバーと同じ組み立て（layout.html とパーシャルに各ページを重ねる）で構文エラーなく読める。
// テンプレート関数はサーバー側（internal/server）で登録するため、ここでは名前だけの代わりの関数で読む。
func TestAdminTemplatesParse(t *testing.T) {
	funcs := template.FuncMap{}
	undefined := regexp.MustCompile(`function "([^"]+)" not defined`)
	// parse は未登録の関数に出会うたびに、その名前の代わりの関数を足して読み直す。
	parse := func(build func() (*template.Template, error)) (*template.Template, error) {
		for range 100 {
			tmpl, err := build()
			if err == nil {
				return tmpl, nil
			}
			m := undefined.FindStringSubmatch(err.Error())
			if m == nil {
				return nil, err
			}
			funcs[m[1]] = func(...any) any { return nil }
		}
		return nil, errors.New("too many undefined functions")
	}
	base, err := parse(func() (*template.Template, error) {
		return template.New("admin").Funcs(funcs).ParseFS(FS, "admin/layout.html", "admin/partials/*.html")
	})
	if err != nil {
		t.Fatalf("parse layout and partials: %v", err)
	}
	pages, err := fs.Glob(FS, "admin/*.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, page := range pages {
		if page == "admin/layout.html" {
			continue
		}
		if _, err := parse(func() (*template.Template, error) {
			clone, err := base.Clone()
			if err != nil {
				return nil, err
			}
			return clone.Funcs(funcs).ParseFS(FS, page)
		}); err != nil {
			t.Errorf("parse %s: %v", page, err)
		}
	}
}

func TestSettingsStructureSectionEditorConventions(t *testing.T) {
	structure := readTemplate(t, "admin", "settings_structure.html")
	expectAll(t, "settings_structure.html", structure,
		`{{$.T "structure_sections_title"}}`,
		`{{$.T "structure_section_row" $section.Number}}`,
		`{{$.T "structure_section_add"}}`,
		`{{$.T $type.LabelKey}}`,
		`data-section-row`,
		`data-section-type`,
		`data-section-show-for="hero"`,
		`data-section-show-for="hero gallery"`,
		`data-section-show-for="cards"`,
		`data-section-show-for="gallery"`,
		`data-section-show-for="gallery article_list"`,
		`data-section-show-for="article_list"`,
		`value="section-delete:{{$section.Index}}" class="btn btn-danger btn-sm"`,
		`name="section_type"`,
		`name="section_pages"`,
		`name="section_tag"`,
		`name="section_title"`,
		`name="section_limit" type="number" min="0" max="24"`,
		`name="section_layout"`,
		`name="section_article_tag"`,
		`name="section_link_url"`,
		`name="section_link_label"`,
		`name="section_secondary_url"`,
		`name="section_secondary_label"`,
	)
	expectNone(t, "settings_structure.html", structure,
		`>Front page sections<`,
		`Section {{$section.Index}}`,
		`>Move up<`,
		`>Move down<`,
		`>Add section<`,
		`Page slugs (comma separated)`,
		`>Media tag`,
		`>Article tag`,
		`>Link URL`,
		`>Link label`,
	)
}

// 上部メニューに「公開」を置き、公開先の画面にいる間はそこを現在地にする（設定は現在地にしない）。
func TestTopNavHasPublishItem(t *testing.T) {
	layout := readTemplate(t, "admin", "layout.html")
	expectAll(t, "layout.html", layout,
		`href="/admin/publish" id="nav-publish"`, `{{$.T "nav_publish"}}`,
		`{{if eq $section "publish"}} aria-current="page"{{end}}`,
		`{{if eq $section "settings"}} aria-current="page"{{end}}`,
	)
	if strings.Index(layout, `id="nav-media"`) > strings.Index(layout, `id="nav-publish"`) || strings.Index(layout, `id="nav-publish"`) > strings.Index(layout, `id="nav-settings"`) {
		t.Errorf("the publish item must sit between media and settings in the top menu")
	}
}

// 公開先は、はじめは「まだ決まっていません」「フォルダに書き出す」「レンタルサーバー」の3択のカードにする。S3・Cloudflare・GitHub・Netlify は
// 「上級者向け」の折り畳みの中に置き、フォルダに書き出すときは公開サイトの URL をその場で必須にする。
func TestPublishPageIsStaged(t *testing.T) {
	publish := readTemplate(t, "admin", "publish.html")
	expectAll(t, "publish.html", publish,
		`{{template "publish_kind_cards" $}}`, `{{define "publish_kind_cards"}}`, `id="publish-more-kinds"`,
		`value="folder"`, `value="server"`, `{{$.T "publish_decide_later"}}`, `{{$.T "publish_other_methods"}}`,
		`data-publish-actions`, `data-required-when-visible`,
	)
	cards := publish[strings.Index(publish, `{{define "publish_kind_cards"}}`):]
	cards = cards[:strings.Index(cards, `{{define "scripts"}}`)]
	more := cards[strings.Index(cards, `id="publish-more-kinds"`):]
	front := cards[:strings.Index(cards, `id="publish-more-kinds"`)]
	for _, kind := range []string{"s3", "cloudflare_workers", "cloudflare", "github", "netlify"} {
		if !strings.Contains(more, `value="`+kind+`"`) {
			t.Errorf("%q must be inside the collapsed advanced list", kind)
		}
		if strings.Contains(front, `value="`+kind+`"`) {
			t.Errorf("%q must not be among the first-level cards", kind)
		}
	}
	// 他社サービスの画面の手順を文章で案内しない（画面が変わると古くなる）。
	expectNone(t, "publish.html", publish, "publish_page_log_in_to_cloudflare_and_open", "publish_page_open_workers_pages_in_the_left",
		"publish_page_open_the_profile_icon_top_right", "publish_netlify_step1", `publish-hints`)
	js := readTemplate(t, "..", "static", "js", "reflect.js")
	expectAll(t, "reflect.js", js, "data-required-when-visible", "data-publish-actions", "input.required = !p.hidden")
}

// はじめにの画面は、たたき台を見本つきのカード（4択）にし、導入文の数と見出しの項目数をずらさない。
func TestSetupStarterCards(t *testing.T) {
	setup := readTemplate(t, "admin", "setup.html")
	for _, v := range []string{"blog", "docs", "site", "empty"} {
		expectAll(t, "setup.html", setup, `name="site_starter" value="`+v+`"`)
	}
	expectAll(t, "setup.html", setup, "has-[:checked]", "<svg", `{{.T "setup_starter_blog"}}`, `{{.T "setup_starter_blank"}}`,
		`<script src="{{asset "js/setup_restore.js"}}"></script>`)
	expectNone(t, "setup.html", setup, `setup_decide_two_things_to_get`, `setup_you_can_change_it_later`, "<script>", "XMLHttpRequest")
	expectAll(t, "setup_restore.js", readTemplate(t, "..", "static", "js", "setup_restore.js"), "sorus.postJSON", "window.sorusT")
}

// ダッシュボードの対応項目はテンプレートの条件で出し分け、アクセス解析は常に表示する。
func TestDashboardUsesTemplateConditions(t *testing.T) {
	dash := readTemplate(t, "admin", "dashboard.html")
	expectNone(t, "dashboard.html", dash, ":has(", "<style>", "analytics-quiet")
	expectAll(t, "dashboard.html", dash,
		`{{if or $d.Drafts $d.Reviews $d.Scheduled $d.Proposals.Total $d.PublishAttention $d.BackupAttention}}`)
	remote := readTemplate(t, "admin", "partials", "remote_sync_modal.html")
	expectAll(t, "remote_sync_modal.html", remote, `data-remote-pending hidden`)
	expectAll(t, "remote_sync.js", readTemplate(t, "..", "static", "js", "remote_sync.js"), "panel.hidden = !articles.length && !scheduled.length")
}

// 設定の入口に常に空の「上級者向け」の枠を置かない。T3 で廃止した予約メモ（schedule note）の死んだフックも残さない。
func TestNoDeadHooks(t *testing.T) {
	expectNone(t, "settings_hub.html", readTemplate(t, "admin", "settings_hub.html"), "Advanced", "settings_hub_advanced")
	expectNone(t, "remote_sync_modal.html", readTemplate(t, "admin", "partials", "remote_sync_modal.html"), "data-remote-schedule-note")
	expectNone(t, "remote_sync.js", readTemplate(t, "..", "static", "js", "remote_sync.js"), "scheduleNote", "schedule-note", "schedule.note")
}

// 記事の編集画面は、保存（副）と主ボタンの2つに絞る。インラインの <script> を持たず、文言は window.sorusT で引く。
func TestArticleEditUsesExternalScripts(t *testing.T) {
	edit := readTemplate(t, "admin", "article_edit.html")
	expectNone(t, "article_edit.html", edit, "<script>", "XMLHttpRequest", "fetch(", "⟦T⟧", `{{$.T "btn_save_draft"}}`, `id="keep-schedule-button"`,
		`writer_published_save_local`, `article_edit_publishes_on_this_pc_and_also`)
	expectAll(t, "article_edit.html", edit, `js/editor_schedule.js`, `js/editor_translate.js`, `{{$.T "category_save_action"}}`,
		`id="revert-button"`, `id="withdraw-button"`)
	// 何も失わない操作（変更案の破棄）には確認を付けない。
	expectNone(t, "article_edit.html", edit, `data-confirm="{{$.T "article_edit_discard_this_proposal_the_article_will"}}"`)
	// 画面ごとに状態名で変わっていた保存ボタンの名前は1つにする。
	if n := strings.Count(edit, `id="save-button"`); n != 2 {
		t.Errorf("article_edit.html has %d save buttons, want 2 (published with a writer invite, and the other states)", n)
	}

	// 全文 AI 翻訳は、ほかの AI 操作と同じ要求（editor.js の window.sorusAI.request: 使う AI・過去記事の参照が付く）で送り、
	// 確認は「AI で直す」の確認画面、編集欄への書き込みはほかの候補と同じ window.sorusEditor.applyFields で行う。
	translate := readTemplate(t, "..", "static", "js", "editor_translate.js")
	expectAll(t, "editor_translate.js", translate, "AI.request('/admin/articles/translate'", "window.sorusT",
		"window.sorusAIEdit.openFields(", "var editor = window.sorusEditor;", "editor.applyFields(")
	expectNone(t, "editor_translate.js", translate, "fetch(", "XMLHttpRequest", "insertOrReplaceInTextarea", "sorusOpenPartialTranslate",
		"partial-translate-modal", "translate-confirm-modal", "setRangeText")
	common := readTemplate(t, "..", "static", "js", "sorus_common.js")
	expectAll(t, "sorus_common.js", common, "isPlainObject(body)", "'Content-Type'", "signal: opts && opts.signal")
}

// 端末へ退避する記事の入力には、アイキャッチ画像・親ページ・並び順も含める（編集欄に反映しても残りの項目が戻る）。
// 反映はほかの候補と同じ window.sorusEditor.applyFields で行い、アイキャッチ画像は media_picker.js の部品で表示も変える。
func TestOfflineDraftKeepsAllFields(t *testing.T) {
	js := readTemplate(t, "..", "static", "js", "offline_draft.js")
	expectAll(t, "offline_draft.js", js, `'featured_image_url', 'parent_id', 'sort_order'`, "window.sorusEditor.applyFields(values, { kind: 'local'")
	expectAll(t, "editor.js", readTemplate(t, "..", "static", "js", "editor.js"), "if (name === 'featured_image_url') {", "'cms:set-featured-image'")
	edit := readTemplate(t, "admin", "article_edit.html")
	expectAll(t, "article_edit.html", edit, `data-label-featured-image-url=`, `data-label-parent-id=`, `data-label-sort-order=`)
}

// 管理画面のテンプレートに、スクリプト本体を直書きしない（共通の layout.html の小さな部品を除く）。画面ごとのスクリプトは static/js へ置く。
func TestAdminTemplatesHaveNoInlineScripts(t *testing.T) {
	var files []string
	err := filepath.WalkDir("admin", func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".html") {
			files = append(files, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	inline := regexp.MustCompile(`<script>`)
	for _, f := range files {
		switch filepath.ToSlash(f) {
		case "admin/layout.html", "admin/partials/js_i18n.html": // 全画面で共通の小さな部品と、辞書の埋め込み。
			continue
		}
		if inline.MatchString(readTemplate(t, f)) {
			t.Errorf("%s has an inline <script>; move it to static/js and use window.sorusT / sorus.postJSON", f)
		}
	}
}
