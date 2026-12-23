package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/publish"
	"sorus/internal/theme"
	"sorus/internal/video"
	"sorus/templates"
)

// 「公開先」画面。公開する人が公開先を1つ選び（レンタルサーバーの FTP・SFTP、Cloudflare Pages・Workers、フォルダに書き出すだけ）、
// 接続を試してから保存する。設定は settings テーブルに保存し、パスワード・API トークン・秘密鍵はブラウザに返さない。
// 「サイトに反映」はこの画面とダッシュボードに置き、反映は handlers_publish_run.go がバックグラウンドで行う。

const (
	// publishSettingKind は選んだ公開先の種類（publishKind*）。空なら未設定。
	publishSettingKind = "publish_kind"
	// publishSettingServer・publishSettingCloudflare・publishSettingFolder は公開先ごとの設定（JSON）。
	// 種類を切り替えても、ほかの公開先の設定は残す。
	publishSettingServer     = "publish_server"
	publishSettingCloudflare = "publish_cloudflare"
	// publishSettingCloudflareWorkers は Cloudflare Workers（Static Assets）の設定。
	publishSettingCloudflareWorkers = "publish_cloudflare_workers"
	publishSettingGitHub            = "publish_github"
	publishSettingNetlify           = "publish_netlify"
	publishSettingS3                = "publish_s3"
	publishSettingFolder            = "publish_folder"
	// publishSettingKnownHosts は SFTP の接続先（host:port）ごとに、初めて接続したときに覚えた鍵の指紋（JSON）。
	publishSettingKnownHosts = "publish_sftp_known_hosts"
	// publishSettingManifestPrefix に公開先の識別子を付けたキーに、その公開先へ最後に反映できた書き出しの
	// Manifest（JSON）を保存する。
	publishSettingManifestPrefix = "publish_manifest:"
	// publishSettingLast は最後に終わった反映の結果（JSON）。再起動しても画面に出す。
	publishSettingLast = "publish_last_result"
	// publishSettingLastSuccess は最後に成功した反映の終了時刻。次の反映が失敗しても残す。
	publishSettingLastSuccess = "publish_last_success"
	// publishSettingAutoReflect は記事を今すぐ公開したとき（「公開する」「承認して公開」）に、自動でサイトに反映するか
	// （「記事公開時に自動でサイトに反映する」）。"1" なら反映し、"0" なら「サイトに反映」を押すまで反映しない。
	// 未保存なら反映する（autoReflectOnPublish）。
	publishSettingAutoReflect = "auto_reflect_on_publish"

	publishKindServer     = "server"
	publishKindCloudflare = "cloudflare"
	// publishKindCloudflareWorkers は Cloudflare Workers の静的アセット（Static Assets）。
	publishKindCloudflareWorkers = "cloudflare_workers"
	publishKindGitHub            = "github"
	publishKindNetlify           = "netlify"
	publishKindS3                = "s3"
	publishKindFolder            = "folder"

	publishProtocolFTP  = "ftp"
	publishProtocolSFTP = "sftp"

	// publishFolderName は「フォルダに書き出すだけ」の既定のフォルダの名前。データの置き場所の隣に作る。
	publishFolderName = "site-export"
	// maxPublishSecretLength はパスワード・トークン・秘密鍵として受け付ける長さ。
	maxPublishSecretLength = 16 << 10
)

// purgeCDNCache is the standard-library Cloudflare purge implementation. Tests replace it to avoid external requests.
var purgeCDNCache = publish.PurgeCloudflare

// errPublishFolderInData は、書き出し先のフォルダがアップロード画像・添付資料の保存先の中にあること。
var errPublishFolderInData = errors.New("publish folder is inside the data folder")

func init() {
	if !slices.Contains(pageNames, "publish") {
		pageNames = append(pageNames, "publish")
	}
	// 通知の文言は辞書（internal/i18n）の同じ名前のキーから表示言語で引く（registerFlash）。
	registerFlash("publish_saved", "publish_saved_first", "publish_trusted",
		flashPublishedReflecting, flashPublishedNoTarget, flashPublishedManual,
		"settings_saved_manual", "settings_saved_reflecting", "structure_saved_manual", "structure_saved_reflecting")
}

// publishPanelTemplate はダッシュボードに読み込む「サイトに反映」の部分（templates/admin/publish_panel.html）。
var publishPanelTemplate = template.Must(template.New("publish_panel.html").Funcs(templateFuncs).
	ParseFS(templates.FS, "admin/publish_panel.html"))

// registerPublishRoutes は「公開先」画面と「サイトに反映」の API を、ログイン済み・CSRF 保護済みの /admin グループに
// 管理者専用で登録する。
func (s *Server) registerPublishRoutes(authed *echo.Group) {
	g := authed.Group("/publish", auth.RequireRole(auth.RoleAdmin))
	g.GET("", s.handlePublishPage)
	g.POST("", s.handlePublishSave)
	g.POST("/test", s.handlePublishTest)
	authed.POST("/api/publish/test-cdn-purge", s.handleCDNPurgeTest, auth.RequireRole(auth.RoleAdmin))
	authed.POST("/api/publish/health-check", s.handlePublishHealthCheck, auth.RequireRole(auth.RoleAdmin))
	g.POST("/reflect", s.handlePublishReflect)
	g.POST("/run", s.handlePublishReflect)
	g.GET("/status", s.handlePublishStatus)
	g.GET("/panel", s.handlePublishPanel)
	g.GET("/zip", s.handlePublishZip)
	g.POST("/trust-host-key", s.handlePublishTrustHostKey)
	g.POST("/replace-site", s.handlePublishReplaceSite)
	// 公開方式（公開サーバー・静的サイト）の切り替えと解除（publish_method.go）。
	g.POST("/method", s.handlePublishMethodSwitch)
	g.POST("/method/clear", s.handlePublishMethodClear)
	// 「ほかのサイトやアプリで使う」の保存と「試しに送る」（handlers_publish_hooks.go）。
	g.POST("/headless", s.handleHeadlessSave)
	g.POST("/headless/test", s.handleDeployHookTest, s.requireSiteSettings)
}

// --- 設定 ---

// publishServerConfig はレンタルサーバー（FTP・SFTP）の設定。
type publishServerConfig struct {
	Protocol   string `json:"protocol"`
	Host       string `json:"host"`
	Port       int    `json:"port,omitempty"`
	User       string `json:"user"`
	Password   string `json:"password,omitempty"`
	PrivateKey string `json:"private_key,omitempty"`
	Root       string `json:"root"`
	// AllowPlainFTP は FTP のサーバーが暗号化に対応していないときに、暗号化しないで送るか（「暗号化しないで送る」）。
	// 既定は送らない。この項目が無い保存済みの設定も送らない。
	AllowPlainFTP bool `json:"allow_plain_ftp,omitempty"`
}

// plainFTP は FTP で、暗号化しないで送ることを選んでいるか。
func (c publishServerConfig) plainFTP() bool {
	return c.Protocol == publishProtocolFTP && c.AllowPlainFTP
}

// addr は host:port（ポートが未指定なら方式の既定値）。
func (c publishServerConfig) addr() string {
	port := c.Port
	if port == 0 {
		port = 21
		if c.Protocol == publishProtocolSFTP {
			port = 22
		}
	}
	return net.JoinHostPort(c.Host, strconv.Itoa(port))
}

// publishCloudflareConfig は Cloudflare Pages の設定。
type publishCloudflareConfig struct {
	AccountID string `json:"account_id"`
	Project   string `json:"project"`
	APIToken  string `json:"api_token,omitempty"`
}

type publishS3Config struct {
	Endpoint        string `json:"endpoint"`
	Bucket          string `json:"bucket"`
	Region          string `json:"region"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key,omitempty"`
	SiteURL         string `json:"site_url,omitempty"`
}

type publishNetlifyConfig struct {
	SiteID string `json:"site_id"`
	Token  string `json:"token,omitempty"`
}

func (c publishNetlifyConfig) client() publish.NetlifyConfig {
	return publish.NetlifyConfig{SiteID: c.SiteID, Token: c.Token, API: publishNetlifyAPI}
}

var publishNetlifyAPI = publish.DefaultNetlifyAPI

func (c publishS3Config) client() publish.S3Config {
	return publish.S3Config{Endpoint: c.Endpoint, Bucket: c.Bucket, Region: c.Region, AccessKeyID: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey, SiteURL: c.SiteURL}
}

// publishCloudflareAPI は Cloudflare API の起点。試験で偽物の API に差し替える。
var publishCloudflareAPI = publish.DefaultCloudflareAPI

func (c publishCloudflareConfig) client() publish.CloudflareConfig {
	return publish.CloudflareConfig{AccountID: c.AccountID, APIToken: c.APIToken, Project: c.Project, API: publishCloudflareAPI}
}

// publishCloudflareWorkersConfig は Cloudflare Workers（Static Assets）の設定。
type publishCloudflareWorkersConfig struct {
	AccountID string `json:"account_id"`
	Script    string `json:"script"`
	APIToken  string `json:"api_token,omitempty"`
}

// client は Workers の API クライアントの設定。API の起点は Cloudflare Pages と同じ publishCloudflareAPI。
func (c publishCloudflareWorkersConfig) client() publish.CloudflareWorkersConfig {
	return publish.CloudflareWorkersConfig{AccountID: c.AccountID, APIToken: c.APIToken, Script: c.Script, API: publishCloudflareAPI}
}

// publishFolderConfig は「フォルダに書き出すだけ」の設定。
type publishFolderConfig struct {
	Path string `json:"path"`
}

// publishConfig は保存済みの公開先の設定。
type publishConfig struct {
	Kind       string
	Server     publishServerConfig
	Cloudflare publishCloudflareConfig
	// CloudflareWorkers は Cloudflare Workers（Static Assets）の設定。
	CloudflareWorkers publishCloudflareWorkersConfig
	GitHub            publishGitHubConfig
	Netlify           publishNetlifyConfig
	S3                publishS3Config
	Folder            publishFolderConfig
}

func (s *Server) loadPublishConfig() publishConfig {
	cfg := publishConfig{Kind: s.getSetting(publishSettingKind, "")}
	_ = json.Unmarshal([]byte(s.getSetting(publishSettingServer, "{}")), &cfg.Server)
	_ = json.Unmarshal([]byte(s.getSetting(publishSettingCloudflare, "{}")), &cfg.Cloudflare)
	_ = json.Unmarshal([]byte(s.getSetting(publishSettingCloudflareWorkers, "{}")), &cfg.CloudflareWorkers)
	_ = json.Unmarshal([]byte(s.getSetting(publishSettingGitHub, "{}")), &cfg.GitHub)
	_ = json.Unmarshal([]byte(s.getSetting(publishSettingNetlify, "{}")), &cfg.Netlify)
	_ = json.Unmarshal([]byte(s.getSetting(publishSettingS3, "{}")), &cfg.S3)
	_ = json.Unmarshal([]byte(s.getSetting(publishSettingFolder, "{}")), &cfg.Folder)
	return cfg
}

func (s *Server) savePublishConfig(cfg publishConfig) error {
	values := map[string]any{publishSettingServer: cfg.Server, publishSettingCloudflare: cfg.Cloudflare,
		publishSettingCloudflareWorkers: cfg.CloudflareWorkers, publishSettingGitHub: cfg.GitHub, publishSettingNetlify: cfg.Netlify,
		publishSettingS3: cfg.S3, publishSettingFolder: cfg.Folder}
	tx, err := s.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := upsertSetting(tx, publishSettingKind, cfg.Kind); err != nil {
		return err
	}
	for k, v := range values {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if err := upsertSetting(tx, k, string(b)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// settingExecer は settings を書き換える DB（*sqlx.DB）またはトランザクション（*sqlx.Tx）。
type settingExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// upsertSetting は settings の key に value を保存する。
func upsertSetting(db settingExecer, key, value string) error {
	_, err := db.Exec(upsertSettingSQL, key, value)
	return err
}

// upsertSettingIn は upsertSetting と同じことを、取り消せる ctx で q（書き込みトランザクションの接続など）に行う。
func upsertSettingIn(ctx context.Context, q sqlx.ExecerContext, key, value string) error {
	_, err := q.ExecContext(ctx, upsertSettingSQL, key, value)
	return err
}

const upsertSettingSQL = `INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
	ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`

// configured は公開先が選ばれていて、反映に必要な値がそろっているか。
func (c publishConfig) configured() bool {
	switch c.Kind {
	case publishKindServer:
		return c.Server.Host != "" && c.Server.User != "" && c.Server.Root != "" &&
			(c.Server.Password != "" || c.Server.PrivateKey != "")
	case publishKindCloudflare:
		return c.Cloudflare.client().Validate() == nil
	case publishKindCloudflareWorkers:
		return c.CloudflareWorkers.client().Validate() == nil
	case publishKindGitHub:
		return c.GitHub.client().Validate() == nil
	case publishKindNetlify:
		return c.Netlify.client().Validate() == nil
	case publishKindS3:
		return c.S3.client().Validate() == nil
	case publishKindFolder:
		return c.Folder.Path != ""
	}
	return false
}

// label は公開先を1行で表した文（例: Cloudflare Pages（my-site））。
func (c publishConfig) label() string { return c.labelIn("ja") }

// labelIn は label を表示言語 lang で返す（種類の名前の書き方は辞書の publish_label_* で言語ごとに決める）。
func (c publishConfig) labelIn(lang string) string {
	t := func(key string, args ...any) string { return i18n.Translate(lang, key, args...) }
	switch c.Kind {
	case publishKindServer:
		return t("publish_label_server", strings.ToUpper(c.Server.Protocol), c.Server.Host, c.Server.Root)
	case publishKindCloudflare:
		return t("publish_label_cloudflare", c.Cloudflare.Project)
	case publishKindCloudflareWorkers:
		return t("publish_label_cloudflare_workers", c.CloudflareWorkers.Script)
	case publishKindGitHub:
		return t("publish_label_github", c.GitHub.Owner+"/"+c.GitHub.Repository)
	case publishKindNetlify:
		return t("publish_label_netlify", c.Netlify.SiteID)
	case publishKindS3:
		return t("publish_label_s3", c.S3.Bucket)
	case publishKindFolder:
		return t("publish_label_folder", c.Folder.Path)
	}
	return ""
}

// destinationID は Manifest を分けて保存するための公開先の識別子。接続先やフォルダが変われば別の公開先として扱い、
// 前回の一覧を使わない（初めての反映と同じく、もとからあるファイルを消さない）。
func (c publishConfig) destinationID() string {
	var key string
	switch c.Kind {
	case publishKindServer:
		key = strings.Join([]string{c.Kind, c.Server.Protocol, strings.ToLower(c.Server.addr()), c.Server.User, c.Server.Root}, "\x00")
	case publishKindCloudflare:
		key = strings.Join([]string{c.Kind, c.Cloudflare.AccountID, c.Cloudflare.Project}, "\x00")
	case publishKindCloudflareWorkers:
		key = strings.Join([]string{c.Kind, c.CloudflareWorkers.AccountID, c.CloudflareWorkers.Script}, "\x00")
	case publishKindGitHub:
		key = strings.Join([]string{c.Kind, c.GitHub.Owner, c.GitHub.Repository, c.GitHub.Branch, c.GitHub.Directory}, "\x00")
	case publishKindNetlify:
		key = strings.Join([]string{c.Kind, c.Netlify.SiteID}, "\x00")
	case publishKindS3:
		key = strings.Join([]string{c.Kind, strings.TrimRight(c.S3.Endpoint, "/"), c.S3.Bucket}, "\x00")
	case publishKindFolder:
		key = strings.Join([]string{c.Kind, c.Folder.Path}, "\x00")
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16])
}

func (s *Server) loadPublishManifest(id string) (publish.Manifest, error) {
	raw := s.getSetting(publishSettingManifestPrefix+id, "")
	if raw == "" {
		return nil, nil
	}
	var m publish.Manifest
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("decode manifest: %w", err)
	}
	if m == nil {
		m = publish.Manifest{}
	}
	return m, nil
}

func (s *Server) savePublishManifest(id string, m publish.Manifest) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return upsertSetting(s.db, publishSettingManifestPrefix+id, string(b))
}

func (s *Server) saveLastOutcome(out publishOutcome) error {
	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	tx, err := s.db.Beginx()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := upsertSetting(tx, publishSettingLast, string(b)); err != nil {
		return err
	}
	if out.OK && !out.FinishedAt.IsZero() {
		if err := upsertSetting(tx, publishSettingLastSuccess, out.FinishedAt.UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Server) loadLastOutcome() *publishOutcome {
	raw := s.getSetting(publishSettingLast, "")
	if raw == "" {
		return nil
	}
	var out publishOutcome
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return &out
}

// knownHostKeys は SFTP の接続先ごとに覚えている鍵の指紋。
func (s *Server) knownHostKeys() map[string]string {
	m := map[string]string{}
	_ = json.Unmarshal([]byte(s.getSetting(publishSettingKnownHosts, "{}")), &m)
	return m
}

func (s *Server) rememberHostKey(addr, fingerprint string) error {
	m := s.knownHostKeys()
	m[strings.ToLower(addr)] = fingerprint
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return upsertSetting(s.db, publishSettingKnownHosts, string(b))
}

// defaultPublishFolder は「フォルダに書き出すだけ」の既定のフォルダ（データの置き場所の中の site-export）。
// デスクトップモードではアップロード画像の保存先がデータの置き場所の直下にあるため、その隣になる。
func (s *Server) defaultPublishFolder() string {
	up, err := filepath.Abs(s.cfg.UploadDir)
	if err != nil {
		return publishFolderName
	}
	return filepath.Join(filepath.Dir(up), publishFolderName)
}

// checkPublishFolder は書き出し先のフォルダ p を確かめ、絶対パスを返す。危ない場所（ホームフォルダ全体・作業中の
// フォルダ・.git やデータベースを含むフォルダなど: checkCleanExportDir）と、画像・添付資料の保存先の中は断る。
func (s *Server) checkPublishFolder(p string) (string, error) {
	abs, err := checkCleanExportDir(p, s.cfg.UploadDir, s.cfg.AttachmentDir)
	if err != nil {
		return "", err
	}
	for _, d := range []string{s.cfg.UploadDir, s.cfg.AttachmentDir} {
		if da, err := filepath.Abs(d); err == nil && isWithin(realPath(abs), realPath(da)) {
			return "", errPublishFolderInData
		}
	}
	return abs, nil
}

// openPublishRemote は FTP・SFTP・フォルダの公開先に接続する。SFTP では初めての接続先の鍵を覚え、覚えた鍵と
// 違えば確認待ちにして publish.HostKeyChangedError を返す。
func (s *Server) openPublishRemote(ctx context.Context, cfg publishConfig) (publish.Remote, error) {
	switch cfg.Kind {
	case publishKindS3:
		return publish.NewS3(cfg.S3.client())
	case publishKindFolder:
		dir, err := s.checkPublishFolder(cfg.Folder.Path)
		if err != nil {
			return nil, err
		}
		return publish.OpenFolder(dir)
	case publishKindServer:
		sc := cfg.Server
		if sc.Protocol == publishProtocolFTP {
			return publish.DialFTP(ctx, publish.FTPConfig{Host: sc.Host, Port: sc.Port, User: sc.User, Password: sc.Password, Root: sc.Root,
				AllowPlaintext: sc.AllowPlainFTP})
		}
		addr := strings.ToLower(sc.addr())
		known := s.knownHostKeys()[addr]
		r, err := publish.DialSFTP(ctx, publish.SFTPConfig{Host: sc.Host, Port: sc.Port, User: sc.User, Password: sc.Password,
			PrivateKey: sc.PrivateKey, Root: sc.Root, KnownHostKey: known})
		var hk *publish.HostKeyChangedError
		if errors.As(err, &hk) {
			st := s.publishState()
			st.mu.Lock()
			st.hostKey = &pendingHostKey{Addr: addr, Known: hk.Known, Got: hk.Got}
			st.mu.Unlock()
		}
		if err != nil {
			return nil, err
		}
		if known == "" {
			if err := s.rememberHostKey(addr, r.HostKey()); err != nil {
				r.Close()
				return nil, err
			}
		}
		return r, nil
	}
	return nil, errors.New("publish: no destination")
}

// fillPagesBaseURL は公開サイトURLが未設定・この PC 内（localhost）・自動で入れた Pages の URL のままなら、
// Cloudflare Pages の公開 URL にする。
func (s *Server) fillPagesBaseURL(project, pagesURL string) error {
	cur := s.getSetting("base_url", s.getBaseURL())
	if cur != "" && len(baseURLWarnings(cur)) == 0 && cur != "https://"+project+".pages.dev" {
		return nil
	}
	if cur == pagesURL {
		return nil
	}
	return s.saveBaseURL(pagesURL)
}

// saveBaseURL は公開サイトURL（サイト基本設定の base_url）を保存し、サーバーメモリ上の値も更新する。変わっていなければ書かない（変えた日時を
// 進めると、まだ反映していない変更に見える）。
func (s *Server) saveBaseURL(u string) error {
	u = strings.TrimRight(strings.TrimSpace(u), "/")
	if u != "" {
		valid, err := normalizeSiteURL(u)
		if err != nil {
			return fmt.Errorf("save base url: %w", err)
		}
		u = valid
	}
	if s.getSetting("base_url", "") != u {
		if err := upsertSetting(s.db, "base_url", u); err != nil {
			return err
		}
	}
	s.setBaseURL(u)
	return nil
}

// errInvalidSiteURL は「公開サイトのURL」の入力が https://example.jp の形でないこと。画面に出す文言は呼び出し側が
// 表示言語で用意する（publish_err_site_url）。
var errInvalidSiteURL = errors.New("invalid public site URL")

// normalizeSiteURL は「公開サイトのURL」の入力を検査し、末尾の / を除いて返す。
func normalizeSiteURL(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errInvalidSiteURL
	}
	return raw, nil
}

// publicSourceURL は公開方式 method で読者に配信している公開元の URL を返す（無ければ空）。公開サイトの URL が読者の開けない
// もの（未設定・この PC の中）なら、公開サーバーの方式では接続先を使う。
func (s *Server) publicSourceURL(method string) string {
	if site := s.getBaseURL(); publicSiteOrigin(site) {
		return site
	}
	if method == publishMethodRemote {
		return remoteSiteOrigin(s.loadRemoteConfig().URL)
	}
	return ""
}

// readerDestination は管理画面からサイト全体を開く先。外部表示では保存済みの
// 「読者が見るサイト」だけを使い、値が壊れていてもデータ配信元には戻さない。
type readerDestination struct {
	External bool
	URL      string
}

func (s *Server) readerDestination(fallback string) readerDestination {
	raw := s.externalSiteURL()
	if raw == "" {
		return readerDestination{URL: fallback}
	}
	site, _ := normalizeExternalSiteURL(raw)
	return readerDestination{External: true, URL: site}
}

// --- 画面 ---

// publishPageData は publish.html に渡すデータ。パスワード・API トークン・秘密鍵そのものは入れない。
type publishPageData struct {
	CSRFToken  string
	Kind       string
	Configured bool
	Label      string
	Server     publishServerView
	Cloudflare publishCloudflareView
	// CloudflareWorkers は Cloudflare Workers（Static Assets）の欄。
	CloudflareWorkers publishCloudflareWorkersView
	GitHub            publishGitHubView
	Netlify           publishNetlifyView
	S3                publishS3View
	// FolderPath は書き出し先のフォルダ（未設定なら既定のフォルダ）。
	FolderPath string
	// SiteURL は公開サイトのURL（サイト基本設定の base_url）。
	SiteURL string
	// PlainFTP は保存済みの公開先が、暗号化しないで送る FTP か（反映の欄に注意を出し続ける）。
	PlainFTP bool
	// AutoReflect は「記事公開時に自動でサイトに反映する」にチェックを入れるか（publishSettingAutoReflect）。
	AutoReflect bool
	CDNZoneID   string
	CDNHasToken bool
	Status      publishStatus
	Health      *publishHealthStatus
	HostKey     *pendingHostKey
	Errors      []string
	// Warnings は反映の前に知らせたい注意（表示言語の文）。公開先が Cloudflare（Pages・Workers）で、公開中の記事が使う動画などが
	// 1ファイルの上限（video.CloudflareMaxFileSize）を超えているとき、そのファイルごとに1文（cloudflareUploadWarnings）。
	Warnings []string
	// RemoteConnected は公開サーバー（sorus 公開サーバー同期）に接続済みか。接続済みなら公開方式は公開サーバーで、
	// この画面は ?view=static で静的サイトの設定を開いたときだけ表示する（handlePublishPage）。RemoteHost はその接続先。
	RemoteConnected bool
	RemoteHost      string
	// StaticActive はいまの公開方式が静的サイトか（待機中なら「サイトに反映」を押せない。publish_method.go）。
	StaticActive bool
	Summary      publishSummaryView
}

type publishServerView struct {
	Protocol, Host, Port, User, Root string
	HasPassword, HasKey              bool
	AllowPlainFTP                    bool
}

type publishCloudflareView struct {
	AccountID, Project string
	HasToken           bool
	TokenPreview       string
}

type publishCloudflareWorkersView struct {
	AccountID, Script string
	HasToken          bool
	TokenPreview      string
}

type publishS3View struct {
	Endpoint, Bucket, Region, AccessKeyID string
	HasSecret                             bool
}

type publishNetlifyView struct {
	SiteID   string
	HasToken bool
}

func (s *Server) publishPageData(c echo.Context, cfg publishConfig) publishPageData {
	d := publishPageData{
		CSRFToken: csrfToken(c), Kind: cfg.Kind, Configured: cfg.configured(), Label: cfg.labelIn(string(language(c))),
		Server: publishServerView{Protocol: cfg.Server.Protocol, Host: cfg.Server.Host, User: cfg.Server.User, Root: cfg.Server.Root,
			HasPassword: cfg.Server.Password != "", HasKey: cfg.Server.PrivateKey != "", AllowPlainFTP: cfg.Server.AllowPlainFTP},
		Cloudflare: publishCloudflareView{AccountID: cfg.Cloudflare.AccountID, Project: cfg.Cloudflare.Project,
			HasToken: cfg.Cloudflare.APIToken != ""},
		GitHub:      publishGitHubView{Owner: cfg.GitHub.Owner, Repository: cfg.GitHub.Repository, Branch: cfg.GitHub.Branch, Directory: cfg.GitHub.Directory, HasToken: cfg.GitHub.Token != ""},
		Netlify:     publishNetlifyView{SiteID: cfg.Netlify.SiteID, HasToken: cfg.Netlify.Token != ""},
		S3:          publishS3View{Endpoint: cfg.S3.Endpoint, Bucket: cfg.S3.Bucket, Region: cfg.S3.Region, AccessKeyID: cfg.S3.AccessKeyID, HasSecret: cfg.S3.SecretAccessKey != ""},
		FolderPath:  cfg.Folder.Path,
		SiteURL:     s.getSetting("base_url", s.getBaseURL()),
		PlainFTP:    cfg.Kind == publishKindServer && cfg.Server.plainFTP(),
		AutoReflect: s.autoReflectOnPublish(),
		CDNZoneID:   s.getSetting("cdn_cf_zone_id", ""),
		CDNHasToken: s.getSetting("cdn_cf_api_token", "") != "",
		Status:      s.currentPublishStatus(),
		Health:      s.loadPublishHealth(),
	}
	if d.Server.Protocol == "" {
		d.Server.Protocol = publishProtocolSFTP
	}
	if cfg.Server.Port != 0 {
		d.Server.Port = strconv.Itoa(cfg.Server.Port)
	}
	if d.Cloudflare.HasToken {
		d.Cloudflare.TokenPreview = maskToken(cfg.Cloudflare.APIToken)
	}
	d.CloudflareWorkers = publishCloudflareWorkersView{AccountID: cfg.CloudflareWorkers.AccountID, Script: cfg.CloudflareWorkers.Script,
		HasToken: cfg.CloudflareWorkers.APIToken != ""}
	if d.CloudflareWorkers.HasToken {
		d.CloudflareWorkers.TokenPreview = maskToken(cfg.CloudflareWorkers.APIToken)
	}
	// Cloudflare Pages からの乗り換えでは、同じアカウント ID を入れておく（API トークンは権限が違うため引き継がない）。
	if d.CloudflareWorkers.AccountID == "" {
		d.CloudflareWorkers.AccountID = cfg.Cloudflare.AccountID
	}
	if d.FolderPath == "" {
		d.FolderPath = s.defaultPublishFolder()
	}
	st := s.publishState()
	st.mu.Lock()
	d.HostKey = st.hostKey
	st.mu.Unlock()
	if remote := s.loadRemoteConfig(); remote.connected() {
		d.RemoteConnected = true
		d.RemoteHost = remoteServerHost(remote.URL)
	}
	method := resolvePublishMethod(s.storedPublishMethod(), d.RemoteConnected, d.Configured)
	d.StaticActive = method == publishMethodStatic
	warnings, err := s.cloudflareUploadWarnings(c.Request().Context(), cfg.Kind, string(language(c)))
	if err != nil {
		c.Logger().Warnf("publish: check large uploads: %v", err)
	}
	d.Warnings = warnings
	d.Summary = s.publishSummary(c.Request().Context(), method, d.Status)
	return d
}

type publishSummaryView struct {
	State, PreviewURL, ReaderURL, LastSuccess, Failure string
	Manual                                             bool
	OnPublishPage                                      bool
	i18n.Translator
}

func (v publishSummaryView) Display(lang string, onPublishPage bool) publishSummaryView {
	v.Lang, v.OnPublishPage = lang, onPublishPage
	return v
}

// Reflected は、いまの設定と内容が公開元に届いているか。
func (v publishSummaryView) Reflected() bool {
	switch v.State {
	case "live", "external", "remote", "published", "folder":
		return true
	}
	return false
}

// ExternalLabel は外部表示がオンのときの状態の言葉。反映が済んでいれば reflectedKey の文、まだなら「オン・反映の状態」。
func (v publishSummaryView) ExternalLabel(reflectedKey string) string {
	if v.Reflected() {
		return v.T(reflectedKey)
	}
	return v.T("headless_external_on_state", v.T("publish_summary_"+v.State))
}

func (s *Server) publishSummary(ctx context.Context, method string, status publishStatus) publishSummaryView {
	var v publishSummaryView
	reader := s.readerDestination(s.publicSourceURL(method))
	v.ReaderURL = reader.URL
	switch method {
	case "":
		if s.cfg.Desktop {
			v.State = "local"
			catalog := s.themeCatalog()
			t, ok := catalog.Get(s.getSetting("theme", theme.Default))
			if !ok {
				t, _ = catalog.Get(theme.Default)
			}
			v.PreviewURL = themePreviewPath + "?theme=" + url.QueryEscape(t.ID)
		} else if reader.External {
			v.State = "external"
		} else {
			v.State = "live"
			if v.ReaderURL == "" {
				v.ReaderURL = "/"
			}
		}
	case publishMethodRemote:
		v.State = "remote"
		if len(s.remoteDirty(ctx)) > 0 {
			v.State = "remote_pending"
		} else if reader.External {
			v.State = "external"
		}
	case publishMethodStatic:
		v.Manual = !s.autoReflectOnPublish()
		switch {
		case status.Running:
			v.State = "running"
		case publishFailed(status):
			v.State = "failed"
			v.Failure = status.Last.Message
			if v.Failure == "" {
				v.Failure = status.Last.Error
			}
			at, _ := time.Parse(time.RFC3339Nano, s.getSetting(publishSettingLastSuccess, ""))
			if at.IsZero() {
				at = s.lastReflectStarted()
			}
			if !at.IsZero() {
				v.LastSuccess = at.In(s.timeLocation()).Format("2006/01/02 15:04 MST")
			}
		default:
			pending, err := s.staticChangesPending(ctx, s.now())
			switch {
			case status.Last == nil || pending:
				v.State = "pending"
			case err != nil:
				v.State = "unknown"
			case reader.External:
				v.State = "external"
			case s.loadPublishConfig().Kind == publishKindFolder:
				v.State = "folder"
			default:
				v.State = "published"
			}
		}
	}
	return v
}

// isCloudflareKind は公開先の種類 kind が Cloudflare（Pages・Workers）か。Cloudflare には1ファイルの上限
// （video.CloudflareMaxFileSize）があり、それより大きいファイルを含むと反映は失敗する。
func isCloudflareKind(kind string) bool {
	return kind == publishKindCloudflare || kind == publishKindCloudflareWorkers
}

// cloudflareUploadWarnings は、公開先 kind が Cloudflare（Pages・Workers）のとき、公開中の記事（読者に見えている記事）が使う
// メディアのファイルのうち、Cloudflare に置ける1ファイルの上限（video.CloudflareMaxFileSize）を超えるものごとに、lang の
// 注意の文を返す（メディアの登録順）。そのファイルがあると反映は失敗する（publish.ErrFileTooLarge）ため、反映する前の画面
// （publishPageData）と、反映の結果（runReflectWithCDN）で知らせる。ほかの公開先では nil を返す。
// 上限を超えうるのは動画だけ（画像は Config.MaxUploadSize までで、既定の 15MB は上限より小さい）なので、画像の上限が
// Cloudflare の上限以下なら動画だけを調べる。
func (s *Server) cloudflareUploadWarnings(ctx context.Context, kind, lang string) ([]string, error) {
	if !isCloudflareKind(kind) {
		return nil, nil
	}
	query := `SELECT id, filename, path_original, path_large, path_medium, path_small, mime_type FROM media`
	if s.cfg.MaxUploadSize <= video.CloudflareMaxFileSize {
		query += ` WHERE mime_type LIKE 'video/%'`
	}
	var rows []mediaRecord
	if err := s.db.SelectContext(ctx, &rows, query+` ORDER BY rowid`); err != nil {
		return nil, fmt.Errorf("server: list media for cloudflare size check: %w", err)
	}
	var warnings []string
	for _, m := range rows {
		for _, name := range m.fileNames() {
			info, err := os.Stat(filepath.Join(s.cfg.UploadDir, name))
			if err != nil || !info.Mode().IsRegular() || info.Size() <= video.CloudflareMaxFileSize {
				continue
			}
			// 大きいファイルそのものを使っている記事だけを数える（画像のほかのサイズを使う記事は、このファイルを書き出さない）。
			articles, err := s.mediaUsageArticles(mediaRecord{PathOriginal: name})
			if err != nil {
				return nil, err
			}
			var titles []string
			for _, a := range articles {
				if a.Published {
					titles = append(titles, a.Title)
				}
			}
			if len(titles) == 0 {
				continue
			}
			list := "「" + strings.Join(titles[:min(len(titles), 3)], "」「") + "」"
			if len(titles) > 3 {
				list += fmt.Sprintf(" (+%d)", len(titles)-3)
			}
			// 名前は利用者がアップロードしたときの元のファイル名（無ければ保存したファイルの名前）。
			warnings = append(warnings, i18n.Translate(lang, "publish_warn_cloudflare_large_upload",
				cmp.Or(m.Filename, name), formatFileSize(info.Size()), video.CloudflareMaxFileSize>>20, list))
		}
	}
	return warnings, nil
}

// handlePublishPage は左メニューの「公開先」の画面。公開方法は公開サーバーか静的サイトのどちらか1つなので、
// 公開サーバーに接続済みならその画面（/admin/settings/remote）へ送り、どちらも未設定なら公開方法を選ぶ2択を出す。
// ?view=static は静的サイトのタブ、旧 ?section=headless は専用画面に転送する。
func (s *Server) handlePublishPage(c echo.Context) error {
	if c.QueryParam("section") == "headless" {
		return c.Redirect(http.StatusSeeOther, headlessSettingsURL)
	}
	if c.QueryParam("view") != "static" && s.remotePublishActive() {
		return c.Redirect(http.StatusSeeOther, "/admin/settings/remote")
	}
	return s.render(c, http.StatusOK, "publish", pageTitle(c, "settings_nav_publish"), s.publishPageData(c, s.loadPublishConfig()))
}

// publishPageURL は静的サイトの設定の操作（保存・鍵の信頼・反映など）のあとに戻る /admin/publish の URL。
// 公開サーバーに接続中は ?view=static を付けないと /admin/settings/remote へ送られてしまい、保存完了の
// フラッシュも消えるので、静的サイトの設定画面に留まるよう付ける。flash が空ならフラッシュを付けない。
func (s *Server) publishPageURL(flash string) string {
	var params []string
	if s.remotePublishActive() {
		params = append(params, "view=static")
	}
	if flash != "" {
		params = append(params, "flash="+url.QueryEscape(flash))
	}
	if len(params) == 0 {
		return "/admin/publish"
	}
	return "/admin/publish?" + strings.Join(params, "&")
}

// publishForm はフォームの入力から公開先の設定と公開サイトのURLを組み立てる。パスワード・トークン・鍵の欄が空なら
// 保存済みの値を使う。入力の誤りは利用者に見せる文で返す。
func (s *Server) publishForm(c echo.Context, saved publishConfig) (cfg publishConfig, siteURL string, errs []string) {
	// fail は入力の誤りを、辞書のキー key の文言（表示言語）で errs に加える。
	fail := func(key string, args ...any) { errs = append(errs, localizedMessagef(c, key, args...)) }
	cfg = saved
	cfg.Kind = c.FormValue("kind")
	secret := func(name, keep string) string {
		if v := strings.TrimSpace(c.FormValue(name)); v != "" {
			if len(v) > maxPublishSecretLength {
				fail("publish_err_too_long")
				return keep
			}
			return v
		}
		return keep
	}
	switch cfg.Kind {
	case publishKindServer:
		sc := publishServerConfig{
			Protocol: c.FormValue("protocol"),
			Host:     strings.TrimSpace(c.FormValue("host")),
			User:     strings.TrimSpace(c.FormValue("user")),
			Root:     strings.TrimSpace(c.FormValue("root")),
			// チェックを外して送られたフォームには値が無いため、無ければ送らない（既定）にする。
			AllowPlainFTP: c.FormValue("allow_plain_ftp") != "",
		}
		// 接続先が変わったら、別のサーバーのパスワード・鍵を送らない。
		sameServer := sc.Host == saved.Server.Host && sc.User == saved.Server.User
		keepPassword, keepKey := "", ""
		if sameServer {
			keepPassword, keepKey = saved.Server.Password, saved.Server.PrivateKey
		}
		sc.Password = secret("password", keepPassword)
		sc.PrivateKey = secret("private_key", keepKey)
		if c.FormValue("clear_private_key") != "" {
			sc.PrivateKey = ""
		}
		if sc.Protocol != publishProtocolFTP && sc.Protocol != publishProtocolSFTP {
			fail("publish_err_protocol")
		}
		if h := strings.ToLower(sc.Host); strings.Contains(h, "://") {
			// 「ftp://example.jp」のように貼り付けられたら、ホスト名だけにする。
			if u, err := url.Parse(sc.Host); err == nil && u.Hostname() != "" {
				sc.Host = u.Hostname()
			}
		}
		if sc.Host == "" || strings.ContainsAny(sc.Host, " /\\@") {
			fail("publish_err_host")
		}
		if p := strings.TrimSpace(c.FormValue("port")); p != "" {
			n, err := strconv.Atoi(p)
			if err != nil || n < 1 || n > 65535 {
				fail("publish_err_port")
			}
			sc.Port = n
		}
		if sc.User == "" {
			fail("publish_err_user")
		}
		if sc.Password == "" && sc.PrivateKey == "" {
			fail("publish_err_password")
		}
		if root, err := publish.CleanRoot(sc.Root); err != nil {
			fail("publish_err_root")
		} else {
			sc.Root = root
		}
		cfg.Server = sc
		u, err := normalizeSiteURL(c.FormValue("server_site_url"))
		if err != nil {
			fail("publish_err_site_url")
		}
		siteURL = u
	case publishKindCloudflare:
		cc := publishCloudflareConfig{
			AccountID: strings.ToLower(strings.TrimSpace(c.FormValue("cf_account_id"))),
			Project:   strings.ToLower(strings.TrimSpace(c.FormValue("cf_project"))),
		}
		keep := ""
		if cc.AccountID == saved.Cloudflare.AccountID {
			keep = saved.Cloudflare.APIToken
		}
		cc.APIToken = secret("cf_api_token", keep)
		cfg.Cloudflare = cc
		if err := cc.client().Validate(); err != nil {
			switch {
			case strings.HasSuffix(err.Error(), "account id"):
				fail("publish_err_cf_account")
			case strings.HasSuffix(err.Error(), "project"):
				fail("publish_err_cf_project")
			default:
				fail("publish_err_cf_token")
			}
		}
	case publishKindCloudflareWorkers:
		wc := publishCloudflareWorkersConfig{
			AccountID: strings.ToLower(strings.TrimSpace(c.FormValue("cfw_account_id"))),
			Script:    strings.ToLower(strings.TrimSpace(c.FormValue("cfw_script"))),
		}
		keep := ""
		if wc.AccountID == saved.CloudflareWorkers.AccountID {
			keep = saved.CloudflareWorkers.APIToken
		}
		wc.APIToken = secret("cfw_api_token", keep)
		cfg.CloudflareWorkers = wc
		if err := wc.client().Validate(); err != nil {
			switch {
			case strings.HasSuffix(err.Error(), "account id"):
				fail("publish_err_cf_account")
			case strings.HasSuffix(err.Error(), "script"):
				fail("publish_err_cfw_script")
			default:
				fail("publish_err_cf_token")
			}
		}
	case publishKindGitHub:
		gc := publishGitHubConfig{Owner: strings.TrimSpace(c.FormValue("github_owner")), Repository: strings.TrimSpace(c.FormValue("github_repository")), Branch: strings.TrimSpace(c.FormValue("github_branch")), Directory: strings.Trim(strings.TrimSpace(c.FormValue("github_directory")), "/")}
		if gc.Branch == "" {
			gc.Branch = "main"
		}
		keep := ""
		if gc.Owner == saved.GitHub.Owner && gc.Repository == saved.GitHub.Repository {
			keep = saved.GitHub.Token
		}
		gc.Token = secret("github_token", keep)
		cfg.GitHub = gc
		if err := gc.client().Validate(); err != nil {
			switch {
			case strings.HasSuffix(err.Error(), "owner"):
				fail("publish_err_github_owner")
			case strings.HasSuffix(err.Error(), "repository"):
				fail("publish_err_github_repository")
			case strings.HasSuffix(err.Error(), "branch"):
				fail("publish_err_github_branch")
			case strings.HasSuffix(err.Error(), "directory"):
				fail("publish_err_github_directory")
			default:
				fail("publish_err_github_token")
			}
		}
		siteURL = githubPagesURL(gc.Owner, gc.Repository)
	case publishKindNetlify:
		nc := publishNetlifyConfig{SiteID: strings.TrimSpace(c.FormValue("netlify_site_id"))}
		keep := ""
		if nc.SiteID == saved.Netlify.SiteID {
			keep = saved.Netlify.Token
		}
		nc.Token = secret("netlify_token", keep)
		cfg.Netlify = nc
		if err := nc.client().Validate(); err != nil {
			switch {
			case strings.HasSuffix(err.Error(), "site id"):
				fail("publish_err_netlify_site")
			default:
				fail("publish_err_netlify_token")
			}
		}
		siteURL = ""
	case publishKindS3:
		sc := publishS3Config{Endpoint: strings.TrimSpace(c.FormValue("s3_endpoint")), Bucket: strings.TrimSpace(c.FormValue("s3_bucket")), Region: strings.TrimSpace(c.FormValue("s3_region")), AccessKeyID: strings.TrimSpace(c.FormValue("s3_access_key_id"))}
		if sc.Region == "" {
			sc.Region = "auto"
		}
		keep := ""
		if sc.Endpoint == saved.S3.Endpoint && sc.Bucket == saved.S3.Bucket && sc.AccessKeyID == saved.S3.AccessKeyID {
			keep = saved.S3.SecretAccessKey
		}
		sc.SecretAccessKey = secret("s3_secret_access_key", keep)
		cfg.S3 = sc
		if err := sc.client().Validate(); err != nil {
			switch {
			case strings.HasSuffix(err.Error(), "endpoint"):
				fail("publish_err_s3_endpoint")
			case strings.HasSuffix(err.Error(), "bucket"):
				fail("publish_err_s3_bucket")
			case strings.HasSuffix(err.Error(), "region"):
				fail("publish_err_s3_region")
			default:
				fail("publish_err_s3_keys")
			}
		}
		u, err := normalizeSiteURL(c.FormValue("s3_site_url"))
		if err != nil {
			fail("publish_err_site_url")
		}
		siteURL = u
	case publishKindFolder:
		p := strings.TrimSpace(c.FormValue("folder_path"))
		if p == "" || !filepath.IsAbs(p) {
			fail("publish_err_folder", s.defaultPublishFolder())
		} else if abs, err := s.checkPublishFolder(p); err != nil {
			errs = append(errs, describePublishError(string(language(c)), err))
		} else {
			cfg.Folder.Path = abs
		}
		if raw := strings.TrimSpace(c.FormValue("folder_site_url")); raw != "" {
			u, err := normalizeSiteURL(raw)
			if err != nil {
				fail("publish_err_site_url")
			}
			siteURL = u
		}
	default:
		fail("publish_err_choose")
	}
	// この公開先の URL（保存や反映で公開サイトURLになる）が「読者が見るサイト」と同じなら、反映が読者のサイトを置き換える。
	destination := siteURL
	if cfg.Kind == publishKindCloudflare {
		destination = "https://" + cfg.Cloudflare.Project + ".pages.dev"
	}
	if s.isReaderSite(destination) {
		errs = append(errs, s.readerSiteMessage(string(language(c))))
	}
	return cfg, siteURL, errs
}

// githubPagesURL は GitHub Pages がリポジトリ repository を公開する URL。
func githubPagesURL(owner, repository string) string {
	u := "https://" + strings.ToLower(owner) + ".github.io"
	if repository != "" && !strings.EqualFold(repository, owner+".github.io") {
		u += "/" + repository
	}
	return u
}

// autoReflectForm は公開先のフォームの「記事公開時に自動でサイトに反映する」の値を返す。フォームは隠し欄の "0" と
// チェックボックスの "1" を送るため、"1" があればチェックあり。欄そのものが無い送信（ok が false）では、保存済みの
// 値を変えない。
func autoReflectForm(c echo.Context) (on, ok bool) {
	form, err := c.FormParams()
	if err != nil {
		return false, false
	}
	values, ok := form[publishSettingAutoReflect]
	return slices.Contains(values, "1"), ok
}

// handlePublishSave は公開先を保存する。入力に誤りがあれば、入力を残して画面を表示し直す（秘密の値は表示しない）。
// Cloudflare Pages では、公開サイトURLが未設定・この PC 内のままなら https://<project>.pages.dev にする。
// 「記事公開時に自動でサイトに反映する」も一緒に保存する。
func (s *Server) handlePublishSave(c echo.Context) error {
	saved := s.loadPublishConfig()
	cfg, siteURL, errs := s.publishForm(c, saved)
	autoReflect, hasAutoReflect := autoReflectForm(c)
	form, _ := c.FormParams()
	_, hasCDNPurgeSettings := form["cdn_purge_enabled"]
	cdnEnabled := s.getSetting("cdn_purge_enabled", "false") == "true"
	zoneID := s.getSetting("cdn_cf_zone_id", "")
	cdnToken := s.getSetting("cdn_cf_api_token", "")
	if hasCDNPurgeSettings {
		zoneID = strings.TrimSpace(c.FormValue("cdn_cf_zone_id"))
		if token := strings.TrimSpace(c.FormValue("cdn_cf_api_token")); token != "" {
			cdnToken = token
		}
		if len(zoneID) > 256 || hasControl(zoneID) || (zoneID != "" && !validCloudflareID(zoneID)) {
			errs = append(errs, localizedMessage(c, "publish_err_cdn_zone"))
		}
		if len(cdnToken) > maxPublishSecretLength || hasControl(cdnToken) {
			errs = append(errs, localizedMessage(c, "publish_err_cdn_token"))
		}
		cdnEnabled = zoneID != "" && cdnToken != ""
	}
	if len(errs) > 0 {
		d := s.publishPageData(c, cfg)
		d.Kind, d.Configured, d.Label, d.Errors = cfg.Kind, cfg.configured(), cfg.labelIn(string(language(c))), errs
		d.PlainFTP = cfg.Kind == publishKindServer && cfg.Server.plainFTP()
		d.CDNZoneID = zoneID
		if hasCDNPurgeSettings {
			d.CDNHasToken = cdnToken != ""
		}
		switch cfg.Kind {
		case publishKindServer:
			d.Server.Host, d.Server.User, d.Server.Root = c.FormValue("host"), c.FormValue("user"), c.FormValue("root")
			d.Server.Port = c.FormValue("port")
			d.SiteURL = c.FormValue("server_site_url")
		case publishKindCloudflare:
			d.Cloudflare.AccountID, d.Cloudflare.Project = c.FormValue("cf_account_id"), c.FormValue("cf_project")
		case publishKindCloudflareWorkers:
			d.CloudflareWorkers.AccountID, d.CloudflareWorkers.Script = c.FormValue("cfw_account_id"), c.FormValue("cfw_script")
		case publishKindGitHub:
			d.GitHub.Owner, d.GitHub.Repository, d.GitHub.Branch, d.GitHub.Directory = c.FormValue("github_owner"), c.FormValue("github_repository"), c.FormValue("github_branch"), c.FormValue("github_directory")
		case publishKindNetlify:
			d.Netlify.SiteID = c.FormValue("netlify_site_id")
		case publishKindS3:
			d.S3.Endpoint, d.S3.Bucket, d.S3.Region, d.S3.AccessKeyID = c.FormValue("s3_endpoint"), c.FormValue("s3_bucket"), c.FormValue("s3_region"), c.FormValue("s3_access_key_id")
			d.SiteURL = c.FormValue("s3_site_url")
		case publishKindFolder:
			d.FolderPath = c.FormValue("folder_path")
			d.SiteURL = c.FormValue("folder_site_url")
		}
		if hasAutoReflect {
			d.AutoReflect = autoReflect
		}
		return s.renderError(c, http.StatusUnprocessableEntity, "publish", pageTitle(c, "settings_nav_publish"), localizedMessage(c, "publish_err_check_input"), d)
	}
	if err := s.savePublishConfig(cfg); err != nil {
		return err
	}
	if hasCDNPurgeSettings {
		if err := upsertSetting(s.db, "cdn_purge_enabled", strconv.FormatBool(cdnEnabled)); err != nil {
			return err
		}
		if err := upsertSetting(s.db, "cdn_cf_zone_id", zoneID); err != nil {
			return err
		}
		if err := upsertSetting(s.db, "cdn_cf_api_token", cdnToken); err != nil {
			return err
		}
	}
	if hasAutoReflect {
		value := "0"
		if autoReflect {
			value = "1"
		}
		if err := upsertSetting(s.db, publishSettingAutoReflect, value); err != nil {
			return err
		}
	}
	switch {
	case cfg.Kind == publishKindCloudflare:
		if err := s.fillPagesBaseURL(cfg.Cloudflare.Project, "https://"+cfg.Cloudflare.Project+".pages.dev"); err != nil {
			return err
		}
	case cfg.Kind == publishKindGitHub:
		if siteURL != "" {
			cur := s.getSetting("base_url", s.getBaseURL())
			if isCustomDomain(cur) {
				break
			}
			if err := s.saveBaseURL(siteURL); err != nil {
				return err
			}
		}
	case cfg.Kind == publishKindNetlify, cfg.Kind == publishKindCloudflareWorkers:
		// The Netlify site endpoint and the account's workers.dev subdomain provide the
		// canonical public URL; reflection resolves it before export when no custom URL
		// has been configured.
	case siteURL != "":
		if err := s.saveBaseURL(siteURL); err != nil {
			return err
		}
	}
	flash := "publish_saved"
	// 初めて公開先を決めたときは、公開の2段階の最後の一歩（サイトに反映）を知らせる。公開サーバーを使っているあいだ
	// （静的サイトは待機中）は静的サイトへ反映しないため、いつもの通知にする。
	if !saved.configured() && s.staticPublishActive() {
		flash = "publish_saved_first"
	}
	return c.Redirect(http.StatusSeeOther, s.publishPageURL(flash))
}

func isCustomDomain(urlStr string) bool {
	if len(baseURLWarnings(urlStr)) > 0 {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(urlStr))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || host == "localhost" || host == "127.0.0.1" || strings.HasSuffix(host, ".github.io") || strings.HasSuffix(host, ".pages.dev") || strings.HasSuffix(host, ".netlify.app") || strings.HasSuffix(host, ".workers.dev") {
		return false
	}
	return true
}

func validCloudflareID(value string) bool {
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

func (s *Server) handleCDNPurgeTest(c echo.Context) error {
	zoneID := strings.TrimSpace(c.FormValue("cdn_cf_zone_id"))
	token := strings.TrimSpace(c.FormValue("cdn_cf_api_token"))
	if token == "" {
		token = s.getSetting("cdn_cf_api_token", "")
	}
	if zoneID == "" {
		zoneID = s.getSetting("cdn_cf_zone_id", "")
	}
	if len(zoneID) > 256 || !validCloudflareID(zoneID) || len(token) > maxPublishSecretLength || token == "" || hasControl(token) {
		return c.JSON(http.StatusOK, publishTestResult{Message: localizedMessage(c, "publish_test_zone_token")})
	}
	ctx, cancel := context.WithTimeout(c.Request().Context(), 10*time.Second)
	defer cancel()
	if err := purgeCDNCache(ctx, nil, token, zoneID, nil); err != nil {
		return c.JSON(http.StatusOK, publishTestResult{Message: localizedMessagef(c, "publish_test_purge_failed", err.Error()), Error: err.Error()})
	}
	return c.JSON(http.StatusOK, publishTestResult{OK: true, Message: localizedMessage(c, "publish_test_purge_ok")})
}

// publishTestResult は接続テストの結果。
type publishTestResult struct {
	OK      bool     `json:"ok"`
	Message string   `json:"message"`
	Details []string `json:"details,omitempty"`
	Error   string   `json:"error,omitempty"`
	// HostKeyChanged は SFTP の接続先の鍵が変わっていたか（画面を読み直して確認の欄を出す）。
	HostKeyChanged bool `json:"host_key_changed,omitempty"`
}

// handlePublishTest はフォームに入力した公開先（空の秘密の欄は保存済みの値）に接続できるかを確かめる。保存はしない。
// レンタルサーバーとフォルダでは、アップロード先に小さなファイルを書いて消し、書き込めることも確かめる。結果は常に 200。
func (s *Server) handlePublishTest(c echo.Context) error {
	cfg, _, errs := s.publishForm(c, s.loadPublishConfig())
	// 接続テストには公開サイトのURLは要らない。
	siteURLErr := localizedMessage(c, "publish_err_site_url")
	errs = slices.DeleteFunc(errs, func(e string) bool { return e == siteURLErr })
	if len(errs) > 0 {
		// 日本語の文は句点なしで書いてあるため「。」でつなぐ。英語の文は文末のピリオドまで書いてあるため空白でつなぐ。
		sep := "。"
		if language(c) == i18n.EN {
			sep = " "
		}
		return c.JSON(http.StatusOK, publishTestResult{Message: strings.Join(errs, sep)})
	}
	ctx, cancel := context.WithTimeout(c.Request().Context(), 2*publish.DefaultTimeout)
	defer cancel()
	fail := func(err error) error {
		var hk *publish.HostKeyChangedError
		return c.JSON(http.StatusOK, publishTestResult{Message: localizedMessagef(c, "publish_test_failed", describePublishError(string(language(c)), err)),
			Error: err.Error(), HostKeyChanged: errors.As(err, &hk)})
	}

	if cfg.Kind == publishKindCloudflare {
		pages := publish.NewCloudflare(cfg.Cloudflare.client())
		p, err := pages.Project(ctx)
		if errors.Is(err, publish.ErrProjectNotFound) {
			return c.JSON(http.StatusOK, publishTestResult{OK: true, Message: localizedMessage(c, "publish_test_ok"),
				Details: []string{localizedMessagef(c, "publish_test_cf_project_new", cfg.Cloudflare.Project)}})
		}
		if err != nil {
			return fail(err)
		}
		return c.JSON(http.StatusOK, publishTestResult{OK: true, Message: localizedMessage(c, "publish_test_ok"),
			Details: []string{localizedMessagef(c, "publish_test_site_url", p.URL())}})
	}
	if cfg.Kind == publishKindCloudflareWorkers {
		return s.handleCloudflareWorkersPublishTest(c, cfg.CloudflareWorkers, ctx, fail)
	}
	if cfg.Kind == publishKindGitHub {
		return s.handleGitHubPublishTest(c, cfg.GitHub, ctx, fail)
	}
	if cfg.Kind == publishKindNetlify {
		return s.handleNetlifyPublishTest(c, cfg.Netlify, ctx, fail)
	}
	if cfg.Kind == publishKindS3 {
		client, err := publish.NewS3(cfg.S3.client())
		if err != nil {
			return fail(err)
		}
		if err := client.TestConnection(ctx); err != nil {
			return fail(err)
		}
		return c.JSON(http.StatusOK, publishTestResult{OK: true, Message: localizedMessage(c, "publish_test_ok"), Details: []string{localizedMessagef(c, "publish_s3_connection_ok", cfg.S3.Bucket)}})
	}

	r, err := s.openPublishRemote(ctx, cfg)
	if err != nil {
		return fail(err)
	}
	defer r.Close()
	res := publishTestResult{OK: true, Message: localizedMessage(c, "publish_test_folder_ok")}
	n, err := r.CountEntries(ctx)
	if err != nil {
		return fail(err)
	}
	const probe = ".sorus-connection-test"
	if err := r.Put(ctx, probe, strings.NewReader("sorus"), 4); err != nil {
		return fail(fmt.Errorf("write test file: %w", err))
	}
	if err := r.Delete(ctx, probe); err != nil {
		return fail(fmt.Errorf("delete test file: %w", err))
	}
	if n > 0 {
		res.Details = append(res.Details, localizedMessagef(c, "publish_test_folder_nonempty", n))
	}
	res.Details = append(res.Details, r.Notes()...)
	return c.JSON(http.StatusOK, res)
}

// wantsJSON は fetch からの要求（応答を JSON で受け取る）かを返す。フォームの送信なら画面へリダイレクトする。
func wantsJSON(c echo.Context) bool {
	return strings.Contains(c.Request().Header.Get(echo.HeaderAccept), echo.MIMEApplicationJSON)
}

// handlePublishReflect は「サイトに反映」。反映をバックグラウンドで始め、すぐに状態を返す（反映中なら始めない）。
func (s *Server) handlePublishReflect(c echo.Context) error {
	if !s.loadPublishConfig().configured() {
		if !wantsJSON(c) {
			return c.Redirect(http.StatusSeeOther, s.publishPageURL(""))
		}
		return c.JSON(http.StatusConflict, map[string]string{"message": localizedMessage(c, "publish_reflect_no_target")})
	}
	// 公開サーバーを使っているあいだ（静的サイトは待機中）は、静的サイトへ送らない（二重公開を防ぐ。publish_method.go）。
	if !s.staticPublishActive() {
		if !wantsJSON(c) {
			return c.Redirect(http.StatusSeeOther, s.publishPageURL("publish_static_standby"))
		}
		return c.JSON(http.StatusConflict, map[string]string{"message": localizedMessage(c, "publish_static_standby")})
	}
	st := s.publishState()
	st.mu.Lock()
	st.overdueAsked = true
	st.mu.Unlock()
	s.startReflect(publishTriggerManual)
	if !wantsJSON(c) {
		return c.Redirect(http.StatusSeeOther, s.publishPageURL(""))
	}
	return c.JSON(http.StatusAccepted, s.currentPublishStatus())
}

func (s *Server) handlePublishStatus(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, s.currentPublishStatus())
}

func (s *Server) handlePublishHealthCheck(c echo.Context) error {
	if !s.loadPublishConfig().configured() {
		if !wantsJSON(c) {
			return c.Redirect(http.StatusSeeOther, s.publishPageURL(""))
		}
		return c.JSON(http.StatusConflict, map[string]string{"message": localizedMessage(c, "publish_health_no_target")})
	}
	ctx, cancel := context.WithTimeout(c.Request().Context(), 10*time.Second)
	defer cancel()
	status := s.checkPublishHealth(ctx)
	if wantsJSON(c) {
		return c.JSON(http.StatusOK, status)
	}
	return c.Redirect(http.StatusSeeOther, s.publishPageURL(""))
}

// publishPanelData は publish_panel.html（ダッシュボードの「サイトに反映」）に渡すデータ。
type publishPanelData struct {
	CSRFToken  string
	Configured bool
	Label      string
	// Overdue はデスクトップモードで起動する前に予約時刻を過ぎていた記事の数。1回だけ尋ねる。
	Overdue int
	Status  publishStatus
	// Translator は管理画面の表示言語（Lang）と {{.T}}・{{.THtml}}。
	i18n.Translator
}

// handlePublishPanel はダッシュボードに読み込む「サイトに反映」の部分を返す。
func (s *Server) handlePublishPanel(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	method := s.activePublishMethod()
	if s.cfg.PublicOnly || method == publishMethodRemote {
		return c.NoContent(http.StatusNoContent)
	}
	d := publishPanelData{
		CSRFToken: csrfToken(c), Configured: method == publishMethodStatic, Translator: i18n.Translator{Lang: string(language(c))},
	}
	name := "publish_panel"
	if d.Configured {
		d.Label = s.loadPublishConfig().labelIn(d.Lang)
		d.Status = s.currentPublishStatus()
		if d.Status.Running && d.Lang == "en" {
			d.Status.Message = i18n.Translate(d.Lang, "js_pub_running")
		}
		st := s.publishState()
		st.mu.Lock()
		if st.overdue > 0 && !st.overdueAsked && !st.running {
			d.Overdue, st.overdueAsked = st.overdue, true
		}
		st.mu.Unlock()
		if c.QueryParam("compact") != "" && d.Overdue == 0 && !publishFailed(d.Status) {
			name = "publish_panel_compact"
		}
	}
	var buf bytes.Buffer
	if err := publishPanelTemplate.ExecuteTemplate(&buf, name, d); err != nil {
		return err
	}
	return c.HTMLBlob(http.StatusOK, buf.Bytes())
}

// publishFailed は最後の反映がうまくいかず（置き換えの確認・公開サイトURLの入力待ちを含む）、今は反映していないか。
func publishFailed(st publishStatus) bool {
	return !st.Running && st.Last != nil && !st.Last.OK
}

// dashboardPublishAttention は公開先の設定・失敗や、未反映の変更があるときに「サイトに反映」を出す（publishAttention）。
// 未反映の変更を調べられなければ記録して、出さない。
func (s *Server) dashboardPublishAttention(c echo.Context, now time.Time) (attention, pending bool) {
	attention, pending, err := s.publishAttention(c.Request().Context(), now)
	if err != nil {
		c.Logger().Warnf("publish: check for unreflected changes: %v", err)
	}
	return attention, pending
}

// publishAttention は、ダッシュボードに「サイトに反映」を出すか（attention）と、そのうち静的サイトへの未反映の変更があるためか
// （pending）を返す。公開先が未設定・前回の反映の失敗・反映を逃した予約は attention だけ、公開サーバーへの方式と反映中は
// どちらも出さない。ダッシュボードと AI アプリ（MCP）の cms_get_action_items（mcpPublishPending）で共通の判定。
func (s *Server) publishAttention(ctx context.Context, now time.Time) (attention, pending bool, err error) {
	if s.cfg.PublicOnly {
		return false, false, nil
	}
	switch s.activePublishMethod() {
	case publishMethodRemote:
		// 公開サーバーへの設定反映は共通バナーが受け持つ。
		return false, false, nil
	case "":
		return true, false, nil
	}
	status := s.currentPublishStatus()
	if status.Running {
		return false, false, nil
	}
	st := s.publishState()
	st.mu.Lock()
	overdue := st.overdue > 0 && !st.overdueAsked
	st.mu.Unlock()
	if overdue || publishFailed(status) {
		return true, false, nil
	}
	pending, err = s.staticChangesPending(ctx, now)
	if err != nil {
		return false, false, err
	}
	return pending, pending, nil
}

// staticChangesPending は、送信先・外部表示モードが変わったか、前回の反映で取り込めなかった公開内容があるかを調べる。設定は、読者の見る
// ものが変わる項目（siteSetting.shown）だけを数える。
func (s *Server) staticChangesPending(ctx context.Context, now time.Time) (bool, error) {
	var pending bool
	destination := s.loadPublishConfig().destinationID()
	since := s.lastReflectStarted().UTC()
	external := s.externalSite()
	keys, err := json.Marshal(siteSettingKeys(func(item siteSetting) bool {
		return item.shown == shownEverywhere || item.shown == shownInPages && !external
	}))
	if err != nil {
		return false, err
	}
	err = s.db.GetContext(ctx, &pending, `SELECT
		NOT EXISTS (
			SELECT 1 FROM settings WHERE key = ? AND CASE WHEN json_valid(value)
			THEN (json_type(value, '$."index.html"') IS NULL) = ? ELSE false END
		)
		OR EXISTS (
			SELECT 1 FROM articles WHERE published_at IS NOT NULL
			AND julianday(published_at) <= julianday(?)
			AND (julianday(updated_at) > julianday(?) OR julianday(published_at) > julianday(?))
		)
		OR EXISTS (
			SELECT 1 FROM settings WHERE julianday(updated_at) > julianday(?) AND key IN (SELECT value FROM json_each(?))
		)`, publishSettingManifestPrefix+destination, external, now.UTC(), since, since, since, string(keys))
	return pending, err
}

// handlePublishZip は今のサイトを書き出して Zip でダウンロードさせる（公開先の設定は使わない）。
func (s *Server) handlePublishZip(c echo.Context) error {
	extendDeadlines(c)
	s.backupMu.RLock()
	dir, _, err := s.ExportToTemp(c.Request().Context(), ExportOptions{})
	s.backupMu.RUnlock()
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	name := "site-" + time.Now().In(jst).Format("20060102-1504") + ".zip"
	h := c.Response().Header()
	h.Set(echo.HeaderContentType, "application/zip")
	h.Set(echo.HeaderContentDisposition, `attachment; filename="`+name+`"`)
	h.Set("Cache-Control", "no-store")
	c.Response().WriteHeader(http.StatusOK)
	return publish.WriteZip(c.Response(), dir)
}

// handlePublishTrustHostKey は確認待ちの SFTP の接続先の新しい鍵を信頼し、以後はその鍵と比べる。
func (s *Server) handlePublishTrustHostKey(c echo.Context) error {
	st := s.publishState()
	st.mu.Lock()
	pending := st.hostKey
	st.mu.Unlock()
	// 画面に出した鍵と違う鍵を信頼しないよう、フォームの指紋と照らし合わせる。
	if pending == nil || c.FormValue("fingerprint") != pending.Got {
		return echo.NewHTTPError(http.StatusConflict, localizedMessage(c, "publish_hostkey_none"))
	}
	if err := s.rememberHostKey(pending.Addr, pending.Got); err != nil {
		return err
	}
	st.mu.Lock()
	if st.hostKey == pending {
		st.hostKey = nil
	}
	st.mu.Unlock()
	return c.Redirect(http.StatusSeeOther, s.publishPageURL("publish_trusted"))
}

// handlePublishReplaceSite は「置き換える」。Cloudflare Pages・Cloudflare Workers・Netlify の公開中のサイト（フォルダでは、すでにある
// トップページ）を sorus のサイトで置き換えることを、尋ねていた公開先への次の1回の反映だけで認め、反映を始める。
// 尋ねていなければ何もしない。
func (s *Server) handlePublishReplaceSite(c echo.Context) error {
	id := s.loadPublishConfig().destinationID()
	st := s.publishState()
	st.mu.Lock()
	asked := st.liveSite != "" && st.liveSite == id
	if asked {
		st.liveSite, st.replaceLive = "", id
	}
	st.mu.Unlock()
	if !asked {
		msg := localizedMessage(c, "publish_replace_none")
		if !wantsJSON(c) {
			return echo.NewHTTPError(http.StatusConflict, msg)
		}
		return c.JSON(http.StatusConflict, map[string]string{"message": msg})
	}
	s.startReflect(publishTriggerManual)
	if !wantsJSON(c) {
		return c.Redirect(http.StatusSeeOther, s.publishPageURL(""))
	}
	return c.JSON(http.StatusAccepted, s.currentPublishStatus())
}
