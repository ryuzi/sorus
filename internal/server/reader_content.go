package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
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
//   - 画像の説明・タグは、タグのギャラリーがあるときだけ、タグの付いた画像すべて（readerPictures）。記事の本文の画像の説明は、記事が
//     持っている。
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
	pictures, err := s.readerPictures(ctx, external)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal([]any{destination, external, settings, articles, attachments, categories, pictures})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// readerPictures は、公開サイトにタグのギャラリー（トップページか、公開中の記事の本文の :::gallery）が1つでもあれば、タグの付いた画像の
// 説明をすべて返す。どの画像がどのギャラリーに出るかまでは見分けない（出ない画像を変えたときも、未反映になる）。
func (s *Server) readerPictures(ctx context.Context, external bool) ([]string, error) {
	// ほかのサイトに渡す記事データに、トップページのギャラリーは無い。
	if external || len(frontSectionGalleryTags(s.loadSiteStructure(ctx).FrontSections)) == 0 {
		bodies, err := s.galleryArticleBodies(ctx)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(bodies, func(body string) bool { return len(markdown.WrittenGalleryTags(body)) > 0 }) {
			return nil, nil
		}
	}
	var pictures []string
	if err := s.db.SelectContext(ctx, &pictures, `SELECT json_array(id, alt, caption, ai_tags) FROM media
		WHERE ai_tags != '' AND mime_type NOT LIKE 'video/%' ORDER BY id`); err != nil {
		return nil, fmt.Errorf("server: reader content: list gallery pictures: %w", err)
	}
	return pictures, nil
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
