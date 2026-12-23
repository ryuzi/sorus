package server

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"

	"sorus/internal/auth"
	"sorus/internal/i18n"
	"sorus/internal/social"
	"sorus/internal/theme"
)

// PC と公開サーバーでそろえる設定（siteSettings）と、その値の読み方。PC（remote_settings.go）と公開サーバー（settings_sync.go）の
// 両方が使う。
//
// 1項目は settings の1行で、値はその文字列（サイト構成は JSON）。比べる・送る・記録する・尋ねるのは、すべてこの値で行う。行の無い
// 項目は、だれも決めていない項目（初期値 initial で動いている）で、空にした・OFF にした項目とは見分ける。項目を増やすときは siteSettings に
// 1行足し、値の検査を normalizeSiteSetting に書く。

// siteSetting は PC と公開サーバーでそろえる設定1つ。
type siteSetting struct {
	// key は settings のキー。
	key string
	// kind は共通バナーに出す種類（remoteDirtyGeneral・remoteDirtyTheme・remoteDirtyStructure）。
	kind string
	// label は設定の画面の見出し（i18n のキー）。
	label string
	// initial は、だれも決めていないときに使う値。多言語対応とサイト構成は、記事とトップに出すページで決まる（siteSettingsInUse）。
	initial string
	// secret は値を画面・ログ・重なりの応答に出さず、設定を反映できる招待にだけ返す項目か。
	secret bool
	// pushOnly はこの PC で変えたときだけ公開サーバーへ送り、公開サーバーからは取り込まない項目か（PC ごとの使い方でもあるもの）。
	pushOnly bool
	// shown は、値を変えると読者の見るものが変わるのはどこか。静的サイトの「まだ反映していない変更」を決める（staticChangesPending）。
	shown settingShown
}

type settingShown int

const (
	shownNowhere    settingShown = iota // 読者には見えない
	shownInPages                        // SORUS が表示する公開ページだけ
	shownEverywhere                     // 公開ページと、ほかのサイトが表示するときに渡す記事データ・共有画像
)

// siteSettings は PC と公開サーバーでそろえる設定。画面にはこの順に並べる。
var siteSettings = []siteSetting{
	{key: "site_name", kind: remoteDirtyGeneral, label: "setup_site_name", initial: DefaultSiteName, shown: shownEverywhere},
	{key: settingMultilingualEnabled, kind: remoteDirtyGeneral, label: "settings_general_multilingual_public_site_use_english_pages", shown: shownEverywhere},
	{key: "site_name_en", kind: remoteDirtyGeneral, label: "settings_general_site_name_english", shown: shownEverywhere},
	{key: settingShowAuthor, kind: remoteDirtyGeneral, label: "settings_general_show_author_names_on_articles_and", initial: "0", shown: shownEverywhere},
	{key: "site_description", kind: remoteDirtyGeneral, label: "settings_general_site_description", shown: shownEverywhere},
	{key: "site_description_en", kind: remoteDirtyGeneral, label: "settings_general_site_description_english", shown: shownEverywhere},
	{key: "base_url", kind: remoteDirtyGeneral, label: "settings_general_public_site_url", shown: shownEverywhere},
	{key: settingFavicon, kind: remoteDirtyGeneral, label: "settings_general_favicon_site_icon", shown: shownEverywhere},
	{key: settingSiteOGImage, kind: remoteDirtyGeneral, label: "settings_general_site_og_image", shown: shownEverywhere},
	{key: settingOGImageDesign, kind: remoteDirtyGeneral, label: "settings_general_og_design", initial: social.DesignClean, shown: shownEverywhere},
	{key: "copyright", kind: remoteDirtyGeneral, label: "settings_general_copyright_notice", shown: shownEverywhere},
	{key: "analytics_tag", kind: remoteDirtyGeneral, label: "analytics_tag_label", shown: shownInPages},
	{key: settingAIEnabled, kind: remoteDirtyGeneral, label: "settings_ai_enabled", initial: "1", pushOnly: true},
	{key: settingDeployHookURL, kind: remoteDirtyGeneral, label: "headless_hook_url", secret: true},
	// URL の値は読者に見えない。ほかのサイトが表示するかどうかの切り替えは、readerContent が数える。
	{key: settingExternalSiteURL, kind: remoteDirtyGeneral, label: "headless_external_site"},
	{key: settingTheme, kind: remoteDirtyTheme, label: "appearance_tab_theme", initial: theme.Default, shown: shownInPages},
	// トップのページカードは画像をそろえにくいため文字だけのカードにし、記事一覧・関連記事は画像を出す。
	{key: settingShowFrontCardImages, kind: remoteDirtyTheme, label: "card_images_front", initial: "false", shown: shownInPages},
	{key: settingShowArticleCardImages, kind: remoteDirtyTheme, label: "card_images_article", initial: "true", shown: shownInPages},
	{key: settingShowRelatedCardImages, kind: remoteDirtyTheme, label: "card_images_related", initial: "true", shown: shownInPages},
	{key: settingSiteMenu, kind: remoteDirtyStructure, label: "structure_tab_menu", shown: shownEverywhere},
	{key: settingSiteFooterMenu, kind: remoteDirtyStructure, label: "structure_footer_title", shown: shownEverywhere},
	{key: settingFrontPage, kind: remoteDirtyStructure, label: "structure_front_page", shown: shownEverywhere},
	{key: settingFrontSections, kind: remoteDirtyStructure, label: "structure_front_title", shown: shownEverywhere},
}

// settingTheme は公開サイトのテーマの ID を保存する settings のキー。
const settingTheme = "theme"

func siteSettingFor(key string) (siteSetting, bool) {
	for _, item := range siteSettings {
		if item.key == key {
			return item, true
		}
	}
	return siteSetting{}, false
}

// normalizeSiteSetting は項目 key の値 value を検査し、保存する形にして返す。PC の画面・取り込みと、公開サーバーの受け取りが同じ決まりを
// 使う。誤りは i18n のキーを持つ settingError で返す。サイト構成（checkSiteStructure）・テーマ・画像のファイル（checkSiteImage）は、
// それぞれの検査を別に通す。
func normalizeSiteSetting(key, value string) (string, error) {
	switch key {
	case "site_name", "site_name_en", "site_description", "site_description_en", "copyright", "analytics_tag":
		value = strings.TrimSpace(normalizeNewlines(value))
		limit := maxSettingRunes
		if key == "analytics_tag" {
			limit = maxAnalyticsTagRunes
		}
		if utf8.RuneCountInString(value) > limit {
			item, _ := siteSettingFor(key)
			return "", &settingError{key: "settings_err_too_long", label: item.label, args: []any{limit}}
		}
		if key == "site_name" && value == "" {
			value = DefaultSiteName
		}
		return value, nil
	case "base_url":
		if value = strings.TrimSpace(value); value == "" {
			return "", nil
		}
		site, err := normalizeSiteURL(value)
		if err != nil || utf8.RuneCountInString(site) > maxSettingRunes {
			return "", &settingError{key: "settings_err_base_url"}
		}
		return site, nil
	case settingShowAuthor, settingMultilingualEnabled, settingAIEnabled:
		if parseSettingBool(value, false) {
			return "1", nil
		}
		return "0", nil
	case settingShowFrontCardImages, settingShowArticleCardImages, settingShowRelatedCardImages:
		return formatSettingBool(parseSettingBool(value, false)), nil
	case settingOGImageDesign:
		return social.NormalizeDesign(value), nil
	case settingDeployHookURL:
		if value = strings.TrimSpace(value); value == "" {
			return "", nil
		}
		hook, err := normalizeDeployHookURL(value)
		if err != nil {
			return "", &settingError{key: deployHookErrorKey(err)}
		}
		return hook, nil
	case settingExternalSiteURL:
		if value = strings.TrimSpace(value); value == "" {
			return "", nil
		}
		site, err := normalizeExternalSiteURL(value)
		if err != nil {
			return "", &settingError{key: externalSiteErrorKey(err)}
		}
		return site, nil
	case settingFavicon, settingSiteOGImage:
		if value = strings.TrimSpace(value); value == "" {
			return "", nil
		}
		if image, _ := siteImageFor(key); !image.owns(value) {
			return "", unreadableSetting(key)
		}
		return value, nil
	case settingSiteMenu, settingSiteFooterMenu, settingFrontPage, settingFrontSections:
		var st SiteStructure
		if !st.setValue(key, value) {
			return "", unreadableSetting(key)
		}
		return st.value(key), nil
	}
	return strings.TrimSpace(value), nil
}

// settingError は設定の値を使えない理由。label があれば、文の先頭の引数に項目の見出しを入れる。
type settingError struct {
	key, label string
	args       []any
}

// unreadableSetting は、項目 key の値・ファイルを使えないこと。
func unreadableSetting(key string) *settingError {
	item, _ := siteSettingFor(key)
	return &settingError{key: "settings_err_unreadable", label: item.label}
}

func (e *settingError) Error() string { return e.text(string(i18n.JA)) }

func (e *settingError) text(lang string) string {
	args := e.args
	if e.label != "" {
		args = append([]any{i18n.Translate(lang, e.label)}, args...)
	}
	return i18n.Translate(lang, e.key, args...)
}

// readSiteSettings は、一度でも設定した項目の値を、比べる形（normalizeSiteSetting・themeValue）で返す。壊れた値・ファイルの無い画像と、
// この PC の中を指す・空の公開サイトの URL（公開サーバーでは使えない）は、設定していないものとして扱う（画像のファイルだけが無くなっても、
// もう一方の sorus にあれば元に戻る）。
func (s *Server) readSiteSettings(ctx context.Context, q sqlx.QueryerContext) (map[string]string, error) {
	values, err := s.selectSiteSettings(ctx, q, "settings")
	if err == nil && !s.cfg.PublicOnly && s.aiEnvForcedOff() {
		// 環境変数で AI 機能を止めた PC は、OFF にした PC と同じに扱う（公開サーバーは、保存した値と別に AIForcedOff で伝える）。
		values[settingAIEnabled] = "0"
	}
	return values, err
}

func (s *Server) selectSiteSettings(ctx context.Context, q sqlx.QueryerContext, table string) (map[string]string, error) {
	var rows []struct{ Key, Value string }
	if err := sqlx.SelectContext(ctx, q, &rows, `SELECT key, value FROM `+table); err != nil {
		return nil, fmt.Errorf("server: read site settings: %w", err)
	}
	values := make(map[string]string, len(siteSettings))
	for _, r := range rows {
		if _, ok := siteSettingFor(r.Key); !ok {
			continue
		}
		if structureKey(r.Key) {
			var st SiteStructure
			if st.setSavedValue(r.Key, r.Value) {
				values[r.Key] = st.value(r.Key)
			}
			continue
		}
		v, err := normalizeSiteSetting(r.Key, r.Value)
		image, isImage := siteImageFor(r.Key)
		switch {
		case r.Key == settingTheme:
			if table == "settings" {
				v = s.themeValue(v)
			}
			if v == "" {
				continue
			}
		case r.Key == "base_url" && table == "settings" && err == nil && !publicSiteOrigin(v):
			continue
		case isImage && table == "settings" && r.Value != "" && !s.hasSiteImage(image, v):
			continue
		case err != nil:
			v = strings.TrimSpace(r.Value) // 前の版で保存した、今の決まりに合わない値も、変えたことは分かるように比べる。
		}
		values[r.Key] = v
	}
	return values, nil
}

// siteSettingKeys は、サイトの設定のうち want に当てはまる項目のキーを、表の順に返す。
func siteSettingKeys(want func(siteSetting) bool) []string {
	var keys []string
	for _, item := range siteSettings {
		if want(item) {
			keys = append(keys, item.key)
		}
	}
	return keys
}

func structureKey(key string) bool {
	item, _ := siteSettingFor(key)
	return item.kind == remoteDirtyStructure
}

// settingToken は、項目 key の値 value（set が false なら設定していない）を表す印。重なりを選んでいる間に値が変わっていないかを確かめる。
// 秘密の値を推測できないよう、起動ごとの鍵で作る。
func (s *Server) settingToken(key, value string, set bool) string {
	mac := hmac.New(sha256.New, s.settingTokenKey)
	fmt.Fprintf(mac, "%s\x00%t\x00%s", key, set, value)
	return hex.EncodeToString(mac.Sum(nil))
}

// --- テーマの値 ---

// 独自テーマは、ファイルの中身も含めて1つの値にする（ID@中身の SHA-256）。同じ ID のまま取り込み直しても、違う値と分かる。ビルトイン
// テーマは ID だけ（PC と公開サーバーは同じ版で、中身も同じ）。settings には ID だけを保存する。
const themeDigestSeparator = "@"

func splitThemeValue(v string) (id, digest string) {
	id, digest, _ = strings.Cut(v, themeDigestSeparator)
	return id, digest
}

func themeID(value string) string {
	id, _ := splitThemeValue(value)
	return id
}

// themeValue はテーマ id の、比べる値を返す。カタログに無いテーマ（ファイルが無くなった・廃止した）は使われていないため、空（設定して
// いない）にする。公開サーバーでファイルが無くなったら、PC にあるテーマが未反映になり、反映し直せば元に戻る。ただし PC で、ファイルの
// 誤りのために外れているテーマは、反映するときに理由を伝えられるよう ID を返す（themePackage）。
func (s *Server) themeValue(id string) string {
	id = strings.TrimSpace(id)
	t, ok := s.themeCatalog().Get(id)
	switch {
	case !ok:
		if _, broken := s.themeCatalog().Skipped()[id]; broken && !s.cfg.PublicOnly {
			return id
		}
		return ""
	case !t.IsCustom || t.Dir == "":
		return id
	}
	digest, err := s.themeDigests.get(t.Dir)
	if err != nil {
		s.echo.Logger.Warnf("theme: read the files of %q: %v", id, err)
		return id
	}
	return id + themeDigestSeparator + digest
}

// themeDigestCache は独自テーマの中身の SHA-256 を、ファイルの大きさと更新時刻が変わるまで覚える（画面を開くたびに読み直さない）。
type themeDigestCache struct {
	mu    sync.Mutex
	saved map[string]struct{ state, digest string }
}

func (c *themeDigestCache) get(dir string) (string, error) {
	files, err := customThemeFiles(dir)
	if err != nil {
		return "", err
	}
	var state strings.Builder
	for _, rel := range files {
		info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&state, "%s\x00%d\x00%d\x00", rel, info.Size(), info.ModTime().UnixNano())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if saved, ok := c.saved[dir]; ok && saved.state == state.String() {
		return saved.digest, nil
	}
	digest, err := themeDigest(dir)
	if err != nil {
		return "", err
	}
	if c.saved == nil {
		c.saved = make(map[string]struct{ state, digest string })
	}
	c.saved[dir] = struct{ state, digest string }{state.String(), digest}
	return digest, nil
}

// themeDigest は独自テーマのディレクトリ dir の、サイトの表示に使うファイル（customThemeFiles）の名前と中身の SHA-256 を返す。
func themeDigest(dir string) (string, error) {
	files, err := customThemeFiles(dir)
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	for _, rel := range files {
		f, err := os.Open(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		content := sha256.New()
		_, err = io.Copy(content, f)
		if err = errors.Join(err, f.Close()); err != nil {
			return "", err
		}
		fmt.Fprintf(sum, "%s\x00%x\n", rel, content.Sum(nil))
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// --- メモリに持つ値 ---

// reloadSiteInfo は、保存済みの設定のうちメモリにも持つもの（サイト名・説明・公開サイトの URL・執筆者名の表示）を読み直す。保存・受け取り・
// 取り込み・復元の後に呼ぶ。並べて呼ばれても、最後に読んだ値が残る。
func (s *Server) reloadSiteInfo() {
	s.siteReloadMu.Lock()
	defer s.siteReloadMu.Unlock()
	saved := s.siteDefaults
	applySavedSiteSettings(&saved)
	s.setSiteInfo(saved.SiteName, saved.SiteDescription)
	s.setSiteNameEn(saved.SiteNameEn)
	s.setBaseURL(saved.BaseURL)
	s.setShowAuthor(saved.ShowAuthor)
}

// --- 開いた画面からの保存 ---

// 設定の画面は、開いたときの値の印（openedValues）を hidden の欄 opened に持つ。保存では、利用者がその画面で実際に変えた項目だけを
// 書き、開いている間に公開サーバーから取り込んだ値やほかの画面で保存した値を、画面に残った古い値で戻さない。

// openedValues は、画面に出した値 shown（項目 → 比べる形の値）の印を、hidden の欄 opened に入れる形にする。
func openedValues(shown map[string]string) string {
	marks := make(map[string]string, len(shown))
	for key, value := range shown {
		marks[key] = openedMark(value)
	}
	raw, _ := json.Marshal(marks) // 文字列だけの値なので失敗しない。
	return string(raw)
}

func openedMark(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:8])
}

// editedValues は、フォームの値 values のうち利用者が画面で変えた項目 edited と、そのうち画面を開いた後に今の値 current が変わっていた
// 項目 overtaken を返す。opened は送られてきた印で、無い項目は今の値と比べる。
func editedValues(opened string, values, current map[string]string) (edited map[string]string, overtaken []string) {
	var marks map[string]string
	_ = json.Unmarshal([]byte(opened), &marks) // 読めなければ、どの項目も今の値と比べる。
	edited = make(map[string]string)
	for key, value := range values {
		now := openedMark(current[key])
		mark := cmp.Or(marks[key], now)
		if value == current[key] || openedMark(value) == mark {
			continue
		}
		edited[key] = value
		if mark != now {
			overtaken = append(overtaken, key)
		}
	}
	return edited, overtaken
}

// saveOpenedSettings は、設定の画面のフォームの値 values（項目 → 比べる形の値）のうち、利用者が変えた項目だけを保存して返す。current は、
// 画面に出すのと同じ求め方の今の値を読む。extra は同じトランザクションで行うほかの保存（無ければ nil）。
//
// 画面を開いた後に公開サーバーから取り込んだ項目を変えていれば、利用者は取り込んだ値を見ていないため、最後にそろった値の記録を消し、
// 反映するときに重なりとして尋ねる。
func (s *Server) saveOpenedSettings(ctx context.Context, opened string, values map[string]string, current func() map[string]string, extra func(tx *sqlx.Tx, edited map[string]string) error) (map[string]string, error) {
	s.remoteDirtyMu.Lock() // 読んでから書くまでの間に、取り込み（alignSite）を挟まない。
	defer s.remoteDirtyMu.Unlock()
	edited, overtaken := editedValues(opened, values, current())
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := s.forgetReceivedSettings(ctx, tx, overtaken); err != nil {
		return nil, err
	}
	if err := checkStructureItems(ctx, tx, edited); err != nil {
		return nil, err
	}
	for key, value := range edited {
		if err := writeSiteSetting(ctx, tx, key, value); err != nil {
			return nil, err
		}
	}
	if extra != nil {
		if err := extra(tx, edited); err != nil {
			return nil, err
		}
	}
	return edited, tx.Commit()
}

// --- 公開サーバーの今の状態 ---

// siteState は公開サーバーの設定とカテゴリの今の状態を読む。known は SyncRequest.KnownCategories、readable は PC の招待で読める記事か。
// 秘密の値は、設定を反映できる招待にだけ返す。
func (s *Server) siteState(ctx context.Context, q sqlx.QueryerContext, claims *auth.Claims, known map[string]string, readable func(*SyncPendingArticle) bool) (*SyncSiteState, error) {
	state, err := s.siteSettingsInUse(ctx, q)
	if err != nil {
		return nil, err
	}
	for _, item := range siteSettings {
		if item.secret && !auth.CanSyncSettings(claims.Role) {
			delete(state.Settings, item.key)
			delete(state.Defaults, item.key)
		}
	}
	categories, err := syncCategories(ctx, q, known, readable)
	if err != nil {
		return nil, err
	}
	state.Categories = *categories
	return state, nil
}

// siteSettingsInUse は、公開サーバーが使っているすべての設定の値を、だれかが決めた値（環境変数を含む）と、だれも決めていない項目の初期値に
// 分けて返す。
func (s *Server) siteSettingsInUse(ctx context.Context, q sqlx.QueryerContext) (*SyncSiteState, error) {
	decided, err := s.readSiteSettings(ctx, q)
	if err != nil {
		return nil, err
	}
	state := &SyncSiteState{Settings: decided, Defaults: make(map[string]string), New: len(decided) == 0, AIForcedOff: s.aiEnvForcedOff()}
	env := map[string]string{"site_name": s.siteDefaults.SiteName, "site_description": s.siteDefaults.SiteDescription}
	if publicSiteOrigin(s.siteDefaults.BaseURL) {
		env["base_url"] = s.siteDefaults.BaseURL
	}
	structure := readSiteStructure(ctx, q)
	for _, item := range siteSettings {
		_, ok := decided[item.key]
		switch value := cmp.Or(env[item.key], item.initial); {
		case ok:
		case structureKey(item.key):
			state.Defaults[item.key] = structure.value(item.key)
		case item.key == settingMultilingualEnabled:
			state.Defaults[item.key], err = initialMultilingual(ctx, q)
		case value != item.initial:
			decided[item.key] = value
		default:
			state.Defaults[item.key] = value
		}
	}
	return state, err
}

// themeLabels はテーマの値 v の、日本語と英語の名前を返す（カタログに無ければ ID）。
func (s *Server) themeLabels(v string) (ja, en string) {
	t, ok := s.themeCatalog().Get(themeID(v))
	if !ok {
		t = theme.Theme{ID: themeID(v)}
	}
	return t.Label("ja"), t.Label("en")
}
