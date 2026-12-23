package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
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

// readerArticlesQuery は、読者に見える記事・固定ページを1つずつ表す行。引数は、著者名を出すか（authorShown の showAuthor）と
// publishedCondition のもの。使う列は、記事の本文をたどらずに済むよう、すべて索引 idx_articles_reader（schemaV27）に入れる。
const readerArticlesQuery = `SELECT json_array(a.id, a.version, a.published_at,
		CASE WHEN ? OR a.doi != '' OR a.journal_name != '' OR a.conference_name != '' OR a.co_authors != ''
			THEN COALESCE(NULLIF(u.display_name, ''), u.username) END)
	FROM articles a LEFT JOIN users u ON u.id = a.author_id
	WHERE ` + publishedCondition

// readerContent は、公開先 destination に公開サイトの URL baseURL で書き出すサイトの、読者に見えるものの印を返す。
//
//   - 設定は siteSetting.shown の決まりどおり（ほかのサイトが表示するときは shownInPages を数えない）。
//   - 記事・固定ページは、今、読者に見えるもの（予約の時刻を迎えたものを含む）。中身は、保存するたびに増える番号（version）で見分ける。
//     著者名は、出すとき（authorShown）だけ数える。
//   - カテゴリは、ページのあるもの（categoryPagesByLang）。
//   - 画像の説明・タグは、ギャラリーに出るもの（readerGalleries）。記事の本文の画像の説明は、記事が持っている。
//
// 管理画面を開くたびに求めるため、記事の本文は、ギャラリーのあるものだけを読む。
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
	var articles []string
	if err := s.db.SelectContext(ctx, &articles, readerArticlesQuery+s.enExcludedCondition()+` ORDER BY a.published_at, a.id`,
		s.getShowAuthor(), article.StatusPublished, now); err != nil {
		return "", fmt.Errorf("server: reader content: list articles: %w", err)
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
	galleries, err := s.readerGalleries(ctx, external)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal([]any{destination, external, settings, articles, attachments, categories, galleries})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// readerGallery は公開サイトのギャラリー1つと、それに出る画像。
type readerGallery struct {
	markdown.TagGallery
	Pictures [][]string
}

// readerGalleries は、公開サイトのギャラリー（トップページと、公開中の記事の本文の :::gallery）と、それに出る画像の説明を返す。画像は
// resolveGalleryPage と同じ決まりで選ぶ。画像のファイルは ID ごとに決まっていて変わらないため、ID で見分ける。
func (s *Server) readerGalleries(ctx context.Context, external bool) ([]readerGallery, error) {
	var galleries []readerGallery
	seen := make(map[markdown.TagGallery]bool) // 同じギャラリーを使う記事が多くても、1回だけ数える。
	add := func(g markdown.TagGallery) {
		if g.Sort == "random" { // 並びと、枚数を指定したときに選ぶ画像は、書き出すたびに変わる。出ることのある画像をすべて数える。
			g.Sort, g.Limit = "latest", 0
		}
		if !seen[g] {
			seen[g] = true
			galleries = append(galleries, readerGallery{TagGallery: g})
		}
	}
	if !external { // ほかのサイトに渡す記事データに、トップページのギャラリーは無い。
		for _, section := range s.loadSiteStructure(ctx).FrontSections {
			if section.Type == FrontSectionGallery && strings.TrimSpace(section.Tag) != "" {
				add(markdown.TagGallery{GalleryQuery: markdown.GalleryQuery{Tag: section.Tag, Limit: section.galleryLimit()}})
			}
		}
	}
	bodies, err := s.galleryArticleBodies(ctx)
	if err != nil {
		return nil, err
	}
	for _, body := range bodies {
		for _, g := range markdown.TagGalleries(body) {
			add(g)
		}
	}
	if len(galleries) == 0 {
		return nil, nil
	}

	var pictures []*mediaRecord // 新しい順。
	if err := s.db.SelectContext(ctx, &pictures, `SELECT id, alt, caption, ai_tags, width FROM media m
		WHERE ai_tags != '' AND mime_type NOT LIKE 'video/%' ORDER BY `+mediaSortOrders[mediaSortTakenDesc]); err != nil {
		return nil, fmt.Errorf("server: reader content: list gallery pictures: %w", err)
	}
	byTag := indexMediaTags(pictures)
	for i := range galleries {
		g := &galleries[i]
		candidates := byTag.with(g.Tag)
		if g.Sort == "oldest" {
			candidates = slices.Clone(candidates)
			slices.Reverse(candidates)
		}
		for _, p := range candidates {
			if p.Width < g.MinWidth {
				continue
			}
			picture := []string{p.ID, p.Alt, p.Caption}
			if g.Years {
				picture = append(picture, markdown.GalleryYearList(p.AITags))
			}
			if g.Pictures = append(g.Pictures, picture); len(g.Pictures) == g.Limit {
				break
			}
		}
	}
	return galleries, nil
}

// staticChangesPending は、公開先へまだ送っていない、読者に見える変更があるか。調べられなければ、あるとは言わずにエラーを返す。
func (s *Server) staticChangesPending(ctx context.Context, now time.Time) (bool, error) {
	content, err := s.readerContent(context.WithValue(ctx, exportNowKey{}, now.UTC()), s.loadPublishConfig().destinationID(), s.getBaseURL())
	return err == nil && content != s.getSetting(publishSettingReflected, ""), err
}

// staticPendingCheck は、staticChangesPending を、要るときに1回だけ調べる関数を返す（1つの画面のいくつかの場所で使う）。
func (s *Server) staticPendingCheck(ctx context.Context, now time.Time) func() (bool, error) {
	return sync.OnceValues(func() (bool, error) { return s.staticChangesPending(ctx, now) })
}
