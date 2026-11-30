package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
)

// 公開サーバーの AI アプリ（MCP）が公開中の記事に出した変更案は、公開サーバーの fetch_pending の Proposals で PC に届く。
// PC は届いた案を自分の同じ記事（同じ ID）の変更案として写し（mcp.Proposal.Remote）、PC で作られた案と同じく、編集画面で
// 差分を確かめて「編集欄に反映」し、保存したときに記事に入れる（公開中の記事は、いつもどおり保存と同時に公開サーバーへ送る）。
// 写した案を反映・破棄したら、公開サーバーの案も resolve_proposal の discard で消す。消せなかった（つながらないなど）ときは
// 印（remoteProposalDoneKeyPrefix + 記事 ID = 案の ID）を残し、次に取得したときに写し直さず、もう一度消しにいく。
//
// 写すのは、受け取りの権限（校閲待ちを読める招待）で「届いた原稿」やダッシュボードの一覧を読んだとき（remoteInboxItems・
// handleRemotePending）。PC に同じ記事が無い案は写さず、「届いた原稿」から公開サーバーの記事に直接反映・破棄する。
// Proposals を返さない古い公開サーバーでは何もしない（公開中の記事への案は、古い公開サーバーでは受け付けない）。
// AI 機能が OFF の PC でも何もしない（変更案は扱わない。handlers_ai_switch.go）。

const (
	// remoteProposalDoneKeyPrefix は、この PC で反映・破棄したが公開サーバーからまだ消せていない案の ID を置く settings のキーの接頭辞。
	remoteProposalDoneKeyPrefix = "remote_proposal_done:"
	// remoteProposalTimeout は、公開サーバーの案を消す要求を待つ時間の上限。
	remoteProposalTimeout = 10 * time.Second
)

// remoteProposalState は公開サーバーの公開中の記事への案と、この PC との関係。
type remoteProposalState struct {
	// Mirrored は、この PC の同じ記事に写してある案の記事 ID。
	Mirrored map[string]bool
	// Done は、この PC で反映・破棄済みで、公開サーバーから消すのを待っている案の記事 ID（「届いた原稿」には出さない）。
	Done map[string]bool
	// Changed は、写した案が増えた・置き換わった・消えたか（ダッシュボードの「AI からの変更案」を読み直す）。
	Changed bool
}

// syncRemoteProposals は公開サーバーの fetch_pending の応答 queue のうち、公開中の記事への案（Proposals）を、この PC の同じ記事に
// 写す。同じ記事に新しい案が来たら前の案を置き換えるのと同じく、どちらの案でも新しいほうを残す: この PC の案（AI アプリが PC で
// 作った案）より届いた案が新しければ置き換え、この PC の案のほうが新しければ上書きせず、公開サーバーの古い案を消す。
// 公開サーバーで消えた・置き換わった案の写しは消す。PC で反映・破棄済みの案は写さず、公開サーバーから消し直す。
func (s *Server) syncRemoteProposals(ctx context.Context, cfg remoteConfig, queue *SyncPendingResponse) (remoteProposalState, error) {
	st := remoteProposalState{Mirrored: map[string]bool{}, Done: map[string]bool{}}
	if queue == nil || queue.Proposals == nil || !s.aiEnabled() {
		return st, nil
	}
	// 公開サーバーに今ある案（どの一覧の記事でも）。写しが古くなっていないかを確かめるのに使う。
	remote := map[string]string{}
	for _, list := range [][]SyncPendingArticle{queue.Articles, queue.Scheduled, queue.Drafts, queue.Proposals} {
		for _, p := range list {
			if p.PendingProposal != nil {
				remote[p.ID] = p.PendingProposal.ID
			}
		}
	}
	for _, p := range queue.Proposals {
		pp := p.PendingProposal
		if pp == nil {
			continue
		}
		a, err := s.articles.GetByID(p.ID)
		if errors.Is(err, article.ErrNotFound) || (err == nil && a.Status == article.StatusDeleted) {
			continue
		}
		if err != nil {
			return st, err
		}
		done, err := s.remoteProposalDone(ctx, p.ID)
		if err != nil {
			return st, err
		}
		if done == pp.ID {
			st.Done[p.ID] = true
			// 消せなくても次に取得したときにもう一度試す。
			_ = s.discardRemoteProposal(ctx, cfg, p.ID, pp.ID)
			continue
		}
		if done != "" {
			// 前に消そうとした案は、公開サーバーで新しい案に置き換わっている。
			if err := s.clearRemoteProposalDone(ctx, p.ID, done); err != nil {
				return st, err
			}
		}
		cur, err := mcp.LoadProposal(ctx, s.db, p.ID)
		if err != nil {
			return st, err
		}
		if cur != nil && !cur.Remote && cur.CreatedAt.After(pp.CreatedAt) {
			// 公開サーバーの案は、この PC の新しい案に置き換わった。印を残してから消す（消せなければ次に取得したときにもう一度試す）。
			if err := s.markRemoteProposalDone(ctx, p.ID, pp.ID); err != nil {
				return st, err
			}
			st.Done[p.ID] = true
			_ = s.discardRemoteProposal(ctx, cfg, p.ID, pp.ID)
			continue
		}
		st.Mirrored[p.ID] = true
		if cur != nil && cur.ID == pp.ID {
			continue
		}
		if err := s.saveRemoteProposal(ctx, p.ID, pp); err != nil {
			return st, err
		}
		st.Changed = true
	}
	// 一覧が上限で切れているときは、載らなかった案の写しを消してしまわないよう、古い写しの片付けをしない。
	if len(queue.Proposals) >= maxPendingArticles {
		return st, nil
	}
	stale, err := s.staleRemoteProposals(ctx, remote)
	if err != nil {
		return st, err
	}
	for _, p := range stale {
		ok, err := mcp.DeleteProposal(ctx, s.db, p.ArticleID, p.ID)
		if err != nil {
			return st, err
		}
		st.Changed = st.Changed || ok
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM settings WHERE key > ? AND key < ? AND substr(key, ?) NOT IN (SELECT value FROM json_each(?))`,
		remoteProposalDoneKeyPrefix, keyPrefixEnd(remoteProposalDoneKeyPrefix), len(remoteProposalDoneKeyPrefix)+1, jsonKeys(remote)); err != nil {
		return st, fmt.Errorf("server: clear remote proposal marks: %w", err)
	}
	return st, nil
}

// keyPrefixEnd は settings のキーを接頭辞 prefix で範囲検索するときの上限（prefix の最後の文字を1つ進めた文字列）を返す。
func keyPrefixEnd(prefix string) string {
	b := []byte(prefix)
	b[len(b)-1]++
	return string(b)
}

// jsonKeys は m のキーの JSON 配列を返す。
func jsonKeys(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	b, _ := json.Marshal(keys)
	return string(b)
}

// saveRemoteProposal は公開サーバーの記事 articleID に届いている案 pp を、この PC の同じ記事の変更案として保存する（前の案は置き換える）。
func (s *Server) saveRemoteProposal(ctx context.Context, articleID string, pp *SyncProposalSummary) error {
	p := mcp.Proposal{ID: pp.ID, ArticleID: articleID, Kind: pp.Kind, CreatedAt: pp.CreatedAt.UTC(),
		ProposedByName: pp.ProposedBy, Connection: pp.Connection, Remote: true}
	if p.Kind == "" {
		p.Kind = mcp.ProposalEdit
	}
	if pp.HasTitle {
		title := pp.Title
		p.Changes.Title = &title
	}
	if pp.HasExcerpt {
		excerpt := pp.Excerpt
		p.Changes.Excerpt = &excerpt
	}
	if pp.HasContent {
		content := pp.ContentMarkdown
		p.Changes.ContentMarkdown = &content
	}
	value, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("server: encode remote proposal: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`,
		mcp.ProposalKeyPrefix+articleID, string(value)); err != nil {
		return fmt.Errorf("server: save remote proposal: %w", err)
	}
	return nil
}

// staleRemoteProposals は、この PC にある写した案のうち、公開サーバーに同じ案がもう無いもの（remote は記事 ID → 今ある案の ID）を返す。
func (s *Server) staleRemoteProposals(ctx context.Context, remote map[string]string) ([]mcp.Proposal, error) {
	var values []string
	if err := s.db.SelectContext(ctx, &values, `SELECT value FROM settings WHERE key > ? AND key < ? AND json_extract(value, '$.remote') = 1`,
		mcp.ProposalKeyPrefix, keyPrefixEnd(mcp.ProposalKeyPrefix)); err != nil {
		return nil, fmt.Errorf("server: list remote proposals: %w", err)
	}
	var out []mcp.Proposal
	for _, v := range values {
		var p mcp.Proposal
		if json.Unmarshal([]byte(v), &p) != nil || p.ID == "" || !p.Remote {
			continue
		}
		if remote[p.ArticleID] != p.ID {
			out = append(out, p)
		}
	}
	return out, nil
}

// remoteProposalDone は記事 articleID について、この PC で反映・破棄したが公開サーバーからまだ消せていない案の ID を返す（無ければ空）。
func (s *Server) remoteProposalDone(ctx context.Context, articleID string) (string, error) {
	var id string
	err := s.db.GetContext(ctx, &id, `SELECT value FROM settings WHERE key = ?`, remoteProposalDoneKeyPrefix+articleID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("server: load remote proposal mark: %w", err)
	}
	return id, nil
}

// clearRemoteProposalDone は記事 articleID の印が proposalID のときだけ消す。
func (s *Server) clearRemoteProposalDone(ctx context.Context, articleID, proposalID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM settings WHERE key = ? AND value = ?`,
		remoteProposalDoneKeyPrefix+articleID, proposalID); err != nil {
		return fmt.Errorf("server: clear remote proposal mark: %w", err)
	}
	return nil
}

// dismissRemoteProposal は、公開サーバーから写した案 proposalID（記事 articleID）をこの PC で反映・破棄した後に、公開サーバーの
// 案も消す。先に印を残し、消せたら印を外す。公開サーバーに接続していない・受け取りの権限が無い・つながらないときは印を残す
// （次に受け取りの権限で一覧を読んだときに消し直す）。この PC の操作は終わっているため、失敗してもエラーにはしない。
func (s *Server) dismissRemoteProposal(ctx context.Context, articleID, proposalID string) error {
	ctx = context.WithoutCancel(ctx)
	if err := s.markRemoteProposalDone(ctx, articleID, proposalID); err != nil {
		return err
	}
	cfg, err := s.requireRemote(auth.CanFetchPending, "変更案の確認")
	if err != nil {
		return err
	}
	return s.discardRemoteProposal(ctx, cfg, articleID, proposalID)
}

// markRemoteProposalDone は記事 articleID の公開サーバーの案 proposalID を、この PC では済んだ（公開サーバーから消すのを待つ）と記録する。
func (s *Server) markRemoteProposalDone(ctx context.Context, articleID, proposalID string) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`,
		remoteProposalDoneKeyPrefix+articleID, proposalID); err != nil {
		return fmt.Errorf("server: mark remote proposal: %w", err)
	}
	return nil
}

// mcpProposalReplaced は、この PC の AI アプリ（MCP）の変更案が同じ記事の前の案 prev を置き換えた後に呼ばれる。prev が公開サーバーから
// 写した案なら、PC で破棄したときと同じく公開サーバーの案も消す（消せなければ印を残し、次に一覧を読んだときに消し直す）。
func (s *Server) mcpProposalReplaced(ctx context.Context, prev mcp.Proposal) {
	if !prev.Remote || prev.ID == "" || prev.ArticleID == "" {
		return
	}
	if err := s.dismissRemoteProposal(ctx, prev.ArticleID, prev.ID); err != nil {
		s.echo.Logger.Warnf("mcp: dismiss replaced remote proposal for %s: %v", prev.ArticleID, err)
	}
}

// discardRemoteProposal は公開サーバーの記事 articleID の案 proposalID を resolve_proposal の discard で消し、消せた（もう無い）ら
// 印を外す。ほかの PC の編集中の印は案を消すだけなので引き継がない（force は記事の変更に使う印の確認だけを飛ばす）。
func (s *Server) discardRemoteProposal(ctx context.Context, cfg remoteConfig, articleID, proposalID string) error {
	callCtx, cancel := context.WithTimeout(ctx, remoteProposalTimeout)
	defer cancel()
	err := callRemote(callCtx, cfg, SyncRequest{Action: SyncActionResolveProposal, ArticleID: articleID,
		ProposalAction: SyncProposalDiscard, ProposalID: proposalID, Force: true, ClientID: s.remoteClientID(ctx)}, nil)
	var re *remoteError
	if err != nil && !(errors.As(err, &re) && re.Status == http.StatusNotFound) {
		return err
	}
	return s.clearRemoteProposalDone(ctx, articleID, proposalID)
}
