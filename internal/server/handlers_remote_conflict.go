package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/i18n"
)

func init() {
	flashMessages[flashRemotePublishConflict] = i18n.Translate(string(i18n.JA), flashRemotePublishConflict)
	flashKeys[flashRemotePublishConflict] = flashRemotePublishConflict
	flashErrorKeys[flashRemotePublishConflict] = true
	// 添付資料だけを送れなかったときの通知。表示言語の辞書から引くため flashKeys にも入れる
	// （無いと ?flash= が編集画面で捨てられ、失敗が利用者に伝わらない）。
	flashMessages["remote_published_attachments_failed"] = i18n.Translate(string(i18n.JA), "remote_published_attachments_failed")
	flashKeys["remote_published_attachments_failed"] = "remote_published_attachments_failed"
}

// flashRemotePublishConflict は、この PC で公開した記事を公開サーバーへ送ろうとしたが、この PC が最後に送った・取り込んだ後に
// 公開サーバーで記事が変わっていたため送らなかったことを知らせる通知のキー。編集画面は「公開サーバーへ送り直す」を出し、押すと
// 違いの画面（remote_conflict_dialog）でどちらを残すかを選べる。
const flashRemotePublishConflict = "remote_publish_conflict"

// isRemoteConflict は err が、公開サーバーの記事がこの PC で最後に送った・取り込んだ後に変わっていたための 409
// （SyncConflictCode）かを返す。
func isRemoteConflict(err error) bool {
	var re *remoteError
	return errors.As(err, &re) && re.Status == http.StatusConflict && re.Code == SyncConflictCode
}

// PC の sorus と公開サーバーの記事の食い違い（docs: 同期の衝突）を扱う部品。
//
//   - 提出・承認・予約では、PC が最後に取得したときの公開サーバーの更新日時（article.Article.RemoteUpdatedAt）を
//     base_updated_at として送り、その後に公開サーバーで変わっていれば公開サーバーが 409（SyncConflictCode）を返す。
//     この PC はそれを、差分（lineDiff）付きの 409 にしてブラウザへ返す（remoteSyncFailure）。
//   - 記事の内容を送るとき（書き手の提出・編集者の公開・一括同期）は、この PC が最後に送った・取り込んだときの更新日時を
//     必ず送る。この PC が公開サーバーのこの記事を知らなければ（更新日時が無ければ）、公開サーバーは同じく 409 を返す。
//   - 利用者が差分を見て「この PC の内容で上書き」を選ぶと、ブラウザは応答の server_updated_at を base_updated_at に
//     付けて送り直す（remoteBaseUpdatedAt）。「サーバー版を取り込む」は、公開サーバーの記事でこの PC の記事を置き換える
//     （handleRemotePullLatest）。書き手の提出と編集者の公開で同じ画面（remote_conflict_dialog）を使う。
//   - ほかの人が PC で編集中（SyncCheckedOutCode）の 409 も、「引き継ぐ」（force=1）を出せるよう 409 のまま返す。

// remoteConflictView は公開サーバーの記事が PC で取得した後に変わっていたときに、ブラウザへ返す 409 の応答。
// Rows・TitleRow は左がこの PC、右が公開サーバーの今の内容の差分。
type remoteConflictView struct {
	Code                  string    `json:"code"`
	Message               string    `json:"message"`
	ArticleID             string    `json:"article_id"`
	ServerTitle           string    `json:"server_title"`
	ServerContentMarkdown string    `json:"server_content_markdown"`
	ServerUpdatedAt       time.Time `json:"server_updated_at"`
	ServerFingerprint     string    `json:"server_fingerprint"`
	ServerAuthorName      string    `json:"server_author_name"`
	LocalTitle            string    `json:"local_title"`
	LocalVersion          int64     `json:"local_version,string,omitempty"`
	TitleRow              diffRow   `json:"title_row"`
	Rows                  []diffRow `json:"rows"`
	// TextChanged はタイトルか本文が違うか（この PC の版の履歴から戻せるのはタイトル・本文だけ）。Fields はほかに違う項目で、
	// どちらかを選ぶと置き換わる（履歴からは戻せない）。Changed はどれかが違うか。
	TextChanged bool            `json:"text_changed"`
	Fields      []conflictField `json:"fields"`
	Changed     bool            `json:"changed"`
}

// conflictField は違いの画面に並べる、タイトル・本文のほかに違う項目（表示用の名前と、この PC・公開サーバーの値）。
type conflictField struct {
	Label  string `json:"label"`
	Local  string `json:"local"`
	Server string `json:"server"`
}

// remoteParams はブラウザから届いた操作の値（フォームか JSON）を返す。JSON の真偽値・数値は文字列にする。
func remoteParams(c echo.Context) map[string]string {
	if v, ok := c.Get("remoteParams").(map[string]string); ok {
		return v
	}
	out := map[string]string{}
	if strings.HasPrefix(c.Request().Header.Get(echo.HeaderContentType), echo.MIMEApplicationJSON) {
		var raw map[string]any
		if err := json.NewDecoder(http.MaxBytesReader(c.Response(), c.Request().Body, 64<<10)).Decode(&raw); err == nil {
			for k, v := range raw {
				switch t := v.(type) {
				case string:
					out[k] = t
				case bool:
					if t {
						out[k] = "1"
					}
				case float64:
					out[k] = fmt.Sprint(t)
				}
			}
		}
	} else {
		for _, k := range []string{"overwrite", "force", "check", "base_fingerprint", "base_updated_at", "base_local_version", "base_version", "proposal_action", "proposal_id", "publish_at", "title"} {
			if v := c.FormValue(k); v != "" {
				out[k] = v
			}
		}
	}
	c.Set("remoteParams", out)
	return out
}

// remoteFlag は操作の値 name が「はい」（1・true）かを返す。
func remoteFlag(c echo.Context, name string) bool {
	switch strings.ToLower(strings.TrimSpace(remoteParams(c)[name])) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

// remoteBaseUpdatedAt は公開サーバーへ送る base_updated_at を返す。利用者が差分を見て上書きを選んだときは、ブラウザが
// 送った base_updated_at（公開サーバーの今の更新日時）を使い、無ければこの PC の記事 local の RemoteUpdatedAt を使う。
// どちらも無ければ nil（確かめない）。形式が正しくなければ 400 を返す。
func remoteBaseUpdatedAt(c echo.Context, local *article.Article) (*time.Time, error) {
	if v := strings.TrimSpace(remoteParams(c)["base_updated_at"]); v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return nil, echo.NewHTTPError(http.StatusBadRequest, i18n.Translate(string(language(c)), "remote_base_invalid"))
		}
		t = t.UTC()
		return &t, nil
	}
	if local != nil && local.RemoteFingerprint != "" && local.RemoteUpdatedAt != nil && !local.RemoteUpdatedAt.IsZero() {
		t := local.RemoteUpdatedAt.UTC()
		return &t, nil
	}
	return nil, nil
}

// A confirmed retry uses the fingerprint shown with the diff. A routine
// transfer uses the pair recorded at the last successful full transfer.
func remoteBaseFingerprint(c echo.Context, local *article.Article) string {
	params := remoteParams(c)
	if params["base_updated_at"] != "" {
		return params["base_fingerprint"]
	}
	if local == nil {
		return ""
	}
	return local.RemoteFingerprint
}

// localArticle は id のこの PC の記事を返す。無ければ nil。
func (s *Server) localArticle(id string) (*article.Article, error) {
	a, err := s.articles.GetByID(id)
	if errors.Is(err, article.ErrNotFound) {
		return nil, nil
	}
	return a, err
}

// remoteSyncFailure は公開サーバーとの通信の失敗 err をブラウザへの応答にする。食い違い（SyncConflictCode）は
// この PC の記事 local（nil 可）との差分を付けた 409、ほかの人の編集中（SyncCheckedOutCode）は need_force 付きの 409、
// 確認待ちの変更案がある（syncProposalPendingCode）ときはその旨の 409、それ以外は remoteFailure（502）にする。
func (s *Server) remoteSyncFailure(c echo.Context, err error, local *article.Article) error {
	var re *remoteError
	if !errors.As(err, &re) || re.Status != http.StatusConflict {
		return remoteFailure(c, err)
	}
	switch re.Code {
	case SyncConflictCode:
		var sc SyncConflictResponse
		if jerr := json.Unmarshal(re.body, &sc); jerr != nil {
			return remoteFailure(c, err)
		}
		view, verr := s.conflictView(c, sc, local)
		if verr != nil {
			return verr
		}
		return c.JSON(http.StatusConflict, view)
	case SyncCheckedOutCode:
		var co struct {
			CheckedOutBy string `json:"checked_out_by"`
		}
		_ = json.Unmarshal(re.body, &co)
		// 文言はこの PC の表示言語で作り、公開サーバーの応答の文言は見せない。
		// 同じ人が別の PC で編集中のときは、そのことが分かる文にする。
		lang := string(language(c))
		key := "remote_checked_out"
		me := ""
		if info, err := parseRemoteToken(s.loadRemoteConfig().Token, time.Now()); err == nil {
			me = info.Subject
		}
		if co.CheckedOutBy != "" && co.CheckedOutBy == me {
			key = "remote_checked_out_other"
		}
		return c.JSON(http.StatusConflict, map[string]any{
			"code":           SyncCheckedOutCode,
			"message":        i18n.Translate(lang, key, co.CheckedOutBy),
			"checked_out_by": co.CheckedOutBy,
			"need_force":     true,
		})
	case syncProposalPendingCode:
		// 公開サーバーの記事に、ほかの人や AI アプリの確認待ちの変更案がある。通信の失敗（502）ではなく、公開サーバーの
		// 編集者が案を片付けるまで送れないことを、この PC の表示言語の文で 409 のまま伝える（引き継ぎ・上書きでは解けない）。
		return c.JSON(http.StatusConflict, map[string]any{
			"code":    syncProposalPendingCode,
			"message": localizedMessage(c, "remote_conflict_proposal_pending"),
		})
	}
	return remoteFailure(c, err)
}

// syncProposalPendingCode は、公開サーバーの記事にほかの人や AI アプリの確認待ちの変更案があるため、提出を受け付けなかった
// ときの 409 のコード（公開サーバーの syncProposalPending と同じ値）。
const syncProposalPendingCode = "proposal_pending"

// conflictView は公開サーバーの食い違いの応答 sc を、この PC の記事 local（nil なら空として比べる）との差分付きにする。
// タイトル・本文の差分に加え、どちらかを選ぶと置き換わるほかの項目（抜粋・カテゴリー・スラッグ・アイキャッチ・公開日時）の
// うち違うものを、値を比較してから表示用の形にして並べる。
func (s *Server) conflictView(c echo.Context, sc SyncConflictResponse, local *article.Article) (remoteConflictView, error) {
	lang := string(language(c))
	var l SyncArticle
	var localVersion int64
	if local != nil {
		localVersion = local.Version
		var err error
		l, err = s.remoteSyncArticle(c.Request().Context(), local)
		if err != nil {
			return remoteConflictView{}, err
		}
	}
	r := sc.Article
	rows := lineDiff(l.ContentMarkdown, r.ContentMarkdown)
	textChanged := l.Title != r.Title || l.ContentMarkdown != r.ContentMarkdown
	titleOp := "same"
	if l.Title != r.Title {
		titleOp = "change"
	}
	var fields []conflictField
	left, right := reflect.ValueOf(l), reflect.ValueOf(r)
	for i := 0; i < left.NumField(); i++ {
		key := left.Type().Field(i).Tag.Get("label")
		if key == "" {
			continue
		} // ID identifies the pair; title and body have their own diff.
		lv, rv := left.Field(i).Interface(), right.Field(i).Interface()
		if key == "published" {
			if equalSyncDate(l.PublishedAt, r.PublishedAt) {
				continue
			}
		} else if reflect.DeepEqual(lv, rv) {
			continue
		}
		x, err := s.conflictFieldText(c, lang, key, lv, sc.Category)
		if err != nil {
			return remoteConflictView{}, err
		}
		y, err := s.conflictFieldText(c, lang, key, rv, sc.Category)
		if err != nil {
			return remoteConflictView{}, err
		}
		fields = append(fields, conflictField{Label: i18n.Translate(lang, "remote_conflict_field_"+key), Local: x, Server: y})
	}
	return remoteConflictView{
		Code:                  SyncConflictCode,
		Message:               i18n.Translate(lang, "remote_conflict_message"),
		ArticleID:             r.ID,
		ServerTitle:           r.Title,
		ServerContentMarkdown: r.ContentMarkdown,
		ServerUpdatedAt:       sc.ServerUpdatedAt,
		ServerAuthorName:      sc.ServerAuthorName,
		ServerFingerprint:     r.fingerprint(),
		LocalTitle:            l.Title,
		LocalVersion:          localVersion,
		TitleRow:              diffRow{Op: titleOp, Left: l.Title, Right: r.Title},
		Rows:                  rows,
		TextChanged:           textChanged,
		Fields:                fields,
		Changed:               textChanged || len(fields) > 0,
	}, nil
}

// conflictFieldText は違いの画面に出す項目 key の値 value の文。category は公開サーバーの記事のカテゴリ（この PC がまだ知らない
// カテゴリも、名前で出すため）。
func (s *Server) conflictFieldText(c echo.Context, lang, key string, value any, category SyncCategory) (string, error) {
	switch v := value.(type) {
	case *time.Time:
		if v != nil {
			return v.In(jst).Format("2006/01/02 15:04:05.999999999"), nil
		}
	case *int:
		if v != nil {
			return fmt.Sprint(*v), nil
		}
	case *string:
		if v != nil && *v != "" {
			return *v, nil
		}
	case string:
		if key == "category" && v != "" {
			if v != category.UID {
				err := s.db.GetContext(c.Request().Context(), &category, `SELECT `+categoryColumns+` FROM categories WHERE uid = ?`, v)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return "", err
				}
			}
			if v == category.UID {
				return category.Name + " (" + category.Slug + ")", nil
			}
		}
		if v != "" {
			return v, nil
		}
	case article.Status:
		if v != "" {
			return i18n.Translate(lang, "status_"+string(v)), nil
		}
	case article.Kind:
		if v != "" {
			return i18n.Translate(lang, "kind_"+string(v)), nil
		}
	case bool:
		if v {
			return i18n.Translate(lang, "remote_conflict_yes"), nil
		}
		return i18n.Translate(lang, "remote_conflict_no"), nil
	default:
		if v := fmt.Sprint(value); v != "" {
			return v, nil
		}
	}
	return i18n.Translate(lang, "remote_conflict_none"), nil
}

// A partial operation only authorizes a subsequent full receive on a clean PC.
// When sent is not nil (a submit that just transferred the full wire form),
// the PC also counts as clean when its stored wire fingerprint still equals
// the sent form, even though the baseline has not advanced yet. The expected
// fingerprint (the baseline, or the sent form) is checked against the stored
// row inside the save transaction, so a save during the transfer refuses the
// pull instead of overwriting it. The pull then advances the baseline, so a
// re-submit after editing succeeds without a 409.
func (s *Server) refreshAfterPartial(c echo.Context, cfg remoteConfig, local *article.Article, ref SyncArticleRef, sent *SyncArticle) string {
	if local == nil || local.Status == article.StatusDeleted {
		return ""
	}
	lang := string(language(c))
	unsent := i18n.Translate(lang, "remote_note_kept")
	ctx := c.Request().Context()
	// 受け取りを許す指紋（基準か、送ったばかりの形）。保存と同じトランザクションの中で保存済みの行と比べる。
	expect := local.RemoteFingerprint
	if err := s.checkSynced(ctx, local); err != nil {
		if !errors.Is(err, errLocalUnsent) {
			c.Logger().Warnf("check PC copy before pull: %v", err)
			return i18n.Translate(lang, "remote_note_unreadable")
		}
		if sent == nil {
			return unsent
		}
		expect = sent.fingerprint()
		if expect == "" {
			return unsent
		}
	}
	var out SyncPullArticleResponse
	err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionPullArticle, ArticleID: local.ID}, &out)
	if err == nil && (out.Article.ID != local.ID || !out.Article.UpdatedAt.Equal(ref.UpdatedAt)) {
		return unsent
	}
	if err == nil && (out.Article.Status == article.StatusPublished || local.Status == article.StatusPublished) && !currentUser(c).HasRole(auth.RoleEditor) {
		return unsent
	}
	if err == nil {
		err = s.replaceLocalWithRemote(c, cfg, &out.Article, local, &expect, "公開サーバーから取り込み")
	}
	if err != nil {
		if errors.Is(err, errLocalUnsent) || errors.Is(err, article.ErrChanged) {
			return unsent
		}
		if errors.Is(err, errRemoteChanged) {
			return i18n.Translate(lang, "remote_error_server_changed")
		}
		var he *echo.HTTPError
		if errors.As(err, &he) {
			// he.Message はこの PC で作った文言か、公開サーバーの応答の文言のどちらか。
			// 公開サーバーの応答の文言（サーバーの表示言語）は見せないため、汎用の文にする。
			c.Logger().Warnf("pull after remote change: %v", he.Message)
			return i18n.Translate(lang, "remote_note_pull_failed")
		}
		c.Logger().Warnf("pull after remote change: %v", err)
		return i18n.Translate(lang, "remote_note_pull_failed")
	}
	return ""
}

// checkoutRemote は公開サーバーの記事 id に、この PC で編集中の印を付ける（force ならほかの人の印を引き継ぐ）。
// PC と公開サーバーは同じ版で動かすため、断られたときは成功とせず、エラーを返す。
func (s *Server) checkoutRemote(ctx context.Context, cfg remoteConfig, id string, force bool) error {
	var out SyncCheckoutResponse
	return callRemote(ctx, cfg, SyncRequest{Action: SyncActionCheckout, ArticleID: id, Force: force, ClientID: s.remoteClientID(ctx)}, &out)
}

// releaseRemoteCheckout は checkoutRemote で付けた印を外す（取り込みに失敗したとき）。失敗してもログに残すだけにする。
func (s *Server) releaseRemoteCheckout(c echo.Context, cfg remoteConfig, id string) {
	ctx := c.Request().Context()
	if err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionReleaseCheckout, ArticleID: id, ClientID: s.remoteClientID(ctx)}, nil); err != nil {
		c.Logger().Warnf("remote sync: release checkout of article %s: %v", id, err)
	}
}

// handleRemotePublishArticle は、この PC で公開中の記事を公開サーバーへ送り直す（編集画面の「公開サーバーへ送り直す」と、
// 違いの画面の「この PC の内容で上書き」）。添付資料・フォトギャラリーの画像も送る（sendRemoteArticle）。公開サーバーで記事が
// 変わっていれば差分付きの 409（違いの画面で選ぶ）、ほかの人が編集中なら need_force 付きの 409 を返す。上書きを選んだときは、
// ブラウザが違いの画面で見た公開サーバーの更新日時（base_updated_at）を送る。
func (s *Server) handleRemotePublishArticle(c echo.Context) error {
	cfg, err := s.requireRemote(string(language(c)), auth.CanPublish, "remote_action_publish")
	if err != nil {
		return err
	}
	a, err := s.localArticle(c.Param("id"))
	if err != nil {
		return err
	}
	lang := string(language(c))
	if a == nil {
		return echo.NewHTTPError(http.StatusNotFound, i18n.Translate(lang, "remote_article_missing"))
	}
	if article.ViewStatus(a, s.now()) != article.StatusPublished {
		return echo.NewHTTPError(http.StatusConflict, i18n.Translate(lang, "remote_resend_not_published"))
	}
	base, err := remoteBaseUpdatedAt(c, a)
	if err != nil {
		return err
	}
	if err := http.NewResponseController(c.Response()).SetWriteDeadline(time.Now().Add(remotePublishDeadline)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		c.Logger().Warnf("remote publish: extend write deadline: %v", err)
	}
	ctx := withRemotePatience(c.Request().Context(), nil)
	out, err := s.sendTrackedRemoteArticle(ctx, cfg, a, remoteSendOptions{Base: base, BaseFingerprint: remoteBaseFingerprint(c, a), Force: canTakeoverCheckout(c, currentUser(c))}, c.Logger().Warnf)
	if errors.Is(err, article.ErrChanged) {
		return echo.NewHTTPError(http.StatusConflict, i18n.Translate(lang, "remote_dirty_article_changed"))
	}
	if errors.Is(err, errRemoteChanged) {
		return echo.NewHTTPError(http.StatusConflict, i18n.Translate(lang, "remote_error_server_changed"))
	}
	if err != nil {
		return s.remoteSyncFailure(c, err, a)
	}
	key := "remote_resent"
	if out.AttachmentsErr != nil {
		key = "remote_published_attachments_failed"
	}
	return c.JSON(http.StatusOK, map[string]any{
		"code": key, "message": i18n.Translate(lang, key),
		"dirty_articles": summarizeRemoteDirtyArticles(lang, s.remoteSenderFor(currentUser(c), cfg).articles(s.activeRemoteDirtyArticles())),
	})
}
