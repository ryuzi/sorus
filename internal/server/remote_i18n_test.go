package server

import (
	"bytes"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/publish"
)

// 公開サーバーの接続の入力（URL・トークン・招待コード）の誤りは、辞書の文言を画面の表示言語で出す。英語の画面に日本語の
// 文を混ぜない。Error() は既定の日本語のまま（ログ・コマンド向け）で、入れ子の誤り（招待コードの中の URL）も同じ言語にそろえる。
func TestRemoteConnectionErrorsInEnglish(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		key  string
	}{
		{"url format", mustErr(normalizeRemoteURL("ftp://example.com")), "remote_url_format"},
		{"url extras", mustErr(normalizeRemoteURL("https://u:p@example.com")), "remote_url_extra_parts"},
		{"plain http", mustErr(normalizeRemoteURL("http://example.com")), "remote_url_http_local_only"},
		{"token format", func() error { _, err := parseRemoteToken("not-a-token", time.Time{}); return err }(), "remote_token_format"},
		{"invite code", func() error { _, err := DecodeInviteCode("garbage"); return err }(), "remote_invite_code_invalid"},
	} {
		want := i18n.Translate("en", tc.key)
		if tc.key == "remote_invite_code_invalid" {
			want = i18n.Translate("en", tc.key, InviteCodePrefix)
		}
		if got := errorText("en", tc.err); got != want {
			t.Errorf("%s: errorText(en) = %q, want %q", tc.name, got, want)
		}
		if tc.err.Error() == errorText("en", tc.err) {
			t.Errorf("%s: Error() = %q, want the default (Japanese) text", tc.name, tc.err.Error())
		}
	}
	if !errors.Is(mustInviteErr("garbage"), ErrInvalidInviteCode) {
		t.Error("DecodeInviteCode(garbage) is not ErrInvalidInviteCode")
	}
	nested := (InviteCode{V: inviteCodeVersion, URL: "ftp://example.com", Token: "x"}).validate()
	if got, want := errorText("en", nested), i18n.Translate("en", "remote_invite_code_bad_url", i18n.Translate("en", "remote_url_format")); got != want {
		t.Errorf("nested invite URL error = %q, want %q", got, want)
	}

	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	adm.useEnglish()
	saved := adm.postForm("/admin/settings/remote", url.Values{"remote_url": {"ftp://example.com"}})
	expectContains(t, saved.Body, template.HTMLEscapeString(i18n.Translate("en", "remote_url_format")))
	expectNotContains(t, saved.Body, i18n.Translate("ja", "remote_url_format"))

	joined := adm.postForm("/admin/settings/remote/join", url.Values{"invite_code": {"garbage"}})
	expectContains(t, joined.Body, template.HTMLEscapeString(i18n.Translate("en", "remote_invite_code_invalid", InviteCodePrefix)))

	var res remoteTestResult
	expectStatus(t, adm.postJSON("/admin/remote/test", url.Values{"remote_url": {"https://example.com"}, "remote_token": {"bad"}}, &res), http.StatusOK)
	if res.Message != i18n.Translate("en", "remote_token_format") {
		t.Errorf("remote test message = %q, want the English token format error", res.Message)
	}
}

// 公開サーバーへ送る画像の検査（表示言語を知らない深い処理）の誤りも、要求の表示言語の文言で返す（httpErrorHandler）。
func TestRemoteImageLimitErrorInEnglish(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("yamada", auth.RoleWriter)
	if err := os.MkdirAll(env.local.uploadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("ab", 16)
	big := bytes.Repeat([]byte{0}, maxRemoteImageBytes/2+1)
	for _, v := range remoteImageVariants[:3] {
		if err := os.WriteFile(filepath.Join(env.local.uploadDir, hash+"-"+v+".webp"), big, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	id := seedArticle(t, env.local.db, article.Article{Title: "Big photos", Slug: "big-photos",
		ContentMarkdown: "![x](/uploads/" + hash + "-1200.webp)", AuthorID: studentA.ID})
	w := env.local.loggedIn(studentA)
	w.useEnglish()
	res := w.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil)
	expectStatus(t, res, http.StatusRequestEntityTooLarge)
	expectContains(t, res.Body, i18n.Translate("en", "remote_images_too_many", maxSyncImages, maxRemoteImageBytes>>20))
	if strings.ContainsFunc(res.Body, isJapaneseRune) {
		t.Errorf("English response contains Japanese: %s", res.Body)
	}
}

// 反映・接続テストの失敗の説明（describePublishError）は辞書の文言で、英語では日本語を混ぜない。
func TestDescribePublishErrorEnglish(t *testing.T) {
	t.Parallel()
	for _, err := range []error{
		publish.ErrGitHubFileTooLarge, publish.ErrFileTooLarge, publish.ErrTooManyFiles, publish.ErrAuth,
		publish.ErrFTPNoEncryption, publish.ErrUnsafeRoot, &publish.NetlifyError{Status: http.StatusTooManyRequests},
		&publish.CloudflareError{Message: "Project not found"}, errors.New("something else"),
	} {
		en, ja := describePublishError("en", err), describePublishError("ja", err)
		if en == ja || strings.ContainsFunc(en, isJapaneseRune) {
			t.Errorf("describePublishError(en, %v) = %q (ja %q)", err, en, ja)
		}
	}
	if got := describePublishError("en", &publish.CloudflareError{Message: "Project not found"}); !strings.Contains(got, `"Project not found"`) {
		t.Errorf("Cloudflare message not embedded: %q", got)
	}
}

// 公開サーバーの設定画面の「できること」は、接続テスト（remote_sync.js）と同じ辞書の文言で出す（英語で Push と書かない）。
func TestRemoteSettingsPermissionsUseCatalogInEnglish(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "admin", auth.RoleAdmin)
	adm := e.local.loggedIn(admin)
	adm.useEnglish()
	body := adm.get("/admin/settings/remote").Body
	for _, key := range []string{"js_perm_submit_draft", "js_perm_fetch_pending", "js_perm_publish_article", "js_perm_sync_settings"} {
		expectContains(t, body, template.HTMLEscapeString(i18n.Translate("en", key)))
	}
	expectNotContains(t, body, "Push site settings")
}

func mustErr(_, _ string, err error) error { return err }

func mustInviteErr(raw string) error {
	_, err := DecodeInviteCode(raw)
	return err
}

func isJapaneseRune(r rune) bool {
	return (r >= 0x3040 && r <= 0x30ff) || (r >= 0x4e00 && r <= 0x9fff) || (r >= 0x3000 && r <= 0x303f) || (r >= 0xff01 && r <= 0xff60)
}
