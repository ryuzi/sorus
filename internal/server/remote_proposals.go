package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
)

// 公開サーバーの AI アプリ（MCP）が公開中・予約中の記事に出した変更案は、公開サーバーの fetch_pending の Proposals（公開中）と
// Scheduled（予約中）に添えて PC に届く。PC での扱いは、案をどこで反映すると読者の見え方が正しく変わるかで決まる。
//
//   - この PC が公開サーバーへ送っている記事（PC に同じ記事があり公開中で、公開方式が公開サーバーで、PC の記事が公開サーバーと
//     同じ版 = remote_updated_at が公開サーバーの更新日時と同じ）への案は、PC の同じ記事の変更案として写し（mcp.Proposal.Remote）、
//     PC で作られた案と同じく編集画面で差分を確かめて反映・保存する。保存すると記事を公開サーバーへ送り、公開サーバーは
//     受け取った記事と同じロックの中で案を消す（publish_article の proposal_id）。送れなければ案は公開サーバーに残り、PC は
//     「反映済み」の印（remoteProposalAppliedKeyPrefix）を残して、次にその記事を送るときに同じ案を名指しする。
//   - それ以外（PC に記事が無い・予約中・PC の記事が公開サーバーより古いなど）の案は写さず、「届いた原稿」で公開サーバーの
//     今の記事との差分を見せ、公開サーバーの記事に直接反映・破棄する（resolve_proposal。差分を見せたときの版を添える）。
//
// 写した案を PC で破棄したら、公開サーバーの案も resolve_proposal の discard で消す。消せなかった（つながらないなど）ときは
// 印（remoteProposalDoneKeyPrefix + 記事 ID = 案の ID）を残し、次に読み直したときにもう一度消しにいく。
//
// 一覧を開く GET（「届いた原稿」・ダッシュボードの一覧）は読むだけで、案の写し・置き換え・破棄・印の後始末は、CSRF で守った
// POST（ダッシュボードが開いたときの読み直し POST /admin/remote/pending と、「差分を見て反映」の POST）だけが行う。
// 取得と適用の順序は Server ごとの錠（refreshRemoteQueue）でそろえ（古い取得の結果で新しい写しを上書きしない）、PC の案との
// 比較と書き込みは1つのトランザクションで行う。Proposals を返さない古い公開サーバーでは何もしない。AI 機能が OFF の PC でも何もしない。

const (
	// remoteProposalDoneKeyPrefix は、この PC で破棄した（PC の新しい案に置き換えた）が公開サーバーからまだ消せていない案の ID を
	// 置く settings のキーの接頭辞。
	remoteProposalDoneKeyPrefix = "remote_proposal_done:"
	// remoteProposalAppliedKeyPrefix は、この PC で反映して保存したが、その記事を公開サーバーへまだ送れていない案の ID を置く
	// settings のキーの接頭辞。公開サーバーの案は、記事を受け取った公開サーバーが消す（PC からは消しにいかない）。
	remoteProposalAppliedKeyPrefix = "remote_proposal_applied:"
	// remoteProposalNoticesKey は、写していない公開サーバーの案（「届いた原稿」で直接反映する案）の一覧を、ダッシュボードに
	// 出すために置く settings のキー。読み直しの POST のたびに書き直す。
	remoteProposalNoticesKey = "remote_proposal_notices"
	// remoteProposalTimeout は、公開サーバーの案を消す要求を待つ時間の上限。
	remoteProposalTimeout = 10 * time.Second
)

// 公開サーバーの案の、この PC での扱い（remoteProposalEntry.Mode）。
const (
	// remoteProposalHidden は一覧に出さない案（この PC で破棄・反映済み、または PC の新しい案に置き換わった案）。
	remoteProposalHidden = "hidden"
	// remoteProposalMirrored は PC の同じ記事に写してある案（編集画面で確かめる）。
	remoteProposalMirrored = "mirrored"
	// remoteProposalMirrorable は写せるがまだ写していない案（「差分を見て反映」の POST で写して編集画面へ案内する）。
	remoteProposalMirrorable = "mirrorable"
	// remoteProposalDirect は写さず、公開サーバーの記事に直接反映・破棄する案。
	remoteProposalDirect = "direct"
)

// remoteProposalEntry は公開サーバーの公開中・予約中の記事1件に届いている案と、この PC での扱い。
type remoteProposalEntry struct {
	// Article は公開サーバーの記事（PendingProposal は nil でない）。
	Article   SyncPendingArticle
	Scheduled bool
	Mode      string
	// superseded は、この PC の新しい案に置き換わったため公開サーバーから消す案か（読み直しの POST で消す）。
	superseded bool
}

// remoteProposalEntries は公開サーバーの取得結果 queue の、公開中（Proposals）と予約中（Scheduled）の記事に届いている案を、
// この PC での扱いとともに返す。読むだけで何も書き換えない。古い公開サーバー・AI 機能が OFF なら nil を返す。
func (s *Server) remoteProposalEntries(ctx context.Context, queue *SyncPendingResponse) ([]remoteProposalEntry, error) {
	if queue == nil || queue.Proposals == nil || !s.aiEnabled() {
		return nil, nil
	}
	var out []remoteProposalEntry
	for _, list := range []struct {
		items     []SyncPendingArticle
		scheduled bool
	}{{queue.Proposals, false}, {queue.Scheduled, true}} {
		for _, p := range list.items {
			if p.PendingProposal == nil {
				continue
			}
			e, err := s.classifyRemoteProposal(ctx, p, list.scheduled)
			if err != nil {
				return nil, err
			}
			out = append(out, e)
		}
	}
	return out, nil
}

// classifyRemoteProposal は公開サーバーの記事 p に届いている案の、この PC での扱いを決める（読むだけ）。
func (s *Server) classifyRemoteProposal(ctx context.Context, p SyncPendingArticle, scheduled bool) (remoteProposalEntry, error) {
	e := remoteProposalEntry{Article: p, Scheduled: scheduled, Mode: remoteProposalDirect}
	pp := p.PendingProposal
	done, err := s.remoteProposalDone(ctx, p.ID)
	if err != nil {
		return e, err
	}
	applied, err := s.remoteProposalApplied(ctx, p.ID)
	if err != nil {
		return e, err
	}
	if done == pp.ID || applied == pp.ID {
		e.Mode = remoteProposalHidden
		return e, nil
	}
	local, err := s.localArticle(p.ID)
	if err != nil {
		return e, err
	}
	if scheduled || !s.canMirrorRemoteProposal(local, p) {
		return e, nil
	}
	cur, err := mcp.LoadProposal(ctx, s.db, p.ID)
	if err != nil {
		return e, err
	}
	switch {
	case cur == nil:
		e.Mode = remoteProposalMirrorable
	case cur.Remote && cur.ID == pp.ID:
		e.Mode = remoteProposalMirrored
	case !cur.Remote && cur.CreatedAt.After(pp.CreatedAt):
		// この PC の AI アプリの案のほうが新しい（同じ記事の案は新しいほうを残す）。
		e.Mode, e.superseded = remoteProposalHidden, true
	default:
		e.Mode = remoteProposalMirrorable
	}
	return e, nil
}

// canMirrorRemoteProposal は公開サーバーの公開中の記事 p への案を、この PC の記事 local に写して編集画面で反映できるか
// （保存するとこの PC が記事を公開サーバーへ送り、PC の記事が公開サーバーと同じ版か）を返す。
func (s *Server) canMirrorRemoteProposal(local *article.Article, p SyncPendingArticle) bool {
	if local == nil || article.ViewStatus(local, clockNow()) != article.StatusPublished || !s.remotePublishActive() {
		return false
	}
	if info, err := parseRemoteToken(s.loadRemoteConfig().Token, time.Now()); err != nil || !auth.CanPublish(info.Role) {
		return false
	}
	return local.RemoteUpdatedAt != nil && !syncUpdatedAtDiffers(p.UpdatedAt, *local.RemoteUpdatedAt)
}

// refreshRemoteProposals は公開サーバーの取得結果 queue を PC に適用する（読み直しの POST だけが refreshRemoteQueue から呼ぶ）。写せる案を写し、PC の新しい案に置き換わった案と破棄した案を公開サーバーから消し、写しが
// 古くなった（公開サーバーで消えた・置き換わった・写せなくなった）案を PC から消し、写さない案をダッシュボードの一覧に置く。
// ダッシュボードの「AI からの変更案」が変わったかを返す。
func (s *Server) refreshRemoteProposals(ctx context.Context, cfg remoteConfig, queue *SyncPendingResponse) (bool, error) {
	if queue == nil || queue.Proposals == nil || !s.aiEnabled() {
		return false, nil
	}
	entries, err := s.remoteProposalEntries(ctx, queue)
	if err != nil {
		return false, err
	}
	// 公開サーバーに今ある案（どの一覧の記事でも）。印が古くなっていないかを確かめるのに使う。
	remote := map[string]string{}
	for _, list := range [][]SyncPendingArticle{queue.Articles, queue.Scheduled, queue.Drafts, queue.Proposals} {
		for _, p := range list {
			if p.PendingProposal != nil {
				remote[p.ID] = p.PendingProposal.ID
			}
		}
	}
	changed := false
	mirrored := map[string]string{}
	notices := []remoteProposalNotice{}
	for _, e := range entries {
		id, pp := e.Article.ID, e.Article.PendingProposal
		if err := s.clearStaleRemoteMarks(ctx, id, pp.ID); err != nil {
			return false, err
		}
		switch e.Mode {
		case remoteProposalHidden:
			if e.superseded {
				if err := s.markRemoteProposalDone(ctx, id, pp.ID); err != nil {
					return false, err
				}
			}
			if done, err := s.remoteProposalDone(ctx, id); err != nil {
				return false, err
			} else if done == pp.ID {
				// 消せなくても次に読み直したときにもう一度試す。
				_ = s.discardRemoteProposal(ctx, cfg, id, pp.ID)
			}
		case remoteProposalMirrored:
			mirrored[id] = pp.ID
		case remoteProposalMirrorable:
			outcome, err := s.mirrorRemoteProposal(ctx, e.Article)
			if err != nil {
				return false, err
			}
			switch outcome {
			case mirrorSaved:
				changed = true
				mirrored[id] = pp.ID
			case mirrorSame:
				mirrored[id] = pp.ID
			case mirrorLocalNewer:
				if err := s.markRemoteProposalDone(ctx, id, pp.ID); err != nil {
					return false, err
				}
				_ = s.discardRemoteProposal(ctx, cfg, id, pp.ID)
			}
		case remoteProposalDirect:
			notices = append(notices, noticeFor(e.Article))
		}
	}
	// 一覧が上限で切れているときは、載らなかった案の写し・印・一覧を消してしまわないよう、後始末をしない。
	if queue.Truncated || len(queue.Proposals) >= maxPendingArticles || len(queue.Scheduled) >= maxPendingArticles {
		return changed, nil
	}
	stale, err := s.staleRemoteProposals(ctx, mirrored)
	if err != nil {
		return false, err
	}
	for _, p := range stale {
		ok, err := mcp.DeleteProposal(ctx, s.db, p.ArticleID, p.ID)
		if err != nil {
			return false, err
		}
		changed = changed || ok
	}
	for _, prefix := range []string{remoteProposalDoneKeyPrefix, remoteProposalAppliedKeyPrefix} {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM settings WHERE key > ? AND key < ? AND substr(key, ?) NOT IN (SELECT value FROM json_each(?))`,
			prefix, keyPrefixEnd(prefix), len(prefix)+1, jsonKeys(remote)); err != nil {
			return false, fmt.Errorf("server: clear remote proposal marks: %w", err)
		}
	}
	noticesChanged, err := s.saveRemoteProposalNotices(ctx, notices)
	if err != nil {
		return false, err
	}
	return changed || noticesChanged, nil
}

// clearStaleRemoteMarks は記事 articleID の印のうち、公開サーバーの今の案 proposalID と違う案（公開サーバーで新しい案に
// 置き換わった案）を指す印を消す。
func (s *Server) clearStaleRemoteMarks(ctx context.Context, articleID, proposalID string) error {
	for _, prefix := range []string{remoteProposalDoneKeyPrefix, remoteProposalAppliedKeyPrefix} {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM settings WHERE key = ? AND value != ?`, prefix+articleID, proposalID); err != nil {
			return fmt.Errorf("server: clear remote proposal mark: %w", err)
		}
	}
	return nil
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

// mirrorRemoteProposal の結果。
type mirrorOutcome int

const (
	// mirrorSaved は案を写した（PC の古い案を置き換えた）。
	mirrorSaved mirrorOutcome = iota
	// mirrorSame は同じ案の写しがもうある。
	mirrorSame
	// mirrorLocalNewer は PC の AI アプリの案のほうが新しいため写さなかった（公開サーバーの案は消す）。
	mirrorLocalNewer
	// mirrorTie は PC の案と作成日時が同じで新旧を決められないため、どちらも消さずに写さなかった（秒単位の古いデータだけで起きる）。
	mirrorTie
)

// mirrorRemoteProposal は公開サーバーの記事 p に届いている案を、この PC の同じ記事の変更案として写す。今の PC の案との比較と
// 書き込みは1つのトランザクションで行い、比べた後に AI アプリが作った新しい案を古い写しで上書きしない。写しは公開サーバーに
// 合わせる（違う案の写しは置き換える）。PC で作られた案は、届いた案のほうが新しいときだけ置き換える。
func (s *Server) mirrorRemoteProposal(ctx context.Context, p SyncPendingArticle) (mirrorOutcome, error) {
	pp := p.PendingProposal
	value, err := json.Marshal(remoteProposalCopy(p.ID, pp))
	if err != nil {
		return 0, fmt.Errorf("server: encode remote proposal: %w", err)
	}
	key := mcp.ProposalKeyPrefix + p.ID
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("server: save remote proposal: %w", err)
	}
	defer tx.Rollback()
	var raw []string
	if err := tx.SelectContext(ctx, &raw, `SELECT value FROM settings WHERE key = ?`, key); err != nil {
		return 0, fmt.Errorf("server: save remote proposal: %w", err)
	}
	if len(raw) > 0 {
		var cur mcp.Proposal
		if json.Unmarshal([]byte(raw[0]), &cur) == nil && cur.ID != "" {
			switch {
			case cur.ID == pp.ID:
				return mirrorSame, nil
			case cur.Remote:
				// 写しは公開サーバーの今の案に合わせる。
			case cur.CreatedAt.After(pp.CreatedAt):
				return mirrorLocalNewer, nil
			case cur.CreatedAt.Equal(pp.CreatedAt):
				return mirrorTie, nil
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`, key, string(value)); err != nil {
		return 0, fmt.Errorf("server: save remote proposal: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("server: save remote proposal: %w", err)
	}
	return mirrorSaved, nil
}

// remoteProposalCopy は公開サーバーの記事 articleID に届いている案 pp を、この PC の変更案（写し）にする。翻訳の案は原文の
// 記事 ID・言語・印も写す（PC で反映する前に、自分の原文と比べられるように）。
func remoteProposalCopy(articleID string, pp *SyncProposalSummary) mcp.Proposal {
	p := mcp.Proposal{ID: pp.ID, ArticleID: articleID, Kind: pp.Kind, CreatedAt: pp.CreatedAt.UTC(),
		ProposedByName: pp.ProposedBy, Connection: pp.Connection, Remote: true,
		SourceArticleID: pp.SourceArticleID, SourceLang: pp.SourceLang, SourceBase: pp.SourceBase}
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
	return p
}

// staleRemoteProposals は、この PC にある写した案のうち、今も写しておく案（keep は記事 ID → 案の ID）に無いもの（公開サーバーで
// 消えた・置き換わった・写せなくなった案）を返す。
func (s *Server) staleRemoteProposals(ctx context.Context, keep map[string]string) ([]mcp.Proposal, error) {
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
		if keep[p.ArticleID] != p.ID {
			out = append(out, p)
		}
	}
	return out, nil
}

// remoteProposalMark は記事 articleID の印（prefix の settings）の値（案の ID）を返す（無ければ空）。
func (s *Server) remoteProposalMark(ctx context.Context, prefix, articleID string) (string, error) {
	var id string
	err := s.db.GetContext(ctx, &id, `SELECT value FROM settings WHERE key = ?`, prefix+articleID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("server: load remote proposal mark: %w", err)
	}
	return id, nil
}

// setRemoteProposalMark は記事 articleID の印（prefix の settings）を案 proposalID にする。
func (s *Server) setRemoteProposalMark(ctx context.Context, prefix, articleID, proposalID string) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`,
		prefix+articleID, proposalID); err != nil {
		return fmt.Errorf("server: mark remote proposal: %w", err)
	}
	return nil
}

// clearRemoteProposalMark は記事 articleID の印（prefix の settings）が proposalID のときだけ消す。
func (s *Server) clearRemoteProposalMark(ctx context.Context, prefix, articleID, proposalID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM settings WHERE key = ? AND value = ?`, prefix+articleID, proposalID); err != nil {
		return fmt.Errorf("server: clear remote proposal mark: %w", err)
	}
	return nil
}

// remoteProposalDone は記事 articleID について、この PC で破棄したが公開サーバーからまだ消せていない案の ID を返す（無ければ空）。
func (s *Server) remoteProposalDone(ctx context.Context, articleID string) (string, error) {
	return s.remoteProposalMark(ctx, remoteProposalDoneKeyPrefix, articleID)
}

// markRemoteProposalDone は記事 articleID の公開サーバーの案 proposalID を、この PC では済んだ（公開サーバーから消すのを待つ）と記録する。
func (s *Server) markRemoteProposalDone(ctx context.Context, articleID, proposalID string) error {
	return s.setRemoteProposalMark(ctx, remoteProposalDoneKeyPrefix, articleID, proposalID)
}

// remoteProposalApplied は記事 articleID について、この PC で反映して保存したが、その記事を公開サーバーへまだ送れていない案の
// ID を返す（無ければ空）。
func (s *Server) remoteProposalApplied(ctx context.Context, articleID string) (string, error) {
	return s.remoteProposalMark(ctx, remoteProposalAppliedKeyPrefix, articleID)
}

// dismissRemoteProposal は、公開サーバーから写した案 proposalID（記事 articleID）をこの PC で破棄した（PC の案に置き換えた）後に、
// 公開サーバーの案も消す。先に印を残し、消せたら印を外す。公開サーバーに接続していない・受け取りの権限が無い・つながらない
// ときは印を残す（次に読み直したときに消し直す）。この PC の操作は終わっているため、失敗してもエラーにはしない。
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

// mcpProposalReplaced は、この PC の AI アプリ（MCP）の変更案が同じ記事の前の案 prev を置き換えた後に呼ばれる。prev が公開サーバーから
// 写した案なら、PC で破棄したときと同じく公開サーバーの案も消す（消せなければ印を残し、次に読み直したときに消し直す）。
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
	if err != nil && !(errors.As(err, &re) && (re.Status == http.StatusNotFound || re.Status == http.StatusConflict)) {
		return err
	}
	// 404（もう無い）・409（新しい案に置き換わった）は、消す案が公開サーバーに無いため済んだものとする。
	return s.clearRemoteProposalMark(ctx, remoteProposalDoneKeyPrefix, articleID, proposalID)
}

// markRemoteProposalApplied は、公開サーバーから写した案 proposalID（記事 articleID）をこの PC で反映して保存し、その記事を
// 公開サーバーへ送るところだと記録する（送れなければ次に送るときに名指しする）。
func (s *Server) markRemoteProposalApplied(ctx context.Context, articleID, proposalID string) error {
	return s.setRemoteProposalMark(ctx, remoteProposalAppliedKeyPrefix, articleID, proposalID)
}

// pendingRemoteProposal は、記事 a を公開サーバーへ送るときに名指しする案（この PC で反映して保存したが、まだ送れていない案）と、
// その案を写したときの公開サーバーの記事の版（PC の記事が最後に公開サーバーとそろった更新日時）を返す。無ければ空。
func (s *Server) pendingRemoteProposal(ctx context.Context, a *article.Article) (string, *time.Time, error) {
	id, err := s.remoteProposalApplied(ctx, a.ID)
	if err != nil || id == "" {
		return "", nil, err
	}
	var base *time.Time
	if a.RemoteUpdatedAt != nil && !a.RemoteUpdatedAt.IsZero() {
		t := a.RemoteUpdatedAt.UTC()
		base = &t
	}
	return id, base, nil
}

// settleRemoteProposal は、案 proposalID を名指しして記事 articleID を公開サーバーへ送った結果を印に写す。受け取った公開サーバーが
// 案を消した（resolved）なら印を外す。古い公開サーバー（resolved を返さない）なら、記事は届いたため、PC で破棄したときと同じく
// discard で消す。送った記事を公開サーバーが断った（409: その後に記事か案が変わった）なら印を外し、案は公開サーバーに残す
// （次に読み直すと、公開サーバーの今の記事への案として「届いた原稿」に出る）。送れなかった（つながらないなど）なら印を残す。
func (s *Server) settleRemoteProposal(ctx context.Context, articleID, proposalID string, resolved bool, sendErr error) error {
	ctx = context.WithoutCancel(ctx)
	var re *remoteError
	switch {
	case sendErr == nil && resolved:
		return s.clearRemoteProposalMark(ctx, remoteProposalAppliedKeyPrefix, articleID, proposalID)
	case sendErr == nil:
		if err := s.clearRemoteProposalMark(ctx, remoteProposalAppliedKeyPrefix, articleID, proposalID); err != nil {
			return err
		}
		return s.dismissRemoteProposal(ctx, articleID, proposalID)
	case errors.As(sendErr, &re) && re.Status == http.StatusConflict && re.Code != SyncCheckedOutCode:
		return s.clearRemoteProposalMark(ctx, remoteProposalAppliedKeyPrefix, articleID, proposalID)
	}
	return nil
}

// remoteProposalConflict は、公開サーバーへの送信の失敗 err が、名指しした案か記事がその後に変わったための 409 かを返す。
func remoteProposalConflict(err error) bool {
	var re *remoteError
	return errors.As(err, &re) && re.Status == http.StatusConflict && re.Code != SyncCheckedOutCode
}

// remoteProposalNotice は、写していない公開サーバーの案（「届いた原稿」で直接反映する案）の、ダッシュボードに出す概要。
type remoteProposalNotice struct {
	ArticleID  string    `json:"article_id"`
	Title      string    `json:"title"`
	ProposalID string    `json:"proposal_id"`
	ProposedBy string    `json:"proposed_by,omitempty"`
	Connection string    `json:"connection,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// noticeFor は公開サーバーの記事 p に届いている案の概要を返す。
func noticeFor(p SyncPendingArticle) remoteProposalNotice {
	pp := p.PendingProposal
	return remoteProposalNotice{ArticleID: p.ID, Title: p.Title, ProposalID: pp.ID, ProposedBy: pp.ProposedBy,
		Connection: pp.Connection, CreatedAt: pp.CreatedAt.UTC()}
}

// remoteProposalNotices は、最後に読み直したときの写していない公開サーバーの案の一覧を返す。
func (s *Server) remoteProposalNotices(ctx context.Context) ([]remoteProposalNotice, error) {
	var raw string
	err := s.db.GetContext(ctx, &raw, `SELECT value FROM settings WHERE key = ?`, remoteProposalNoticesKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("server: load remote proposal notices: %w", err)
	}
	var out []remoteProposalNotice
	if json.Unmarshal([]byte(raw), &out) != nil {
		return nil, nil
	}
	return out, nil
}

// saveRemoteProposalNotices は、写していない公開サーバーの案の一覧を notices にし、前と変わったかを返す。
func (s *Server) saveRemoteProposalNotices(ctx context.Context, notices []remoteProposalNotice) (bool, error) {
	prev, err := s.remoteProposalNotices(ctx)
	if err != nil {
		return false, err
	}
	if slices.Equal(prev, notices) || (len(prev) == 0 && len(notices) == 0) {
		return false, nil
	}
	b, err := json.Marshal(notices)
	if err != nil {
		return false, fmt.Errorf("server: encode remote proposal notices: %w", err)
	}
	if err := s.putSetting(remoteProposalNoticesKey, string(b)); err != nil {
		return false, fmt.Errorf("server: save remote proposal notices: %w", err)
	}
	return true, nil
}

// dropRemoteProposalNotice は、この PC から反映・破棄した公開サーバーの記事 articleID の案を、ダッシュボードの一覧から外す。
func (s *Server) dropRemoteProposalNotice(ctx context.Context, articleID string) error {
	notices, err := s.remoteProposalNotices(ctx)
	if err != nil {
		return err
	}
	kept := slices.DeleteFunc(slices.Clone(notices), func(n remoteProposalNotice) bool { return n.ArticleID == articleID })
	if len(kept) == len(notices) {
		return nil
	}
	_, err = s.saveRemoteProposalNotices(ctx, kept)
	return err
}

// remoteProposalLocks は Server ごとの、公開サーバーの案の取得と適用を1つずつにする錠（*Server → *sync.Mutex）。
var remoteProposalLocks sync.Map

// refreshRemoteQueue は公開サーバーの一覧を取得し、案をこの PC に合わせる（refreshRemoteProposals）。取得から適用までを錠の中で
// 行い、重なった取得の古い結果を後から適用しない。ダッシュボードの「AI からの変更案」が変わったかも返す。
func (s *Server) refreshRemoteQueue(ctx context.Context, cfg remoteConfig) (*SyncPendingResponse, bool, error) {
	mu, _ := remoteProposalLocks.LoadOrStore(s, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	queue, err := fetchRemoteQueue(ctx, cfg)
	if err != nil {
		return nil, false, err
	}
	changed, err := s.refreshRemoteProposals(ctx, cfg, queue)
	if err != nil {
		return nil, false, err
	}
	return queue, changed, nil
}
