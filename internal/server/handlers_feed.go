package server

import (
	"context"
	"encoding/xml"
	"net/http"
	"slices"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
)

const (
	// feedItems は RSS フィードに載せる最新記事の件数。
	feedItems = 20
	// sitemapMaxURLs はサイトマップ1ファイルに載せられる URL の上限（sitemaps.org の仕様）。
	sitemapMaxURLs = 50000
	// feedCacheControl はフィード・サイトマップ・robots.txt の Cache-Control。
	feedCacheControl = "public, max-age=300"
)

type rssFeed struct {
	XMLName   xml.Name   `xml:"rss"`
	Version   string     `xml:"version,attr"`
	AtomNS    string     `xml:"xmlns:atom,attr"`
	ContentNS string     `xml:"xmlns:content,attr"`
	DCNS      string     `xml:"xmlns:dc,attr"`
	Channel   rssChannel `xml:"channel"`
}

type rssChannel struct {
	Title         string    `xml:"title"`
	Link          string    `xml:"link"`
	Description   string    `xml:"description"`
	Language      string    `xml:"language"`
	LastBuildDate string    `xml:"lastBuildDate,omitempty"`
	AtomLink      atomLink  `xml:"atom:link"`
	Items         []rssItem `xml:"item"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
	Type string `xml:"type,attr"`
}

type rssItem struct {
	Title       string   `xml:"title"`
	Link        string   `xml:"link"`
	GUID        rssGUID  `xml:"guid"`
	PubDate     string   `xml:"pubDate"`
	Creator     string   `xml:"dc:creator,omitempty"`
	Category    string   `xml:"category,omitempty"`
	Description string   `xml:"description"`
	Content     cdataStr `xml:"content:encoded"`
}

type rssGUID struct {
	IsPermaLink string `xml:"isPermaLink,attr"`
	Value       string `xml:",chardata"`
}

// cdataStr は本文 HTML を CDATA セクションとして出力する。
type cdataStr struct {
	Value string `xml:",cdata"`
}

type sitemapURLSet struct {
	XMLName xml.Name     `xml:"urlset"`
	NS      string       `xml:"xmlns,attr"`
	XHTMLNS string       `xml:"xmlns:xhtml,attr,omitempty"`
	URLs    []sitemapURL `xml:"url"`
}

type sitemapLink struct {
	Rel      string `xml:"rel,attr"`
	Hreflang string `xml:"hreflang,attr"`
	Href     string `xml:"href,attr"`
}

type sitemapURL struct {
	Loc     string        `xml:"loc"`
	LastMod string        `xml:"lastmod,omitempty"`
	Links   []sitemapLink `xml:"xhtml:link,omitempty"`
}

// sitemapCategory はサイトマップに載せるカテゴリページ。JA・EN はその言語のカテゴリページのパスで、その言語の公開記事が
// 無ければ空（ページを載せない）。
type sitemapCategory struct {
	JA, EN string
}

// sitemapCategories はサイトマップに載せるカテゴリページを登録順に返す。載せる条件は公開サイトのナビゲーション・
// 静的エクスポートと同じ publicCategoriesByLang で、多言語対応が OFF のサイトでは英語のカテゴリページを載せない
// （静的エクスポートも書き出さない）。公開の判定はエクスポートを始めた時刻（nowFor）で行う。
func (s *Server) sitemapCategories(ctx context.Context) ([]sitemapCategory, error) {
	langs := []string{"ja"}
	if s.isMultilingualEnabled() {
		langs = append(langs, "en")
	}
	byID := map[int64]*sitemapCategory{}
	var ids []int64
	for _, lang := range langs {
		cats, err := s.publicCategoriesByLang(ctx, lang)
		if err != nil {
			return nil, err
		}
		for _, cat := range cats {
			sc, ok := byID[cat.ID]
			if !ok {
				sc = &sitemapCategory{}
				byID[cat.ID] = sc
				ids = append(ids, cat.ID)
			}
			if lang == "en" {
				sc.EN = cat.Path(lang)
			} else {
				sc.JA = cat.Path(lang)
			}
		}
	}
	slices.Sort(ids)
	out := make([]sitemapCategory, 0, len(ids))
	for _, id := range ids {
		out = append(out, *byID[id])
	}
	return out, nil
}

// sitemapCategoryURLs はカテゴリページ cats がサイトマップに載せる URL の数を返す。
func sitemapCategoryURLs(cats []sitemapCategory) int {
	n := 0
	for _, c := range cats {
		if c.JA != "" {
			n++
		}
		if c.EN != "" {
			n++
		}
	}
	return n
}

// feedPath は言語 lang の RSS フィードの URL のパス（日本語は /feed.xml、英語は /en/feed.xml）。
func feedPath(lang string) string {
	return langPathPrefix(lang) + "/feed.xml"
}

// handleFeed は表示言語の最新の公開記事の RSS 2.0 フィードを返す。載せる記事は、その言語の記事の一覧と同じ
// publicListCondition で決める（固定ページは時系列の記事ではないため載せない）。
func (s *Server) handleFeed(c echo.Context) error {
	ctx := c.Request().Context()
	lang := currentLang(c)
	where, args := publicListCondition(lang, 0, "", s.nowFor(ctx))
	articles := []publicArticle{}
	err := s.db.SelectContext(ctx, &articles, `SELECT `+publicArticleColumns+publicArticleFrom+`WHERE `+where+
		` ORDER BY julianday(a.published_at) DESC, a.id LIMIT ?`, append(args, feedItems)...)
	if err != nil {
		return err
	}

	base := s.baseURL(c)
	siteName := s.siteNameFor(lang)
	ch := rssChannel{
		Title:       siteName,
		Link:        base + langPathPrefix(lang) + "/",
		Description: s.siteDescriptionFor(lang),
		Language:    lang,
		AtomLink:    atomLink{Href: base + feedPath(lang), Rel: "self", Type: "application/rss+xml"},
		Items:       make([]rssItem, 0, len(articles)),
	}
	if ch.Description == "" {
		ch.Description = siteName
	}
	if len(articles) > 0 {
		latest := articles[0].PublishedAt
		for _, a := range articles {
			if a.UpdatedAt.After(latest) {
				latest = a.UpdatedAt
			}
		}
		ch.LastBuildDate = latest.UTC().Format(time.RFC1123Z)
	}
	for _, a := range articles {
		link := base + a.URL()
		creator := ""
		if s.getShowAuthor() {
			creator = a.AuthorName
		}
		ch.Items = append(ch.Items, rssItem{
			Title:       a.Title,
			Link:        link,
			GUID:        rssGUID{IsPermaLink: "true", Value: link},
			PubDate:     a.PublishedAt.UTC().Format(time.RFC1123Z),
			Creator:     creator,
			Category:    a.CategoryName(),
			Description: articleDescription(a, a.ContentHTML),
			// 保存時に markdown.Render でサニタイズ済み。本文中の "]]>" は encoding/xml が CDATA を分割して出力する。
			Content: cdataStr{Value: a.ContentHTML},
		})
	}
	feed := rssFeed{
		Version:   "2.0",
		AtomNS:    "http://www.w3.org/2005/Atom",
		ContentNS: "http://purl.org/rss/1.0/modules/content/",
		DCNS:      "http://purl.org/dc/elements/1.1/",
		Channel:   ch,
	}
	return writeXML(c, "application/rss+xml; charset=utf-8", feed)
}

// handleSitemap はトップ・カテゴリ・公開記事・公開ページの XML サイトマップを返す。
// トップに出しているページは / として載せ、/<slug> は載せない（/ へ転送するため）。
func (s *Server) handleSitemap(c echo.Context) error {
	base := s.baseURL(c)
	set := sitemapURLSet{
		NS:      "http://www.sitemaps.org/schemas/sitemap/0.9",
		XHTMLNS: "http://www.w3.org/1999/xhtml",
	}
	front, err := s.frontPageSlug(c.Request().Context())
	if err != nil {
		return err
	}
	var frontGroupID string
	if front != "" {
		_ = s.db.Get(&frontGroupID, `SELECT COALESCE(NULLIF(translation_group_id, ''), id) FROM articles WHERE slug = ? AND kind = ?`, front, article.KindPage)
	}

	cats, err := s.sitemapCategories(c.Request().Context())
	if err != nil {
		return err
	}
	var rows []struct {
		ID                 string       `db:"id"`
		Slug               string       `db:"slug"`
		UpdatedAt          time.Time    `db:"updated_at"`
		Kind               article.Kind `db:"kind"`
		Lang               string       `db:"lang"`
		TranslationGroupID string       `db:"translation_group_id"`
	}
	// トップ・記事の一覧・カテゴリを含めて上限に収まる件数だけ、新しい記事・ページから載せる。
	// 多言語（ホーム2件、記事一覧2件）と、言語ごとのカテゴリページの数を差し引いて上限を計算する。
	err = s.db.Select(&rows, `SELECT a.id, a.slug, a.updated_at, a.kind,
		COALESCE(NULLIF(a.lang, ''), 'ja') AS lang,
		COALESCE(NULLIF(a.translation_group_id, ''), a.id) AS translation_group_id
		FROM articles a WHERE `+publishedCondition+s.enExcludedCondition()+
		` ORDER BY julianday(a.published_at) DESC, a.id LIMIT ?`,
		article.StatusPublished, s.nowFor(c.Request().Context()), max(sitemapMaxURLs-4-sitemapCategoryURLs(cats), 0))
	if err != nil {
		return err
	}

	type itemInfo struct {
		Slug string
		Kind article.Kind
		Lang string
	}
	groupItems := make(map[string][]itemInfo)
	for _, r := range rows {
		groupItems[r.TranslationGroupID] = append(groupItems[r.TranslationGroupID], itemInfo{
			Slug: r.Slug,
			Kind: r.Kind,
			Lang: r.Lang,
		})
	}

	// トップの更新日時は、トップに並ぶ最新の記事（ページを除く）と、トップに出しているページのうち新しいほう。
	var homeMod time.Time
	for _, r := range rows {
		if r.Kind != article.KindPage {
			homeMod = r.UpdatedAt
			break
		}
	}
	for _, r := range rows {
		if r.Kind == article.KindPage && r.Slug == front && r.UpdatedAt.After(homeMod) {
			homeMod = r.UpdatedAt
		}
	}
	// 多言語対応が OFF なら、英語の記事は上の問い合わせで除いてあり、/en の URL と hreflang も載せない。
	hasTranslations := false
	for _, r := range rows {
		if r.Lang != "ja" && r.Lang != "" {
			hasTranslations = true
			break
		}
	}

	if !hasTranslations {
		set := sitemapURLSet{NS: "http://www.sitemaps.org/schemas/sitemap/0.9"}
		home := sitemapURL{Loc: base + "/"}
		if !homeMod.IsZero() {
			home.LastMod = homeMod.UTC().Format(time.RFC3339)
		}
		set.URLs = append(set.URLs, home)
		for _, r := range rows {
			if r.Kind == article.KindPage {
				set.URLs = append(set.URLs, sitemapURL{Loc: base + articlesListPath})
				break
			}
		}
		for _, cat := range cats {
			if cat.JA != "" {
				set.URLs = append(set.URLs, sitemapURL{Loc: base + cat.JA})
			}
		}
		for _, r := range rows {
			if publicURLPath(r.Kind, r.Slug, front) == "/" {
				continue
			}
			set.URLs = append(set.URLs, sitemapURL{Loc: base + contentPath(r.Kind, r.Slug), LastMod: r.UpdatedAt.UTC().Format(time.RFC3339)})
		}
		return writeXML(c, "application/xml; charset=utf-8", set)
	}

	homeLinks := []sitemapLink{
		{Rel: "alternate", Hreflang: "ja", Href: base + "/"},
		{Rel: "alternate", Hreflang: "en", Href: base + "/en/"},
		{Rel: "alternate", Hreflang: "x-default", Href: base + "/"},
	}
	home := sitemapURL{Loc: base + "/", Links: homeLinks}
	if !homeMod.IsZero() {
		home.LastMod = homeMod.UTC().Format(time.RFC3339)
	}
	set.URLs = append(set.URLs, home)

	homeEN := sitemapURL{Loc: base + "/en/", Links: homeLinks}
	if !homeMod.IsZero() {
		homeEN.LastMod = homeMod.UTC().Format(time.RFC3339)
	}
	set.URLs = append(set.URLs, homeEN)

	// 記事の一覧（/articles）は、ページのあるサイト（トップをページにできるサイト）でだけ載せる。
	// ページの無いサイトのサイトマップは今までと同じにする。
	for _, r := range rows {
		if r.Kind == article.KindPage {
			articlesLinks := []sitemapLink{
				{Rel: "alternate", Hreflang: "ja", Href: base + articlesListPath},
				{Rel: "alternate", Hreflang: "en", Href: base + "/en" + articlesListPath},
				{Rel: "alternate", Hreflang: "x-default", Href: base + articlesListPath},
			}
			set.URLs = append(set.URLs, sitemapURL{Loc: base + articlesListPath, Links: articlesLinks})
			set.URLs = append(set.URLs, sitemapURL{Loc: base + "/en" + articlesListPath, Links: articlesLinks})
			break
		}
	}
	// カテゴリページは、その言語の公開記事があるものだけを載せ、言語の候補（hreflang）もカテゴリページと同じ
	// langAlternates（categoryAlternates）で、ある言語だけを指す。
	for _, cat := range cats {
		_, tags := langAlternates(base, cat.JA, cat.EN)
		catLinks := make([]sitemapLink, 0, len(tags))
		for _, tag := range tags {
			catLinks = append(catLinks, sitemapLink{Rel: "alternate", Hreflang: tag.Lang, Href: tag.URL})
		}
		for _, path := range []string{cat.JA, cat.EN} {
			if path != "" {
				set.URLs = append(set.URLs, sitemapURL{Loc: base + path, Links: catLinks})
			}
		}
	}
	for _, r := range rows {
		if r.Kind == article.KindPage {
			if r.Lang == "ja" && r.Slug == front {
				continue
			}
			if r.Lang == "en" && ((frontGroupID != "" && r.TranslationGroupID == frontGroupID) || r.Slug == front) {
				continue
			}
		}
		itemPath := contentPath(r.Kind, r.Slug)
		if r.Lang == "en" {
			itemPath = "/en" + itemPath
		}
		var links []sitemapLink
		group := groupItems[r.TranslationGroupID]
		if len(group) > 1 {
			var jaHref string
			for _, g := range group {
				gPath := contentPath(g.Kind, g.Slug)
				if g.Lang == "en" {
					gPath = "/en" + gPath
				}
				links = append(links, sitemapLink{
					Rel:      "alternate",
					Hreflang: g.Lang,
					Href:     base + gPath,
				})
				if g.Lang == "ja" {
					jaHref = base + gPath
				}
			}
			if jaHref != "" {
				links = append(links, sitemapLink{
					Rel:      "alternate",
					Hreflang: "x-default",
					Href:     jaHref,
				})
			}
		}
		set.URLs = append(set.URLs, sitemapURL{
			Loc:     base + itemPath,
			LastMod: r.UpdatedAt.UTC().Format(time.RFC3339),
			Links:   links,
		})
	}
	return writeXML(c, "application/xml; charset=utf-8", set)
}

// handleRobots は管理画面と検索結果をクロール対象から外し、サイトマップの場所を伝える robots.txt を返す。
func (s *Server) handleRobots(c echo.Context) error {
	body := "User-agent: *\nAllow: /\nDisallow: /admin/\nDisallow: /search\n\nSitemap: " + s.baseURL(c) + "/sitemap.xml\n"
	c.Response().Header().Set(echo.HeaderCacheControl, feedCacheControl)
	return c.String(http.StatusOK, body)
}

func writeXML(c echo.Context, contentType string, v any) error {
	out, err := xml.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	c.Response().Header().Set(echo.HeaderCacheControl, feedCacheControl)
	return c.Blob(http.StatusOK, contentType, append([]byte(xml.Header), out...))
}
