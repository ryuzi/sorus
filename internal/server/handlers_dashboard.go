package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// onboardingView は公開先へ反映するまで管理者に出す「はじめの3ステップ」。
type onboardingView struct {
	Show bool
	// Wrote はゴミ箱以外に、未編集の見本ページを除く記事・固定ページがあるか。
	Wrote bool
	// EditPages はゴミ箱以外に見本ページがあるか。
	EditPages bool
	// Destination は公開先を選んだか（activePublishMethod）。
	Destination bool
	// Reflected は公開先へ一度でも反映できたか（静的サイトは前回の成功した反映、公開サーバーは送った公開中の記事があるか）。
	Reflected bool
	// Remote は公開先が公開サーバーか。3. の案内を変える（公開サーバーには、記事を公開すると送られる）。
	Remote  bool
	Summary publishSummaryView
}

// Next は次にするステップの番号（1〜3）を返す。公開先へ反映済みなら 0。
func (o onboardingView) Next() int {
	if o.Destination && o.Reflected {
		return 0
	}
	switch {
	case !o.Wrote:
		return 1
	case !o.Destination:
		return 2
	default:
		return 3
	}
}

// dashboardOnboarding は user に出す「はじめの3ステップ」を返す。公開先を選べない人（管理者でない）と、公開用のサーバー
// （PublicOnly。公開先を選ぶ画面が無い）には出さない。pending は静的サイトに反映していない変更があるか（staticPendingCheck）。
func (s *Server) dashboardOnboarding(ctx context.Context, user *auth.User, pending func() (bool, error)) (onboardingView, error) {
	var o onboardingView
	if s.cfg.PublicOnly || user == nil || !user.HasRole(auth.RoleAdmin) {
		return o, nil
	}
	method := s.activePublishMethod()
	var status publishStatus
	if method == publishMethodStatic {
		status = s.currentPublishStatus()
	}
	o.Summary = s.publishSummary(ctx, method, status, pending)
	o.Destination = method != ""
	o.Remote = method == publishMethodRemote
	if o.Remote {
		info, err := parseRemoteToken(s.loadRemoteConfig().Token, s.now())
		if err == nil && !auth.CanPublish(info.Role) {
			return o, nil
		}
	}
	var starterIDs []string
	if value := s.getSetting(settingStarterPageIDs, ""); value != "" {
		if err := json.Unmarshal([]byte(value), &starterIDs); err != nil {
			starterIDs = nil
		}
	}
	starterIDs = slices.DeleteFunc(starterIDs, func(id string) bool { return id == "" })

	wroteQuery := `SELECT EXISTS (SELECT 1 FROM articles WHERE status != ?)`
	wroteArgs := []any{article.StatusDeleted}
	if len(starterIDs) > 0 {
		editQuery, editArgs, err := sqlx.In(`SELECT EXISTS (SELECT 1 FROM articles WHERE status != ? AND id IN (?))`,
			article.StatusDeleted, starterIDs)
		if err != nil {
			return o, fmt.Errorf("server: onboarding: build starter pages query: %w", err)
		}
		if err := s.db.GetContext(ctx, &o.EditPages, editQuery, editArgs...); err != nil {
			return o, fmt.Errorf("server: onboarding: find starter pages: %w", err)
		}
		wroteQuery, wroteArgs, err = sqlx.In(`SELECT EXISTS (SELECT 1 FROM articles WHERE status != ? AND NOT (id IN (?) AND version = 1))`,
			article.StatusDeleted, starterIDs)
		if err != nil {
			return o, fmt.Errorf("server: onboarding: build articles query: %w", err)
		}
	}
	if err := s.db.GetContext(ctx, &o.Wrote, wroteQuery, wroteArgs...); err != nil {
		return o, fmt.Errorf("server: onboarding: count articles: %w", err)
	}
	switch method {
	case publishMethodStatic:
		o.Reflected = !s.lastReflectStarted().IsZero()
	case publishMethodRemote:
		if err := s.db.GetContext(ctx, &o.Reflected, `SELECT EXISTS (SELECT 1 FROM articles WHERE status = ? AND remote_fingerprint != '')`,
			article.StatusPublished); err != nil {
			return o, fmt.Errorf("server: onboarding: find sent articles: %w", err)
		}
	}
	o.Show = o.Next() != 0
	return o, nil
}
