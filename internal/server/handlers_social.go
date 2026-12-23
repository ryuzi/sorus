package server

import (
	"database/sql"
	"errors"
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/labstack/echo/v4"

	"sorus/internal/ai"
	"sorus/internal/article"
	"sorus/internal/markdown"
	"sorus/internal/social"
)

const (
	// OGImageURLPrefix は動的 OGP 画像を配信する URL パス（/og-image/<slug>.png）。
	OGImageURLPrefix = "/og-image/"
	// ogImageCacheControl は動的 OGP 画像の Cache-Control。og:image の URL（/og-image/<slug>.png）は記事の題名や
	// 基本設定のデザイン・ファビコンを変えても同じため、ブラウザ・CDN に毎回 ETag で確かめさせ、変えたらすぐに
	// 新しい画像を返す。変わっていなければ画像を描かずに 304 を返すため、確かめる手間は小さい。
	ogImageCacheControl = "public, max-age=0, must-revalidate"
	// socialSummaryRunes は抜粋の無い記事で、本文の先頭から告知文の要約に使う文字数。
	socialSummaryRunes = 300
)

// siteOGImageSlug は動的 OGP 画像の URL（/og-image/<slug>.png）のうち、サイト全体の OGP 画像に使う名前。
// 同じスラッグの記事があっても、サイト全体の OGP 画像を返す（記事にはアイキャッチを設定すれば使われる）。
const siteOGImageSlug = "site"

// siteOGImagePath はサイト全体の自動生成の OGP 画像のパス（/og-image/site.png）。
var siteOGImagePath = ogImagePath(siteOGImageSlug)

// ogImagePath は記事 slug の動的 OGP 画像のパス。
func ogImagePath(slug string) string { return OGImageURLPrefix + url.PathEscape(slug) + ".png" }

// siteOGImageURL はサイト全体の OGP 画像（base からの絶対 URL）の日本語版を返す。
func (s *Server) siteOGImageURL(base string) string { return s.siteOGImageURLFor(base, "ja") }

// siteOGImageURLFor は言語 lang のトップページ・記事の一覧・カテゴリ・検索のページの og:image（base からの絶対 URL）を
// 返す。基本設定で SNS 共有用の画像（site_og_image）を設定していればそれを、無ければサイト名と説明を描いた自動生成の
// 画像（日本語は /og-image/site.png、英語は /en/og-image/site.png）を使う。
func (s *Server) siteOGImageURLFor(base, lang string) string {
	if custom := s.getSetting(settingSiteOGImage, ""); custom != "" {
		return absoluteURL(base, custom)
	}
	return base + langPathPrefix(s.shareLang(lang)) + siteOGImagePath
}

// shareLang は言語 lang のページ・記事の共有（共有画像と SNS の告知文）に使う言語を返す。多言語対応が OFF なら、
// 英語の記事があっても日本語。
func (s *Server) shareLang(lang string) string {
	if lang == "en" && s.isMultilingualEnabled() {
		return "en"
	}
	return "ja"
}

// handleEnglishSiteOGImage は英語のサイト名と説明（空なら日本語）を描いたサイト全体の OGP 画像を返す。
func (s *Server) handleEnglishSiteOGImage(c echo.Context) error {
	return s.serveOGImage(c, s.siteOGCard(s.ogImageDesign(), "en"))
}

// handleOGImage は公開中の記事のタイトル・カテゴリ・サイト名を描いた 1200×630 の PNG を返す。
// サイト名は記事の言語のもの。固定ページはカテゴリと日付を持たないため、タイトルとサイト名だけを描く。/og-image/site.png は記事ではなく、
// サイト名とサイトの説明を描いたサイト全体の OGP 画像（social.SiteCard）を返す。site.png は ?design=（clean・
// editorial・rich）で、保存済みのデザインの代わりにそのデザインで描く（基本設定の画面の見本）。どの画像も基本設定の
// デザイン（og_image_design）とファビコンで描く。
// 描いた画像は内容ごとにメモリにキャッシュし（social.Generator）、ETag で条件付き GET に 304 を返す。
func (s *Server) handleOGImage(c echo.Context) error {
	slug, ok := strings.CutSuffix(pathParam(c, "file"), ".png")
	if !ok || slug == "" {
		return echo.ErrNotFound
	}
	design := s.ogImageDesign()
	if slug == siteOGImageSlug {
		// 基本設定の画面は ?design= で、保存前のデザインの見本を表示する。
		if q := c.QueryParam("design"); social.IsDesign(q) {
			design = q
		}
		return s.serveOGImage(c, s.siteOGCard(design, "ja"))
	}
	var row struct {
		Title       string       `db:"title"`
		Category    string       `db:"category_name"`
		CategoryEn  string       `db:"category_name_en"`
		PublishedAt time.Time    `db:"published_at"`
		Kind        article.Kind `db:"kind"`
		Lang        string       `db:"lang"`
	}
	err := s.db.Get(&row, `SELECT a.title, COALESCE(c.name, '') AS category_name, COALESCE(c.name_en, '') AS category_name_en,
			a.published_at, a.kind, COALESCE(NULLIF(a.lang, ''), 'ja') AS lang
		FROM articles a LEFT JOIN categories c ON c.id = a.category_id
		WHERE a.slug = ? AND `+publishedCondition, slug, article.StatusPublished, s.nowFor(c.Request().Context()))
	if errors.Is(err, sql.ErrNoRows) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	card := social.Card{
		Title:    row.Title,
		Category: localized(row.Lang, row.Category, row.CategoryEn),
		SiteName: s.siteNameFor(s.shareLang(row.Lang)),
		Footer:   row.PublishedAt.In(jst).Format("2006.01.02"),
	}
	// 配色は日本語の名前で決め、同じカテゴリの日本語版と英語版を同じ色にする。
	if card.Category != row.Category {
		card.ColorKey = row.Category
	}
	if row.Kind == article.KindPage {
		card.Category, card.ColorKey, card.Footer = "", "", ""
	}
	return s.serveOGImage(c, s.ogCard(card, design))
}

// serveOGImage は card を描いた PNG を返す。条件付き GET（If-None-Match）は画像を描かずに ETag だけで 304 を返す。
func (s *Server) serveOGImage(c echo.Context, card social.Card) error {
	h := c.Response().Header()
	h.Set("Cache-Control", ogImageCacheControl)
	// 再検証（If-None-Match）は画像を描かずに ETag だけで応じる。
	if etag := social.ETag(card); etagMatches(c.Request().Header.Get("If-None-Match"), etag) {
		h.Set("ETag", etag)
		return c.NoContent(http.StatusNotModified)
	}
	png, etag, err := s.ogp.PNG(card)
	if err != nil {
		return err
	}
	h.Set("ETag", etag)
	return c.Blob(http.StatusOK, "image/png", png)
}

// etagMatches は If-None-Match（カンマ区切り・弱い ETag・* を含む）が etag に一致するかを返す。
func etagMatches(header, etag string) bool {
	for _, v := range strings.Split(header, ",") {
		v = strings.TrimPrefix(strings.TrimSpace(v), "W/")
		if v == "*" || v == etag {
			return true
		}
	}
	return false
}

// socialPostResponse は POST /admin/ai/social-post の JSON レスポンス。
type socialPostResponse struct {
	// Configured が false なら AI が未設定で、テンプレートで作った告知文と、AI の設定方法の案内（Guide）を返す。
	Configured bool   `json:"configured"`
	Provider   string `json:"provider,omitempty"`
	Guide      string `json:"guide,omitempty"`
	// Source は告知文の作り方（"ai" または "template"）。
	Source string `json:"source"`
	social.Posts
	// XLengths は X の各投稿の文字数（全角を2と数える重み付き）、XLimit はその上限。
	XLengths []int `json:"x_lengths"`
	XLimit   int   `json:"x_limit"`
	// URL は公開 URL が確定した記事だけに付ける。外部表示では公開後も URL を補わない。
	URL          string `json:"url,omitempty"`
	ExternalSite bool   `json:"external_site,omitempty"`
	// OGImage は管理画面で表示する OGP プレビューの同一オリジンのパス。未公開の記事なら空。
	OGImage string `json:"og_image,omitempty"`
}

// socialArticle は告知文の材料にする記事。
type socialArticle struct {
	Title         string         `db:"title"`
	Slug          string         `db:"slug"`
	Excerpt       string         `db:"excerpt"`
	Markdown      string         `db:"content_markdown"`
	Status        article.Status `db:"status"`
	PublishedAt   *time.Time     `db:"published_at"`
	FeaturedImage string         `db:"featured_image_url"`
	Category      string         `db:"category_name"`
	CategoryEn    string         `db:"category_name_en"`
	Kind          article.Kind   `db:"kind"`
	Lang          string         `db:"lang"`
}

// handleSocialPost は記事から X の告知スレッド・Instagram のリード文・LINE の配信文を作る。
// フォームの article_id（保存済みの記事）があれば記事の URL・カテゴリを使い、title・text・excerpt が
// 送られていればエディタで編集中の内容を優先する。サイト名・カテゴリ名・定型文・AI への指示は記事の言語（lang。
// 保存前の記事はエディタが送る）のもの。AI が未設定ならテンプレートで作った告知文を返す。
func (s *Server) handleSocialPost(c echo.Context) error {
	title := strings.TrimSpace(c.FormValue("title"))
	text := normalizeNewlines(c.FormValue("text"))
	excerpt := strings.TrimSpace(c.FormValue("excerpt"))
	var in social.PostInput
	lang := c.FormValue("lang")
	var category, categoryEn string
	res := socialPostResponse{XLimit: social.XMaxLength, ExternalSite: s.externalArticleSite()}

	if id := strings.TrimSpace(c.FormValue("article_id")); id != "" {
		var a socialArticle
		err := s.db.Get(&a, `SELECT a.title, a.slug, a.excerpt, a.content_markdown, a.status, a.published_at,
				a.featured_image_url, COALESCE(c.name, '') AS category_name, COALESCE(c.name_en, '') AS category_name_en,
				a.kind, COALESCE(NULLIF(a.lang, ''), 'ja') AS lang
			FROM articles a LEFT JOIN categories c ON c.id = a.category_id WHERE a.id = ?`, id)
		if errors.Is(err, sql.ErrNoRows) {
			return echo.ErrNotFound
		}
		if err != nil {
			return err
		}
		// 執筆チーム内では非公開の記事を共有するため、誰の記事でも告知文を作れる（読者に見えるまで URL は付けない）。
		visible := article.IsVisible(&article.Article{Status: a.Status, PublishedAt: a.PublishedAt}, s.now())
		if title == "" {
			title = a.Title
		}
		if text == "" {
			text = a.Markdown
		}
		if _, sent := c.Request().Form["excerpt"]; !sent {
			excerpt = a.Excerpt
		}
		// ページはカテゴリを公開サイトに出さないため、告知文にも書かない。
		if a.Kind != article.KindPage {
			category, categoryEn = a.Category, a.CategoryEn
		}
		if lang == "" {
			lang = a.Lang
		}
		// 告知文の URL は、読者が開ける公開中の記事のときだけ付ける。
		if visible {
			if !res.ExternalSite {
				in.URL = s.baseURL(c) + articlePublicPath(a.Kind, a.Slug, a.Lang)
			}
			res.OGImage = ogImagePath(a.Slug)
			if strings.HasPrefix(a.FeaturedImage, UploadURLPrefix) {
				res.OGImage = a.FeaturedImage
			}
		}
	}
	if catID, err := strconv.ParseInt(c.FormValue("category_id"), 10, 64); err == nil {
		// エディタで選び直したカテゴリ（未保存）を優先する。
		var row struct {
			Name   string `db:"name"`
			NameEn string `db:"name_en"`
		}
		if err := s.db.Get(&row, `SELECT name, name_en FROM categories WHERE id = ?`, catID); err == nil {
			category, categoryEn = row.Name, row.NameEn
		}
	}
	in.Lang = s.shareLang(lang)
	in.SiteName, in.Category = s.siteNameFor(in.Lang), localized(in.Lang, category, categoryEn)
	if title == "" {
		return echo.NewHTTPError(http.StatusBadRequest, newLocalizedError("social_err_title_required"))
	}
	if utf8.RuneCountInString(text) > maxAITextRunes {
		// 告知文には記事の前半で足りる。長い記事も AI の上限に収まるよう切り詰める。
		text = string([]rune(text)[:maxAITextRunes])
	}
	in.Title = title
	in.Summary = excerpt
	if in.Summary == "" {
		in.Summary = markdownSummary(text, socialSummaryRunes, in.Lang)
	}
	res.URL = in.URL

	provider, err := s.providerForAIRequest(c, aiRequest{Kind: c.FormValue("provider")})
	if err != nil {
		return err
	}
	writer, ok := provider.(ai.SocialPostWriter)
	if ai.IsConfigured(provider) && ok {
		posts, err := writer.GenerateSocialPosts(c.Request().Context(), ai.SocialPostRequest{
			Lang: in.Lang, Title: in.Title, Category: in.Category, SiteName: in.SiteName, URL: in.URL, Text: text,
		})
		switch {
		case err == nil:
			res.Configured, res.Provider, res.Source = true, provider.Name(), "ai"
			res.Posts = social.Finalize(social.Posts{
				XThread: posts.XThread, Instagram: posts.Instagram, LINE: posts.LINE, Hashtags: posts.Hashtags,
			}, in)
		case errors.Is(err, ai.ErrNotConfigured):
		default:
			return s.aiErrorFor(c, provider, err)
		}
	}
	if res.Source == "" {
		res.Source = "template"
		res.Posts = social.TemplatePosts(in)
		if !ai.IsConfigured(provider) {
			res.Guide = aiSetupGuideFor(provider)
		} else {
			res.Configured, res.Provider = true, provider.Name()
		}
	}
	res.XLengths = make([]int, len(res.XThread))
	for i, post := range res.XThread {
		res.XLengths[i] = social.XLength(post)
	}
	return c.JSON(http.StatusOK, res)
}

// markdownSummary は Markdown の本文をプレーンテキストにして、先頭の max 文字（言語 lang の切り方: social.Cut）を返す。
func markdownSummary(md string, max int, lang string) string {
	if strings.TrimSpace(md) == "" {
		return ""
	}
	body := md
	if res, err := markdown.Render(md); err == nil {
		body = res.HTML
	}
	text := strings.Join(strings.Fields(html.UnescapeString(textPolicy.Sanitize(body))), " ")
	if utf8.RuneCountInString(text) > max {
		text = social.Cut(text, len(string([]rune(text)[:max])), lang) + "…"
	}
	return text
}
