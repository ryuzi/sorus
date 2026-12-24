package server

import (
	"net/http"

	"github.com/labstack/echo/v4"

	"sorus/internal/i18n"
)

// 「サイト運用」の「公開サーバーの AI 連携」。公開サーバーで外部の AI アプリとの連携（MCP・OAuth・同期 API の mcp_*）を使えるかを、同期 API の
// get_ai・set_ai で確かめ、その場で切り替える。この PC の AI 機能の ON/OFF（handlers_ai_switch.go）とは別に持ち、どちらを変えても、もう
// 一方は変わらない。確認・変更・失敗の扱いは閲覧制限・メンテナンス表示と共通（remote_setting.go）。

var aiRemote = remoteSetting{outcomeUnknown: "remote_ai_outcome_unknown"}

// remoteAIView は画面に出す、公開サーバーの AI 連携の状態。
type remoteAIView struct {
	Enabled bool `json:"enabled"`
	// Locked は、公開サーバーの環境変数で OFF に固定されていて、切り替えられないか。
	Locked       bool   `json:"locked"`
	Summary      string `json:"summary"`
	CheckedLabel string `json:"checked_label"`
}

// handleRemoteAI は、公開サーバーの AI 連携の状態を返す。POST なら、フォームの enabled（"1"・"0"）に切り替えてから、公開サーバーが返した
// 状態を返す。
func (s *Server) handleRemoteAI(c echo.Context) error {
	cfg, lang, err := s.remoteSettingRequest(c)
	if err != nil {
		return err
	}
	req, phase := SyncRequest{Action: SyncActionGetAI}, remotePhaseRead
	if c.Request().Method == http.MethodPost {
		on := formChecked(c, "enabled")
		req, phase = SyncRequest{Action: SyncActionSetAI, AIEnabled: &on}, remotePhaseSent
	}
	var out SyncAIResponse
	if err := callRemoteSetting(c.Request().Context(), cfg, req, &out, func() bool { return out.Action == req.Action }); err != nil {
		re, ok := asRemoteError(c, err)
		if !ok {
			return err
		}
		return c.JSON(http.StatusBadGateway, aiRemote.failure(lang, re, phase))
	}
	summary := "remote_ai_off"
	switch {
	case out.ForcedOff:
		summary = "remote_ai_forced"
	case out.Enabled:
		summary = "remote_ai_on"
	}
	return c.JSON(http.StatusOK, remoteAIView{Enabled: out.Enabled, Locked: out.ForcedOff,
		Summary: i18n.Translate(string(lang), summary), CheckedLabel: remoteCheckedLabel(lang, s.now())})
}

// syncAI は、公開サーバーの AI 連携の状態を返す。set_ai なら切り替えてから返す（環境変数で固定していれば、何も変えない）。
func (s *Server) syncAI(c echo.Context, req *SyncRequest) error {
	if req.Action == SyncActionSetAI {
		if req.AIEnabled == nil {
			return echo.NewHTTPError(http.StatusBadRequest, "ai_enabled を指定してください")
		}
		if !s.aiEnvForcedOff() {
			if err := upsertSetting(s.db, settingAIEnabled, formatAIEnabled(*req.AIEnabled)); err != nil {
				return err
			}
		}
	}
	return c.JSON(http.StatusOK, SyncAIResponse{Action: req.Action, Enabled: s.aiEnabled(), ForcedOff: s.aiEnvForcedOff()})
}
