package markdown

import (
	"slices"
	"strings"
	"testing"
)

// 描画のときに写真を選ぶギャラリーのタグは、必ず WrittenGalleryTags の中にある。
func TestWrittenGalleryTagsCoverRendering(t *testing.T) {
	const g = ":::gallery tag=\"学校\"\n:::\n"
	for name, text := range map[string]string{
		"なし":      "本文だけ。",
		"1つ":      "前の段落\n" + g + "後の段落",
		"指定":      ":::gallery tag=\"行事\" limit=\"4\" sort=\"oldest\" min_width=\"800\" year_filter=\"true\" layout=\"grid\"\n:::\n",
		"すべて":     ":::gallery tag=\"行事\" limit=\"all\" sort=\"random\"\n:::\n",
		"タグが無い":   ":::gallery\n![写真](/uploads/a.webp)\n:::\n",
		"空のタグ":    ":::gallery tag=\"  \"\n:::\n",
		"閉じていない":  ":::gallery tag=\"学校\"\n",
		"いくつも":    g + "\n:::gallery tag=\"行事\"\n:::\n\n" + g,
		"入れ子":     ":::gallery tag=\"外\"\n:::gallery tag=\"中\"\n:::\n:::\n",
		"コード":     "```\n" + g + "```\n\n~~~md\n" + g + "~~~\n\n`:::gallery tag=\"学校\"`\n",
		"字下げのコード": "段落\n\n    :::gallery tag=\"学校\"\n    :::\n",
		"図":       "```mermaid\n" + g + "```\n",
		"文の途中":    "文 :::gallery tag=\"学校\"\n:::\n",
		"HTML の中": "<div>\n" + g + "</div>\n\n<div>\n\n" + g + "\n</div>\n\n<!--\n" + g + "-->\n\n<pre>\n" + g + "</pre>\n",
		"箇条書きと引用": "- 項目\n\n  " + strings.ReplaceAll(g, "\n", "\n  ") + "\n> " + strings.ReplaceAll(g, "\n", "\n> ") + "\n",
		"注意書き":    "> [!NOTE]\n> " + strings.ReplaceAll(g, "\n", "\n> ") + "\n",
		"タブ":      ":::tabs\n:::tab[春]\n" + g + ":::\n:::tab[夏]\n```\n" + g + "```\n:::\n:::\n",
		"カード":     ":::cards\n### 見出し\n" + g + "---\n### 次\n" + g + ":::\n",
		"呼びかけ":    ":::cta\n" + g + "[申し込む](/apply)\n:::\n",
		"質問":      ":::faq\n### 質問\n" + g + "\n答え\n:::\n",
		"表と数式":    "| a | b |\n|---|---|\n| 1 | 2 |\n" + g + "\n$$\n" + g + "$$\n",
		"リンクの定義":  "[a]: https://example.com\n" + g + "[a]\n",
	} {
		t.Run(name, func(t *testing.T) {
			written := WrittenGalleryTags(text)
			if _, err := RenderWithGalleryQuery(text, func(q GalleryQuery) ([]GalleryImage, error) {
				if !slices.Contains(written, q.Tag) {
					t.Errorf("WrittenGalleryTags = %q, want %q in it", written, q.Tag)
				}
				return nil, nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
