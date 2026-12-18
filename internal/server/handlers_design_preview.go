package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
)

// 「公開デザインで確認」（docs/specs/live-theme-preview.md）: 編集画面でいま入力している内容を、保存せずに適用中の
// 公開テーマで公開ページと同じに描く。
//
//	POST /admin/design-preview         フォームの値を保存と同じ規則（applyFormFields）で確かめ、メモリに写しを置いて
//	                                   303 GET /admin/design-preview/<token>
//	GET  /admin/design-preview/<token> 写しを公開テーマで描く（発行した本人だけ・30 分）
//	POST /admin/design-preview/open    デスクトップモードだけ。同じ写しを OS の既定のブラウザに
//	                                   PreviewTokenPath/<token>（60 秒・1回だけ）で開かせて 204。「確認に使うページ」
//	                                   （settingExternalPreviewURL）があれば、代わりにそのページを
//	                                   ?sorus_preview=<この PC の PreviewTokenPath/<token>.json> で開かせる
//	GET  PreviewTokenPath/<token>.json 写しを /api-data/articles/<slug>.json・/api-data/pages/<slug>.json と同じ形の
//	                                   JSON で返す（30 分・何度でも。この PC のホストだけ。CORS のヘッダーは付けない）
//
// 写しはメモリにだけ置き、DB・公開キャッシュ・閲覧数・静的出力・検索インデックス・RAG・関連記事のキャッシュには書かない。

const (
	// designPreviewPath は「公開デザインで確認」の送信先（管理画面の CSRF・ログインの内側）。
	designPreviewPath = "/admin/design-preview"
	// designPreviewTTL は管理画面で開く写しとテーマのプレビューを使える時間。同じタブで再読み込みできる。
	designPreviewTTL = 30 * time.Minute
	// designPreviewOneShotTTL は既定のブラウザで開く写し（PreviewTokenPath）を使える時間。ブラウザが起動して開くまでの間だけ。
	designPreviewOneShotTTL = 60 * time.Second
	// designPreviewPerUser は1人が持てる写しの数。超えたらその人の古いものから消す。
	designPreviewPerUser = 5
	// designPreviewMaxBytes はすべての写しの大きさの合計の上限。超えたら全体で古いものから消す。
	designPreviewMaxBytes = 32 << 20
)

// designPreview は「公開デザインで確認」で作った写し、またはテーマのプレビュー1つ。
type designPreview struct {
	userID string
	// themeID はテーマのプレビューで描くテーマ。記事の写しでは空。
	themeID string
	// article は保存したらこうなる記事の値（保存済みの記事のコピー、新規は空の記事に applyFormFields を当てたもの）。
	article article.Article
	// savedID は保存済みの記事の ID（新規は空）。関連記事を保存済みの行から求めるために使う。
	savedID   string
	size      int
	expiresAt time.Time
	// oneShot は既定のブラウザ用（PreviewTokenPath）の写しか。最初の GET で消す。
	oneShot bool
	// jsonView は「確認に使うページ」に渡す JSON（PreviewTokenPath/<token>.json）の写しか。ログインの Cookie の無い
	// ほかのサイトのサーバーが読むため、期限（designPreviewTTL）の間は何度でも読める（getJSON）。
	jsonView bool
	seq      uint64
}

// designPreviewStore は記事の写しとテーマのプレビューのメモリ上の置き場所。零値で使う。発行・使用のたびに期限の切れた
// ものを掃除する。記事の写しは1人 designPreviewPerUser 件・全体 designPreviewMaxBytes を超えたら古いものから消す。
// テーマは利用者とカタログで確認したテーマの組み合わせごとに1件を持つ。sorus を終了するとすべて消える。
type designPreviewStore struct {
	// themeOpenMu は発行からブラウザ起動までを直列化し、失敗した要求が別の要求で開いたトークンを消さないようにする。
	themeOpenMu sync.Mutex
	mu          sync.Mutex
	items       map[string]*designPreview
	total       int
	seq         uint64
}

// designPreviewArticle は写しに置く記事の値（renderArticlePreview が使う欄だけ）。描くのに使わない欄（ContentHTML・
// 編集ロック・同期の印など）は持たない。上限の計算（designPreviewSize）はここに残す文字列の欄をすべて数える。
func designPreviewArticle(a *article.Article) article.Article {
	return article.Article{
		Title: a.Title, Slug: a.Slug, Excerpt: a.Excerpt, ContentMarkdown: a.ContentMarkdown, FeaturedImage: a.FeaturedImage,
		AuthorID: a.AuthorID, CategoryID: a.CategoryID, Kind: a.Kind, Lang: a.Lang, ParentID: a.ParentID, SortOrder: a.SortOrder,
		CreatedAt: a.CreatedAt, PublishedAt: a.PublishedAt, DOI: a.DOI, JournalName: a.JournalName,
		ConferenceName: a.ConferenceName, CoAuthors: a.CoAuthors, TranslationGroupID: a.TranslationGroupID,
	}
}

// designPreviewSize は写しの大きさ（上限の計算に使う、designPreviewArticle が残す文字列の欄のバイト数と、savedID・userID の
// 合計に、そのほかの欄の分として 256 を足したもの）。
func designPreviewSize(p *designPreview) int {
	a := &p.article
	return len(a.Title) + len(a.Slug) + len(a.Excerpt) + len(a.ContentMarkdown) + len(a.FeaturedImage) + len(a.AuthorID) +
		len(a.Kind) + len(a.Lang) + len(a.ParentID) + len(a.DOI) + len(a.JournalName) + len(a.ConferenceName) + len(a.CoAuthors) +
		len(a.TranslationGroupID) + len(p.savedID) + len(p.userID) + 256
}

// errDesignPreviewTooLarge は1つで designPreviewMaxBytes を超える写し（置かずに断る）。
var errDesignPreviewTooLarge = errors.New("server: design preview too large")

// issue は p を置き、推測できないトークン（128 ビットの乱数の 32 文字の16進数）を返す。期限は p.oneShot で決める。
// 1つで designPreviewMaxBytes を超える写しは置かず（ほかの写しも消さず）errDesignPreviewTooLarge を返す。
func (st *designPreviewStore) issue(p designPreview, now time.Time) (string, error) {
	token, _, err := st.issueOrReuse(p, now)
	return token, err
}

// issueOrReuse は同じ利用者・テーマの有効なトークンを、期限を延ばさずに返す。第2戻り値は新規発行したかを示す。
func (st *designPreviewStore) issueOrReuse(p designPreview, now time.Time) (string, bool, error) {
	if p.themeID == "" {
		p.article = designPreviewArticle(&p.article)
		p.size = designPreviewSize(&p)
		if p.size > designPreviewMaxBytes {
			return "", false, errDesignPreviewTooLarge
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.sweepLocked(now)
	if p.themeID != "" {
		for token, existing := range st.items {
			if existing.userID == p.userID && existing.themeID == p.themeID {
				return token, false, nil
			}
		}
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", false, fmt.Errorf("server: generate design preview token: %w", err)
	}
	token := hex.EncodeToString(b[:])
	p.expiresAt = now.Add(designPreviewTTL)
	if p.oneShot {
		p.expiresAt = now.Add(designPreviewOneShotTTL)
	}
	if st.items == nil {
		st.items = make(map[string]*designPreview)
	}
	st.seq++
	p.seq = st.seq
	if p.themeID == "" {
		// 自分の写しが件数の上限に達していれば、自分の古いものから消す。
		for st.countLocked(p.userID) >= designPreviewPerUser {
			st.deleteLocked(st.oldestLocked(p.userID))
		}
		// 全体の容量に収まるまで、全体で古い写しから消す。
		for st.total+p.size > designPreviewMaxBytes {
			st.deleteLocked(st.oldestLocked(""))
		}
	}
	st.items[token] = &p
	st.total += p.size
	return token, true, nil
}

// get は管理画面で開く写し（oneShot でない）を、発行した本人 userID にだけ返す。期限内なら何度でも使える。
func (st *designPreviewStore) get(token, userID string, now time.Time) (designPreview, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.sweepLocked(now)
	p, ok := st.items[token]
	if !ok || p.oneShot || p.jsonView || p.themeID != "" || p.userID != userID {
		return designPreview{}, false
	}
	return *p, true
}

// getJSON は「確認に使うページ」に渡す JSON の写し（jsonView）を返す。期限内なら何度でも使える。
func (st *designPreviewStore) getJSON(token string, now time.Time) (designPreview, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.sweepLocked(now)
	p, ok := st.items[token]
	if !ok || !p.jsonView {
		return designPreview{}, false
	}
	return *p, true
}

// getTheme は既定のブラウザで開くテーマの ID を返す。期限内なら何度でも使える。
func (st *designPreviewStore) getTheme(token string, now time.Time) (string, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.sweepLocked(now)
	p, ok := st.items[token]
	if !ok || p.themeID == "" {
		return "", false
	}
	return p.themeID, true
}

// consume は既定のブラウザで開く写し（oneShot）を返して消す。見つかれば期限にかかわらず消すため、2回目からは使えない。
func (st *designPreviewStore) consume(token string, now time.Time) (designPreview, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	p, ok := st.items[token]
	if !ok || !p.oneShot {
		st.sweepLocked(now)
		return designPreview{}, false
	}
	st.deleteLocked(token)
	st.sweepLocked(now)
	if !now.Before(p.expiresAt) {
		return designPreview{}, false
	}
	return *p, true
}

// revoke はまだ使っていない写しを消す（既定のブラウザを開けなかったとき）。
func (st *designPreviewStore) revoke(token string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.deleteLocked(token)
}

// sweepLocked は期限の切れた写しを消す。st.mu を持って呼ぶ。
func (st *designPreviewStore) sweepLocked(now time.Time) {
	for token, p := range st.items {
		if !now.Before(p.expiresAt) {
			st.deleteLocked(token)
		}
	}
}

func (st *designPreviewStore) deleteLocked(token string) {
	if p, ok := st.items[token]; ok {
		st.total -= p.size
		delete(st.items, token)
	}
}

func (st *designPreviewStore) countLocked(userID string) int {
	n := 0
	for _, p := range st.items {
		if p.themeID == "" && p.userID == userID {
			n++
		}
	}
	return n
}

// oldestLocked はいちばん古い写しのトークンを返す。userID が空でなければその人の写しから選ぶ。
func (st *designPreviewStore) oldestLocked(userID string) string {
	var (
		oldest string
		seq    uint64
	)
	for token, p := range st.items {
		if p.themeID != "" || (userID != "" && p.userID != userID) {
			continue
		}
		if oldest == "" || p.seq < seq {
			oldest, seq = token, p.seq
		}
	}
	return oldest
}

// designPreviewFromForm は要求のフォーム（編集画面の #article-form の欄と article_id）から写しを作る。保存済みの記事
// （article_id）のコピー、新規は空の記事に、保存と同じ applyFormFields を当てる。title の欄そのものが無い要求は保存済みの
// 内容をそのまま使う。存在しない・ゴミ箱の記事は 404、編集画面を開けない記事は 403。入力の不備は 422 で、保存と同じ文言。
func (s *Server) designPreviewFromForm(c echo.Context) (designPreview, error) {
	user := currentUser(c)
	if user == nil {
		return designPreview{}, echo.ErrUnauthorized
	}
	p := designPreview{userID: user.ID}
	if id := strings.TrimSpace(c.FormValue("article_id")); id != "" {
		saved, err := s.articles.GetByID(id)
		if errors.Is(err, article.ErrNotFound) {
			return designPreview{}, echo.ErrNotFound
		}
		if err != nil {
			return designPreview{}, err
		}
		if saved.Status == article.StatusDeleted {
			return designPreview{}, echo.ErrNotFound
		}
		if err := requireArticleAccess(user, saved, true); err != nil {
			return designPreview{}, err
		}
		p.article, p.savedID = *saved, saved.ID
	} else {
		p.article = article.Article{AuthorID: user.ID, Kind: article.KindPost, Lang: "ja"}
	}
	params, err := c.FormParams()
	if err != nil {
		return designPreview{}, echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	if _, hasTitle := params["title"]; hasTitle || p.savedID == "" {
		form := readArticleForm(c)
		// 閲覧専用・編集ロック中の編集画面では、カテゴリの欄が無効（disabled）で送られない。保存済みの記事なら保存済みの
		// カテゴリで描く（種類・親・並び順は applyFormFields が欄の無い送信で保存済みの値を使う）。
		if p.savedID != "" && form.CategoryID == 0 {
			form.CategoryID = p.article.CategoryID
		}
		msg, err := s.applyFormFields(c, &p.article, form)
		if err != nil {
			return designPreview{}, err
		}
		if msg != "" {
			return designPreview{}, echo.NewHTTPError(http.StatusUnprocessableEntity, newLocalizedError("design_preview_err_input", strings.TrimRight(msg, "。.")))
		}
	}
	// スラッグは保存と同じ規則で作る（空ならタイトルから）。重複は確かめない（DB に書かないため）。
	p.article.Slug = pageSlugOf(articleForm{Title: p.article.Title, Slug: p.article.Slug})
	if p.article.Lang != "en" {
		p.article.Lang = "ja"
	}
	return p, nil
}

// issueDesignPreview は写しを置く。大きすぎる写しは 413 で、利用者向けの文言を返す。
func (s *Server) issueDesignPreview(p designPreview) (string, error) {
	token, err := s.designPreviews.issue(p, s.now())
	if errors.Is(err, errDesignPreviewTooLarge) {
		return "", echo.NewHTTPError(http.StatusRequestEntityTooLarge, newLocalizedError("design_preview_err_too_large"))
	}
	return token, err
}

// handleDesignPreviewCreate は写しを作り、それを描くページへ 303 で移す（POST /admin/design-preview）。
// POST の応答で直接描かないのは、プレビューのタブで再読み込みしても再送信の確認を出さないため。
func (s *Server) handleDesignPreviewCreate(c echo.Context) error {
	p, err := s.designPreviewFromForm(c)
	if err != nil {
		return err
	}
	token, err := s.issueDesignPreview(p)
	if err != nil {
		return err
	}
	return c.Redirect(http.StatusSeeOther, designPreviewPath+"/"+token)
}

// handleDesignPreviewShow は写しを公開テーマで描く（GET /admin/design-preview/:token）。発行した本人だけが開け、
// ほかの人・期限切れ・知らないトークンは 404。
func (s *Server) handleDesignPreviewShow(c echo.Context) error {
	user := currentUser(c)
	if user == nil {
		return echo.ErrNotFound
	}
	p, ok := s.designPreviews.get(c.Param("token"), user.ID, s.now())
	if !ok {
		return echo.ErrNotFound
	}
	return s.renderArticlePreview(c, p)
}

// handleDesignPreviewOpen はデスクトップモードで、写しを OS の既定のブラウザに開かせて 204 を返す
// （POST /admin/design-preview/open）。既定のブラウザにはアプリのウィンドウのログインの Cookie が無いため、1回だけ・
// 60 秒だけ使えるトークンの PreviewTokenPath/<token> を、いま届いた要求と同じこの PC のオリジンで開かせる。
// 「確認に使うページ」（読者が見るサイトの下書きの確認用のページ）を設定していれば、写しの JSON（30 分だけ使える
// PreviewTokenPath/<token>.json）の URL を ?sorus_preview= に付けて、そのページを開かせる。
// サーバーモードでは 404、ブラウザを起動できなければ 500 にして写しを消す。
func (s *Server) handleDesignPreviewOpen(c echo.Context) error {
	if !s.cfg.Desktop {
		return echo.ErrNotFound
	}
	origin, err := desktopPreviewOrigin(c.Scheme(), c.Request().Host)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	p, err := s.designPreviewFromForm(c)
	if err != nil {
		return err
	}
	page := s.getSetting(settingExternalPreviewURL, "")
	p.oneShot, p.jsonView = page == "", page != ""
	token, err := s.issueDesignPreview(p)
	if err != nil {
		return err
	}
	if page == "" {
		return s.openDesktopPreview(c, origin, token, true)
	}
	target, err := previewPageTarget(page, origin+PreviewTokenPath+"/"+token+".json")
	if err != nil {
		s.designPreviews.revoke(token)
		return err
	}
	return s.openPreviewTarget(c, target, token, true)
}

// openDesktopPreview はトークンを OS の既定のブラウザで開く。新規発行したトークンは起動に失敗したら消す。
func (s *Server) openDesktopPreview(c echo.Context, origin, token string, issued bool) error {
	return s.openPreviewTarget(c, origin+PreviewTokenPath+"/"+token, token, issued)
}

// openPreviewTarget はトークン token の写しを開く URL target を OS の既定のブラウザで開く。新規発行したトークンは起動に
// 失敗したら消す。
func (s *Server) openPreviewTarget(c echo.Context, target, token string, issued bool) error {
	if err := desktopOpenBrowser(target); err != nil {
		// 開けなかったトークンは使わせない（エラーの文に URL が含まれていても、ログからは開けない）。
		if issued {
			s.designPreviews.revoke(token)
		}
		c.Logger().Errorf("desktop: open preview: %v", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "could not open the browser")
	}
	return c.NoContent(http.StatusNoContent)
}

// handleTokenDesignPreview は既定のブラウザで開くテーマのプレビューか記事の写しを描く（GET PreviewTokenPath/:token）。
// 記事のトークンは1回限り、テーマは期限内なら何度でも開ける。<token>.json は「確認に使うページ」に渡す写しの JSON
// （handleDesignPreviewJSON）。期限切れ・知らないトークンは 404。
func (s *Server) handleTokenDesignPreview(c echo.Context) error {
	if !s.cfg.Desktop {
		return echo.ErrNotFound
	}
	token, now := c.Param("token"), s.now()
	if t, ok := strings.CutSuffix(token, ".json"); ok {
		return s.handleDesignPreviewJSON(c, t)
	}
	if id, ok := s.designPreviews.getTheme(token, now); ok {
		return s.renderThemePreview(c, id, c.QueryParam("page"), token)
	}
	p, ok := s.designPreviews.consume(token, now)
	if !ok {
		return echo.ErrNotFound
	}
	return s.renderArticlePreview(c, p)
}

// articlePreviewContextKey は「公開デザインで確認」の写しを公開テーマで描いている要求であることを echo.Context に入れる
// キー。閲覧数を数えず、検索エンジン・解析タグに渡さず、開いている画面の接続のスクリプトも入れない（renderPublic）。
const articlePreviewContextKey = "server.articlePreview"

// isArticlePreview は「公開デザインで確認」の写しを描いている要求か返す。
func isArticlePreview(c echo.Context) bool {
	v, _ := c.Get(articlePreviewContextKey).(bool)
	return v
}

// renderArticlePreview は写し p を、適用中の公開テーマで公開ページと同じに描く（記事は renderArticleDetail、
// 固定ページは renderPageDetail）。DB は読むだけ。
func (s *Server) renderArticlePreview(c echo.Context, p designPreview) error {
	ctx := c.Request().Context()
	a, err := s.previewArticle(ctx, p)
	if err != nil {
		return err
	}
	// 関連記事は保存済みの行から求める（公開ページと同じ入力なので、関連記事のキャッシュを未保存の値で汚さない）。
	var related publicArticle
	if p.savedID != "" {
		if err := s.db.GetContext(ctx, &related, `SELECT `+publicArticleColumns+publicArticleFrom+`WHERE a.id = ? AND `+
			postKindCondition+` AND `+publishedCondition, p.savedID, article.StatusPublished, s.nowFor(ctx)); err != nil &&
			!errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}

	c.Set(articlePreviewContextKey, true)
	setPreviewHeaders(c)
	if a.Kind == article.KindPage {
		return s.renderPageDetail(c, a, a.Lang, s.loadSiteStructure(ctx))
	}
	return s.renderArticleDetail(c, a, a.Lang, related)
}

// setPreviewHeaders は写しの応答に、保存させない・検索エンジンに載せない・ほかのサイトへ URL を渡さないヘッダーを付ける。
func setPreviewHeaders(c echo.Context) {
	h := c.Response().Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Robots-Tag", "noindex")
	h.Set("Referrer-Policy", "same-origin")
}

// handleDesignPreviewJSON は「確認に使うページ」に渡す写しを、Headless 向けの公開データの記事1件
// （/api-data/articles/<slug>.json）・固定ページ1件（/api-data/pages/<slug>.json）と同じ形の JSON で返す
// （GET PreviewTokenPath/<token>.json）。この PC のホスト（localhost・127.0.0.1・[::1]）への要求だけに応え、CORS の
// ヘッダーは付けない（ほかのサイトのブラウザからは読めず、この PC で動かしている確認用のサーバーが読む）。DB は読むだけ。
func (s *Server) handleDesignPreviewJSON(c echo.Context, token string) error {
	if _, err := desktopPreviewOrigin(c.Scheme(), c.Request().Host); err != nil {
		return echo.ErrNotFound
	}
	p, ok := s.designPreviews.getJSON(token, s.now())
	if !ok {
		return echo.ErrNotFound
	}
	ctx := c.Request().Context()
	a, err := s.previewArticle(ctx, p)
	if err != nil {
		return err
	}
	sc, err := s.headlessScope(ctx)
	if err != nil {
		return err
	}
	body, err := s.headlessBodyOf(ctx, sc, a)
	if err != nil {
		return err
	}
	setPreviewHeaders(c)
	if a.Kind == article.KindPage {
		parent, err := s.headlessParentSlug(ctx, sc, a)
		if err != nil {
			return err
		}
		return writeHeadlessJSON(c, headlessPage{Schema: headlessSchema, headlessPageItem: s.headlessPageItemOf(sc, a, parent), headlessBody: body})
	}
	// 執筆者・論文の情報は、公開データの記事1件（handleHeadlessArticle）と同じ決まりで付ける。
	out := headlessArticle{Schema: headlessSchema, headlessArticleItem: s.headlessArticleItemOf(sc, a), headlessBody: body}
	if authorShown(s.getShowAuthor(), a.IsScholarly()) && a.AuthorName != "" {
		out.Author = &headlessAuthor{Name: a.AuthorName}
	}
	if a.IsScholarly() {
		out.Scholarly = &headlessScholarly{DOI: a.DOI, DOIURL: a.DOIURL(), JournalName: a.JournalName,
			ConferenceName: a.ConferenceName, CoAuthors: a.CoAuthorList()}
	}
	return writeHeadlessJSON(c, out)
}

// previewArticle は写し p を、公開ページ・公開データと同じ関数で描ける publicArticle にする（公開日時が無ければ今、
// 執筆者名・カテゴリは保存済みの行から、翻訳グループは保存済みの値か既にある記事のもの）。DB は読むだけ。
func (s *Server) previewArticle(ctx context.Context, p designPreview) (publicArticle, error) {
	src := p.article
	now := s.now().UTC()
	a := publicArticle{
		ID:             p.savedID,
		Title:          src.Title,
		Slug:           src.Slug,
		Excerpt:        src.Excerpt,
		FeaturedImage:  src.FeaturedImage,
		Markdown:       src.ContentMarkdown,
		Kind:           src.Kind,
		Lang:           src.Lang,
		ParentID:       src.ParentID,
		SortOrder:      src.SortOrder,
		CreatedAt:      src.CreatedAt,
		DOI:            src.DOI,
		JournalName:    src.JournalName,
		ConferenceName: src.ConferenceName,
		CoAuthors:      src.CoAuthors,
		PublishedAt:    now,
		UpdatedAt:      now,
	}
	if a.Kind != article.KindPage {
		a.ParentID = ""
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = now
	}
	if src.PublishedAt != nil {
		a.PublishedAt = *src.PublishedAt
	}
	if err := s.db.GetContext(ctx, &a.AuthorName, `SELECT COALESCE(NULLIF(display_name, ''), username, '') FROM users WHERE id = ?`,
		src.AuthorID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return publicArticle{}, err
	}
	var cat struct {
		Name string `db:"name"`
		Slug string `db:"slug"`
	}
	switch err := s.db.GetContext(ctx, &cat, `SELECT name, slug FROM categories WHERE id = ?`, src.CategoryID); {
	case err == nil:
		a.CategoryName, a.CategorySlug = cat.Name, cat.Slug
	case !errors.Is(err, sql.ErrNoRows):
		return publicArticle{}, err
	}
	// 翻訳グループは保存済みの値（公開ページと同じく、空なら記事 ID）。新規の翻訳は、既にある記事の翻訳グループと
	// 一致するときだけ使う（言語の切り替え・hreflang が公開中の翻訳を指す）。
	if p.savedID != "" {
		var saved struct {
			Group string `db:"g"`
		}
		if err := s.db.GetContext(ctx, &saved, `SELECT COALESCE(NULLIF(translation_group_id, ''), id) AS g FROM articles WHERE id = ?`,
			p.savedID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return publicArticle{}, err
		}
		a.TranslationGroupID = saved.Group
	} else if g := strings.TrimSpace(src.TranslationGroupID); g != "" {
		var n int
		if err := s.db.GetContext(ctx, &n, `SELECT COUNT(*) FROM articles WHERE translation_group_id = ? OR id = ?`, g, g); err != nil {
			return publicArticle{}, err
		}
		if n > 0 {
			a.TranslationGroupID = g
		}
	}
	return a, nil
}
