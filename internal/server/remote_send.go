package server

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
)

// 「公開サーバーへ反映する」で届ける記事を、裏で1件ずつ送る処理。
//
// 静的サイトから切り替えた直後や取り込みの後は記事が何百件もあり、公開サーバーの受付上限（429）を待ちながら送ると何十分もかかる。送信は
// SORUS の中で続け、画面（共通バナー）は進み具合を読むだけにする（ほかの画面へ移っても止まらない）。

// remoteSendDeadline は記事をまとめて送る全体の制限時間。
const remoteSendDeadline = 3 * time.Hour

// remoteSendOutcome は記事をまとめて送り終えた・途中でやめた結果。
type remoteSendOutcome string

const (
	remoteSendDone    remoteSendOutcome = "done"
	remoteSendStopped remoteSendOutcome = "stopped"
)

// errRemoteSendHalted は、公開サーバーの受付上限で待っている間に、記事をまとめて送るのをやめたこと（callRemoteWith が返す）。
var errRemoteSendHalted = errors.New("server: remote send: halted while waiting for the request limit")

// remoteSendState は記事の送信（一度に1つ）の進み具合と、終わったときの結果（Server.remoteSend）。
type remoteSendState struct {
	mu sync.Mutex
	remoteSendProgress
	// unseen は、終わった結果をまだどの画面にも出していないか。
	unseen bool
}

type remoteSendProgress struct {
	running bool
	// total・done は送る記事の数と、終えた（送れなかったものを含む）数。sent は送れた数。
	total, done, sent int
	// waiting は公開サーバーの受付上限（429）のため、送り直すまで待っている秒数（待っていなければ 0）。
	waiting int
	// outcome は終わったときの結果（送っている間と、まだ一度も送っていない間は空）。stopCode・stopStatus は途中でやめた理由
	// （remoteArticleResultCode と同じ値。SORUS を終える・公開のしかたを替えるために止めたときと、制限時間のときは空）。
	outcome    remoteSendOutcome
	stopCode   string
	stopStatus int
}

// remoteSendView は画面に出す、記事の送信の進み具合と結果。
type remoteSendView struct {
	Running bool `json:"running"`
	Percent int  `json:"percent"`
	// Text は進み具合、Message は終わったときの結果の文。どちらもこの PC の表示言語。Failed は、届いていない記事が残ったか。
	Text    string `json:"text,omitempty"`
	Message string `json:"message,omitempty"`
	Failed  bool   `json:"failed"`
}

func (st *remoteSendState) update(f func(*remoteSendProgress)) {
	st.mu.Lock()
	defer st.mu.Unlock()
	f(&st.remoteSendProgress)
}

// begin は total 件の送信を始める。もう送っている最中なら false。
func (st *remoteSendState) begin(total int) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.running {
		return false
	}
	st.remoteSendProgress, st.unseen = remoteSendProgress{running: true, total: total}, false
	return true
}

// finish は送信を outcome で終える。cause は途中でやめた理由（無ければ nil）。
func (st *remoteSendState) finish(outcome remoteSendOutcome, cause error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.running, st.waiting, st.unseen = false, 0, true
	st.outcome = outcome
	if cause != nil {
		st.stopCode, st.stopStatus = remoteArticleResultCode(cause)
	}
}

// see は画面に出す進み具合と、直前の送信の結果を返す。unseenOnly なら、もうどこかの画面に出した結果は返さない（nil）。
func (st *remoteSendState) see(lang string, unseenOnly bool) *remoteSendView {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.running && (st.outcome == "" || unseenOnly && !st.unseen) {
		return nil
	}
	st.unseen = false
	return st.view(lang)
}

func (p remoteSendProgress) view(lang string) *remoteSendView {
	v := &remoteSendView{Running: p.running}
	if p.total > 0 {
		v.Percent = p.done * 100 / p.total
	}
	if p.running {
		v.Text = i18n.Translate(lang, "remote_send_running", p.done, p.total)
		if p.waiting > 0 {
			v.Text += i18n.Translate(lang, "remote_send_waiting", p.waiting)
		}
		return v
	}
	v.Failed = p.outcome != remoteSendDone || p.sent < p.done
	switch {
	case p.outcome == remoteSendStopped:
		v.Message = i18n.Translate(lang, "remote_send_stopped", p.sent, p.total)
		if p.stopCode != "" {
			v.Message = joinPushNote(lang, v.Message, remoteErrorText(lang, p.stopStatus, p.stopCode))
		}
	case v.Failed:
		v.Message = i18n.Translate(lang, "remote_send_partial", p.done, p.done-p.sent)
	default:
		v.Message = i18n.Translate(lang, "remote_send_done", p.sent)
	}
	return v
}

// seeRemoteSend は画面に出す記事の送信の進み具合と結果を返す（remoteSendState.see）。公開サーバーで公開していない間は、出さない。
func (s *Server) seeRemoteSend(lang string, unseenOnly bool) *remoteSendView {
	if !s.remotePublishActive() {
		return nil
	}
	return s.remoteSend.see(lang, unseenOnly)
}

// handleRemoteSendStatus は記事の送信の進み具合を返す（GET /admin/remote/settings/push。共通バナーが送信中に読む）。送り終えていれば、
// 残っている未反映の記事も返す。ボタン（POST。handleRemoteSettingsPush）を押せない人には返さない。
func (s *Server) handleRemoteSendStatus(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	lang := string(language(c))
	cfg, err := s.requireRemote(lang, auth.CanPublish, "remote_action_push")
	if err != nil {
		return err
	}
	var out struct {
		remoteSendView
		DirtyArticles *remoteDirtyArticleSummary `json:"dirty_articles,omitempty"`
	}
	if v := s.seeRemoteSend(lang, false); v != nil {
		out.remoteSendView = *v
	}
	if !out.Running {
		sender := s.remoteSenderFor(currentUser(c), cfg)
		left := summarizeRemoteDirtyArticles(lang, s.pendingRemoteArticles(c.Request().Context(), sender))
		out.DirtyArticles = &left
	}
	return c.JSON(http.StatusOK, out)
}

// startRemoteSend は記事 ids を公開サーバー cfg へ裏で送り始める。もう送っている最中なら、新しく始めない（終わった後にもう一度押せば、
// 残りを送れる）。
func (s *Server) startRemoteSend(cfg remoteConfig, ids []string) {
	if !s.remoteSend.begin(len(ids)) {
		return
	}
	stop, ok := s.background.enter()
	if !ok { // 止めているあいだは、1件も送らずにやめる。
		s.remoteSend.finish(remoteSendStopped, nil)
		return
	}
	go func() {
		defer s.background.leave()
		s.remoteSend.finish(s.sendRemoteArticles(stop, cfg, ids))
	}()
}

// sendRemoteArticles は記事 ids を順に、画像・添付資料とともに送る。1件の失敗では止めず、理由を記録して（recordRemoteArticleResult）
// 次へ進む。公開サーバーで変わっていた記事は上書きせずに残す。残りを送っても同じく断られる・つながらないと分かったら、そこでやめる
// （残りは未反映のまま数えられ、もう一度押せば続きから送る）。
//
// 残りを送らずに終わるのは、サーバーを止める（StopBackground・Shutdown で stop が終わる）とき、制限時間を過ぎたとき、公開のしかたを静的サイトに
// 替えたとき、接続先を替えたとき。届いたか分からない記事を公開サーバーに残さないよう、送っている1件は取り消さずに送り終えて記録し、その次を
// 送る前に確かめる。
func (s *Server) sendRemoteArticles(stop context.Context, cfg remoteConfig, ids []string) (remoteSendOutcome, error) {
	limit, end := context.WithTimeoutCause(context.WithoutCancel(stop), remoteSendDeadline, errRemoteSendHalted)
	defer end()
	ctx, cancel := context.WithCancelCause(limit)
	halt := func() { cancel(errRemoteSendHalted) }
	defer halt()
	halted := func() (bool, error) {
		if s.loadRemoteConfig() != cfg {
			return true, errRemoteChanged
		}
		return stop.Err() != nil || ctx.Err() != nil || !s.remotePublishActive(), nil
	}
	// 公開サーバーの受付上限に当たったら、期間が明けるまで待って送り直し、最後まで送る。待っている間は何も送っていないため、止めるときは
	// 待つのをやめ、待ち終えたときにも、送り直す前に確かめる。
	unlink := func() bool { return false }
	ctx = withRemotePatience(ctx, func(wait time.Duration) {
		s.remoteSend.update(func(p *remoteSendProgress) { p.waiting = int((wait + time.Second - 1) / time.Second) })
		unlink()
		if wait > 0 {
			unlink = context.AfterFunc(stop, halt)
		} else if yes, _ := halted(); yes {
			halt()
		}
	})
	for _, id := range ids {
		if yes, cause := halted(); yes {
			return remoteSendStopped, cause
		}
		a, err := s.articles.GetByID(id)
		if item, recorded := s.remoteDirtyArticles()[id]; err != nil || a.Status != article.StatusPublished || recorded && !item.Retryable() {
			// 送る間に、公開をやめた・削除した記事と、ほかの画面から送って利用者が選ぶのを待つことになった記事は送らない。
			s.remoteSend.update(func(p *remoteSendProgress) { p.total-- })
			continue
		}
		out, err := s.sendTrackedRemoteArticle(ctx, cfg, a, remoteSendOptions{}, s.echo.Logger.Warnf)
		if err != nil {
			s.echo.Logger.Warnf("remote send: article %s: %v", id, err)
		}
		if errors.Is(err, errRemoteSendHalted) && out.Requests == 0 {
			_, cause := halted()
			return remoteSendStopped, cause // この1件は送っていない。
		}
		err = errors.Join(err, out.AttachmentsErr)
		s.remoteSend.update(func(p *remoteSendProgress) {
			p.done++
			if err == nil {
				p.sent++
			}
		})
		if remoteRefusesAll(err) {
			return remoteSendStopped, err
		}
	}
	return remoteSendDone, nil
}

// remoteRefusesAll は、続けて送ってもすべて同じ失敗になるか。公開サーバーが招待（トークン）を受け付けない（取り消し・期限切れ・権限
// 不足）、PC と版が違う（SyncVersionMismatchCode）、公開サーバーにつながらない。
func remoteRefusesAll(err error) bool {
	var re *remoteError
	return errors.As(err, &re) && (re.Status == http.StatusUnauthorized || re.Status == http.StatusForbidden ||
		re.Code == SyncVersionMismatchCode || re.Code == remoteCodeUnreachable)
}
