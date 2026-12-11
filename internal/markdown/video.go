package markdown

import (
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/util"
)

const videoFigureClass = "video-figure"

// poster は Bluemonday の URL 検査の対象外なので、src と共通の許可パターンを適用する。
var videoURLPattern = regexp.MustCompile(`(?i)^(?:/uploads/[^\s\\\x00-\x1f\x7f]+|https?://[^/?#\s\\\x00-\x1f\x7f]+(?:[/?#][^\s\\\x00-\x1f\x7f]*)?)$`)

var kindVideo = ast.NewNodeKind("Video")

type videoNode struct {
	ast.BaseBlock
	src     []byte
	caption []byte
}

func (*videoNode) Kind() ast.NodeKind { return kindVideo }

func (n *videoNode) Dump(source []byte, level int) {
	ast.DumpHelper(n, source, level, nil, nil)
}

func replaceVideoImages(parent ast.Node, source []byte) {
	hasVideo := false
	for child := parent.FirstChild(); child != nil; {
		next := child.NextSibling()
		switch n := child.(type) {
		case *galleryNode:
			// ギャラリー内の画像記法はギャラリーのレンダラーが処理する。
		case *ast.Image:
			if src := videoSource(n); src != nil {
				parent.ReplaceChild(parent, n, &videoNode{src: src, caption: imageAltText(n, source)})
				hasVideo = true
			}
		default:
			replaceVideoImages(child, source)
		}
		child = next
	}
	if hasVideo && (parent.Kind() == ast.KindParagraph || parent.Kind() == ast.KindTextBlock) {
		splitVideoParagraph(parent)
	}
}

func videoSource(img *ast.Image) []byte {
	dest := util.URLEscape(img.Destination, true)
	if !videoURLPattern.Match(dest) {
		return nil
	}
	u, err := url.Parse(string(dest))
	if err != nil {
		return nil
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".mp4", ".webm":
		return dest
	default:
		return nil
	}
}

// splitVideoParagraph は figure を段落の外に出し、前後にある本文を元の順序で残す。
func splitVideoParagraph(paragraph ast.Node) {
	parent := paragraph.Parent()
	var segment ast.Node
	first := true
	for child := paragraph.FirstChild(); child != nil; {
		next := child.NextSibling()
		if child.Kind() == kindVideo {
			parent.InsertBefore(parent, paragraph, child)
			segment = nil
		} else {
			if segment == nil {
				if paragraph.Kind() == ast.KindTextBlock {
					segment = ast.NewTextBlock()
				} else {
					segment = ast.NewParagraph()
				}
				if first {
					for _, attr := range paragraph.Attributes() {
						segment.SetAttribute(attr.Name, attr.Value)
					}
					first = false
				}
				parent.InsertBefore(parent, paragraph, segment)
			}
			segment.AppendChild(segment, child)
		}
		child = next
	}
	parent.RemoveChild(parent, paragraph)
}

type videoRenderer struct{}

func (videoRenderer) RegisterFuncs(reg renderer.NodeRendererFuncRegisterer) {
	reg.Register(kindVideo, renderVideo)
}

func renderVideo(w util.BufWriter, _ []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
	if !entering {
		return ast.WalkContinue, nil
	}
	video := n.(*videoNode)
	_, _ = w.WriteString(`<figure class="` + videoFigureClass + `"><video controls playsinline preload="metadata" src="`)
	_, _ = w.Write(util.EscapeHTML(video.src))
	_, _ = w.WriteString(`"></video>`)
	if len(video.caption) > 0 {
		_, _ = w.WriteString(`<figcaption>`)
		html.DefaultWriter.Write(w, video.caption)
		_, _ = w.WriteString(`</figcaption>`)
	}
	_, _ = w.WriteString("</figure>\n")
	return ast.WalkContinue, nil
}
