package server

// Headless 向けの公開データ（/api-data/*）。
//
// ほかのサイトやアプリ（Next.js・Astro などで作った表示用のサイト）が、SORUS の公開中の記事・固定ページとサイト構成を
// 読むための、読むだけの JSON。公開サーバー・公開専用モード・デスクトップ（127.0.0.1）のどれでも同じ URL で返し、静的な
// 書き出し（Export）は同じ応答をそのまま api-data/ に保存する。出力は公開中の内容と設定だけで決まり（要求の Host や
// 時刻・乱数を含めない）、ライブの応答と書き出したファイルはバイト単位で一致する（添付資料のリンクも、ライブ・静的の
// どちらでも開ける同じ URL /attachments/<保存ファイル名> にする。staticAttachmentLinks）。
//
//   - /api-data/site.json            サイト情報・言語・メニュー・フッターのサイトマップ・トップ・カテゴリ
//   - /api-data/articles.json        公開中の記事の一覧（新しい順。本文なし）
//   - /api-data/articles/<slug>.json 公開中の記事1件（一覧の項目と、本文・目次・著者・論文情報・添付資料・SEO など）
//   - /api-data/pages.json           公開中の固定ページの一覧（並び順。本文なし。親子は parent_slug と sort_order）
//   - /api-data/pages/<slug>.json    公開中の固定ページ1件
//
// 出すのは読者に見えるもの（公開中で公開日時を迎えた記事・固定ページ。多言語対応が OFF なら英語のものを除く）だけで、
// 下書き・校閲待ち・予約投稿・ゴミ箱、内部コメント、ユーザー ID、本文の Markdown は出さない。著者名は公開ページ（署名・
// 構造化データ・フィード）と同じ規則（authorShown）で出す。本文・画像・説明・OGP 画像・翻訳・添付資料は公開ページと同じ関数
// （renderContentBody・uploadedImage・articleDescription・contentOGImage・buildTranslationsAndHreflangs など）で作る。
//
// 決まり: どのファイルも schema（形の版）を持つ。日時は UTC の RFC 3339。リンクは path（サイト内のパス）と、公開サイト URL を
// 設定しているときだけ url（絶対 URL。外部のリンクは url だけ）を出す。言語ごとに違うもの（記事・固定ページ・メニュー・
// カテゴリ）は全言語の項目を1つの並びにし、項目の lang で絞り込む。

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"hash/fnv"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"golang.org/x/net/html"

	"sorus/internal/article"
	"sorus/internal/image"
	"sorus/internal/markdown"
)

const (
	// headlessDataPrefix は Headless 向けの公開データの URL の前置き（静的な書き出しではフォルダ名）。固定ページのスラッグには
	// 使えない（article.IsReservedPageSlug）。
	headlessDataPrefix = "/api-data"
	// headlessSchema は /api-data/* の JSON の形の版。互換性の無い変更をしたら上げる。
	headlessSchema = 1
	// headlessContentType は /api-data/* の Content-Type。静的な書き出しの _headers も同じ値を付ける。
	headlessContentType = "application/json; charset=utf-8"
)

// headlessLink は公開 URL。Path はサイト内のパス、URL は絶対 URL（公開サイト URL を設定しているときだけ。外部のリンクは
// URL だけ）。項目に埋め込むと path・url の2つの欄になる。
type headlessLink struct {
	Path string `json:"path,omitempty"`
	URL  string `json:"url,omitempty"`
}

// headlessList は記事・固定ページの一覧（articles.json・pages.json）。
type headlessList[T any] struct {
	Schema int `json:"schema"`
	Items  []T `json:"items"`
}

// headlessImage はアイキャッチの <img> の属性（そのまま <img> に渡せる）。メディアライブラリの画像なら公開ページと同じ
// srcset・sizes・寸法（image.RenderResponsiveImg）、それ以外は src と alt だけ。
type headlessImage struct {
	Src    string `json:"src"`
	Srcset string `json:"srcset,omitempty"`
	Sizes  string `json:"sizes,omitempty"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	Alt    string `json:"alt"`
}

// headlessItem は記事・固定ページの一覧の項目の共通部分。
type headlessItem struct {
	Slug    string `json:"slug"`
	Lang    string `json:"lang"`
	Title   string `json:"title"`
	Excerpt string `json:"excerpt"`
	headlessLink
	Image       *headlessImage `json:"image,omitempty"`
	PublishedAt string         `json:"published_at"`
	UpdatedAt   string         `json:"updated_at"`
}

// headlessCategoryRef は記事のカテゴリ（記事の言語のカテゴリページへのリンク付き）。
type headlessCategoryRef struct {
	Name string `json:"name"`
	Slug string `json:"slug"`
	headlessLink
}

// headlessArticleItem は articles.json の1項目。
type headlessArticleItem struct {
	headlessItem
	Category *headlessCategoryRef `json:"category,omitempty"`
}

// headlessPageItem は pages.json の1項目。ParentSlug は公開中の親ページのスラッグ（親が無い・読者に見えないなら出さない）、
// SortOrder は同じ親の中の並び順（一覧は article.PageOrder の順）。
type headlessPageItem struct {
	headlessItem
	ParentSlug string `json:"parent_slug,omitempty"`
	SortOrder  int    `json:"sort_order"`
}

// headlessNeeds は本文の表示に要るもの（数式は KaTeX、図は Mermaid）。
type headlessNeeds struct {
	Math    bool `json:"math"`
	Mermaid bool `json:"mermaid"`
}

// headlessAttachment は記事・固定ページの添付資料。
type headlessAttachment struct {
	Filename string `json:"filename"`
	MimeType string `json:"mime_type"`
	Size     int64  `json:"size"`
	headlessLink
}

// headlessTranslation はほかの言語の公開中の翻訳。
type headlessTranslation struct {
	Lang  string `json:"lang"`
	Slug  string `json:"slug"`
	Title string `json:"title"`
	headlessLink
}

// headlessSEO は公開ページの <head> に出すものと同じ meta description と og:image。
type headlessSEO struct {
	Description string       `json:"description"`
	Image       headlessLink `json:"image"`
}

// headlessBody は記事・固定ページ1件のファイルの、一覧の項目に加える本文まわり。
type headlessBody struct {
	HTML         string                `json:"html"`
	Headings     []markdown.Heading    `json:"headings"`
	Needs        headlessNeeds         `json:"needs"`
	Attachments  []headlessAttachment  `json:"attachments"`
	Translations []headlessTranslation `json:"translations"`
	SEO          headlessSEO           `json:"seo"`
}

// headlessAuthor は記事の著者（公開ページに著者名を出すときだけ。authorShown）。
type headlessAuthor struct {
	Name string `json:"name"`
}

// headlessScholarly は論文・学会発表の記事の書誌情報。
type headlessScholarly struct {
	DOI            string   `json:"doi,omitempty"`
	DOIURL         string   `json:"doi_url,omitempty"`
	JournalName    string   `json:"journal_name,omitempty"`
	ConferenceName string   `json:"conference_name,omitempty"`
	CoAuthors      []string `json:"co_authors,omitempty"`
}

// headlessArticle は /api-data/articles/<slug>.json。
type headlessArticle struct {
	Schema int `json:"schema"`
	headlessArticleItem
	Author    *headlessAuthor    `json:"author,omitempty"`
	Scholarly *headlessScholarly `json:"scholarly,omitempty"`
	headlessBody
}

// headlessPage は /api-data/pages/<slug>.json。
type headlessPage struct {
	Schema int `json:"schema"`
	headlessPageItem
	headlessBody
}

// headlessSite は /api-data/site.json。
type headlessSite struct {
	Schema     int                `json:"schema"`
	Site       headlessSiteInfo   `json:"site"`
	Languages  []headlessLanguage `json:"languages"`
	Menu       []headlessMenuItem `json:"menu"`
	FooterMenu []headlessMenuItem `json:"footer_menu"`
	Front      headlessFront      `json:"front"`
	Categories []headlessCategory `json:"categories"`
	// UpdatedAt は公開中の記事・固定ページのうち、最後に更新・公開されたものの日時（無ければ出さない）。
	UpdatedAt string `json:"updated_at,omitempty"`
}

// headlessSiteInfo はサイトの基本情報。Image はトップ・一覧の og:image と同じサイト全体の OGP 画像。
type headlessSiteInfo struct {
	Name        string       `json:"name"`
	Description string       `json:"description"`
	BaseURL     string       `json:"base_url,omitempty"`
	Copyright   string       `json:"copyright,omitempty"`
	Image       headlessLink `json:"image"`
}

// headlessLanguage は公開している言語と、その言語のサイト名・サイトの説明・トップ。Image はその言語のトップ・一覧の
// og:image と同じサイト全体の OGP 画像。
type headlessLanguage struct {
	Lang        string       `json:"lang"`
	Name        string       `json:"name"`
	Description string       `json:"description,omitempty"`
	Image       headlessLink `json:"image"`
	headlessLink
}

// headlessMenuItem はメニュー・フッターのサイトマップの項目。公開ページと同じく言語ごとに解決した表示名とリンク
// （publicNav）で、最上位の項目に lang を付ける。リンクの無い項目は子項目をまとめる見出し。
type headlessMenuItem struct {
	Lang  string `json:"lang,omitempty"`
	Label string `json:"label"`
	headlessLink
	Children []headlessMenuItem `json:"children,omitempty"`
}

// headlessFront はトップの構成。Pages は言語ごとにトップに出している固定ページ、Sections は保存したトップのセクション
// （カードは公開中のページだけ）。
type headlessFront struct {
	Pages    []headlessFrontPage    `json:"pages"`
	Sections []headlessFrontSection `json:"sections"`
}

type headlessFrontSection struct {
	FrontSection
	LinkURLEn      string `json:"link_url_en,omitempty"`
	SecondaryURLEn string `json:"secondary_url_en,omitempty"`
}

// headlessFrontPage はトップ（/ か /en/）に出している固定ページ。
type headlessFrontPage struct {
	Lang string `json:"lang"`
	Slug string `json:"slug"`
}

// headlessCategory はその言語の公開記事があるカテゴリ（公開ページのナビゲーション・静的な書き出しのカテゴリページと同じ）。
type headlessCategory struct {
	Lang        string `json:"lang"`
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	Description string `json:"description,omitempty"`
	headlessLink
}

// headlessScope は1つの応答で使う、出す言語・トップのページ・絶対 URL の起点。
type headlessScope struct {
	// base は公開サイト URL（静的な書き出しの上書きか設定。未設定なら空で、url を出さない）。要求の Host からは
	// 組み立てない（出力を内容だけで決め、偽の Host に左右させない）。
	base string
	// langs は出す言語（日本語と、多言語対応が ON なら英語）。公開サイトと静的な書き出しが配信する言語と同じ。
	langs  []string
	fronts frontSlugs
}

// headlessScope は今の要求（静的な書き出しなら書き出し）の headlessScope を返す。
func (s *Server) headlessScope(ctx context.Context) (headlessScope, error) {
	fronts, err := s.frontPageSlugs(ctx)
	if err != nil {
		return headlessScope{}, err
	}
	sc := headlessScope{base: s.getBaseURL(), langs: []string{"ja"}, fronts: fronts}
	if b, ok := ctx.Value(exportBaseURLKey{}).(string); ok && b != "" {
		sc.base = b
	}
	if s.isMultilingualEnabled() {
		sc.langs = append(sc.langs, "en")
	}
	return sc, nil
}

// link は公開 URL u（サイト内のパスか http(s) の外部 URL）を headlessLink にする。それ以外（空・javascript: など）は空。
func (sc headlessScope) link(u string) headlessLink {
	if isLocalPath(u) {
		l := headlessLink{Path: u}
		if sc.base != "" {
			l.URL = sc.base + u
		}
		return l
	}
	return headlessLink{URL: safeURL(u)}
}

// langCondition は出す言語の記事・固定ページに絞る WHERE 条件（articles の別名は a）。公開ページ（publishedBySlugAndLang）と
// 静的な書き出し（exportLangPages）が言語ごとに使う pageNavLangCondition をまとめたもの。
func (sc headlessScope) langCondition() string {
	conds := make([]string, len(sc.langs))
	for i, lang := range sc.langs {
		conds[i] = pageNavLangCondition(lang)
	}
	return "(" + strings.Join(conds, " OR ") + ")"
}

// path は種類 kind・スラッグ slug・言語 lang の記事・固定ページの公開 URL のパス。トップに出しているページは / か /en/。
func (sc headlessScope) path(kind article.Kind, slug, lang string) string {
	return publicURLPath(kind, slug, sc.fronts.forLang(lang), lang)
}

// isFront は a がその言語のトップに出している固定ページか返す。
func (sc headlessScope) isFront(a publicArticle) bool {
	return a.Kind == article.KindPage && a.Slug != "" && a.Slug == sc.fronts.forLang(a.Lang)
}

// headlessTime は日時を UTC の RFC 3339 にする。ゼロなら空。
func headlessTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// headlessRoute は /api-data/* のハンドラー h を、ほかのサイトのブラウザが送る事前確認（CORS のプリフライト。OPTIONS）に
// 本文なしの 204 で応える形にする。CORS・検索除外のヘッダーは HeadlessDataHeadersMiddleware が付ける。
func headlessRoute(h echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if c.Request().Method == http.MethodOptions {
			return c.NoContent(http.StatusNoContent)
		}
		return h(c)
	}
}

// writeHeadlessJSON は v を JSON（headlessContentType）で返す。本文の HTML を読みやすく小さく保つため <>& を
// エスケープしない（application/json と nosniff で配信するため、ページとして解釈されない）。
func writeHeadlessJSON(c echo.Context, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	return c.Blob(http.StatusOK, headlessContentType, buf.Bytes())
}

// headlessItemPath は記事・固定ページ1件のファイルのパス（kind は articles か pages）。
func headlessItemPath(kind, slug string) string {
	return headlessDataPrefix + "/" + kind + "/" + url.PathEscape(slug) + ".json"
}

// headlessSlugParam は /api-data/<kind>/<slug>.json の <slug> を返す。
func headlessSlugParam(c echo.Context) (string, bool) {
	slug, ok := strings.CutSuffix(pathParam(c, "file"), ".json")
	return slug, ok && slug != "" && !strings.Contains(slug, "/")
}

// handleHeadlessSite は /api-data/site.json を返す。
func (s *Server) handleHeadlessSite(c echo.Context) error {
	ctx := c.Request().Context()
	sc, err := s.headlessScope(ctx)
	if err != nil {
		return err
	}
	site, err := s.headlessSiteData(ctx, sc)
	if err != nil {
		return err
	}
	return writeHeadlessJSON(c, site)
}

// handleHeadlessArticles は /api-data/articles.json を返す。
func (s *Server) handleHeadlessArticles(c echo.Context) error {
	ctx := c.Request().Context()
	sc, err := s.headlessScope(ctx)
	if err != nil {
		return err
	}
	rows, err := s.headlessArticles(ctx, sc)
	if err != nil {
		return err
	}
	items := make([]headlessArticleItem, 0, len(rows))
	for _, a := range rows {
		items = append(items, s.headlessArticleItemOf(sc, a))
	}
	return writeHeadlessJSON(c, headlessList[headlessArticleItem]{Schema: headlessSchema, Items: items})
}

// handleHeadlessPages は /api-data/pages.json を返す。
func (s *Server) handleHeadlessPages(c echo.Context) error {
	ctx := c.Request().Context()
	sc, err := s.headlessScope(ctx)
	if err != nil {
		return err
	}
	rows, err := s.headlessPages(ctx, sc)
	if err != nil {
		return err
	}
	slugByID := make(map[string]string, len(rows))
	for _, a := range rows {
		slugByID[a.ID] = a.Slug
	}
	items := make([]headlessPageItem, 0, len(rows))
	for _, a := range rows {
		parent := ""
		if a.ParentID != a.ID {
			parent = slugByID[a.ParentID]
		}
		items = append(items, s.headlessPageItemOf(sc, a, parent))
	}
	return writeHeadlessJSON(c, headlessList[headlessPageItem]{Schema: headlessSchema, Items: items})
}

// handleHeadlessArticle は /api-data/articles/<slug>.json を返す。読者に見えない記事・固定ページのスラッグは 404。
func (s *Server) handleHeadlessArticle(c echo.Context) error {
	ctx := c.Request().Context()
	slug, ok := headlessSlugParam(c)
	if !ok {
		return echo.ErrNotFound
	}
	sc, err := s.headlessScope(ctx)
	if err != nil {
		return err
	}
	a, err := s.headlessContentBySlug(ctx, sc, article.KindPost, slug)
	if err != nil {
		return err
	}
	out, err := s.headlessDetail(ctx, sc, a)
	if err != nil {
		return err
	}
	return writeHeadlessJSON(c, out)
}

// handleHeadlessPage は /api-data/pages/<slug>.json を返す。読者に見えない固定ページ・記事のスラッグは 404。
func (s *Server) handleHeadlessPage(c echo.Context) error {
	ctx := c.Request().Context()
	slug, ok := headlessSlugParam(c)
	if !ok {
		return echo.ErrNotFound
	}
	sc, err := s.headlessScope(ctx)
	if err != nil {
		return err
	}
	a, err := s.headlessContentBySlug(ctx, sc, article.KindPage, slug)
	if err != nil {
		return err
	}
	out, err := s.headlessDetail(ctx, sc, a)
	if err != nil {
		return err
	}
	return writeHeadlessJSON(c, out)
}

// headlessDetail は記事・固定ページ a の1件のファイル（記事は headlessArticle、固定ページは headlessPage）の中身を作る。
// /api-data/articles/<slug>.json・/api-data/pages/<slug>.json と、「確認に使うページ」に渡す下書きの JSON
// （handleDesignPreviewJSON）が同じこの関数で作り、形と決まり（著者名・論文の情報・本文まわり）を1か所にする。
func (s *Server) headlessDetail(ctx context.Context, sc headlessScope, a publicArticle) (any, error) {
	body, err := s.headlessBodyOf(ctx, sc, a)
	if err != nil {
		return nil, err
	}
	if a.Kind == article.KindPage {
		parent, err := s.headlessParentSlug(ctx, sc, a)
		if err != nil {
			return nil, err
		}
		return headlessPage{Schema: headlessSchema, headlessPageItem: s.headlessPageItemOf(sc, a, parent), headlessBody: body}, nil
	}
	out := headlessArticle{Schema: headlessSchema, headlessArticleItem: s.headlessArticleItemOf(sc, a), headlessBody: body}
	if a.AuthorName != "" && authorShown(s.getShowAuthor(), a.IsScholarly()) {
		out.Author = &headlessAuthor{Name: a.AuthorName}
	}
	if a.IsScholarly() {
		out.Scholarly = &headlessScholarly{DOI: a.DOI, DOIURL: a.DOIURL(), JournalName: a.JournalName,
			ConferenceName: a.ConferenceName, CoAuthors: a.CoAuthorList()}
	}
	return out, nil
}

// headlessArticles は出す記事（kind = post）を新しい順に返す（公開ページの一覧と同じ順）。
func (s *Server) headlessArticles(ctx context.Context, sc headlessScope) ([]publicArticle, error) {
	return s.headlessContents(ctx, sc, article.KindPost, `julianday(a.published_at) DESC, a.id`)
}

// headlessPages は出す固定ページを並び順（article.PageOrder）に返す。
func (s *Server) headlessPages(ctx context.Context, sc headlessScope) ([]publicArticle, error) {
	return s.headlessContents(ctx, sc, article.KindPage, article.PageOrder)
}

// headlessContents は種類 kind の、読者に見える出す言語の記事・固定ページを order の順に返す。
func (s *Server) headlessContents(ctx context.Context, sc headlessScope, kind article.Kind, order string) ([]publicArticle, error) {
	rows := []publicArticle{}
	err := s.db.SelectContext(ctx, &rows, `SELECT `+publicArticleColumns+publicArticleFrom+`WHERE a.kind = ? AND `+
		publishedCondition+` AND `+sc.langCondition()+` ORDER BY `+order, kind, article.StatusPublished, s.nowFor(ctx))
	return rows, err
}

// headlessContentBySlug はスラッグ slug の、読者に見える出す言語の種類 kind の記事・固定ページを返す。無ければ 404。
func (s *Server) headlessContentBySlug(ctx context.Context, sc headlessScope, kind article.Kind, slug string) (publicArticle, error) {
	var a publicArticle
	err := s.db.GetContext(ctx, &a, `SELECT `+publicArticleColumns+publicArticleFrom+`WHERE a.slug = ? AND a.kind = ? AND `+
		publishedCondition+` AND `+sc.langCondition(), slug, kind, article.StatusPublished, s.nowFor(ctx))
	if errors.Is(err, sql.ErrNoRows) {
		return a, echo.ErrNotFound
	}
	return a, err
}

// headlessParentSlug は固定ページ a の親ページが pages.json に載る（読者に見える出す言語の）固定ページならそのスラッグを、
// そうでなければ空を返す（下書きの親のスラッグを漏らさない。一覧の parent_slug と同じ決まり）。
func (s *Server) headlessParentSlug(ctx context.Context, sc headlessScope, a publicArticle) (string, error) {
	if a.ParentID == "" || a.ParentID == a.ID {
		return "", nil
	}
	var slug string
	err := s.db.GetContext(ctx, &slug, `SELECT a.slug FROM articles a WHERE a.id = ? AND a.kind = ? AND `+
		publishedCondition+` AND `+sc.langCondition(), a.ParentID, article.KindPage, article.StatusPublished, s.nowFor(ctx))
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return slug, err
}

// headlessItemOf は記事・固定ページ a の一覧の項目の共通部分を作る。
func (s *Server) headlessItemOf(sc headlessScope, a publicArticle) headlessItem {
	return headlessItem{
		Slug:         a.Slug,
		Lang:         a.Lang,
		Title:        a.Title,
		Excerpt:      a.Excerpt,
		headlessLink: sc.link(sc.path(a.Kind, a.Slug, a.Lang)),
		Image:        s.headlessImageOf(a.FeaturedImage, a.Title),
		PublishedAt:  headlessTime(a.PublishedAt),
		UpdatedAt:    headlessTime(a.UpdatedAt),
	}
}

// headlessArticleItemOf は記事 a の articles.json の項目を作る。
func (s *Server) headlessArticleItemOf(sc headlessScope, a publicArticle) headlessArticleItem {
	it := headlessArticleItem{headlessItem: s.headlessItemOf(sc, a)}
	if a.CategorySlug != "" {
		it.Category = &headlessCategoryRef{Name: a.CategoryName(), Slug: a.CategorySlug, headlessLink: sc.link(a.CategoryURL())}
	}
	return it
}

// headlessPageItemOf は固定ページ a の pages.json の項目を作る。parent は公開中の親ページのスラッグ（headlessParentSlug）。
func (s *Server) headlessPageItemOf(sc headlessScope, a publicArticle, parent string) headlessPageItem {
	return headlessPageItem{headlessItem: s.headlessItemOf(sc, a), ParentSlug: parent, SortOrder: a.SortOrder}
}

// headlessBodyOf は記事・固定ページ a の本文まわりを、公開ページと同じ関数で作る。本文の :::gallery は、続きの API
// （同じサイトの中だけで使う）に頼らず、静的な書き出しと同じく写真をすべて出す形で描く（ライブと書き出しを同じにし、
// ほかのサイトからもそのまま表示できるようにする）。並び順 random のギャラリーは記事とタグから決めた種で並べる
// （headlessGalleryResolver）。添付資料のリンク（本文・資料欄）は、ライブ・静的のどちらでも開ける /attachments/<保存ファイル名>
// にする（staticAttachmentLinks）。トップに出しているページの description・og:image はトップと同じ。
func (s *Server) headlessBodyOf(ctx context.Context, sc headlessScope, a publicArticle) (headlessBody, error) {
	gallery := s.galleryRenderOptions(nil)
	gallery.MoreURL = ""
	gallery.Resolver = headlessGalleryResolver(gallery.Resolver, headlessGalleryKey(a))
	body, err := s.renderContentBody(ctx, a, gallery)
	if err != nil {
		return headlessBody{}, err
	}
	html := string(body.HTML)
	ids := attachmentDownloadIDs(html)
	for _, at := range body.Attachments {
		ids = append(ids, at.ID)
	}
	links, err := s.staticAttachmentLinks(ctx, ids, s.nowFor(ctx))
	if err != nil {
		return headlessBody{}, err
	}
	html = links.rewriteLinks(html)
	front := sc.isFront(a)
	desc := articleDescription(a, html)
	if front {
		desc = s.siteDescriptionFor(a.Lang)
	}
	ogImage, _ := s.contentOGImage(a, "", front)
	out := headlessBody{
		HTML:         html,
		Headings:     body.Headings,
		Needs:        headlessNeeds{Math: body.HasMath, Mermaid: body.HasMermaid},
		Attachments:  make([]headlessAttachment, 0, len(body.Attachments)),
		Translations: []headlessTranslation{},
		SEO:          headlessSEO{Description: desc, Image: sc.link(ogImage)},
	}
	if out.Headings == nil {
		out.Headings = []markdown.Heading{}
	}
	for _, at := range body.Attachments {
		out.Attachments = append(out.Attachments, headlessAttachment{Filename: at.Filename, MimeType: at.MimeType,
			Size: at.FileSize, headlessLink: sc.link(links.rewriteLinks(at.URL()))})
	}
	trans, _, err := s.buildTranslationsAndHreflangs(ctx, "", a)
	if err != nil {
		return headlessBody{}, err
	}
	for _, t := range trans {
		if !t.Available || t.Lang == a.Lang || !slices.Contains(sc.langs, t.Lang) {
			continue
		}
		out.Translations = append(out.Translations, headlessTranslation{Lang: t.Lang, Slug: t.Slug, Title: t.Title,
			headlessLink: sc.link(sc.path(a.Kind, t.Slug, t.Lang))})
	}
	return out, nil
}

// headlessGalleryKey は記事・固定ページ a のギャラリーの並びを決める名前（保存済みなら ID、まだ保存していない下書きの写しは
// 種類・言語・スラッグ）。下書きの JSON も、保存済みの記事なら公開データと同じ並びになる。
func headlessGalleryKey(a publicArticle) string {
	if a.ID != "" {
		return a.ID
	}
	return string(a.Kind) + "/" + a.Lang + "/" + a.Slug
}

// headlessGalleryResolver は並び順 random のタグのギャラリーを、記事・固定ページの名前 key とタグから決めた種
// （headlessGallerySeed）で並べる resolver にする。種の無い random（RANDOM()）のままでは、取得のたびに本文と ETag が変わり、
// ライブの応答と静的な書き出しも一致しない。写真が増減しなければ並びは変わらない。
func headlessGalleryResolver(next markdown.GalleryPageResolver, key string) markdown.GalleryPageResolver {
	if next == nil {
		return nil
	}
	return func(q markdown.GalleryQuery) (markdown.GalleryPage, error) {
		if q.Sort == "random" && q.Seed == 0 {
			q.Seed = headlessGallerySeed(key, q.Tag)
		}
		return next(q)
	}
}

// headlessGallerySeed は key とタグ tag から決まる並び順 random の種。1 以上 2^30 以下で、markdown.ValidGallerySeed を満たす。
func headlessGallerySeed(key, tag string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(tag))
	return int64(h.Sum64()>>34) + 1
}

// headlessImageOf はアイキャッチ src の headlessImage を返す。アイキャッチが無い（使えない URL を含む）なら nil。
// メディアライブラリの画像は、公開ページの <img>（responsiveImage）と同じ image.RenderResponsiveImg の属性を読み取って使う
// （srcset・寸法の決まりを二重に持たない）。
func (s *Server) headlessImageOf(src, alt string) *headlessImage {
	if src == "" {
		return nil
	}
	if img, ok := s.uploadedImage(src); ok {
		if im, ok := imgAttributes(image.RenderResponsiveImg(img, alt, "")); ok {
			return im
		}
	}
	if u := safeURL(src); u != "" {
		return &headlessImage{Src: u, Alt: alt}
	}
	return nil
}

// imgAttributes は <img> の開始タグ tag の属性を headlessImage にする。<img> でない・src が無いなら ok=false。
func imgAttributes(tag string) (*headlessImage, bool) {
	z := html.NewTokenizer(strings.NewReader(tag))
	if tt := z.Next(); tt != html.StartTagToken && tt != html.SelfClosingTagToken {
		return nil, false
	}
	tok := z.Token()
	if tok.Data != "img" {
		return nil, false
	}
	im := &headlessImage{}
	for _, attr := range tok.Attr {
		switch attr.Key {
		case "src":
			im.Src = attr.Val
		case "srcset":
			im.Srcset = attr.Val
		case "sizes":
			im.Sizes = attr.Val
		case "width":
			im.Width, _ = strconv.Atoi(attr.Val)
		case "height":
			im.Height, _ = strconv.Atoi(attr.Val)
		case "alt":
			im.Alt = attr.Val
		}
	}
	return im, im.Src != ""
}

// headlessSiteData は /api-data/site.json の中身を作る。メニュー・フッターのサイトマップは公開ページと同じ publicNav で、
// カテゴリは静的エクスポートが書き出すカテゴリページと同じ categoryPagesByLang で、言語ごとに解決する。
func (s *Server) headlessSiteData(ctx context.Context, sc headlessScope) (headlessSite, error) {
	st := s.loadSiteStructure(ctx)
	name, desc := s.getSiteInfo()
	site := headlessSite{
		Schema: headlessSchema,
		Site: headlessSiteInfo{Name: name, Description: desc, BaseURL: sc.base, Copyright: s.getCopyright(),
			Image: sc.link(s.siteOGImageURL(""))},
		Languages:  []headlessLanguage{},
		Menu:       []headlessMenuItem{},
		FooterMenu: []headlessMenuItem{},
		Front:      headlessFront{Pages: []headlessFrontPage{}, Sections: []headlessFrontSection{}},
		Categories: []headlessCategory{},
	}
	// トップのページとカードは、pages.json に載る固定ページ（読者に見える出す言語のもの）だけを指す。
	pages, err := s.headlessPages(ctx, sc)
	if err != nil {
		return site, err
	}
	pageLang := make(map[string]string, len(pages))
	for _, p := range pages {
		pageLang[p.Slug] = p.Lang
	}
	for _, lang := range sc.langs {
		site.Languages = append(site.Languages, headlessLanguage{Lang: lang, Name: s.siteNameFor(lang),
			Description: s.siteDescriptionFor(lang), Image: sc.link(s.siteOGImageURLFor("", lang)),
			headlessLink: sc.link(langPathPrefix(lang) + "/")})
		menu, footer, err := s.publicNav(ctx, st, "", lang)
		if err != nil {
			return site, err
		}
		site.Menu = append(site.Menu, sc.menu(lang, menu)...)
		site.FooterMenu = append(site.FooterMenu, sc.menu(lang, footer)...)
		cats, err := s.categoryPagesByLang(ctx, lang)
		if err != nil {
			return site, err
		}
		for _, cat := range cats {
			site.Categories = append(site.Categories, headlessCategory{Lang: lang, Name: cat.Name, Slug: cat.Slug,
				Description: cat.Description, headlessLink: sc.link(cat.Path(lang))})
		}
		if slug := sc.fronts.forLang(lang); slug != "" && pageLang[slug] == lang {
			site.Front.Pages = append(site.Front.Pages, headlessFrontPage{Lang: lang, Slug: slug})
		}
	}
	hasEnglish := slices.Contains(sc.langs, "en")
	var refs structureRefs
	if hasEnglish {
		refs, err = s.resolveStructureRefs(ctx, SiteStructure{FrontSections: st.FrontSections}, true)
		if err != nil {
			return site, err
		}
	}
	for _, section := range st.FrontSections {
		if section.Type == FrontSectionCards {
			var cards []string
			for _, slug := range section.Pages {
				if _, ok := pageLang[slug]; ok && !slices.Contains(cards, slug) && len(cards) < maxFrontCards {
					cards = append(cards, slug)
				}
			}
			section.Pages = cards
		}
		frontSection := headlessFrontSection{FrontSection: section}
		// カテゴリの名前は言語で変わるため、表示側が照合できるようスラッグで出す（解決は公開ページと同じ）。
		if section.ArticleTag != "" {
			if _, frontSection.ArticleTag, err = s.articleTagCategory(section.ArticleTag); err != nil {
				return site, err
			}
		}
		if hasEnglish {
			frontSection.LinkURLEn = refs.englishContentURL(section.LinkURL, sc.fronts.EN)
			frontSection.SecondaryURLEn = refs.englishContentURL(section.SecondaryURL, sc.fronts.EN)
		} else {
			frontSection.TitleEn = ""
			frontSection.LinkLabelEn = ""
			frontSection.SecondaryLabelEn = ""
		}
		site.Front.Sections = append(site.Front.Sections, frontSection)
	}
	if site.UpdatedAt, err = s.headlessUpdatedAt(ctx, sc); err != nil {
		return site, err
	}
	return site, nil
}

// menu は言語 lang で解決した公開メニュー items（publicNav）を headlessMenuItem にする。
func (sc headlessScope) menu(lang string, items []publicMenuItem) []headlessMenuItem {
	out := make([]headlessMenuItem, 0, len(items))
	for _, it := range items {
		m := headlessMenuItem{Lang: lang, Label: it.Label, headlessLink: sc.link(it.URL)}
		for _, ch := range it.Children {
			m.Children = append(m.Children, headlessMenuItem{Label: ch.Label, headlessLink: sc.link(ch.URL)})
		}
		out = append(out, m)
	}
	return out
}

// headlessUpdatedAt は出す記事・固定ページのうち、最後に更新・公開されたもの（予約投稿は公開日時を迎えたときに公開される
// ため、更新日時と公開日時の遅いほう）の日時を返す。無ければ空。
func (s *Server) headlessUpdatedAt(ctx context.Context, sc headlessScope) (string, error) {
	var row struct {
		UpdatedAt   time.Time `db:"updated_at"`
		PublishedAt time.Time `db:"published_at"`
	}
	err := s.db.GetContext(ctx, &row, `SELECT a.updated_at, a.published_at FROM articles a WHERE a.kind IN (?, ?) AND `+
		publishedCondition+` AND `+sc.langCondition()+` ORDER BY MAX(julianday(a.updated_at), julianday(a.published_at)) DESC LIMIT 1`,
		article.KindPost, article.KindPage, article.StatusPublished, s.nowFor(ctx))
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	latest := row.UpdatedAt
	if row.PublishedAt.After(latest) {
		latest = row.PublishedAt
	}
	return headlessTime(latest), nil
}
