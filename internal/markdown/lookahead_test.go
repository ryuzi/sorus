package markdown

import (
	"fmt"
	"strings"
	"testing"
)

// 閉じの ::: を先読みした後に読み取り位置を戻しても、先読みした行が今の行として残らないことを確かめる。
// 残ると、後続のパーサーが短い行を今の行の位置で切り出して panic したり、行の長さを取り違えて本文を失ったりする。

// 行頭に空白のある :::tabs の次の行が短くても panic せず、通常の段落として出力する。
func TestRender_IndentedTabsFollowedByShortLine(t *testing.T) {
	res := mustRender(t, "  :::tabs\nx")
	if want := "<p>:::tabs\nx</p>\n"; res.HTML != want {
		t.Errorf("got %q, want %q", res.HTML, want)
	}
}

// タブにならない :::tabs の行は、次の行が長くてもそのまま段落に残る。
func TestRender_NotTabsKeepsText(t *testing.T) {
	res := mustRender(t, ":::tabs\nabcdefghijklmnopqrstuvwxyz\n\n後ろの段落")
	want := "<p>:::tabs\nabcdefghijklmnopqrstuvwxyz</p>\n<p>後ろの段落</p>\n"
	if res.HTML != want {
		t.Errorf("got %q, want %q", res.HTML, want)
	}
}

// 閉じの ::: の行末に空白があり、開きの行より長くても panic せず、描画結果は空白が無いときと同じ。
func TestRender_LongCloseLine(t *testing.T) {
	for _, source := range []string{
		":::tabs\n:::tab[a]\n本文\n:::\n\n後ろの段落",
		":::gallery\n![a](/a.png)\n![b](/b.png)\n:::\n\n後ろの段落",
	} {
		padded := strings.Replace(source, "\n:::\n", "\n:::"+strings.Repeat(" ", 40)+"\n", 1)
		if got, want := mustRender(t, padded).HTML, mustRender(t, source).HTML; got != want {
			t.Errorf("%q: got\n%s\nwant\n%s", padded, got, want)
		}
	}
}

// ::: で始まる記法と、短い行・空白・タブ・行末なしのどの組み合わせでも panic しない。
func TestRender_FenceShortLinesDoNotPanic(t *testing.T) {
	openers := []string{":::tabs", ":::tab[a]", ":::gallery", ":::cta", ":::faq", ":::q[a]", ":::cards", ":::card"}
	prefixes := []string{"", " ", "  ", "   ", "    ", "\t", "  \t", "> ", ">\t", "- ", "-\t"}
	lines := []string{"", " ", "  ", "\t", "x", " x", ":", "::", ":::", "  :::", "\t:::", ":::tab[a]", ":::q[a]", "---", "```", ">", "-"}
	for _, opener := range openers {
		for _, prefix := range prefixes {
			for _, first := range lines {
				for _, second := range lines {
					source := prefix + opener + "\n" + first + "\n" + second
					for _, s := range []string{prefix + opener, source, source + "\n"} {
						if err := renderWithoutPanic(s); err != nil {
							t.Fatalf("%q: %v", s, err)
						}
					}
				}
			}
		}
	}
}

func renderWithoutPanic(source string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	_, err = Render(source)
	return err
}
