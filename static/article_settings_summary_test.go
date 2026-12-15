package static

import (
	"strings"
	"testing"
)

// TestArticleSettingsSummaryScript は、editor.js が「記事の設定」の1行サマリー（#article-settings-summary）を、初期表示と
// 種類・カテゴリ・URL の末尾・アイキャッチ・抜粋の変更で更新し、文言は要素の data-label-* から読む（スクリプトに言葉を書かない）
// ことと、シェブロンが開いたときに回る CSS があることを確かめる。
func TestArticleSettingsSummaryScript(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	js := read("js/editor.js")
	for _, want := range []string{
		`document.getElementById('article-settings-summary')`,
		`var updateSettingsSummary = function () {`,
		`['title', 'slug', 'kind', 'category_id', 'featured_image_url', 'excerpt'].forEach(`,
		`el.addEventListener('input', updateSettingsSummary);`,
		`el.addEventListener('change', updateSettingsSummary);`,
		`data-label-kind-page`, `data-label-image-set`, `data-label-image-none`, `data-label-excerpt-set`,
		`data-summary-slug-value`,
		// 閉じたパネルの中の入力が検証に失敗したら、パネルを開く（invalid はバブリングしないのでキャプチャで受ける）。
		`settingsPanel.addEventListener('invalid', function () { settingsPanel.open = true; }, { capture: true });`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("editor.js is missing %s", want)
		}
	}
	// 初期表示のため、登録のあとに1回呼ぶ。
	if i := strings.Index(js, `var updateSettingsSummary`); i < 0 || !strings.Contains(js[i:], "    updateSettingsSummary();\n") {
		t.Error("editor.js should render the summary once on load")
	}
	css := read("css/admin.css")
	if !strings.Contains(css, `#article-settings-summary > [data-summary]:not([hidden]) ~ [data-summary]:not([hidden])::before { content: "\00b7";`) {
		t.Error("admin.css should put a separator between the visible summary items")
	}
	if !strings.Contains(css, `details[open] > summary .settings-chevron { transform: rotate(180deg); }`) {
		t.Error("admin.css should rotate the chevron while the settings panel is open")
	}
}
