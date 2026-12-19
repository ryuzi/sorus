package server

import (
	"context"
	"fmt"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// onboardingView はダッシュボードの最上段に出す、新しいサイトの「はじめの3ステップ」（1. 記事を書く → 2. 公開先を選ぶ →
// 3. サイトに反映）。公開先を選べる管理者にだけ、3つとも済むまで出す（済んだステップには「完了」を付ける）。
type onboardingView struct {
	Show bool
	// Wrote は記事（固定ページを除く。ゴミ箱以外）が1件以上あるか。Destination は公開先を選んだか（activePublishMethod）。
	// Reflected は公開先へ一度でも反映できたか（静的サイトは前回の成功した反映、公開サーバーは送った公開中の記事があるか）。
	Wrote, Destination, Reflected bool
	// Remote は公開先が公開サーバーか。3. の案内を変える（公開サーバーには、記事を公開すると送られる）。
	Remote  bool
	Summary publishSummaryView
}

// Next は次にするステップの番号（1〜3）を返す。すべて済んでいれば 0。
func (o onboardingView) Next() int {
	switch {
	case !o.Wrote:
		return 1
	case !o.Destination:
		return 2
	case !o.Reflected:
		return 3
	}
	return 0
}

// dashboardOnboarding は user に出す「はじめの3ステップ」を返す。公開先を選べない人（管理者でない）と、公開用のサーバー
// （PublicOnly。公開先を選ぶ画面が無い）には出さない。
func (s *Server) dashboardOnboarding(ctx context.Context, user *auth.User) (onboardingView, error) {
	var o onboardingView
	if s.cfg.PublicOnly || user == nil || !user.HasRole(auth.RoleAdmin) {
		return o, nil
	}
	method := s.activePublishMethod()
	var status publishStatus
	if method == publishMethodStatic {
		status = s.currentPublishStatus()
	}
	o.Summary = s.publishSummary(ctx, method, status)
	o.Destination = method != ""
	o.Remote = method == publishMethodRemote
	if o.Remote {
		info, err := parseRemoteToken(s.loadRemoteConfig().Token, s.now())
		if err == nil && !auth.CanPublish(info.Role) {
			return o, nil
		}
	}
	if err := s.db.GetContext(ctx, &o.Wrote, `SELECT EXISTS (SELECT 1 FROM articles WHERE kind = ? AND status != ?)`,
		article.KindPost, article.StatusDeleted); err != nil {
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
