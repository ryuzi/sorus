package server

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"sorus/internal/mcp"
)

const publishHealthSetting = "publish_health_status"

func (s *Server) mcpCheckPublishHealth(ctx context.Context) mcp.PublishHealthResult {
	return mapPublishHealthResult(s.checkPublishHealth(ctx))
}

func mapPublishHealthResult(status publishHealthStatus) mcp.PublishHealthResult {
	checked := status.CheckedAt
	if checked.IsZero() {
		checked = time.Now()
	}
	issues := []string{}
	if status.Message != "" && status.State != "ok" {
		issues = append(issues, status.Message)
	}
	for _, key := range status.AdditionalMessageKeys {
		if strings.Contains(key, "sitemap") {
			issues = append(issues, "サイトマップを確認できませんでした。")
		} else {
			issues = append(issues, key)
		}
	}
	sitemapFound := status.State != "error" && !strings.Contains(status.Message, "サイトマップ")
	for _, key := range status.AdditionalMessageKeys {
		if strings.Contains(key, "sitemap") {
			sitemapFound = false
		}
	}
	tlsDays := 0
	if !status.TLSExpiresAt.IsZero() {
		tlsDays = int(time.Until(status.TLSExpiresAt).Hours() / 24)
	}
	return mcp.PublishHealthResult{Healthy: status.State == "ok", StatusCode: status.HTTPStatus,
		ResponseTimeMS: status.LatencyMS, TLSDaysRemaining: tlsDays, SitemapFound: sitemapFound,
		Issues: issues, CheckedAt: checked.UTC()}
}

type publishHealthStatus struct {
	State                 string    `json:"state"`
	CheckedAt             time.Time `json:"checked_at"`
	CheckedText           string    `json:"checked_text"`
	HTTPStatus            int       `json:"http_status,omitempty"`
	LatencyMS             int64     `json:"latency_ms,omitempty"`
	Message               string    `json:"message"`
	MessageKey            string    `json:"message_key"`
	AdditionalMessageKeys []string  `json:"additional_message_keys,omitempty"`
	TLSExpiresAt          time.Time `json:"tls_expires_at,omitempty"`
	TLSExpiresText        string    `json:"tls_expires_text,omitempty"`
}

func (s *Server) loadPublishHealth() *publishHealthStatus {
	raw := s.getSetting(publishHealthSetting, "")
	if raw == "" {
		return nil
	}
	var status publishHealthStatus
	if json.Unmarshal([]byte(raw), &status) != nil {
		return nil
	}
	return &status
}

// checkPublishHealth は公開サイトを確かめて結果を保存する。外部表示モード（externalSite）では静的な書き出しに HTML のページも
// サイトマップも無いため、トップページの代わりに記事データ（/api-data/site.json）を確かめる（runPublishDataHealthCheck）。
func (s *Server) checkPublishHealth(ctx context.Context) publishHealthStatus {
	base := strings.TrimSpace(s.getSetting("base_url", s.getBaseURL()))
	check := runPublishHealthCheck
	if s.externalSite() {
		check = runPublishDataHealthCheck
	}
	status := check(ctx, base, nil, s.publishHealthDialer)
	if errors.Is(ctx.Err(), context.Canceled) {
		// 止めた（StopBackground・Shutdown）・要求が切れたため確かめられなかった結果は保存せず、前の結果を残す。
		return status
	}
	status.CheckedAt = time.Now()
	status.CheckedText = status.CheckedAt.In(jst).Format("2006/01/02 15:04")
	b, err := json.Marshal(status)
	if err == nil {
		if err := upsertSetting(s.db, publishHealthSetting, string(b)); err != nil {
			s.echo.Logger.Warnf("publish health: save result: %v", err)
		}
	}
	return status
}

// runAutoPublishHealth は反映に成功したあとに、公開サイトを自動で確かめる。StopBackground・Shutdown は、確認の終わりを
// 待つ前に取り消す（healthCtx）。止めたあとは始めない。
func (s *Server) runAutoPublishHealth() {
	s.bgMu.Lock()
	if s.shutDown || s.bgStopped {
		s.bgMu.Unlock()
		return
	}
	parent := s.healthCtx
	s.publishHealthWG.Add(1)
	s.bgMu.Unlock()
	defer s.publishHealthWG.Done()
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	s.checkPublishHealth(ctx)
}

// runPublishHealthCheck は公開サイト base を確かめる。client が nil なら、dialer で公開されたアドレスにだけ接続する。
func runPublishHealthCheck(ctx context.Context, base string, client *http.Client, dialer publicDialer) publishHealthStatus {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	u, client, result, ok := publishHealthTarget(ctx, base, client, dialer)
	if !ok {
		return result
	}
	page, ok := requestHealthPage(ctx, client, u.String(), 0, &result)
	if !ok {
		return result
	}
	defer page.Close()
	if page.StatusCode == http.StatusNotFound {
		result.Message = "トップページが見つかりません。公開フォルダの場所や、index.html への振り分け設定を確認してください。"
		result.MessageKey = "publish_health_not_found"
		return result
	}
	if !healthStatusOK(page, &result) {
		return result
	}
	if !strings.Contains(strings.ToLower(page.ContentType), "text/html") {
		result.Message = "公開サイトのトップページが HTML を返していません。公開先のルートフォルダを確認してください。"
		result.MessageKey = "publish_health_not_html"
		return result
	}
	if !healthTLSExpiring(page, &result) {
		result.State = "ok"
		result.Message = "トップページは正常に表示されています。"
		result.MessageKey = "publish_health_ok"
	}
	page.Close()
	page, err := requestHealthURL(ctx, client, strings.TrimRight(u.String(), "/")+"/sitemap.xml", 0)
	if err != nil || page.StatusCode < 200 || page.StatusCode >= 300 {
		if page != nil {
			page.Close()
		}
		if result.State == "ok" {
			result.State = "warning"
		}
		result.Message += " サイトマップを確認できませんでした。公開先に sitemap.xml があるか確認してください。"
		if result.MessageKey == "publish_health_tls_expiring" {
			result.AdditionalMessageKeys = append(result.AdditionalMessageKeys, "publish_health_sitemap_warning")
		} else {
			result.MessageKey = "publish_health_sitemap_warning"
		}
	} else {
		page.Close()
	}
	return result
}

// maxHealthDataBytes は記事データ（/api-data/site.json）を確かめるときに読む大きさの上限。超えたら JSON として読めない。
const maxHealthDataBytes = 8 << 20

// runPublishDataHealthCheck は外部表示モードの公開サイト base を確かめる。HTML のページとサイトマップは書き出さないため、
// 記事データ（/api-data/site.json）が届き、Headless 向けの公開データの JSON（schema が headlessSchema）であることを確かめる。
// client が nil なら、dialer で公開されたアドレスにだけ接続する。
func runPublishDataHealthCheck(ctx context.Context, base string, client *http.Client, dialer publicDialer) publishHealthStatus {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	u, client, result, ok := publishHealthTarget(ctx, base, client, dialer)
	if !ok {
		return result
	}
	page, ok := requestHealthPage(ctx, client, strings.TrimRight(u.String(), "/")+headlessDataPrefix+"/site.json", maxHealthDataBytes, &result)
	if !ok {
		return result
	}
	defer page.Close()
	if page.StatusCode == http.StatusNotFound {
		result.Message = "記事データ（/api-data/site.json）が見つかりません。サイトに反映し直すか、公開先のルートフォルダを確認してください。"
		result.MessageKey = "publish_health_data_not_found"
		return result
	}
	if !healthStatusOK(page, &result) {
		return result
	}
	var data struct {
		Schema *int `json:"schema"`
	}
	if !strings.Contains(strings.ToLower(page.ContentType), "json") || json.Unmarshal(page.Body, &data) != nil ||
		data.Schema == nil || *data.Schema != headlessSchema {
		result.Message = "記事データ（/api-data/site.json）が JSON を返していません。公開先のルートフォルダと振り分けの設定を確認してください。"
		result.MessageKey = "publish_health_data_not_json"
		return result
	}
	if !healthTLSExpiring(page, &result) {
		result.State = "ok"
		result.Message = "記事データ（/api-data/site.json）は正常に配信されています。"
		result.MessageKey = "publish_health_data_ok"
	}
	return result
}

// publishHealthTarget は公開サイト base を確かめる URL と接続を返す。base が使えない・公開されたアドレスでないなら、ok=false と
// その結果を返す。client が nil なら、dialer で公開されたアドレスにだけ接続する接続を作る。
func publishHealthTarget(ctx context.Context, base string, client *http.Client, dialer publicDialer) (*url.URL, *http.Client, publishHealthStatus, bool) {
	result := publishHealthStatus{State: "error"}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		result.Message = "公開サイトの URL を設定してください。"
		result.MessageKey = "publish_health_unconfigured"
		return nil, nil, result, false
	}
	if client == nil {
		if _, err := dialer.resolve(ctx, u.Hostname()); errors.Is(err, errNonPublicTarget) {
			result.Message = "公開サイトの URL は、インターネットから見られるアドレスを設定してください。"
			result.MessageKey = "publish_health_private_target"
			return nil, nil, result, false
		} else if err != nil {
			result.Message = describeHealthError(err)
			result.MessageKey = healthErrorKey(err)
			return nil, nil, result, false
		}
		// 接続のたびに名前を1回だけ解決し、公開されたアドレスにだけ接続する（DNS リバインディングを防ぐ）。
		dialer.timeout = 10 * time.Second
		transport := &http.Transport{Proxy: nil, DisableKeepAlives: true, DialContext: dialer.DialContext}
		client = &http.Client{Timeout: 10 * time.Second, Transport: transport, CheckRedirect: healthCheckRedirect}
	}
	return u, client, result, true
}

// requestHealthPage は確かめる最初の URL raw を取得し、応答の時間・HTTP ステータス・証明書の期限を result に入れる。届かなければ
// ok=false で、理由を result に入れる。keep は本文を読んで残す大きさ（requestHealthURL）。
func requestHealthPage(ctx context.Context, client *http.Client, raw string, keep int64, result *publishHealthStatus) (*publishHealthResponse, bool) {
	started := time.Now()
	page, err := requestHealthURL(ctx, client, raw, keep)
	result.LatencyMS = time.Since(started).Milliseconds()
	if err != nil {
		result.Message = describeHealthError(err)
		result.MessageKey = healthErrorKey(err)
		return nil, false
	}
	result.HTTPStatus = page.StatusCode
	if page.TLS != nil && len(page.TLS.PeerCertificates) > 0 {
		result.TLSExpiresAt = page.TLS.PeerCertificates[0].NotAfter
		result.TLSExpiresText = result.TLSExpiresAt.In(jst).Format("2006/01/02")
	}
	return page, true
}

// healthStatusOK は応答 page が 2xx か返す（404 は呼び出し側が先に確かめる）。そうでなければ理由を result に入れる。
func healthStatusOK(page *publishHealthResponse, result *publishHealthStatus) bool {
	switch {
	case page.StatusCode == http.StatusForbidden:
		result.Message = "公開サイトがアクセスを拒否しています。公開設定やバケットポリシー、Webサーバーのアクセス制限を確認してください。"
		result.MessageKey = "publish_health_forbidden"
		return false
	case page.StatusCode < 200 || page.StatusCode >= 300:
		result.Message = fmt.Sprintf("公開サイトが HTTP %d を返しました。公開先の設定を確認してください。", page.StatusCode)
		result.MessageKey = "publish_health_http_error"
		return false
	}
	return true
}

// healthTLSExpiring は SSL 証明書の期限が30日以内なら、注意の結果を result に入れて true を返す。
func healthTLSExpiring(page *publishHealthResponse, result *publishHealthStatus) bool {
	if page.TLS == nil || len(page.TLS.PeerCertificates) == 0 || time.Until(page.TLS.PeerCertificates[0].NotAfter) >= 30*24*time.Hour {
		return false
	}
	result.State = "warning"
	result.Message = "サイトは表示できますが、SSL 証明書の期限が30日以内です。公開先で証明書を更新してください。"
	result.MessageKey = "publish_health_tls_expiring"
	return true
}

func healthCheckRedirect(_ *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("redirect limit exceeded")
	}
	return nil
}

type publishHealthResponse struct {
	StatusCode  int
	ContentType string
	TLS         *tls.ConnectionState
	// Body は本文の先頭 keep バイト（requestHealthURL）。keep が 0 なら空。
	Body  []byte
	Close func()
}

// requestHealthURL は raw を GET する。keep が正なら本文をその大きさまで Body に読み、0 なら先頭を読み捨てる。
func requestHealthURL(ctx context.Context, client *http.Client, raw string, keep int64) (*publishHealthResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "sorus-publish-health/1.0")
	resp, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	var body []byte
	if keep > 0 {
		body, _ = io.ReadAll(io.LimitReader(resp.Body, keep))
	} else {
		_, _ = io.CopyN(io.Discard, resp.Body, 64<<10)
	}
	tlsState := resp.TLS
	return &publishHealthResponse{StatusCode: resp.StatusCode, ContentType: resp.Header.Get("Content-Type"), TLS: tlsState, Body: body,
		Close: func() { _ = resp.Body.Close() }}, nil
}

func waitPublishHealth(ctx context.Context, wg *sync.WaitGroup) error {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func healthErrorKey(err error) string {
	var netErr net.Error
	switch {
	case errors.As(err, &netErr) && netErr.Timeout():
		return "publish_health_timeout"
	case strings.Contains(strings.ToLower(err.Error()), "certificate"), strings.Contains(strings.ToLower(err.Error()), "tls"):
		return "publish_health_tls_error"
	case strings.Contains(strings.ToLower(err.Error()), "no such host"), strings.Contains(strings.ToLower(err.Error()), "lookup"), strings.Contains(strings.ToLower(err.Error()), "no addresses"):
		return "publish_health_dns_error"
	default:
		return "publish_health_connect_error"
	}
}

func describeHealthError(err error) string {
	var netErr net.Error
	switch {
	case errors.As(err, &netErr) && netErr.Timeout():
		return "公開サイトへの応答が10秒以内にありませんでした。公開先の稼働状況を確認してください。"
	case strings.Contains(strings.ToLower(err.Error()), "certificate"), strings.Contains(strings.ToLower(err.Error()), "tls"):
		return "SSL 証明書を確認できません。ドメインの SSL 設定と証明書の期限を確認してください。"
	case strings.Contains(strings.ToLower(err.Error()), "no such host"), strings.Contains(strings.ToLower(err.Error()), "lookup"), strings.Contains(strings.ToLower(err.Error()), "no addresses"):
		return "ドメインが見つかりません。ドメインの取得状況と DNS 設定を確認してください。"
	default:
		return "公開サイトに接続できません。ドメインの DNS 設定と公開先の稼働状況を確認してください。"
	}
}
