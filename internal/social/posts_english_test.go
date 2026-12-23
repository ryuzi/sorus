package social

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

// japanese は日本語の文字と、日本語の告知文だけで使う括弧・記号に一致する。
var japanese = regexp.MustCompile(`[\p{Hiragana}\p{Katakana}\p{Han}【】「」▼、。]`)

func english(summary string) PostInput {
	return PostInput{
		Lang: "en", Title: "Spring report", Category: "Campus Life", SiteName: "Aoba Robotics Club",
		URL: "https://example.ac.jp/en/articles/spring", Summary: summary,
	}
}

func TestTemplatePostsEnglish(t *testing.T) {
	in := english("Our team built a new robot arm this spring.")
	p := TemplatePosts(in)
	wantThread := []string{
		"Campus Life: Spring report\n\nOur team built a new robot arm this spring.\n\n#CampusLife #AobaRoboticsClub",
		"Read the full article:\n" + in.URL,
	}
	wantInstagram := "New article: Spring report\n\nOur team built a new robot arm this spring.\n\n" +
		"Read the full article via the link in our profile.\n\n#CampusLife #AobaRoboticsClub"
	wantLINE := "New article\n\n“Spring report”\nOur team built a new robot arm this spring.\n\nRead the article:\n" + in.URL
	if !slices.Equal(p.XThread, wantThread) {
		t.Errorf("x = %q", p.XThread)
	}
	if p.Instagram != wantInstagram {
		t.Errorf("instagram = %q", p.Instagram)
	}
	if p.LINE != wantLINE {
		t.Errorf("line = %q", p.LINE)
	}

	in.Category = ""
	if p = TemplatePosts(in); !strings.HasPrefix(p.XThread[0], "New article: Spring report\n\n") {
		t.Errorf("without category: %q", p.XThread[0])
	}
}

// 英語の文は単語の途中で切らない。X の上限は数え方を変えずに守る。
func TestEnglishPostsClipAtWordBoundaries(t *testing.T) {
	summary := strings.TrimSpace(strings.Repeat("Internationalization requires considerable perseverance. ", 40))
	words := map[string]bool{}
	for _, w := range strings.Fields(summary) {
		words[w] = true
	}
	// clipped は text の省略記号で終わる行が、summary の単語の切れ目で終わることを確かめる。
	clipped := func(label, text string) {
		t.Helper()
		found := false
		for _, line := range strings.Split(text, "\n") {
			head, ok := strings.CutSuffix(line, ellipsis)
			if !ok {
				continue
			}
			found = true
			if f := strings.Fields(head); len(f) == 0 || !words[f[len(f)-1]] {
				t.Errorf("%s is cut inside a word: %q", label, line)
			}
		}
		if !found {
			t.Errorf("%s was not clipped: %q", label, text)
		}
	}
	// 切る位置が単語のどこに当たっても単語の切れ目になるよう、前に置く長さをずらして確かめる。
	for shift := range 16 {
		in := english(strings.Repeat("a ", shift) + summary)
		words["a"] = true
		p := TemplatePosts(in)
		for _, post := range p.XThread {
			if n := XLength(post); n > XMaxLength {
				t.Errorf("x length %d > %d", n, XMaxLength)
			}
		}
		clipped("x", p.XThread[0])
		clipped("instagram", p.Instagram)
		clipped("line", p.LINE)
		ai := Finalize(Posts{XThread: []string{in.Summary}, LINE: in.Summary}, in)
		clipped("ai x", ai.XThread[0])
		clipped("ai line", ai.LINE)
	}
}

// AI の告知文に足すリンクの案内も英語にする。
func TestFinalizeEnglishLinks(t *testing.T) {
	in := english("")
	p := Finalize(Posts{XThread: []string{"A new robot arm"}, Instagram: "A new robot arm", LINE: "A new robot arm"}, in)
	if want := []string{"A new robot arm", "Read the full article:\n" + in.URL}; !slices.Equal(p.XThread, want) {
		t.Errorf("x = %q", p.XThread)
	}
	if p.LINE != "A new robot arm\n\nRead the article:\n"+in.URL {
		t.Errorf("line = %q", p.LINE)
	}
	long := Finalize(Posts{LINE: strings.Repeat("word ", 400) + in.URL}, in)
	if !strings.HasSuffix(long.LINE, ellipsis+"\n\nRead the article:\n"+in.URL) {
		t.Errorf("long line ends %q", long.LINE[len(long.LINE)-120:])
	}
	for _, s := range append(append(p.XThread, long.XThread...), p.Instagram, p.LINE, long.LINE) {
		if japanese.MatchString(s) {
			t.Errorf("Japanese remains: %q", s)
		}
	}
}

// 日本語（Lang が空か ja）の定型文は変わらない。
func TestTemplatePostsJapaneseWording(t *testing.T) {
	for _, lang := range []string{"", "ja"} {
		p := TemplatePosts(PostInput{Lang: lang, Title: "春の報告", Category: "研究", SiteName: "学生メディア",
			URL: "https://example.ac.jp/articles/haru", Summary: "新しい腕を作りました。"})
		got := strings.Join(append(slices.Clone(p.XThread), p.Instagram, p.LINE), "\n---\n")
		want := "【研究】春の報告\n\n新しい腕を作りました。\n\n#研究 #学生メディア\n---\n" +
			"記事の全文はこちらから読めます。\nhttps://example.ac.jp/articles/haru\n---\n" +
			"【記事】春の報告\n\n新しい腕を作りました。\n\n記事の全文はプロフィールのリンクから読めます。\n\n#研究 #学生メディア\n---\n" +
			"【新着】記事のお知らせ\n\n「春の報告」\n新しい腕を作りました。\n\n▼記事を読む\nhttps://example.ac.jp/articles/haru"
		if got != want {
			t.Errorf("lang %q = %q", lang, got)
		}
	}
}
