package server

// 公開中の記事・添付資料・フォトギャラリーの写真を、公開サーバーへまとめて送る「一括同期」（「公開先」の公開サーバーの画面）。
//
// 記事はふだん、公開したときに1件ずつ公開サーバーへ送られる（publishRemoteArticle）。データの取り込みや、この PC で
// まとめて直した記事・後から付けた添付資料は、記事を1件ずつ保存し直さないと届かない。一括同期はこの PC で公開中の記事を
// すべて（画像・添付資料とともに）送り、フォトギャラリーの写真も送る。送信はサーバーの中で続け、画面は進み具合を読むだけに
// する（画面を閉じても止まらない）。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// remoteBulkDeadline は一括同期の全体の制限時間。
const remoteBulkDeadline = 3 * time.Hour

// remoteBulkFailure は一括同期で送れなかったもの1件。Kind は gallery（フォトギャラリーの写真）・article（記事）・
// attachments（記事は送れたが添付資料を送れなかった）・conflict（この PC が最後に送った後に公開サーバーで記事が変わって
// いたため、上書きせずに残した）。Code は失敗の種類を表す安定した結果コード（remoteError.Code と同じ値）。
// Message は Code からこの PC の表示言語で引いた文言（translateBulkStatus が読むときに付ける）。
// URL は conflict の記事の編集画面（「公開サーバーへ送り直す」から違いを確かめて選ぶ）。
type remoteBulkFailure struct {
	Kind    string `json:"kind"`
	ID      string `json:"id,omitempty"`
	Title   string `json:"title,omitempty"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
	// RemoteStatus は公開サーバーの HTTP ステータス（Code が server_error のときの文言に使う）。
	RemoteStatus int    `json:"remote_status,omitempty"`
	URL          string `json:"url,omitempty"`
}

// 一括同期の結果（remoteBulkStatus.Outcome）。画面の文は表示言語の辞書から組み立てる（js_bulk_result_*）。
const (
	remoteBulkOK      = "ok"
	remoteBulkPartial = "partial"
	remoteBulkStopped = "stopped"
	remoteBulkTimeout = "timeout"
)

// remoteBulkStatus は一括同期の状態（/admin/remote/bulk-sync の応答）。
type remoteBulkStatus struct {
	Running bool `json:"running"`
	// Started は一度でも一括同期を始めたか（この sorus を起動してから）。
	Started bool `json:"started"`
	// Total・Done は送る記事の数と、送り終えた（失敗を含む）数。Percent はその割合。Current は送っている記事の題名。
	Total   int    `json:"total"`
	Done    int    `json:"done"`
	Percent int    `json:"percent"`
	Current string `json:"current,omitempty"`
	// Waiting は公開サーバーの受付上限（429）のため、送り直すまで待っている秒数（待っていなければ 0）。
	Waiting int `json:"waiting,omitempty"`
	// Articles は公開サーバーへ公開できた記事、Images は送った画像ファイル、Attachments は公開サーバーに保存した添付資料、
	// Media は公開サーバーに保存したフォトギャラリーの写真の記録の数。
	Articles    int `json:"articles"`
	Images      int `json:"images"`
	Attachments int `json:"attachments"`
	Media       int `json:"media"`
	// Failures は送れなかったもの、Notes は知らせておくこと（辞書のキー。今は使わないが空のまま置く）。
	Failures []remoteBulkFailure `json:"failures"`
	Notes    []string            `json:"notes"`
	// Outcome は終わったときの結果（ok・partial・stopped・timeout。送っている間は空）。StopCode は途中でやめた
	// 理由の種類（remoteError.Code と同じ値）、StopReason は StopCode からこの PC の表示言語で引いた文言
	// （translateBulkStatus が読むときに付ける）。FinishedText は終わった日時。
	Outcome      string `json:"outcome,omitempty"`
	StopCode     string `json:"stop_code,omitempty"`
	StopReason   string `json:"stop_reason,omitempty"`
	FinishedText string `json:"finished_text,omitempty"`
}

// remoteBulkState は一括同期の状態を持つ（Server.remoteBulk）。
type remoteBulkState struct {
	mu sync.Mutex
	st remoteBulkStatus
}

func (b *remoteBulkState) snapshot() remoteBulkStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := b.st
	out.Failures = append([]remoteBulkFailure{}, b.st.Failures...)
	out.Notes = append([]string{}, b.st.Notes...)
	if out.Total > 0 {
		out.Percent = out.Done * 100 / out.Total
	}
	return out
}

func (b *remoteBulkState) update(f func(st *remoteBulkStatus)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f(&b.st)
}

// remoteBulkPlan は一括同期で送るものの数（画面に出す）。
type remoteBulkPlan struct {
	Articles    int
	Attachments int
}

// remoteBulkArticleIDs はこの PC で公開中（読者に見えている）の記事・固定ページの ID を、公開日時の古い順に返す。
// ただし親ページも送る子ページは親の後にする、翻訳は原文の後に送る。
func (s *Server) remoteBulkArticleIDs(ctx context.Context) ([]string, error) {
	var rows []syncDependency
	err := s.db.SelectContext(ctx, &rows, `SELECT a.id, COALESCE(a.parent_id, '') AS parent_id, COALESCE(a.source_article_id, '') AS source_article_id FROM articles a WHERE `+publishedCondition+`
		ORDER BY julianday(a.published_at), a.id`, article.StatusPublished, s.now().UTC())
	if err != nil {
		return nil, fmt.Errorf("server: remote bulk sync: list articles: %w", err)
	}
	return dependenciesFirst(rows), nil
}

// remoteBulkPlanFor は一括同期で送る記事と添付資料の数を数える。
func (s *Server) remoteBulkPlanFor(ctx context.Context) remoteBulkPlan {
	var p remoteBulkPlan
	_ = s.db.GetContext(ctx, &p.Articles, `SELECT COUNT(*) FROM articles a WHERE `+publishedCondition, article.StatusPublished, s.now().UTC())
	_ = s.db.GetContext(ctx, &p.Attachments, `SELECT COUNT(*) FROM attachments at JOIN articles a ON a.id = at.article_id
		WHERE `+publishedCondition, article.StatusPublished, s.now().UTC())
	return p
}

// handleRemoteBulkStatus は一括同期の状態を返す（GET /admin/remote/bulk-sync）。
// 送れなかった理由の文言は、この PC の表示言語で結果コードから引く。
func (s *Server) handleRemoteBulkStatus(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, translateBulkStatus(string(language(c)), s.remoteBulk.snapshot()))
}

// handleRemoteBulkStart は一括同期を始める（POST /admin/remote/bulk-sync）。いまの公開方式が公開サーバーで、招待が
// 直接公開できる（editor・admin）ときだけ始める。すでに送っている最中なら 409。
func (s *Server) handleRemoteBulkStart(c echo.Context) error {
	cfg, err := s.requireRemote(string(language(c)), auth.CanPublish, "remote_action_bulk")
	if err != nil {
		return err
	}
	lang := string(language(c))
	if !s.remotePublishActive() {
		return c.JSON(http.StatusConflict, map[string]any{
			"code": "remote_bulk_standby", "message": translateOr(lang, "remote_bulk_standby")})
	}
	ids, err := s.remoteBulkArticleIDs(c.Request().Context())
	if err != nil {
		return err
	}
	started := false
	s.remoteBulk.update(func(st *remoteBulkStatus) {
		if st.Running {
			return
		}
		*st = remoteBulkStatus{Running: true, Started: true, Total: len(ids), Failures: []remoteBulkFailure{}, Notes: []string{}}
		started = true
	})
	if !started {
		return c.JSON(http.StatusConflict, map[string]any{
			"code": "remote_bulk_running", "message": translateOr(lang, "remote_bulk_running")})
	}
	if stop, ok := s.background.enter(); ok {
		go func() {
			defer s.background.leave()
			s.runRemoteBulkSync(stop, cfg, ids)
		}()
	} else {
		// 止めているあいだは、1件も送らずにやめたことにする。
		s.finishRemoteBulkSync(nil, remoteBulkStopped, "")
	}
	return c.JSON(http.StatusAccepted, translateBulkStatus(lang, s.remoteBulk.snapshot()))
}

// bulkFailureCode は一括同期で送れなかった失敗 err を、安定した結果コードにする。
// 公開サーバーが応答の code で種類を示したときはそれを使い、無ければステータスから決める。
// 送っている間に接続先が変わったときは server_changed、公開サーバーとの通信でない失敗（この PC の読み込みなど）は local にする。
// 公開サーバーの応答の文言（サーバーの表示言語）は使わない。
func bulkFailureCode(err error) (code string, status int) {
	var re *remoteError
	if errors.As(err, &re) {
		return syncResultCode(re.Status, re.Code), re.Status
	}
	if errors.Is(err, errRemoteChanged) {
		return "server_changed", 0
	}
	return "local", 0
}

// translateBulkStatus は一括同期の状態 st の送れなかった理由・途中でやめた理由の文言を、
// lang の言葉で結果コードから付ける。公開サーバーの応答の文言は使わない。
func translateBulkStatus(lang string, st remoteBulkStatus) remoteBulkStatus {
	for i, f := range st.Failures {
		if f.Code == "" {
			continue
		}
		st.Failures[i].Message = remoteErrorText(lang, f.RemoteStatus, f.Code)
	}
	if st.StopCode != "" {
		st.StopReason = remoteErrorText(lang, 0, st.StopCode)
		// stop_code が server_error のときはステータスが要るが、途中でやめた理由は
		// 招待の拒否（unauthorized・forbidden）か版の違い（version_mismatch）のため、ここには来ない。
	}
	return st
}

// remoteRefusesAll は、公開サーバーが招待（トークン）を受け付けなかった（取り消し・期限切れ・権限不足）か、PC と版が
// 違う（SyncVersionMismatchCode）ための失敗か。その場合は、残りの記事を送っても同じく断られるため一括同期をやめる。
func remoteRefusesAll(err error) bool {
	var re *remoteError
	return errors.As(err, &re) && (re.Status == http.StatusUnauthorized || re.Status == http.StatusForbidden ||
		re.Code == SyncVersionMismatchCode)
}

// runRemoteBulkSync は一括同期を行う（handleRemoteBulkStart が別の goroutine で呼ぶ）。公開中の記事を古い順に
// 画像・添付資料とともに1件ずつ送り、その後フォトギャラリーの写真を送る。
// 1件の失敗では止めずに次の記事へ進み、送れなかったものを最後に並べる。
//
// サーバーを止める（StopBackground・Shutdown）と stop が終わる。届いたか分からない記事を公開サーバーに残さないよう、送っている1件
// （記事1件か、写真の1回の要求）は取り消さずに送り終えて記録し、その次を送る前に止まる。
func (s *Server) runRemoteBulkSync(stop context.Context, cfg remoteConfig, ids []string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(stop), remoteBulkDeadline)
	defer cancel()
	// 公開サーバーの受付上限（1分あたりの要求の数）に当たったら、期間が明けるまで待って送り直し、最後まで送る。
	// 待っているあいだは、進み具合の画面に待ち時間を出す。何も送っていないので、止めるときは待つのをやめる。
	unlink := func() bool { return false }
	ctx = withRemotePatience(ctx, func(wait time.Duration) {
		secs := int((wait + time.Second - 1) / time.Second)
		s.remoteBulk.update(func(st *remoteBulkStatus) { st.Waiting = secs })
		if unlink(); wait > 0 {
			unlink = context.AfterFunc(stop, cancel)
		} else if stop.Err() != nil {
			cancel()
		}
	})
	logger := s.echo.Logger
	var notes []string

	// 1. 公開中の記事（画像・添付資料とともに）。
	for _, id := range ids {
		if stop.Err() != nil {
			s.finishRemoteBulkSync(notes, remoteBulkStopped, "")
			return
		}
		if ctx.Err() != nil {
			s.finishRemoteBulkSync(notes, remoteBulkTimeout, "")
			return
		}
		a, err := s.articles.GetByID(id)
		if err != nil || article.ViewStatus(a, s.now()) != article.StatusPublished {
			// 送る間に非公開にした・削除した記事は送らない。
			s.remoteBulk.update(func(st *remoteBulkStatus) { st.Done++ })
			continue
		}
		s.remoteBulk.update(func(st *remoteBulkStatus) { st.Current = a.Title })
		out, err := s.sendTrackedRemoteArticle(ctx, cfg, a, remoteSendOptions{SkipGallery: true}, logger.Warnf)
		if err != nil {
			logger.Warnf("remote bulk sync: article %s: %v", a.ID, err)
		}
		code, status := bulkFailureCode(err)
		var attCode string
		if out.AttachmentsErr != nil {
			attCode, _ = bulkFailureCode(out.AttachmentsErr)
		}
		s.remoteBulk.update(func(st *remoteBulkStatus) {
			st.Done++
			if isRemoteConflict(err) {
				// 公開サーバーで変わっていた記事は上書きせずに残し、編集画面で違いを確かめて選んでもらう（ほかの記事は続けて送る）。
				st.Failures = append(st.Failures, remoteBulkFailure{Kind: "conflict", ID: a.ID, Title: a.Title, Code: SyncConflictCode,
					RemoteStatus: status, URL: articleEditRedirect(a.ID, flashRemotePublishConflict, "")})
				return
			}
			if err != nil {
				st.Failures = append(st.Failures, remoteBulkFailure{Kind: "article", ID: a.ID, Title: a.Title, Code: code, RemoteStatus: status})
				return
			}
			st.Articles++
			st.Images += out.Images
			st.Attachments += out.Attachments.Saved
			if out.AttachmentsErr != nil {
				st.Failures = append(st.Failures, remoteBulkFailure{Kind: "attachments", ID: a.ID, Title: a.Title, Code: attCode})
			}
		})
		if err != nil && remoteRefusesAll(err) {
			s.finishRemoteBulkSync(notes, remoteBulkStopped, code)
			return
		}
	}

	// 2. フォトギャラリーの写真（トップページのギャラリーと、公開中の記事の :::gallery のタグ）。
	s.remoteBulk.update(func(st *remoteBulkStatus) { st.Current = "" })
	tags, err := s.remoteGalleryTags(ctx)
	if err == nil && len(tags) > 0 && stop.Err() == nil {
		_, err = s.pushRemoteMedia(ctx, cfg, tags, 0, func(done int) {
			s.remoteBulk.update(func(st *remoteBulkStatus) { st.Media = done })
			if stop.Err() != nil {
				cancel() // 1回分を送って記録し終えたところ。
			}
		})
	}
	if stop.Err() != nil {
		s.finishRemoteBulkSync(notes, remoteBulkStopped, "")
		return
	}
	if err != nil {
		logger.Warnf("remote bulk sync: gallery media: %v", err)
		code, status := bulkFailureCode(err)
		s.remoteBulk.update(func(st *remoteBulkStatus) {
			st.Failures = append(st.Failures, remoteBulkFailure{Kind: "gallery", Code: code, RemoteStatus: status})
		})
		if remoteRefusesAll(err) {
			s.finishRemoteBulkSync(notes, remoteBulkStopped, code)
			return
		}
	}
	if ctx.Err() != nil {
		s.finishRemoteBulkSync(notes, remoteBulkTimeout, "")
		return
	}
	s.finishRemoteBulkSync(notes, "", "")
}

// finishRemoteBulkSync は一括同期を終え、結果を決める。stopped は途中でやめたときの結果（remoteBulkStopped・
// remoteBulkTimeout。最後まで送ったなら空）、stopCode はその理由の種類（bulkFailureCode と同じ値）。
func (s *Server) finishRemoteBulkSync(notes []string, stopped, stopCode string) {
	s.remoteBulk.update(func(st *remoteBulkStatus) {
		st.Running = false
		st.Current = ""
		st.Waiting = 0
		st.Notes = append(st.Notes, notes...)
		st.FinishedText = s.now().In(jst).Format(displayTimeLayout)
		switch {
		case stopped != "":
			st.Outcome, st.StopCode = stopped, stopCode
		case len(st.Failures) > 0:
			st.Outcome = remoteBulkPartial
		default:
			st.Outcome = remoteBulkOK
		}
	})
}
