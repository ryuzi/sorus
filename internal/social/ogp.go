// Package social は記事の拡散を支援する。純 Go（image・image/draw・golang.org/x/image）による
// 1200×630 の動的 OGP 画像の合成と、SNS 告知文の整形（X の文字数の計算・AI 未設定時のテンプレート文面）を提供する。
package social

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	"golang.org/x/image/vector"
)

// OGP 画像の大きさ（X・Facebook・LINE などが推奨する 1.91:1）。
const (
	OGPWidth  = 1200
	OGPHeight = 630
)

// Card の各項目の最大文字数。これより長い値は切り詰めてから描く。
const (
	maxTitleRunes       = 200
	maxDescriptionRunes = 200
	maxCategoryRunes    = 30
	maxSiteRunes        = 40
	maxFooterRunes      = 40
)

// fontGzip は日本語の描画に使う Noto Sans JP Bold のサブセット（fonts/README.md）。
//
//go:embed fonts/NotoSansJP-Bold-subset.ttf.gz
var fontGzip []byte

var (
	fontOnce   sync.Once
	parsedFont *opentype.Font
	fontErr    error
)

// loadFont は埋め込みフォントを初回だけ展開して解析する。*opentype.Font は並行に使ってよい（Face は不可）。
func loadFont() (*opentype.Font, error) {
	fontOnce.Do(func() {
		zr, err := gzip.NewReader(bytes.NewReader(fontGzip))
		if err != nil {
			fontErr = fmt.Errorf("social: open embedded font: %w", err)
			return
		}
		data, err := io.ReadAll(zr)
		if err != nil {
			fontErr = fmt.Errorf("social: read embedded font: %w", err)
			return
		}
		if parsedFont, err = opentype.Parse(data); err != nil {
			fontErr = fmt.Errorf("social: parse embedded font: %w", err)
		}
	})
	return parsedFont, fontErr
}

func newFace(f *opentype.Font, size float64) (font.Face, error) {
	return opentype.NewFace(f, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingNone})
}

// Card は OGP 画像に描く内容。
type Card struct {
	// Title は記事タイトル。3行（Description があれば2行）に収まる最大の文字サイズで、禁則処理をして折り返す。
	Title string
	// Description はタイトルの下に添える説明文（サイト全体の OGP 画像のサイトの説明など）。空なら出さない。
	// 2行に収まる最大の文字サイズで折り返し、収まらなければ省略記号で切る。
	Description string
	// Category はタイトルの上に出すカテゴリのバッジ。空ならバッジを出さない。背景の配色もカテゴリで決まる。
	Category string
	// ColorKey は配色を決める値。空なら Category（翻訳したカテゴリ名を出しても、同じカテゴリは同じ色にする）。
	ColorKey string
	// SiteName は左下に出すメディア名。頭文字をロゴマークにする。
	SiteName string
	// Footer は右下に添える補足（公開日など）。
	Footer string
	// Design は背景と配色のデザイン（DesignClean・DesignEditorial・DesignRich）。空や知らない値は DesignClean。
	Design string
	// Favicon はサイトのファビコン（PNG・JPEG・WebP をデコードしたもの）。ロゴマークや背景に使う。
	// nil（未設定・SVG や ICO・読めないとき）ならメディア名の頭文字のロゴマークとカテゴリの配色だけで描く。
	Favicon image.Image
	// FaviconHash は Favicon の内容から決まる識別子（ファイルの SHA-256 など）。キャッシュキーと ETag に含め、
	// ファビコンを替えたら別の画像になるようにする。Favicon が nil なら無視する。
	FaviconHash string
}

// OGP 画像のデザイン。基本設定（og_image_design）で選ぶ。
const (
	// DesignClean はカテゴリの配色のグラデーションに白いカードを重ねた標準のデザイン（既定）。
	DesignClean = "clean"
	// DesignEditorial はオフホワイトの紙面に、カテゴリの色の縦の線を引いた雑誌風のデザイン。
	DesignEditorial = "editorial"
	// DesignRich はファビコン（無ければカテゴリの配色）をぼかした背景に、すりガラス風の暗いパネルを重ねたデザイン。
	DesignRich = "rich"
)

// Designs は選べるデザインの一覧（管理画面に出す順）。
var Designs = []string{DesignClean, DesignEditorial, DesignRich}

// IsDesign は d が選べるデザインの名前かを返す。
func IsDesign(d string) bool {
	for _, v := range Designs {
		if d == v {
			return true
		}
	}
	return false
}

// NormalizeDesign は d を選べるデザインの名前にする。空や知らない値は DesignClean。
func NormalizeDesign(d string) string {
	if IsDesign(d) {
		return d
	}
	return DesignClean
}

// SiteCard はサイト全体の OGP 画像（トップページ・一覧・カテゴリ・検索のページで使う）の Card を返す。
// サイト名を大きく描き、その下にサイトの説明を添える。
func SiteCard(siteName, description string) Card {
	return Card{Title: siteName, Description: description, SiteName: siteName}
}

// normalized は空白を詰め、各項目を最大文字数で切り詰めた Card を返す。
func (c Card) normalized() Card {
	n := Card{
		Title:       clip(c.Title, maxTitleRunes),
		Description: clip(c.Description, maxDescriptionRunes),
		Category:    clip(c.Category, maxCategoryRunes),
		ColorKey:    clip(c.ColorKey, maxCategoryRunes),
		SiteName:    clip(c.SiteName, maxSiteRunes),
		Footer:      clip(c.Footer, maxFooterRunes),
		Design:      NormalizeDesign(c.Design),
		Favicon:     c.Favicon,
		FaviconHash: c.FaviconHash,
	}
	if n.Favicon == nil {
		n.FaviconHash = ""
	}
	return n
}

// key は Card の内容から決まるキャッシュキー。タイトルやカテゴリ名・デザイン・ファビコンが変われば別の画像になる。
// normalized の後に呼ぶ（Favicon が nil なら FaviconHash は空になっている）。
func (c Card) key() string {
	h := sha256.New()
	for _, s := range []string{c.Title, c.Description, c.Category, c.SiteName, c.Footer, c.Design, c.FaviconHash} {
		io.WriteString(h, s)
		h.Write([]byte{0})
	}
	if c.ColorKey != "" {
		io.WriteString(h, c.ColorKey)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// clip は連続する空白（改行を含む）を1つの半角空白にまとめ、max 文字を超える分を省略記号にする。
func clip(s string, max int) string {
	s = strings.Join(strings.FieldsFunc(s, unicode.IsSpace), " ")
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max-1]) + ellipsis
}

// palette は背景のグラデーションと、バッジ・ロゴの配色。
type palette struct {
	from, to color.RGBA
}

// palettes は落ち着いた濃色のグラデーション。カテゴリごとに固定で選ぶ。
var palettes = []palette{
	{from: rgb(0x1e1b4b), to: rgb(0x4f46e5)}, // インディゴ
	{from: rgb(0x0c2a43), to: rgb(0x0e7490)}, // ディープシー
	{from: rgb(0x3f0d24), to: rgb(0xbe123c)}, // ボルドー
	{from: rgb(0x052e2b), to: rgb(0x047857)}, // フォレスト
	{from: rgb(0x2e1065), to: rgb(0x7c3aed)}, // バイオレット
	{from: rgb(0x292524), to: rgb(0xb45309)}, // セピア
}

func rgb(v uint32) color.RGBA {
	return color.RGBA{R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v), A: 0xff}
}

// paletteFor はカテゴリ名から配色を選ぶ。同じカテゴリの記事は常に同じ配色になる。
func paletteFor(category string) palette {
	if category == "" {
		return palettes[0]
	}
	h := fnv.New32a()
	io.WriteString(h, category)
	return palettes[h.Sum32()%uint32(len(palettes))]
}

// レイアウト（px）。白いカードの内側に、カテゴリ・タイトル・区切り線・メディア名を上から並べる。
const (
	cardMargin   = 56
	cardRadius   = 32
	contentLeft  = 128
	contentRight = OGPWidth - 128
	contentTop   = 116
	badgeHeight  = 52
	badgeSize    = 26
	badgePadding = 24
	titleBottom  = 440
	dividerY     = 466
	footerCenter = 520
	logoRadius   = 22
	siteSize     = 28
	footerSize   = 24
	titleMaxLine = 3
	// titleLineHeight は行送り（文字サイズの倍率）。
	titleLineHeight = 1.4
	// descriptionMaxLine・descriptionLineHeight は説明文の行数の上限と行送り。descriptionGap はタイトルとの間隔（px）。
	// 説明文があるときのタイトルは titleMaxLineWithDescription 行まで。
	descriptionMaxLine          = 2
	descriptionLineHeight       = 1.5
	descriptionGap              = 28
	titleMaxLineWithDescription = 2
	// emTop・emCenter は和文の仮想ボディ（em ボックス）の上端・中心のベースラインからの高さ（文字サイズの倍率）。
	emTop    = 0.88
	emCenter = 0.38
)

// titleSizes はタイトルの文字サイズの候補（大きい順）。長いタイトルほど小さくして3行に収める。
var titleSizes = []float64{72, 66, 60, 56, 52, 48, 44, 40}

// descriptionSizes は説明文の文字サイズの候補（大きい順）。
var descriptionSizes = []float64{32, 30, 28, 26, 24}

var (
	white     = color.RGBA{0xff, 0xff, 0xff, 0xff}
	titleInk  = rgb(0x0f172a)
	mutedInk  = rgb(0x64748b)
	ruleColor = rgb(0xe2e8f0)
)

// Render は card を 1200×630 の OGP 画像に描く。並行に呼んでよい。
// 背景と配色は card.Design（clean・editorial・rich）で決まり、文字の並べ方（カテゴリ・タイトル・説明・区切り線・
// ロゴとメディア名・公開日）はどのデザインでも同じ。
func Render(card Card) (*image.RGBA, error) {
	f, err := loadFont()
	if err != nil {
		return nil, err
	}
	card = card.normalized()
	pal := paletteFor(cmp.Or(card.ColorKey, card.Category))
	img := image.NewRGBA(image.Rect(0, 0, OGPWidth, OGPHeight))

	var lay layout
	switch card.Design {
	case DesignEditorial:
		lay = drawEditorial(img, pal, card.Favicon)
	case DesignRich:
		lay = drawRich(img, pal, card.Favicon)
	default:
		lay = drawClean(img, pal)
	}
	return img, drawContent(img, f, card, lay)
}

// layout はデザインごとの文字の位置（px）と配色。背景を描いた後、drawContent がこれに従って文字を並べる。
type layout struct {
	left, right, top, titleBottom, dividerY, footerCenter int
	// ink はタイトル、muted は説明文と公開日、siteInk はメディア名、rule は区切り線の色。
	ink, muted, siteInk, rule color.Color
	// badgeBg・badgeInk はカテゴリのバッジの地と文字の色。logoBg は頭文字のロゴマークの地の色。
	badgeBg, badgeInk, logoBg color.Color
	// faviconPlate はファビコンの後ろに白い角丸の台を敷くか（暗い背景で、透過したファビコンを見失わないため）。
	faviconPlate bool
}

// drawContent は lay に従って、カテゴリ・タイトル（と説明文）・区切り線・ロゴとメディア名・公開日を描く。
func drawContent(img *image.RGBA, f *opentype.Font, card Card, lay layout) error {
	// 描けない文字（絵文字など、フォントに無い字）は豆腐（□）にせず取り除く。
	probe, err := newFace(f, siteSize)
	if err != nil {
		return err
	}
	defer probe.Close()
	title := printable(probe, card.Title)
	description := printable(probe, card.Description)
	category := printable(probe, card.Category)
	siteName := printable(probe, card.SiteName)
	footer := printable(probe, card.Footer)
	if title == "" {
		title = siteName
	}

	top := lay.top
	if category != "" {
		face, err := newFace(f, badgeSize)
		if err != nil {
			return err
		}
		category = fitWidth(face, category, fixed.I(lay.right-lay.left-2*badgePadding))
		w := measure(face, category).Ceil() + 2*badgePadding
		fillRoundedRect(img, lay.left, top, lay.left+w, top+badgeHeight, badgeHeight/2, lay.badgeBg)
		drawString(img, face, lay.left+badgePadding, baselineAt(top+badgeHeight/2, badgeSize), category, lay.badgeInk)
		face.Close()
		top += badgeHeight + 28
	}

	// タイトル（と説明文）: それぞれ収まる最大の文字サイズで折り返し、まとめて残りの領域の上下中央に置く。
	textWidth := fixed.I(lay.right - lay.left)
	sized := func(size float64) (font.Face, error) { return newFace(f, size) }
	maxLines := titleMaxLine
	if description != "" {
		maxLines = titleMaxLineWithDescription
	}
	face, size, lines, err := fitLines(title, titleSizes, maxLines, textWidth, sized)
	if err != nil {
		return err
	}
	defer face.Close()
	lineHeight := size * titleLineHeight
	blockHeight := float64(len(lines)-1)*lineHeight + size
	var (
		descFace  font.Face
		descSize  float64
		descLines []string
	)
	if description != "" {
		if descFace, descSize, descLines, err = fitLines(description, descriptionSizes, descriptionMaxLine, textWidth, sized); err != nil {
			return err
		}
		defer descFace.Close()
	}
	descTop := blockHeight + descriptionGap
	if len(descLines) > 0 {
		blockHeight = descTop + float64(len(descLines)-1)*descSize*descriptionLineHeight + descSize
	}
	y := float64(top) + (float64(lay.titleBottom-top)-blockHeight)/2
	for i, line := range lines {
		drawString(img, face, lay.left, int(y+emTop*size+float64(i)*lineHeight+0.5), line, lay.ink)
	}
	for i, line := range descLines {
		drawString(img, descFace, lay.left, int(y+descTop+emTop*descSize+float64(i)*descSize*descriptionLineHeight+0.5), line, lay.muted)
	}

	fillRect(img, image.Rect(lay.left, lay.dividerY, lay.right, lay.dividerY+2), lay.rule)

	// フッター: ロゴマーク（ファビコン、無ければメディア名の頭文字）とメディア名、右端に公開日など。
	if siteName != "" {
		logoX, logoY := lay.left, lay.footerCenter-logoRadius
		if card.Favicon != nil {
			drawFaviconLogo(img, card.Favicon, logoX, logoY, 2*logoRadius, lay.faviconPlate)
		} else {
			fillCircle(img, float64(logoX+logoRadius), float64(lay.footerCenter), logoRadius, lay.logoBg)
			initial, _ := utf8.DecodeRuneInString(siteName)
			face, err := newFace(f, 24)
			if err != nil {
				return err
			}
			iw := measure(face, string(initial)).Round()
			drawString(img, face, logoX+logoRadius-iw/2, baselineAt(lay.footerCenter, 24), string(initial), white)
			face.Close()
		}

		face, err := newFace(f, siteSize)
		if err != nil {
			return err
		}
		// 右端の公開日などと重ならないよう、メディア名の幅を抑える。
		nameLeft := lay.left + 2*logoRadius + 16
		name := fitWidth(face, siteName, fixed.I(lay.right-nameLeft-280))
		drawString(img, face, nameLeft, baselineAt(lay.footerCenter, siteSize), name, lay.siteInk)
		face.Close()
	}
	if footer != "" {
		face, err := newFace(f, footerSize)
		if err != nil {
			return err
		}
		w := measure(face, footer).Ceil()
		drawString(img, face, lay.right-w, baselineAt(lay.footerCenter, footerSize), footer, lay.muted)
		face.Close()
	}
	return nil
}

// EncodePNG は card を描いた PNG を返す。
func EncodePNG(card Card) ([]byte, error) {
	img, err := Render(card)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, fmt.Errorf("social: encode png: %w", err)
	}
	return buf.Bytes(), nil
}

// printable は face に字形の無い文字と制御文字を除き、空白を詰めた文字列を返す。
func printable(face font.Face, s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsSpace(r) {
			b.WriteRune(' ')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		if _, ok := face.GlyphAdvance(r); ok {
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// baselineAt は文字サイズ size の行を、高さ center に上下中央揃えで置くときのベースラインを返す。
func baselineAt(center int, size float64) int {
	return center + int(emCenter*size+0.5)
}

func drawString(dst *image.RGBA, face font.Face, x, baseline int, s string, c color.Color) {
	d := font.Drawer{Dst: dst, Src: image.NewUniform(c), Face: face, Dot: fixed.P(x, baseline)}
	d.DrawString(s)
}

// fillGradient は画像全体を左上の from から右下の to への線形グラデーションで塗る。
func fillGradient(img *image.RGBA, from, to color.RGBA) {
	b := img.Bounds()
	w, h := float64(b.Dx()), float64(b.Dy())
	// 対角線 (w, h) 方向への射影で 0〜1 の位置を求める。
	denom := w*w + h*h
	for y := 0; y < b.Dy(); y++ {
		row := img.Pix[y*img.Stride:]
		for x := 0; x < b.Dx(); x++ {
			t := (float64(x)*w + float64(y)*h) / denom
			i := 4 * x
			row[i+0] = lerp8(from.R, to.R, t)
			row[i+1] = lerp8(from.G, to.G, t)
			row[i+2] = lerp8(from.B, to.B, t)
			row[i+3] = 0xff
		}
	}
}

func lerp8(a, b uint8, t float64) uint8 {
	return uint8(float64(a) + (float64(b)-float64(a))*t + 0.5)
}

// fillRect は矩形 r を c で塗る（半透明の色は下に重ねる）。
func fillRect(img *image.RGBA, r image.Rectangle, c color.Color) {
	draw.Draw(img, r.Intersect(img.Bounds()), image.NewUniform(c), image.Point{}, draw.Over)
}

// fillPath は path で描いた図形を c で塗る（アンチエイリアス付き）。bounds は図形の外接矩形で、
// ラスタライザーはその大きさだけ確保する。path には外接矩形の左上を原点とする座標変換 pt が渡される。
func fillPath(img *image.RGBA, bounds image.Rectangle, c color.Color, path func(z *vector.Rasterizer, pt func(x, y float64) (float32, float32))) {
	r := bounds.Intersect(img.Bounds())
	if r.Empty() {
		return
	}
	z := vector.NewRasterizer(r.Dx(), r.Dy())
	ox, oy := float64(r.Min.X), float64(r.Min.Y)
	path(z, func(x, y float64) (float32, float32) { return float32(x - ox), float32(y - oy) })
	z.Draw(img, r, image.NewUniform(c), image.Point{})
}

// kappa は4本の3次ベジェ曲線で円を近似するときの制御点の比率。
const kappa = 0.5522847498

// addCircle は中心 (cx, cy)・半径 r の円をパスに加える。clockwise で向きを変える（輪の内側の穴に使う）。
func addCircle(z *vector.Rasterizer, pt func(x, y float64) (float32, float32), cx, cy, r float64, clockwise bool) {
	k := kappa * r
	s := 1.0
	if !clockwise {
		s = -1
	}
	cubic := func(x1, y1, x2, y2, x3, y3 float64) {
		ax, ay := pt(x1, y1)
		bx, by := pt(x2, y2)
		dx, dy := pt(x3, y3)
		z.CubeTo(ax, ay, bx, by, dx, dy)
	}
	mx, my := pt(cx+r, cy)
	z.MoveTo(mx, my)
	cubic(cx+r, cy+s*k, cx+k, cy+s*r, cx, cy+s*r)
	cubic(cx-k, cy+s*r, cx-r, cy+s*k, cx-r, cy)
	cubic(cx-r, cy-s*k, cx-k, cy-s*r, cx, cy-s*r)
	cubic(cx+k, cy-s*r, cx+r, cy-s*k, cx+r, cy)
	z.ClosePath()
}

func circleBounds(cx, cy, r float64) image.Rectangle {
	return image.Rect(int(cx-r)-1, int(cy-r)-1, int(cx+r)+2, int(cy+r)+2)
}

func fillCircle(img *image.RGBA, cx, cy, r float64, c color.Color) {
	fillPath(img, circleBounds(cx, cy, r), c, func(z *vector.Rasterizer, pt func(x, y float64) (float32, float32)) {
		addCircle(z, pt, cx, cy, r, true)
	})
}

// strokeCircle は半径 r・太さ width の輪を描く。外周と逆向きの内周で中を抜く。
func strokeCircle(img *image.RGBA, cx, cy, r, width float64, c color.Color) {
	fillPath(img, circleBounds(cx, cy, r+width/2), c, func(z *vector.Rasterizer, pt func(x, y float64) (float32, float32)) {
		addCircle(z, pt, cx, cy, r+width/2, true)
		addCircle(z, pt, cx, cy, r-width/2, false)
	})
}

// fillRoundedRect は角の半径 radius の角丸矩形を塗る。
func fillRoundedRect(img *image.RGBA, x0, y0, x1, y1, radius int, c color.Color) {
	fillPath(img, image.Rect(x0, y0, x1, y1), c, func(z *vector.Rasterizer, pt func(x, y float64) (float32, float32)) {
		addRoundedRect(z, pt, float64(x0), float64(y0), float64(x1), float64(y1), float64(radius), true)
	})
}

// strokeRoundedRect は角丸矩形の内側に沿った太さ width の枠線を描く。外周と逆向きの内周で中を抜く。
func strokeRoundedRect(img *image.RGBA, x0, y0, x1, y1, radius int, width float64, c color.Color) {
	fx0, fy0, fx1, fy1, r := float64(x0), float64(y0), float64(x1), float64(y1), float64(radius)
	fillPath(img, image.Rect(x0, y0, x1, y1), c, func(z *vector.Rasterizer, pt func(x, y float64) (float32, float32)) {
		addRoundedRect(z, pt, fx0, fy0, fx1, fy1, r, true)
		addRoundedRect(z, pt, fx0+width, fy0+width, fx1-width, fy1-width, max(r-width, 0), false)
	})
}

// addRoundedRect は角の半径 radius の角丸矩形をパスに加える。clockwise で向きを変える（枠の内側の穴に使う）。
func addRoundedRect(z *vector.Rasterizer, pt func(x, y float64) (float32, float32), fx0, fy0, fx1, fy1, radius float64, clockwise bool) {
	r := min(radius, (fx1-fx0)/2, (fy1-fy0)/2)
	k := kappa * r
	move := func(x, y float64) { px, py := pt(x, y); z.MoveTo(px, py) }
	line := func(x, y float64) { px, py := pt(x, y); z.LineTo(px, py) }
	cubic := func(x1, y1, x2, y2, x3, y3 float64) {
		ax, ay := pt(x1, y1)
		bx, by := pt(x2, y2)
		dx, dy := pt(x3, y3)
		z.CubeTo(ax, ay, bx, by, dx, dy)
	}
	if clockwise {
		move(fx0+r, fy0)
		line(fx1-r, fy0)
		cubic(fx1-r+k, fy0, fx1, fy0+r-k, fx1, fy0+r)
		line(fx1, fy1-r)
		cubic(fx1, fy1-r+k, fx1-r+k, fy1, fx1-r, fy1)
		line(fx0+r, fy1)
		cubic(fx0+r-k, fy1, fx0, fy1-r+k, fx0, fy1-r)
		line(fx0, fy0+r)
		cubic(fx0, fy0+r-k, fx0+r-k, fy0, fx0+r, fy0)
	} else {
		move(fx0+r, fy0)
		cubic(fx0+r-k, fy0, fx0, fy0+r-k, fx0, fy0+r)
		line(fx0, fy1-r)
		cubic(fx0, fy1-r+k, fx0+r-k, fy1, fx0+r, fy1)
		line(fx1-r, fy1)
		cubic(fx1-r+k, fy1, fx1, fy1-r+k, fx1, fy1-r)
		line(fx1, fy0+r)
		cubic(fx1, fy0+r-k, fx1-r+k, fy0, fx1-r, fy0)
	}
	z.ClosePath()
}
