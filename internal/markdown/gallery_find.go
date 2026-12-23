package markdown

import (
	"strings"
	"sync"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// TagGallery は、本文の :::gallery のうちタグで写真を選ぶもの1つ。
type TagGallery struct {
	GalleryQuery
	// Years は年別の絞り込み（year_filter="true"）を出すか。
	Years bool
}

// TagGalleries は本文 mdText のタグのギャラリーを、出てくる順に返す。描画と同じパーサーで読むため、コードブロックの中の記法などは
// 含まない。写真を選ばず、HTML も作らず、ブロックだけを読むので（blockParser）、描画よりずっと軽い。
func TagGalleries(mdText string) []TagGallery {
	if !strings.Contains(mdText, ":::gallery") {
		return nil
	}
	var out []TagGallery
	_ = ast.Walk(blockParser().Parse(text.NewReader([]byte(mdText))), func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		g, ok := n.(*galleryNode)
		if !ok || !entering {
			return ast.WalkContinue, nil
		}
		if g.Tag != "" {
			out = append(out, TagGallery{GalleryQuery{Tag: g.Tag, Limit: g.Limit, Sort: g.Sort, MinWidth: g.MinWidth}, g.YearFilter})
		}
		return ast.WalkSkipChildren, nil // ギャラリーの中のギャラリーは描かれない（renderGallery）。
	})
	return out
}

// WrittenGalleryTags は、本文 mdText の :::gallery の行に書かれているタグを返す。本文を解析しないためずっと速いが、コードブロックの中の
// 記法なども含む。TagGalleries のタグは、必ずこの中にある。
func WrittenGalleryTags(mdText string) []string {
	var tags []string
	for {
		_, rest, ok := strings.Cut(mdText, ":::gallery")
		if !ok {
			return tags
		}
		var attrs string
		attrs, mdText, _ = strings.Cut(rest, "\n")
		if m := galleryTagAttr.FindStringSubmatch(attrs); m != nil {
			tags = append(tags, strings.TrimSpace(m[1]))
		}
	}
}

// blockParser は、描画と同じブロックの記法だけを読むパーサーを返す。行の中の記法（装飾・リンク・数式など）と、読んだ後の組み替えを省く
// （cutParagraph も）。どれも、ブロックがどこで始まり、どこで終わるかには関わらない。
var blockParser = sync.OnceValue(func() parser.Parser {
	config := blockConfig{parser.NewConfig()}
	config.AddOptions(parser.WithBlockParsers(parser.DefaultBlockParsers()...), parser.WithParagraphTransformers(parser.DefaultParagraphTransformers()...))
	newMarkdown(GalleryOptions{}, &tabsState{}, goldmark.WithParser(config))
	return parser.NewParser(parser.WithBlockParsers(config.BlockParsers...), parser.WithParagraphTransformers(config.ParagraphTransformers...),
		parser.WithParagraphTransformers(util.Prioritized(cutParagraph{}, 1000)))
})

// cutParagraph は、読み終えた段落の文を初めの1バイトだけにする。段落の文は使わないのに、1文字ずつ読まれるため。
type cutParagraph struct{}

func (cutParagraph) Transform(node *ast.Paragraph, _ text.Reader, _ parser.Context) {
	if lines := node.Lines(); lines.Len() > 0 {
		first := lines.At(0)
		lines.Clear()
		lines.Append(text.NewSegment(first.Start, min(first.Start+1, first.Stop)))
	}
}

// blockConfig は、newMarkdown が拡張記法のパーサーを足す先。足されたものを集めるだけで、読むことはしない。
type blockConfig struct{ *parser.Config }

func (c blockConfig) AddOptions(opts ...parser.Option) {
	for _, opt := range opts {
		opt.SetParserOption(c.Config)
	}
}

func (blockConfig) Parse(text.Reader, ...parser.ParseOption) ast.Node { return ast.NewDocument() }
