package static

import (
	"regexp"
	"strings"
	"testing"
)

// TestMermaidVendorIsEmbeddedOffline は、Mermaid 本体（公式の IIFE ビルド）と MIT ライセンスが埋め込まれ、
// 本体が外部の配信元からの読み込みや eval（公開ページの CSP が許さない）に頼らないことを確かめる。
func TestMermaidVendorIsEmbeddedOffline(t *testing.T) {
	data, err := FS.ReadFile("vendor/mermaid/mermaid.min.js")
	if err != nil {
		t.Fatal(err)
	}
	bundle := string(data)
	// IIFE ビルドは window.mermaid（globalThis）に本体を置く。mermaid.js はこれを使う。
	if !strings.Contains(bundle, `globalThis["mermaid"]`) {
		t.Error("mermaid.min.js is not the IIFE build that defines globalThis.mermaid")
	}
	for _, bad := range []*regexp.Regexp{
		regexp.MustCompile(`cdn\.jsdelivr\.net|unpkg\.com|cdnjs\.cloudflare\.com|fonts\.googleapis\.com`),
		regexp.MustCompile(`\bimportScripts\(`),
		regexp.MustCompile(`[^.\w]eval\(`),
		regexp.MustCompile(`new Function\(`),
	} {
		if loc := bad.FindString(bundle); loc != "" {
			t.Errorf("mermaid.min.js contains %q", loc)
		}
	}
	license, err := FS.ReadFile("vendor/mermaid/LICENSE")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(license), "The MIT License") {
		t.Error("vendor/mermaid/LICENSE is not the MIT license")
	}
}

// TestMermaidScriptFeatures は、図の描画スクリプトが所定の動作を備えることを、mermaid.js の中身から確かめる。
// 描画そのものは実ブラウザで確認する。
func TestMermaidScriptFeatures(t *testing.T) {
	data, err := FS.ReadFile("js/mermaid.js")
	if err != nil {
		t.Fatal(err)
	}
	script := string(data)
	for _, c := range []struct{ feature, code string }{
		{"描画対象は pre.mermaid", `'pre.mermaid'`},
		{"本体は data-mermaid-src の URL（同梱）から読み込む", `getAttribute('data-mermaid-src')`},
		{"自動の描画（.mermaid の走査）は使わない", `startOnLoad: false`},
		{"図の文字をサニタイズし、click のスクリプトを許さない", `securityLevel: 'strict'`},
		{"OS の暗い配色を見る", `'(prefers-color-scheme: dark)'`},
		{"暗い配色では dark のテーマ", `return 'dark'`},
		{"明るい配色では default のテーマ", `return 'default'`},
		{"ページの配色（meta color-scheme）を見る", `meta[name="color-scheme"]`},
		{"配色が変わったら描き直す", `'change'`},
		{"定義の誤りはエラー図を出さず定義を見せる", `suppressErrorRendering: true`},
		{"テーマは base にして、テーマ変数でサイトの配色に合わせる", `theme: 'base'`},
		{"サイトの CSS 変数（背景）を読む", `getPropertyValue('--bg')`},
		{"サイトの CSS 変数（文字）を読む", `getPropertyValue('--fg')`},
		{"サイトの CSS 変数（面）を読む", `getPropertyValue('--surface')`},
		{"サイトの CSS 変数（枠線）を読む", `getPropertyValue('--border')`},
		{"サイトの CSS 変数（強調）を読む", `getPropertyValue('--accent')`},
		{"Mermaid が読めない色（oklch など）を見分ける", `COLOR_PATTERN`},
		{"initialize が例外を出しても描画を続ける（try/catch）", `try {`},
		{"色が読めないときは標準テーマに戻す（暗い配色は dark）", `config.theme = scheme === 'dark' ? 'dark' : 'default'`},
		{"標準テーマに戻すときはテーマ変数を外す", `delete config.themeVariables`},
		{"Web フォントの読み込みを待つ", `document.fonts.ready`},
		{"Web フォントが遅くても待ちきらない（タイムアウト）", `Promise.race(`},
		{"描画中の図を二重に描かない（aria-busy）", `el.hasAttribute('aria-busy')`},
		{"折り返しの調整だけ戻し、white-space: nowrap を壊さない", `text-wrap-style: auto`},
		{"管理画面のプレビューから呼ぶ", `window.cmsRenderMermaid`},
	} {
		if !strings.Contains(script, c.code) {
			t.Errorf("mermaid.js lacks %s (%s)", c.feature, c.code)
		}
	}
	for _, bad := range []string{"http://", "https://", "eval(", "text-wrap: wrap"} {
		if strings.Contains(script, bad) {
			t.Errorf("mermaid.js contains %q", bad)
		}
	}
}

// TestMermaidColorPatternAcceptsOnlyParserSupportedColors は、mermaid.js が Mermaid の色の解釈（hex・rgb()・hsl()・色名）で
// 読める色だけを通し、oklch()・color-mix()・light-dark()・lab() を弾くことを確かめる。
func TestMermaidColorPatternAcceptsOnlyParserSupportedColors(t *testing.T) {
	data, err := FS.ReadFile("js/mermaid.js")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`var COLOR_PATTERN = /(.+)/i;`).FindStringSubmatch(string(data))
	if m == nil {
		t.Fatal("mermaid.js has no COLOR_PATTERN")
	}
	// JS の正規表現 /.../i を Go の RE2 で評価する（この式は両者で同じ意味になる書き方に限る）。
	re, err := regexp.Compile(`(?i)` + strings.ReplaceAll(m[1], `\/`, `/`))
	if err != nil {
		t.Fatal(err)
	}
	for _, ok := range []string{"#fff", "#18181b", "#18181bcc", "rgb(24, 24, 27)", "rgba(0,0,0,.5)", "rgb(0 0 0 / 50%)", "hsl(220, 10%, 20%)", "white", "transparent"} {
		if !re.MatchString(ok) {
			t.Errorf("COLOR_PATTERN rejects %q", ok)
		}
	}
	for _, bad := range []string{"oklch(0.7 0.1 200)", "color-mix(in srgb, red 50%, white)", "light-dark(#fff, #000)", "lab(50% 40 59)", "var(--x)", ""} {
		if re.MatchString(bad) {
			t.Errorf("COLOR_PATTERN accepts %q, which Mermaid cannot parse", bad)
		}
	}
}

// TestPublicCSSResetsMermaidLabels は、公開ページの CSS が Mermaid の SVG 内の HTML ラベル（foreignObject）を
// 本文のスタイルから隔離しつつ、Mermaid の white-space: nowrap を上書きする text-wrap を使わないことを確かめる。
func TestPublicCSSResetsMermaidLabels(t *testing.T) {
	data, err := FS.ReadFile("css/public.css")
	if err != nil {
		t.Fatal(err)
	}
	css := string(data)
	rule := regexp.MustCompile(`\.mermaid-diagram foreignObject p,\s*\.mermaid-diagram foreignObject span \{([^}]*)\}`).FindStringSubmatch(css)
	if rule == nil {
		t.Fatal("public.css has no .mermaid-diagram foreignObject reset")
	}
	for _, want := range []string{"margin: 0 !important", "text-wrap-style: auto !important", "line-height: 1.4 !important"} {
		if !strings.Contains(rule[1], want) {
			t.Errorf("foreignObject reset lacks %q", want)
		}
	}
	if regexp.MustCompile(`text-wrap\s*:`).MatchString(rule[1]) {
		t.Error("foreignObject reset uses text-wrap, which overrides Mermaid's white-space: nowrap")
	}
}

// TestPublicCodeCopySkipsMermaid は、コードブロックのコピーボタンが Mermaid の図（pre.mermaid）を対象にしないことを確かめる。
func TestPublicCodeCopySkipsMermaid(t *testing.T) {
	data, err := FS.ReadFile("js/public.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `document.querySelectorAll(".prose pre:not(.mermaid)")`) {
		t.Error("public.js wraps Mermaid diagrams (pre.mermaid) as code blocks with a copy button")
	}
}
