package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// 本文のリンクと画像を読む。cms_diagnose_article はサイト内のリンク（/articles/<slug>・/<slug>・/en/...、サイトの公開 URL を
// 付けた絶対 URL）の行き先を DB で引き、無い・下書き・公開前の記事へのリンクを知らせる（外部の URL は取りに行かない）。
// cms_get_article は本文で使っている画像を返す。コードブロック・インラインコードの中は対象にしない。

var (
	// mdLinkTargetRE は Markdown のリンク・画像（先頭の ! で区別）の行き先。<url> の形と "タイトル" を許す。
	mdLinkTargetRE = regexp.MustCompile(`(!?)\[([^\]]*)\]\(\s*<?([^)\s>]+)>?(?:\s+(?:"[^"]*"|'[^']*'))?\s*\)`)
	htmlHrefRE     = regexp.MustCompile(`(?is)<a\b[^>]*?\bhref\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	htmlSrcRE      = regexp.MustCompile(`(?is)\bsrc\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	inlineCodeRE   = regexp.MustCompile("`[^`\n]*`")
)

// stripCode は Markdown からフェンスのコードブロックとインラインコードを除く（中のリンク・画像を数えないため）。
func stripCode(md string) string {
	var b strings.Builder
	fence := ""
	for _, line := range strings.Split(normalizeNewlines(md), "\n") {
		trim := strings.TrimLeft(line, " ")
		if fence == "" && (strings.HasPrefix(trim, "```") || strings.HasPrefix(trim, "~~~")) {
			fence = trim[:3]
			continue
		}
		if fence != "" {
			if strings.HasPrefix(trim, fence) {
				fence = ""
			}
			continue
		}
		b.WriteString(inlineCodeRE.ReplaceAllString(line, ""))
		b.WriteByte('\n')
	}
	return b.String()
}

// bodyLink は本文のリンク1つ。
type bodyLink struct {
	Text, URL string
}

// bodyLinks は本文の Markdown のリンクと HTML の <a href> の行き先を、書いた順に重複を除いて返す（画像は除く）。
func bodyLinks(md string) []bodyLink {
	md = stripCode(md)
	var out []bodyLink
	seen := map[string]bool{}
	add := func(text, u string) {
		if u = strings.TrimSpace(u); u != "" && !seen[u] {
			seen[u] = true
			out = append(out, bodyLink{Text: text, URL: u})
		}
	}
	for _, m := range mdLinkTargetRE.FindAllStringSubmatch(md, -1) {
		if m[1] == "" {
			add(m[2], m[3])
		}
	}
	for _, m := range htmlHrefRE.FindAllStringSubmatch(md, -1) {
		add("", m[1]+m[2])
	}
	return out
}

// bodyImage は本文で使っている画像1つ。
type bodyImage struct {
	URL string `json:"url"`
	Alt string `json:"alt"`
	// MediaID はメディアライブラリの画像なら、その ID（cms_update_media で代替テキストなどを変えられる）。
	MediaID string `json:"media_id,omitempty"`
}

// bodyImageRefs は本文の Markdown の画像と HTML の <img src> を、書いた順に重複を除いて返す。
func bodyImageRefs(md string) []bodyImage {
	md = stripCode(md)
	var out []bodyImage
	seen := map[string]bool{}
	add := func(alt, u string) {
		if u = strings.TrimSpace(u); u != "" && !seen[u] {
			seen[u] = true
			out = append(out, bodyImage{URL: u, Alt: strings.TrimSpace(alt)})
		}
	}
	for _, m := range mdLinkTargetRE.FindAllStringSubmatch(md, -1) {
		if m[1] == "!" {
			add(m[2], m[3])
		}
	}
	for _, tag := range htmlImgRE.FindAllString(md, -1) {
		src := htmlSrcRE.FindStringSubmatch(tag)
		if src == nil {
			continue
		}
		alt := ""
		if m := altRE.FindStringSubmatch(tag); m != nil {
			alt = m[1] + m[2]
		}
		add(alt, src[1]+src[2])
	}
	return out
}

// bodyImages は本文の画像を、メディアライブラリの画像なら ID を添えて返す（無ければ空の配列）。
func (s *Server) bodyImages(ctx context.Context, md string) ([]bodyImage, error) {
	imgs := bodyImageRefs(md)
	if imgs == nil {
		return []bodyImage{}, nil
	}
	if s.cfg.MediaByURL == nil {
		return imgs, nil
	}
	for i := range imgs {
		m, err := s.cfg.MediaByURL(ctx, imgs[i].URL)
		if err != nil {
			return nil, fmt.Errorf("find body image: %w", err)
		}
		if m != nil {
			imgs[i].MediaID = m.ID
		}
	}
	return imgs, nil
}

// サイト内のリンクの行き先の状態（internalLinkIssue.Status）。
const (
	linkMissing     = "missing"     // 記事が無い（ゴミ箱を含む）
	linkDraft       = "draft"       // 下書き
	linkUnpublished = "unpublished" // 校閲待ち・予約中など、まだ読者に見えていない
	linkWrongPath   = "wrong_path"  // 記事はあるが URL の形（記事/固定ページ・言語）が違う
)

// internalLinkIssue はサイト内のリンクのうち、読者が開けない（開けなくなる）もの。
type internalLinkIssue struct {
	URL    string `json:"url"`
	Text   string `json:"text,omitempty"`
	Status string `json:"status"`
	// ArticleID・Title は行き先の記事（執筆チームの人にだけ返す）。
	ArticleID string `json:"article_id,omitempty"`
	Title     string `json:"title,omitempty"`
	// CorrectPath は wrong_path のときの正しい URL のパス。
	CorrectPath string `json:"correct_path,omitempty"`
}

// sitePath は本文のリンクの行き先 raw がサイト内のページを指していれば、そのパス（デコード済み、末尾の / を除く）を返す。
// 外部の URL・相対パス・ページ内のリンク（#...）・mailto: などは ok = false。
func (s *Server) sitePath(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	switch {
	case u.Scheme == "" && u.Host == "" && strings.HasPrefix(u.Path, "/"):
	case (strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) && u.Host != "":
		base, err := url.Parse(strings.TrimSpace(s.baseURL()))
		if err != nil || base.Host == "" || !strings.EqualFold(base.Hostname(), u.Hostname()) {
			return "", false
		}
	default:
		return "", false
	}
	p := strings.TrimRight(u.Path, "/")
	if p == "" {
		return "", false
	}
	return p, true
}

// articleTarget は記事・固定ページの公開 URL のパス p（sitePath の値）から、スラッグと種類・言語を読む。記事を指さない
// サイト内のパス（カテゴリの一覧・画像・添付資料・検索など）は ok = false。
func (s *Server) articleTarget(p string) (slug string, kind article.Kind, lang string, ok bool) {
	lang = "ja"
	if rest, found := strings.CutPrefix(p, "/en/"); found {
		lang, p = "en", "/"+rest
	}
	if rest, found := strings.CutPrefix(p, "/articles/"); found {
		if rest == "" || strings.Contains(rest, "/") {
			return "", "", "", false
		}
		return rest, article.KindPost, lang, true
	}
	rest := strings.TrimPrefix(p, "/")
	if rest == "" || strings.Contains(rest, "/") || s.articles.IsReservedPageSlug(rest) {
		return "", "", "", false
	}
	return rest, article.KindPage, lang, true
}

// checkInternalLinks は本文 md のサイト内のリンクの行き先を DB で引き、読者が開けない（開けなくなる）ものを返す。
// 執筆チームでない人には、読者に見えない記事の有無を明かさない（すべて missing として返す）。
func (s *Server) checkInternalLinks(user *auth.User, md string) ([]internalLinkIssue, error) {
	var out []internalLinkIssue
	now := time.Now()
	for _, l := range bodyLinks(md) {
		p, ok := s.sitePath(l.URL)
		if !ok {
			continue
		}
		slug, kind, lang, ok := s.articleTarget(p)
		if !ok {
			continue
		}
		issue := internalLinkIssue{URL: l.URL, Text: l.Text}
		a, err := s.articles.GetBySlug(slug)
		switch {
		case errors.Is(err, article.ErrNotFound):
			issue.Status = linkMissing
		case err != nil:
			return nil, fmt.Errorf("check internal link: %w", err)
		case a.Status == article.StatusDeleted || !visible(user, a):
			issue.Status = linkMissing
		default:
			if inTeam(user) {
				issue.ArticleID, issue.Title = a.ID, a.Title
			}
			wantLang := "ja"
			if strings.EqualFold(strings.TrimSpace(a.Lang), "en") {
				wantLang = "en"
			}
			switch {
			case a.Kind != kind || wantLang != lang:
				issue.Status, issue.CorrectPath = linkWrongPath, a.URL()
			case a.Status == article.StatusDraft:
				issue.Status = linkDraft
			case !article.IsVisible(a, now):
				issue.Status = linkUnpublished
			default:
				continue
			}
		}
		out = append(out, issue)
	}
	return out, nil
}

// linkIssueMessage は cms_diagnose_article の issues に載せる、サイト内のリンクの問題の説明と改善の提案を返す。
func linkIssueMessage(l internalLinkIssue) (code, message, suggestion string) {
	switch l.Status {
	case linkDraft:
		return "internal_link_draft", fmt.Sprintf("リンク先 %s は下書きの記事です（公開するまで読者には開けません）。", l.URL),
			"リンク先の記事を先に公開するか、公開するまでリンクを外してください。"
	case linkUnpublished:
		return "internal_link_unpublished", fmt.Sprintf("リンク先 %s はまだ公開されていない記事です（校閲待ち・予約中など）。", l.URL),
			"リンク先の記事が公開されるまで、この記事の公開を待つかリンクを外してください。"
	case linkWrongPath:
		return "internal_link_wrong_path", fmt.Sprintf("リンク先 %s の URL の形が違います（正しくは %s）。", l.URL, l.CorrectPath),
			fmt.Sprintf("リンクを %s に直してください。", l.CorrectPath)
	}
	return "internal_link_missing", fmt.Sprintf("リンク先 %s の記事が見つかりません（リンク切れ）。", l.URL),
		"正しいスラッグを cms_list_articles で確かめて、リンクを直すか外してください。"
}
