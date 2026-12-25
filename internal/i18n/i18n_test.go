package i18n

import (
	"html/template"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode"
)

func TestTranslate(t *testing.T) {
	if got := Translate("ja", "dashboard"); got != "ダッシュボード" {
		t.Fatalf("unexpected translation: %q", got)
	}
	if got := Translate("en", "dashboard"); got != "Dashboard" {
		t.Fatalf("unexpected translation: %q", got)
	}
	if got := Translate("fr", "dashboard"); got != "ダッシュボード" {
		t.Fatalf("fallback to ja failed: %q", got)
	}
}

func TestNormalize(t *testing.T) {
	if got := Normalize("EN"); got != EN {
		t.Fatalf("expected en, got %q", got)
	}
	if got := Normalize("en-US"); got != EN {
		t.Fatalf("expected en for en-US, got %q", got)
	}
	if got := Normalize("ja"); got != JA {
		t.Fatalf("expected ja, got %q", got)
	}
}

// Accept-Language は、英語が日本語より先に挙がっていれば英語、それ以外（無い・日本語が先・ほかの言語だけ）は日本語。
func TestFromAcceptLanguage(t *testing.T) {
	for header, want := range map[string]Lang{
		"":                           JA,
		"en":                         EN,
		"en-US,en;q=0.9":             EN,
		"en-US,ja;q=0.8":             EN,
		"ja,en-US;q=0.9":             JA,
		"fr-FR,fr;q=0.9":             JA,
		"fr-FR,en;q=0.8,ja;q=0.7":    EN,
		"ja-JP,ja;q=0.9,en-US;q=0.8": JA,
	} {
		if got := FromAcceptLanguage(header); got != want {
			t.Errorf("FromAcceptLanguage(%q) = %q, want %q", header, got, want)
		}
	}
}

func TestCatalogKeyParity(t *testing.T) {
	jaMap := catalog[JA]
	enMap := catalog[EN]

	for k := range jaMap {
		if _, ok := enMap[k]; !ok {
			t.Errorf("key %q is in JA catalog but missing in EN catalog", k)
		}
	}
	for k := range enMap {
		if _, ok := jaMap[k]; !ok {
			t.Errorf("key %q is in EN catalog but missing in JA catalog", k)
		}
	}
}

// 画面に出る製品名は「SORUS」。文言の中の小文字の sorus は、記録ファイルの名前（sorus.log）と
// コマンドの名前（sorus token create・sorus backup）だけに使う。
func TestCatalogWritesProductNameInCapitals(t *testing.T) {
	names := strings.NewReplacer("sorus.log", "", "sorus token create", "", "sorus backup", "")
	for lang, m := range catalog {
		for key, msg := range m {
			if strings.Contains(names.Replace(msg), "sorus") {
				t.Errorf("%s %q writes the product name in lowercase: %q", lang, key, msg)
			}
		}
	}
}

// Cloudflare の API トークンの作り方は、いまの Cloudflare の画面の辿り方で案内する。
func TestCloudflareTokenHelpMatchesDashboard(t *testing.T) {
	ja := Translate("ja", "cf_analytics_token_help")
	if !strings.Contains(ja, "右上のプロフィールアイコン → 「設定」 → 「API認証情報」 → 「API トークン」 → 「＋トークンを作成」") ||
		!strings.Contains(ja, "権限で「アカウント分析」を検索して「読み取り」だけを許可") || strings.Contains(ja, "My Profile") ||
		strings.Contains(ja, "カスタム") {
		t.Errorf("ja cf_analytics_token_help = %q", ja)
	}
	en := Translate("en", "cf_analytics_token_help")
	if !strings.Contains(en, `profile icon (top right) → "Settings" → "API credentials" → "API Tokens" → "+ Create Token"`) ||
		!strings.Contains(en, `search the permissions for "Account Analytics"`) || !strings.Contains(en, `only allows "Read"`) ||
		strings.Contains(en, "My Profile") || strings.Contains(en, "Custom") {
		t.Errorf("en cf_analytics_token_help = %q", en)
	}
}

// 英語の文言に日本語が残らず、日本語と英語で書式の指定（%s・%d など）が同じ数・同じ並びであること。
// 書式が食い違うと、英語で表示したときに値が抜ける・文字化けのような表示になる。
func TestCatalogEnglishHasNoJapaneseAndSameVerbs(t *testing.T) {
	verbs := regexp.MustCompile(`%[-+# 0-9.]*(\[\d+\])?[a-zA-Z%]`)
	verbList := func(msg string) []string {
		var out []string
		for _, v := range verbs.FindAllString(msg, -1) {
			if v != "%%" {
				out = append(out, v[len(v)-1:])
			}
		}
		sort.Strings(out)
		return out
	}
	for key, en := range catalog[EN] {
		if ja := japaneseRunes(en); ja != "" {
			t.Errorf("en %q contains Japanese %q: %q", key, ja, en)
		}
		if got, want := verbList(en), verbList(catalog[JA][key]); !slices.Equal(got, want) {
			t.Errorf("%q: format verbs differ (ja %v, en %v)", key, want, got)
		}
	}
}

func japaneseRunes(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Han, r) ||
			(r >= 0x3000 && r <= 0x303f) || (r >= 0xff01 && r <= 0xff60) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// 用語はひとつにそろえる。英語は「publish server」（画面の名前は Publish Server）、日本語は「API トークン」「Basic 認証」とし、
// 記事を公開した後の通知には専門用語の「静的サイト」を使わない。
func TestCatalogTerminologyIsConsistent(t *testing.T) {
	for key, en := range catalog[EN] {
		for _, bad := range []string{"public server", "Public server", "Public Server", "Push to ", "reflection"} {
			if strings.Contains(en, bad) {
				t.Errorf("en %q uses %q: %q", key, bad, en)
			}
		}
	}
	for key, ja := range catalog[JA] {
		for _, bad := range []string{"リビジョン", "このバージョン", "過去のバージョン", "改訂案", "書きかけ下書き", "下書きを復元"} {
			if strings.Contains(ja, bad) {
				t.Errorf("ja %q uses the retired word %q (see docs/specs/article-lifecycle-ux.md §3.7): %q", key, bad, ja)
			}
		}
		for _, bad := range []string{"APIトークン", "APIキー", "Basic認証"} {
			if strings.Contains(ja, bad) {
				t.Errorf("ja %q uses %q (write it with a space after the Latin letters): %q", key, bad, ja)
			}
		}
	}
	for _, key := range []string{"published_reflecting", "published_manual", "unpublished", "unpublished_reflecting", "unpublished_manual", "remote_unpublished",
		"reflect_note_started", "reflect_note_manual", "reflect_note_no_target"} {
		if ja := catalog[JA][key]; strings.Contains(ja, "静的サイト") {
			t.Errorf("ja %q uses the specialist term 静的サイト in a notification: %q", key, ja)
		}
		if en := catalog[EN][key]; strings.Contains(strings.ToLower(en), "static site") {
			t.Errorf("en %q uses the specialist term static site in a notification: %q", key, en)
		}
	}
	// 公開サーバーへ送るボタンの名前は、案内の文でも同じ綴りで呼ぶ。
	button := catalog[EN]["remote_push_settings"]
	if got := catalog[EN]["settings_conflict_message"]; !strings.Contains(got, "“"+button+"”") {
		t.Errorf("en settings_conflict_message does not name the button %q: %q", button, got)
	}
	// 送れなかったことを伝える文は、ボタンのすぐ近くに出る。起きたことだけを伝え、押し方は書かない。
	for _, key := range []string{"remote_push_outcome_unknown", "remote_push_gallery_failed", "remote_dirty_timeout"} {
		for lang, words := range map[Lang][]string{JA: {"もう一度", "押して", "してください"}, EN: {"again", "Press", "Check"}} {
			for _, word := range words {
				if got := catalog[lang][key]; strings.Contains(got, word) {
					t.Errorf("%s %s tells how to use the button (%q): %q", lang, key, word, got)
				}
			}
		}
	}
}

// 画面の例は、特定の分野（研究室など）の言葉ではなく、どのサイトにも当てはまる言葉にする（固定ページの例は会社概要・
// プロフィール・お問い合わせなど）。
func TestCatalogExamplesAreNotFieldSpecific(t *testing.T) {
	for key, ja := range catalog[JA] {
		if strings.Contains(ja, "研究") {
			t.Errorf("ja %q uses a field-specific example (研究): %q", key, ja)
		}
	}
	for key, en := range catalog[EN] {
		if strings.Contains(strings.ToLower(en), "research") {
			t.Errorf("en %q uses a field-specific example (research): %q", key, en)
		}
	}
	if got := catalog[JA]["no_pages"]; !strings.Contains(got, "会社概要") {
		t.Errorf("ja no_pages should give generic page examples such as 会社概要: %q", got)
	}
}

// 「公開先」のタブ（公開のしかた）とその状態は、専門用語（静的サイト・動作中・待機中・有効）ではなく、何をするのかが分かる
// 言葉で示す。
func TestCatalogPublishMethodNamesAreBeginnerFriendly(t *testing.T) {
	for _, key := range []string{"publish_method_remote", "publish_method_static", "publish_method_active", "publish_method_standby_short",
		"publish_method_status_remote", "publish_method_status_static", "publish_method_switch_to_remote", "publish_method_switch_to_static",
		"publish_method_none_note", "publish_method_both_note", "publish_method_tabs"} {
		for _, bad := range []string{"静的サイト", "動作中", "待機中", "有効", "公開方式"} {
			if strings.Contains(catalog[JA][key], bad) {
				t.Errorf("ja %q uses the specialist term %q: %q", key, bad, catalog[JA][key])
			}
		}
		for _, bad := range []string{"static site", "Static site", "standby", "Standby", "Active"} {
			if strings.Contains(catalog[EN][key], bad) {
				t.Errorf("en %q uses the specialist term %q: %q", key, bad, catalog[EN][key])
			}
		}
	}
	if got := catalog[JA]["publish_method_static"]; got != "ファイルを送って公開" {
		t.Errorf("ja publish_method_static = %q", got)
	}
	if got := catalog[JA]["publish_method_remote"]; got != "みんなで書く公開サーバー" {
		t.Errorf("ja publish_method_remote = %q", got)
	}
}

func TestTranslateHTMLEscapesArguments(t *testing.T) {
	const key = "test_html_sentence"
	catalog[JA][key] = "<code>%s</code>と<a href=\"%s\">%s</a>"
	catalog[EN][key] = "<a href=\"%[2]s\">%[3]s</a> and <code>%[1]s</code>"
	t.Cleanup(func() { delete(catalog[JA], key); delete(catalog[EN], key) })

	args := []any{`<script>alert("x")</script>`, `/a?b=1&c="2"`, 42}
	ja := string(TranslateHTML("ja", key, args...))
	wantJA := `<code>&lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt;</code>と<a href="/a?b=1&amp;c=&#34;2&#34;">42</a>`
	if ja != wantJA {
		t.Fatalf("ja = %q, want %q", ja, wantJA)
	}
	en := string(TranslateHTML("en", key, args...))
	wantEN := `<a href="/a?b=1&amp;c=&#34;2&#34;">42</a> and <code>&lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt;</code>`
	if en != wantEN {
		t.Fatalf("en = %q, want %q", en, wantEN)
	}
	for _, got := range []string{ja, en} {
		if strings.Contains(got, "<script>") {
			t.Errorf("unescaped script tag in %q", got)
		}
	}
}

func TestTranslateHTMLKeepsTemplateHTMLArguments(t *testing.T) {
	const key = "test_html_trusted"
	catalog[JA][key] = "<p>%s</p>%s"
	t.Cleanup(func() { delete(catalog[JA], key) })

	got := string(TranslateHTML("ja", key, template.HTML("<b>ok</b>"), "<i>"))
	if want := "<p><b>ok</b></p>&lt;i&gt;"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestTranslateHTMLFallbacks(t *testing.T) {
	if got := string(TranslateHTML("en", "dashboard")); got != "Dashboard" {
		t.Errorf("en = %q", got)
	}
	if got := string(TranslateHTML("fr", "dashboard")); got != "ダッシュボード" {
		t.Errorf("fallback to ja failed: %q", got)
	}
	// 辞書に無いキーは、キー名そのものを（エスケープして）返す。
	if got := string(TranslateHTML("ja", `no_such<key>`)); got != "no_such&lt;key&gt;" {
		t.Errorf("missing key = %q", got)
	}
}

func TestTranslatorUsesItsLanguage(t *testing.T) {
	if got := (Translator{Lang: "en"}).T("dashboard"); got != "Dashboard" {
		t.Errorf("T = %q", got)
	}
	if got := (Translator{Lang: "ja"}).T("dashboard"); got != "ダッシュボード" {
		t.Errorf("T = %q", got)
	}
	if got := (Translator{Lang: "en"}).THtml("dashboard"); got != template.HTML("Dashboard") {
		t.Errorf("THtml = %q", got)
	}
}
