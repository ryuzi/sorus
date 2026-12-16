package social

import (
	"image"
	"image/color"
	"image/draw"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/vector"
)

// 3つのデザインの背景を描き、それぞれの文字の位置と配色（layout）を返す。どのデザインも、文字は無地に近い面
// （白いカード・オフホワイトの紙面・暗いすりガラスのパネル）の上に高いコントラストの色で描き、背景の明暗に
// 左右されずに読めるようにする。

// drawClean は標準のデザイン（DesignClean）の背景を描く。カテゴリの配色のグラデーションに半透明の円と輪を重ね、
// 白い角丸のカードを置く。文字はカードの上に濃い色で描く。
func drawClean(img *image.RGBA, pal palette) layout {
	fillGradient(img, pal.from, pal.to)
	fillCircle(img, 1110, 40, 250, color.NRGBA{0xff, 0xff, 0xff, 0x1c})
	strokeCircle(img, 1110, 40, 330, 2, color.NRGBA{0xff, 0xff, 0xff, 0x30})
	fillCircle(img, 70, 640, 170, color.NRGBA{0xff, 0xff, 0xff, 0x14})
	fillRoundedRect(img, cardMargin, cardMargin, OGPWidth-cardMargin, OGPHeight-cardMargin, cardRadius, white)
	return layout{
		left: contentLeft, right: contentRight, top: contentTop, titleBottom: titleBottom,
		dividerY: dividerY, footerCenter: footerCenter,
		ink: titleInk, muted: mutedInk, siteInk: pal.from, rule: ruleColor,
		badgeBg: pal.to, badgeInk: white, logoBg: pal.from,
	}
}

// エディトリアル（DesignEditorial）の配色と寸法。
var (
	paperColor     = rgb(0xfaf9f6)
	editorialMuted = rgb(0x57534e) // 紙面の上でコントラスト比 7:1 以上
	editorialRule  = rgb(0xe7e5e4)
	// editorialHairline は柱の極細の罫線。1px でも紙面の上で見失わない濃さにする。
	editorialHairline = rgb(0xd6d3d1)
)

const (
	editorialLeft = 112
	// editorialRuleY は紙面上部の柱の罫線（1px）の位置。editorialAccentWidth・editorialAccentHeight は
	// その左端に重ねる、カテゴリの色の短いアクセント線の幅と太さ。
	editorialRuleY        = 72
	editorialAccentWidth  = 72
	editorialAccentHeight = 4
	// editorialWatermark は右下に添えるファビコンの透かしの大きさ（px）と不透明度（0〜255）。
	editorialWatermark      = 360
	editorialWatermarkAlpha = 0x12
)

// drawEditorial は雑誌の紙面のようなデザイン（DesignEditorial）の背景を描く。全面をオフホワイトの紙面にし、
// 上部に本文の幅いっぱいの極細の罫線を柱のように引いて、その左端にだけカテゴリの色の短いアクセント線を重ねる。
// 文字は罫線から十分に離して置く。ファビコンがあれば右下にごく薄い透かしを添える（文字は常に濃い色で上に描く）。
func drawEditorial(img *image.RGBA, pal palette, favicon image.Image) layout {
	right := OGPWidth - editorialLeft
	fillRect(img, img.Bounds(), paperColor)
	fillRect(img, image.Rect(editorialLeft, editorialRuleY, right, editorialRuleY+1), editorialHairline)
	accentTop := editorialRuleY + 1 - editorialAccentHeight
	fillRect(img, image.Rect(editorialLeft, accentTop, editorialLeft+editorialAccentWidth, accentTop+editorialAccentHeight), pal.to)
	if favicon != nil {
		x0, y0 := OGPWidth-editorialWatermark+40, OGPHeight-editorialWatermark+40
		r := image.Rect(x0, y0, x0+editorialWatermark, y0+editorialWatermark)
		mark := scaleContain(favicon, editorialWatermark)
		draw.DrawMask(img, r, mark, image.Point{}, image.NewUniform(color.Alpha{editorialWatermarkAlpha}), image.Point{}, draw.Over)
	}
	return layout{
		left: editorialLeft, right: right, top: 120, titleBottom: 464,
		dividerY: 490, footerCenter: 548,
		ink: titleInk, muted: editorialMuted, siteInk: titleInk, rule: editorialRule,
		badgeBg: pal.to, badgeInk: white, logoBg: pal.from,
	}
}

// リッチ（DesignRich）の配色と寸法。
var (
	// richOverlayFrom・richOverlayTo は背景を暗くするグラデーションの左上と右下の色（濃紺の半透明）。
	richOverlayFrom = color.NRGBA{0x02, 0x06, 0x17, 0x66}
	richOverlayTo   = color.NRGBA{0x02, 0x06, 0x17, 0xa6}
	// richPanel はすりガラス風のパネルの地（濃紺、不透明度約 78%）、richPanelEdge はその縁のハイライト。
	richPanel     = color.NRGBA{0x0f, 0x17, 0x2a, 0xc8}
	richPanelEdge = color.NRGBA{0xff, 0xff, 0xff, 0x2e}
	richInk       = rgb(0xf8fafc)
	richMuted     = rgb(0xcbd5e1)
	richRule      = color.NRGBA{0xff, 0xff, 0xff, 0x33}
)

const (
	richPanelMargin = 64
	richPanelRadius = 28
	// richBlurWidth はファビコンをぼかすときに縮小する横幅（px）。縮小した画像をぼかしてから全面に拡大する。
	richBlurWidth  = 120
	richBlurRadius = 6
)

// drawRich はアンビエントなデザイン（DesignRich）の背景を描く。ファビコンがあれば全面に拡大して強くぼかし、
// 無ければカテゴリの配色の多層のグラデーションと光の輪を描く。どちらも暗いグラデーションを重ねてから、
// 中央にすりガラス風の暗いパネルを置き、文字はパネルの上に白に近い色で描く。
func drawRich(img *image.RGBA, pal palette, favicon image.Image) layout {
	if favicon != nil {
		drawAmbient(img, favicon, pal)
	} else {
		fillGradient(img, darken(pal.from, 0.45), pal.from)
		fillGlow(img, 1020, 90, 560, pal.to, 0xc0)
		fillGlow(img, 140, 600, 460, pal.to, 0x90)
		fillGlow(img, 640, 330, 380, pal.from, 0x60)
	}
	fillGradientOverlay(img, richOverlayFrom, richOverlayTo)
	strokeCircle(img, 1090, 70, 300, 2, color.NRGBA{0xff, 0xff, 0xff, 0x26})
	strokeCircle(img, 110, 600, 220, 2, color.NRGBA{0xff, 0xff, 0xff, 0x1a})

	m := richPanelMargin
	fillRoundedRect(img, m, m, OGPWidth-m, OGPHeight-m, richPanelRadius, richPanel)
	strokeRoundedRect(img, m, m, OGPWidth-m, OGPHeight-m, richPanelRadius, 1.5, richPanelEdge)
	return layout{
		left: contentLeft, right: contentRight, top: 112, titleBottom: 432,
		dividerY: 458, footerCenter: 512,
		ink: richInk, muted: richMuted, siteInk: richInk, rule: richRule,
		badgeBg: pal.to, badgeInk: white, logoBg: pal.to, faviconPlate: true,
	}
}

// drawAmbient はファビコンを画像全面に拡大（cover）して強くぼかし、サイトの色が溶け込んだ抽象的な背景にする。
// 透過したファビコンはカテゴリの配色の上に重ねる。縮小した画像をボックスブラーで3回ぼかし（ガウスぼかしの近似）、
// 滑らかに拡大する。
func drawAmbient(img *image.RGBA, favicon image.Image, pal palette) {
	w, h := richBlurWidth, richBlurWidth*OGPHeight/OGPWidth
	small := image.NewRGBA(image.Rect(0, 0, w, h))
	fillGradient(small, pal.from, pal.to)
	sb := favicon.Bounds()
	if sb.Dx() > 0 && sb.Dy() > 0 {
		// cover: 縦横比を保ったまま全面を覆うよう、はみ出す方向の中央を切り取る。
		src := sb
		if sb.Dx()*h > sb.Dy()*w {
			cw := sb.Dy() * w / h
			src.Min.X += (sb.Dx() - cw) / 2
			src.Max.X = src.Min.X + cw
		} else {
			ch := sb.Dx() * h / w
			src.Min.Y += (sb.Dy() - ch) / 2
			src.Max.Y = src.Min.Y + ch
		}
		xdraw.ApproxBiLinear.Scale(small, small.Bounds(), favicon, src, draw.Over, nil)
	}
	for range 3 {
		boxBlur(small, richBlurRadius)
	}
	xdraw.BiLinear.Scale(img, img.Bounds(), small, small.Bounds(), draw.Src, nil)
}

// boxBlur は img を半径 r のボックスブラーで横・縦の順にぼかす（端は端の画素を伸ばす）。
func boxBlur(img *image.RGBA, r int) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	tmp := make([]uint8, len(img.Pix))
	blur1D := func(src, dst []uint8, n, step, lines, lineStride int) {
		for l := 0; l < lines; l++ {
			base := l * lineStride
			for i := 0; i < n; i++ {
				var sum [4]int
				for k := -r; k <= r; k++ {
					j := min(max(i+k, 0), n-1)
					p := base + j*step
					for ch := 0; ch < 4; ch++ {
						sum[ch] += int(src[p+ch])
					}
				}
				p := base + i*step
				for ch := 0; ch < 4; ch++ {
					dst[p+ch] = uint8(sum[ch] / (2*r + 1))
				}
			}
		}
	}
	blur1D(img.Pix, tmp, w, 4, h, img.Stride)
	blur1D(tmp, img.Pix, h, img.Stride, w, 4)
}

// darken は c を黒に向けて t（0〜1）だけ暗くした色を返す。
func darken(c color.RGBA, t float64) color.RGBA {
	f := func(v uint8) uint8 { return uint8(float64(v)*(1-t) + 0.5) }
	return color.RGBA{f(c.R), f(c.G), f(c.B), 0xff}
}

// fillGlow は中心 (cx, cy)・半径 r の、中心ほど濃く外へ滑らかに消える光（不透明度 alpha の c）を重ねる。
func fillGlow(img *image.RGBA, cx, cy, r float64, c color.RGBA, alpha uint8) {
	rect := circleBounds(cx, cy, r).Intersect(img.Bounds())
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		for x := rect.Min.X; x < rect.Max.X; x++ {
			dx, dy := (float64(x)-cx)/r, (float64(y)-cy)/r
			d := dx*dx + dy*dy
			if d >= 1 {
				continue
			}
			t := (1 - d) * (1 - d) * float64(alpha) / 255
			i := img.PixOffset(x, y)
			img.Pix[i+0] = lerp8(img.Pix[i+0], c.R, t)
			img.Pix[i+1] = lerp8(img.Pix[i+1], c.G, t)
			img.Pix[i+2] = lerp8(img.Pix[i+2], c.B, t)
		}
	}
}

// fillGradientOverlay は左上の from から右下の to への半透明の線形グラデーションを画像全体に重ねる。
func fillGradientOverlay(img *image.RGBA, from, to color.NRGBA) {
	b := img.Bounds()
	w, h := float64(b.Dx()), float64(b.Dy())
	denom := w*w + h*h
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			t := (float64(x)*w + float64(y)*h) / denom
			a := (float64(from.A) + (float64(to.A)-float64(from.A))*t) / 255
			i := img.PixOffset(b.Min.X+x, b.Min.Y+y)
			img.Pix[i+0] = lerp8(img.Pix[i+0], lerp8(from.R, to.R, t), a)
			img.Pix[i+1] = lerp8(img.Pix[i+1], lerp8(from.G, to.G, t), a)
			img.Pix[i+2] = lerp8(img.Pix[i+2], lerp8(from.B, to.B, t), a)
		}
	}
}

// scaleContain は src を縦横比を保ったまま size×size の正方形に収めて（余白は透明）返す。
func scaleContain(src image.Image, size int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, size, size))
	sb := src.Bounds()
	if sb.Dx() <= 0 || sb.Dy() <= 0 {
		return dst
	}
	w, h := size, size
	if sb.Dx() > sb.Dy() {
		h = max(size*sb.Dy()/sb.Dx(), 1)
	} else {
		w = max(size*sb.Dx()/sb.Dy(), 1)
	}
	r := image.Rect((size-w)/2, (size-h)/2, (size-w)/2+w, (size-h)/2+h)
	xdraw.CatmullRom.Scale(dst, r, src, sb, draw.Src, nil)
	return dst
}

// faviconLogoRadius はロゴマークにしたファビコンの角丸の半径の、大きさに対する比率。
const faviconLogoRadius = 0.24

// drawFaviconLogo はファビコンを (x, y) から size×size の角丸の正方形に切り抜いて描く。plate なら白い角丸の台を
// 敷き、その内側に少し小さく描く（暗い背景でも透過したファビコンが見えるように）。
func drawFaviconLogo(img *image.RGBA, favicon image.Image, x, y, size int, plate bool) {
	radius := float64(size) * faviconLogoRadius
	inner := size
	if plate {
		fillRoundedRect(img, x, y, x+size, y+size, int(radius), white)
		inner = size - 8
	}
	off := (size - inner) / 2
	mark := scaleContain(favicon, inner)
	mask := image.NewAlpha(image.Rect(0, 0, inner, inner))
	z := vector.NewRasterizer(inner, inner)
	pt := func(px, py float64) (float32, float32) { return float32(px), float32(py) }
	addRoundedRect(z, pt, 0, 0, float64(inner), float64(inner), radius*float64(inner)/float64(size), true)
	z.Draw(mask, mask.Bounds(), image.Opaque, image.Point{})
	r := image.Rect(x+off, y+off, x+off+inner, y+off+inner)
	draw.DrawMask(img, r, mark, image.Point{}, mask, image.Point{}, draw.Over)
}
