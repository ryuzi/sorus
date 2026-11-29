package i18n

import (
	"strings"
	"testing"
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

// 画面に出る製品名は「SORUS」。文言の中の小文字の sorus は、記録ファイルの名前（sorus.log）だけに使う。
func TestCatalogWritesProductNameInCapitals(t *testing.T) {
	for lang, m := range catalog {
		for key, msg := range m {
			if strings.Contains(strings.ReplaceAll(msg, "sorus.log", ""), "sorus") {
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
