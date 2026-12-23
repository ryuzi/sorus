package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/gen2brain/webp"

	"sorus/internal/social"
	"sorus/static"
)

const (
	// settingOGImageDesign は自動生成の OGP 画像のデザイン（social.DesignClean・DesignEditorial・DesignRich）を
	// 保存する settings のキー。未設定や知らない値は social.DesignClean。
	settingOGImageDesign = "og_image_design"
	// ogFaviconMaxSide は OGP 画像に使うファビコンの縦・横の上限（px）。これより大きい画像はデコードせずに使わない。
	ogFaviconMaxSide = 2048
)

// ogImageDesign は保存済みの OGP 画像のデザイン。
func (s *Server) ogImageDesign() string {
	return social.NormalizeDesign(s.getSetting(settingOGImageDesign, ""))
}

// ogFaviconCache は最後に読んだファビコンの状態（ogFaviconSource の key）と、デコードした画像・内容のハッシュ。
// key にはアップロードしたファイルの大きさと更新時刻を含めるため、同じ URL でもファイルを置き直したり消したり
// すれば読み直す。読めなかった結果も、そのときのファイルの状態とともに覚える。
type ogFaviconCache struct {
	mu   sync.Mutex
	key  string
	img  image.Image
	hash string
	ok   bool
}

// ogImageFavicon は今のファビコン（s.favicon）を OGP 画像に描くためにデコードして、画像と内容のハッシュを返す。
// PNG・JPEG・WebP だけを使い、SVG・ICO・ファイルが無いとき（公開サーバーにファビコンを送っていないときなど）・
// 読めないときは nil と空文字を返す（OGP 画像は頭文字のロゴマークとカテゴリの配色で描く）。
func (s *Server) ogImageFavicon() (image.Image, string) {
	u, _ := s.favicon()
	key, open := s.ogFaviconSource(u)
	c := &s.ogFavicon
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ok && c.key == key {
		return c.img, c.hash
	}
	c.key, c.ok = key, true
	c.img, c.hash = nil, ""
	data, ok := readOGFavicon(open)
	if !ok {
		return nil, ""
	}
	img, ok := decodeOGFavicon(data)
	if !ok {
		return nil, ""
	}
	sum := sha256.Sum256(data)
	c.img, c.hash = img, hex.EncodeToString(sum[:8])
	return c.img, c.hash
}

// ogFaviconSource はファビコンの URL u の今の状態を表す key と、そのファイルを開く関数を返す。アップロードした
// もの（/uploads/favicon-*）は UploadDir のファイルで、key に大きさと更新時刻を含める（ファイルが無ければ open は
// nil）。同梱のもの（/static/...）は埋め込みのファイルで、変わらないため key は URL だけ。ラスタ画像の拡張子で
// ないとき・パスが不正なときは open が nil。
func (s *Server) ogFaviconSource(u string) (key string, open func() (io.ReadCloser, error)) {
	switch strings.ToLower(path.Ext(u)) {
	case ".png", ".jpg", ".jpeg", ".webp":
	default:
		return u, nil
	}
	if name, ok := strings.CutPrefix(u, UploadURLPrefix); ok {
		if !strings.HasPrefix(name, faviconFilePrefix) || name != filepath.Base(name) {
			return u, nil
		}
		file := filepath.Join(s.cfg.UploadDir, name)
		fi, err := os.Stat(file)
		if err != nil || !fi.Mode().IsRegular() {
			return u + "\x00missing", nil
		}
		return u + "\x00" + strconv.FormatInt(fi.Size(), 10) + "\x00" + strconv.FormatInt(fi.ModTime().UnixNano(), 10),
			func() (io.ReadCloser, error) { return os.Open(file) }
	}
	if name, ok := strings.CutPrefix(u, "/static/"); ok && fs.ValidPath(name) {
		return u, func() (io.ReadCloser, error) { return static.FS.Open(name) }
	}
	return u, nil
}

// readOGFavicon は open で開いたファビコンのファイルを読む。open が nil のとき・読めないとき・MaxFaviconSize を
// 超えるときは false。
func readOGFavicon(open func() (io.ReadCloser, error)) ([]byte, bool) {
	if open == nil {
		return nil, false
	}
	r, err := open()
	if err != nil {
		return nil, false
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, MaxFaviconSize+1))
	if err != nil || len(data) > MaxFaviconSize {
		return nil, false
	}
	return data, true
}

// decodeOGFavicon は PNG・JPEG・WebP のファビコンをデコードする。形式は内容から判定し、大きすぎる画像は使わない。
func decodeOGFavicon(data []byte) (image.Image, bool) {
	var (
		decodeConfig func(io.Reader) (image.Config, error)
		decode       func(io.Reader) (image.Image, error)
	)
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		decodeConfig, decode = png.DecodeConfig, png.Decode
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		decodeConfig, decode = jpeg.DecodeConfig, jpeg.Decode
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		decodeConfig = webp.DecodeConfig
		decode = func(r io.Reader) (image.Image, error) { return webp.Decode(r) }
	default:
		return nil, false
	}
	cfg, err := decodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > ogFaviconMaxSide || cfg.Height > ogFaviconMaxSide {
		return nil, false
	}
	img, err := decode(bytes.NewReader(data))
	if err != nil {
		return nil, false
	}
	return img, true
}

// ogCard は card に OGP 画像のデザイン（design）と今のファビコンを付ける。
func (s *Server) ogCard(card social.Card, design string) social.Card {
	card.Design = social.NormalizeDesign(design)
	card.Favicon, card.FaviconHash = s.ogImageFavicon()
	return card
}

// siteOGCard は言語 lang のサイト全体の自動生成の OGP 画像を design で描く Card。
func (s *Server) siteOGCard(design, lang string) social.Card {
	return s.ogCard(social.SiteCard(s.siteNameFor(lang), s.siteDescriptionFor(lang)), design)
}
