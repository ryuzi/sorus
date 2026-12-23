package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/labstack/echo/v4"

	"sorus/internal/image"
	"sorus/internal/theme"
	"sorus/static"
)

// 画像のファイルを持つ設定（Favicon・SNS 共有用サムネイル）。
//
// 値は画像の URL（/uploads/<接頭辞><中身の SHA-256 の先頭8バイトの16進数>.<拡張子>）で、空なら既定の画像。名前を中身から作るため、同じ画像
// なら同じ値になり、変われば URL も変わる（ブラウザや SNS のキャッシュに古い画像が残らない）。値はほかの設定と同じ決まりでそろえ
// （site_settings.go）、ファイルは送るとき・この PC に無いときだけ受け渡す。画面からの保存・公開サーバーの受け取り・PC の取り込みの
// どれも、同じ検査（siteImage.check）を通ったファイルだけを置く。項目を増やすときは siteImages と siteSettings に1行ずつ足す。

const (
	// settingFavicon は Favicon の画像の URL を保存する settings のキー。空なら DefaultFaviconURL を使う。
	settingFavicon = "favicon_url"
	// settingSiteOGImage は SNS 共有用サムネイル（サイト全体の OGP 画像）の画像の URL を保存する settings のキー。空なら自動生成の
	// /og-image/site.png を使う（siteOGImageURL）。
	settingSiteOGImage = "site_og_image"
)

// siteImage は画像のファイルを持つ設定1つ。
type siteImage struct {
	// key は settings のキー。
	key string
	// field は基本設定の画面のファイルの欄。<field>_reset=1 なら既定の画像に戻す。
	field string
	// prefix は保存ファイル名の接頭辞、names はファイル名の形。
	prefix string
	names  *regexp.Regexp
	// title は、静的サイトの書き出しの注意に出す名前。
	title string
	// prepare は画面で選んだファイルを、保存する中身にする。
	prepare func(s *Server, fh *multipart.FileHeader) ([]byte, error)
	// check は中身を検査し、ファイル名の拡張子を返す。
	check func(s *Server, data []byte) (ext string, err error)
	// unsetLabel は既定の画像の呼び名（i18n のキー）、unsetImage はその画像（この PC の設定だけで決まらないなら空）。重なりの画面に出す。
	unsetLabel, unsetImage string
	// icon は、重なりの画面で小さなアイコンとして見せるか。
	icon bool
}

var siteImages = []siteImage{
	{key: settingFavicon, field: "favicon", prefix: "favicon-", names: regexp.MustCompile(`^favicon-[0-9a-f]{16}\.(svg|png|ico|webp)$`),
		title: "Favicon", prepare: (*Server).readFaviconUpload, check: (*Server).checkFavicon,
		unsetLabel: "settings_conflict_favicon_default", unsetImage: static.URL("icon.svg"), icon: true},
	{key: settingSiteOGImage, field: "site_og_image", prefix: "site-og-", names: regexp.MustCompile(`^site-og-[0-9a-f]{16}\.webp$`),
		title: "SNS 共有用サムネイル", prepare: (*Server).convertSiteOGImage, check: (*Server).checkSiteOGImage,
		unsetLabel: "settings_conflict_image_auto"},
}

func siteImageFor(key string) (siteImage, bool) {
	i := slices.IndexFunc(siteImages, func(item siteImage) bool { return item.key == key })
	if i < 0 {
		return siteImage{}, false
	}
	return siteImages[i], true
}

// owns は、値 u がこの項目の画像の URL か。
func (item siteImage) owns(u string) bool {
	name, ok := strings.CutPrefix(u, UploadURLPrefix)
	return ok && item.names.MatchString(name)
}

// siteImageFile は、項目 item の画像にする中身 data を検査し、保存するファイルにして返す。
func (s *Server) siteImageFile(item siteImage, data []byte) (SyncImage, error) {
	ext, err := item.check(s, data)
	if err != nil {
		return SyncImage{}, err
	}
	sum := sha256.Sum256(data)
	return SyncImage{Name: item.prefix + hex.EncodeToString(sum[:8]) + ext, Data: data}, nil
}

// checkSiteImage は、相手から届いた項目 item の画像 img を検査する（公開サーバーの受け取りと PC の取り込みで同じ）。中身から決まる名前で
// なければ断る（別の画像を同じ名前で置かせない）。
func (s *Server) checkSiteImage(item siteImage, img SyncImage) error {
	file, err := s.siteImageFile(item, img.Data)
	var he *echo.HTTPError
	switch {
	case errors.As(err, &he):
		return err
	case err != nil:
		return syncSettingInvalid(err.Error())
	case file.Name != img.Name:
		return syncSettingInvalid(fmt.Sprintf("%sのファイル名と内容が一致しません: %q", item.title, img.Name))
	}
	return nil
}

// readSiteImage は、項目 item の画像 u のファイルを、相手に送る形で読む。
func (s *Server) readSiteImage(item siteImage, u string) (SyncImage, error) {
	if !item.owns(u) {
		return SyncImage{}, fmt.Errorf("server: %s: unexpected image %q", item.key, u)
	}
	img := SyncImage{Name: strings.TrimPrefix(u, UploadURLPrefix)}
	var err error
	if img.Data, err = os.ReadFile(filepath.Join(s.cfg.UploadDir, img.Name)); err != nil {
		return SyncImage{}, err
	}
	return img, s.checkSiteImage(item, img)
}

// hasSiteImage は、項目 item の画像 u のファイルがこの sorus にあるか。
func (s *Server) hasSiteImage(item siteImage, u string) bool {
	if !item.owns(u) {
		return false
	}
	fi, err := os.Stat(filepath.Join(s.cfg.UploadDir, strings.TrimPrefix(u, UploadURLPrefix)))
	return err == nil && fi.Mode().IsRegular()
}

// storeSiteImage は検査済みの画像 img を uploads に置き、その URL を返す。
func (s *Server) storeSiteImage(img SyncImage) (string, error) {
	dst := filepath.Join(s.cfg.UploadDir, img.Name)
	// 名前は中身から決まる。同じ名前で中身の違うファイルは、壊れたもの。
	if saved, err := os.ReadFile(dst); err == nil && !bytes.Equal(saved, img.Data) {
		if err := os.Remove(dst); err != nil {
			return "", fmt.Errorf("server: replace broken image: %w", err)
		}
	}
	if err := writeFileExclusive(dst, img.Data); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	return UploadURLPrefix + img.Name, nil
}

// removeUnusedSiteImages は、画像 urls のうち、今の設定で使っていないもののファイルを消す。保存・取り込みの後に、前の画像と、置いたまま
// 使わなかった画像を渡す。
func (s *Server) removeUnusedSiteImages(urls ...string) {
	for _, item := range siteImages {
		for _, u := range urls {
			if !item.owns(u) {
				continue
			}
			var used bool
			if err := s.db.Get(&used, `SELECT EXISTS (SELECT 1 FROM settings WHERE key = ? AND value = ?)`, item.key, u); err != nil || used {
				continue
			}
			_ = os.Remove(filepath.Join(s.cfg.UploadDir, strings.TrimPrefix(u, UploadURLPrefix)))
		}
	}
}

// uploadSiteImages は、基本設定のフォームで選んだ画像を uploads に置き、変えた項目の値（項目 → 画像の URL。既定の画像に戻すなら空）を
// values に入れる。置いた画像は placed に返す（保存できなければ、呼び出し側が removeUnusedSiteImages で消す）。
func (s *Server) uploadSiteImages(c echo.Context, values map[string]string) (placed []string, err error) {
	for _, item := range siteImages {
		if c.FormValue(item.field+"_reset") == "1" {
			values[item.key] = ""
			continue
		}
		fh, err := c.FormFile(item.field)
		if errors.Is(err, http.ErrMissingFile) || errors.Is(err, http.ErrNotMultipart) {
			continue
		} else if err != nil {
			return placed, echo.NewHTTPError(http.StatusBadRequest, localizedMessage(c, "media_upload_failed"))
		}
		data, err := item.prepare(s, fh)
		if err != nil {
			return placed, err
		}
		img, err := s.siteImageFile(item, data)
		if err != nil {
			return placed, err
		}
		u, err := s.storeSiteImage(img)
		if err != nil {
			return placed, err
		}
		values[item.key], placed = u, append(placed, u)
	}
	return placed, nil
}

// readFaviconUpload は画面で選んだ Favicon を読む（変換せず、そのまま使う）。
func (s *Server) readFaviconUpload(fh *multipart.FileHeader) ([]byte, error) {
	if fh.Size > MaxFaviconSize {
		return nil, errFaviconTooLarge
	}
	f, err := fh.Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, MaxFaviconSize+1))
}

// checkFavicon は data が Favicon にできる画像か検査する。形式は、申告された Content-Type や拡張子ではなく中身で決める。
func (s *Server) checkFavicon(data []byte) (string, error) {
	if len(data) > MaxFaviconSize {
		return "", errFaviconTooLarge
	}
	mimeType, err := detectFaviconType(data)
	return faviconExts[mimeType], err
}

// convertSiteOGImage は画面で選んだ SNS 共有用サムネイル（JPEG・PNG・WebP）を、記事の画像と同じ検査・変換（image.Process: 内容による形式の
// 判定・EXIF などのメタデータの破棄・向きの補正・画素数の上限）にかけ、横幅 1200px（元の画像が小さければそのまま）の WebP にする。上限は
// Config.MaxUploadSize。検査で断るときは image のエラー（uploadErrorMessage で利用者向けの文にする）を返す。
func (s *Server) convertSiteOGImage(fh *multipart.FileHeader) ([]byte, error) {
	f, err := fh.Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	work, err := os.MkdirTemp("", "sorus-site-og-*")
	if err != nil {
		return nil, fmt.Errorf("server: site og image: %w", err)
	}
	defer os.RemoveAll(work)
	img, err := image.Process(f, fh.Filename, image.ProcessOptions{MaxUploadSize: s.cfg.MaxUploadSize, OutputDir: work})
	if err != nil {
		return nil, err
	}
	return os.ReadFile(filepath.FromSlash(img.LargePath))
}

func (s *Server) checkSiteOGImage(data []byte) (string, error) {
	return ".webp", s.validateSyncWebP("SNS 共有用サムネイル", data)
}

// hasSettingFiles は、公開サーバーの項目 key の値 value が指すファイル（独自テーマ・画像）が、この PC にあるか、staged として届いて
// いるか。ファイルの無い項目は true。
func (s *Server) hasSettingFiles(key, value string, staged *theme.StagedTheme) bool {
	if item, ok := siteImageFor(key); ok {
		return value == "" || s.hasSiteImage(item, value)
	}
	if key != settingTheme {
		return true
	}
	_, ok := s.themeCatalog().Get(themeID(value))
	return staged != nil || ok && s.themeValue(themeID(value)) == value
}
