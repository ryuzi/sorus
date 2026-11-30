package mcp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"sorus/internal/ai"
)

// 画像（cms_upload_media）と添付資料（cms_add_attachment）は、AI アプリから Base64 の中身か https の URL で受け取る。
// URL は AI プロバイダーと同じ SSRF の防御（internal/ai/ssrf.go: 名前を解決した後の実際の接続先を確かめ、
// インターネットに公開されていないアドレスへは接続しない）で取りに行く。大きさの上限は管理画面のアップロードと同じ。
// 中身の形式の検査・保存は管理画面と同じ処理（Config.UploadMedia・Config.AddAttachment）が行う。中身はログに残さない。

// fetchTimeout は URL から1件を取り込むときの上限時間。
const fetchTimeout = 60 * time.Second

var (
	// fetchClient は URL から取り込むときの HTTP クライアント（テストで差し替える）。
	fetchClient = func() *http.Client { return ai.NewPublicOnlyClient(fetchTimeout) }
	// checkFetchHost は接続の前に URL のホスト名を確かめる（localhost・公開されていない IP アドレスを断る。テストで差し替える）。
	checkFetchHost = ai.CheckPublicHost
)

// FileUpload は AI アプリから受け取ったファイル。Filename は利用者に見せる元のファイル名。
type FileUpload struct {
	Filename string
	Data     []byte
}

// fileArgs は Base64 か URL でファイルを受け取るツールの引数。
type fileArgs struct {
	Filename   string `json:"filename"`
	DataBase64 string `json:"data_base64"`
	URL        string `json:"url"`
}

// fileArgsSchema は fileArgs の JSON Schema の項目を props に足して返す。what は「画像」「資料」など。
func fileArgsSchema(props map[string]any, what string, maxBytes int64) map[string]any {
	limit := ""
	if maxBytes > 0 {
		limit = fmt.Sprintf("（%s まで）", formatMB(maxBytes))
	}
	props["filename"] = stringProp(fmt.Sprintf("%sのファイル名（拡張子を含む。data_base64 では必須、url では省略すると URL から決める）", what))
	props["data_base64"] = stringProp(fmt.Sprintf("%sの中身を Base64 にしたもの%s。url とどちらか一方を指定", what, limit))
	props["url"] = stringProp(fmt.Sprintf("%sを取り込む https の URL%s。インターネットに公開されたアドレスだけ（社内・ローカルのアドレスは不可）。data_base64 とどちらか一方を指定", what, limit))
	return props
}

// formatMB はバイト数を「15MB」のように示す。
func formatMB(n int64) string {
	if n >= 1<<20 && n%(1<<20) == 0 {
		return fmt.Sprintf("%dMB", n>>20)
	}
	if n >= 1<<20 {
		return fmt.Sprintf("%.1fMB", float64(n)/(1<<20))
	}
	if n >= 1<<10 {
		return fmt.Sprintf("%dKB", n>>10)
	}
	return fmt.Sprintf("%dB", n)
}

// readFile は args の Base64 か URL から、最大 maxBytes バイトのファイルを読む。what は案内に使う名前（「画像」など）。
func readFile(ctx context.Context, args fileArgs, maxBytes int64, what string) (FileUpload, error) {
	b64, rawURL := strings.TrimSpace(args.DataBase64), strings.TrimSpace(args.URL)
	filename := strings.TrimSpace(args.Filename)
	switch {
	case b64 != "" && rawURL != "":
		return FileUpload{}, toolErrorf("data_base64 と url はどちらか一方だけを指定してください")
	case b64 != "":
		if filename == "" {
			return FileUpload{}, toolErrorf("data_base64 で送るときは filename（拡張子を含むファイル名）を指定してください")
		}
		data, err := decodeBase64(b64, maxBytes, what)
		if err != nil {
			return FileUpload{}, err
		}
		return FileUpload{Filename: filename, Data: data}, nil
	case rawURL != "":
		data, name, err := fetchFile(ctx, rawURL, maxBytes, what)
		if err != nil {
			return FileUpload{}, err
		}
		if filename == "" {
			filename = name
		}
		return FileUpload{Filename: filename, Data: data}, nil
	}
	return FileUpload{}, toolErrorf("%sの中身を data_base64（Base64）か url（https の URL）で指定してください", what)
}

func errTooLarge(what string, maxBytes int64) error {
	return toolErrorf("%sのサイズが大きすぎます（%s まで。管理画面のアップロードと同じ上限です）", what, formatMB(maxBytes))
}

// decodeBase64 は Base64（data: URL の形や改行を含んでもよい）を読む。上限を超える長さは読む前に断る。
func decodeBase64(s string, maxBytes int64, what string) ([]byte, error) {
	if i := strings.Index(s, ";base64,"); strings.HasPrefix(s, "data:") && i >= 0 {
		s = s[i+len(";base64,"):]
	}
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, s)
	if int64(len(s)) > int64(base64.StdEncoding.EncodedLen(int(maxBytes))) {
		return nil, errTooLarge(what, maxBytes)
	}
	enc := base64.StdEncoding
	if !strings.HasSuffix(s, "=") && len(s)%4 != 0 {
		enc = base64.RawStdEncoding
	}
	data, err := enc.DecodeString(s)
	if err != nil {
		return nil, toolErrorf("data_base64 を Base64 として読めませんでした")
	}
	if int64(len(data)) > maxBytes {
		return nil, errTooLarge(what, maxBytes)
	}
	if len(data) == 0 {
		return nil, toolErrorf("%sの中身が空です", what)
	}
	return data, nil
}

// fetchFile は https の rawURL から最大 maxBytes バイトを取り込み、中身と URL のパスから決めたファイル名を返す。
func fetchFile(ctx context.Context, rawURL string, maxBytes int64, what string) ([]byte, string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
		return nil, "", toolErrorf("url には https:// で始まる URL を指定してください")
	}
	if u.User != nil {
		return nil, "", toolErrorf("url にユーザー名・パスワードを含めないでください")
	}
	if err := checkFetchHost(u.Hostname()); err != nil {
		return nil, "", errBlockedAddress()
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, "", toolErrorf("url には https:// で始まる URL を指定してください")
	}
	req.Header.Set("User-Agent", "sorus-mcp/1.0")
	resp, err := fetchClient().Do(req)
	if err != nil {
		if errors.Is(err, ai.ErrPrivateAddress) {
			return nil, "", errBlockedAddress()
		}
		return nil, "", toolErrorf("url から%sを取り込めませんでした（接続できない・時間切れ）。URL を確かめるか、data_base64 で送ってください", what)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", toolErrorf("url から%sを取り込めませんでした（HTTP %d）。URL を確かめるか、data_base64 で送ってください", what, resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return nil, "", errTooLarge(what, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, "", toolErrorf("url から%sを取り込めませんでした（読み込みが途中で止まりました）", what)
	}
	if int64(len(data)) > maxBytes {
		return nil, "", errTooLarge(what, maxBytes)
	}
	if len(data) == 0 {
		return nil, "", toolErrorf("url の%sの中身が空です", what)
	}
	// リダイレクトされても、利用者が指定した URL のファイル名を使う。
	name := path.Base(u.Path)
	if unescaped, err := url.PathUnescape(name); err == nil {
		name = unescaped
	}
	if name == "." || name == "/" || name == "" {
		name = "file"
	}
	return data, name, nil
}

func errBlockedAddress() error {
	return toolErrorf("この url からは取り込めません（社内・ローカルなど、インターネットに公開されていないアドレスは安全のため使えません）。" +
		"インターネットに公開された URL を指定するか、data_base64 で送ってください")
}
