package markdown

import "strings"

// WrittenGalleryTags は、本文 mdText の :::gallery の行に書かれているタグを返す。本文を解析しないため描画よりずっと速いが、コードブロックの
// 中の記法なども含む。描画するギャラリーのタグは、必ずこの中にある。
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
