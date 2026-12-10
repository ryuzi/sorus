package server

import (
	"strings"
	"testing"
	"unicode"

	"sorus/internal/mcp"
)

// 変更案の種類の名前は画面の言語で出す。英語の画面に日本語を出さない。
func TestProposalKindLabelFollowsLanguage(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"", mcp.ProposalTranslation, mcp.ProposalTranslationSync} {
		en := proposalKindLabel("en", kind)
		ja := proposalKindLabel("ja", kind)
		if en == ja {
			t.Errorf("kind %q: en and ja labels are identical: %q", kind, en)
		}
		if strings.IndexFunc(en, func(r rune) bool {
			return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r)
		}) >= 0 {
			t.Errorf("kind %q: English label contains Japanese: %q", kind, en)
		}
	}
}

// 保存した人が分からない（SavedBy が空）ときは「分かる」と判定しない。
func TestSavedByKnown(t *testing.T) {
	t.Parallel()
	if (editData{}).SavedByKnown() || (proposalView{}).SavedByKnown() {
		t.Error("empty SavedBy must be unknown")
	}
	if !(editData{SavedBy: "Aki"}).SavedByKnown() || !(proposalView{SavedBy: "Aki"}).SavedByKnown() {
		t.Error("named SavedBy must be known")
	}
}
