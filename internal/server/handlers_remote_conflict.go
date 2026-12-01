package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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
	ServerAuthorName      string    `json:"server_author_name"`
	LocalTitle            string    `json:"local_title"`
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
		for _, k := range []string{"overwrite", "force", "base_updated_at", "base_version", "proposal_action", "proposal_id", "publish_at"} {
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
			return nil, echo.NewHTTPError(http.StatusBadRequest, "base_updated_at の形式が正しくありません")
		}
		t = t.UTC()
		return &t, nil
	}
	if local != nil && local.RemoteUpdatedAt != nil && !local.RemoteUpdatedAt.IsZero() {
		t := local.RemoteUpdatedAt.UTC()
		return &t, nil
	}
	return nil, nil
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
// それ以外は remoteFailure（502）にする。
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
		return c.JSON(http.StatusConflict, map[string]any{
			"code":           SyncCheckedOutCode,
			"message":        re.Message,
			"checked_out_by": co.CheckedOutBy,
			"need_force":     true,
		})
	}
	return remoteFailure(c, err)
}

// conflictView は公開サーバーの食い違いの応答 sc を、この PC の記事 local（nil なら空として比べる）との差分付きにする。
// タイトル・本文の差分に加え、どちらかを選ぶと置き換わるほかの項目（抜粋・カテゴリー・スラッグ・アイキャッチ・公開日時）の
// うち違うものを、表示する形（カテゴリーはこの PC での名前、日時は日本時間の分まで）で並べる。
func (s *Server) conflictView(c echo.Context, sc SyncConflictResponse, local *article.Article) (remoteConflictView, error) {
	lang := string(language(c))
	none := i18n.Translate(lang, "remote_conflict_none")
	var l article.Article
	if local != nil {
		l = *local
	}
	rows := lineDiff(l.ContentMarkdown, sc.ServerContentMarkdown)
	textChanged := l.Title != sc.ServerTitle
	for _, r := range rows {
		textChanged = textChanged || r.Op != "same"
	}
	titleOp := "same"
	if l.Title != sc.ServerTitle {
		titleOp = "change"
	}

	ctx := c.Request().Context()
	var localCategory struct {
		Slug string `db:"slug"`
		Name string `db:"name"`
	}
	if local != nil {
		if err := s.db.GetContext(ctx, &localCategory, `SELECT slug, name FROM categories WHERE id = ?`, l.CategoryID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return remoteConflictView{}, fmt.Errorf("server: conflict view: category: %w", err)
		}
	}
	serverCategoryName := sc.ServerCategory
	if err := s.db.GetContext(ctx, &serverCategoryName, `SELECT name FROM categories WHERE slug = ?`, sc.ServerCategory); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return remoteConflictView{}, fmt.Errorf("server: conflict view: category: %w", err)
	}
	text := func(v string) string { return strings.TrimSpace(normalizeNewlines(v)) }
	when := func(t *time.Time) string {
		if t == nil || t.IsZero() {
			return ""
		}
		return t.In(jst).Format("2006/01/02 15:04")
	}
	var fields []conflictField
	add := func(key, localValue, serverValue, localShown, serverShown string) {
		if localValue == serverValue {
			return
		}
		if localShown == "" {
			localShown = none
		}
		if serverShown == "" {
			serverShown = none
		}
		fields = append(fields, conflictField{Label: i18n.Translate(lang, key), Local: localShown, Server: serverShown})
	}
	add("remote_conflict_field_excerpt", text(l.Excerpt), text(sc.ServerExcerpt), text(l.Excerpt), text(sc.ServerExcerpt))
	add("remote_conflict_field_category", localCategory.Slug, sc.ServerCategory, localCategory.Name, serverCategoryName)
	add("remote_conflict_field_slug", l.Slug, sc.ServerSlug, l.Slug, sc.ServerSlug)
	add("remote_conflict_field_featured", strings.TrimSpace(l.FeaturedImage), strings.TrimSpace(sc.ServerFeaturedImage),
		strings.TrimSpace(l.FeaturedImage), strings.TrimSpace(sc.ServerFeaturedImage))
	add("remote_conflict_field_published", when(l.PublishedAt), when(sc.ServerPublishedAt), when(l.PublishedAt), when(sc.ServerPublishedAt))

	return remoteConflictView{
		Code:                  SyncConflictCode,
		Message:               "公開サーバー側が新しく更新されています",
		ArticleID:             sc.ArticleID,
		ServerTitle:           sc.ServerTitle,
		ServerContentMarkdown: sc.ServerContentMarkdown,
		ServerUpdatedAt:       sc.ServerUpdatedAt,
		ServerAuthorName:      sc.ServerAuthorName,
		LocalTitle:            l.Title,
		TitleRow:              diffRow{Op: titleOp, Left: l.Title, Right: sc.ServerTitle},
		Rows:                  rows,
		TextChanged:           textChanged,
		Fields:                fields,
		Changed:               textChanged || len(fields) > 0,
	}, nil
}

// adoptRemoteRef は公開サーバーで保存できた記事 ref を、この PC の同じ記事に写す。公開サーバーがスラッグを付け直して
// いれば（同じスラッグの記事があったなど）それに合わせ、公開サーバーの更新日時を次の base_updated_at として残す。
// sent はこの PC から送った記事（提出）で、送った版の印も残す（MarkSynced）。記事を送らない承認・予約では nil で、
// この PC の記事の印は前回送った・受け取ったときのまま（その後のこの PC の変更は、送っていない変更のまま）にする。
// この PC に記事が無ければ何もしない。操作は終わっているため、失敗してもログに残すだけにする。スラッグを写したかを返す。
func (s *Server) adoptRemoteRef(c echo.Context, ref SyncArticleRef, sent *article.Article) bool {
	ctx := c.Request().Context()
	a := sent
	if a == nil {
		var err error
		if a, err = s.localArticle(ref.ID); err != nil {
			return false
		}
	}
	if a == nil || ref.ID == "" || a.ID != ref.ID {
		return false
	}
	adopted := false
	if ref.Slug != "" && ref.Slug != a.Slug {
		if err := s.articles.AdoptSlug(ctx, a.ID, ref.Slug); err != nil {
			c.Logger().Warnf("remote sync: adopt slug %q for article %s: %v", ref.Slug, a.ID, err)
		} else {
			adopted = true
			a.Slug = ref.Slug
			s.reindexArticle(c, a.ID)
		}
	}
	if !ref.UpdatedAt.IsZero() {
		var err error
		if sent != nil {
			err = s.articles.MarkSynced(ctx, sent, ref.UpdatedAt)
		} else {
			err = s.articles.SetRemoteUpdatedAt(ctx, a.ID, ref.UpdatedAt)
		}
		if err != nil {
			c.Logger().Warnf("remote sync: remember remote updated_at of article %s: %v", a.ID, err)
		}
	}
	return adopted
}

// checkoutRemote は公開サーバーの記事 id に、この PC で編集中の印を付ける（force ならほかの人の印を引き継ぐ）。
// 印を知らない古い公開サーバー（未対応の action として 400）では印を付けずに成功とする。
func (s *Server) checkoutRemote(ctx context.Context, cfg remoteConfig, id string, force bool) error {
	var out SyncCheckoutResponse
	err := callRemote(ctx, cfg, SyncRequest{Action: SyncActionCheckout, ArticleID: id, Force: force, ClientID: s.remoteClientID(ctx)}, &out)
	var re *remoteError
	if errors.As(err, &re) && re.Status == http.StatusBadRequest {
		return nil
	}
	return err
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
	cfg, err := s.requireRemote(auth.CanPublish, "記事の公開")
	if err != nil {
		return err
	}
	a, err := s.localArticle(c.Param("id"))
	if err != nil {
		return err
	}
	if a == nil {
		return echo.NewHTTPError(http.StatusNotFound, "記事が見つかりません")
	}
	lang := string(language(c))
	if article.ViewStatus(a, clockNow()) != article.StatusPublished {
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
	out, err := s.sendRemoteArticle(ctx, cfg, a, remoteSendOptions{Base: base, Force: remoteFlag(c, "force")}, c.Logger().Warnf)
	if err != nil {
		return s.remoteSyncFailure(c, err, a)
	}
	key := "remote_resent"
	switch {
	case out.AttachmentsUnsupported:
		key = "remote_published_attachments_old"
	case out.AttachmentsErr != nil:
		key = "remote_published_attachments_failed"
	}
	return c.JSON(http.StatusOK, map[string]any{"message": i18n.Translate(lang, key)})
}
