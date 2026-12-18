package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/i18n"
)

// 「ほかのサイトやアプリで使う」（公開先の2つの画面の下部。partials/headless_settings.html）。SORUS の記事を、ほかのサイトや
// アプリ（Next.js・Astro などで作った表示用のサイト）から使うための設定と、その仕組み。
//
//   - 記事データの URL: 公開先とこの PC の /api-data/site.json（headless_api.go）。
//   - 公開したら知らせる URL（settingDeployHookURL）: 読者に見える内容が変わったら、ほかのサイトを作り直してもらうために POST で
//     知らせる（sendDeployHook）。静的サイトへの反映では、変わったファイルを送り終えたあとに PC から1回（runReflectWithCDN）。
//     公開サーバー（この sorus が読者にサイトを見せている）では、公開・更新・取り下げ・予約時刻の到来・サイト構成の変更のあとに、
//     少し待ってまとめてから1回（scheduleSiteChangedHook）。PC はこの URL を「公開サーバーへ反映する」（sync_settings）で
//     公開サーバーに送り、参加したとき（fetch_settings）に受け取る。秘密の値として扱い、保存したあとは画面に出さない。
//     どの公開サーバーの URL か（settingDeployHookRemote）も覚え、その公開サーバーにだけ送る（remoteDeployHook。ほかの公開サーバーに
//     参加し直しても、前の公開サーバーの秘密の URL を送らない）。
//   - 読者が見るサイト（settingExternalSiteURL。外部表示モード）: 入れると、SORUS は HTML のページ・フィード・サイトマップ・
//     llms.txt・検索用インデックス・PWA のファイルを出さず、記事データ（/api-data/*）とファイル（uploads・attachments・
//     og-image）だけを出す（静的な書き出しは export.go、ライブの配信は server.go の readerSite）。公開サーバーにも送る。
//   - 確認に使うページ（settingExternalPreviewURL）: 記事の編集画面の「公開デザインで確認」で、この PC の下書きの JSON
//     （PreviewTokenPath/<token>.json）を ?sorus_preview= に付けて開くページ（handleDesignPreviewOpen）。デスクトップモードだけで
//     使い、公開サーバーには送らない。
//
// 欄がすべて空なら、いままでどおりに動く。

const (
	// settingDeployHookURL は「公開したら知らせる URL」（https の URL）。
	settingDeployHookURL = "deploy_hook_url"
	// settingDeployHookRemote は「公開したら知らせる URL」を入れた・受け取ったときに接続していた公開サーバーの URL（remoteConfig.URL。
	// 接続していなければ空）。この URL を公開サーバーへ送るのは、同じ公開サーバーに反映するときだけ（remoteDeployHook）。
	settingDeployHookRemote = "deploy_hook_remote"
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

// errHeadlessURL・errDeployHookHTTPS・errDeployHookPrivate は URL の欄の誤り。
var (
	errHeadlessURL       = errors.New("invalid url")
	errDeployHookHTTPS   = errors.New("deploy hook must use https")
	errDeployHookPrivate = errors.New("deploy hook points to a non-public address")
)

// normalizeDeployHookURL は「公開したら知らせる URL」を確かめて返す。https で、ホストがあり、ID・パスワードとフラグメントが
// 無い URL だけを許す。この PC・社内を指す名前（localhost・私有の IP アドレスなど）は保存の時点で断る（名前の解決のあとの
// 確認は送るたびに sendDeployHook が行う）。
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

// remoteDeployHook は公開サーバー remoteURL（remoteConfig.URL）へ送ってよい「公開したら知らせる URL」を返す。ok は送ってよいか
// （URL がその公開サーバーのものか。settingDeployHookRemote）。ほかの公開サーバー・静的サイトのために入れた URL は送らず
// （公開サーバーの値もそのまま残す）、その公開サーバーに接続して入れ直すまで待つ。
func (s *Server) remoteDeployHook(remoteURL string) (hook string, ok bool) {
	if remoteURL == "" || s.getSetting(settingDeployHookRemote, "") != remoteURL {
		return "", false
	}
	return s.getSetting(settingDeployHookURL, ""), true
}

// externalSiteURL は「読者が見るサイト」の URL を返す（未設定なら空）。
func (s *Server) externalSiteURL() string { return s.getSetting(settingExternalSiteURL, "") }

// externalSite は外部表示モード（「読者が見るサイト」を設定している）か。
func (s *Server) externalSite() bool { return s.externalSiteURL() != "" }

// --- 画面 ---

// headlessView は「ほかのサイトやアプリで使う」（partials/headless_settings.html）に渡すデータ。publish.html と
// settings_remote.html のデータ（publishPageData・remoteSettingsData）が Headless として持つ。知らせる URL そのものは入れない。
type headlessView struct {
	// Return は保存のあとに戻る画面（headlessReturnStatic か headlessReturnRemote。フォームの return で送る）。
	Return string
	// SiteDataURL は公開先の記事データの URL（公開サイトの URL が分からない・この PC の中なら空）。LocalDataURL はこの PC の
	// 記事データの URL（デスクトップモードだけ）。
	SiteDataURL  string
	LocalDataURL string
	// HookSaved は「公開したら知らせる URL」を保存してあるか。公開サーバーの画面では、つないでいる公開サーバーの URL を保存して
	// あるか（remoteDeployHook。ほかの公開サーバーのために入れた URL は送らないため、保存していないものとして見せる）。
	HookSaved bool
	// ExternalSiteURL・PreviewURL は「読者が見るサイト」「確認に使うページ」の欄の値。ExternalSaved は「読者が見るサイト」を
	// 保存してあるか（空から入れて保存するときだけ確かめる）。
	ExternalSiteURL string
	PreviewURL      string
	ExternalSaved   bool
	// Preview は「確認に使うページ」を出すか（デスクトップモードだけ。下書きの JSON はこの PC でしか開けない）。
	Preview bool
	// Open は折りたたみを開いて表示するか（保存したあと・保存に失敗したとき）。Errors はその誤り（表示言語の文）。
	Open   bool
	Errors []string
}

const (
	headlessReturnStatic = "static"
	headlessReturnRemote = "remote"
)

// headlessViewFor は画面 ret（headlessReturnStatic・headlessReturnRemote）の「ほかのサイトやアプリで使う」のデータを作る。
func (s *Server) headlessViewFor(c echo.Context, ret string) *headlessView {
	v := &headlessView{
		Return:          ret,
		HookSaved:       s.getSetting(settingDeployHookURL, "") != "",
		ExternalSiteURL: s.externalSiteURL(),
		PreviewURL:      s.getSetting(settingExternalPreviewURL, ""),
		Preview:         s.cfg.Desktop,
		// 保存したあとは開いたまま見せ、保存した内容をその場で確かめられるようにする。
		Open: c.QueryParam("flash") == "headless_saved",
	}
	v.ExternalSaved = v.ExternalSiteURL != ""
	if ret == headlessReturnRemote {
		hook, ok := s.remoteDeployHook(s.loadRemoteConfig().URL)
		v.HookSaved = ok && hook != ""
	}
	site := s.getBaseURL()
	if ret == headlessReturnRemote && !publicSiteOrigin(site) {
		// 公開サイトの URL が無ければ、つないでいる公開サーバー（記事データを出しているサーバー）の URL を使う。
		if u, err := url.Parse(s.loadRemoteConfig().URL); err == nil {
			site = (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
		}
	}
	if publicSiteOrigin(site) {
		v.SiteDataURL = strings.TrimRight(site, "/") + headlessDataPrefix + "/site.json"
	}
	if s.cfg.Desktop {
		if origin, err := desktopPreviewOrigin(c.Scheme(), c.Request().Host); err == nil {
			v.LocalDataURL = origin + headlessDataPrefix + "/site.json"
		}
	}
	return v
}

// publicSiteOrigin は site が読者の開ける公開サイトの URL（http・https で、この PC の中ではない）か。
func publicSiteOrigin(site string) bool {
	u, err := url.Parse(strings.TrimSpace(site))
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && !isLoopbackHost(u.Hostname())
}

// handleHeadlessSave は「ほかのサイトやアプリで使う」を保存する（POST /admin/publish/headless。return=static|remote で
// 戻る画面を決める）。知らせる URL の欄が空なら保存済みの値を残し、clear_deploy_hook で消す。知らせる URL を入れた・消したときは、
// いま接続している公開サーバー（settingDeployHookRemote）の URL として覚える。入力に誤りがあれば何も保存せず、
// 折りたたみを開いて誤りを出したその画面を表示し直す（知らせる URL は表示しない）。公開サーバーに接続していれば、公開サーバーへ
// 送る設定（知らせる URL・読者が見るサイト）が変わったときに基本設定を未反映として記録する（「公開サーバーへ反映する」で送る）。
func (s *Server) handleHeadlessSave(c echo.Context) error {
	ret := headlessReturnStatic
	if c.FormValue("return") == headlessReturnRemote {
		ret = headlessReturnRemote
	}
	in := struct{ hook, site, preview string }{
		hook:    strings.TrimSpace(c.FormValue("deploy_hook_url")),
		site:    strings.TrimSpace(c.FormValue("external_site_url")),
		preview: strings.TrimSpace(c.FormValue("external_preview_url")),
	}
	var errs []string
	hook, hookRemote := s.getSetting(settingDeployHookURL, ""), s.getSetting(settingDeployHookRemote, "")
	if in.hook != "" || c.FormValue("clear_deploy_hook") != "" {
		hook, hookRemote = "", ""
		if cfg := s.loadRemoteConfig(); cfg.connected() {
			hookRemote = cfg.URL
		}
	}
	if in.hook != "" {
		u, err := normalizeDeployHookURL(in.hook)
		if err != nil {
			errs = append(errs, localizedMessage(c, deployHookErrorKey(err)))
		}
		hook = u
	}
	site := ""
	if in.site != "" {
		u, err := normalizeSiteURL(in.site)
		if err != nil || len(in.site) > maxHeadlessURLLength {
			errs = append(errs, localizedMessage(c, "headless_err_site_url"))
		}
		site = u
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
		v := s.headlessViewFor(c, ret)
		v.ExternalSiteURL, v.PreviewURL, v.Open, v.Errors = in.site, in.preview, true, errs
		return s.renderHeadlessError(c, ret, v)
	}
	before := [3]string{s.getSetting(settingDeployHookURL, ""), s.getSetting(settingDeployHookRemote, ""), s.externalSiteURL()}
	tx, err := s.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for key, value := range map[string]string{settingDeployHookURL: hook, settingDeployHookRemote: hookRemote,
		settingExternalSiteURL: site, settingExternalPreviewURL: preview} {
		if err := upsertSetting(tx, key, value); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if before != [3]string{hook, hookRemote, site} {
		s.markRemoteDirty(c, remoteDirtyGeneral)
	}
	if ret == headlessReturnRemote {
		return c.Redirect(http.StatusSeeOther, "/admin/settings/remote?flash=headless_saved#headless")
	}
	return c.Redirect(http.StatusSeeOther, s.publishPageURL("headless_saved")+"#headless")
}

// renderHeadlessError は保存に失敗した「ほかのサイトやアプリで使う」v を、画面 ret のまま表示し直す。
func (s *Server) renderHeadlessError(c echo.Context, ret string, v *headlessView) error {
	msg := localizedMessage(c, "publish_err_check_input")
	if ret == headlessReturnRemote {
		d := s.remoteSettingsData(c, s.loadRemoteConfig())
		d.Headless = v
		return s.renderError(c, http.StatusUnprocessableEntity, "settings_remote", pageTitle(c, "settings_nav_publish"), msg, d)
	}
	d := s.publishPageData(c, s.loadPublishConfig())
	d.Headless = v
	return s.renderError(c, http.StatusUnprocessableEntity, "publish", pageTitle(c, "settings_nav_publish"), msg, d)
}

// handleDeployHookTest は「試しに送る」。欄に入れた URL（空なら保存済みの URL）へ、試しの知らせを1回送り、結果を表示言語の
// 1行で返す（常に 200）。保存はしない。
func (s *Server) handleDeployHookTest(c echo.Context) error {
	lang := string(language(c))
	raw := strings.TrimSpace(c.FormValue("deploy_hook_url"))
	if raw == "" {
		raw = s.getSetting(settingDeployHookURL, "")
	}
	if raw == "" {
		return c.JSON(http.StatusOK, publishTestResult{Message: i18n.Translate(lang, "headless_hook_test_empty")})
	}
	ctx, cancel := context.WithTimeout(c.Request().Context(), deployHookAttemptTimeout+5*time.Second)
	defer cancel()
	res := s.deployHook.send(ctx, raw, deployHookEventTest, 1)
	if res.OK {
		return c.JSON(http.StatusOK, publishTestResult{OK: true, Message: i18n.Translate(lang, "headless_hook_test_ok")})
	}
	return c.JSON(http.StatusOK, publishTestResult{Message: res.message(lang)})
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

// deployHookResult は1回の知らせの結果。
type deployHookResult struct {
	OK bool
	// Status は最後の応答の HTTP ステータス（応答が無ければ 0）。
	Status int
	// Reason は失敗の理由（辞書のキー。成功なら空）。
	Reason string
	// retry は送り直せば届くかもしれない失敗か（つながらない・時間切れ・相手の一時的な失敗）。
	retry bool
}

// message は結果 r を言語 lang の1行にする。失敗なら、理由と次の1手（URL を確かめる）を添える。
func (r deployHookResult) message(lang string) string {
	if r.OK {
		return i18n.Translate(lang, "headless_hook_sent")
	}
	reason := i18n.Translate(lang, r.Reason)
	if r.Reason == "headless_hook_reason_status" {
		reason = i18n.Translate(lang, r.Reason, r.Status)
	}
	return i18n.Translate(lang, "headless_hook_failed", reason)
}

// send は rawURL へ event の知らせを POST で送る。https の URL だけに、名前を解決したアドレスがインターネットに公開されて
// いるときだけ接続し（publicDialer。この PC・社内のサービスへ送らない）、転送（3xx）は追わない。つながらない・時間切れ・
// 相手の一時的な失敗（408・429・5xx）なら、待ってから attempts 回まで送り直す。
func (d deployHookConfig) send(ctx context.Context, rawURL, event string, attempts int) deployHookResult {
	target, err := normalizeDeployHookURL(rawURL)
	switch {
	case errors.Is(err, errDeployHookHTTPS):
		return deployHookResult{Reason: "headless_hook_reason_https"}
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

// notifyAfterReflect は静的サイトへの反映で、変わったファイルを送り終えたあとに呼ぶ。「公開したら知らせる URL」があれば
// 1回知らせ、結果を反映の結果 out に1行で入れる（届けば Details、届かなければ理由と次の1手を Warnings。どちらも Notify にも）。
// 反映の結果はほかの文と同じく日本語で保存する（runReflectWithCDN）。
func (s *Server) notifyAfterReflect(ctx context.Context, st *publishState, out *publishOutcome) {
	hook := s.getSetting(settingDeployHookURL, "")
	if hook == "" {
		return
	}
	st.setPhase(publishPhaseNotify)
	res := s.deployHook.send(ctx, hook, deployHookEventUpdated, deployHookAttempts)
	line := res.message(string(i18n.JA))
	out.Notify = &publishNotify{OK: res.OK, Message: line}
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
