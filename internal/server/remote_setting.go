package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/auth"
	"sorus/internal/i18n"
)

// PC から、接続した公開サーバーの設定（閲覧制限・メンテナンス表示）を確認・変更する仕組みの共通部分。設定ごとの違いは
// remoteSetting（失敗の伝え方）と各ファイル（PC 側 handlers_remote_site_access.go・handlers_remote_maintenance.go、
// 公開サーバー側 handlers_sync_site_access.go・maintenance.go）。独自テーマは「公開サーバーへ反映する」（sync_settings）
// で送り、古い公開サーバーの見分け方（remoteActionUnsupported）だけを共有する。
//
// 設定の状態はこの PC に保存せず、公開サーバーが返した状態だけを表示する。応答が送った action のものでない・読めないとき、
// 古い公開サーバー（未対応の action）のときは「分からない」とし、成功とは見せない。変更を送った後に応答が無い・読めない・
// 公開サーバーのエラー（5xx）なら反映されたかどうか分からないと伝え、自動ではやり直さない。

const (
	// remoteSettingTimeout は公開サーバーへの1回の要求の制限時間。
	remoteSettingTimeout = 20 * time.Second
	// remoteTimeLayout は画面に出す日時の書式（日本時間）。
	remoteTimeLayout = "2006/01/02 15:04:05"
	// remoteStatusUnknown は失敗の応答の Status（公開サーバーの状態が分からない）。
	remoteStatusUnknown = "unknown"
	// remoteCodeUnreadable は、応答が送った action のものでないことを表す remoteError の Code。
	remoteCodeUnreadable = "unreadable"
)

// remotePhase は失敗した段階: 状態の確認（何も送っていない）、変更を送る前の確認、変更を送った後。
type remotePhase int

const (
	remotePhaseRead remotePhase = iota
	remotePhaseBeforeSend
	remotePhaseSent
)

// remoteSetting は、公開サーバーの設定1つの失敗の伝え方（i18n のキー）。unsupported は古い公開サーバーへの案内、
// outcomeUnknown は送った後で結果が分からないとき、notSent は送る前の確認で失敗したとき、rejected は送ったが公開サーバーが
// 断ったときに続ける文（notSent・rejected は空なら続けない）。unreadableOnRead が false なら、状態の確認で 200 の応答を
// 読めなかったとき（JSON が壊れているなど）は通信が返した文のままにする（閲覧制限の従来の動作）。
type remoteSetting struct {
	unsupported, outcomeUnknown, notSent, rejected string
	unreadableOnRead                               bool
}

var (
	siteAccessRemote = remoteSetting{
		unsupported: "remote_access_unsupported", outcomeUnknown: "remote_access_outcome_unknown", notSent: "remote_access_not_sent"}
	maintenanceRemote = remoteSetting{unreadableOnRead: true,
		unsupported: "remote_maint_unsupported", outcomeUnknown: "remote_maint_outcome_unknown", rejected: "remote_maint_not_changed"}
	maintenancePageRemote = remoteSetting{unreadableOnRead: true,
		unsupported: "remote_maint_unsupported", outcomeUnknown: "remote_maint_page_outcome_unknown", rejected: "remote_maint_page_not_changed"}
)

// remoteSettingFailure は公開サーバーの設定の確認・変更の失敗の応答に共通の項目。設定ごとの応答に埋め込む。
type remoteSettingFailure struct {
	Message string `json:"message"`
	// Status は分からないことを表す "unknown"（remoteStatusUnknown）。
	Status       string `json:"status"`
	RemoteStatus int    `json:"remote_status"`
	// OutcomeUnknown は変更を送った後に失敗し、反映されたかどうか分からないか。
	OutcomeUnknown bool `json:"outcome_unknown,omitempty"`
}

// remoteFailed は、公開サーバーの状態が分からないことを表す失敗の応答を作る。
func remoteFailed(message string, remoteStatus int) remoteSettingFailure {
	return remoteSettingFailure{Message: message, Status: remoteStatusUnknown, RemoteStatus: remoteStatus}
}

// remoteSettingRequest は公開サーバーの設定の画面からの要求の前処理。応答を保存させず（no-store）、ローカルの管理者が
// 管理者のトークンで接続しているかを確かめる（action は断るときの説明に使う操作の名前）。
func (s *Server) remoteSettingRequest(c echo.Context, action string) (remoteConfig, i18n.Lang, error) {
	c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
	cfg, err := s.requireRemote(auth.CanSyncSettings, action)
	return cfg, language(c), err
}

// callRemoteSetting は公開サーバーの同期 API に req を送り、応答を out に読む。応答が受け付けられない（valid が false。
// action が違う・必要な項目が無い）ときは、読み取れない応答（remoteCodeUnreadable）としてエラーにする。
func callRemoteSetting(ctx context.Context, cfg remoteConfig, req SyncRequest, out any, valid func() bool) error {
	ctx, cancel := context.WithTimeout(ctx, remoteSettingTimeout)
	defer cancel()
	if err := callRemote(ctx, cfg, req, out); err != nil {
		return err
	}
	if !valid() {
		return &remoteError{Status: http.StatusOK, Code: remoteCodeUnreadable}
	}
	return nil
}

// remoteActionUnsupported は公開サーバーが、送った action を知らない（古い公開サーバー）と断ったかを返す。
func remoteActionUnsupported(re *remoteError) bool {
	return re.Status == http.StatusBadRequest && strings.HasPrefix(re.Message, "未対応の action")
}

// asRemoteError は err が公開サーバーとの通信の失敗（remoteError）ならそれを返し、原因があればログに残す。
func asRemoteError(c echo.Context, err error) (*remoteError, bool) {
	var re *remoteError
	if !errors.As(err, &re) {
		return nil, false
	}
	if re.cause != nil {
		c.Logger().Warnf("%v", re)
	}
	return re, true
}

// failure は公開サーバーとの通信の失敗 re を、段階 phase に合わせて利用者に見せる失敗にする。
func (rs remoteSetting) failure(lang i18n.Lang, re *remoteError, phase remotePhase) remoteSettingFailure {
	l := string(lang)
	sent := phase == remotePhaseSent
	f := remoteFailed(re.Message, re.Status)
	switch {
	case remoteActionUnsupported(re):
		f.Message = i18n.Translate(l, rs.unsupported)
	case re.Code == remoteCodeUnreadable || (re.Status == http.StatusOK && (sent || rs.unreadableOnRead)):
		f.Message = i18n.Translate(l, "remote_access_unreadable")
		f.OutcomeUnknown = sent
	case re.Status == 0 || re.Status >= http.StatusInternalServerError:
		f.OutcomeUnknown = sent
	}
	switch {
	case f.OutcomeUnknown:
		f.Message = remoteJoin(l, f.Message, rs.outcomeUnknown)
	case phase == remotePhaseBeforeSend && rs.notSent != "":
		f.Message = remoteJoin(l, f.Message, rs.notSent)
	case sent && rs.rejected != "":
		f.Message = remoteJoin(l, f.Message, rs.rejected)
	}
	return f
}

// remoteJoin は文 msg の後に、i18n のキー key の文を空白で続ける。
func remoteJoin(l, msg, key string) string {
	return strings.TrimSpace(msg + " " + i18n.Translate(l, key))
}

// remoteCheckedLabel は公開サーバーに問い合わせた時刻（いま）の表示。
func remoteCheckedLabel(lang i18n.Lang) string {
	return i18n.Translate(string(lang), "remote_access_checked_at", clockNow().In(jst).Format(remoteTimeLayout))
}

// saveSettingAt は settings のキー key に value を、更新日時 at（UTC。SQLite の CURRENT_TIMESTAMP と同じ書式）とともに保存する。
func saveSettingAt(ctx context.Context, ext sqlx.ExecerContext, key, value string, at time.Time) error {
	_, err := ext.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, key, value, at.UTC().Format(settingsTimeLayout))
	return err
}
