package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"sorus/internal/article"
	"sorus/internal/markdown"
)

// 静的サイトの「まだ反映していない変更」を決める。
//
// 考え方は1つ。書き出すサイトのうち、利用者が変えられて読者に見えるもの（readerContent）の印を、書き出すときに取って覚え
// （saveReflectSucceeded）、今の印と比べる。違えば未反映。記事・設定・カテゴリ・ギャラリーのどれも、足す・変える・消すの区別をせず、
// 元に戻せば未反映でなくなる。何を数えるかは、実際の書き出しと比べて確かめる（static_pending_test.go）。

// publishSettingReflected は、最後に成功した「サイトに反映」で送った内容の印（readerContent）を保存する settings のキー。
const publishSettingReflected = "publish_reflected_content"

// readerArticle は書き出す記事・固定ページ1つ。Version は記事を保存するたびに増える番号。
type readerArticle struct {
	publicArticle
	Version int64 `db:"version"`
}

// readerContent は、公開先 destination に公開サイトの URL baseURL で書き出すサイトの、読者に見えるものの印を返す。
//
//   - 設定は siteSetting.shown の決まりどおり（ほかのサイトが表示するときは shownInPages を数えない）。
//   - 記事・固定ページは、今、読者に見えるもの（予約の時刻を迎えたものを含む）。著者名は、出すときだけ数える。
//   - カテゴリは、ページのあるもの（categoryPagesByLang）。
//   - 画像の説明・タグは、ギャラリーに出るもの（readerGalleries）。記事の本文の画像の説明は、記事が持っている。
func (s *Server) readerContent(ctx context.Context, destination, baseURL string) (string, error) {
	external := s.externalSite()
	settings, err := s.readSiteSettings(ctx, s.db)
	if err != nil {
		return "", err
	}
	settings["base_url"] = baseURL
	for _, item := range siteSettings {
		if item.shown == shownNowhere || item.shown == shownInPages && external {
			delete(settings, item.key)
		}
	}

	now := s.nowFor(ctx)
	var rows []readerArticle
	if err := s.db.SelectContext(ctx, &rows, `SELECT a.id, a.version, a.published_at, a.doi, a.journal_name, a.conference_name, a.co_authors,
			COALESCE(NULLIF(u.display_name, ''), u.username, '') AS author_name`+publicArticleFrom+
		`WHERE `+publishedCondition+s.enExcludedCondition()+` ORDER BY a.id`, article.StatusPublished, now); err != nil {
		return "", fmt.Errorf("server: reader content: list articles: %w", err)
	}
	showAuthor := s.getShowAuthor()
	articles := make([][]any, len(rows))
	for i, a := range rows {
		if !authorShown(showAuthor, a.IsScholarly()) {
			a.AuthorName = ""
		}
		articles[i] = []any{a.ID, a.Version, a.PublishedAt, a.AuthorName}
	}
	var attachments []struct {
		ID, Filename string
		FileSize     int64 `db:"file_size"`
	}
	if err := s.db.SelectContext(ctx, &attachments, `SELECT at.id, at.filename, at.file_size FROM attachments at
			JOIN articles a ON a.id = at.article_id
		WHERE `+publishedCondition+s.enExcludedCondition()+` ORDER BY at.id`, article.StatusPublished, now); err != nil {
		return "", fmt.Errorf("server: reader content: list attachments: %w", err)
	}

	scope, err := s.headlessScope(ctx)
	if err != nil {
		return "", err
	}
	var categories [][]string
	for _, lang := range scope.langs {
		cats, err := s.categoryPagesByLang(ctx, lang)
		if err != nil {
			return "", err
		}
		for _, c := range cats {
			categories = append(categories, []string{lang, c.Slug, c.Name, c.Description})
		}
	}
	top, inArticles, err := s.readerGalleries(ctx, external)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal([]any{destination, external, settings, articles, attachments, categories, top, inArticles})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// readerGalleries は、公開サイトのギャラリー（トップページと、公開中の記事の本文の :::gallery）に出る画像を返す。記事のものは、書き出しと
// 同じ描画の HTML にして、枚数・年別の絞り込みなどの指定のとおりに数える。
func (s *Server) readerGalleries(ctx context.Context, external bool) (top [][]markdown.GalleryImage, inArticles []string, err error) {
	if !external { // ほかのサイトに渡す記事データに、トップページのギャラリーは無い。
		for _, section := range s.loadSiteStructure(ctx).FrontSections {
			if section.Type != FrontSectionGallery || strings.TrimSpace(section.Tag) == "" {
				continue
			}
			images, err := s.resolveGallery(markdown.GalleryQuery{Tag: section.Tag, Limit: section.galleryLimit()})
			if err != nil {
				return nil, nil, err
			}
			for i := range images {
				images[i].Years = "" // 年別の絞り込みは、記事のギャラリーだけにある。
			}
			top = append(top, images)
		}
	}
	bodies, err := s.galleryArticleBodies(ctx)
	if err != nil {
		return nil, nil, err
	}
	pages := make(map[markdown.GalleryQuery]markdown.GalleryPage) // 同じギャラリーを使う記事が多くても、1回だけ読む。
	resolve := func(q markdown.GalleryQuery) (markdown.GalleryPage, error) {
		if q.Sort == "random" { // 並びと、枚数を指定したときに選ぶ画像は、書き出すたびに変わる。出ることのある画像をすべて数える。
			q.Sort, q.Limit = "latest", 0
		}
		page, ok := pages[q]
		if ok {
			return page, nil
		}
		page, err := s.resolveGalleryPage(q, q.Limit > 0)
		pages[q] = page
		return page, err
	}
	for _, body := range bodies {
		res, err := markdown.RenderWithGalleryOptions(body, markdown.GalleryOptions{Resolver: resolve})
		if err != nil {
			return nil, nil, err
		}
		inArticles = append(inArticles, res.HTML)
	}
	return top, inArticles, nil
}

// staticChangesPending は、公開先へまだ送っていない、読者に見える変更があるか。調べられなければ、あるとは言わずにエラーを返す。
func (s *Server) staticChangesPending(ctx context.Context, now time.Time) (bool, error) {
	content, err := s.readerContent(context.WithValue(ctx, exportNowKey{}, now.UTC()), s.loadPublishConfig().destinationID(), s.getBaseURL())
	return err == nil && content != s.getSetting(publishSettingReflected, ""), err
}
