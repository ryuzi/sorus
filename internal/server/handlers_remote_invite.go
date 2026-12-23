package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/auth"
	"sorus/internal/i18n"
)

// 「公開サーバー」画面の招待コードでの参加と、サイト管理者向けの招待の発行・一覧・取り消し。
// ブラウザはローカルの /admin/settings/remote/join と /admin/remote/* を呼び、ローカル CMS が公開サーバーの
// 同期 API（issue_invite・list_tokens・revoke_token）へ中継する。トークンと招待コードは、発行した直後の
// 応答で1回だけブラウザに渡し、ローカル CMS には保存しない。

// remoteJoinTimeout は参加するときの接続の確認の制限時間。返事を待つ人を長く待たせない。
const remoteJoinTimeout = 20 * time.Second

func init() {
	registerFlash("remote_joined")
}

// remoteRole はロールを、参加する人に見せる言葉にしたもの。
type remoteRole struct {
	Label       string
	Description string
}

// inviteRoles は招待で選べるロール。
var inviteRoles = []auth.Role{auth.RoleWriter, auth.RoleEditor, auth.RoleAdmin}

// roleWordsFor は lang（ja・en）でのロールの言葉を返す（辞書の remote_role_<ロール> と remote_role_<ロール>_desc）。
// 招待に使わないロールは、ロールの名前をそのまま返す。
func roleWordsFor(role auth.Role, lang string) remoteRole {
	if !slices.Contains(inviteRoles, role) {
		return remoteRole{Label: string(role)}
	}
	key := "remote_role_" + string(role)
	return remoteRole{Label: i18n.Translate(lang, key), Description: i18n.Translate(lang, key+"_desc")}
}

// formatDateFor は日付を lang（ja・en）の書き方にする（辞書の remote_date_ymd。日本語は 2026年10月28日、英語は 2026-10-28）。
func formatDateFor(t time.Time, lang string) string {
	t = t.In(jst)
	return i18n.Translate(lang, "remote_date_ymd", t.Year(), int(t.Month()), t.Day())
}

// expiryText は有効期限 exp を日本語で「2027年10月28日まで（あと365日）」の形で返す。expiryTextFor の日本語版。
func expiryText(exp, now time.Time) string { return expiryTextFor(exp, now, string(i18n.JA)) }

// expiryTextFor は有効期限 exp を lang（ja・en）で「2027年10月28日まで（あと365日）」の形で返す。日数は日本時間の暦の
// 日付で数える。今日のうちに切れるなら「今日の 14:00 まで」、期限切れなら「期限切れ（…まで）」。
func expiryTextFor(exp, now time.Time, lang string) string {
	if !now.Before(exp) {
		return i18n.Translate(lang, "remote_expiry_expired", formatDateFor(exp, lang))
	}
	e, n := exp.In(jst), now.In(jst)
	days := int(time.Date(e.Year(), e.Month(), e.Day(), 0, 0, 0, 0, time.UTC).
		Sub(time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC)).Hours() / 24)
	if days == 0 {
		return i18n.Translate(lang, "remote_expiry_today", e.Format("15:04"))
	}
	return i18n.Translate(lang, "remote_expiry_days", formatDateFor(exp, lang), days)
}

// pingRemote は公開サーバーに存在しない action を送り、トークンが受け入れられるかを確かめる。公開サーバーは
// トークンを検証してから action を判定するため、400（未対応の action）が返れば接続できたと分かる。
// 接続できたときは公開サーバーの HTTP ステータスと nil、できなければ remoteError を返す。
func pingRemote(ctx context.Context, cfg remoteConfig) (int, error) {
	err := callRemote(ctx, cfg, SyncRequest{Action: remotePingAction}, nil)
	var re *remoteError
	switch {
	case err == nil:
		return http.StatusOK, nil
	case errors.As(err, &re) && re.Status == http.StatusBadRequest:
		return re.Status, nil
	}
	return 0, err
}

// prepareInviteJoin は招待コードの形式と有効期限を確かめ、接続設定と招待の情報を返す。
func prepareInviteJoin(raw string, now time.Time) (remoteConfig, *remoteTokenInfo, error) {
	if strings.TrimSpace(raw) == "" {
		return remoteConfig{}, nil, newLocalizedError("remote_join_code_required")
	}
	inv, err := DecodeInviteCode(raw)
	if err != nil {
		return remoteConfig{}, nil, err
	}
	base, syncPath, err := normalizeRemoteURL(inv.URL)
	if err != nil {
		return remoteConfig{}, nil, err
	}
	cfg := remoteConfig{URL: base, SyncPath: syncPath, Token: normalizeRemoteToken(inv.Token)}
	info, err := parseRemoteToken(cfg.Token, now)
	if err != nil {
		return remoteConfig{}, nil, err
	}
	if info.Expired {
		return remoteConfig{}, nil, newLocalizedError("remote_join_code_expired")
	}
	return cfg, info, nil
}

// checkInviteConnection は接続を確かめ、失敗したときはこの PC の表示言語で理由を返す。
func checkInviteConnection(c echo.Context, cfg remoteConfig) string {
	ctx, cancel := context.WithTimeout(c.Request().Context(), remoteJoinTimeout)
	defer cancel()
	if _, err := pingRemote(ctx, cfg); err != nil {
		// 公開サーバーの文言はログにだけ残し、利用者には結果コードに対応する PC 側の文言を出す。
		c.Logger().Warnf("%v", err)
		lang := string(language(c))
		msg := i18n.Translate(lang, "remote_join_not_joined")
		var re *remoteError
		if errors.As(err, &re) {
			msg += remoteErrorText(lang, re.Status, syncResultCode(re.Status, re.Code))
		}
		return msg
	}
	return ""
}

// completeInviteJoin は接続設定を保存し、AI 機能の設定を送り、公開サーバーの設定と画像を確かめて、記事の取り込みを始める。
func (s *Server) completeInviteJoin(c echo.Context, user *auth.User, cfg remoteConfig, info *remoteTokenInfo) (string, error) {
	if err := s.saveRemoteConfig(cfg); err != nil {
		return "", err
	}
	flash := s.syncRemoteAIOnJoin(c, cfg, info.Role)
	s.checkNewRemote(c.Request().Context())
	s.StartRemoteBackgroundSync(user)
	return flash, nil
}

// handleRemoteJoin は公開先の設定画面で招待を受け付ける。接続できなければ招待コードを残して画面を表示し直す。
func (s *Server) handleRemoteJoin(c echo.Context) error {
	raw := c.FormValue("invite_code")
	fail := func(msg string) error {
		d := s.remoteSettingsData(c, s.loadRemoteConfig())
		d.JoinCode = strings.TrimSpace(raw)
		return s.renderError(c, http.StatusUnprocessableEntity, "settings_remote", pageTitle(c, "settings_nav_publish"), msg, d)
	}
	cfg, info, err := prepareInviteJoin(raw, s.now())
	if err != nil {
		return fail(errorText(string(language(c)), err))
	}
	if msg := checkInviteConnection(c, cfg); msg != "" {
		return fail(msg)
	}
	flash, err := s.completeInviteJoin(c, currentUser(c), cfg, info)
	if err != nil {
		return err
	}
	return c.Redirect(http.StatusSeeOther, "/admin/settings/remote?flash="+flash)
}

// requireRemoteAdmin は招待の管理に使う保存済みの設定を返す（トークンが admin で期限内であること）。
func (s *Server) requireRemoteAdmin(lang string) (remoteConfig, *remoteTokenInfo, error) {
	cfg, err := s.requireRemote(lang, auth.CanManageInvites, "remote_action_invite")
	if err != nil {
		return cfg, nil, err
	}
	// requireRemote でトークンを読めることは確かめてある。
	info, err := parseRemoteToken(cfg.Token, s.now())
	if err != nil {
		return cfg, nil, err
	}
	return cfg, info, nil
}

// remoteTokenItem は「発行した招待」の表の1行。日時と状態は画面にそのまま出せる言葉にする。
type remoteTokenItem struct {
	JTI         string    `json:"jti"`
	Subject     string    `json:"sub"`
	Role        auth.Role `json:"role"`
	RoleLabel   string    `json:"role_label"`
	IssuedAt    string    `json:"issued_at"`
	ExpiresAt   string    `json:"expires_at"`
	Status      string    `json:"status"` // active・expired・revoked
	StatusLabel string    `json:"status_label"`
	IssuedBy    string    `json:"issued_by"`
	// Current はこのアプリが使っている招待か。
	Current bool `json:"current"`
}

// newRemoteTokenItemFor は発行の記録 r を、画面にそのまま出せる言葉（lang は ja・en）にした表の1行にする。
func newRemoteTokenItemFor(r SyncTokenRecord, now time.Time, lang string) remoteTokenItem {
	t := func(key string, args ...any) string { return i18n.Translate(lang, key, args...) }
	item := remoteTokenItem{
		JTI:       r.JTI,
		Subject:   r.Subject,
		Role:      r.Role,
		RoleLabel: roleWordsFor(r.Role, lang).Label,
		IssuedAt:  formatDateFor(r.IssuedAt, lang),
		ExpiresAt: formatDateFor(r.ExpiresAt, lang),
		Current:   r.Current,
	}
	switch {
	case r.RevokedAt != nil:
		item.Status, item.StatusLabel = "revoked", t("remote_token_status_revoked", formatDateFor(*r.RevokedAt, lang))
	case !now.Before(r.ExpiresAt):
		item.Status, item.StatusLabel = "expired", t("remote_token_status_expired")
	default:
		item.Status, item.StatusLabel = "active", t("remote_token_status_active")
	}
	switch r.IssuedVia {
	case TokenIssuedViaAPI:
		item.IssuedBy = r.IssuedBy
	case TokenIssuedViaCLI:
		item.IssuedBy = t("remote_token_issued_cli")
	default:
		item.IssuedBy = t("remote_token_issued_unknown")
	}
	return item
}

// handleRemoteTokens は公開サーバーが記録している発行済みの招待を一覧で返す。
func (s *Server) handleRemoteTokens(c echo.Context) error {
	cfg, _, err := s.requireRemoteAdmin(string(language(c)))
	if err != nil {
		return err
	}
	var out SyncListTokensResponse
	if err := callRemote(c.Request().Context(), cfg, SyncRequest{Action: SyncActionListTokens}, &out); err != nil {
		return remoteFailure(c, err)
	}
	now := s.now()
	items := make([]remoteTokenItem, 0, len(out.Tokens))
	for _, r := range out.Tokens {
		items = append(items, newRemoteTokenItemFor(r, now, string(language(c))))
	}
	return c.JSON(http.StatusOK, map[string]any{
		"tokens": items,
	})
}

// handleRemoteInvite は名前・立場・有効日数を受け取り、公開サーバーで招待を発行して招待コードを返す。
// 招待コードはこの応答でしか受け取れない。
func (s *Server) handleRemoteInvite(c echo.Context) error {
	cfg, _, err := s.requireRemoteAdmin(string(language(c)))
	if err != nil {
		return err
	}
	name := strings.TrimSpace(c.FormValue("name"))
	if name == "" || InviteNameContainsEmail(name) {
		key := "remote_invite_name_required"
		if name != "" {
			key = "invite_name_email"
		}
		return c.JSON(http.StatusUnprocessableEntity, map[string]string{"field": "name", "message": localizedMessage(c, key)})
	}
	role := auth.Role(c.FormValue("role"))
	if !slices.Contains(inviteRoles, role) {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, localizedMessage(c, "remote_invite_role_required"))
	}
	days, err := strconv.Atoi(strings.TrimSpace(c.FormValue("ttl_days")))
	if err != nil || days < 1 || days > maxInviteTTLDays {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, localizedMessagef(c, "remote_invite_ttl", maxInviteTTLDays))
	}
	var out SyncIssueInviteResponse
	req := SyncRequest{Action: SyncActionIssueInvite, Role: string(role), Subject: name, TTLDays: days}
	if err := callRemote(c.Request().Context(), cfg, req, &out); err != nil {
		return remoteFailure(c, err)
	}
	// 古い公開サーバーなど、招待コードとして読めない応答は渡さない。
	if _, err := DecodeInviteCode(out.InviteCode); err != nil {
		return c.JSON(http.StatusBadGateway, map[string]any{"message": localizedMessage(c, "remote_invite_bad_response")})
	}
	lang := string(language(c))
	return c.JSON(http.StatusOK, map[string]any{
		"message":     i18n.Translate(lang, "remote_invite_created", out.Subject, roleWordsFor(out.Role, lang).Label),
		"invite_code": out.InviteCode,
		"jti":         out.JTI,
		"sub":         out.Subject,
		"role_label":  roleWordsFor(out.Role, lang).Label,
		"expires_at":  formatDateFor(out.ExpiresAt, lang),
	})
}

// handleRemoteRevoke は発行済みの招待を公開サーバーで取り消す。このアプリが使っている招待を取り消すには
// confirm_self が要る（公開サーバーも同じ確認をする）。
func (s *Server) handleRemoteRevoke(c echo.Context) error {
	jti := c.Param("jti")
	if !auth.ValidTokenID(jti) {
		return echo.NewHTTPError(http.StatusBadRequest, localizedMessage(c, "remote_revoke_invalid"))
	}
	cfg, info, err := s.requireRemoteAdmin(string(language(c)))
	if err != nil {
		return err
	}
	self := jti == info.ID
	confirmSelf := c.FormValue("confirm_self") != ""
	if self && !confirmSelf {
		return echo.NewHTTPError(http.StatusConflict, localizedMessage(c, "remote_revoke_self_confirm"))
	}
	var out SyncRevokeTokenResponse
	req := SyncRequest{Action: SyncActionRevokeToken, JTI: jti, ConfirmSelf: self && confirmSelf}
	if err := callRemote(c.Request().Context(), cfg, req, &out); err != nil {
		return remoteFailure(c, err)
	}
	lang := string(language(c))
	msg := i18n.Translate(lang, "remote_revoked", out.Token.Subject)
	if self {
		msg = i18n.Translate(lang, "remote_revoked_self", i18n.Translate(lang, "invite_join_hint"))
	}
	return c.JSON(http.StatusOK, map[string]any{
		"message": msg,
		"token":   newRemoteTokenItemFor(out.Token, s.now(), lang),
	})
}

// remoteServerHost は公開サーバーの URL から、画面に見せるホスト名を取り出す。
func remoteServerHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	return u.Host
}
