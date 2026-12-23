package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// SocialPostWriter は記事の SNS 告知文を作る。API を呼び出すプロバイダー（Gemini・OpenAI・Claude・custom）が満たす。
// Provider に含めないのは、Provider だけを実装した既存の実装（テスト用の偽物など）を壊さないため。
// 呼び出し側は p.(SocialPostWriter) で取り出す。
type SocialPostWriter interface {
	// GenerateSocialPosts は記事から X のスレッド・Instagram のリード文・LINE の配信文・ハッシュタグを作る。
	// 文字数の上限や URL の有無などの整形は呼び出し側（social.Finalize）で行う。
	GenerateSocialPosts(ctx context.Context, req SocialPostRequest) (*SocialPosts, error)
}

// SocialPostRequest は告知文の材料。
type SocialPostRequest struct {
	// Lang は告知文の言語。"en" なら英語、それ以外は日本語で依頼する。
	Lang     string
	Title    string
	Category string
	SiteName string
	// URL は記事の公開 URL。未公開なら空。
	URL string
	// Text は記事本文（Markdown またはプレーンテキスト）。
	Text string
}

// SocialPosts は AI が作った告知文。
type SocialPosts struct {
	XThread   []string `json:"x_thread"`
	Instagram string   `json:"instagram"`
	LINE      string   `json:"line"`
	Hashtags  []string `json:"hashtags"`
}

var (
	_ SocialPostWriter = (*Gemini)(nil)
	_ SocialPostWriter = (*OpenAI)(nil)
	_ SocialPostWriter = (*Claude)(nil)
)

const socialPostPrompt = "あなたはWebサイトの SNS 担当編集者です。以下の記事を、読者に届けるための告知文を作成してください。\n" +
	"出力は次の形の JSON オブジェクトだけにしてください。\n" +
	`{"x_thread": ["1投稿目", "2投稿目"], "instagram": "キャプション", "line": "配信文", "hashtags": ["#タグ1", "#タグ2"]}` + "\n" +
	"- x_thread: X（旧Twitter）のスレッド。2〜4投稿。1投稿目で記事の要点と読みどころを伝え、続く投稿で補足する。" +
	"各投稿は全角140字以内。1投稿目にハッシュタグを2〜3個付ける。記事URLがあれば最後の投稿にそのまま含める。\n" +
	"- instagram: Instagram のキャプション（リード文）。300〜600字。改行と絵文字を適度に使い、" +
	"最後に「記事の全文はプロフィールのリンクから」と案内してハッシュタグを5〜10個付ける。URL は書かない。\n" +
	"- line: LINE 公式アカウントの配信文。150字前後で、親しみやすく簡潔に。記事URLがあれば末尾に置く。\n" +
	"- hashtags: 記事に合うハッシュタグ（# 付き）を5〜10個。\n" +
	"- 記事に書かれていない事実・数値・人名を加えないでください。誇張や釣り見出しにしないでください。\n" +
	"- JSON 以外（解説・前置き・コードブロックの囲み）は出力しないでください。"

const socialPostPromptEn = "You are the social media editor of a website. Write announcements that bring readers to the article below. " +
	"Write every post and hashtag in natural English.\n" +
	"Output only a JSON object of this form:\n" +
	`{"x_thread": ["first post", "second post"], "instagram": "caption", "line": "message", "hashtags": ["#Tag1", "#Tag2"]}` + "\n" +
	"- x_thread: a thread for X (formerly Twitter) of 2 to 4 posts. The first post gives the point of the article and why to read it, " +
	"and the following posts add detail. Keep each post within 280 characters. Put 2 or 3 hashtags in the first post. " +
	"If there is an article URL, include it as is in the last post.\n" +
	"- instagram: an Instagram caption of 80 to 150 words. Use line breaks and a few emoji, " +
	"end by saying that the full article is available from the link in the profile, and add 5 to 10 hashtags. Do not write the URL.\n" +
	"- line: a message for an official LINE account, about 40 words, friendly and concise. " +
	"If there is an article URL, put it at the end.\n" +
	"- hashtags: 5 to 10 hashtags (with #) that fit the article.\n" +
	"- Do not add facts, figures or names that are not in the article. No exaggeration or clickbait.\n" +
	"- Output nothing but the JSON (no explanation, preamble or code fences)."

// socialRequestText は告知文の依頼の文面。指示（system）と、材料の各行の書式。
type socialRequestText struct {
	system, siteName, category, title, url, noURL, body string
}

// socialRequestTextFor は言語 lang の依頼の文面を返す。言語ごとの違いはここにまとめる。
func socialRequestTextFor(lang string) socialRequestText {
	if lang == "en" {
		return socialRequestText{
			system:   socialPostPromptEn,
			siteName: "Site name: %s\n",
			category: "Category: %s\n",
			title:    "Title: %s\n",
			url:      "Article URL: %s\n",
			noURL:    "Article URL: none (the article is not published yet, so do not write a URL)\n",
			body:     "\nBody:\n",
		}
	}
	return socialRequestText{
		system:   socialPostPrompt,
		siteName: "メディア名: %s\n",
		category: "カテゴリ: %s\n",
		title:    "タイトル: %s\n",
		url:      "記事URL: %s\n",
		noURL:    "記事URL: なし（未公開のため URL は書かないでください）\n",
		body:     "\n本文:\n",
	}
}

func (a *assistant) GenerateSocialPosts(ctx context.Context, req SocialPostRequest) (*SocialPosts, error) {
	text := socialRequestTextFor(req.Lang)
	var b strings.Builder
	fmt.Fprintf(&b, text.siteName, req.SiteName)
	if req.Category != "" {
		fmt.Fprintf(&b, text.category, req.Category)
	}
	fmt.Fprintf(&b, text.title, req.Title)
	if req.URL != "" {
		fmt.Fprintf(&b, text.url, req.URL)
	} else {
		b.WriteString(text.noURL)
	}
	b.WriteString(text.body + req.Text)

	out, err := a.ask(ctx, text.system, b.String())
	if err != nil {
		return nil, err
	}
	posts, err := parseSocialPosts(out)
	if err != nil {
		return nil, err
	}
	return posts, nil
}

// parseSocialPosts は応答から JSON オブジェクトを取り出して読む。前後の説明文やコードブロックの囲みは無視する。
func parseSocialPosts(out string) (*SocialPosts, error) {
	s := stripCodeFence(strings.TrimSpace(out))
	start, end := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if start < 0 || end < start {
		return nil, fmt.Errorf("%w: social posts are not JSON", ErrEmptyResponse)
	}
	var posts SocialPosts
	if err := json.Unmarshal([]byte(s[start:end+1]), &posts); err != nil {
		return nil, fmt.Errorf("%w: parse social posts: %v", ErrEmptyResponse, err)
	}
	if len(posts.XThread) == 0 && strings.TrimSpace(posts.Instagram) == "" && strings.TrimSpace(posts.LINE) == "" {
		return nil, ErrEmptyResponse
	}
	return &posts, nil
}
