package server

import (
	"archive/zip"
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sorus/internal/i18n"
	"sorus/internal/theme"
)

// 独自テーマのファイルを送る側。PC で変えたテーマが独自テーマなら「公開サーバーへ反映する」（handleRemoteSettingsPush）で、公開
// サーバーで変わったテーマが独自テーマなら PC の取り込み（syncFetchSettings）で、サイトの表示に使うファイルを Zip にして設定と
// いっしょに送る。受け取る側は検証・配置し、設定とともに再起動なしで適用する（handlers_sync_theme.go）。PC と公開サーバーは同じ版で
// 動かす（同期 API が版を確かめる）ため、受け取れるかを先に問い合わせない。Zip の上限（theme.MaxArchiveSize など）も同じ値を使う
// ため、送る前に確かめる（packCustomTheme）。

const (
	// remoteThemePushTimeout は独自テーマのファイルを含む sync_settings の1回の要求の制限時間。Zip は最大 10MB
	// （Base64 で約 14MB）のため、remoteTimeout より長くする。
	remoteThemePushTimeout = 3 * time.Minute
	// remoteThemePushDeadline は独自テーマを送る反映の、ブラウザへの応答の書き込みの期限。sync_settings を待ってから
	// 結果を返せるよう、サーバーの WriteTimeout（60秒）より延ばす。
	remoteThemePushDeadline = remoteThemePushTimeout + 30*time.Second
)

// remoteThemeArchiveTime は送る Zip のエントリに記録する更新時刻。同じ内容のテーマから同じ Zip（同じ SHA-256）を
// 作るため、ファイルの更新時刻は使わない（公開サーバーは展開した時刻をファイルの更新時刻にする）。
var remoteThemeArchiveTime = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

// remoteThemeError は独自テーマを送る前に PC で見つかった問題。公開サーバーには何も送っていない。
// 文言は辞書の key と引数で持ち、出すときに表示言語へ直す。
type remoteThemeError struct {
	key  string
	args []any
}

func (e *remoteThemeError) Error() string { return i18n.Translate("ja", e.key, e.args...) }

// text は lang の文言を返す。
func (e *remoteThemeError) text(lang string) string { return i18n.Translate(lang, e.key, e.args...) }

// themePackage は、カタログのテーマ id の値（themeValue）と、独自テーマならそのファイル（Zip と SHA-256）を返す。ビルトインテーマは
// ID だけで通じるため、ファイルは nil。取り込み・削除と重ならないよう themeMu の中で読む（同じ ID の取り込み直しの途中のファイルを
// 混ぜない）。
func (s *Server) themePackage(id string) (value string, pkg *SyncThemePackage, err error) {
	s.themeMu.Lock()
	defer s.themeMu.Unlock()
	value = s.themeValue(id)
	t, ok := s.themeCatalog().Get(id)
	if !ok {
		// 独自テーマが壊れていてカタログから外れているときは、受け取る側の「テーマがありません」ではなく、このテーマの問題として伝える。
		if _, skipped := s.themeCatalog().Skipped()[id]; skipped {
			return value, nil, &remoteThemeError{key: "remote_theme_invalid_files", args: []any{id}}
		}
		return value, nil, nil
	}
	if !t.IsCustom || t.Dir == "" {
		return value, nil, nil
	}
	label := t.Label("ja")
	if _, builtin := theme.Builtin.Get(t.ID); builtin {
		return value, nil, &remoteThemeError{key: "remote_theme_same_id", args: []any{label, t.ID}}
	}
	// 取り込んだ後にファイルが変わっていても、送る前に取り込みと同じ検証を通す。
	if _, err := theme.ValidateThemeDir(os.DirFS(filepath.Dir(t.Dir)), t.ID); err != nil {
		return value, nil, &remoteThemeError{key: "remote_theme_invalid_files", args: []any{label}}
	}
	archive, err := packCustomTheme(t.Dir, label)
	var tooLarge *remoteThemeError
	switch {
	case errors.As(err, &tooLarge):
		return value, nil, tooLarge
	case err != nil:
		return value, nil, fmt.Errorf("server: pack theme %s: %w", t.ID, err)
	}
	return value, &SyncThemePackage{ID: t.ID, Archive: archive, SHA256: syncThemeDigest(archive)}, nil
}

// customThemeFiles は、テーマのディレクトリ dir のうち公開サーバーが使うファイルを、パスの順に返す。theme.json と、テーマのルート直下の
// メンテナンス画面（theme.MaintenanceFile。あれば。公開サーバーのメンテナンス表示で使い、/custom-themes/ の下からは配信しない）と、
// 公開サーバーが配信するテーマのファイル（customThemeFile を通る customThemeAssetTypes の拡張子の通常のファイル）で、
// 静的エクスポート（exportCustomTheme）と同じく、隠しファイル・シンボリックリンク・README などは含めない。
// テーマの取り込みの上限（ファイル数）を超えたら errTooManyThemeFiles を返す。
func customThemeFiles(dir string) ([]string, error) {
	var rels []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || rel == "." {
			return err
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if rel != "theme.json" && rel != theme.MaintenanceFile {
			if _, ok := customThemeFile(dir, rel); !ok {
				return nil
			}
		}
		if len(rels) >= theme.MaxArchiveFiles {
			return errTooManyThemeFiles
		}
		rels = append(rels, rel)
		return nil
	})
	return rels, err
}

var errTooManyThemeFiles = errors.New("too many theme files")

// packCustomTheme はテーマのディレクトリ dir のファイル（customThemeFiles）を Zip にする。テーマの取り込みの上限（ファイル数・展開後の
// 合計・Zip の大きさ）を超えたら remoteThemeError を返す。エントリはパスの順に並べ、更新時刻を固定する（同じ内容なら同じ Zip になる）。
func packCustomTheme(dir, label string) ([]byte, error) {
	limitErr := &remoteThemeError{key: "remote_theme_over_limit", args: []any{label,
		theme.MaxArchiveSize >> 20, theme.MaxExtractedSize >> 20, theme.MaxArchiveFiles}}
	rels, err := customThemeFiles(dir)
	if errors.Is(err, errTooManyThemeFiles) {
		return nil, limitErr
	} else if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	var budget int64 = theme.MaxExtractedSize
	for _, rel := range rels {
		n, err := addThemeFile(zw, dir, rel, budget)
		if err != nil {
			return nil, err
		}
		if budget -= n; budget < 0 {
			return nil, limitErr
		}
		if buf.Len() > theme.MaxArchiveSize {
			return nil, limitErr
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	if buf.Len() > theme.MaxArchiveSize {
		return nil, limitErr
	}
	return buf.Bytes(), nil
}

// addThemeFile は dir/rel の通常のファイルを Zip に加え、読んだバイト数を返す。budget を超えて読まない。
func addThemeFile(zw *zip.Writer, dir, rel string, budget int64) (int64, error) {
	f, err := os.Open(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return 0, fmt.Errorf("%s is not a regular file", rel)
	}
	w, err := zw.CreateHeader(&zip.FileHeader{Name: rel, Method: zip.Deflate, Modified: remoteThemeArchiveTime})
	if err != nil {
		return 0, err
	}
	return io.Copy(w, io.LimitReader(f, budget+1))
}

// settingsPushFailure は公開サーバーとの通信の失敗 err を利用者に見せる失敗にする。
// 文言は lang の言葉で結果コードから引く。公開サーバーの応答の文言はログにだけ残し、利用者には見せない。
// 公開サーバーに届かなかった・公開サーバーが断った（4xx）ときは何も変わっていないことを伝え、送った後に応答が
// 無い・読めない・公開サーバーの失敗（5xx など）のときは、反映されたかどうか分からないと伝える。
// remoteError でなければ nil を返す（呼び出し側はそのままエラーとして返す）。
func settingsPushFailure(lang string, err error) *settingsPushResult {
	var re *remoteError
	if !errors.As(err, &re) {
		return nil
	}
	code := syncResultCode(re.Status, re.Code)
	r := &settingsPushResult{status: http.StatusBadGateway, RemoteStatus: re.Status,
		Message: remoteErrorText(lang, re.Status, code)}
	if code == SyncCategoryInvalidCode {
		var body struct {
			Category string   `json:"category"`
			Reasons  []string `json:"reasons"`
		}
		if json.Unmarshal(re.body, &body) == nil && body.Category != "" {
			r.Message = (&invalidCategoryError{name: body.Category, reasons: body.Reasons}).text(lang)
		}
	}
	switch {
	case re.Status == 0 && remoteNotDelivered(re.cause):
		r.NotSent = true
		r.Message = joinPushNote(lang, r.Message, i18n.Translate(lang, "remote_push_not_sent"))
	case re.Status >= 400 && re.Status < 500:
		r.NotSent = true
		r.Message = joinPushNote(lang, r.Message, i18n.Translate(lang, "remote_push_rejected"))
	default:
		r.OutcomeUnknown = true
		r.Message = joinPushNote(lang, r.Message, i18n.Translate(lang, "remote_push_outcome_unknown"))
	}
	return r
}

// joinPushNote は「公開サーバーへ反映する」の失敗の文 base の後に補足 note を続ける。言語に合わせた句点で区切る。
func joinPushNote(lang, base, note string) string {
	base = strings.TrimSpace(base)
	if base == "" {
		return note
	}
	if i18n.Normalize(lang) == i18n.EN {
		base = strings.TrimSuffix(base, "。")
		if !strings.HasSuffix(base, ".") {
			base += "."
		}
		if note = strings.TrimSpace(note); note != "" {
			return base + " " + note
		}
		return base
	}
	if !strings.HasSuffix(base, "。") {
		base += "。"
	}
	return base + note
}

// remoteNotDelivered は公開サーバーへの要求の失敗 cause が、要求を送る前の失敗（接続・名前解決・証明書の確認）かを返す。
// 送った後かもしれない失敗（応答の待ち時間切れ・接続の切断など）は false。
func remoteNotDelivered(cause error) bool {
	if cause == nil {
		return false
	}
	var op *net.OpError
	if errors.As(cause, &op) && op.Op == "dial" {
		return true
	}
	var dns *net.DNSError
	var unknownCA x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	var verify *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	return errors.As(cause, &dns) || errors.As(cause, &unknownCA) || errors.As(cause, &hostname) ||
		errors.As(cause, &invalid) || errors.As(cause, &verify) || errors.As(cause, &record)
}

// remoteThemeHTTPClient は独自テーマを送る要求の HTTP クライアント。remoteHTTPClient と同じ接続の設定
// （リダイレクトを追わない・試験で信頼する証明書）で、制限時間だけを remoteThemePushTimeout にする。
func remoteThemeHTTPClient() *http.Client {
	c := *remoteHTTPClient
	c.Timeout = remoteThemePushTimeout
	return &c
}
