package server

// AI 機能の ON/OFF（handlers_ai_switch.go）の保存。この PC だけに効き、公開サーバーの AI 連携は「サイト運用」で切り替える
// （handlers_remote_ai.go）。OFF にするときは、許可済みの AI アプリの連携と API トークンを取り消すこともできる（OFF にすると MCP 連携の
// 画面が無くなり、後から取り消す入口が無くなるため、OFF にする時点で選べるようにする）。
//
// 管理者は AI 機能が OFF でも AI 設定を開ける。

import (
	"net/http"

	"github.com/labstack/echo/v4"

	"sorus/internal/auth"
)

// aiIntegrationsPath は AI 機能のスイッチの保存先と、旧管理画面の転送元。
const aiIntegrationsPath = "/admin/settings/ai-integrations"

func init() {
	registerFlash("ai_integrations_saved_on", "ai_integrations_saved_off", "ai_integrations_revoked", "ai_integrations_forced")
}

// aiIntegrationsData は AI 設定の共通スイッチに渡すデータ。
type aiIntegrationsData struct {
	// AIEnabledSetting は基本設定で保存した AI 機能の ON/OFF（環境変数の強制 OFF を含めない）。
	AIEnabledSetting bool
	// LocalTokens・LocalApps はこの PC で発行済みの MCP の API トークンと、許可中の AI アプリの連携の数。
	LocalTokens int
	LocalApps   int
	// RemoteSwitch は、公開サーバーの AI 連携を「サイト運用」で切り替えられるか（招待が管理者）。
	RemoteSwitch bool
}

func (s *Server) aiIntegrationsData(c echo.Context) aiIntegrationsData {
	ctx := c.Request().Context()
	d := aiIntegrationsData{AIEnabledSetting: s.aiEnabledSetting(), RemoteSwitch: s.canPushSettings(s.loadRemoteConfig())}
	_ = s.db.GetContext(ctx, &d.LocalTokens, `SELECT COUNT(*) FROM mcp_tokens`)
	_ = s.db.GetContext(ctx, &d.LocalApps, `SELECT COUNT(*) FROM oauth_tokens WHERE revoked_at IS NULL
		AND julianday(COALESCE(refresh_expires_at, expires_at)) > julianday(?)`, s.now().UTC())
	return d
}

// layoutAISwitch は管理者が AI 設定の各タブを開いたとき、共通スイッチのデータを p.AISwitch に入れる。
func (s *Server) layoutAISwitch(c echo.Context, p *page) {
	if p.User == nil || !p.User.HasRole(auth.RoleAdmin) || s.cfg.PublicOnly || !p.AtPath(aiSettingsPath, "/admin/settings/mcp") {
		return
	}
	d := s.aiIntegrationsData(c)
	p.AISwitch = &d
}

// handleAIIntegrations は旧管理画面の URL を AI 設定へ転送する。
func (s *Server) handleAIIntegrations(c echo.Context) error {
	target := aiSettingsPath
	if query := c.QueryString(); query != "" {
		target += "?" + query
	}
	return c.Redirect(http.StatusSeeOther, target)
}

// handleAIIntegrationsSave は、この PC の AI 機能の ON/OFF を保存する。OFF にするときに revoke_integrations が付いていれば、この PC の
// MCP の API トークンと AI アプリの連携をすべて取り消す。
func (s *Server) handleAIIntegrationsSave(c echo.Context) error {
	if s.aiEnvForcedOff() {
		return c.Redirect(http.StatusSeeOther, aiSettingsPath+"?flash=ai_integrations_forced")
	}
	on := formChecked(c, settingAIEnabled)
	if err := upsertSetting(s.db, settingAIEnabled, formatAIEnabled(on)); err != nil {
		return err
	}
	flash := "ai_integrations_saved_on"
	if !on {
		flash = "ai_integrations_saved_off"
	}
	if !on && c.FormValue("revoke_integrations") == "1" {
		tokens, apps, err := revokeAllMCPAccess(c.Request().Context(), s.db, s.now())
		if err != nil {
			return err
		}
		c.Logger().Infof("ai integrations: revoked %d MCP tokens and %d OAuth app connections", tokens, apps)
		flash = "ai_integrations_revoked"
	}
	return c.Redirect(http.StatusSeeOther, aiSettingsPath+"?flash="+flash)
}
