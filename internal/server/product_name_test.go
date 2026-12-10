package server

import (
	"html/template"
	"net/http"
	"strings"
	"testing"
)

// 画面に出る製品名は「SORUS」（docs/specs/docs-and-housekeeping.md の N1）。
// コマンド名・フォルダ名・Cookie 名などの識別子は小文字のまま（ここでは画面の文言だけを確かめる）。

func TestDefaultSiteNameIsProductName(t *testing.T) {
	t.Parallel()
	if DefaultSiteName != "SORUS" {
		t.Fatalf("DefaultSiteName = %q, want SORUS", DefaultSiteName)
	}
	env := newTestEnv(t)
	env.server.setSiteInfo("", "")
	login := env.newClient().get("/admin/login")
	expectStatus(t, login, http.StatusOK)
	expectContains(t, login.Body, `text-2xl font-bold">SORUS</h1>`)
	expectNotContains(t, login.Body, `font-bold">sorus</h1>`)
}

func TestAdminHeaderAndFooterShowProductName(t *testing.T) {
	t.Parallel()
	env, _ := newDesktopEnv(t)
	c := env.completeSetup()
	env.server.setSiteInfo("", "")
	home := c.get("/admin").Body
	expectContains(t, home, `<meta name="apple-mobile-web-app-title" content="SORUS">`, "| SORUS</title>", ">SORUS</a>", ">SORUS dev</footer>")
	expectNotContains(t, home, ">sorus</a>", ">sorus dev</footer>", "| sorus</title>")
}

func TestEnglishOAuthConsentHeadingShowsProductName(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	clientID := env.registerOAuthClient("Example App", oauthTestRedirect)
	c := env.loggedIn(chief)
	res := c.get(authorizeQuery(clientID, map[string]string{"lang": "en"}))
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `<html lang="en"`, `Example App</span> wants to use SORUS</h2>`)
}

// 「はじめに」は既定のサイト名を初期値に入れない。以前の既定値（小文字の sorus）が残っていても同じ。
func TestSetupDoesNotPrefillDefaultSiteName(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"SORUS", "sorus"} {
		env, _ := newDesktopEnv(t)
		env.server.setSiteInfo(name, "")
		res := env.newClient().get(SetupPath)
		expectStatus(t, res, http.StatusOK)
		if strings.Contains(res.Body, `name="site_name" type="text" required maxlength="100" value="`+name+`"`) {
			t.Errorf("setup prefilled the default site name %q", name)
		}
	}
	env, _ := newDesktopEnv(t)
	env.server.setSiteInfo("学生新聞", "")
	expectContains(t, env.newClient().get(SetupPath).Body, `value="学生新聞"`)
}

// Cloudflare の API トークンの作り方は、いまの Cloudflare の画面の辿り方で案内する。
func TestPublishCloudflareTokenPathMatchesDashboard(t *testing.T) {
	t.Parallel()
	env, _ := newDesktopEnv(t)
	c := env.completeSetup()
	ja := c.get("/admin/publish").Body
	const jaPath = "右上のプロフィールアイコン → 「設定」 → 「API認証情報」 → 「API トークン」 → 「＋トークンを作成」"
	if n := strings.Count(ja, jaPath); n != 2 {
		t.Errorf("Japanese Cloudflare token path appears %d times, want 2 (Pages and Workers)", n)
	}
	expectContains(t, ja, "「アカウント」「Cloudflare Pages」「編集」", "「アカウント」「Workers スクリプト」「編集」")
	expectNotContains(t, ja, "「プロファイル」→「API トークン」", "右上の人のマーク", "カスタム トークン")

	c.useEnglish()
	en := c.get("/admin/publish").Body
	// 英語の文言は T が HTML エスケープして出す（" は &#34;、+ は &#43;）。
	enPath := strings.ReplaceAll(template.HTMLEscapeString(`profile icon (top right) → "Settings" → "API credentials" → "API Tokens" → "+ Create Token"`), "+", "&#43;")
	if n := strings.Count(en, enPath); n != 2 {
		t.Errorf("English Cloudflare token path appears %d times, want 2 (Pages and Workers)", n)
	}
	expectContains(t, en, template.HTMLEscapeString(`"Account" / "Cloudflare Pages" / "Edit"`), template.HTMLEscapeString(`"Account" / "Workers Scripts" / "Edit"`))
	expectNotContains(t, en, `"Profile" → "API Tokens"`, "person icon", "Custom token")
}
