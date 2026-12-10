package server

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/lock"
)

const (
	// maxCommentRunes は内部コメント・差し戻し理由の最大文字数。
	maxCommentRunes = 2000
	// datetimeLocalLayout は <input type="datetime-local"> の値の形式（サイトのタイムゾーン Server.timeLocation として解釈する）。
	datetimeLocalLayout = "2006-01-02T15:04"
)

// commentView は内部コメントの1件。
type commentView struct {
	ID        string    `db:"id"`
	UserID    string    `db:"user_id"`
	Content   string    `db:"content"`
	CreatedAt time.Time `db:"created_at"`
	UserName  string    `db:"user_name"`
	UserRole  auth.Role `db:"user_role"`
	// IsMine は閲覧者自身のコメントか。
	IsMine bool `db:"-"`
}

// commentListData は partials/comment_list.html に渡すデータ。
type commentListData struct {
	ArticleID string
	Comments  []commentView
	// Translator は管理画面の表示言語（Lang）と {{.T}}・{{.THtml}}。
	i18n.Translator
}

// isAsync は fetch（JSON を受け付ける）または HTMX からの要求かを返す。フォーム送信と応答の形を分ける。
func isAsync(c echo.Context) bool {
	return c.Request().Header.Get("HX-Request") == "true" ||
		strings.Contains(c.Request().Header.Get(echo.HeaderAccept), echo.MIMEApplicationJSON)
}

// handleSubmitReview は記事を校閲待ちにする（下書き → 校閲待ち）。すべてのロールが行える。
//
// 編集画面のフォームから送られた場合（title を含む場合）は、入力中の内容を保存してから申請する。
// 他のユーザーが編集中なら 409 を返す。申請メモ（note）は申し送りコメントとして残し、
// 校閲者が開けるよう自分のロックを解放して校閲待ちの一覧へ戻る。
func (s *Server) handleSubmitReview(c echo.Context) (err error) {
	id := c.Param("id")
	token := c.FormValue("draft_token")
	user := currentUser(c)
	ctx := c.Request().Context()
	force := canTakeoverCheckout(c, user)

	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := requireArticleAccess(user, a, false); err != nil {
		return err
	}
	if checkedOut, by, _ := s.checkoutView(a); checkedOut && !force {
		return s.workflowError(c, id, http.StatusConflict, checkedOutErrorMessage(by, "校閲申請").text(string(language(c))))
	}

	info, release, err := s.lockForAction(c, id)
	if errors.Is(err, lock.ErrAlreadyLocked) {
		return s.workflowError(c, id, http.StatusConflict, info.UserName+"さんが編集中のため校閲を申請できません")
	}
	if err != nil {
		return err
	}
	defer func() { release(err) }()
	a, err = s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := requireArticleAccess(user, a, false); err != nil {
		return err
	}
	if checkedOut, by, _ := s.checkoutView(a); checkedOut && !force {
		return s.workflowError(c, id, http.StatusConflict, checkedOutErrorMessage(by, "校閲申請").text(string(language(c))))
	}
	if a.Status != article.StatusDraft {
		return s.workflowError(c, id, http.StatusConflict, "校閲を申請できるのは下書きの記事だけです（現在: "+statusLabel(a.Status)+"）")
	}

	read := *a
	hasForm := c.FormValue("title") != "" || c.FormValue("content_markdown") != ""
	var form articleForm
	if hasForm {
		form = readArticleForm(c)
		form.ID = id
	}
	if !baseVersionMatches(c, &read) {
		if !isAsync(c) && hasForm {
			errData := editData{Form: withStoredState(form, &read, s.now())}
			errData.CheckedOut, errData.CheckedOutBy, errData.CheckedOutAt = s.checkoutView(&read)
			return s.renderFormError(c, http.StatusConflict, errData, localizedMessage(c, changedKey))
		}
		return s.workflowError(c, id, http.StatusConflict, "他の端末またはユーザーによって記事が更新されているため校閲を申請できません")
	}

	var proposal proposalConfirmation
	if hasForm {
		// AI アプリの変更案を編集欄に反映して申請するときは、確かめた案と記事の内容が変わっていないかを確かめる。
		// AI 機能が OFF なら変更案は扱わない（handleArticleSave と同じ）。
		if s.aiEnabled() {
			var msg string
			if proposal, msg, err = s.confirmedProposal(c, a); err != nil {
				return err
			} else if msg != "" {
				return s.renderFormError(c, http.StatusConflict, editData{Form: withStoredState(form, &read, s.now())}, msg)
			}
		}
		if msg, err := s.applyForm(c, a, form, actionReview, user); err != nil {
			return err
		} else if msg != "" {
			return s.renderFormError(c, http.StatusUnprocessableEntity, editData{Form: withStoredState(form, &read, s.now())}, msg)
		}
	} else {
		a.Status = article.StatusReview
	}
	note := strings.TrimSpace(normalizeNewlines(c.FormValue("note")))
	if utf8.RuneCountInString(note) > maxCommentRunes {
		return s.workflowError(c, id, http.StatusUnprocessableEntity, fmt.Sprintf("申請メモは%d文字以内で入力してください", maxCommentRunes))
	}
	a.LastEditedBy = user.ID
	// 翻訳の案を反映したときは、通常の保存と同じく、今の原文から作られた案なら要更新の印を外し、原文が変わる前に
	// 作られた（または原文を確かめられない）案なら要更新のままにする。
	if proposal.SourceCurrent {
		a.IsOutdated = false
	}
	if proposal.KeepOutdated {
		a.IsOutdated = true
	}
	// 編集ロック・チェックアウトは、書き込みと同じトランザクションで確かめ直す（writeGuard）。
	clearedCheckout := false
	if err := s.articles.SaveIfUnchanged(a, &read, s.writeGuard(id, user.ID, force, &clearedCheckout, nil)); err != nil {
		var co *checkedOutError
		switch {
		case errors.Is(err, article.ErrChanged):
			if !isAsync(c) && hasForm {
				latest, getErr := s.articles.GetByID(id)
				if errors.Is(getErr, article.ErrNotFound) {
					return echo.ErrNotFound
				}
				if getErr != nil {
					return getErr
				}
				errData := editData{Form: withStoredState(form, latest, s.now())}
				errData.CheckedOut, errData.CheckedOutBy, errData.CheckedOutAt = s.checkoutView(latest)
				return s.renderFormError(c, http.StatusConflict, errData, localizedMessage(c, changedKey))
			}
			return s.workflowError(c, id, http.StatusConflict, "他の端末またはユーザーによって記事が更新されているため校閲を申請できません")
		case errors.Is(err, lock.ErrNotLockHolder):
			if !isAsync(c) && hasForm {
				return s.renderFormError(c, http.StatusConflict,
					editData{Form: withStoredState(form, &read, s.now()), Lock: s.othersLock(ctx, id, user.ID)}, localizedMessage(c, lockLostKey))
			}
			return s.workflowError(c, id, http.StatusConflict, "編集ロックが失効または解除されたため校閲を申請できませんでした")
		case errors.As(err, &co):
			return s.workflowError(c, id, http.StatusConflict, checkedOutErrorMessage(co.by, "校閲申請").text(string(language(c))))
		case errors.Is(err, article.ErrInvalid):
			return s.workflowError(c, id, http.StatusUnprocessableEntity, "入力内容を確認してください")
		}
		return err
	}
	if clearedCheckout {
		a.CheckedOutBy, a.CheckedOutClient, a.CheckedOutAt = "", "", nil
	}
	s.reindexArticle(c, id)
	s.snapshot(c, a, proposalComment("校閲申請", proposal.Proposal))
	s.finishProposal(c, id, proposal.ID)
	s.addSystemComment(c, id, reviewRequestComment(note))
	// 校閲者がすぐに開けるよう、申請した人のロックは成功時に必ず解放する。
	_ = s.locker.Release(ctx, id, user.ID)

	if isAsync(c) {
		return c.JSON(http.StatusOK, map[string]any{"status": a.Status, "message": localizedMessage(c, "submitted")})
	}
	redirect := "/admin/articles?status=review" + kindQuery(a.Kind) + "&flash=submitted"
	if token != "" {
		redirect += "&saved_draft_token=" + url.QueryEscape(token)
	}
	return c.Redirect(http.StatusSeeOther, redirect)
}

// lockForAction は記事を変更する操作のために編集ロックを獲得する。他のユーザーが編集中なら
// lock.ErrAlreadyLocked と保持者の情報を、記事が無ければ 404 を返す。
//
// 戻り値の release は操作の終わりに操作のエラー（または応答）を渡して呼ぶ。操作が失敗し、かつ操作の前に
// 自分のロックを持っていなかった（編集画面を開いていない）場合だけロックを解放し、ロックを残さない。
func (s *Server) lockForAction(c echo.Context, id string) (*lock.LockInfo, func(error), error) {
	ctx := c.Request().Context()
	user := currentUser(c)
	held := false
	if pre, err := s.locker.Check(ctx, id, user.ID); err == nil {
		held = pre.IsLocked && pre.IsOwnLock
	}
	info, err := s.locker.Acquire(ctx, id, user.ID)
	if errors.Is(err, lock.ErrArticleNotFound) {
		return nil, nil, echo.ErrNotFound
	}
	if err != nil {
		return info, nil, err
	}
	release := func(opErr error) {
		if !held && (opErr != nil || c.Response().Status >= http.StatusBadRequest) {
			_ = s.locker.Release(ctx, id, user.ID)
		}
	}
	return info, release, nil
}

// reviewRequestComment は校閲申請のときに残す申し送りコメントの本文。
func reviewRequestComment(note string) string {
	if note == "" {
		note = "校閲をお願いします。"
	}
	return "【校閲申請】" + note
}

// handleRejectReview は校閲待ちの記事を差し戻す（校閲待ち → 下書き）。編集者・管理者のみ。
// 差し戻し理由（reason・必須）は申し送りコメントとして自動で登録する。
// 他のユーザーが編集中・ほかの PC で編集中（force で引き継がないとき）・編集画面を開いた後に記事が変わった（base_version）
// 場合は 409 を返す。
func (s *Server) handleRejectReview(c echo.Context) (err error) {
	id := c.Param("id")
	reason := strings.TrimSpace(normalizeNewlines(c.FormValue("reason")))
	if reason == "" {
		return s.workflowError(c, id, http.StatusUnprocessableEntity, "差し戻しの理由を入力してください")
	}
	if utf8.RuneCountInString(reason) > maxCommentRunes {
		return s.workflowError(c, id, http.StatusUnprocessableEntity, fmt.Sprintf("差し戻しの理由は%d文字以内で入力してください", maxCommentRunes))
	}

	info, release, err := s.lockForAction(c, id)
	if errors.Is(err, lock.ErrAlreadyLocked) {
		return s.workflowError(c, id, http.StatusConflict, info.UserName+"さんが編集中のため差し戻しできません")
	}
	if err != nil {
		return err
	}
	user := currentUser(c)
	ctx := c.Request().Context()
	defer func() {
		release(err)
		if err == nil {
			_ = s.locker.Release(ctx, id, user.ID)
		}
	}()

	_, ok, err := s.decideReview(c, id, "差し戻し", nil, func(a *article.Article) {
		a.Status = article.StatusDraft
	})
	if err != nil || !ok {
		return err
	}
	s.addSystemComment(c, id, "【差し戻し】"+reason)

	if isAsync(c) {
		return c.JSON(http.StatusOK, map[string]any{"status": article.StatusDraft, "message": localizedMessage(c, "rejected")})
	}
	return c.Redirect(http.StatusSeeOther, "/admin/articles/"+id+"/edit?flash=rejected")
}

// handleApprovePublish は校閲待ちの記事を承認して公開する。編集者・管理者のみ。
// publish_at（datetime-local、サイトのタイムゾーン）が空なら即時公開（校閲待ち → 公開中）、未来の日時なら予約投稿にする。
// 予約投稿は状態を公開、公開日時をその日時として保存し、その日時から読者に見え始める（article.IsScheduled）。
// 一度読者に見えた記事（公開日時が過去の記事）は、予約にはできず（422）、即時公開では最初の公開日時を保つ。
// 任意のコメント（comment）は承認の記録とともに申し送りコメントに残す。
// 他のユーザーが編集中・ほかの PC で編集中（force で引き継がないとき）・編集画面を開いた後に記事が変わった（base_version）
// 場合は 409 を返す。承認するのは編集画面で確かめた版だけにする。
func (s *Server) handleApprovePublish(c echo.Context) (err error) {
	id := c.Param("id")
	comment := strings.TrimSpace(normalizeNewlines(c.FormValue("comment")))
	if utf8.RuneCountInString(comment) > maxCommentRunes {
		return s.workflowError(c, id, http.StatusUnprocessableEntity, fmt.Sprintf("コメントは%d文字以内で入力してください", maxCommentRunes))
	}
	now := s.now().UTC()
	scheduledAt, msg := parsePublishAt(c.FormValue("publish_at"), now, s.timeLocation())
	if msg != "" {
		return s.workflowError(c, id, http.StatusUnprocessableEntity, msg)
	}

	info, release, err := s.lockForAction(c, id)
	if errors.Is(err, lock.ErrAlreadyLocked) {
		return s.workflowError(c, id, http.StatusConflict, info.UserName+"さんが編集中のため承認できません")
	}
	if err != nil {
		return err
	}
	user := currentUser(c)
	ctx := c.Request().Context()
	defer func() {
		release(err)
		if err == nil {
			_ = s.locker.Release(ctx, id, user.ID)
		}
	}()

	precheck := func(a *article.Article) (int, string) {
		// 設定を変える前に保存したページは、公開してから同期 API などのパスを隠さないよう、状態を変える前に検査する。
		if s.reservedPage(a) {
			return http.StatusUnprocessableEntity, i18n.Translate(string(language(c)), "reserved_page_slug", a.Slug)
		}
		// 一度公開した記事を予約にすると、公開日時まで読者から見えなくなる。断って即時公開での再承認を案内する。
		if refusesSchedule(a, scheduledAt, now) {
			return http.StatusUnprocessableEntity, "一度公開した記事は予約投稿にできません。公開日時を空欄にして承認してください（最初の公開日時のまま公開します）"
		}
		return 0, ""
	}
	a, ok, err := s.decideReview(c, id, "承認", precheck, func(a *article.Article) {
		a.Status = article.StatusPublished
		switch {
		case scheduledAt != nil:
			a.PublishedAt = scheduledAt
		case a.PublishedAt == nil || a.PublishedAt.After(now):
			// 一度公開した記事を再承認した場合は、最初の公開日時を保つ（article.Service.Save と同じ扱い）。
			// 公開日時が未来のまま残っていれば（予約を取り消しきれていない記事）、今を公開日時にする。
			a.PublishedAt = &now
		}
	})
	if err != nil || !ok {
		return err
	}
	s.reindexArticle(c, id)
	s.trackScheduled(c, id)

	// 応答の status は画面に出す状態（予約なら仮想の scheduled）。fetch で承認する画面との取り決めを変えない。
	status, flash, snap, record := article.StatusPublished, "approved", "承認・公開", "【承認】公開しました。"
	if scheduledAt != nil {
		status, flash, snap = article.StatusScheduled, "scheduled", "承認・予約公開"
		record = "【承認】" + scheduledAt.In(s.timeLocation()).Format("2006/01/02 15:04") + " に予約公開します。"
	} else if key := s.reflectAfterPublish(); key != "" {
		// 今すぐ公開した記事は、記事公開時の自動反映の設定に従ってサイトに反映し、その旨を知らせる。
		flash = key
	}
	s.snapshot(c, a, snap)
	if comment != "" {
		record += "\n" + comment
	}
	s.addSystemComment(c, id, record)

	if isAsync(c) {
		message := localizedMessage(c, flash)
		if scheduledAt != nil {
			message = s.scheduledNotice(c, *scheduledAt)
		}
		return c.JSON(http.StatusOK, map[string]any{"status": status, "message": message})
	}
	return c.Redirect(http.StatusSeeOther, "/admin/articles/"+id+"/edit?flash="+flash)
}

// decideReview は校閲待ちの記事 id に、承認・差し戻し（op は文言に使う操作名）の決定を書き込む。呼び出し側が lockForAction で
// 編集ロックを獲得してから呼ぶ。保存済みの記事を読み直し、校閲待ちであること・ほかの PC の編集中の印が無いこと（引き継ぐ
// 権限のある人の force なら印を外す。canTakeoverCheckout）・送られた base_version（編集画面を開いたときの版）が今の版と同じことを
// 確かめ、precheck（nil 可。断るなら状態コードと文を返す）が断らなければ、apply で状態を変えて、版を確かめる保存
// （SaveIfUnchanged）で書き込む。版は保存のたびに Save が1つ進める。編集ロックとチェックアウトは書き込みと同じトランザクションで
// 確かめ直す（writeGuard）。成功すれば保存後の記事と true を返す。断ったときは利用者向けの応答を返し終えて false を返す。
func (s *Server) decideReview(c echo.Context, id, op string, precheck func(*article.Article) (int, string), apply func(*article.Article)) (*article.Article, bool, error) {
	user := currentUser(c)
	force := canTakeoverCheckout(c, user)
	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return nil, false, echo.ErrNotFound
	}
	if err != nil {
		return nil, false, err
	}
	if a.Status != article.StatusReview {
		return nil, false, s.workflowError(c, id, http.StatusConflict, "校閲待ちの記事ではありません（現在: "+statusLabel(a.Status)+"）")
	}
	if checkedOut, by, _ := s.checkoutView(a); checkedOut && !force {
		return nil, false, s.workflowError(c, id, http.StatusConflict, checkedOutErrorMessage(by, op).text(string(language(c))))
	}
	changedMsg := "他の端末またはユーザーによって記事が更新されているため" + op + "できません。画面を開き直して内容を確かめてください"
	read := *a
	if !baseVersionMatches(c, &read) {
		return nil, false, s.workflowError(c, id, http.StatusConflict, changedMsg)
	}
	if precheck != nil {
		if code, msg := precheck(a); msg != "" {
			return nil, false, s.workflowError(c, id, code, msg)
		}
	}
	apply(a)
	if err := s.articles.SaveIfUnchanged(a, &read, s.writeGuard(id, user.ID, force, nil, nil)); err != nil {
		var co *checkedOutError
		switch {
		case errors.Is(err, article.ErrChanged):
			return nil, false, s.workflowError(c, id, http.StatusConflict, changedMsg)
		case errors.Is(err, lock.ErrNotLockHolder):
			return nil, false, s.workflowError(c, id, http.StatusConflict, "編集ロックが失効または解除されたため"+op+"できませんでした")
		case errors.As(err, &co):
			return nil, false, s.workflowError(c, id, http.StatusConflict, checkedOutErrorMessage(co.by, op).text(string(language(c))))
		case errors.Is(err, article.ErrReservedSlug):
			return nil, false, s.workflowError(c, id, http.StatusUnprocessableEntity, i18n.Translate(string(language(c)), "reserved_page_slug", a.Slug))
		case errors.Is(err, article.ErrInvalid):
			return nil, false, s.workflowError(c, id, http.StatusUnprocessableEntity, "記事の内容を確認してください")
		}
		return nil, false, err
	}
	return a, true, nil
}

// workflowError は状態・入力の不備を、fetch・HTMX には JSON のエラー、フォーム送信にはエラー通知付きの編集画面で返す。
func (s *Server) workflowError(c echo.Context, id string, code int, msg string) error {
	if isAsync(c) {
		return echo.NewHTTPError(code, msg)
	}
	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	data := editData{Form: formFromArticle(a, s.now())}
	data.CheckedOut, data.CheckedOutBy, data.CheckedOutAt = s.checkoutView(a)
	if info, err := s.locker.Check(c.Request().Context(), id, currentUser(c).ID); err == nil && info.IsLocked && !info.IsOwnLock {
		data.Lock = info
	}
	return s.renderFormError(c, code, data, msg)
}

// parsePublishAt は予約日時の入力 v（datetime-local の値、サイトのタイムゾーン loc）を、承認して公開・「公開する」の予約で
// 共通の規則で解釈する。空なら nil（今すぐ公開）を返す。形式の誤り・今以前の日時・今から MinScheduleLead より近い日時は、
// 利用者向けのメッセージ msg を返す。
func parsePublishAt(v string, now time.Time, loc *time.Location) (at *time.Time, msg string) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, ""
	}
	t, err := parseDatetimeLocal(v, loc)
	if err != nil {
		return nil, "予約日時の形式が正しくありません"
	}
	if !t.After(now) {
		return nil, "予約日時には現在より後の日時を指定してください"
	}
	if t.Before(now.Add(MinScheduleLead)) {
		return nil, fmt.Sprintf("予約日時には今から%d分以上先の日時を指定してください", int(MinScheduleLead/time.Minute))
	}
	return &t, ""
}

// refusesSchedule は記事 a を日時 at（nil なら今すぐ公開）で予約するのを断るか（D9）を返す。読者に見えたことのある
// 記事（公開日時が now 以前）を予約にすると、公開日時まで読者から見えなくなるため断る。
func refusesSchedule(a *article.Article, at *time.Time, now time.Time) bool {
	return at != nil && a.PublishedAt != nil && !a.PublishedAt.After(now)
}

// minScheduleAt は予約日時の入力欄に選べる最小の日時（datetime-local 形式、サイトのタイムゾーン loc）を返す。入力欄は
// 分単位のため、分の途中なら次の分に切り上げ、選んだ日時が parsePublishAt の規則（今から MinScheduleLead 以上先）に合うようにする。
func minScheduleAt(now time.Time, loc *time.Location) string {
	at := now.Add(MinScheduleLead)
	if t := at.Truncate(time.Minute); !t.Equal(at) {
		at = t.Add(time.Minute)
	}
	return at.In(loc).Format(datetimeLocalLayout)
}

// parseDatetimeLocal は datetime-local の値（秒は省略可）をサイトのタイムゾーン loc の日時として解釈し、UTC で返す。
func parseDatetimeLocal(v string, loc *time.Location) (time.Time, error) {
	for _, layout := range []string{datetimeLocalLayout, datetimeLocalLayout + ":05"} {
		if t, err := time.ParseInLocation(layout, v, loc); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid datetime %q", v)
}

// handleCommentList は記事の内部コメント（申し送りスレッド）のパーシャルを返す。エディタが定期的に再読み込みする。
func (s *Server) handleCommentList(c echo.Context) error {
	id := c.Param("id")
	if err := s.ensureArticle(id); err != nil {
		return err
	}
	data, err := s.commentList(c, id)
	if err != nil {
		return err
	}
	return c.Render(http.StatusOK, "comment_list", data)
}

// handleCommentCreate は内部コメントを投稿する。HTMX・fetch にはスレッドのパーシャルを返し、
// フォーム送信なら編集画面のスレッドへ戻る。コメントは公開サイトには表示しない。
func (s *Server) handleCommentCreate(c echo.Context) error {
	id := c.Param("id")
	if err := s.ensureArticle(id); err != nil {
		return err
	}
	content := strings.TrimSpace(normalizeNewlines(c.FormValue("content")))
	if content == "" {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, newLocalizedError("workflow_err_comment_required"))
	}
	if utf8.RuneCountInString(content) > maxCommentRunes {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, fmt.Sprintf("コメントは%d文字以内で入力してください", maxCommentRunes))
	}
	if err := s.insertComment(c, id, currentUser(c).ID, content); err != nil {
		return err
	}
	if !isAsync(c) {
		return c.Redirect(http.StatusSeeOther, "/admin/articles/"+id+"/edit#comments")
	}
	data, err := s.commentList(c, id)
	if err != nil {
		return err
	}
	return c.Render(http.StatusCreated, "comment_list", data)
}

// addSystemComment はワークフローの操作（申請・差し戻し・承認）を操作したユーザーのコメントとして記録する。
// 状態の変更は完了しているため、失敗してもログに残すだけにする。
func (s *Server) addSystemComment(c echo.Context, articleID, content string) {
	if err := s.insertComment(c, articleID, currentUser(c).ID, content); err != nil {
		c.Logger().Warnf("comment: article %s: %v", articleID, err)
	}
}

func (s *Server) insertComment(c echo.Context, articleID, userID, content string) error {
	id, err := newCommentID()
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(c.Request().Context(), `INSERT INTO article_comments (id, article_id, user_id, content, created_at)
		VALUES (?, ?, ?, ?, ?)`, id, articleID, userID, content, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("server: insert comment: %w", err)
	}
	return nil
}

// commentList は記事の内部コメントを古い順に返す。
// 同じミリ秒のコメントは書いた順（rowid）に並べる。ID はランダムなので順序に使えない。
func (s *Server) commentList(c echo.Context, articleID string) (commentListData, error) {
	data := commentListData{ArticleID: articleID, Comments: []commentView{}, Translator: i18n.Translator{Lang: string(language(c))}}
	err := s.db.SelectContext(c.Request().Context(), &data.Comments, `SELECT cm.id, cm.user_id, cm.content, cm.created_at,
			COALESCE(NULLIF(u.display_name, ''), u.username, '') AS user_name, COALESCE(u.role, '') AS user_role
		FROM article_comments cm
		LEFT JOIN users u ON u.id = cm.user_id
		WHERE cm.article_id = ?
		ORDER BY julianday(cm.created_at), cm.rowid`, articleID)
	if err != nil {
		return data, fmt.Errorf("server: list comments: %w", err)
	}
	me := currentUser(c).ID
	for i := range data.Comments {
		data.Comments[i].IsMine = data.Comments[i].UserID == me
	}
	return data, nil
}

// ensureArticle は記事 id が存在しなければ 404 を返す。
func (s *Server) ensureArticle(id string) error {
	var n int
	if err := s.db.Get(&n, `SELECT COUNT(*) FROM articles WHERE id = ?`, id); err != nil {
		return err
	}
	if n == 0 {
		return echo.ErrNotFound
	}
	return nil
}

func newCommentID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("server: generate comment id: %w", err)
	}
	return hex.EncodeToString(b), nil
}
