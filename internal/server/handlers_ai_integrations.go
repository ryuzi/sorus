package server

// AI 機能の ON/OFF を保存し、公開サーバーへ反映する処理。
//
// AI 機能のマスタースイッチ（handlers_ai_switch.go）は、この PC だけでなく接続している公開サーバーにも効かせる。公開サーバー
// には管理画面が無いため、PC で変えた ai_enabled を「公開サーバーへ反映する」で送り、公開サーバーの外部 AI 連携（MCP・OAuth・
// 同期 API の mcp_*）も止める。PC ごとの使い方でもあるため、公開サーバーの ON/OFF はほかの PC に取り込まない（siteSetting の
// pushOnly）。OFF にするときは、許可済みの AI アプリの連携と API トークンを
// この PC と公開サーバーの両方で取り消すこともできる（AI 機能を OFF にすると MCP 連携の画面が無くなり、後から取り消す
// 入口が無くなるため、OFF にする時点で選べるようにする）。
//
// 管理者は AI 機能が OFF でも AI 設定を開ける。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/auth"
)

// aiIntegrationsPath は AI 機能のスイッチの保存先と、旧管理画面の転送元。
const aiIntegrationsPath = "/admin/settings/ai-integrations"

const (
	// remoteSettingRevokeMCP は、公開サーバーの外部 AI 連携の取り消しを次の「公開サーバーへ反映する」で頼むかを保存する
	// settings のキー（"1"）。公開サーバーが取り消しを受け付けたら消す。
	remoteSettingRevokeMCP = "remote_revoke_mcp_pending"
	// remoteSettingAIState は、最後に確かめた公開サーバーの AI 機能の状態（JSON。remoteAIState）。設定とカテゴリの状態を受け取るたびに
	// 残し、接続先が変わると消すので、無ければ、公開サーバーとまだ比べていない（unsentKinds）。
	remoteSettingAIState = "remote_ai_state"
)

func init() {
	registerFlash("ai_integrations_saved_on", "ai_integrations_saved_off", "ai_integrations_revoked", "ai_integrations_forced",
		"remote_joined_ai_off", "remote_joined_ai_failed")
}

// remoteAIState は最後に確かめた（取り込み・反映の応答）、公開サーバーの AI 機能の状態。AI 機能の ON/OFF は PC ごとの使い方でもある
// ため、この PC には取り込まず、画面に公開サーバーの状態として出す。
type remoteAIState struct {
	// Enabled は公開サーバーで AI 機能（外部 AI 連携を含む）が使えるか。ForcedOff は公開サーバーの環境変数で OFF に固定されているか。
	Enabled   bool `json:"enabled"`
	ForcedOff bool `json:"forced_off,omitempty"`
}

// remoteAIStateSaved は最後に記録した公開サーバーの AI 機能の状態を返す。記録が無ければ nil。
func (s *Server) remoteAIStateSaved() *remoteAIState {
	raw := s.getSetting(remoteSettingAIState, "")
	if raw == "" {
		return nil
	}
	var st remoteAIState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return nil
	}
	return &st
}

// recordRemoteAIState は公開サーバーの状態 state の AI 機能の状態を記録する（同じなら何も書かない）。
func recordRemoteAIState(ctx context.Context, q dbConn, state *SyncSiteState) error {
	b, err := json.Marshal(remoteAIState{Enabled: state.Settings[settingAIEnabled] != "0" && !state.AIForcedOff, ForcedOff: state.AIForcedOff})
	if err != nil {
		return err
	}
	var saved string
	err = sqlx.GetContext(ctx, q, &saved, `SELECT value FROM settings WHERE key = ?`, remoteSettingAIState)
	if err != nil && !errors.Is(err, sql.ErrNoRows) || saved == string(b) {
		return err
	}
	return upsertSettingIn(ctx, q, remoteSettingAIState, string(b))
}

// remoteRevokeMCPPending は、次の反映で公開サーバーの外部 AI 連携の取り消しを頼むか。
func (s *Server) remoteRevokeMCPPending() bool {
	return s.getSetting(remoteSettingRevokeMCP, "") == "1"
}

// setRemoteRevokeMCPPending は公開サーバーの外部 AI 連携の取り消しを頼む印を付ける・外す。
func (s *Server) setRemoteRevokeMCPPending(on bool) error {
	if on {
		return upsertSetting(s.db, remoteSettingRevokeMCP, "1")
	}
	_, err := s.db.Exec(`DELETE FROM settings WHERE key = ?`, remoteSettingRevokeMCP)
	return err
}

// remoteAIResultNote は「公開サーバーへ反映する」の応答 out から、AI 機能の ON/OFF の反映の結果の文に足す文を返す（足すことが無ければ
// 空）。sent はこの PC が送った変更（変えていなければ nil）、revoke は外部 AI 連携の取り消しを頼んだか。
func remoteAIResultNote(out SyncSettingsResponse, sent *SyncSettingChange, revoke bool) string {
	note := ""
	if revoke {
		note += fmt.Sprintf("。公開サーバーで許可済みの AI アプリの連携（%d 件）と API トークン（%d 件）を取り消しました", out.RevokedOAuthApps, out.RevokedMCPTokens)
	}
	switch {
	case sent == nil:
	case sent.Value == "1" && out.State.AIForcedOff:
		note += "。公開サーバーは環境変数 SORUS_AI=off で AI 機能が止められているため、公開サーバーでは OFF のままです"
	case out.State.Settings[settingAIEnabled] == "0":
		note += "。公開サーバーの外部 AI 連携（MCP）も止めました"
	}
	return note
}

// syncRemoteAIOnJoin は公開サーバーに参加した直後に、この PC で決めた AI 機能の ON/OFF だけを公開サーバーへ送る
// （AI 機能を OFF にした PC が参加したのに、公開サーバーの外部 AI 連携が動いたままにならないように）。公開サーバーで違う設定に
// してあれば変えず、未反映のまま残して「公開サーバーへ反映する」で尋ねる。設定を反映できない招待（writer・editor）と、この PC で
// 一度も決めていないときは何もしない。参加後に出す通知のキーを返す。
//
// 送る前に、設定を取り込んで比べる。先に送ると、まだだれも作っていない公開サーバー（SyncSiteState.New）だったことが分からなくなる。
func (s *Server) syncRemoteAIOnJoin(c echo.Context, cfg remoteConfig, role auth.Role) string {
	if !auth.CanSyncSettings(role) {
		return "remote_joined"
	}
	ctx, cancel := context.WithTimeout(c.Request().Context(), remoteJoinTimeout)
	defer cancel()
	pending, err := s.pendingRemoteChanges(ctx, cfg)
	if err != nil {
		c.Logger().Warnf("remote join: compare settings: %v", err)
		return "remote_joined_ai_failed"
	}
	if findChange(pending.settings, settingAIEnabled) == nil {
		return "remote_joined"
	}
	if err = s.pullSite(ctx, cfg, nil); err == nil {
		pending, err = s.pendingRemoteChanges(ctx, cfg)
	}
	if change := findChange(pending.settings, settingAIEnabled); err == nil && change != nil {
		settings := &SyncSettings{Changes: []SyncSettingChange{*change}}
		var out SyncSettingsResponse
		err = callRemote(ctx, cfg, SyncRequest{Action: SyncActionSyncSettings, Settings: settings, KnownCategories: pending.known}, &out)
		if err == nil && out.State == nil {
			err = errRemoteStateMissing
		}
		if err == nil {
			_, err = s.alignSite(ctx, cfg, out.State, siteAlignment{records: pending.records, sent: settings})
		}
	}
	if err != nil {
		// 送れなかった・公開サーバーで違う設定にしてある AI 機能の ON/OFF は、共通バナーの「公開サーバーへ反映する」で送れる。
		c.Logger().Warnf("remote join: sync the AI switch: %v", err)
		return "remote_joined_ai_failed"
	}
	if !s.aiEnabledSetting() {
		return "remote_joined_ai_off"
	}
	return "remote_joined"
}

// aiIntegrationsData は AI 設定の共通スイッチに渡すデータ。
type aiIntegrationsData struct {
	// AIEnabledSetting は基本設定で保存した AI 機能の ON/OFF（環境変数の強制 OFF を含めない）。
	AIEnabledSetting bool
	// LocalTokens・LocalApps はこの PC で発行済みの MCP の API トークンと、許可中の AI アプリの連携の数。
	LocalTokens int
	LocalApps   int
	// RemoteConnected は公開サーバーに接続しているか。RemoteHost はその接続先、RemoteCanPush は設定を反映できる立場か（招待が admin）。RemoteDirty はこの PC で変えた AI 機能の ON/OFF が未反映か。
	RemoteConnected bool
	RemoteHost      string
	RemoteCanPush   bool
	RemoteDirty     bool
	// RemoteState は最後に確かめた公開サーバーの AI 機能の状態（無ければ nil）。RevokePending は公開サーバーの
	// 外部 AI 連携の取り消しを、まだ頼めていないか。
	RemoteState   *remoteAIState
	RevokePending bool
}

// RemoteMatches は公開サーバーの AI 機能の状態が、この PC の設定と同じか（反映済みか）。
func (d aiIntegrationsData) RemoteMatches() bool {
	return d.RemoteState != nil && !d.RemoteDirty && !d.RevokePending &&
		(d.RemoteState.Enabled == d.AIEnabledSetting || (d.AIEnabledSetting && d.RemoteState.ForcedOff))
}

func (s *Server) aiIntegrationsData(c echo.Context) aiIntegrationsData {
	ctx := c.Request().Context()
	d := aiIntegrationsData{AIEnabledSetting: s.aiEnabledSetting()}
	_ = s.db.GetContext(ctx, &d.LocalTokens, `SELECT COUNT(*) FROM mcp_tokens`)
	_ = s.db.GetContext(ctx, &d.LocalApps, `SELECT COUNT(*) FROM oauth_tokens WHERE revoked_at IS NULL
		AND julianday(COALESCE(refresh_expires_at, expires_at)) > julianday(?)`, s.now().UTC())
	cfg := s.loadRemoteConfig()
	if cfg.connected() {
		d.RemoteConnected = true
		d.RemoteHost = remoteServerHost(cfg.URL)
		if pending, err := s.pendingRemoteChanges(ctx, cfg); err != nil {
			c.Logger().Warnf("remote: compare settings: %v", err)
		} else {
			d.RemoteDirty = findChange(pending.settings, settingAIEnabled) != nil
		}
		d.RemoteState = s.remoteAIStateSaved()
		d.RemoteCanPush = s.canPushSettings(cfg)
		d.RevokePending = d.RemoteCanPush && s.remoteRevokeMCPPending()
	}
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

// handleAIIntegrationsSave は AI 機能の ON/OFF を保存する。OFF にするときに revoke_integrations が付いていれば、この PC の
// MCP の API トークンと AI アプリの連携をすべて取り消し、公開サーバーに接続していれば次の「公開サーバーへ反映する」で
// 公開サーバーの連携も取り消してもらう。公開サーバーの ON/OFF と違う値を保存したら、公開サーバーへ未反映になる（共通バナーから
// 反映できる。ほかの PC が公開サーバーの ON/OFF を変えていても、この画面で見て保存した値として送る）。
func (s *Server) handleAIIntegrationsSave(c echo.Context) error {
	if s.aiEnvForcedOff() {
		return c.Redirect(http.StatusSeeOther, aiSettingsPath+"?flash=ai_integrations_forced")
	}
	on := formChecked(c, settingAIEnabled)
	revoke := !on && c.FormValue("revoke_integrations") == "1"
	if err := upsertSetting(s.db, settingAIEnabled, formatAIEnabled(on)); err != nil {
		return err
	}
	flash := "ai_integrations_saved_on"
	if !on {
		flash = "ai_integrations_saved_off"
	}
	if revoke {
		tokens, apps, err := revokeAllMCPAccess(c.Request().Context(), s.db, s.now())
		if err != nil {
			return err
		}
		c.Logger().Infof("ai integrations: revoked %d MCP tokens and %d OAuth app connections", tokens, apps)
		flash = "ai_integrations_revoked"
		if s.canPushSettings(s.loadRemoteConfig()) {
			if err := s.setRemoteRevokeMCPPending(true); err != nil {
				return err
			}
		}
	}
	if st := s.remoteAIStateSaved(); st != nil && !st.ForcedOff && s.canPushSettings(s.loadRemoteConfig()) {
		if err := recordRemoteSetting(c.Request().Context(), s.db, settingAIEnabled, formatAIEnabled(st.Enabled)); err != nil {
			return err
		}
	}
	return c.Redirect(http.StatusSeeOther, aiSettingsPath+"?flash="+flash)
}
