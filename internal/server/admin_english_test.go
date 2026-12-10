package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
)

// 管理画面を英語で表示したときに、Go から返す部分（更新のお知らせ・自動バックアップの状態）や
// エラーの文言に日本語が残らないことを確かめるテスト。

// japaneseIn は s に含まれる日本語（ひらがな・カタカナ・漢字・全角記号）を返す。無ければ空。
func japaneseIn(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Han, r) ||
			(r >= 0x3000 && r <= 0x303f) || (r >= 0xff01 && r <= 0xff60) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func expectNoJapanese(t *testing.T, what, body string) {
	t.Helper()
	if ja := japaneseIn(body); ja != "" {
		t.Errorf("%s contains Japanese %q:\n%s", what, ja, body)
	}
}

func TestUpdateBannerFollowsDisplayLanguage(t *testing.T) {
	withRunningVersion(t, "v1.0.0")
	env, _ := newDesktopEnv(t)
	c := env.completeSetup()
	if err := env.server.putSetting(updateLatestSetting, "v1.1.0"); err != nil {
		t.Fatal(err)
	}
	expectContains(t, c.get(updateBannerPath).Body, "新しいバージョン（v1.1.0）があります", "「SORUS を終了」", "ターミナルを開き",
		`data-copied-label="コピーしました"`, ">コピー</button>", ">閉じる</button>")

	c.useEnglish()
	banner := c.get(updateBannerPath).Body
	expectContains(t, banner, "A new version (v1.1.0) is available", "Quit SORUS", "then open Terminal,",
		`data-copied-label="Copied"`, ">Copy</button>", ">Close</button>")
	expectNoJapanese(t, "English update banner", banner)
}

func TestUpdateBannerUsesPowerShellOnWindows(t *testing.T) {
	t.Parallel()
	d := newUpdateBannerData("en", "v2.0.0", "windows")
	if !strings.Contains(d.Body, "open PowerShell,") {
		t.Errorf("windows body = %q", d.Body)
	}
	if d := newUpdateBannerData("ja", "v2.0.0", "windows"); !strings.Contains(d.Body, "PowerShellを開き") {
		t.Errorf("windows JA body = %q", d.Body)
	}
}

func TestBackupStatusFollowsDisplayLanguage(t *testing.T) {
	t.Parallel()
	env, _ := newDesktopEnv(t)
	c := env.completeSetup()
	c.useEnglish()

	// 保存先が未設定。
	status := c.get(backupStatusPath).Body
	expectContains(t, status, "Automatic backup", "No backup folder has been chosen yet", "Choose a backup folder")
	expectNoJapanese(t, "English backup status (no folder)", status)

	// 保存先の入力の誤り（相対パス）。
	res := c.postForm(autoBackupPath, url.Values{"folder": {"backups"}})
	expectStatus(t, res, http.StatusUnprocessableEntity)
	expectContains(t, res.Body, "Enter the full folder location")

	// 最後のバックアップが失敗（辞書のキーで保存した理由を、表示言語で出す）。
	folder := filepath.Join(t.TempDir(), "backups")
	at := time.Date(2026, 11, 3, 9, 30, 0, 0, time.Local)
	saveStatus := func(st autoBackupStatus) {
		t.Helper()
		raw, _ := json.Marshal(st)
		if err := env.server.putSetting(autoBackupFolderSetting, folder); err != nil {
			t.Fatal(err)
		}
		if err := env.server.putSetting(autoBackupLastSetting, string(raw)); err != nil {
			t.Fatal(err)
		}
	}
	saveStatus(autoBackupStatus{At: at.UTC(), OK: false, Message: "backup_auto_err_not_found"})
	failed := c.get(backupStatusPath).Body
	expectContains(t, failed, `data-backup-result="failed"`, "The backup at Nov 3, 2026 09:30 failed",
		"The backup folder was not found", "Folder: "+folder, "Backup settings")
	expectNoJapanese(t, "English backup status (failed)", failed)
	page := c.get(backupPagePath).Body
	expectContains(t, page, "The backup at Nov 3, 2026 09:30 failed", "The backup folder was not found")

	// 成功したが古いバックアップを消せなかった（下段の1行の表示）。
	saveStatus(autoBackupStatus{At: at.UTC(), OK: true, File: "sorus_backup_x.zip", Warning: "backup_auto_prune_warning"})
	compact := c.get(backupStatusPath + "?compact=1").Body
	expectContains(t, compact, "data-backup-compact", "Last backup: <span class=\"tabular-nums\">Nov 3, 2026 09:30</span></p>",
		"Could not remove old backups")
	expectNotContains(t, compact, "(succeeded)")
	expectNoJapanese(t, "English backup status (compact)", compact)

	// 通知（?flash=）も表示言語で出す。
	expectContains(t, c.get(backupPagePath+"?flash=backup_auto_off").Body, "Automatic backup turned off")

	// 日本語では従来どおりの文言と日時の形。
	c.useJapanese()
	ja := c.get(backupStatusPath + "?compact=1").Body
	expectContains(t, ja, "最後のバックアップ: <span class=\"tabular-nums\">2026年11月3日 09:30</span></p>",
		"古いバックアップを消せませんでした")
	expectNotContains(t, ja, "うまくいきました")
	expectContains(t, c.get(backupPagePath+"?flash=backup_auto_off").Body, "自動バックアップをやめました")
}

// useJapanese は管理画面の表示言語を日本語にする。
func (c *client) useJapanese() {
	c.t.Helper()
	expectStatus(c.t, c.get("/admin/set-lang?lang=ja&return=/admin"), http.StatusSeeOther)
}

func TestAutoBackupStatusKeepsLegacyMessages(t *testing.T) {
	t.Parallel()
	st := autoBackupStatus{Message: "保存先に書き込めませんでした", Warning: "古い警告"}
	if got := st.MessageFor("en"); got != st.Message {
		t.Errorf("legacy message = %q", got)
	}
	if got := st.WarningFor("en"); got != st.Warning {
		t.Errorf("legacy warning = %q", got)
	}
	st = autoBackupStatus{Message: autoBackupFailureKey(nil)}
	if got := st.MessageFor("ja"); !strings.Contains(got, "sorus.log") || japaneseIn(got) == "" {
		t.Errorf("JA generic message = %q", got)
	}
	if got := st.MessageFor("en"); !strings.Contains(got, "sorus.log") || japaneseIn(got) != "" {
		t.Errorf("EN generic message = %q", got)
	}
}

func TestGeneralSettingsErrorsFollowDisplayLanguage(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	c := env.loggedIn(admin)
	c.useEnglish()
	for _, tc := range []struct {
		field, value, want string
	}{
		{"site_name", strings.Repeat("a", 101), "The site name must be 100 characters or fewer"},
		{"base_url", "example.jp", "Enter the public site URL in the form https://example.jp"},
		{"analytics_dashboard_url", "javascript:alert(1)", "Enter a detailed analytics URL that starts with https://"},
	} {
		form := generalSettingsForm()
		form.Set(tc.field, tc.value)
		res := c.postForm("/admin/settings/general", form)
		expectStatus(t, res, http.StatusUnprocessableEntity)
		expectContains(t, res.Body, tc.want)
	}
}

func TestSettingsHubCardsAreTranslated(t *testing.T) {
	t.Parallel()
	for _, role := range []auth.Role{auth.RoleAdmin, auth.RoleEditor, auth.RoleWriter} {
		u := &auth.User{Role: role}
		for _, lang := range []string{"ja", "en"} {
			d := settingsHubFor(u, true, true, lang)
			for _, card := range append(d.Cards, d.Advanced...) {
				if card.Label == "" || card.Desc == "" {
					t.Errorf("%s/%s: card %s has an empty label or description: %+v", role, lang, card.ID, card)
				}
				if lang == "en" && japaneseIn(card.Label+card.Desc) != "" {
					t.Errorf("%s/en: card %s is not translated: %+v", role, card.ID, card)
				}
			}
		}
	}
	if got := translateOr("en", "hub_import_desc"); strings.Contains(got, "moving away from WordPress") || !strings.Contains(got, "WordPress") {
		t.Errorf("hub_import_desc (en) = %q, want a description for any external service", got)
	}
	if got := translateOr("en", "no_such_key"); got != "" {
		t.Errorf("unknown key = %q, want empty", got)
	}
}

// 多言語対応が OFF のときは、記事一覧に言語のバッジ（JA・EN）と「+ EN」を出さない。
func TestArticleRowsHideLanguageBadgesWhenMultilingualOff(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{BaseURL: testBaseURL}, func(db *sqlx.DB) {
		seedBilingualPairInto(t, db)
		seedArticle(t, db, article.Article{ID: "ja-only", Title: "翻訳のない記事", Slug: "ja-only", ContentMarkdown: "本文",
			Status: article.StatusDraft, Lang: "ja"})
	})
	adm := env.loggedIn(admin)
	badges := []string{`source_article_id=ja-only`, `font-semibold text-neutral-700">JA</span>`, ">+ EN</a>"}

	saveMultilingual(t, adm, true)
	expectContains(t, adm.get("/admin/articles").Body, badges...)

	saveMultilingual(t, adm, false)
	list := adm.get("/admin/articles").Body
	expectContains(t, list, `data-article-id="ja-only"`, "翻訳のない記事")
	expectNotContains(t, list, badges...)
}

// postFormInLanguage は「はじめに」など Cookie に表示言語を持たない画面へ、Accept-Language を付けてフォームを送る
// （初めて開いたブラウザは、ブラウザの言語設定だけで表示言語が決まる）。
func (c *client) postFormInLanguage(path, acceptLanguage string, form url.Values) *response {
	c.t.Helper()
	form = cloneValues(form)
	form.Set(CSRFFormField, c.csrfToken())
	req, err := http.NewRequest(http.MethodPost, c.env.srv.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "text/html")
	if acceptLanguage != "" {
		req.Header.Set("Accept-Language", acceptLanguage)
	}
	return c.do(req)
}

// 「はじめに」の入力の誤りは、ブラウザの言語が英語なら英語だけで返す（日本語を混ぜない）。日本語・言語の指定なしは日本語。
func TestSetupValidationErrorsFollowAcceptLanguage(t *testing.T) {
	t.Parallel()
	const en = "en-US,en;q=0.9"
	long := func(n int) string { return strings.Repeat("a", n) }
	for _, tc := range []struct {
		name string
		form url.Values
		ja   []string
		en   []string
	}{
		{"empty form", url.Values{},
			[]string{"表示名（あなたの名前）を入力してください", "ユーザー名は半角の英字・数字と「-」「_」を使って、3〜32文字にしてください",
				"パスワードは8文字以上にしてください", "サイト名を入力してください"},
			[]string{"Enter a display name (your name).", "The username must be 3 to 32 characters, using only letters, numbers",
				"The password must be at least 8 characters.", "Enter a site name."}},
		{"too long", url.Values{"display_name": {long(51)}, "username": {"hanako"}, "password": {long(73)}, "password_confirm": {long(73)}, "site_name": {long(101)}},
			[]string{"表示名は50文字以内にしてください", "パスワードが長すぎます。半角72文字以内にしてください", "サイト名は100文字以内にしてください"},
			[]string{"The display name must be 50 characters or fewer.", "The password is too long. Use 72 characters or fewer.",
				"The site name must be 100 characters or fewer."}},
		{"password mismatch", url.Values{"display_name": {"Hanako"}, "username": {"hanako"}, "password": {"password123"}, "password_confirm": {"password124"}, "site_name": {"My site"}},
			[]string{"確認のために入力したパスワードが一致しません"},
			[]string{"The password and the confirmation do not match."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, _ := newDesktopEnv(t)
			c := env.newClient()
			c.setupCSRF()

			res := c.postFormInLanguage(SetupPath, en, tc.form)
			expectStatus(t, res, http.StatusUnprocessableEntity)
			expectContains(t, res.Body, tc.en...)
			expectNoJapanese(t, "English setup validation errors", res.Body)

			for _, acceptLanguage := range []string{"", "ja,en;q=0.5"} {
				res = c.postFormInLanguage(SetupPath, acceptLanguage, tc.form)
				expectStatus(t, res, http.StatusUnprocessableEntity)
				expectContains(t, res.Body, tc.ja...)
			}
		})
	}
}

// 「バックアップから始める」を断る理由も、表示言語で返す。
func TestSetupRestoreRefusalFollowsAcceptLanguage(t *testing.T) {
	t.Parallel()
	env, _ := newDesktopEnv(t)
	c := env.completeSetup()
	res := c.request(http.MethodPost, setupRestorePath, nil, map[string]string{"Accept-Language": "en"})
	expectStatus(t, res, http.StatusForbidden)
	expectContains(t, res.Body, "Setup is already complete, so you cannot restore from here.")
	expectNoJapanese(t, "English setup restore refusal", res.Body)

	res = c.request(http.MethodPost, setupRestorePath, nil, nil)
	expectStatus(t, res, http.StatusForbidden)
	expectContains(t, res.Body, "はじめの設定はすでに済んでいるため、ここからは復元できません")
}

// 公開先の入力の誤り・接続テストの結果・公開先の名前は、表示言語で返す。
func TestPublishFormErrorsFollowDisplayLanguage(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	c := env.loggedIn(admin)
	c.useEnglish()

	for _, tc := range []struct {
		form url.Values
		want []string
	}{
		{url.Values{"kind": {"server"}}, []string{"Choose how to connect (SFTP or FTP).", "Enter the host name (for example: sv1234.example.jp).",
			"Enter the username.", "Enter the password.", "Enter the upload folder (for example: /public_html)."}},
		{url.Values{"kind": {"cloudflare"}}, []string{"Paste the account ID shown on the Cloudflare dashboard"}},
		{url.Values{"kind": {"cloudflare"}, "cf_account_id": {strings.Repeat("a", 32)}, "cf_project": {"my-site"}}, []string{"Paste the API token."}},
		{url.Values{"kind": {"github"}}, []string{"Enter the GitHub username or organization name."}},
		{url.Values{"kind": {"github"}, "github_owner": {"me"}, "github_repository": {"site"}}, []string{"Enter the GitHub Personal Access Token."}},
		{url.Values{"kind": {"netlify"}}, []string{"Enter the Netlify Site ID."}},
		{url.Values{"kind": {"netlify"}, "netlify_site_id": {"site-123"}}, []string{"Enter the Netlify Personal Access Token."}},
		{url.Values{"kind": {"s3"}}, []string{"Enter the endpoint URL in the form https://example.com."}},
		{url.Values{"kind": {"folder"}}, []string{"Enter the full location of the folder to write to"}},
		{url.Values{"kind": {"nothing"}}, []string{"Choose a publishing destination."}},
		{url.Values{"kind": {"folder"}, "folder_path": {t.TempDir()}, "folder_site_url": {"example.jp"}},
			[]string{"Enter the public site URL in the form https://example.jp."}},
		{url.Values{"kind": {"folder"}, "folder_path": {t.TempDir()}, "cdn_purge_enabled": {"1"}, "cdn_cf_zone_id": {"zone id!"}, "cdn_cf_api_token": {"token"}},
			[]string{"Enter the Cloudflare Zone ID using letters, digits and hyphens."}},
	} {
		res := c.postForm("/admin/publish", tc.form)
		expectStatus(t, res, http.StatusUnprocessableEntity)
		expectContains(t, res.Body, append(tc.want, "Check your input.")...)
		// ログイン中のユーザーの表示名（テストの利用者名）は入力された名前なので、検査の対象にしない。
		expectNoJapanese(t, "English publish form errors for "+tc.form.Get("kind"), strings.ReplaceAll(res.Body, admin.DisplayName, ""))
	}

	// 接続テスト: 入力の誤りは英語の文をつなげて返し、公開サイトのURLの誤りは接続テストでは無視する。
	test := func(form url.Values) publishTestResult {
		t.Helper()
		res := c.postForm("/admin/publish/test", form)
		expectStatus(t, res, http.StatusOK)
		expectNoJapanese(t, "English publish connection test", res.Body)
		var got publishTestResult
		if err := json.Unmarshal([]byte(res.Body), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := test(url.Values{"kind": {"server"}}); got.OK || !strings.Contains(got.Message, "Enter the host name (for example: sv1234.example.jp). Enter the username.") {
		t.Errorf("invalid input result = %+v", got)
	}
	dir := t.TempDir()
	if got := test(url.Values{"kind": {"folder"}, "folder_path": {dir}, "folder_site_url": {"example.jp"}}); !got.OK || got.Message != "Connected. SORUS can write to the upload folder." {
		t.Errorf("folder result = %+v", got)
	}
	if got := test(url.Values{"kind": {"folder"}, "cdn_cf_zone_id": {"zone"}}); got.OK || !strings.Contains(got.Message, "Enter the full location of the folder") {
		t.Errorf("folder without path = %+v", got)
	}

	// 日本語では従来の文言のまま（接続テストの入力の誤りは「。」でつなぐ）。
	c.useJapanese()
	if got := test2(t, c, url.Values{"kind": {"server"}}); got.OK || !strings.Contains(got.Message, "ホスト名を入力してください（例: sv1234.example.jp）。ユーザー名を入力してください。") {
		t.Errorf("ja invalid input result = %+v", got)
	}
	res := c.postForm("/admin/publish", url.Values{"kind": {"nothing"}})
	expectStatus(t, res, http.StatusUnprocessableEntity)
	expectContains(t, res.Body, "公開先を選んでください", "入力を確かめてください")
}

// test2 は日本語表示のまま接続テストを呼び、結果を返す。
func test2(t *testing.T, c *client, form url.Values) publishTestResult {
	t.Helper()
	res := c.postForm("/admin/publish/test", form)
	expectStatus(t, res, http.StatusOK)
	var got publishTestResult
	if err := json.Unmarshal([]byte(res.Body), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestPublishLabelsFollowDisplayLanguage(t *testing.T) {
	t.Parallel()
	cfg := publishConfig{
		Server:            publishServerConfig{Protocol: "sftp", Host: "sv1.example.jp", Root: "/public_html"},
		Cloudflare:        publishCloudflareConfig{Project: "my-site"},
		CloudflareWorkers: publishCloudflareWorkersConfig{Script: "my-worker"},
		GitHub:            publishGitHubConfig{Owner: "me", Repository: "site"},
		Netlify:           publishNetlifyConfig{SiteID: "site-123"},
		S3:                publishS3Config{Bucket: "bucket"},
		Folder:            publishFolderConfig{Path: "/tmp/site"},
	}
	for kind, want := range map[string][2]string{
		publishKindServer:            {"レンタルサーバー（SFTP: sv1.example.jp の /public_html）", "Rental server (SFTP: /public_html on sv1.example.jp)"},
		publishKindCloudflare:        {"Cloudflare Pages（my-site）", "Cloudflare Pages (my-site)"},
		publishKindCloudflareWorkers: {"Cloudflare Workers（my-worker）", "Cloudflare Workers (my-worker)"},
		publishKindGitHub:            {"GitHub Pages（me/site）", "GitHub Pages (me/site)"},
		publishKindNetlify:           {"Netlify（site-123）", "Netlify (site-123)"},
		publishKindS3:                {"S3 互換ストレージ（bucket）", "S3-compatible storage (bucket)"},
		publishKindFolder:            {"フォルダ（/tmp/site）", "Folder (/tmp/site)"},
	} {
		cfg.Kind = kind
		if got := cfg.labelIn("ja"); got != want[0] {
			t.Errorf("%s ja label = %q, want %q", kind, got, want[0])
		}
		if got := cfg.labelIn("en"); got != want[1] {
			t.Errorf("%s en label = %q, want %q", kind, got, want[1])
		}
	}
}

// 公開サーバーの招待まわりの言葉（ロール・期限・状態・案内）は、辞書から表示言語で返す。
func TestRemoteInviteWordsFollowDisplayLanguage(t *testing.T) {
	t.Parallel()
	if got := i18n.Translate("ja", "invite_join_hint"); got != InviteJoinHint {
		t.Errorf("invite_join_hint (ja) = %q, want InviteJoinHint %q", got, InviteJoinHint)
	}
	now := time.Date(2026, 11, 3, 9, 0, 0, 0, jst)
	issued, expires, revoked := now.AddDate(0, 0, -10), now.AddDate(0, 0, 20), now.AddDate(0, 0, -1)
	for _, role := range []auth.Role{auth.RoleWriter, auth.RoleEditor, auth.RoleAdmin} {
		w := roleWordsFor(role, "en")
		if w.Label == "" || w.Description == "" || japaneseIn(w.Label+w.Description) != "" {
			t.Errorf("%s en role words = %+v", role, w)
		}
		if w := roleWordsFor(role, "ja"); w.Label == "" || japaneseIn(w.Label) == "" {
			t.Errorf("%s ja role words = %+v", role, w)
		}
	}
	for lang, want := range map[string][]string{
		"ja": {"2026年11月23日まで（あと20日）", "期限切れ（2026年10月24日まで）", "今日の 10:00 まで"},
		"en": {"Until 2026-11-23 (20 days left)", "Expired (was valid until 2026-10-24)", "Until 10:00 today"},
	} {
		got := []string{expiryTextFor(expires, now, lang), expiryTextFor(now.AddDate(0, 0, -10), now, lang), expiryTextFor(now.Add(time.Hour), now, lang)}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s expiry %d = %q, want %q", lang, i, got[i], want[i])
			}
		}
	}
	rec := func(via string, revokedAt *time.Time, exp time.Time) SyncTokenRecord {
		return SyncTokenRecord{JTI: "j", Subject: "Hanako", Role: auth.RoleEditor, IssuedAt: issued, ExpiresAt: exp, RevokedAt: revokedAt, IssuedVia: via}
	}
	for _, tc := range []struct {
		r          SyncTokenRecord
		ja, en     string
		jaBy, enBy string
	}{
		{rec(TokenIssuedViaCLI, nil, expires), "使えます", "Active", "サーバーで発行", "Issued on the server"},
		{rec(TokenIssuedViaAPI, nil, now.Add(-time.Hour)), "期限切れ", "Expired", "", ""},
		{rec("", &revoked, expires), "取り消し済み（2026年11月2日）", "Revoked (2026-11-02)", "不明（使われたときに記録）", "Unknown (recorded when used)"},
	} {
		ja, en := newRemoteTokenItemFor(tc.r, now, "ja"), newRemoteTokenItemFor(tc.r, now, "en")
		if ja.StatusLabel != tc.ja || en.StatusLabel != tc.en || ja.IssuedBy != tc.jaBy || en.IssuedBy != tc.enBy {
			t.Errorf("token item ja=%+v en=%+v", ja, en)
		}
		expectNoJapanese(t, "English token item", en.StatusLabel+en.IssuedBy+en.RoleLabel+en.IssuedAt+en.ExpiresAt)
	}
}

// 同期 API の失敗の文言は、要求の Accept-Language の言語で返す（指定なしは日本語）。
func TestSyncProposalErrorsFollowAcceptLanguage(t *testing.T) {
	t.Parallel()
	newContext := func(acceptLanguage string) echo.Context {
		req := httptest.NewRequest(http.MethodPost, "/api/sync", nil)
		if acceptLanguage != "" {
			req.Header.Set("Accept-Language", acceptLanguage)
		}
		return echo.New().NewContext(req, httptest.NewRecorder())
	}
	message := func(err error) (string, any) {
		t.Helper()
		var he *echo.HTTPError
		if !errors.As(err, &he) {
			t.Fatalf("not an HTTP error: %v", err)
		}
		m := he.Message.(map[string]any)
		return m["message"].(string), m["code"]
	}
	msg, code := message(syncNoProposal(newContext("en")))
	if code != "proposal_gone" || msg != "This article has no proposed changes waiting for review." {
		t.Errorf("en gone = %q (%v)", msg, code)
	}
	msg, code = message(syncProposalReplaced(newContext("en-US,en;q=0.9")))
	expectNoJapanese(t, "English proposal replaced message", msg)
	if code != "proposal_replaced" || !strings.Contains(msg, "replaced by a newer proposal") {
		t.Errorf("en replaced = %q (%v)", msg, code)
	}
	if msg, _ = message(syncNoProposal(newContext(""))); msg != "この記事に確認待ちの変更案はありません" {
		t.Errorf("ja gone = %q", msg)
	}
}
