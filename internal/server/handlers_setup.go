package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/markdown"
)

const (
	// SetupPath はデスクトップモードの「はじめに」画面（最初のユーザーの登録）の URL パス。
	SetupPath = "/admin/setup"
	// setupRestorePath は「はじめに」画面の「バックアップから始める」の送信先。
	setupRestorePath = SetupPath + "/restore"

	settingStarterPageIDs = "starter_page_ids"

	// maxSetupDisplayName・maxSetupSiteName は表示名・サイト名の上限の文字数。
	maxSetupDisplayName = 50
	maxSetupSiteName    = 100
	// maxPasswordBytes は bcrypt が扱えるパスワードの上限のバイト数。
	maxPasswordBytes = 72
)

func init() {
	if !slices.Contains(pageNames, "setup") {
		pageNames = append(pageNames, "setup")
	}
	registerFlash("setup_restored")
}

// setupData は setup.html に渡すデータ。パスワードは入力し直してもらうため持たない。
type setupData struct {
	Mode        string
	InviteCode  string
	DisplayName string
	Username    string
	SiteName    string
	Starter     string
	// Errors は入力の誤り（画面の上にまとめて出す）。
	Errors []string
	// Done は、すでに管理者がいるため登録できないことを伝える表示か。
	Done bool
	// CanRestore は「バックアップから始める」を出すか（「はじめに」が済んでいないときだけ）。
	CanRestore bool
	// MaxRestoreSize・MaxRestoreBytes は「バックアップから始める」で選べるファイルの上限。
	MaxRestoreSize  string
	MaxRestoreBytes int64
}

// registerSetupRoutes は「はじめに」画面を、CSRF 保護済み・ログイン不要の /admin グループに登録する（デスクトップモードだけ）。
func (s *Server) registerSetupRoutes(admin *echo.Group) {
	admin.GET("/setup", s.handleSetupPage)
	admin.POST("/setup", s.handleSetup)
	admin.POST("/setup/restore", s.handleSetupRestore)
}

// setupDone は「はじめに」が済んでいる（管理者を登録済み）かを返す。sorus import と同じ auth.SetupDone で判定する。
// デスクトップ版でユーザーを作るのは「はじめに」（最初の管理者）・バックアップからの復元・管理者の操作（ユーザーの追加と
// 記事の取り込み。sorus import も「はじめに」の後だけ）だけのため、済んでいなければユーザーは1人もいない。
func (s *Server) setupDone() (bool, error) {
	return auth.SetupDone(s.db)
}

// requireSetup は、「はじめに」が済んでいなければ「はじめに」画面（「バックアップから始める」を含む）以外の /admin への
// 要求をすべて SetupPath へ送るミドルウェア。HTMX の要求には HX-Redirect ヘッダーを付けて 401 を返す。
func (s *Server) requireSetup(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if p := c.Request().URL.Path; p == SetupPath || p == setupRestorePath {
			return next(c)
		}
		done, err := s.setupDone()
		if err != nil {
			return err
		}
		if done {
			return next(c)
		}
		if c.Request().Header.Get("HX-Request") == "true" {
			c.Response().Header().Set("HX-Redirect", SetupPath)
			return echo.ErrUnauthorized
		}
		return c.Redirect(http.StatusSeeOther, SetupPath)
	}
}

// handleSetupPage は「はじめに」画面を返す。登録済みなら管理画面へ送る。
func (s *Server) handleSetupPage(c echo.Context) error {
	done, err := s.setupDone()
	if err != nil {
		return err
	}
	if done {
		return c.Redirect(http.StatusSeeOther, "/admin")
	}
	var d setupData
	if err := s.setRestoreOption(&d); err != nil {
		return err
	}
	if auth.ValidUsername(s.cfg.SuggestedUsername) {
		d.Username = strings.TrimSpace(s.cfg.SuggestedUsername)
	}
	// 環境変数などで決めたサイト名があれば初期値にする（既定の名前は、以前の小文字の綴りも含めて入れず、自分のサイト名を考えてもらう）。
	if siteName := s.getSiteName(); !strings.EqualFold(siteName, DefaultSiteName) {
		d.SiteName = siteName
	}
	return s.render(c, http.StatusOK, "setup", pageTitle(c, "setup_title"), d)
}

// handleSetup は最初のユーザーを管理者として登録し、サイト名を保存してログインさせる。
// 管理者が1人でもいれば何も変えずに 403 を返す（あとから「はじめに」をやり直して管理者を乗っ取れない）。
func (s *Server) handleSetup(c echo.Context) error {
	if done, err := s.setupDone(); err != nil {
		return err
	} else if done {
		return s.renderSetupDone(c)
	}

	mode := strings.TrimSpace(c.FormValue("mode"))
	d := setupData{Username: strings.TrimSpace(c.FormValue("username"))}
	password, confirm := c.FormValue("password"), c.FormValue("password_confirm")
	lang := string(language(c))
	var cfg remoteConfig
	var info *remoteTokenInfo
	if mode == "invite" {
		d.Mode = "invite"
		d.InviteCode = c.FormValue("invite_code")
		d.Errors = validateSetupCredentials(lang, d.Username, password, confirm)
		var err error
		cfg, info, err = prepareInviteJoin(d.InviteCode, s.now())
		if err != nil {
			d.Errors = append(d.Errors, errorText(lang, err))
		}
		if len(d.Errors) > 0 {
			return s.renderSetupErrors(c, d)
		}
		if msg := checkInviteConnection(c, cfg); msg != "" {
			d.Errors = []string{msg}
			return s.renderSetupErrors(c, d)
		}
		name := []rune(strings.TrimSpace(info.Subject))
		d.DisplayName = string(name[:min(len(name), maxSetupDisplayName)])
		d.Starter = "empty"
		d.SiteName = DefaultSiteName
		if u, err := url.Parse(cfg.URL); err == nil && u.Hostname() != "" {
			d.SiteName = u.Hostname()
		}
	} else {
		d.Mode = "create"
		d.DisplayName = strings.TrimSpace(c.FormValue("display_name"))
		d.SiteName = strings.TrimSpace(c.FormValue("site_name"))
		d.Starter = c.FormValue("site_starter")
		if !slices.Contains([]string{"blog", "docs", "site", "empty"}, d.Starter) {
			d.Starter = "blog"
		}
		if d.Errors = validateSetup(lang, d, password, confirm); len(d.Errors) > 0 {
			return s.renderSetupErrors(c, d)
		}
	}

	user, err := s.createSetupUser(d, password)
	if errors.Is(err, auth.ErrSetupDone) {
		return s.renderSetupDone(c)
	}
	if err != nil {
		return err
	}
	s.setSiteName(d.SiteName)

	redirect := "/admin"
	if info != nil {
		flash, err := s.completeInviteJoin(c, user, cfg, info)
		if err != nil {
			return err
		}
		redirect += "?flash=" + flash
	}
	session, err := auth.CreateSession(s.db, user.ID, s.cfg.SessionDuration)
	if err != nil {
		return err
	}
	auth.SetSessionCookie(c, s.cookies.Session, session, s.cfg.SecureCookie)
	return c.Redirect(http.StatusSeeOther, redirect)
}

func (s *Server) createSetupUser(d setupData, password string) (*auth.User, error) {
	tx, err := s.db.Beginx()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	user, err := auth.CreateFirstUser(tx, d.Username, d.DisplayName, password, auth.RoleAdmin)
	if err != nil {
		return nil, err
	}
	// 招待で参加する PC はサイトの設定を書かない（この PC で変えていない項目として、公開サーバーの値を取り込む）。
	if d.Mode != "invite" {
		if err := upsertSetting(tx, "site_name", d.SiteName); err != nil {
			return nil, err
		}
		if err := applySetupStarter(tx, user.ID, d.Starter); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return user, nil
}

// applySetupStarter は「はじめに」で選んだサイトのたたき台（blog・docs・site・empty）の公開サイトの構成・テーマ・見本の
// ページを保存する。docs・site は同じ名前の標準テーマ（site は「ウェブサイト」）にする。blog・empty はテーマを書かない:
// 未設定なら既定のテーマ（theme.Default）になり、はじめにの前に取り込んだ設定のテーマがあればそのまま使う。
func applySetupStarter(tx *sqlx.Tx, userID, starter string) error {
	sections := []FrontSection{{Type: FrontSectionArticleList}}
	menu := []MenuItem{}
	// themeID はたたき台のテーマ（空ならテーマの設定に触れない）。
	themeID := ""
	// frontPage はトップに出す固定ページのスラッグ（空ならトップは新着記事の一覧）。
	frontPage := ""
	var pages []struct{ title, slug, body, parent string }
	switch starter {
	case "docs":
		themeID, frontPage = "docs", "guide"
		pages = append(pages, struct{ title, slug, body, parent string }{"はじめに", "guide", "# はじめに\n\nこのサイトの使い方をまとめます。", ""}, struct{ title, slug, body, parent string }{"インストール", "installation", "# インストール\n\n導入手順をここに記載します。", "guide"})
		sections = []FrontSection{{Type: FrontSectionHero, Pages: []string{"guide"}}, {Type: FrontSectionCards, Pages: []string{"guide", "installation"}}}
		menu = []MenuItem{{Label: "ガイド", Type: MenuItemGroup, Children: []MenuItem{{Label: "はじめに", Type: MenuItemPage, Target: "guide"}, {Label: "インストール", Type: MenuItemPage, Target: "installation"}}}}
	case "site":
		themeID, frontPage = "site", "about"
		pages = append(pages, struct{ title, slug, body, parent string }{"紹介", "about", "# このサイトについて\n\n活動や作品をご紹介します。", ""}, struct{ title, slug, body, parent string }{"お問い合わせ", "contact", "# お問い合わせ\n\n連絡先をご案内します。", ""})
		sections = []FrontSection{{Type: FrontSectionHero, Pages: []string{"about"}}, {Type: FrontSectionCards, Pages: []string{"about", "contact"}}, {Type: FrontSectionArticleList}}
		menu = []MenuItem{{Label: "紹介", Type: MenuItemPage, Target: "about"}, {Label: "お問い合わせ", Type: MenuItemPage, Target: "contact"}}
	case "empty":
		sections = []FrontSection{}
	}
	pageIDs := map[string]string{}
	starterIDs := make([]string, 0, len(pages))
	for _, p := range pages {
		idBytes := make([]byte, 16)
		if _, err := rand.Read(idBytes); err != nil {
			return err
		}
		id := hex.EncodeToString(idBytes)
		pageIDs[p.slug] = id
		rendered, err := markdown.Render(p.body)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO articles (id,title,slug,content_markdown,content_html,lang,translation_group_id,author_id,category_id,status,kind,parent_id,published_at)
			VALUES (?,?,?,?,?,'ja',?,?,1,'published','page',NULLIF(?,''),CURRENT_TIMESTAMP)`, id, p.title, p.slug, p.body, rendered.HTML, id, userID, pageIDs[p.parent]); err != nil {
			return err
		}
		starterIDs = append(starterIDs, id)
	}
	menuJSON, _ := json.Marshal(menu)
	sectionsJSON, _ := json.Marshal(sections)
	settings := map[string]string{settingSiteMenu: string(menuJSON), settingFrontSections: string(sectionsJSON)}
	if len(starterIDs) > 0 {
		starterJSON, _ := json.Marshal(starterIDs)
		settings[settingStarterPageIDs] = string(starterJSON)
	}
	if themeID != "" {
		settings["theme"] = themeID
	}
	if frontPage != "" {
		settings[settingFrontPage] = frontPage
	}
	for key, value := range settings {
		if _, err := tx.Exec(`INSERT INTO settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=CURRENT_TIMESTAMP`, key, value); err != nil {
			return err
		}
	}
	return nil
}

// handleSetupRestore は「はじめに」画面の「バックアップから始める」。別の PC で作ったバックアップ（Zip）を、
// アカウントを作る前のこの PC に復元し、ログイン画面へ送る（復元した DB にその人のアカウントがある）。
// 「はじめに」が済む前だけ受け付け、済んでいれば何も変えずに 403 を返す（あとから他人のデータで置き換えさせない）。
// フォームは設定画面の復元と同じく fetch（XMLHttpRequest）で X-CSRF-Token ヘッダーを付けて送り、検査と上限も同じ。
func (s *Server) handleSetupRestore(c echo.Context) error {
	if !s.backupMu.TryLock() {
		return errBackupBusy
	}
	defer s.backupMu.Unlock()
	if err := s.setupRestoreRefused(c, "setup_restore_done_refused"); err != nil {
		return err
	}
	extendDeadlines(c)
	zipPath, err := s.receiveBackupUpload(c)
	if err != nil {
		return err
	}
	defer os.Remove(zipPath)
	// 受け取っている間に「はじめに」が済んでいたら、作ったばかりのアカウントを置き換えない。
	if err := s.setupRestoreRefused(c, "setup_restore_raced"); err != nil {
		return err
	}
	if err := s.restoreUploadedBackup(c, zipPath); err != nil {
		return err
	}
	c.Logger().Infof("backup: restored from upload on the setup screen")
	return c.JSON(http.StatusOK, backupRestoreResponse{
		Message:  localizedMessage(c, "setup_restored"),
		Redirect: auth.DefaultLoginPath + "?flash=setup_restored",
	})
}

// setupRestoreRefused は、「はじめに」が済んでいて「バックアップから始める」を受け付けないとき、辞書のキー doneKey の
// 文言で理由を伝える 403 を返す。済んでいなければ nil を返す。
func (s *Server) setupRestoreRefused(c echo.Context, doneKey string) error {
	done, err := s.setupDone()
	if err != nil || !done {
		return err
	}
	return echo.NewHTTPError(http.StatusForbidden, localizedMessage(c, doneKey))
}

// setRestoreOption は「バックアップから始める」を出すか（「はじめに」が済んでいないときだけ）と、選べるファイルの上限を d に入れる。
func (s *Server) setRestoreOption(d *setupData) error {
	done, err := s.setupDone()
	if err != nil {
		return err
	}
	d.CanRestore = !done
	d.MaxRestoreSize, d.MaxRestoreBytes = formatByteSize(s.cfg.MaxRestoreSize), s.cfg.MaxRestoreSize
	return nil
}

// renderSetupErrors は入力の誤り（d.Errors）を出して「はじめに」画面を 422 で返し直す。
func (s *Server) renderSetupErrors(c echo.Context, d setupData) error {
	if err := s.setRestoreOption(&d); err != nil {
		return err
	}
	return s.render(c, http.StatusUnprocessableEntity, "setup", pageTitle(c, "setup_title"), d)
}

// renderSetupDone は、すでに登録済みのため「はじめに」を受け付けないことを 403 で伝える。
func (s *Server) renderSetupDone(c echo.Context) error {
	return s.render(c, http.StatusForbidden, "setup", pageTitle(c, "setup_title"), setupData{Done: true})
}

// validateSetup は「はじめに」画面の入力を検査し、誤りを画面に出す文言（表示言語 lang）で返す。
func validateSetup(lang string, d setupData, password, confirm string) []string {
	var errs []string
	msg := func(key string, args ...any) { errs = append(errs, i18n.Translate(lang, key, args...)) }
	switch n := utf8.RuneCountInString(d.DisplayName); {
	case n == 0:
		msg("setup_err_display_name_required")
	case n > maxSetupDisplayName:
		msg("setup_err_display_name_long", maxSetupDisplayName)
	}
	errs = append(errs, validateSetupCredentials(lang, d.Username, password, confirm)...)
	switch n := utf8.RuneCountInString(d.SiteName); {
	case n == 0:
		msg("setup_err_site_name_required")
	case n > maxSetupSiteName:
		msg("setup_err_site_name_long", maxSetupSiteName)
	}
	return errs
}

func validateSetupCredentials(lang, username, password, confirm string) []string {
	var errs []string
	msg := func(key string, args ...any) { errs = append(errs, i18n.Translate(lang, key, args...)) }
	if !auth.ValidUsername(username) {
		msg("setup_err_username_invalid")
	}
	switch {
	case len(password) < 8:
		msg("setup_err_password_short")
	case len(password) > maxPasswordBytes:
		msg("setup_err_password_long", maxPasswordBytes)
	case password != confirm:
		msg("setup_err_password_mismatch")
	}
	return errs
}
