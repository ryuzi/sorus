package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/i18n"
)

// 「ほかのサイトやアプリで使う」（publish_headless.html）。SORUS の記事を、ほかのサイトや
// アプリ（Next.js・Astro などで作った表示用のサイト）から使うための設定と、その仕組み。
//
//   - 記事データの URL: 公開先とこの PC の /api-data/site.json（headless_api.go）。
//   - 公開したら知らせる URL（settingDeployHookURL）: 読者に見える内容が変わったら、ほかのサイトを作り直してもらうために POST で
//     知らせる（deployHookConfig.send）。静的サイトへの反映では、読者に見える内容が変わった反映のあとに PC から1回（runReflectWithCDN）。
//     公開サーバー（この sorus が読者にサイトを見せている）では、公開・更新・取り下げ・予約時刻の到来・サイト構成の変更のあとに、
//     少し待ってまとめてから1回（scheduleSiteChangedHook）。PC はほかの基本設定と同じく「公開サーバーへ反映する」（sync_settings）で
//     公開サーバーに送り、参加したとき（fetch_settings。管理者のトークンだけ）に受け取る。秘密の値として扱い、保存したあとは画面に
//     出さない。
//   - 読者が見るサイト（settingExternalSiteURL。外部表示モード）: 入れると、SORUS は HTML のページ・フィード・サイトマップ・
//     llms.txt・検索用インデックス・PWA のファイルを出さず、記事データ（/api-data/*）とファイル（uploads・attachments・
//     og-image）だけを出す（静的な書き出しは export.go、ライブの配信は server.go の readerSite）。公開サーバーにも送る。
//     SORUS 自身が読者に見せる URL（公開サイトの URL・公開サーバー）は、読者向けのページが消えるため入れられない。
//   - 確認に使うページ（settingExternalPreviewURL）: 記事の編集画面の「公開デザインで確認」で、この PC の下書きの JSON
//     （PreviewTokenPath/<token>.json）を ?sorus_preview= に付けて開くページ（handleDesignPreviewOpen）。デスクトップモードだけで
//     使い、公開サーバーには送らない。
//
// 欄がすべて空なら、いままでどおりに動く。

const (
	// settingDeployHookURL は「公開したら知らせる URL」（https の URL）。
	settingDeployHookURL = "deploy_hook_url"
	// settingExternalSiteURL は「読者が見るサイト」の URL。入っていれば外部表示モード。
	settingExternalSiteURL = "external_site_url"
	// settingExternalPreviewURL は「確認に使うページ」の URL。
	settingExternalPreviewURL = "external_preview_url"

	// previewQueryParam は「確認に使うページ」に下書きの JSON の URL を渡すクエリの名前。
	previewQueryParam = "sorus_preview"

	// maxHeadlessURLLength は3つの URL の欄に入れられる長さ。
	maxHeadlessURLLength = 2048

	// deployHookEventUpdated は読者に見える内容が変わったときの知らせ、deployHookEventTest は「試しに送る」の知らせ。
	deployHookEventUpdated = "site_updated"
	deployHookEventTest    = "test"
	// deployHookAttempts は1回の知らせで送る回数の上限（つながらない・相手が一時的に失敗したときに送り直す）。
	deployHookAttempts = 3
	// deployHookAttemptTimeout は1回の送信の制限時間。
	deployHookAttemptTimeout = 10 * time.Second
	// deployHookRetryWait は送り直す前に待つ時間（送り直すたびに倍にする）。
	deployHookRetryWait = 2 * time.Second
)

func init() {
	registerFlash("headless_saved")
}

// errHeadlessURL・errExternalSiteIsPublic・errDeployHookHTTPS・errDeployHookPrivate は URL の欄の誤り。
var (
	errHeadlessURL          = errors.New("invalid url")
	errExternalSiteIsPublic = errors.New("external site is the public site itself")
	errDeployHookHTTPS      = errors.New("deploy hook must use https")
	errDeployHookPrivate    = errors.New("deploy hook points to a non-public address")
)

// normalizeDeployHookURL は「公開したら知らせる URL」を確かめて返す。https で、ホストがあり、ID・パスワードとフラグメントが
// 無い URL だけを許す。この PC・社内を指す名前（localhost・私有の IP アドレスなど）は保存の時点で断る（名前の解決のあとの
// 確認は送るたびに deployHookConfig.send が行う）。
func normalizeDeployHookURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || len(raw) > maxHeadlessURLLength || hasControl(raw) || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return "", errHeadlessURL
	}
	if u.Scheme != "https" {
		return "", errDeployHookHTTPS
	}
	host := u.Hostname()
	if isLoopbackHost(host) || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return "", errDeployHookPrivate
	}
	if ip := net.ParseIP(host); ip != nil && !publicIP(ip) {
		return "", errDeployHookPrivate
	}
	return raw, nil
}

// deployHookErrorKey は normalizeDeployHookURL の誤り err を利用者に伝える文の辞書のキーにする。
func deployHookErrorKey(err error) string {
	switch {
	case errors.Is(err, errDeployHookHTTPS):
		return "headless_err_hook_https"
	case errors.Is(err, errDeployHookPrivate):
		return "headless_err_hook_private"
	}
	return "headless_err_hook_url"
}

// normalizeExternalSiteURL は「読者が見るサイト」を確かめて返す。公開サイトの URL と同じ形（http・https で、ID・パスワード・
// クエリ・フラグメントが無い。normalizeSiteURL）で、長さは maxHeadlessURLLength まで。SORUS 自身が読者に見せる URL publicURLs と
// 同じものは断る（errExternalSiteIsPublic）。
func normalizeExternalSiteURL(raw string, publicURLs ...string) (string, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) > maxHeadlessURLLength || hasControl(raw) {
		return "", errHeadlessURL
	}
	site, err := normalizeSiteURL(raw)
	if err != nil {
		return "", err
	}
	for _, public := range publicURLs {
		if sameSiteURL(site, public) {
			return "", errExternalSiteIsPublic
		}
	}
	return site, nil
}

// sameSiteURL は a と b が同じサイトを指すか。http と https、ホストの大文字小文字と先頭の www.、末尾の /、スキームの
// 既定のポートの違いは区別しない。ほかのポート、パス（大文字小文字も）、www. 以外のサブドメインが違えば別のサイト。
// http・https の URL でないもの（空を含む）は、何とも同じにしない。
func sameSiteURL(a, b string) bool {
	key := func(raw string) string {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return ""
		}
		host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
		if port := u.Port(); port != "" && !(u.Scheme == "http" && port == "80") && !(u.Scheme == "https" && port == "443") {
			host = net.JoinHostPort(host, port)
		}
		return host + strings.TrimRight(u.Path, "/")
	}
	k := key(a)
	return k != "" && k == key(b)
}

// isReaderSite は urls のどれかが、保存済みの「読者が見るサイト」と同じサイトか。公開サイトの URL・公開先を変える操作は、
// これが true なら断る（SORUS のページが停止し、読者向けのページが消えるため）。
func (s *Server) isReaderSite(urls ...string) bool {
	external := s.externalSiteURL()
	return slices.ContainsFunc(urls, func(u string) bool { return sameSiteURL(external, u) })
}

// readerSiteMessage は isReaderSite で断るときの文を lang で返す。
func (s *Server) readerSiteMessage(lang string) string {
	return i18n.Translate(lang, "public_url_err_reader_site", s.externalSiteURL())
}

// checkExternalSiteURL は「読者が見るサイト」の入力 raw を確かめて返す。PC の保存と公開サーバーの sync_settings が同じこの関数を
// 使う。publicURL は保存後の公開サイトの URL。いま要求を受けている場所と、接続先の公開サーバーも読者に見せる URL として扱う。
func (s *Server) checkExternalSiteURL(c echo.Context, raw, publicURL string) (string, error) {
	return normalizeExternalSiteURL(raw, publicURL, s.requestOrigin(c), s.loadRemoteConfig().URL)
}

// externalSiteErrorKey は checkExternalSiteURL の誤り err を利用者に伝える文の辞書のキーにする。
func externalSiteErrorKey(err error) string {
	if errors.Is(err, errExternalSiteIsPublic) {
		return "headless_err_site_url_public"
	}
	return "headless_err_site_url"
}

// normalizePreviewPageURL は「確認に使うページ」を確かめて返す。この PC で動かしている表示用のサイト（http://localhost:3000 など）
// も使うため、http と https のどちらも許す。クエリは残し、ID・パスワードとフラグメントは断る。
func normalizePreviewPageURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || len(raw) > maxHeadlessURLLength || hasControl(raw) || (u.Scheme != "http" && u.Scheme != "https") ||
		u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return "", errHeadlessURL
	}
	return raw, nil
}

// previewPageTarget は「確認に使うページ」page に、下書きの JSON の URL jsonURL を ?sorus_preview= で付けた URL を返す。
func previewPageTarget(page, jsonURL string) (string, error) {
	u, err := url.Parse(page)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set(previewQueryParam, jsonURL)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// externalSiteURL は「読者が見るサイト」の URL を返す（未設定なら空）。
func (s *Server) externalSiteURL() string { return s.getSetting(settingExternalSiteURL, "") }

// externalSite は外部表示モード（「読者が見るサイト」を設定している）か。
func (s *Server) externalSite() bool { return s.externalSiteURL() != "" }

// --- 画面 ---

// headlessView は「ほかのサイトやアプリで使う」の表示用データ。通知先 URL の値は含めない。
type headlessView struct {
	BackURL      string
	SiteDataURL  string
	LocalDataURL string
	HookSaved    bool
	// ExternalSaved は保存済みの状態。ExternalSiteURL と PreviewURL は入力エラー時に入力値を残す。
	ExternalSaved   bool
	ExternalSiteURL string
	PreviewURL      string
	// Preview はデスクトップモードで確認に使うページを設定できるかを表す。
	Preview bool
	Errors  []string
	// Opened はフォームの opened（openedValues。「読者が見るサイト」だけ）。
	Opened string
	// Waiting は、いまの設定と内容がまだ読者に届いていないときの状態の言葉（辞書のキー）。届いていれば空。
	Waiting string
}

const headlessSettingsURL = "/admin/publish/headless"

func (s *Server) handleHeadlessSettingsPage(c echo.Context) error {
	s.refreshSiteSettings(c.Request().Context())
	return s.render(c, http.StatusOK, "publish_headless", pageTitle(c, "headless_title"), s.headlessViewFor(c))
}

func (s *Server) headlessViewFor(c echo.Context) headlessView {
	v := headlessView{
		BackURL:         "/admin/publish",
		HookSaved:       s.getSetting(settingDeployHookURL, "") != "",
		ExternalSiteURL: s.externalSiteURL(),
		PreviewURL:      s.getSetting(settingExternalPreviewURL, ""),
		Preview:         s.cfg.Desktop,
	}
	v.ExternalSaved = v.ExternalSiteURL != ""
	v.Opened = openedValues(map[string]string{settingExternalSiteURL: v.ExternalSiteURL})
	method := s.activePublishMethod()
	if method == publishMethodRemote {
		v.BackURL = "/admin/settings/remote"
	}
	switch ctx := c.Request().Context(); method {
	case "":
		if s.cfg.Desktop {
			v.Waiting = "headless_waiting_local"
		}
	case publishMethodRemote:
		if len(s.remoteDirty(ctx)) > 0 {
			v.Waiting = "headless_waiting_remote"
		}
	case publishMethodStatic:
		changed, err := s.staticChangesPending(ctx, s.now())
		if err != nil {
			c.Logger().Warnf("publish: check for unreflected changes: %v", err)
		}
		if changed {
			v.Waiting = "headless_waiting_static"
		}
	}
	if site := s.publicSourceURL(method); site != "" {
		v.SiteDataURL = strings.TrimRight(site, "/") + headlessDataPrefix + "/site.json"
	}
	if s.cfg.Desktop {
		if origin, err := desktopPreviewOrigin(c.Scheme(), c.Request().Host); err == nil {
			v.LocalDataURL = origin + headlessDataPrefix + "/site.json"
		}
	}
	return v
}

func remoteSiteOrigin(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if !publicSiteOrigin(rawURL) {
		return ""
	}
	u, _ := url.Parse(rawURL)
	return (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
}

// publicSiteOrigin は site が読者の開ける公開サイトの URL（http・https で、この PC の中ではない）か。
func publicSiteOrigin(site string) bool {
	u, err := url.Parse(strings.TrimSpace(site))
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && !isLoopbackHost(u.Hostname())
}

// handleHeadlessSave は「ほかのサイトやアプリで使う」を保存する（POST /admin/publish/headless）。
// 通知先 URL が空なら保存済みの値を残し、clear_deploy_hook で消す。入力に誤りがあれば何も保存せず、
// 専用画面に誤りを表示する。
//
// 公開サイトの設定を変えられない PC（siteSettingsReadOnly）では「確認に使うページ」だけを保存し、公開サイトの設定が送られてきたら断る。
func (s *Server) handleHeadlessSave(c echo.Context) error {
	readOnly := s.siteSettingsReadOnly()
	if readOnly && (formHas(c, "external_site_url") || formHas(c, "deploy_hook_url") || formHas(c, "clear_deploy_hook")) {
		return errSiteSettingsReadOnly(c)
	}
	in := struct{ hook, site, preview string }{
		hook:    strings.TrimSpace(c.FormValue("deploy_hook_url")),
		site:    strings.TrimSpace(c.FormValue("external_site_url")),
		preview: strings.TrimSpace(c.FormValue("external_preview_url")),
	}
	var errs []string
	values := make(map[string]string) // 公開サーバーとそろえる項目のうち、この画面で入れたもの。
	if c.FormValue("clear_deploy_hook") != "" {
		values[settingDeployHookURL] = ""
	}
	if in.hook != "" {
		u, err := normalizeDeployHookURL(in.hook)
		if err != nil {
			errs = append(errs, localizedMessage(c, deployHookErrorKey(err)))
		}
		values[settingDeployHookURL] = u
	}
	if !readOnly {
		values[settingExternalSiteURL] = ""
	}
	if in.site != "" {
		u, err := s.checkExternalSiteURL(c, in.site, s.getSetting("base_url", s.getBaseURL()))
		if err != nil {
			errs = append(errs, localizedMessage(c, externalSiteErrorKey(err)))
		}
		values[settingExternalSiteURL] = u
	}
	// 「確認に使うページ」はデスクトップモードの画面にだけ出す。それ以外では保存済みの値を変えない。
	preview := s.getSetting(settingExternalPreviewURL, "")
	if s.cfg.Desktop {
		preview = ""
		if in.preview != "" {
			u, err := normalizePreviewPageURL(in.preview)
			if err != nil {
				errs = append(errs, localizedMessage(c, "headless_err_preview_url"))
			}
			preview = u
		}
	}
	if len(errs) > 0 {
		v := s.headlessViewFor(c)
		v.ExternalSiteURL, v.PreviewURL, v.Errors = in.site, in.preview, errs
		v.Opened = cmp.Or(c.FormValue("opened"), v.Opened)
		return s.renderError(c, http.StatusUnprocessableEntity, "publish_headless", pageTitle(c, "headless_title"),
			localizedMessage(c, "publish_err_check_input"), v)
	}
	if _, err := s.saveOpenedSettings(c.Request().Context(), c.FormValue("opened"), values, func() map[string]string {
		return map[string]string{settingDeployHookURL: s.getSetting(settingDeployHookURL, ""), settingExternalSiteURL: s.externalSiteURL()}
	}, func(tx *sqlx.Tx, _ map[string]string) error {
		return upsertSetting(tx, settingExternalPreviewURL, preview)
	}); err != nil {
		return err
	}
	return c.Redirect(http.StatusSeeOther, headlessSettingsURL+"?flash=headless_saved")
}

// handleDeployHookTest は「試しに送る」。欄に入れた URL（空なら保存済みの URL）へ、試しの知らせを1回送り、結果を表示言語の
// 1行で返す（常に 200）。保存はしない。入れた URL の形の誤りは、保存と同じ文で伝える（どちらのボタンでも言うことを揃える）。
// 入れた URL に届いたときは、まだ保存していないことと次の1手（保存）を添える。
func (s *Server) handleDeployHookTest(c echo.Context) error {
	typed := strings.TrimSpace(c.FormValue("deploy_hook_url"))
	saved := s.getSetting(settingDeployHookURL, "")
	raw := typed
	if raw == "" {
		raw = saved
	}
	if raw == "" {
		return c.JSON(http.StatusOK, publishTestResult{Message: localizedMessage(c, "headless_hook_test_empty")})
	}
	if _, err := normalizeDeployHookURL(raw); err != nil {
		return c.JSON(http.StatusOK, publishTestResult{Message: localizedMessage(c, deployHookErrorKey(err))})
	}
	ctx, cancel := context.WithTimeout(c.Request().Context(), deployHookAttemptTimeout+5*time.Second)
	defer cancel()
	res := s.deployHook.send(ctx, raw, deployHookEventTest, 1)
	lang := string(language(c))
	switch {
	case !res.OK:
		return c.JSON(http.StatusOK, publishTestResult{Message: i18n.Translate(lang, "headless_hook_test_failed", res.reason(lang))})
	case raw != saved:
		return c.JSON(http.StatusOK, publishTestResult{OK: true, Message: i18n.Translate(lang, "headless_hook_test_ok_unsaved")})
	}
	return c.JSON(http.StatusOK, publishTestResult{OK: true, Message: i18n.Translate(lang, "headless_hook_test_ok")})
}

// --- 知らせる ---

// deployHookConfig は「公開したら知らせる URL」へ送るときの接続（Server.deployHook）。零値で使い、試験だけが差し替える。
type deployHookConfig struct {
	// dialer はインターネットに公開されたアドレスにだけ接続する（SSRF を防ぐ。publicDialer）。
	dialer publicDialer
	// tls は TLS の設定（nil なら既定）。試験が自分の証明書を信じるために使う。
	tls *tls.Config
	// retryWait は送り直す前に待つ時間（0 なら deployHookRetryWait）。
	retryWait time.Duration
}

// deployHookPayload は知らせの本文。記事の内容・秘密は入れない。
type deployHookPayload struct {
	Source string `json:"source"`
	Event  string `json:"event"`
	SentAt string `json:"sent_at"`
}

// deployHookResult は1回の知らせの結果。静的サイトへの反映の結果（publishOutcome.Notify）にもそのまま入れ、文は表示するときに
// 表示言語で作る（Text）。
type deployHookResult struct {
	OK bool `json:"ok"`
	// Status は最後の応答の HTTP ステータス（応答が無ければ 0）。
	Status int `json:"status,omitempty"`
	// Reason は失敗の理由（辞書のキー。成功なら空）。
	Reason string `json:"reason,omitempty"`
	// retry は送り直せば届くかもしれない失敗か（つながらない・時間切れ・相手の一時的な失敗）。
	retry bool
}

// reason は失敗の理由 r.Reason を言語 lang の句にする（HTTP のステータスはその番号を入れる）。
func (r deployHookResult) reason(lang string) string {
	if r.Reason == "headless_hook_reason_status" {
		return i18n.Translate(lang, r.Reason, r.Status)
	}
	return i18n.Translate(lang, r.Reason)
}

// Text は公開したことを知らせた結果 r を言語 lang の1行にする。届かなければ、理由と次の1手（URL を確かめる）を添える。
// ダッシュボードの前回の反映（publish_panel.html の publish_last）と反映の結果の文が使う。
func (r deployHookResult) Text(lang string) string {
	if r.OK {
		return i18n.Translate(lang, "headless_hook_sent")
	}
	return i18n.Translate(lang, "headless_hook_failed", r.reason(lang))
}

// send は rawURL へ event の知らせを POST で送る。https の URL だけに、名前を解決したアドレスがインターネットに公開されて
// いるときだけ接続し（publicDialer。この PC・社内のサービスへ送らない）、転送（3xx）は追わない。つながらない・時間切れ・
// 相手の一時的な失敗（408・429・5xx）なら、待ってから attempts 回まで送り直す。
func (d deployHookConfig) send(ctx context.Context, rawURL, event string, attempts int) deployHookResult {
	// 呼び出し側は確かめ済みの URL（保存した値・「試しに送る」で確かめた値）を渡すが、送る直前にも同じ確かめ方で断る。
	target, err := normalizeDeployHookURL(rawURL)
	switch {
	case errors.Is(err, errDeployHookPrivate):
		return deployHookResult{Reason: "headless_hook_reason_private"}
	case err != nil:
		return deployHookResult{Reason: "headless_hook_reason_url"}
	}
	u, _ := url.Parse(target)
	dialer := d.dialer
	if dialer.timeout == 0 {
		dialer.timeout = deployHookAttemptTimeout
	}
	// 接続の前にも同じ確かめ方で名前を解決し、公開されていないアドレス・見つからない名前を理由を分けて伝える。
	if _, err := dialer.resolve(ctx, u.Hostname()); errors.Is(err, errNonPublicTarget) {
		return deployHookResult{Reason: "headless_hook_reason_private"}
	} else if err != nil {
		return deployHookResult{Reason: "headless_hook_reason_dns"}
	}
	client := &http.Client{
		Timeout:       deployHookAttemptTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dialer.DialContext,
			DisableKeepAlives:   true,
			ForceAttemptHTTP2:   true,
			TLSHandshakeTimeout: deployHookAttemptTimeout,
			TLSClientConfig:     d.tls,
		},
	}
	body, err := json.Marshal(deployHookPayload{Source: "sorus", Event: event, SentAt: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		return deployHookResult{Reason: "headless_hook_reason_connect"}
	}
	wait := d.retryWait
	if wait <= 0 {
		wait = deployHookRetryWait
	}
	var res deployHookResult
	for attempt := 1; ; attempt++ {
		res = postDeployHook(ctx, client, target, body)
		if res.OK || !res.retry || attempt >= attempts {
			return res
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return res
		case <-timer.C:
		}
		wait *= 2
	}
}

// postDeployHook は target へ body を1回だけ POST し、結果を返す。
func postDeployHook(ctx context.Context, client *http.Client, target string, body []byte) deployHookResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return deployHookResult{Reason: "headless_hook_reason_url"}
	}
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req.Header.Set("User-Agent", "SORUS-deploy-hook/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return deployHookFailure(err)
	}
	_, _ = io.CopyN(io.Discard, resp.Body, 64<<10)
	_ = resp.Body.Close()
	switch code := resp.StatusCode; {
	case code >= 200 && code < 300:
		return deployHookResult{OK: true, Status: code}
	case code >= 300 && code < 400:
		return deployHookResult{Status: code, Reason: "headless_hook_reason_redirect"}
	default:
		return deployHookResult{Status: code, Reason: "headless_hook_reason_status",
			retry: code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500}
	}
}

// deployHookFailure は送れなかった誤り err を結果にする。
func deployHookFailure(err error) deployHookResult {
	var ne net.Error
	var cert *tls.CertificateVerificationError
	var host x509.HostnameError
	var unknown x509.UnknownAuthorityError
	var dns *net.DNSError
	switch {
	case errors.Is(err, errNonPublicTarget):
		return deployHookResult{Reason: "headless_hook_reason_private"}
	case errors.As(err, &cert), errors.As(err, &host), errors.As(err, &unknown):
		return deployHookResult{Reason: "headless_hook_reason_tls"}
	case errors.As(err, &dns):
		return deployHookResult{Reason: "headless_hook_reason_dns", retry: dns.IsTemporary}
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return deployHookResult{Reason: "headless_hook_reason_timeout", retry: true}
	}
	return deployHookResult{Reason: "headless_hook_reason_connect", retry: true}
}

// notifyAfterReflect は静的サイトへの反映で、読者に見える内容が変わった反映のあとに呼ぶ。「公開したら知らせる URL」があれば
// 1回知らせ、結果を反映の結果 out に入れる（Notify。ダッシュボードは表示言語の1行にする）。反映の結果のほかの文と同じく、
// 日本語の1行も届けば Details、届かなければ理由と次の1手を Warnings に入れる（runReflectWithCDN）。
func (s *Server) notifyAfterReflect(ctx context.Context, st *publishState, out *publishOutcome) {
	hook := s.getSetting(settingDeployHookURL, "")
	if hook == "" {
		return
	}
	st.setPhase(publishPhaseNotify)
	res := s.deployHook.send(ctx, hook, deployHookEventUpdated, deployHookAttempts)
	line := res.Text(string(i18n.JA))
	out.Notify = &res
	if res.OK {
		out.Details = append(out.Details, line)
		return
	}
	s.echo.Logger.Warnf("publish: deploy hook not delivered (%s, HTTP %d)", res.Reason, res.Status)
	out.Warnings = append(out.Warnings, line)
}

// liveSiteServesReaders は、この sorus 自身が読者にサイト（と記事データ）を見せているか（デスクトップモードでなく、静的サイトへの
// 反映も公開サーバーへの送信もしていない。公開専用モードを含む）。
func (s *Server) liveSiteServesReaders() bool {
	return !s.cfg.Desktop && s.activePublishMethod() == ""
}

// scheduleSiteChangedHook は、この sorus が読者に見せているサイトの内容が変わったとき（公開・更新・取り下げ・予約時刻の到来・
// サイト構成の変更）に呼ぶ。「公開したら知らせる URL」があれば、publishDebounce だけ待ってまとめてから1回知らせる
// （一括同期のように続けて変わっても1回にする）。待っている間にもう一度呼ばれたら、そこから待ち直す。静的サイトへ反映している
// ときは反映のあとに知らせ（notifyAfterReflect）、デスクトップモード・公開サーバーへ送っている PC では何もしない。
func (s *Server) scheduleSiteChangedHook() {
	if !s.liveSiteServesReaders() || s.getSetting(settingDeployHookURL, "") == "" {
		return
	}
	s.hookMu.Lock()
	defer s.hookMu.Unlock()
	if s.hookTimer != nil {
		s.hookTimer.Stop()
	}
	var t reflectTimer
	t = s.afterFunc(publishDebounce, func() {
		// 鳴ったのと同時に待ち直されていたら（Stop が間に合わず、このタイマーはもう今のものではない）、知らせは新しい
		// タイマーに任せて何もしない（同じ変更を2回知らせない）。
		s.hookMu.Lock()
		if s.hookTimer != t {
			s.hookMu.Unlock()
			return
		}
		s.hookTimer = nil
		s.hookMu.Unlock()
		s.runSiteChangedHook()
	})
	s.hookTimer = t
}

// scheduleSiteChangedHookFor は記事・固定ページ id が読者に見えている（公開中で公開日時を迎えた）ときだけ、
// scheduleSiteChangedHook で知らせを待ち始める（添付資料の受け取りなど、記事に付くものが変わったとき）。
func (s *Server) scheduleSiteChangedHookFor(id string) {
	if !s.liveSiteServesReaders() || s.getSetting(settingDeployHookURL, "") == "" {
		return
	}
	a, err := s.articles.GetByID(id)
	if err != nil || !article.IsVisible(a, s.now()) {
		return
	}
	s.scheduleSiteChangedHook()
}

// runSiteChangedHook は「公開したら知らせる URL」へ1回知らせる（scheduleSiteChangedHook の待ちのあと）。公開サイトの自動の確認
// （runAutoPublishHealth）と同じく、StopBackground・Shutdown は終わりを待つ前に取り消し（healthCtx）、止めたあとは始めない。
// 結果はログに残す。
func (s *Server) runSiteChangedHook() {
	s.bgMu.Lock()
	if s.shutDown || s.bgStopped {
		s.bgMu.Unlock()
		return
	}
	parent := s.healthCtx
	s.publishHealthWG.Add(1)
	s.bgMu.Unlock()
	defer s.publishHealthWG.Done()
	hook := s.getSetting(settingDeployHookURL, "")
	if hook == "" {
		return
	}
	ctx, cancel := context.WithTimeout(parent, deployHookAttempts*(deployHookAttemptTimeout+4*deployHookRetryWait))
	defer cancel()
	if res := s.deployHook.send(ctx, hook, deployHookEventUpdated, deployHookAttempts); !res.OK {
		s.echo.Logger.Warnf("deploy hook: not delivered (%s, HTTP %d)", res.Reason, res.Status)
	}
}
