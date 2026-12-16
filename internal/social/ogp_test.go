package social

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
)

func testFace(t *testing.T, size float64) font.Face {
	t.Helper()
	f, err := loadFont()
	if err != nil {
		t.Fatalf("loadFont: %v", err)
	}
	face, err := newFace(f, size)
	if err != nil {
		t.Fatalf("newFace: %v", err)
	}
	t.Cleanup(func() { face.Close() })
	return face
}

func TestEmbeddedFontHasJapaneseGlyphs(t *testing.T) {
	face := testFace(t, 10)
	for _, r := range "あア亜漢字、。「」ー々ＡａＺ0123456789AZaz…—𠮟" {
		if _, ok := face.GlyphAdvance(r); !ok {
			t.Errorf("embedded font has no glyph for %q (U+%04X)", r, r)
		}
	}
	// 和文は全角（1em）幅。折り返しのテストはこの前提で幅を決める。
	if adv, _ := face.GlyphAdvance('あ'); adv != fixed.I(10) {
		t.Errorf("advance of あ at 10px = %v, want 10px", adv)
	}
}

func TestWrapTextKinsoku(t *testing.T) {
	face := testFace(t, 10)
	// 1行5文字。「、」は行頭に置けないため、前の「お」と一緒に次の行へ送る（追い出し）。
	got := wrapText(face, "あいうえお、かきくけこ", fixed.I(50))
	want := []string{"あいうえ", "お、かきく", "けこ"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("wrap = %q, want %q", got, want)
	}

	// 開き括弧は行末に置かず、次の文字と一緒に送る。
	got = wrapText(face, "あいうえ「かきくけこ」", fixed.I(50))
	want = []string{"あいうえ", "「かきくけ", "こ」"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("wrap = %q, want %q", got, want)
	}

	text := "学生記者が「春の図書館」で出会った一冊。読書会（参加無料）は、毎週金曜日に開催！ぜひ来てください。"
	for _, width := range []int{40, 50, 60, 70, 80, 90, 130} {
		lines := wrapText(face, text, fixed.I(width))
		if strings.Join(lines, "") != text {
			t.Errorf("width %d: lines %q do not reconstruct the text", width, lines)
		}
		for i, line := range lines {
			first, _ := utf8.DecodeRuneInString(line)
			last, _ := utf8.DecodeLastRuneInString(line)
			if i > 0 && strings.ContainsRune(noLineStart, first) {
				t.Errorf("width %d: line %d %q starts with a no-line-start character", width, i, line)
			}
			if i < len(lines)-1 && strings.ContainsRune(noLineEnd, last) {
				t.Errorf("width %d: line %d %q ends with a no-line-end character", width, i, line)
			}
		}
	}
}

func TestWrapTextKeepsLatinWords(t *testing.T) {
	face := testFace(t, 20)
	text := "Open campus 2026 with AIと学生メディア"
	lines := wrapText(face, text, fixed.I(160))
	if len(lines) < 2 {
		t.Fatalf("lines = %q, want wrapping", lines)
	}
	words := map[string]bool{"Open": true, "campus": true, "2026": true, "with": true, "AI": true}
	for _, line := range lines {
		if strings.HasPrefix(line, " ") || strings.HasSuffix(line, " ") {
			t.Errorf("line %q has leading/trailing space", line)
		}
		for _, f := range strings.Fields(line) {
			if w := strings.TrimRight(f, "と学生メディア"); w != "" && !words[w] {
				t.Errorf("word %q was split across lines: %q", f, lines)
			}
		}
		if measure(face, line) > fixed.I(160) {
			t.Errorf("line %q overflows", line)
		}
	}

	// 1行に収まらない長い単語（URL など）は文字単位で折り返す。
	long := "https://example.ac.jp/a/very/long/path/that/never/fits"
	lines = wrapText(face, long, fixed.I(120))
	if len(lines) < 2 || strings.Join(lines, "") != long {
		t.Errorf("long word lines = %q", lines)
	}
	for _, line := range lines {
		if measure(face, line) > fixed.I(120) {
			t.Errorf("line %q overflows", line)
		}
	}
}

func TestFitLinesShrinksThenTruncates(t *testing.T) {
	f, _ := loadFont()
	newF := func(size float64) (font.Face, error) { return newFace(f, size) }
	width := fixed.I(contentRight - contentLeft)

	face, size, lines, err := fitLines("短いタイトル", titleSizes, titleMaxLine, width, newF)
	if err != nil {
		t.Fatal(err)
	}
	face.Close()
	if size != titleSizes[0] || len(lines) != 1 {
		t.Errorf("short title: size %v lines %q, want largest size on one line", size, lines)
	}

	medium := strings.Repeat("学生メディアの記事タイトル", 4)
	face, size, lines, err = fitLines(medium, titleSizes, titleMaxLine, width, newF)
	if err != nil {
		t.Fatal(err)
	}
	face.Close()
	if size >= titleSizes[0] || len(lines) > titleMaxLine || strings.Join(lines, "") != medium {
		t.Errorf("medium title: size %v lines %q, want a smaller size without truncation", size, lines)
	}

	long := strings.Repeat("とても長いタイトルが続きます。", 20)
	face, size, lines, err = fitLines(long, titleSizes, titleMaxLine, width, newF)
	if err != nil {
		t.Fatal(err)
	}
	defer face.Close()
	if size != titleSizes[len(titleSizes)-1] || len(lines) != titleMaxLine {
		t.Fatalf("long title: size %v, %d lines, want smallest size and %d lines", size, len(lines), titleMaxLine)
	}
	if last := lines[len(lines)-1]; !strings.HasSuffix(last, ellipsis) || measure(face, last) > width {
		t.Errorf("last line %q should end with an ellipsis and fit", last)
	}
}

func TestRenderOGPImage(t *testing.T) {
	card := Card{Title: "文学部の学生が「春の図書館」で出会った一冊", Category: "キャンパスライフ", SiteName: "学生メディア", Footer: "2026.10.20"}
	data, err := EncodePNG(card)
	if err != nil {
		t.Fatalf("EncodePNG: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if b := img.Bounds(); b.Dx() != OGPWidth || b.Dy() != OGPHeight {
		t.Fatalf("size = %v, want %dx%d", b, OGPWidth, OGPHeight)
	}
	// 背景はカテゴリの配色のグラデーション（左上が from、右下が to に近い）、中央は白いカード。
	pal := paletteFor(card.Category)
	if c := color.RGBAModel.Convert(img.At(2, 2)).(color.RGBA); !near(c, pal.from, 12) {
		t.Errorf("top-left = %v, want near %v", c, pal.from)
	}
	if c := color.RGBAModel.Convert(img.At(OGPWidth-cardMargin-cardRadius, OGPHeight-3)).(color.RGBA); !near(c, pal.to, 24) {
		t.Errorf("bottom-right = %v, want near %v", c, pal.to)
	}
	if c := color.RGBAModel.Convert(img.At(OGPWidth/2, 100)).(color.RGBA); c != white {
		t.Errorf("card background = %v, want white", c)
	}
	// タイトル領域に濃い文字が描かれている。
	dark := 0
	for y := contentTop + badgeHeight; y < titleBottom; y++ {
		for x := contentLeft; x < contentRight; x++ {
			if c := color.RGBAModel.Convert(img.At(x, y)).(color.RGBA); c.R < 0x40 && c.G < 0x40 && c.B < 0x60 {
				dark++
			}
		}
	}
	if dark < 5000 {
		t.Errorf("title area has only %d dark pixels; title was not drawn", dark)
	}
}

// countInk は画像の矩形 (x0, y0)-(x1, y1) のうち、色 ink に近い画素の数を返す。
func countInk(t *testing.T, data []byte, x0, y0, x1, y1 int, ink color.RGBA) int {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	n := 0
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			if near(color.RGBAModel.Convert(img.At(x, y)).(color.RGBA), ink, 16) {
				n++
			}
		}
	}
	return n
}

// サイト全体の OGP 画像は、サイト名の下にサイトの説明を淡い色で描く。説明が無ければ説明の色の文字は無い。
func TestRenderSiteCardDrawsDescription(t *testing.T) {
	const name = "学生メディア ふみづき"
	withDesc, err := EncodePNG(SiteCard(name, "大学の今を、学生記者が伝えるキャンパスニュースサイト。研究・サークル・就活の話題を毎週お届けします。"))
	if err != nil {
		t.Fatalf("EncodePNG: %v", err)
	}
	withoutDesc, err := EncodePNG(SiteCard(name, ""))
	if err != nil {
		t.Fatalf("EncodePNG: %v", err)
	}
	if got := countInk(t, withDesc, contentLeft, contentTop, contentRight, titleBottom, mutedInk); got < 3000 {
		t.Errorf("site card with a description has only %d muted pixels in the text area; description was not drawn", got)
	}
	if got := countInk(t, withoutDesc, contentLeft, contentTop, contentRight, titleBottom, mutedInk); got > 200 {
		t.Errorf("site card without a description has %d muted pixels in the text area", got)
	}
	if got := countInk(t, withDesc, contentLeft, contentTop, contentRight, titleBottom, titleInk); got < 3000 {
		t.Errorf("site card has only %d dark pixels in the text area; site name was not drawn", got)
	}
	// 説明文は画像の内容を変えるため、ETag（キャッシュキー）も変わる。
	if ETag(SiteCard(name, "a")) == ETag(SiteCard(name, "b")) || ETag(SiteCard(name, "")) == ETag(Card{Title: name}) {
		t.Error("ETag does not depend on the description or site name")
	}
}

// 説明文が長くても2行に収め、タイトルも2行までにして、区切り線より上に収める。
func TestRenderLongDescriptionStaysAboveDivider(t *testing.T) {
	long := strings.Repeat("とても長いサイトの説明文です。", 20)
	data, err := EncodePNG(Card{Title: strings.Repeat("長いサイト名", 10), Description: long, SiteName: "学生メディア"})
	if err != nil {
		t.Fatalf("EncodePNG: %v", err)
	}
	// 区切り線とフッターの間（区切り線の下からロゴの上まで）に文字が無い。
	if got := countInk(t, data, contentLeft+2*logoRadius+300, dividerY+4, contentRight, footerCenter-logoRadius, titleInk); got > 0 {
		t.Errorf("%d title pixels below the divider", got)
	}
	if got := countInk(t, data, contentLeft, dividerY+4, contentRight, footerCenter-logoRadius, mutedInk); got > 0 {
		t.Errorf("%d description pixels below the divider", got)
	}
}

func near(a, b color.RGBA, tol int) bool {
	d := func(x, y uint8) bool { v := int(x) - int(y); return v <= tol && v >= -tol }
	return d(a.R, b.R) && d(a.G, b.G) && d(a.B, b.B)
}

func TestPrintableDropsMissingGlyphs(t *testing.T) {
	face := testFace(t, 20)
	if got := printable(face, "新歓　2026\tキャンパス\x00ツアー"); got != "新歓 2026 キャンパスツアー" {
		t.Errorf("printable = %q", got)
	}
}

func TestPaletteIsStablePerCategory(t *testing.T) {
	if paletteFor("研究") != paletteFor("研究") {
		t.Error("palette differs for the same category")
	}
	if paletteFor("") != palettes[0] {
		t.Error("empty category should use the default palette")
	}
	seen := map[palette]bool{}
	for _, c := range []string{"研究", "キャンパスライフ", "サークル", "就活", "国際", "インタビュー", "イベント", "コラム"} {
		seen[paletteFor(c)] = true
	}
	if len(seen) < 3 {
		t.Errorf("categories map to only %d palettes", len(seen))
	}
}

func TestGeneratorCachesAndEvicts(t *testing.T) {
	g, err := NewGenerator(2)
	if err != nil {
		t.Fatal(err)
	}
	var renders atomic.Int32
	g.render = func(c Card) ([]byte, error) {
		renders.Add(1)
		return []byte("png:" + c.Title), nil
	}
	get := func(title string) (string, string) {
		t.Helper()
		b, etag, err := g.PNG(Card{Title: title, SiteName: "学生メディア"})
		if err != nil {
			t.Fatal(err)
		}
		return string(b), etag
	}
	a1, etagA := get("A")
	if etagA != ETag(Card{Title: "A", SiteName: "学生メディア"}) {
		t.Errorf("PNG etag %s differs from ETag()", etagA)
	}
	a2, etagA2 := get("  A ") // 空白の違いは同じ画像
	if a1 != "png:A" || a2 != a1 || etagA != etagA2 || renders.Load() != 1 {
		t.Fatalf("second request should hit the cache: %q %q renders=%d", a1, a2, renders.Load())
	}
	if !strings.HasPrefix(etagA, `"`) || !strings.HasSuffix(etagA, `"`) {
		t.Errorf("etag %s is not quoted", etagA)
	}
	if _, etagB := get("B"); etagB == etagA {
		t.Error("different cards share an etag")
	}
	get("A") // A を最近使ったものにする
	get("C") // 上限2枚: 最も古い B を捨てる
	if g.Len() != 2 {
		t.Errorf("cache len = %d, want 2", g.Len())
	}
	before := renders.Load()
	get("A")
	if renders.Load() != before {
		t.Error("A should still be cached")
	}
	get("B")
	if renders.Load() != before+1 {
		t.Error("B should have been evicted and re-rendered")
	}
}

func TestGeneratorDeduplicatesConcurrentRenders(t *testing.T) {
	g, err := NewGenerator(10)
	if err != nil {
		t.Fatal(err)
	}
	var renders atomic.Int32
	release := make(chan struct{})
	g.render = func(c Card) ([]byte, error) {
		renders.Add(1)
		<-release
		return []byte("png"), nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b, _, err := g.PNG(Card{Title: "同時アクセス"}); err != nil || string(b) != "png" {
				t.Errorf("PNG = %q, %v", b, err)
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if n := renders.Load(); n != 1 {
		t.Errorf("rendered %d times, want 1", n)
	}
}

func TestGeneratorDoesNotCacheErrors(t *testing.T) {
	g, err := NewGenerator(10)
	if err != nil {
		t.Fatal(err)
	}
	fail := true
	g.render = func(Card) ([]byte, error) {
		if fail {
			return nil, errors.New("boom")
		}
		return []byte("ok"), nil
	}
	if _, _, err := g.PNG(Card{Title: "x"}); err == nil {
		t.Fatal("want error")
	}
	fail = false
	if b, _, err := g.PNG(Card{Title: "x"}); err != nil || string(b) != "ok" {
		t.Fatalf("retry = %q, %v", b, err)
	}
}

func TestGeneratorCachedResponseIsFast(t *testing.T) {
	g, err := NewGenerator(DefaultCacheSize)
	if err != nil {
		t.Fatal(err)
	}
	card := Card{Title: "キャッシュの速度", Category: "研究", SiteName: "学生メディア"}
	if _, _, err := g.PNG(card); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for i := 0; i < 1000; i++ {
		if _, _, err := g.PNG(card); err != nil {
			t.Fatal(err)
		}
	}
	// 仕様の目標（応答 10ms 未満）に対して、キャッシュ命中は1回あたりマイクロ秒単位で返る。
	if per := time.Since(start) / 1000; per > time.Millisecond {
		t.Errorf("cached PNG took %v per call", per)
	}
}

func BenchmarkRender(b *testing.B) {
	card := Card{Title: "文学部の学生が「春の図書館」で出会った一冊", Category: "キャンパスライフ", SiteName: "学生メディア", Footer: "2026.10.20"}
	for i := 0; i < b.N; i++ {
		if _, err := EncodePNG(Card{Title: fmt.Sprint(card.Title, i), Category: card.Category, SiteName: card.SiteName}); err != nil {
			b.Fatal(err)
		}
	}
}

// testFavicon は左半分が橙・右半分が水色の 64×64 のファビコン。
func testFavicon() *image.RGBA {
	fav := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			c := color.RGBA{0xf5, 0x9e, 0x0b, 0xff}
			if x >= 32 {
				c = color.RGBA{0x38, 0xbd, 0xf8, 0xff}
			}
			fav.SetRGBA(x, y, c)
		}
	}
	return fav
}

// 3つのデザインすべてで、ファビコンの有無・長いタイトルにかかわらず 1200×630 の PNG を描き、デザインと
// ファビコンの違いで画像と ETag が変わる。
func TestRenderDesigns(t *testing.T) {
	fav := testFavicon()
	titles := map[string]string{
		"short": "春の図書館",
		"long":  strings.Repeat("学生記者が「春の図書館」で出会った一冊について長く語る記事のタイトル。", 6),
	}
	seenPNG := map[string]string{}
	seenETag := map[string]string{}
	for _, design := range Designs {
		for _, withFav := range []bool{false, true} {
			for name, title := range titles {
				card := Card{Title: title, Category: "キャンパスライフ", SiteName: "学生メディア", Footer: "2026.10.20", Design: design}
				if withFav {
					card.Favicon, card.FaviconHash = fav, "fav1"
				}
				data, err := EncodePNG(card)
				if err != nil {
					t.Fatalf("%s/%v/%s: EncodePNG: %v", design, withFav, name, err)
				}
				img, err := png.Decode(bytes.NewReader(data))
				if err != nil {
					t.Fatalf("decode: %v", err)
				}
				if b := img.Bounds(); b.Dx() != OGPWidth || b.Dy() != OGPHeight {
					t.Fatalf("%s: size = %v", design, b)
				}
				id := fmt.Sprintf("%s/%v/%s", design, withFav, name)
				if prev, ok := seenPNG[string(data)]; ok {
					t.Errorf("%s draws the same image as %s", id, prev)
				}
				seenPNG[string(data)] = id
				etag := ETag(card)
				if prev, ok := seenETag[etag]; ok {
					t.Errorf("%s has the same ETag as %s", id, prev)
				}
				seenETag[etag] = id
			}
		}
	}
	// ファビコンを替えれば（ハッシュが変われば）ETag も変わる。ファビコンが無ければハッシュは無視する。
	base := Card{Title: "a", Design: DesignRich, Favicon: fav, FaviconHash: "fav1"}
	other := base
	other.FaviconHash = "fav2"
	if ETag(base) == ETag(other) {
		t.Error("ETag does not depend on the favicon hash")
	}
	if ETag(Card{Title: "a", FaviconHash: "x"}) != ETag(Card{Title: "a"}) {
		t.Error("FaviconHash without a favicon changes the ETag")
	}
	// 空や知らないデザインは clean と同じ。
	if ETag(Card{Title: "a"}) != ETag(Card{Title: "a", Design: DesignClean}) ||
		ETag(Card{Title: "a", Design: "neon"}) != ETag(Card{Title: "a", Design: DesignClean}) {
		t.Error("empty or unknown design is not normalized to clean")
	}
}

func TestNormalizeDesign(t *testing.T) {
	for in, want := range map[string]string{"": DesignClean, "clean": DesignClean, "editorial": DesignEditorial, "rich": DesignRich, "Rich": DesignClean, "x": DesignClean} {
		if got := NormalizeDesign(in); got != want {
			t.Errorf("NormalizeDesign(%q) = %q, want %q", in, got, want)
		}
	}
}

// 文字の下地: どのデザインでもタイトルは下地と高いコントラストで描く。リッチはファビコンが白一色でも、パネルの
// 地は暗く、タイトルは白に近い色で描く。
func TestRenderDesignsKeepTextReadable(t *testing.T) {
	whiteFav := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for i := range whiteFav.Pix {
		whiteFav.Pix[i] = 0xff
	}
	cases := []struct {
		design string
		ink    color.RGBA
		// bg は文字の無いパネル（カード・紙面）の地を調べる点。
		bgX, bgY int
	}{
		{DesignClean, titleInk, OGPWidth / 2, 90},
		{DesignEditorial, titleInk, OGPWidth / 2, 40},
		{DesignRich, richInk, OGPWidth / 2, 90},
	}
	for _, tc := range cases {
		card := Card{Title: "春の図書館で出会った一冊", SiteName: "学生メディア", Design: tc.design, Favicon: whiteFav, FaviconHash: "white"}
		data, err := EncodePNG(card)
		if err != nil {
			t.Fatalf("%s: %v", tc.design, err)
		}
		img, _ := png.Decode(bytes.NewReader(data))
		bg := color.RGBAModel.Convert(img.At(tc.bgX, tc.bgY)).(color.RGBA)
		if r := contrast(bg, tc.ink); r < 7 {
			t.Errorf("%s: contrast between text %v and background %v = %.1f, want >= 7", tc.design, tc.ink, bg, r)
		}
		if got := countInk(t, data, contentLeft, 112, contentRight, titleBottom, tc.ink); got < 3000 {
			t.Errorf("%s: only %d title pixels", tc.design, got)
		}
	}
}

// contrast は WCAG のコントラスト比を返す。
func contrast(a, b color.RGBA) float64 {
	lum := func(c color.RGBA) float64 {
		ch := func(v uint8) float64 {
			s := float64(v) / 255
			if s <= 0.03928 {
				return s / 12.92
			}
			return math.Pow((s+0.055)/1.055, 2.4)
		}
		return 0.2126*ch(c.R) + 0.7152*ch(c.G) + 0.0722*ch(c.B)
	}
	la, lb := lum(a), lum(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}
