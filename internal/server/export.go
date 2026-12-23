package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"
	nethtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"sorus/internal/article"
	"sorus/internal/markdown"
	"sorus/internal/theme"
	"sorus/static"
)

type exportBaseURLKey struct{}

// ExportOptions は静的エクスポートの実行設定。
type ExportOptions struct {
	OutDir  string // 出力先ディレクトリ（既定: dist）
	Theme   string // テーマを一時的に上書きする。空なら DB 設定を使う。
	BaseURL string // エクスポート時のみ上書きする一時的な BaseURL。空なら DB 設定を使う。
	// Clean は前回の書き出しの残り（下書きに戻した記事など）を残さないか。true なら OutDir の隣の一時フォルダに
	// すべて書き出してから OutDir と入れ替え、書きかけのサイトを見せない。危ない場所（ホームフォルダ・作業中の
	// フォルダ・.git やデータベースファイルを含むフォルダなど）は ErrUnsafeExportDir で断る。入れ替えられるのは、
	// 存在しないパス・空のフォルダ・前回の書き出しの印（exportMarkerFile）があるフォルダだけで、中身のあるほかのフォルダは断る。
	Clean bool
	// noMarker は書き出し先に exportMarkerFile を置かない（公開先へ送るための一時フォルダの書き出し。ExportToTemp が使う）。
	noMarker bool
}

// exportMarkerFile は書き出しが書き出し先に置く、sorus が書き出したフォルダの印のファイル名。Clean の書き出しは、
// 空のフォルダかこの印のあるフォルダだけを入れ替え、ほかの既存のフォルダ（書類フォルダなど）は断る。通常の書き出しが印を
// 置くのは、新しく作った・空の・すでに印のある書き出し先だけ（中身のある既存のフォルダには置かない。置くと、あとの Clean の
// 書き出しでそのフォルダの中身が消えてしまう）。
const exportMarkerFile = ".sorus-export"

// writeExportMarker は dir に exportMarkerFile を置く。writeExportFile で書くため、もともとある同じ名前のファイルのリンク先
// （ハードリンク・シンボリックリンク）は書き換えず、通常のファイルでなければ（シンボリックリンク・フォルダなど）何も変えずに断る。
func writeExportMarker(dir string) error {
	const note = "このフォルダは SORUS の書き出し（sorus export）で作られました。--clean の書き出しでは、この印のあるフォルダの中身を入れ替えます。\n"
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("export: write marker: %w", err)
	}
	defer root.Close()
	if err := writeExportFile(root, exportMarkerFile, strings.NewReader(note)); err != nil {
		return fmt.Errorf("export: write marker: %w", err)
	}
	return nil
}

// hasExportMarker は dir に前回の書き出しの印（通常のファイルの exportMarkerFile）があるかを返す。
func hasExportMarker(dir string) bool {
	m, err := os.Lstat(filepath.Join(dir, exportMarkerFile))
	return err == nil && m.Mode().IsRegular()
}

// ExportReport はエクスポート結果の統計情報。
type ExportReport struct {
	OutDir        string
	ArticlesCount int
	PagesCount    int
	FilesCount    int
	Duration      time.Duration
	// Warnings は書き出しは済んだが、利用者に知らせて直してもらいたいこと（公開サイトURLが未設定など）。
	// 画面にそのまま出せる日本語の文。
	Warnings []string
}

// ErrUnsafeExportDir は、Clean の書き出しで中身を入れ替えると大事なファイルを消すおそれがある書き出し先を断ったエラー。
var ErrUnsafeExportDir = errors.New("書き出し先のフォルダは、中身を入れ替えると大事なファイルが消えるおそれがあるため使えません")

// searchIndexPath は静的エクスポートに置く検索用インデックスのパス。static-search.js が読む。
const searchIndexPath = "/search-index.json"

// searchTextRunes は検索用インデックスの本文サマリーの最大文字数。全文は Sections に入れる。
const searchTextRunes = 2000

// staticExportKey は静的エクスポートの内部要求であることを示す文脈のキー。検索ページはサーバーで検索せず、
// ブラウザで検索する形（static-search.js）で描画する。
type staticExportKey struct{}

// isStaticExport は静的エクスポートの内部要求か返す。
func isStaticExport(c echo.Context) bool {
	v, _ := c.Request().Context().Value(staticExportKey{}).(bool)
	return v
}

// exportNowKey は静的エクスポートを始めた時刻（UTC）を、書き出しの文脈と内部要求に入れるキー。
type exportNowKey struct{}

// nowFor は、読者に見える（公開日時を迎えた）記事を決める時刻を返す。静的エクスポートの書き出しと内部要求では
// 書き出しを始めた時刻（書き出すすべてのページで同じ。途中で公開日時を迎えた予約投稿を、一覧にだけ載せない）、
// それ以外は現在時刻。
func (s *Server) nowFor(ctx context.Context) time.Time {
	if t, ok := ctx.Value(exportNowKey{}).(time.Time); ok {
		return t
	}
	return s.now().UTC()
}

// Export は公開されているすべての記事・固定ページ・カテゴリ・フィードおよび静的アセットを、
// 外部ミドルウェア不要で配信可能な静的ファイル群として outDir に書き出す。記事の一覧・カテゴリは2ページ目以降も書き出し、
// サイト内検索は検索用インデックス（/search-index.json）をブラウザで絞り込む検索ページ（/search/）にする。
func (s *Server) Export(ctx context.Context, opts ExportOptions) (*ExportReport, error) {
	start := time.Now()
	outDir := opts.OutDir
	// Clean は書き出し先の中身を入れ替えるため、空の指定を既定の dist と読み替えず checkCleanExportDir で断る。
	if outDir == "" && !opts.Clean {
		outDir = "dist"
	}
	// override は --theme で上書きするテーマ（nil なら DB の設定を使う）。入口の判定は管理画面・同期 API と同じカタログで行う。
	var override *themeOverride
	if opts.Theme != "" {
		t, ok := s.themeCatalog().Get(opts.Theme)
		if !ok {
			return nil, fmt.Errorf("export: unknown theme %q (available: %s)", opts.Theme, strings.Join(s.themeCatalog().IDs(), ", "))
		}
		override = &themeOverride{ID: t.ID}
	}

	warnBase := s.getBaseURL()
	if opts.BaseURL != "" {
		effectiveBase := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
		if effectiveBase != "" {
			ctx = context.WithValue(ctx, exportBaseURLKey{}, effectiveBase)
			warnBase = effectiveBase
		}
	}

	rep := &ExportReport{OutDir: outDir}
	if !opts.Clean {
		// 印を置くのは、新しく作る・空の・すでに印のある書き出し先だけ（書き出す前に確かめる）。
		_, statErr := os.Lstat(outDir)
		mark := !opts.noMarker && (errors.Is(statErr, fs.ErrNotExist) || isEmptyDir(outDir) || hasExportMarker(outDir))
		if err := os.MkdirAll(outDir, 0755); err != nil {
			return nil, fmt.Errorf("export: create output dir %q: %w", outDir, err)
		}
		if err := s.exportInto(ctx, outDir, override, rep); err != nil {
			return nil, err
		}
		if mark {
			if err := writeExportMarker(outDir); err != nil {
				return nil, err
			}
			rep.FilesCount++
		}
	} else {
		if err := s.exportClean(ctx, outDir, override, rep); err != nil {
			return nil, err
		}
	}
	rep.Warnings = append(baseURLWarnings(warnBase), rep.Warnings...)
	rep.Duration = time.Since(start)
	return rep, nil
}

// ExportToTemp は新しく作った一時フォルダに書き出し、そのフォルダを返す（opts.OutDir・opts.Clean は使わない）。
// 公開先へ差分を送る前の書き出しに使う。不要になったら呼び出し側が dir を消す。失敗したときは一時フォルダを残さない。
func (s *Server) ExportToTemp(ctx context.Context, opts ExportOptions) (dir string, rep *ExportReport, err error) {
	dir, err = os.MkdirTemp("", "sorus-export-*")
	if err != nil {
		return "", nil, fmt.Errorf("export: create temp dir: %w", err)
	}
	// MkdirTemp は本人だけが読める権限で作るため、書き出したサイトをそのまま配信できる権限にする。
	if err := os.Chmod(dir, 0755); err != nil {
		os.RemoveAll(dir)
		return "", nil, fmt.Errorf("export: chmod temp dir: %w", err)
	}
	opts.OutDir, opts.Clean, opts.noMarker = dir, false, true
	rep, err = s.Export(ctx, opts)
	if err != nil {
		os.RemoveAll(dir)
		return "", nil, err
	}
	return dir, rep, nil
}

// exportRename は Clean の書き出しの入れ替えで使う名前の変更（テストで差し替える）。
var exportRename = os.Rename

// beforeAttachmentCopy は添付資料のコピーを始める直前（ページを書き出したあと）、beforeAttachmentOpen は保存先の
// 資料 name を調べてから開くまでの間に呼ぶ（書き出しの途中の変更を再現するテストで差し替える）。
var (
	beforeAttachmentCopy = func() {}
	beforeAttachmentOpen = func(name string) {}
)

// exportClean は outDir の隣の一時フォルダに書き出してから outDir と入れ替える。入れ替えは、古い outDir を隣の
// 退避先に移し、一時フォルダを outDir に移す2回の名前の変更で行う。書き出しや2回目の名前の変更に失敗したときは、
// 前回の書き出しを outDir に残す（戻す）。2回の名前の変更の間でプロセスが止まると outDir が無くなる（あとから空の
// フォルダが作られることもある）が、前回の書き出しは退避先に残っており、次に同じ outDir へ Clean の書き出しを
// したとき最初に outDir へ戻す（recoverCleanExport）。一時フォルダと退避先の名前は outDir から決まるため、
// 同じ outDir への Clean の書き出しを同時に2つ動かすことはできない（後から始めた方が先の一時フォルダを消す）。
//
// 退避先は、確かめた後・名前を変えるまでの間に書き出し先が別のフォルダ（印の無い書類フォルダなど）に差し替えられていることが
// あるため、消す前にも書き出し先と同じ条件（checkReplaceableExportDir）で確かめ、合わなければ消さずに残して Warnings で知らせる。
func (s *Server) exportClean(ctx context.Context, outDir string, override *themeOverride, rep *ExportReport) error {
	keepDirs := []string{s.cfg.UploadDir, s.cfg.AttachmentDir}
	target, err := checkReplaceableExportDir(outDir, keepDirs...)
	if err != nil {
		return err
	}
	restored, err := recoverCleanExport(target, keepDirs...)
	if err != nil {
		return err
	}
	if restored {
		// 戻した前回の書き出しも、入れ替えてよいか確かめ直す。
		if _, err := checkReplaceableExportDir(outDir, keepDirs...); err != nil {
			return err
		}
	}
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return fmt.Errorf("export: create parent dir %q: %w", parent, err)
	}
	// 同じ親フォルダに作り、入れ替えを同じドライブ内の名前の変更だけで済ませる。
	tmp, old := cleanExportSiblings(target)
	if err := os.Mkdir(tmp, 0755); err != nil {
		return fmt.Errorf("export: create temp dir: %w", err)
	}
	if err := os.Chmod(tmp, 0755); err != nil {
		os.RemoveAll(tmp)
		return fmt.Errorf("export: chmod temp dir: %w", err)
	}
	if err := s.exportInto(ctx, tmp, override, rep); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	if err := writeExportMarker(tmp); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	rep.FilesCount++
	if _, err := os.Lstat(target); os.IsNotExist(err) {
		if err := exportRename(tmp, target); err != nil {
			os.RemoveAll(tmp)
			return fmt.Errorf("export: move %q into place: %w", tmp, err)
		}
		return nil
	}
	if err := exportRename(target, old); err != nil {
		os.RemoveAll(tmp)
		return fmt.Errorf("export: move previous export %q aside: %w", target, err)
	}
	if err := exportRename(tmp, target); err != nil {
		// 新しい書き出しを置けなかったときは、前回の書き出しを元の場所に戻す。戻せなければ退避先に残し、
		// 次の Clean の書き出しで戻す。
		if rerr := exportRename(old, target); rerr != nil {
			return fmt.Errorf("export: move %q into place: %w (previous export left at %q: %v)", tmp, err, old, rerr)
		}
		os.RemoveAll(tmp)
		return fmt.Errorf("export: move %q into place: %w", tmp, err)
	}
	if _, err := checkReplaceableExportDir(old, keepDirs...); err != nil {
		rep.Warnings = append(rep.Warnings, "入れ替えた前回の書き出しのフォルダが、SORUS の書き出しだと確かめられなかった（印が無い・大事なファイルがあるなど）ため、消さずに残しました。"+
			"中身を確かめ、不要なら「"+old+"」フォルダを削除してください（残っている間は、次の --clean の書き出しを断ります）。")
		return nil
	}
	if err := os.RemoveAll(old); err != nil {
		rep.Warnings = append(rep.Warnings, "前回の書き出しの一部を消せませんでした。不要なら「"+old+"」フォルダを削除してください。")
	}
	return nil
}

// cleanExportSiblings は Clean の書き出しで target の隣に作る、書き出し中の一時フォルダと前回の書き出しの退避先の
// パスを返す。名前は target から決まるため、途中で止まった書き出しの跡を次の書き出しで見つけられる。
func cleanExportSiblings(target string) (tmp, old string) {
	prefix := filepath.Join(filepath.Dir(target), "."+filepath.Base(target)+".export-")
	return prefix + "new", prefix + "old"
}

// recoverCleanExport は、途中で止まった Clean の書き出しの跡を片付ける。書きかけの一時フォルダは消す。退避先に前回の
// 書き出しが残っていて、target が無いか空のフォルダ（止まったあとに作り直されたもの）なら、空の target を消して前回の
// 書き出しを target に戻し、true を返す。target に中身があれば、入れ替えは済んでおり、退避先の残りは消し損ねた前回の
// 書き出しなので消す。ただし退避先も、消す前に書き出し先と同じ条件（checkReplaceableExportDir。keepDirs は
// その保存先）で確かめ、合わなければ（印の無い書類フォルダなど）消さずに ErrUnsafeExportDir を返す。触れるのは
// cleanExportSiblings の名前のフォルダと空の target だけで、同じ名前でもフォルダでないもの（ファイルやショートカット）や、
// ほかの名前のものには触れない。
func recoverCleanExport(target string, keepDirs ...string) (restored bool, err error) {
	tmp, old := cleanExportSiblings(target)
	if isPlainDir(tmp) {
		if err := os.RemoveAll(tmp); err != nil {
			return false, fmt.Errorf("export: remove leftover temp dir %q: %w", tmp, err)
		}
	}
	if !isPlainDir(old) {
		return false, nil
	}
	_, err = os.Lstat(target)
	switch {
	case os.IsNotExist(err):
	case err != nil:
		return false, fmt.Errorf("export: inspect output dir %q: %w", target, err)
	case isEmptyDir(target):
		// os.Remove は空のフォルダしか消さない（確かめたあとに中身が置かれても消さない）。
		if err := os.Remove(target); err != nil {
			return false, fmt.Errorf("export: remove empty output dir %q: %w", target, err)
		}
	default:
		if _, err := checkReplaceableExportDir(old, keepDirs...); err != nil {
			return false, fmt.Errorf("export: 前回の書き出しの退避先「%s」を消さずに残しました。中身を確かめ、不要なら削除してください: %w", old, err)
		}
		if err := os.RemoveAll(old); err != nil {
			return false, fmt.Errorf("export: remove leftover previous export %q: %w", old, err)
		}
		return false, nil
	}
	if err := exportRename(old, target); err != nil {
		return false, fmt.Errorf("export: restore previous export %q: %w", old, err)
	}
	return true, nil
}

// isPlainDir は p がフォルダ（シンボリックリンクでない）か返す。
func isPlainDir(p string) bool {
	info, err := os.Lstat(p)
	return err == nil && info.IsDir()
}

// isEmptyDir は p が中身の無いフォルダ（シンボリックリンクでない）か返す。
func isEmptyDir(p string) bool {
	if !isPlainDir(p) {
		return false
	}
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	_, err = f.Readdirnames(1)
	return err == io.EOF
}

// checkCleanExportDir は Clean の書き出しで outDir を入れ替えてよいか確かめ、絶対パスを返す。空のパス、ドライブの
// ルート、ホームフォルダ・作業中のフォルダ（とそれらを含むフォルダ）、アップロード画像・添付資料の保存先を含むフォルダ、
// フォルダでないもの・シンボリックリンク、.git やデータベースファイルを含むフォルダは ErrUnsafeExportDir で断る。
// 中身が空か、前回の書き出しの印があるかは確かめない（フォルダへの公開も、書き出し先の安全の確認にこの関数を使う。
// フォルダにある別のファイルを残して差分だけ送るため）。Clean の書き出しの入れ替えは checkReplaceableExportDir で確かめる。
func checkCleanExportDir(outDir string, keepDirs ...string) (string, error) {
	refuse := func(reason, p string) error {
		return fmt.Errorf("export: %w（%s: %s）", ErrUnsafeExportDir, reason, p)
	}
	if strings.TrimSpace(outDir) == "" {
		return "", refuse("書き出し先が空です", outDir)
	}
	target, err := filepath.Abs(outDir)
	if err != nil {
		return "", fmt.Errorf("export: resolve output dir %q: %w", outDir, err)
	}
	real := realPath(target)
	if filepath.Dir(real) == real {
		return "", refuse("ドライブ全体です", target)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && isWithin(realPath(home), real) {
		return "", refuse("ホームフォルダ、またはホームフォルダを含むフォルダです", target)
	}
	if wd, err := os.Getwd(); err == nil && isWithin(realPath(wd), real) {
		return "", refuse("作業中のフォルダ、またはそれを含むフォルダです", target)
	}
	for _, d := range keepDirs {
		if d == "" {
			continue
		}
		if abs, err := filepath.Abs(d); err == nil && isWithin(realPath(abs), real) {
			return "", refuse("画像・添付資料の保存先を含むフォルダです", target)
		}
	}
	info, err := os.Lstat(target)
	if os.IsNotExist(err) {
		return target, nil
	}
	if err != nil {
		return "", fmt.Errorf("export: inspect output dir %q: %w", target, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", refuse("ショートカット（シンボリックリンク）です", target)
	}
	if !info.IsDir() {
		return "", refuse("フォルダではありません", target)
	}
	var found error
	err = filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if name == ".git" {
			found = refuse("Git の管理フォルダ（.git）があります", p)
			return fs.SkipAll
		}
		if !d.IsDir() && isDatabaseFile(name) {
			found = refuse("データベースファイルがあります", p)
			return fs.SkipAll
		}
		return nil
	})
	if found != nil {
		return "", found
	}
	if err != nil {
		return "", fmt.Errorf("export: inspect output dir %q: %w", target, err)
	}
	return target, nil
}

// checkReplaceableExportDir は Clean の書き出しで outDir を入れ替えてよいか確かめ、絶対パスを返す。checkCleanExportDir で
// 危ない場所を断ったうえで、既にあるフォルダは、空か、前回の書き出しの印（exportMarkerFile）があるときだけ許す
// （書類フォルダのような、中身があって印の無いフォルダは、入れ替えで消えてしまうため ErrUnsafeExportDir で断る）。
func checkReplaceableExportDir(outDir string, keepDirs ...string) (string, error) {
	target, err := checkCleanExportDir(outDir, keepDirs...)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(target)
	if os.IsNotExist(err) {
		return target, nil
	}
	if err != nil {
		return "", fmt.Errorf("export: inspect output dir %q: %w", target, err)
	}
	if !info.IsDir() || isEmptyDir(target) {
		return target, nil
	}
	if !hasExportMarker(target) {
		return "", fmt.Errorf("export: %w（空のフォルダではなく、SORUS の書き出し（%s）の印もありません: %s）", ErrUnsafeExportDir, exportMarkerFile, target)
	}
	return target, nil
}

// realPath はシンボリックリンクをたどった絶対パスを返す。まだ無いパスはそのまま返す。
func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// isWithin は p が dir と同じか、dir の中にあるかを返す。
func isWithin(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// isDatabaseFile は SQLite のデータベース（とその WAL・共有メモリ・ジャーナル）のファイル名か返す。
func isDatabaseFile(name string) bool {
	lower := strings.ToLower(name)
	for _, ext := range []string{".db", ".sqlite", ".sqlite3", ".db-wal", ".db-shm", ".db-journal"} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

// baseURLWarnings は公開サイトURLが未設定、またはこのパソコンの中だけのアドレス（localhost など）のときの注意を返す。
// canonical・OGP・フィード・サイトマップの絶対 URL が公開先で正しくならないため、書き出しは止めずに知らせる。
func baseURLWarnings(base string) []string {
	const fix = "「サイト基本設定」の「公開サイトURL」に、公開するサイトのアドレス（例: https://media.example.jp）を入力してから、もう一度書き出してください。"
	base = strings.TrimSpace(base)
	if base == "" {
		return []string{"公開サイトURLが設定されていません。SNS で共有したときのリンクや、検索エンジン向けの情報が正しく作られません。" + fix}
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	ip := net.ParseIP(host)
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || (ip != nil && (ip.IsLoopback() || ip.IsUnspecified())) {
		return []string{"公開サイトURLが「" + base + "」のままです。このパソコンの中でしか開けないアドレスのため、SNS で共有したときのリンクや、検索エンジン向けの情報が正しく作られません。" + fix}
	}
	return nil
}

// exportInto はサイト一式を outDir（作成済み）に書き出す。
func (s *Server) exportInto(ctx context.Context, outDir string, override *themeOverride, rep *ExportReport) error {
	effectiveBaseURL := s.getBaseURL()
	if b, ok := ctx.Value(exportBaseURLKey{}).(string); ok && b != "" {
		effectiveBaseURL = b
	}
	// now は読者に見せる記事を決める、書き出しを始めた時刻。文脈に入れて内部要求（saveURL）にも渡し（nowFor）、
	// 添付資料・記事の一覧・書き出すページ・検索用インデックスをすべて同じ時刻で絞る。
	now := s.nowFor(ctx)
	ctx = context.WithValue(ctx, exportNowKey{}, now)
	// 多言語対応を OFF にしたサイト（isMultilingualEnabled）では、公開サーバーと同じく英語のページ（/en 以下）を書き出さない。
	langs := []string{"ja"}
	if s.isMultilingualEnabled() {
		langs = append(langs, "en")
	}
	// 添付資料は、ページの中のリンクを書き換えるため先に予定を決め、ページを書き出したあとでコピーする。
	attachments, err := s.planAttachmentExport(ctx, now)
	if err != nil {
		return fmt.Errorf("export: plan attachments: %w", err)
	}
	// readerPages は読者向けのページ（HTML のページ・フィード・サイトマップ・llms.txt・検索用インデックス・PWA のファイルと、
	// それらが使う静的アセット・カスタムテーマ）を書き出すか。外部表示モード（「読者が見るサイト」を設定している。
	// externalSite）では書き出さず、記事データ（/api-data/*）・OGP 画像・添付資料・アップロード画像だけを書き出す（ライブの
	// 配信の readerSite と同じ）。
	readerPages := !s.externalSite()
	// 1. 静的アセット（埋め込み static/）の書き出し
	if readerPages {
		if err := fs.WalkDir(static.FS, ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			dest := filepath.Join(outDir, "static", p)
			if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
				return err
			}
			data, err := static.FS.ReadFile(p)
			if err != nil {
				return err
			}
			if err := os.WriteFile(dest, data, 0644); err != nil {
				return err
			}
			rep.FilesCount++
			return nil
		}); err != nil {
			return fmt.Errorf("export: copy static assets: %w", err)
		}
	}

	// 2. アップロード画像（uploads/）は、書き出すページが使うものだけを、ページを書き出したあとでコピーする（9.）。
	// ページの中の画像の参照は、書き出すときに集める。
	uploads := newUploadRefs(effectiveBaseURL)

	// 3.5 使うテーマがカスタムテーマなら、そのファイルを公開サーバーと同じ URL（/custom-themes/<id>/）に書き出す。
	if readerPages {
		if err := s.exportCustomTheme(outDir, s.exportTheme(override), &rep.FilesCount); err != nil {
			return fmt.Errorf("export: copy custom theme: %w", err)
		}
	}

	// 4. URL を GET してファイルに書き出すヘルパー。静的エクスポートの内部要求として送る。
	saveResponse := func(urlPath, targetFile string, wantStatus int) error {
		req := httptest.NewRequest(http.MethodGet, urlPath, nil)
		req = req.WithContext(context.WithValue(ctx, staticExportKey{}, true))
		rec := s.serveInternal(req, override)
		if rec.Code != wantStatus {
			return fmt.Errorf("status %d for %s", rec.Code, urlPath)
		}
		if wantStatus == http.StatusNotFound && !strings.HasPrefix(rec.Header().Get(echo.HeaderContentType), echo.MIMETextHTML) {
			return fmt.Errorf("expected an HTML error page for %s", urlPath)
		}
		if err := os.MkdirAll(filepath.Dir(targetFile), 0755); err != nil {
			return err
		}
		body := attachments.rewriteLinks(rec.Body.Bytes())
		uploads.scan(body)
		if err := os.WriteFile(targetFile, body, 0644); err != nil {
			return err
		}
		rep.PagesCount++
		return nil
	}
	saveURL := func(urlPath, targetFile string) error {
		return saveResponse(urlPath, targetFile, http.StatusOK)
	}

	// 5. フィード・サイトマップなど、サイトに1つずつのファイルの書き出し
	if readerPages {
		files := []string{"/sitemap.xml", "/llms.txt", "/llms-full.txt", "/robots.txt", "/manifest.json", "/sw.js"}
		// フィードは言語ごと。英語のフィードは、ほかの /en のページと同じく多言語対応が ON のときに書き出す。
		for _, lang := range langs {
			files = append(files, feedPath(lang))
		}
		for _, f := range files {
			if err := saveURL(f, filepath.Join(outDir, strings.TrimPrefix(f, "/"))); err != nil {
				return fmt.Errorf("export: %s: %w", strings.TrimPrefix(f, "/"), err)
			}
		}
		if err := saveResponse("/404.html", filepath.Join(outDir, "404.html"), http.StatusNotFound); err != nil {
			return fmt.Errorf("export: 404.html: %w", err)
		}
		if err := s.writeSearchIndex(ctx, filepath.Join(outDir, filepath.FromSlash(strings.TrimPrefix(searchIndexPath, "/")))); err != nil {
			return fmt.Errorf("export: search index: %w", err)
		}
		rep.FilesCount++
	}

	// 5.8 静的ホスティング（Cloudflare Pages / Netlify 等）向けの _headers ファイル出力。カスタムテーマのファイルと
	// アップロードした画像（SVG を含む）には、公開サーバー（handleCustomThemeAsset・uploadCSPMiddleware）と同じ sandbox の
	// CSP を付ける。ホスティングは当てはまる規則のヘッダーをすべて付ける（同じ名前は2つの方針になり、どちらも効く）。
	// Headless 向けの公開データ（/api-data/*）には、公開サーバー（HeadlessDataHeadersMiddleware）と同じ CORS・検索除外を付ける。
	csp := buildPublicCSP(string(s.getAnalyticsTag()))
	headersContent := "/*\n  Content-Security-Policy: " + csp + "\n  X-Content-Type-Options: nosniff\n  X-Frame-Options: SAMEORIGIN\n  Referrer-Policy: strict-origin-when-cross-origin\n" +
		headlessDataPrefix + "/*\n  Content-Type: " + headlessContentType + "\n  Access-Control-Allow-Origin: *\n  X-Robots-Tag: noindex\n" +
		CustomThemeURLPrefix + "*\n  Content-Security-Policy: " + customThemeAssetCSP + "\n" +
		UploadURLPrefix + "*\n  Content-Security-Policy: " + uploadCSP + "\n"
	if err := os.WriteFile(filepath.Join(outDir, "_headers"), []byte(headersContent), 0644); err != nil {
		return fmt.Errorf("export: _headers: %w", err)
	}
	rep.FilesCount++

	// 6. 言語ごとのページ（日本語は /、英語は /en 以下）の書き出し。トップに出すページとトップの新着記事の絞り込みは、
	// 公開サーバーのトップ・固定ページ（publicFrontPage・handlePublicPage）と同じ frontPageSlugs・frontListCategory で決め、
	// 公開サーバーが転送（302）するページ送りを書き出そうとしない。
	if readerPages {
		fronts, err := s.frontPageSlugs(ctx)
		if err != nil {
			return fmt.Errorf("export: front page: %w", err)
		}
		frontCategory, err := s.frontListCategory(s.loadSiteStructure(ctx))
		if err != nil {
			return fmt.Errorf("export: front article tag: %w", err)
		}
		for _, lang := range langs {
			if err := s.exportLangPages(ctx, outDir, lang, fronts.forLang(lang), frontCategory, effectiveBaseURL, saveURL, rep); err != nil {
				return err
			}
		}
	}

	// 6.5 Headless 向けの公開データ（/api-data/*）。公開サーバーの応答をそのまま保存する。読者に見える記事・固定ページは、
	// HTML のページ（6.）と記事データで同じもの。
	ogSlugs, err := s.exportHeadlessData(ctx, outDir, saveURL, rep)
	if err != nil {
		return fmt.Errorf("export: headless data: %w", err)
	}

	// 7. 動的 OGP 画像（og-image/）の書き出し。公開サーバーと同じ URL で開けるようにする。記事・固定ページの OGP 画像
	// （exportHeadlessData）と、トップ・一覧・カテゴリ・検索のページが使うサイト全体の OGP 画像（siteOGImageURL。カスタム画像を
	// 設定していれば /uploads/ の画像として 9. でコピーする）。英語のサイト全体の OGP 画像は、多言語対応が ON なら書き出す。
	if err := s.exportOGImages(ctx, outDir, append(ogSlugs, siteOGImageSlug), override, rep); err != nil {
		return fmt.Errorf("export: og images: %w", err)
	}
	if s.isMultilingualEnabled() {
		if err := s.exportOGImage(ctx, outDir, "en", siteOGImageSlug, override); err != nil {
			return fmt.Errorf("export: english og image: %w", err)
		}
		rep.FilesCount++
	}

	// 8. 公開中の記事の添付資料（attachments/）のコピー。保存先のフォルダごとはコピーしない。
	if err := s.copyPlannedAttachments(ctx, outDir, now, attachments, rep); err != nil {
		return fmt.Errorf("export: copy attachments: %w", err)
	}
	// 9. 書き出したページが使うアップロード画像（uploads/）のコピー。保存先のフォルダごとはコピーしない。
	if err := s.copyReferencedUploads(ctx, outDir, uploads, rep); err != nil {
		return fmt.Errorf("export: copy uploads: %w", err)
	}
	return nil
}

// exportLangPages は言語 lang のページ一式（トップ・検索ページ・記事の一覧・記事・固定ページ・カテゴリページと、一覧の
// ページ送り）を outDir に書き出す。英語は en/ の下に置く。front は lang のトップに出す固定ページのスラッグ（無ければ空で、
// トップは frontCategory の新着記事の一覧）。一覧のページ数は公開サーバーの一覧と同じ publicListCondition で数え
// （publishedPostCountByLang）、書き出すカテゴリページは categoryPagesByLang で決める。saveURL は内部要求の応答を書き出す。
// ページが使う動的 OGP 画像は、同じ記事・固定ページについて exportHeadlessData が集める。
func (s *Server) exportLangPages(ctx context.Context, outDir, lang, front string, frontCategory int64, baseURL string,
	saveURL func(urlPath, targetFile string) error, rep *ExportReport) error {
	prefix := langPathPrefix(lang)
	var root []string
	label := ""
	if lang == "en" {
		root, label = []string{"en"}, "en "
	}
	// dest は言語のフォルダ（英語は en/）の下の parts/index.html を、書き出し先の中に収まると確かめて返す。
	dest := func(parts ...string) (string, error) {
		return safeSubpath(outDir, append(append(slices.Clone(root), parts...), "index.html")...)
	}
	// savePages は一覧 listPath（1ページ目は parts/index.html）の全ページを、公開サーバーと同じ URL（pagedURL:
	// <listPath>/page/N）で開ける parts/page/N/index.html に書き出す。
	savePages := func(listPath string, categoryID int64, parts ...string) error {
		total, err := s.publishedPostCountByLang(ctx, categoryID, lang)
		if err != nil {
			return err
		}
		for n := 1; n == 1 || n <= (total+publicPerPage-1)/publicPerPage; n++ {
			sub := parts
			if n > 1 {
				sub = append(slices.Clone(parts), "page", strconv.Itoa(n))
			}
			target, err := dest(sub...)
			if err != nil {
				return err
			}
			if err := saveURL(pagedURL(listPath, n), target); err != nil {
				return err
			}
		}
		return nil
	}
	// saveStub はトップに出しているページの target に、トップへ転送する HTML を置く。公開サーバーはそのページを
	// トップへ転送（302）するが、静的ホスティングでは転送を設定できないため。
	saveStub := func(target string) error {
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(target, []byte(s.frontRedirectStub(lang, baseURL)), 0644); err != nil {
			return err
		}
		rep.PagesCount++
		return nil
	}

	// トップ。固定ページを出さないトップは新着記事の一覧で、ページ送り（/page/N）がある。
	if front != "" {
		target, err := dest()
		if err != nil {
			return err
		}
		if err := saveURL(prefix+"/", target); err != nil {
			return fmt.Errorf("export: %sindex.html: %w", label, err)
		}
	} else if err := savePages(prefix+"/", frontCategory); err != nil {
		return fmt.Errorf("export: %sfront list pages: %w", label, err)
	}
	// サイト内検索は、検索用インデックスをブラウザで絞り込むページにする（静的ホスティングでは /search が /search/ になる）。
	target, err := dest("search")
	if err != nil {
		return err
	}
	if err := saveURL(prefix+"/search", target); err != nil {
		return fmt.Errorf("export: %ssearch/index.html: %w", label, err)
	}
	if err := savePages(prefix+articlesListPath, 0, "articles"); err != nil {
		return fmt.Errorf("export: %sarticles list pages: %w", label, err)
	}

	// 公開中の記事・固定ページ。予約中の記事（公開日時が未来）は、公開サイトと同じく publishedCondition で除く。
	// 予約語（articles・static など）は固定ページのスラッグに使えないため、記事・アセットの出力先とは重ならない。
	var items []struct {
		Slug string       `db:"slug"`
		Kind article.Kind `db:"kind"`
	}
	if err := s.db.SelectContext(ctx, &items, `SELECT a.slug, a.kind FROM articles a
		WHERE a.kind IN (?, ?) AND `+pageNavLangCondition(lang)+` AND `+publishedCondition+`
		ORDER BY julianday(a.published_at) DESC, a.id`, article.KindPost, article.KindPage, article.StatusPublished, s.nowFor(ctx)); err != nil {
		return fmt.Errorf("export: list published %sarticles: %w", label, err)
	}
	for _, it := range items {
		if it.Kind == article.KindPost {
			target, err := dest("articles", it.Slug)
			if err != nil {
				return fmt.Errorf("export: invalid %sarticle slug %q: %w", label, it.Slug, err)
			}
			if err := saveURL(prefix+articlePath(it.Slug), target); err != nil {
				return fmt.Errorf("export: %sarticle %q: %w", label, it.Slug, err)
			}
			continue
		}
		if article.IsReservedPageSlug(it.Slug) {
			return fmt.Errorf("export: %spage slug %q is reserved", label, it.Slug)
		}
		target, err := dest(it.Slug)
		if err != nil {
			return fmt.Errorf("export: invalid %spage slug %q: %w", label, it.Slug, err)
		}
		// トップに出しているページは公開サーバーと同じくトップが唯一の URL。古いリンクをトップへ送る転送用の HTML を置く。
		if it.Slug == front {
			if err := saveStub(target); err != nil {
				return fmt.Errorf("export: %spage %q: %w", label, it.Slug, err)
			}
			continue
		}
		if err := saveURL(prefix+pagePath(it.Slug), target); err != nil {
			return fmt.Errorf("export: %spage %q: %w", label, it.Slug, err)
		}
	}

	// カテゴリページ（ナビゲーション・言語の切り替え・サイト構成のリンクが指すもの）。
	cats, err := s.categoryPagesByLang(ctx, lang)
	if err != nil {
		return fmt.Errorf("export: list %scategories: %w", label, err)
	}
	for _, cat := range cats {
		if _, err := dest("categories", cat.Slug); err != nil {
			return fmt.Errorf("export: invalid %scategory slug %q: %w", label, cat.Slug, err)
		}
		if err := savePages(cat.Path(lang), cat.ID, "categories", cat.Slug); err != nil {
			return fmt.Errorf("export: %scategory %q: %w", label, cat.Slug, err)
		}
	}
	return nil
}

// exportHeadlessData は Headless 向けの公開データ（/api-data/*。headless_api.go）を、公開サーバーへの内部要求の応答のまま
// saveURL で outDir/api-data/ に保存する（ライブの応答と同じ内容。添付資料のリンクの書き換えと、使う画像の収集は、ほかの
// ページと同じく saveURL が行う）。記事・固定ページ1件ずつのファイルは、一覧（articles.json・pages.json）に載るものと同じ
// 記事・固定ページ（headlessArticles・headlessPages）について書き出し、記事の数を rep に数える。ogSlugs はそのうち og:image に
// 動的 OGP 画像（/og-image/<slug>.png）を使うもの（公開ページ・記事データと同じ contentOGImage で決める。トップに出している
// ページはサイト全体の OGP 画像を使うため含めない）。HTML のページ（exportLangPages）も同じ記事・固定ページを書き出すため、
// ページが使う OGP 画像もこれで揃う。
func (s *Server) exportHeadlessData(ctx context.Context, outDir string, saveURL func(urlPath, targetFile string) error,
	rep *ExportReport) (ogSlugs []string, err error) {
	dir := strings.TrimPrefix(headlessDataPrefix, "/")
	for _, name := range []string{"site.json", "articles.json", "pages.json"} {
		if err := saveURL(headlessDataPrefix+"/"+name, filepath.Join(outDir, dir, name)); err != nil {
			return nil, err
		}
	}
	sc, err := s.headlessScope(ctx)
	if err != nil {
		return nil, err
	}
	for _, set := range []struct {
		kind string
		list func(context.Context, headlessScope) ([]publicArticle, error)
	}{{"articles", s.headlessArticles}, {"pages", s.headlessPages}} {
		items, err := set.list(ctx, sc)
		if err != nil {
			return nil, err
		}
		for _, a := range items {
			target, err := safeSubpath(outDir, dir, set.kind, a.Slug+".json")
			if err != nil {
				return nil, fmt.Errorf("invalid slug %q: %w", a.Slug, err)
			}
			if err := saveURL(headlessItemPath(set.kind, a.Slug), target); err != nil {
				return nil, err
			}
			if a.Kind == article.KindPost {
				rep.ArticlesCount++
			}
			if _, generated := s.contentOGImage(a, "", sc.isFront(a)); generated {
				ogSlugs = append(ogSlugs, a.Slug)
			}
		}
	}
	return ogSlugs, nil
}

// ogExportWorkers は静的エクスポートで動的 OGP 画像を並行に描く数の上限。1枚の描画と PNG の圧縮に 0.3 秒ほどかかるため、
// アイキャッチの無い記事が多いサイトでも書き出し（公開の自動反映）を待たせないよう、CPU の数（この上限まで）だけ並行に描く。
const ogExportWorkers = 4

// exportOGImages は動的 OGP 画像 slugs（/og-image/<slug>.png）を公開サーバーと同じハンドラー（handleOGImage）への
// 内部要求で描き、outDir/og-image/<slug>.png に書き出す。静的ホスティングは URL のエスケープ（%E3%81%82 など）を戻した
// 名前のファイルを返すため、日本語のスラッグもそのままの名前で書き出す（記事のページの articles/<slug>/index.html と同じ）。
func (s *Server) exportOGImages(ctx context.Context, outDir string, slugs []string, override *themeOverride, rep *ExportReport) error {
	slices.Sort(slugs)
	slugs = slices.Compact(slugs)
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	jobs := make(chan string)
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		written int
	)
	for range min(runtime.NumCPU(), ogExportWorkers, len(slugs)) {
		wg.Go(func() {
			for slug := range jobs {
				if err := s.exportOGImage(ctx, outDir, "ja", slug, override); err != nil {
					cancel(err)
					continue
				}
				mu.Lock()
				written++
				mu.Unlock()
			}
		})
	}
send:
	for _, slug := range slugs {
		select {
		case jobs <- slug:
		case <-ctx.Done():
			break send
		}
	}
	close(jobs)
	wg.Wait()
	rep.FilesCount += written
	return context.Cause(ctx)
}

// exportOGImage は言語 lang の動的 OGP 画像 slug を描いて outDir/og-image/<slug>.png（英語は en/og-image/）に書き出す。
func (s *Server) exportOGImage(ctx context.Context, outDir, lang, slug string, override *themeOverride) error {
	dirs := strings.Split(strings.Trim(langPathPrefix(lang)+OGImageURLPrefix, "/"), "/")
	target, err := safeSubpath(outDir, append(dirs, slug+".png")...)
	if err != nil {
		return fmt.Errorf("invalid slug %q: %w", slug, err)
	}
	path := langPathPrefix(lang) + ogImagePath(slug)
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req = req.WithContext(context.WithValue(ctx, staticExportKey{}, true))
	rec := s.serveInternal(req, override)
	if rec.Code != http.StatusOK {
		return fmt.Errorf("status %d for %s", rec.Code, path)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.WriteFile(target, rec.Body.Bytes(), 0o644)
}

// searchIndexEntry は検索用インデックス（/search-index.json）の1件。static-search.js が読む。
type searchIndexEntry struct {
	Title string `json:"title"`
	URL   string `json:"url"`
	// Kind は記事の種類（post・page）。ページには日付・カテゴリを出さない。
	Kind string `json:"kind"`
	// Lang は記事の言語コード（ja, en）。static-search.js で言語ごとに絞り込む。
	Lang string `json:"lang"`
	// Category は表示するカテゴリ名（記事の言語のもの）。CategoryKeyword は検索語を照合する日本語の名前で、
	// Category と違うときだけ入れる（公開サーバーの検索と同じく、日本語の名前で照合する）。
	Category        string `json:"category,omitempty"`
	CategoryKeyword string `json:"category_keyword,omitempty"`
	// Published は公開日時（日本時間の RFC 3339）。
	Published string `json:"published"`
	Excerpt   string `json:"excerpt,omitempty"`
	// Text は本文のテキスト（タグを除き、searchTextRunes 文字までに切り詰める）。
	Text     string          `json:"text"`
	Sections []searchSection `json:"sections,omitempty"`
}

type searchSection struct {
	ID      string `json:"id,omitempty"`
	Heading string `json:"heading,omitempty"`
	Text    string `json:"text,omitempty"`
}

// searchSections は公開本文の HTML を見出しで区切る。公開ページが描画する見出しの ID を使い、導入文や
// 見出しのない本文も検索対象にする。ブロックの間は空白で区切り、インラインの装飾で単語を分断しない。
func searchSections(body string) []searchSection {
	var sections []searchSection
	var section searchSection
	var text strings.Builder
	inHeading := false
	finish := func() {
		section.Text = strings.Join(strings.Fields(text.String()), " ")
		if section.ID != "" || section.Heading != "" || section.Text != "" {
			sections = append(sections, section)
		}
		text.Reset()
	}
	z := nethtml.NewTokenizer(strings.NewReader(body))
	for {
		switch z.Next() {
		case nethtml.ErrorToken:
			finish()
			return sections
		case nethtml.TextToken:
			text.Write(z.Text())
		case nethtml.StartTagToken, nethtml.EndTagToken, nethtml.SelfClosingTagToken:
			tag := z.Token()
			switch tag.DataAtom {
			case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
				switch tag.Type {
				case nethtml.StartTagToken:
					finish()
					section = searchSection{}
					for _, attr := range tag.Attr {
						if attr.Key == "id" {
							section.ID = attr.Val
							break
						}
					}
					inHeading = true
				case nethtml.EndTagToken:
					if inHeading {
						section.Heading = strings.Join(strings.Fields(text.String()), " ")
						text.Reset()
						inHeading = false
					}
				}
			case atom.Br, atom.Div, atom.P, atom.Li, atom.Pre, atom.Td, atom.Th, atom.Hr, atom.Blockquote,
				atom.Dd, atom.Dt, atom.Figcaption, atom.Summary:
				text.WriteByte(' ')
			}
		}
	}
}

// writeSearchIndex は公開中で公開日時を迎えた記事・ページの検索用インデックスを dest に書き出す。新しい順に並べる。
func (s *Server) writeSearchIndex(ctx context.Context, dest string) error {
	fronts, err := s.frontPageSlugs(ctx)
	if err != nil {
		return err
	}
	var items []publicArticle
	// 多言語対応が OFF なら、開けない英語の記事・ページを検索の対象にしない。
	if err := s.db.SelectContext(ctx, &items, `SELECT `+publicArticleColumns+publicArticleFrom+`WHERE `+publishedCondition+
		s.enExcludedCondition()+` ORDER BY julianday(a.published_at) DESC, a.id`, article.StatusPublished, s.nowFor(ctx)); err != nil {
		return err
	}
	index := struct {
		Articles []searchIndexEntry `json:"articles"`
	}{Articles: make([]searchIndexEntry, 0, len(items))}
	for _, a := range items {
		body := a.ContentHTML
		// 公開ページと同様に、現在のレンダラーで保存済み Markdown を描き直す。
		if a.Markdown != "" {
			if res, err := markdown.Render(a.Markdown); err == nil {
				body = res.HTML
			}
		}
		text := strings.Join(strings.Fields(html.UnescapeString(textPolicy.Sanitize(body))), " ")
		if utf8.RuneCountInString(text) > searchTextRunes {
			text = string([]rune(text)[:searchTextRunes])
		}
		itemLang := a.Lang
		if itemLang == "" {
			itemLang = "ja"
		}
		category, keyword := a.CategoryName(), ""
		if category != a.CategoryNameJa {
			keyword = a.CategoryNameJa
		}
		index.Articles = append(index.Articles, searchIndexEntry{
			Title:    a.Title,
			URL:      publicURLPath(a.Kind, a.Slug, fronts.forLang(a.Lang), a.Lang),
			Kind:     string(a.Kind),
			Lang:     itemLang,
			Category: category, CategoryKeyword: keyword,
			Published: a.PublishedAt.In(jst).Format(time.RFC3339),
			Excerpt:   a.Excerpt,
			Text:      text,
			Sections:  searchSections(body),
		})
	}
	data, err := json.Marshal(index)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return err
	}
	return os.WriteFile(dest, data, 0644)
}

// frontRedirectStub は言語 lang のトップに出しているページの /<slug>/index.html（英語は /en/<slug>/index.html）に置く、
// そのトップ（/ か /en/）へ転送する HTML を返す。検索エンジンには登録させず、正規 URL を公開サイト URL baseURL のトップと伝える。
func (s *Server) frontRedirectStub(lang, baseURL string) string {
	targetURL := langPathPrefix(lang) + "/"
	if lang != "en" {
		lang = "ja"
	}
	canonical := html.EscapeString(baseURL + targetURL)
	name := html.EscapeString(s.siteNameFor(lang))
	return `<!DOCTYPE html>
<html lang="` + lang + `">
<head>
<meta charset="utf-8">
<meta name="robots" content="noindex">
<meta http-equiv="refresh" content="0; url=` + targetURL + `">
<link rel="canonical" href="` + canonical + `">
<title>` + name + `</title>
</head>
<body><p><a href="` + targetURL + `">` + name + `</a></p></body>
</html>
`
}

// exportTheme は書き出しに使うテーマを返す（publicTheme と同じ順: --theme の上書き、保存済みの設定、theme.Default）。
func (s *Server) exportTheme(override *themeOverride) theme.Theme {
	if override != nil {
		if t, ok := s.themeCatalog().Get(override.ID); ok {
			return t
		}
	}
	return s.themeCatalog().Resolve(s.getSetting("theme", theme.Default))
}

// exportCustomTheme はカスタムテーマ t のファイルを outDir/custom-themes/<id>/ に書き出す。ビルトインテーマなら
// 何もしない（/static/ に書き出し済み）。書き出すのは公開サーバーが配信するもの（handleCustomThemeAsset）と同じ、
// customThemeAssetTypes の拡張子の通常のファイルだけで、theme.json・隠しファイル・シンボリックリンクは書き出さない。
func (s *Server) exportCustomTheme(outDir string, t theme.Theme, count *int) error {
	if !t.IsCustom || t.Dir == "" {
		return nil
	}
	dest, err := safeSubpath(outDir, strings.Trim(CustomThemeURLPrefix, "/"), t.ID)
	if err != nil {
		return err
	}
	return filepath.WalkDir(t.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(t.Dir, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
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
		src, ok := customThemeFile(t.Dir, filepath.ToSlash(rel))
		if !ok {
			return nil
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		target := filepath.Join(dest, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(target, data, 0644); err != nil {
			return err
		}
		*count++
		return nil
	})
}

// staticAttachmentDir は静的な書き出しで添付資料を置くフォルダ（書き出し先からの相対パス）。資料の URL は
// /attachments/<ファイル名>。
const staticAttachmentDir = "attachments"

// errUnsafeExportTarget は、書き出すと書き出し先の外（リンク先）などほかの場所を書き換えるおそれがあるため断ったエラー。
var errUnsafeExportTarget = errors.New("書き出し先の同じ名前の場所に、種類の違うもの（シンボリックリンクなど）があるため書き出せません。書き出し先を変えるか、そのファイルを移してください")

// attachmentExportRow は静的な書き出しで扱う添付資料の1件。
type attachmentExportRow struct {
	ID       string `db:"id"`
	FilePath string `db:"file_path"`
	Filename string `db:"filename"`
	MimeType string `db:"mime_type"`
}

// plannedAttachment は静的な書き出しに入れる予定の添付資料。File は attachments/ の中のファイル名、Filename は表示名。
type plannedAttachment struct {
	File, Filename string
}

// attachmentExport は静的な書き出しに入れる添付資料の予定（資料の ID → plannedAttachment）。skipped は公開中の記事の
// 資料のうち書き出さないものの表示名。rewrite は書き出すページなどの中の、予定した資料の公開サーバー向けの URL
// （/attachments/<id>/download。相対・絶対 URL、資料欄・本文のリンク・JSON-LD・メタタグ・Markdown のどれでも同じ文字列）を、
// ファイル名どおりに配信するだけの静的ホスティングで開ける URL（/attachments/<ファイル名>）に書き換える。
type attachmentExport struct {
	links   map[string]plannedAttachment
	skipped []string
	rewrite *strings.Replacer
}

// rewriteLinks は書き出すファイルの中身 b の、予定した添付資料へのリンクを書き換える。
func (p *attachmentExport) rewriteLinks(b []byte) []byte {
	if p.rewrite == nil {
		return b
	}
	return []byte(p.rewrite.Replace(string(b)))
}

// visibleAttachments は、公開サーバーがダウンロードさせる添付資料（handleAttachmentDownload と同じく、publishedCondition を
// now で満たす記事の資料）を返す。
func (s *Server) visibleAttachments(ctx context.Context, now time.Time) ([]attachmentExportRow, error) {
	var rows []attachmentExportRow
	if err := s.db.SelectContext(ctx, &rows, `SELECT at.id, at.file_path, at.filename, at.mime_type
		FROM attachments at JOIN articles a ON a.id = at.article_id
		WHERE `+publishedCondition+` ORDER BY at.file_path, at.id`, article.StatusPublished, now); err != nil {
		return nil, fmt.Errorf("list public attachments: %w", err)
	}
	return rows, nil
}

// planAttachmentExport は、ページを書き出す前に、静的な書き出しに入れる添付資料とリンクの書き換えを決める。対象は
// visibleAttachments の資料のうち、staticAttachmentName で静的ホスティングに置ける名前があり、保存先に通常のファイルが
// あるもの。下書き・校閲中・ゴミ箱・予約中の記事の資料、記事が無い資料、どの記事の資料でもない保存先のファイルは
// 対象にしない。対象にしない公開中の記事の資料は skipped に入れ、そのリンクは書き換えない（前回の書き出しに残る
// 古いコピーを指さない）。
func (s *Server) planAttachmentExport(ctx context.Context, now time.Time) (*attachmentExport, error) {
	plan := &attachmentExport{links: map[string]plannedAttachment{}}
	rows, err := s.visibleAttachments(ctx, now)
	if err != nil || len(rows) == 0 {
		return plan, err
	}
	src, err := os.OpenRoot(s.cfg.AttachmentDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("open attachment dir: %w", err)
	}
	if src != nil {
		defer src.Close()
	}
	var pairs []string
	for _, r := range rows {
		name, ok := staticAttachmentName(r)
		if ok && src != nil {
			info, err := src.Lstat(name)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("inspect attachment %q: %w", name, err)
			}
			ok = err == nil && info.Mode().IsRegular()
		} else {
			ok = false
		}
		if !ok {
			plan.skipped = append(plan.skipped, r.Filename)
			continue
		}
		plan.links[r.ID] = plannedAttachment{File: name, Filename: r.Filename}
		pairs = append(pairs, AttachmentURLPrefix+r.ID+"/download", AttachmentURLPrefix+name)
	}
	if len(pairs) > 0 {
		plan.rewrite = strings.NewReplacer(pairs...)
	}
	return plan, nil
}

// staticAttachmentName は添付資料 r を静的な書き出しに置くファイル名（保存ファイル名と同じ）を返す。静的ホスティングは
// ファイル名の拡張子で形式（Content-Type）を決めて返すため、拡張子が添付を許可した形式（attachmentTypes）で、その形式が
// 資料の形式（mime_type）と同じもの（保存した資料はかならずそうなる）に限る。ページとして開かれる拡張子（.html など）や
// 形式の食い違い（DB の改ざんなど）は断る。ID と、保存ファイル名の拡張子を除いた部分は、URL でもファイル名でもそのまま
// 使える英数字・-・_ だけのもの（保存した資料は乱数の16進数）に限る。
func staticAttachmentName(r attachmentExportRow) (string, bool) {
	ext := path.Ext(r.FilePath)
	typ, ok := attachmentTypes[ext]
	if !ok || typ.MIME != r.MimeType || !isSafeAttachmentToken(r.ID) || !isSafeAttachmentToken(strings.TrimSuffix(r.FilePath, ext)) {
		return "", false
	}
	return r.FilePath, true
}

// attachmentDownloadPattern は公開サイトの添付資料のダウンロード URL（/attachments/<id>/download）。<id> は
// isSafeAttachmentToken と同じ形。
var attachmentDownloadPattern = regexp.MustCompile(regexp.QuoteMeta(AttachmentURLPrefix) + `([A-Za-z0-9_-]{1,64})/download`)

// attachmentDownloadIDs は s の中のダウンロード URL（attachmentDownloadPattern）が指す添付資料の ID を返す。
func attachmentDownloadIDs(s string) []string {
	var ids []string
	for _, m := range attachmentDownloadPattern.FindAllStringSubmatch(s, -1) {
		ids = append(ids, m[1])
	}
	return ids
}

// attachmentLinks は添付資料の ID → ライブ・静的のどちらでも開ける共通の URL（/attachments/<保存ファイル名>）。
type attachmentLinks map[string]string

// rewriteLinks は s の中の、links にある添付資料のダウンロード URL（/attachments/<id>/download。相対・絶対 URL のどちらも）を
// 共通の URL に書き換える。
func (links attachmentLinks) rewriteLinks(s string) string {
	if len(links) == 0 {
		return s
	}
	pairs := make([]string, 0, 2*len(links))
	for _, id := range slices.Sorted(maps.Keys(links)) {
		pairs = append(pairs, AttachmentURLPrefix+id+"/download", links[id])
	}
	return strings.NewReplacer(pairs...).Replace(s)
}

// staticAttachmentLinks は ids の添付資料のうち、時刻 now に公開中の記事の資料で、静的な書き出しに置ける名前
// （staticAttachmentName）があるものの共通の URL を返す。Headless 向けの公開データ（headlessBodyOf）はこの URL で
// 添付資料を指し、ライブの応答（handleAttachmentFile が同じ URL で返す）と静的な書き出し（planAttachmentExport が同じ名前で
// 置く）が書き換えなしで一致する。公開中でない記事の資料（下書きの記事の資料を本文から指したものなど）は含めない。
func (s *Server) staticAttachmentLinks(ctx context.Context, ids []string, now time.Time) (attachmentLinks, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	slices.Sort(ids)
	q, args, err := sqlx.In(`SELECT at.id, at.file_path, at.filename, at.mime_type
		FROM attachments at JOIN articles a ON a.id = at.article_id
		WHERE at.id IN (?) AND `+publishedCondition, slices.Compact(ids), article.StatusPublished, now)
	if err != nil {
		return nil, err
	}
	var rows []attachmentExportRow
	if err := s.db.SelectContext(ctx, &rows, s.db.Rebind(q), args...); err != nil {
		return nil, fmt.Errorf("list public attachments: %w", err)
	}
	links := attachmentLinks{}
	for _, r := range rows {
		if name, ok := staticAttachmentName(r); ok {
			links[r.ID] = AttachmentURLPrefix + name
		}
	}
	return links, nil
}

// handleAttachmentFile は公開中の記事の添付資料を、静的な書き出しと同じ URL（/attachments/<保存ファイル名>）で返す
// （GET だけ。ダウンロード数を数える）。Headless 向けの公開データの添付資料のリンク（staticAttachmentLinks）を、公開サーバー・
// デスクトップでも開けるようにする。静的な書き出しに置かない資料（staticAttachmentName が断るもの）と、公開中でない記事の
// 資料は、無いものとして 404。
func (s *Server) handleAttachmentFile(c echo.Context) error {
	ctx := c.Request().Context()
	var att attachmentView
	err := s.db.GetContext(ctx, &att, `SELECT at.id, at.article_id, at.filename, at.file_path, at.file_size,
			at.mime_type, at.download_count, at.created_at
		FROM attachments at JOIN articles a ON a.id = at.article_id
		WHERE at.file_path = ? AND `+publishedCondition+` ORDER BY at.id LIMIT 1`, c.Param("file"), article.StatusPublished, s.nowFor(ctx))
	if errors.Is(err, sql.ErrNoRows) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	if _, ok := staticAttachmentName(attachmentExportRow{ID: att.ID, FilePath: att.FilePath, Filename: att.Filename, MimeType: att.MimeType}); !ok {
		return echo.ErrNotFound
	}
	return s.serveAttachment(c, att, true)
}

// isSafeAttachmentToken は s が1〜64文字の英数字・-・_ だけか返す。
func isSafeAttachmentToken(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !isASCIILetter(c) && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// copyPlannedAttachments は、ページを書き出したあとで、予定した添付資料を outDir/attachments/ にコピーする。コピーの直前に
// 記事が今も読者に見えるか（publishedCondition を同じ now で）確かめ直し、書き出しの途中で公開をやめた・消した記事の資料は
// コピーしない（その記事のページは途中の状態で書き出していることがあるため、もう一度書き出すよう注意に出す）。同じ保存
// ファイルを指す資料は1つのファイルを共有する。保存先の資料が無い・通常のファイルでない（調べたあとに差し替えられた
// ものを含む）ものは書き出さず、skipped とあわせて注意に出す。書き出し先の attachments/ に前からあるほかのファイル
// （前回の書き出しで出した、その後に非公開にした記事の資料など）は消さず、残っている件数を注意に出す（Clean の書き出し・
// ExportToTemp は空のフォルダに書き出すため残らない）。
func (s *Server) copyPlannedAttachments(ctx context.Context, outDir string, now time.Time, plan *attachmentExport, rep *ExportReport) error {
	beforeAttachmentCopy()
	out, err := os.OpenRoot(outDir)
	if err != nil {
		return fmt.Errorf("open output dir: %w", err)
	}
	defer out.Close()
	skipped := plan.skipped
	exported := map[string]bool{}
	withdrawn := 0
	if len(plan.links) > 0 {
		rows, err := s.visibleAttachments(ctx, now)
		if err != nil {
			return err
		}
		visible := make(map[string]bool, len(rows))
		for _, r := range rows {
			if p, ok := plan.links[r.ID]; ok && p.File == r.FilePath {
				visible[r.ID] = true
			}
		}
		src, err := os.OpenRoot(s.cfg.AttachmentDir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("open attachment dir: %w", err)
		}
		if src != nil {
			defer src.Close()
		}
		ids := slices.Sorted(maps.Keys(plan.links))
		dirReady := false
		for _, id := range ids {
			p := plan.links[id]
			if !visible[id] {
				withdrawn++
				continue
			}
			if exported[p.File] {
				continue
			}
			copied := false
			if src != nil {
				if !dirReady {
					if err := ensureExportDir(out, staticAttachmentDir); err != nil {
						return err
					}
					dirReady = true
				}
				if copied, err = copyAttachmentFile(src, out, p.File); err != nil {
					return fmt.Errorf("%q: %w", p.File, err)
				}
			}
			if !copied {
				skipped = append(skipped, p.Filename)
				continue
			}
			exported[p.File] = true
			rep.FilesCount++
		}
	}
	if len(skipped) > 0 {
		names := "「" + strings.Join(skipped[:min(len(skipped), 3)], "」「") + "」"
		if len(skipped) > 3 {
			names += " など"
		}
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("公開中の記事の添付資料のうち %d 件（%s）は、ファイルが見つからないか、保存先の情報が正しくないため書き出しませんでした。記事の編集画面で資料を添付し直してください。", len(skipped), names))
	}
	if withdrawn > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("書き出しの途中で公開をやめた記事の添付資料 %d 件は書き出しませんでした。その記事のページが書き出されていることがあるため、もう一度書き出して（反映して）ください。", withdrawn))
	}
	leftover, err := countLeftoverFiles(out, staticAttachmentDir, exported)
	if err != nil {
		return err
	}
	if leftover > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("書き出し先の「%s」フォルダに、今回は書き出さなかったファイルが %d 件残っています（公開をやめた記事の添付資料かもしれません）。公開しないファイルなら削除するか、前回の書き出しの残りを消す書き出し（--clean）で書き出し直してください。", filepath.Join(outDir, staticAttachmentDir), leftover))
	}
	return nil
}

// copyAttachmentFile は保存先 src の添付資料 name を書き出し先 out の attachments/name にコピーし、コピーしたか返す
// （copyExportSource）。
func copyAttachmentFile(src, out *os.Root, name string) (bool, error) {
	return copyExportSource(src, out, name, filepath.Join(staticAttachmentDir, name), beforeAttachmentOpen)
}

// copyExportSource は保存先 src のファイル name を書き出し先 out の dest（out からの相対パス）にコピーし、コピーしたか
// 返す。name が無いか通常のファイルでない（シンボリックリンク・フォルダなど。調べてから開くまでに差し替えられたものを
// 含む）ときはコピーせず false を返す。beforeOpen は調べてから開くまでの間に呼ぶ。src・out は os.Root のため、どちらも
// フォルダの外を指すシンボリックリンクはたどらない。
func copyExportSource(src, out *os.Root, name, dest string, beforeOpen func(string)) (bool, error) {
	info, err := src.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	beforeOpen(name)
	in, err := src.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil {
		return false, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return false, nil
	}
	return true, writeExportFile(out, dest, in)
}

// ensureExportDir は書き出し先 root の name のフォルダを用意する。無ければ作り、フォルダでないもの（シンボリックリンク・
// ファイルなど）なら、中身を変えずに errUnsafeExportTarget を返す。
func ensureExportDir(root *os.Root, name string) error {
	if err := root.Mkdir(name, 0755); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%w（%s）", errUnsafeExportTarget, name)
	}
	return nil
}

// writeExportFile は書き出し先 root の name（root からの相対パス）に r の中身を書く。同じフォルダの一時ファイルに書いて
// から名前を変えて置き換えるため、name にもともとあるファイルのリンク先（ハードリンク・シンボリックリンク）を書き換えない。
// name が通常のファイルでない（シンボリックリンク・フォルダなど）ときは、何も変えずに errUnsafeExportTarget を返す。
// root の外を指すシンボリックリンクは os.Root がたどらないため、確かめたあとに差し替えられても root の外には書かない。
func writeExportFile(root *os.Root, name string, r io.Reader) error {
	info, err := root.Lstat(name)
	switch {
	case err == nil && !info.Mode().IsRegular():
		return fmt.Errorf("%w（%s）", errUnsafeExportTarget, name)
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return err
	}
	suffix, err := newAttachmentID()
	if err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(name), ".sorus-export-"+suffix+".tmp")
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = root.Rename(tmp, name)
	}
	if err != nil {
		root.Remove(tmp)
		return err
	}
	return nil
}

// countLeftoverFiles は書き出し先 root の dir（attachments）フォルダにある、今回書き出した exported（dir の中の
// ファイル名）以外のファイルの数を返す。dir が無いかフォルダでなければ 0。中のフォルダもたどり、シンボリックリンクは
// たどらずに1件と数える。
func countLeftoverFiles(root *os.Root, dir string, exported map[string]bool) (int, error) {
	info, err := root.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.IsDir() {
		return 0, nil
	}
	n := 0
	err = fs.WalkDir(root.FS(), dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || exported[strings.TrimPrefix(p, dir+"/")] {
			return nil
		}
		n++
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("inspect %q: %w", dir, err)
	}
	return n, nil
}

// safeSubpath は baseDir 内に安全に収まる相対サブパスを検証・解決する。
// パストラバーサル（.. や絶対パス）が含まれる場合はエラーを返す。
func safeSubpath(baseDir string, parts ...string) (string, error) {
	for _, part := range parts {
		if strings.Contains(part, "..") || strings.Contains(part, "/") || strings.Contains(part, "\\") {
			// ディレクトリ区切り文字やトラバーサル文字の混入を拒否（ただし index.html などの固定要素は除く）
			if part != "articles" && part != "categories" && part != "index.html" {
				return "", fmt.Errorf("invalid path element %q contains forbidden characters", part)
			}
		}
	}

	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}
	target := filepath.Join(append([]string{absBase}, parts...)...)
	rel, err := filepath.Rel(absBase, target)
	if err != nil || strings.HasPrefix(rel, "..") || rel == "." {
		return "", fmt.Errorf("path %q escapes base directory %q", target, baseDir)
	}
	return target, nil
}

// staticUploadDir は静的な書き出しでアップロード画像を置くフォルダ（書き出し先からの相対パス）。画像の URL は公開サーバーと
// 同じ /uploads/<名前>。
const staticUploadDir = "uploads"

// beforeUploadOpen は保存先の画像 name を調べてから開くまでの間に呼ぶ（書き出しの途中の差し替えを再現するテストで差し替える）。
var beforeUploadOpen = func(name string) {}

// uploadRefs は書き出すファイルの中の、アップロード画像（UploadURLPrefix 以下）への参照を集める。公開ページが使う画像
// （記事・固定ページの本文とアイキャッチ・その生成サイズの srcset・カード・ギャラリー・Favicon・og:image・JSON-LD・
// フィードなど）は、どれも描画したページの中に URL として現れるため、描画と同じ判定を別に持たずに、書き出すページ
// そのものから集める。ページの描画に使わないもの（独自テーマのファイルは CSS からの相対参照だけ）は集めない。
type uploadRefs struct {
	// own はこのサイトの絶対 URL で /uploads/ の直前に来る部分（公開サイト URL の https://・http://・// の形）。
	own []string
	// names は参照された画像の、保存先からの相対パス（URL のエスケープを戻したもの）。
	names map[string]bool
}

// newUploadRefs は公開サイト URL が baseURL のサイトの参照を集める uploadRefs を返す。
func newUploadRefs(baseURL string) *uploadRefs {
	r := &uploadRefs{names: map[string]bool{}}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if scheme, rest, ok := strings.Cut(base, "://"); ok && rest != "" && (strings.EqualFold(scheme, "https") || strings.EqualFold(scheme, "http")) {
		r.own = []string{"https://" + rest, "http://" + rest, "//" + rest}
	}
	return r
}

// scan は書き出すファイルの中身 b の、このサイトのアップロード画像への参照を集める。参照は、/uploads/ の直前が URL の
// 区切り（引用符・括弧・空白・=・,・; など。文字参照 &#34; の ; を含む）か、このサイトの絶対 URL のもの。ほかのサイトの
// URL・ほかのパスの一部（/static/uploads/ など）は参照としない。JSON の中の \/ は / として読む。名前は ? # や区切りの前
// までで、URL のエスケープを戻し、保存先の外・隠しファイル（書きかけのファイルなど）を指すものは除く（uploadRefName）。
func (r *uploadRefs) scan(b []byte) {
	s := strings.ReplaceAll(string(b), `\/`, "/")
	for i := 0; ; {
		j := strings.Index(s[i:], UploadURLPrefix)
		if j < 0 {
			return
		}
		start := i + j
		i = start + len(UploadURLPrefix)
		if !r.ownRef(s[:start]) {
			continue
		}
		end := i
		for end < len(s) && !isUploadRefEnd(s[end]) {
			end++
		}
		if name, ok := uploadRefName(s[i:end]); ok {
			r.names[name] = true
		}
		i = end
	}
}

// ownRef は、直前が before の /uploads/ がこのサイトの画像の URL（サイト内のパスか、このサイトの絶対 URL）か返す。
func (r *uploadRefs) ownRef(before string) bool {
	if before == "" || isUploadRefDelimiter(before[len(before)-1]) {
		return true
	}
	// 公開サイト URL が / で終わる設定のときの "https://example.jp//uploads/..." も、このサイトの URL として読む。
	before = strings.TrimRight(before, "/")
	for _, p := range r.own {
		if n := len(before) - len(p); n >= 0 && strings.EqualFold(before[n:], p) && (n == 0 || isUploadRefDelimiter(before[n-1])) {
			return true
		}
	}
	return false
}

// isUploadRefDelimiter は c が URL の外の文字（URL の前の区切り）か返す。英数字と、URL のパス・ホストに使う記号でなければ区切り。
func isUploadRefDelimiter(c byte) bool {
	return !isASCIILetter(c) && (c < '0' || c > '9') && strings.IndexByte(`-._~%+/\:@]!$*`, c) < 0
}

// isUploadRefEnd は c が画像の URL のパスの終わり（空白・引用符・括弧・クエリ・フラグメント・文字参照など）か返す。
func isUploadRefEnd(c byte) bool {
	return c <= ' ' || c == 0x7f || strings.IndexByte("\"'<>()\\?#&,;|[]{}^`*", c) >= 0
}

// uploadRefName は /uploads/ に続く URL のパス raw を、保存先からの相対パスにして返す。エスケープした区切り（%2F・%5C）、
// 戻せないエスケープ、空・隠し（. で始まる。.. を含む）の要素、制御文字・バックスラッシュ・コロン、UTF-8 でないものは断る。
func uploadRefName(raw string) (string, bool) {
	lower := strings.ToLower(raw)
	if raw == "" || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
		return "", false
	}
	name, err := url.PathUnescape(raw)
	if err != nil || !utf8.ValidString(name) || strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r == 0x7f || r == '\\' || r == ':' }) {
		return "", false
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") {
			return "", false
		}
	}
	return name, true
}

// copyReferencedUploads は、ページを書き出したあとで、書き出したページが使うアップロード画像・動画（refs。<img> の src・
// srcset、<video> の src などの /uploads/ の参照で、ファイルの種類は問わない）だけを保存先から outDir/uploads/ にコピーする。
// 下書き・校閲中・ゴミ箱・予約中の記事だけが使う画像・動画、どこにも使われない画像・動画は出さない（保存先の元のファイルはそのまま）。保存先で通常のファイルでないもの（シンボリックリンク・フォルダ。途中のフォルダが
// そうなものや、調べたあとに差し替えられたものを含む）と、sorus が管理する画像（メディアの行・Favicon の設定）でファイルが
// 無いものは書き出さず、注意に出す。sorus が管理していない名前でファイルも無いもの（本文の説明の中の例など）は黙って
// 除く。書き出し先の uploads/ に前からあるほかのファイルは消さず、残っている件数を注意に出す（Clean の書き出し・
// ExportToTemp は空のフォルダに書き出すため残らない）。書き出し先の uploads やその中のフォルダがシンボリックリンクなどなら
// 失敗にする（ensureExportDir・writeExportFile）。
func (s *Server) copyReferencedUploads(ctx context.Context, outDir string, refs *uploadRefs, rep *ExportReport) error {
	out, err := os.OpenRoot(outDir)
	if err != nil {
		return fmt.Errorf("open output dir: %w", err)
	}
	defer out.Close()
	exported := map[string]bool{}
	var invalid, missing []string // 書き出さなかった参照（missing は保存先に無いもの）
	if len(refs.names) > 0 {
		uploadSrc := s.cfg.UploadDir
		if uploadSrc == "" {
			uploadSrc = DefaultUploadDir
		}
		src, err := os.OpenRoot(uploadSrc)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("open upload dir: %w", err)
		}
		if src != nil {
			defer src.Close()
		}
		for _, name := range slices.Sorted(maps.Keys(refs.names)) {
			if err := ctx.Err(); err != nil {
				return err
			}
			if src == nil {
				missing = append(missing, name)
				continue
			}
			found, plain, err := inspectUploadSource(src, name)
			if err != nil {
				return fmt.Errorf("inspect %q: %w", name, err)
			}
			if !found {
				missing = append(missing, name)
				continue
			}
			if !plain {
				invalid = append(invalid, name)
				continue
			}
			dest := filepath.Join(staticUploadDir, filepath.FromSlash(name))
			if err := ensureExportDirs(out, filepath.Dir(dest)); err != nil {
				return err
			}
			copied, err := copyExportSource(src, out, name, dest, beforeUploadOpen)
			if err != nil {
				return fmt.Errorf("%q: %w", name, err)
			}
			if !copied {
				invalid = append(invalid, name)
				continue
			}
			exported[name] = true
			rep.FilesCount++
		}
	}
	if len(missing) > 0 || len(invalid) > 0 {
		managed, err := s.managedUploadNames(ctx)
		if err != nil {
			return err
		}
		var skipped []string
		seen := map[string]bool{}
		for _, name := range slices.Sorted(slices.Values(slices.Concat(missing, invalid))) {
			label, ok := managed[name]
			if !ok && slices.Contains(missing, name) {
				continue
			}
			if label == "" {
				label = name
			}
			if !seen[label] {
				seen[label] = true
				skipped = append(skipped, label)
			}
		}
		if len(skipped) > 0 {
			names := "「" + strings.Join(skipped[:min(len(skipped), 3)], "」「") + "」"
			if len(skipped) > 3 {
				names += " など"
			}
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("公開中のページが使う画像・動画のうち %d 件（%s）は、ファイルが見つからないか、通常のファイルでないため書き出しませんでした。そのページの画像・動画を入れ直してください（Favicon・SNS 共有用サムネイルは「サイト基本設定」で設定し直します）。", len(skipped), names))
		}
	}
	leftover, err := countLeftoverFiles(out, staticUploadDir, exported)
	if err != nil {
		return err
	}
	if leftover > 0 {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("書き出し先の「%s」フォルダに、今回は書き出さなかったファイルが %d 件残っています（公開中のページで使わなくなった画像・動画かもしれません）。公開しないファイルなら削除するか、前回の書き出しの残りを消す書き出し（--clean）で書き出し直してください。", filepath.Join(outDir, staticUploadDir), leftover))
	}
	return nil
}

// inspectUploadSource は保存先 src に name があるか（found）と、name とその途中のフォルダがどれもシンボリックリンクでない
// 通常のファイル・フォルダか（plain）を返す。途中のフォルダをたどる前に確かめ、シンボリックリンクの先は調べない。
func inspectUploadSource(src *os.Root, name string) (found, plain bool, err error) {
	parts := strings.Split(name, "/")
	for i := range parts {
		info, err := src.Lstat(strings.Join(parts[:i+1], "/"))
		if errors.Is(err, fs.ErrNotExist) {
			return false, false, nil
		}
		if err != nil {
			return false, false, err
		}
		if last := i == len(parts)-1; (last && !info.Mode().IsRegular()) || (!last && !info.IsDir()) {
			return true, false, nil
		}
	}
	return true, true, nil
}

// ensureExportDirs は書き出し先 root の dir と、その途中のフォルダを ensureExportDir で用意する。
func ensureExportDirs(root *os.Root, dir string) error {
	parts := strings.Split(filepath.ToSlash(dir), "/")
	for i := range parts {
		if err := ensureExportDir(root, filepath.Join(parts[:i+1]...)); err != nil {
			return err
		}
	}
	return nil
}

// managedUploadNames は sorus が管理するアップロード画像の保存先の名前と、注意に出す表示名を返す。メディアの画像は
// 4つのサイズのファイルごとに元のファイル名、Favicon の設定の画像は「Favicon」。
func (s *Server) managedUploadNames(ctx context.Context) (map[string]string, error) {
	var rows []struct {
		Filename string `db:"filename"`
		Original string `db:"path_original"`
		Large    string `db:"path_large"`
		Medium   string `db:"path_medium"`
		Small    string `db:"path_small"`
	}
	if err := s.db.SelectContext(ctx, &rows, `SELECT filename, path_original, path_large, path_medium, path_small FROM media`); err != nil {
		return nil, fmt.Errorf("list media: %w", err)
	}
	names := map[string]string{}
	for _, r := range rows {
		for _, p := range []string{r.Original, r.Large, r.Medium, r.Small} {
			if n, ok := safeUploadName(p); ok {
				names[n] = r.Filename
			}
		}
	}
	if n, ok := strings.CutPrefix(s.getSetting("favicon_url", ""), UploadURLPrefix); ok && n != "" {
		names[n] = "Favicon"
	}
	if n, ok := strings.CutPrefix(s.getSetting(settingSiteOGImage, ""), UploadURLPrefix); ok && n != "" {
		names[n] = "SNS 共有用サムネイル"
	}
	return names, nil
}
