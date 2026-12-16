package static

import (
	"strings"
	"testing"
)

// TestSettingsGeneralOGPreview は基本設定の「現在の SNS 共有用サムネイル」の表示を確かめる。新しく選んだ画像ファイル →
// 設定済みのカスタム画像 → 選んでいるデザインの見本の順に表示し、画面を開いたとき（入力の誤りで表示し直したとき・
// ブラウザが選択を復元したとき）・デザインを選んだとき・画像ファイルを選んだり取り消したりしたときに反映する。
func TestSettingsGeneralOGPreview(t *testing.T) {
	b, err := FS.ReadFile("js/settings_general.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(b)
	for _, want := range []string{
		`document.getElementById('site_og_image')`,
		`var file = fileInput && fileInput.files && fileInput.files[0];`,
		`URL.revokeObjectURL(objectURL);`,
		`if (customSrc) {`,
		`input[name="og_image_design"]:checked`,
		`radio.addEventListener('change', show);`,
		`fileInput.addEventListener('change', show);`,
		`window.addEventListener('pageshow', show);`,
		"  show();\n})();",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("settings_general.js is missing %s", want)
		}
	}
	// ファイルを選んでいる間・カスタム画像があるときは、デザインを選んでも見本に替えない（先に return する）。
	fileAt, customAt, designAt := strings.Index(js, "if (file) {"), strings.Index(js, "if (customSrc) {"), strings.Index(js, ":checked")
	if fileAt < 0 || customAt < fileAt || designAt < customAt {
		t.Error("settings_general.js must prefer the chosen file, then the custom image, then the design preview")
	}
	if strings.Contains(js, `preview.hasAttribute('data-og-custom')) return;`) {
		t.Error("settings_general.js must not skip the preview handling when a custom image is set")
	}
}
