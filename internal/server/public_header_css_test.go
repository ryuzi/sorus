package server

import (
	"strings"
	"testing"
)

// TestCenteredHeaderSearchFormNotStretched は、centered ヘッダーで検索フォームが縦に引き伸ばされないことを
// 確かめる（再現: .header-inner が flex-direction: column になると、横並び前提の
// .search-form { flex: 1 1 200px } の 200px が高さに効き、入力欄とボタンが約200pxに伸びていた。
// テーマ側に規則が無くても起きるため、基本CSS側で centered のとき flex を解除する）。
func TestCenteredHeaderSearchFormNotStretched(t *testing.T) {
	t.Parallel()
	css := publicCSS(t)
	body, ok := cssRuleBody(css, ".site-header--centered .search-form")
	if !ok {
		t.Fatal("public.css has no .site-header--centered .search-form rule (the base .search-form flex stretches it vertically in a centered header)")
	}
	if !strings.Contains(body, "flex: none") && !strings.Contains(body, "flex: 0 0 auto") {
		t.Errorf(".site-header--centered .search-form must reset the base flex (flex: none): %s", body)
	}
}
