package server

import (
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"maps"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/version"
	"sorus/static"
)

// pageNames は layout.html に埋め込んで描画するページテンプレート（templates/admin/<name>.html）。
var pageNames = []string{"login", "article_list", "article_edit", "article_view", "dashboard", "mcp_tokens", "settings_theme", "settings_structure", "users", "settings_general"}

// jst はサイトのタイムゾーン（Config.Location）を指定しないときの既定の日本時間。tzdata に依存しないよう固定オフセットで持つ。
var jst = time.FixedZone("JST", 9*60*60)

// displayTimeLayout は管理画面に日時を出す書式。テンプレートの formatTime・formatTimePtr と同じ。
const displayTimeLayout = "2006/01/02 15:04"

// flashMessages は ?flash=<key> で受け付けるトースト通知のキーと、その日本語の文言。
// クエリの任意文字列を画面に出さないよう、ここにあるキーだけを受け付ける。通知は registerFlash で登録し、文言は
// 辞書（internal/i18n）のキー（flashKeys）から表示言語で引く。
var flashMessages = map[string]string{}

func init() { registerFlash(adminFlashKeys...) }

// adminFlashKeys は記事・ユーザー・設定・メディアなどの画面が出す通知のキー。
var adminFlashKeys = []string{
	"saved", "published", "created", "deleted", "unlocked", "logged_out", "submitted", "rejected", "approved",
	"scheduled", "token_revoked", "backup_restored", "backup_relogin", "settings_saved",
	"remote_published", "remote_publish_failed", "remote_unpublished",
	"unpublished", "unpublished_reflecting", "unpublished_manual",
	"user_created", "user_updated", "user_password_updated", "user_deleted", "user_reassigned",
	"media_saved", "media_deleted", "media_uploaded", "theme_saved", "structure_saved", "card_images_saved",
}

// adminTemplateFuncs は管理画面のテンプレート関数 templateFuncs に、日時をサイトのタイムゾーン loc（Config.Location。
// Server.timeLocation と同じ）で出す formatTime・formatTimePtr を加えたものを返す。
func adminTemplateFuncs(loc *time.Location) template.FuncMap {
	funcs := maps.Clone(templateFuncs)
	funcs["formatTime"] = func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.In(loc).Format(displayTimeLayout)
	}
	funcs["formatTimePtr"] = func(t *time.Time) string {
		if t == nil || t.IsZero() {
			return ""
		}
		return t.In(loc).Format(displayTimeLayout)
	}
	return funcs
}

var templateFuncs = template.FuncMap{
	// asset は静的アセットの URL を、内容のハッシュ付き（/static/<name>?v=<hash>）で返す。
	"asset":       static.URL,
	"statusLabel": statusLabel,
	"statusLabelFor": func(st article.Status, lang string) string {
		key := "status_draft"
		switch st {
		case article.StatusPublished:
			key = "status_published"
		case article.StatusDeleted:
			key = "status_deleted"
		case article.StatusReview:
			key = "status_review"
		case article.StatusScheduled:
			key = "status_scheduled"
		}
		return i18n.Translate(lang, key)
	},
	"statusKey": func(st article.Status) string {
		switch st {
		case article.StatusPublished:
			return "status_published"
		case article.StatusDeleted:
			return "status_deleted"
		case article.StatusReview:
			return "status_review"
		case article.StatusScheduled:
			return "status_scheduled"
		}
		return "status_draft"
	},
	"roleKey": func(r auth.Role) string {
		switch r {
		case auth.RoleAdmin:
			return "role_admin"
		case auth.RoleEditor:
			return "role_editor"
		}
		return "role_writer"
	},
	"statusBadge": func(st article.Status) string {
		switch st {
		case article.StatusPublished:
			return "bg-neutral-100 text-neutral-800"
		case article.StatusDeleted:
			return "bg-neutral-200 text-neutral-600"
		case article.StatusReview:
			return "status-review"
		case article.StatusScheduled:
			return "status-scheduled"
		}
		return "bg-neutral-100 text-neutral-700"
	},
	"roleLabelFor": func(r auth.Role, lang string) string {
		key := "role_writer"
		switch r {
		case auth.RoleAdmin:
			key = "role_admin"
		case auth.RoleEditor:
			key = "role_editor"
		}
		return i18n.Translate(lang, key)
	},
	"fileSize": formatFileSize,
	// contentPath は記事（/articles/<slug>）・ページ（/<slug>）の公開 URL のパス。
	"contentPath": contentPath,
	// formatCount は PV などの数を 1,234 の形で返す。
	"formatCount": formatCount,
	// avgPerDay は期間の合計を日数で割った1日平均（四捨五入）。
	"avgPerDay": func(total int64, days int) int64 {
		if days <= 0 {
			return 0
		}
		return (total + int64(days)/2) / int64(days)
	},
	// commentKind はワークフローが自動で残したコメント（【差し戻し】など）を色分けするクラス。
	"commentKind": func(content string) string {
		switch {
		case strings.HasPrefix(content, "【差し戻し】"):
			return "comment-reject"
		case strings.HasPrefix(content, "【承認】"):
			return "comment-approve"
		case strings.HasPrefix(content, "【校閲申請】"):
			return "comment-request"
		}
		return ""
	},
	// signed は文字数の増減を「+12」「-3」「±0」の形で返す。
	"signed": func(n int) string {
		switch {
		case n > 0:
			return fmt.Sprintf("+%d", n)
		case n < 0:
			return fmt.Sprintf("%d", n)
		}
		return "±0"
	},
	"userName": func(u *auth.User) string {
		if u == nil {
			return ""
		}
		if u.DisplayName != "" {
			return u.DisplayName
		}
		return u.Username
	},
}

func statusLabel(st article.Status) string {
	switch st {
	case article.StatusPublished:
		return "公開中"
	case article.StatusDeleted:
		return "ゴミ箱"
	case article.StatusReview:
		return "校閲待ち"
	case article.StatusScheduled:
		return "予約投稿"
	}
	return "下書き"
}

// renderer は echo.Renderer を実装する html/template のラッパー。
// ページは各レイアウトの "layout" として描画し、それ以外の名前はパーシャル（partials/ の define 名）として描画する。
// 公開サイトのページ・パーシャルは "public/<name>" の名前で描画する。
type renderer struct {
	partials       *template.Template
	pages          map[string]*template.Template
	publicPartials *template.Template
}

// newRenderer は fsys のテンプレートを読み込む。管理画面の日時（formatTime・formatTimePtr）はサイトのタイムゾーン loc で出す。
func newRenderer(fsys fs.FS, loc *time.Location) (*renderer, error) {
	partials, pages, err := parseTemplateSet(fsys, "admin", adminTemplateFuncs(loc), pageNames)
	if err != nil {
		return nil, err
	}
	publicPartials, publicPages, err := parseTemplateSet(fsys, "public", publicTemplateFuncs, publicPageNames)
	if err != nil {
		return nil, err
	}
	for name, t := range publicPages {
		pages["public/"+name] = t
	}
	return &renderer{partials: partials, pages: pages, publicPartials: publicPartials}, nil
}

// parseTemplateSet は dir/layout.html と dir/partials/*.html を土台に、names のページをそれぞれ複製して読み込む。
// 戻り値の1つ目はパーシャル描画用の土台。
func parseTemplateSet(fsys fs.FS, dir string, funcs template.FuncMap, names []string) (*template.Template, map[string]*template.Template, error) {
	base, err := template.New(dir).Funcs(funcs).
		ParseFS(fsys, dir+"/layout.html", dir+"/partials/*.html")
	if err != nil {
		return nil, nil, fmt.Errorf("parse %s layout: %w", dir, err)
	}
	pages := make(map[string]*template.Template, len(names))
	for _, name := range names {
		t, err := base.Clone()
		if err != nil {
			return nil, nil, fmt.Errorf("clone %s layout for %s: %w", dir, name, err)
		}
		if _, err := t.ParseFS(fsys, dir+"/"+name+".html"); err != nil {
			return nil, nil, fmt.Errorf("parse %s/%s: %w", dir, name, err)
		}
		pages[name] = t
	}
	// Clone は実行前にしか呼べないため、全ページを複製し終えてからパーシャル用に使う。
	return base, pages, nil
}

func (r *renderer) Render(w io.Writer, name string, data any, c echo.Context) error {
	if t, ok := r.pages[name]; ok {
		return t.ExecuteTemplate(w, "layout", data)
	}
	if partial, ok := strings.CutPrefix(name, "public/"); ok {
		return r.publicPartials.ExecuteTemplate(w, partial, data)
	}
	return r.partials.ExecuteTemplate(w, name, data)
}

// page はすべてのページテンプレートに渡すデータ。ページ固有の値は Data に入れる。
type page struct {
	SiteName  string
	Version   string
	Title     string
	User      *auth.User
	CSRFToken string
	Flash     string
	FlashKey  string
	// ReflectKey は、通知に反映の操作（「今すぐサイトに反映」・完了の見届け）を添えるかを admin.js の showFlash が決めるキー。
	ReflectKey string
	// FlashError は Flash をエラー（赤）として表示するか。
	FlashError bool
	Data       any
	// Translator は表示言語（Lang）と {{.T}}・{{.THtml}} を持つ。
	i18n.Translator
	CurrentPath string
	ReaderSite  readerDestination
	// TimeZone は日時の入力欄と表示に使うサイトのタイムゾーンの略称（例: JST。Server.timeLocation）。公開サーバーの予約の
	// 入力欄（remote_schedule_picker）の見出しに出し、記事の予約の入力欄（editData.TimeZone）とそろえる。
	TimeZone string
	// FaviconURL・FaviconType は <link rel="icon"> に出す Favicon の URL と MIME タイプ。
	FaviconURL  string
	FaviconType string
	// Sites はデスクトップモードでサイトが2つ以上あるとき、ヘッダーのサイト切り替えメニューに並べる開いているサイト。
	// サイトが1つだけのとき、またはログインしていないときは空。
	Sites []siteMenuItem
	// WindowScript はデスクトップモードで、この画面を開いている画面として数えてもらう接続のスクリプト（WindowPath）。
	// デスクトップモードでなければ空。
	WindowScript template.HTML
	// Desktop はデスクトップモードか。更新のお知らせ・自動バックアップの状態・「sorus を終了」を出す。
	Desktop bool
	// QuitPending はデスクトップモードで、まだサイトに反映していない予約の数（PendingScheduledReflects）。
	// 0 でなければ、「sorus を終了」は終わらせ方を選ぶ確認の画面（GET DesktopQuitPath）を開く。
	QuitPending int
	// RemoteConnected は公開サーバーへの接続が設定されているか。「届いた原稿」のメニューに使う。
	RemoteConnected bool
	// SiteOperations は「サイト運用」をメニューに出すか（公開サーバーに管理者の招待で接続している。canPushSettings）。
	SiteOperations bool
	// SiteSettingsReadOnly は、公開サイトの設定（外観・サイト構成など）を変えられない PC か（siteSettingsReadOnly）。そのメニューを出さない。
	SiteSettingsReadOnly bool
	// GeneralSettingsHidden は「基本設定」をメニューに出さないか（generalSettingsHidden）。
	GeneralSettingsHidden bool
	// RemoteDirty は公開サーバーへ未反映の設定の種類（"general"・"category"・"theme"・"structure"・"media" の順）。公開サーバーに
	// 接続していないとき・未反映が無いときは空。RemoteCanPush は「公開サーバーへ反映する」のボタンを置くか
	// （remoteSender）。どちらも、いまの利用者がいまの招待で送れるものだけを数える。
	// RemoteInviteUnusable は、招待が使えないと分かっているか（inviteUnusable）。反映のボタンの代わりに、招待の入れ直しへ進むボタンを置く。
	// RemoteBannerStandby は未反映が無くてもバナーを隠して置く画面か（メディアライブラリ。タグを変えたら JS が出す）。
	// 共通バナー（layout.html）が使う（handlers_remote.go の layoutRemoteState）。
	RemoteDirty               []string
	RemoteDirtyArticles       map[string]remoteDirtyArticle
	RemoteDirtyArticleSummary remoteDirtyArticleSummary
	RemoteCanPush             bool
	RemoteInviteUnusable      bool
	RemoteBannerStandby       bool
	// RemoteAutoSend は、画面で保存した変更を公開サーバーへ自動で反映するか。RemoteSending は、いま反映しているか（終わるまでバナーを隠す）。
	RemoteAutoSend bool
	RemoteSending  bool
	// RemoteSend は、ボタンを押して始めた記事の送信の進み具合か、まだ見せていない結果（無ければ nil。remote_send.go）。
	RemoteSend *remoteSendView
	// MultilingualEnabled は公開コンテンツの多言語対応を有効にしているか（isMultilingualEnabled）。OFF なら管理画面の
	// 翻訳・英語版の作成・言語の絞り込みなどを出さない（テンプレートは $.MultilingualEnabled で参照する）。
	MultilingualEnabled bool
	// AIEnabled は AI 機能を使えるか（aiEnabled。マスタースイッチ）。false なら AI のボタン・メニュー・AI 設定・MCP 連携を
	// DOM ごと出さない（テンプレートは $.AIEnabled で参照する）。AIForcedOffByEnv は環境変数 SORUS_AI で強制的に OFF に
	// しているか（基本設定の「AI機能を使う」を変えられないことを示す）。
	AIEnabled        bool
	AIForcedOffByEnv bool
	// PublishMethod は「公開先」の画面（/admin/publish・/admin/settings/remote）の先頭に出す方式の切り替えのタブと
	// 共通の方式バナー（partials/publish_method_banner.html）のデータ。ほかの画面では nil（publish_method.go）。
	PublishMethod *publishMethodView
	// AISwitch は AI の画面（AI・外部連携・使う AI・外部の AI アプリとつなぐ）の先頭に出す「AI機能を使う」のスイッチと
	// 公開サーバーの状態のデータ（partials/ai_tabs.html）。管理者がその3画面を開いたときだけ入れ、ほかでは nil
	// （handlers_ai_integrations.go の layoutAISwitch）。
	AISwitch *aiIntegrationsData
}

// pageTitle は管理画面のページの題名（<title>）を、表示言語の辞書から引く。
func pageTitle(c echo.Context, key string) string { return i18n.Translate(string(language(c)), key) }

// AtPath は表示中の画面の URL のパス（クエリを除く）が paths のどれかか。ナビ・タブの aria-current に使う。
func (p page) AtPath(paths ...string) bool {
	current, _, _ := strings.Cut(p.CurrentPath, "?")
	for _, path := range paths {
		if current == path {
			return true
		}
	}
	return false
}

// render はページ name を layout に埋め込んで code で返す。
// ログイン中のユーザー・CSRF トークン・?flash= のトースト通知は自動で設定する。
func (s *Server) render(c echo.Context, code int, name, title string, data any) error {
	flash := c.QueryParam("flash")
	if _, ok := flashMessages[flash]; !ok {
		flash = ""
	}
	return s.renderPage(c, code, name, title, data, flash, false)
}

// renderError は msg をエラーのトースト通知として表示するページを返す。
func (s *Server) renderError(c echo.Context, code int, name, title, msg string, data any) error {
	return s.renderPage(c, code, name, title, data, msg, true)
}

func (s *Server) renderPage(c echo.Context, code int, name, title string, data any, flash string, flashError bool) error {
	lang := language(c)
	p := page{
		SiteName:    s.getSiteName(),
		Version:     version.Version,
		Title:       title,
		CSRFToken:   csrfToken(c),
		Flash:       flash,
		FlashKey:    flash,
		FlashError:  flashError || flashErrorKeys[flash],
		Data:        data,
		Translator:  i18n.Translator{Lang: string(lang)},
		CurrentPath: c.Request().URL.RequestURI(),
		ReaderSite:  s.readerDestination("/"),
		TimeZone:    s.now().In(s.timeLocation()).Format("MST"),
		Desktop:     s.cfg.Desktop,
	}
	p.AIForcedOffByEnv = s.aiEnvForcedOff()
	p.AIEnabled = !p.AIForcedOffByEnv && s.aiEnabledSetting()
	// AI 機能が OFF のサイトでは、AI アプリ（MCP）に触れないパスワード変更の通知にする。
	if flash == "user_password_updated" && !p.AIEnabled {
		flash = flashPasswordUpdatedNoAI
	}
	// 閲覧制限中の公開専用モードの OAuth の同意画面（本人を確かめる前）は、タイトルにもサイト名を出さない（oauthHidesSiteName）。
	if hide, _ := c.Get(hideSiteNameContextKey).(bool); hide {
		p.SiteName = ""
	}
	// ログインしていない画面（ログイン・OAuth の同意画面）では使わないため、ログイン中だけ読む。
	if user, ok := auth.UserFromContext(c); ok && user != nil {
		p.MultilingualEnabled = s.isMultilingualEnabled()
	}
	p.User, _ = auth.UserFromContext(c)
	if key, ok := flashKeys[flash]; ok {
		p.Flash = flashText(string(lang), p.User, key)
		// 反映の状態の文と操作は、「サイトに反映」を使える管理者にだけ出す。
		if p.User != nil && p.User.HasRole(auth.RoleAdmin) {
			p.ReflectKey = flash
			if note, ok := flashReflectNotes[c.QueryParam("reflect")]; ok {
				p.Flash += i18n.Translate(string(lang), note)
				p.ReflectKey = c.QueryParam("reflect")
			}
		}
	}
	p.FaviconURL, p.FaviconType = s.layoutFavicon()
	if p.User != nil && p.User.HasRole(auth.RoleEditor) {
		remote := s.loadRemoteConfig()
		p.RemoteConnected = remote.connected()
		p.SiteOperations = s.canPushSettings(remote)
		p.SiteSettingsReadOnly = s.siteSettingsReadOnly()
		p.GeneralSettingsHidden = s.generalSettingsHidden()
	}
	if s.cfg.Sites != nil && p.User != nil {
		p.Sites = s.layoutSites(string(lang))
	}
	p.WindowScript = s.windowScriptFor(c)
	s.layoutRemoteState(c, &p)
	s.layoutPublishMethod(&p)
	s.layoutAISwitch(c, &p)
	if s.cfg.Desktop && p.User != nil {
		p.QuitPending = s.quitPending(c)
	}
	return c.Render(code, name, p)
}

// layoutFavicon は管理画面・公開サイトのレイアウトの <link rel="icon"> に出す Favicon の URL と MIME タイプを返す。
// 既定の Favicon は /static/ の不変キャッシュで配信するため、ほかの静的アセットと同じく内容のハッシュを付ける。
func (s *Server) layoutFavicon() (url, mimeType string) {
	url, mimeType = s.favicon()
	if url == DefaultFaviconURL {
		url = static.URL(strings.TrimPrefix(DefaultFaviconURL, "/static/"))
	}
	return url, mimeType
}

// flashErrorKeys はエラー（赤）として表示する通知のキー。
var flashErrorKeys = map[string]bool{
	"remote_publish_failed": true, "remote_published_attachments_failed": true, flashRemoteScheduleFailed: true,
	"publish_method_unavailable": true,
}

// flashKeys は通知のキーから、表示言語の文言を引く辞書のキーへの対応（registerFlash は同じ名前のキーを入れる）。
// token_created は ?flash= では受け付けず、トークンを発行した画面が renderPage へ直接渡す。
var flashKeys = map[string]string{"token_created": "token_created"}

// flashReflectNotes は、?reflect=（reflectAfterPublish の結果）から、通知に続けて出す反映の状態の文を引く辞書のキーへの対応。
var flashReflectNotes = map[string]string{
	flashPublishedReflecting: "reflect_note_started",
	flashPublishedManual:     "reflect_note_manual",
	flashPublishedNoTarget:   "reflect_note_no_target",
}

// flashAskAdminKeys は、次にすることが管理者だけの操作（「サイトに反映」・「公開先」の設定）の通知と、管理者でない人に
// 代わりに出す文（管理者に頼む）の辞書のキー。
var flashAskAdminKeys = map[string]string{
	flashPublishedManual:   "published_manual_ask_admin",
	flashPublishedNoTarget: "published_no_target_ask_admin",
	"unpublished_manual":   "unpublished_manual_ask_admin",
}

// flashText は、通知の辞書のキー key を user に見せる文にする。
func flashText(lang string, user *auth.User, key string) string {
	if ask, ok := flashAskAdminKeys[key]; ok && (user == nil || !user.HasRole(auth.RoleAdmin)) {
		key = ask
	}
	return i18n.Translate(lang, key)
}

// langCookieContextKey は、要求を受けたサイトの表示言語の Cookie の名前（auth.CookieNames の Lang）を
// echo.Context に入れるキー。Server.routes が要求ごとに入れる。
const langCookieContextKey = "server.langCookie"

// langCookieName は、要求を受けたサイトの表示言語の Cookie の名前を返す。
func langCookieName(c echo.Context) string {
	if name, ok := c.Get(langCookieContextKey).(string); ok {
		return name
	}
	return auth.CookieNamesFor("").Lang
}

func language(c echo.Context) i18n.Lang {
	// 管理画面の ?lang= は記事の言語（一覧の絞り込み・翻訳先）なので、表示言語には使わない（Cookie に従う）。
	if q := c.QueryParam("lang"); q != "" && !isAdminPath(c.Request().URL.Path) {
		return i18n.Normalize(q)
	}
	if cookie, err := c.Cookie(langCookieName(c)); err == nil && cookie.Value != "" {
		return i18n.Normalize(cookie.Value)
	}
	return i18n.FromAcceptLanguage(c.Request().Header.Get("Accept-Language"))
}

func localizedMessage(c echo.Context, key string) string {
	return i18n.Translate(string(language(c)), key)
}
