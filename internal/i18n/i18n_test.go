package i18n

import (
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
// コマンドの名前（sorus token create）だけに使う。
func TestCatalogWritesProductNameInCapitals(t *testing.T) {
	names := strings.NewReplacer("sorus.log", "", "sorus token create", "")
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
		for _, bad := range []string{"APIトークン", "APIキー", "Basic認証"} {
			if strings.Contains(ja, bad) {
				t.Errorf("ja %q uses %q (write it with a space after the Latin letters): %q", key, bad, ja)
			}
		}
	}
	for _, key := range []string{"published_reflecting", "published_manual", "restored_reflecting", "restored_manual",
		"category_saved_manual", "category_deleted_manual"} {
		if ja := catalog[JA][key]; strings.Contains(ja, "静的サイト") {
			t.Errorf("ja %q uses the specialist term 静的サイト in a notification: %q", key, ja)
		}
		if en := catalog[EN][key]; strings.Contains(strings.ToLower(en), "static site") {
			t.Errorf("en %q uses the specialist term static site in a notification: %q", key, en)
		}
	}
	// 公開サーバーへ送るボタンの名前は、案内の文でも同じ綴りで呼ぶ。
	button := catalog[EN]["remote_push_settings"]
	for _, key := range []string{"ai_int_off_confirm", "ai_int_remote_pending", "remote_push_outcome_unknown", "theme_remote_saved"} {
		if !strings.Contains(catalog[EN][key], "“"+button+"”") && !strings.Contains(catalog[EN][key], `"`+button+`"`) {
			t.Errorf("en %q does not name the button %q: %q", key, button, catalog[EN][key])
		}
	}
}
