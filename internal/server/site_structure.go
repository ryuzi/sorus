package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/i18n"
)

// MenuItemType はナビゲーションメニューの項目の種類。
type MenuItemType string

const (
	// MenuItemPage は固定ページ（Target はページのスラッグ）。
	MenuItemPage MenuItemType = "page"
	// MenuItemCategory はカテゴリの記事一覧（Target はカテゴリのスラッグ）。
	MenuItemCategory MenuItemType = "category"
	// MenuItemArticles は記事の一覧（/articles）。Target は持たない。
	MenuItemArticles MenuItemType = "articles"
	// MenuItemURL は外部 URL（https://）かサイト内のパス（/ 始まり）。Label は必須。
	MenuItemURL MenuItemType = "url"
	// MenuItemGroup はリンクを持たない見出し（Target は持たず、Label は必須）。子項目（Children）をまとめるためだけに
	// 使い、公開サイトのメニューではドロップダウンを開くボタン、フッターのサイトマップでは列の見出しになる。
	// 最上位だけに置け、子項目が1つ以上要る。
	MenuItemGroup MenuItemType = "group"
)

// menuItemTypes は管理画面の選択肢に出す順の、既知の種類。
var menuItemTypes = []MenuItemType{MenuItemPage, MenuItemCategory, MenuItemArticles, MenuItemURL, MenuItemGroup}

// MenuItem はナビゲーションメニューの1項目。参照先はスラッグで持ち、ローカルの CMS と公開サーバーで ID が違っても通じる。
// Label が空なら参照先のページのタイトル・カテゴリ名を使う。
type MenuItem struct {
	Label   string       `json:"label"`
	LabelEn string       `json:"label_en,omitempty"`
	Type    MenuItemType `json:"type"`
	Target  string       `json:"target,omitempty"`
	// Children はこの項目の下にまとめる子項目（公開サイトのメニューではドロップダウン、フッターのサイトマップでは列の
	// リンク）。1階層だけで、子項目は Children を持たない（validateMenuTree）。子項目の無い項目は JSON に出さず、
	// 子項目を知らない古いメニュー（フラットな JSON）もそのまま読める。
	Children []MenuItem `json:"children,omitempty"`
}

// FrontSectionType はトップページに表示するセクションの種類。
type FrontSectionType string

const (
	FrontSectionHero        FrontSectionType = "hero"
	FrontSectionCards       FrontSectionType = "cards"
	FrontSectionGallery     FrontSectionType = "gallery"
	FrontSectionArticleList FrontSectionType = "article_list"
	maxFrontSections                         = 12
)

// FrontSection はトップページの1つのセクション。
type FrontSection struct {
	Type             FrontSectionType `json:"type"`
	Pages            []string         `json:"pages,omitempty"`
	Tag              string           `json:"tag,omitempty"`
	Limit            int              `json:"limit,omitempty"`
	Title            string           `json:"title,omitempty"`
	TitleEn          string           `json:"title_en,omitempty"`
	Layout           string           `json:"layout,omitempty"`
	LinkURL          string           `json:"link_url,omitempty"`
	LinkLabel        string           `json:"link_label,omitempty"`
	LinkLabelEn      string           `json:"link_label_en,omitempty"`
	SecondaryURL     string           `json:"secondary_url,omitempty"`
	SecondaryLabel   string           `json:"secondary_label,omitempty"`
	SecondaryLabelEn string           `json:"secondary_label_en,omitempty"`
	ArticleTag       string           `json:"article_tag,omitempty"`
}

// SiteStructure はサイト構成（メニュー・フッターのサイトマップ・トップページ）。
type SiteStructure struct {
	Menu []MenuItem
	// FooterMenu はフッターのサイトマップ。最上位の項目が列（見出し）で、その子項目が列のリンク。空ならサイトマップを
	// 出さない。読み込んだ値は、空なら nil。
	FooterMenu    []MenuItem
	FrontPage     string
	FrontSections []FrontSection
}

// フォトギャラリーの並べ方（トップページの gallery セクションと partials/gallery.html の Layout）。
const (
	// galleryLayoutJustified は写真の縦横比を保ったまま行の高さをそろえる行揃え（既定・おすすめ）。
	galleryLayoutJustified = "justified"
	// galleryLayoutMasonry は縦横比を保ったまま段に詰める段組み。
	galleryLayoutMasonry = "masonry"
	// galleryLayoutCards は余白のある枠の下にキャプションを添えるカード。
	galleryLayoutCards = "cards"
)

// galleryLayouts は選べる並べ方（画面に出す順）。
var galleryLayouts = []string{galleryLayoutJustified, galleryLayoutMasonry, galleryLayoutCards}

// normalizeGalleryLayout は並べ方を選べる値にする。空・知らない値は既定の行揃え。
func normalizeGalleryLayout(layout string) string {
	layout = strings.TrimSpace(layout)
	if slices.Contains(galleryLayouts, layout) {
		return layout
	}
	return galleryLayoutJustified
}

// clearUnusedFrontSectionFields はセクションの種別で使わないフィールドをゼロ値にする。
func clearUnusedFrontSectionFields(section FrontSection) FrontSection {
	switch section.Type {
	case FrontSectionHero:
		return FrontSection{
			Type:             FrontSectionHero,
			LinkURL:          section.LinkURL,
			LinkLabel:        section.LinkLabel,
			LinkLabelEn:      section.LinkLabelEn,
			SecondaryURL:     section.SecondaryURL,
			SecondaryLabel:   section.SecondaryLabel,
			SecondaryLabelEn: section.SecondaryLabelEn,
		}
	case FrontSectionCards:
		return FrontSection{
			Type:  FrontSectionCards,
			Pages: section.Pages,
		}
	case FrontSectionArticleList:
		return FrontSection{
			Type:       FrontSectionArticleList,
			Title:      section.Title,
			TitleEn:    section.TitleEn,
			ArticleTag: section.ArticleTag,
		}
	case FrontSectionGallery:
		return FrontSection{
			Type:        FrontSectionGallery,
			Tag:         section.Tag,
			Title:       section.Title,
			TitleEn:     section.TitleEn,
			Limit:       section.Limit,
			Layout:      section.Layout,
			LinkURL:     section.LinkURL,
			LinkLabel:   section.LinkLabel,
			LinkLabelEn: section.LinkLabelEn,
		}
	default:
		return section
	}
}

const (
	// maxMenuItems はメニューの最上位の最大項目数。スマートフォンでも迷わない数にとどめる。
	maxMenuItems = 8
	// maxMenuChildren は1つの項目にまとめる子項目（ドロップダウン・フッターの列のリンク）の最大数。
	maxMenuChildren = 10
	// maxFooterColumns はフッターのサイトマップの最大の列数。
	maxFooterColumns = 6
	// maxFrontCards はトップに並べるページのカードの最大数。
	maxFrontCards        = 6
	maxGalleryTagRunes   = 100
	maxGalleryTitleRunes = 100
	// maxGalleryLinkLabelRunes はトップページのフォトギャラリーの「すべて見る」リンクの文言の最大文字数。
	maxGalleryLinkLabelRunes = 40
	// maxTopGalleryLimit はトップページのフォトギャラリーに出す最大の枚数。画面の選択肢（topGalleryLimitOptions）の
	// 最大と同じにする。
	maxTopGalleryLimit = 24
	// maxMenuLabelRunes はメニューの表示名の最大文字数。
	maxMenuLabelRunes = 40
	// maxStructureSlugRunes は参照するスラッグの最大文字数。
	maxStructureSlugRunes = 200
	// maxMenuURLBytes はメニューの URL の最大バイト数。
	maxMenuURLBytes = 2000
	// frontNewsCount はトップページの新着記事の件数。
	frontNewsCount = 6

	settingSiteMenu = "site_menu"
	// settingSiteFooterMenu はフッターのサイトマップ（MenuItem の JSON の配列）。
	settingSiteFooterMenu = "site_footer_menu"
	settingFrontPage      = "front_page"
	settingFrontSections  = "front_sections"
)

// topGalleryLimitOptions はサイト構成の画面で選べる、トップページのフォトギャラリーの枚数（小さい順）。最後は
// サーバーの上限 maxTopGalleryLimit と同じにし、画面で選べる枚数と保存できる枚数をそろえる。
var topGalleryLimitOptions = []int{4, 6, 8, 12, 16, maxTopGalleryLimit}

func frontSectionGalleryTags(sections []FrontSection) []string {
	var tags []string
	for _, section := range sections {
		if section.Type == FrontSectionGallery {
			if tag := strings.TrimSpace(section.Tag); tag != "" && !slices.Contains(tags, tag) {
				tags = append(tags, tag)
			}
		}
	}
	return tags
}

// siteStructureError はサイト構成の検証エラー。管理画面は Key を表示言語で翻訳して出し、Error は日本語の文言を返す。
type siteStructureError struct {
	// Row はエラーのあるメニューの行（最上位の項目の1始まりの番号）。メニュー以外のエラーは 0。
	Row int
	// Child はエラーのある子項目の1始まりの番号（Row の項目の何番目の子項目か）。最上位の項目のエラーは 0。
	Child int
	// Footer はフッターのサイトマップ（FooterMenu）のエラーか。false ならメニュー（Menu）。
	Footer bool
	Key    string
	Args   []any
}

func (e *siteStructureError) Error() string { return e.localize(string(i18n.JA)) }

// localize は表示言語 lang の文言を返す。
func (e *siteStructureError) localize(lang string) string {
	msg := i18n.Translate(lang, e.Key, e.Args...)
	switch {
	case e.Row > 0 && e.Child > 0 && e.Footer:
		return i18n.Translate(lang, "structure_err_footer_child_row", e.Row, e.Child, msg)
	case e.Row > 0 && e.Footer:
		return i18n.Translate(lang, "structure_err_footer_row", e.Row, msg)
	case e.Row > 0 && e.Child > 0:
		return i18n.Translate(lang, "structure_err_menu_child_row", e.Row, e.Child, msg)
	case e.Row > 0:
		return i18n.Translate(lang, "structure_err_menu_row", e.Row, msg)
	}
	return msg
}

func structureErr(key string, args ...any) error { return &siteStructureError{Key: key, Args: args} }

// validateSiteStructure はサイト構成の形を検査する（件数・既知の種類・URL・表示名・制御文字）。
// 参照先のページ・カテゴリがあるかは描画時に確かめ、無ければ公開側に出さない（ここではエラーにしない）。
func validateSiteStructure(st SiteStructure) error {
	if len(st.FrontSections) > maxFrontSections {
		return structureErr("structure_err_sections_count", maxFrontSections)
	}
	for _, section := range st.FrontSections {
		section = clearUnusedFrontSectionFields(section)
		switch section.Type {
		case FrontSectionHero, FrontSectionCards, FrontSectionGallery, FrontSectionArticleList:
		default:
			return structureErr("structure_err_section_type")
		}
		if len(section.Pages) > maxFrontCards {
			return structureErr("structure_err_cards_count", maxFrontCards)
		}
		for _, slug := range section.Pages {
			if slug == "" {
				return structureErr("structure_err_target_required")
			}
			if err := validateStructureSlug(slug); err != nil {
				return err
			}
		}
		if section.Tag != "" && (utf8.RuneCountInString(section.Tag) > maxGalleryTagRunes || hasControl(section.Tag)) {
			return structureErr("structure_err_gallery_tag")
		}
		if section.Type == FrontSectionGallery && (section.Limit < 0 || section.Limit > maxTopGalleryLimit) {
			return structureErr("structure_err_gallery_limit", maxTopGalleryLimit)
		}
		for _, title := range []string{section.Title, section.TitleEn} {
			if !validFrontSectionText(title, maxGalleryTitleRunes) {
				return structureErr("structure_err_gallery_title", maxGalleryTitleRunes)
			}
		}
		if section.Layout != "" && !slices.Contains(galleryLayouts, section.Layout) {
			return structureErr("structure_err_gallery_layout")
		}
		for _, link := range []struct{ url, label, labelEn string }{
			{section.LinkURL, section.LinkLabel, section.LinkLabelEn},
			{section.SecondaryURL, section.SecondaryLabel, section.SecondaryLabelEn},
		} {
			if link.url != "" && !validGalleryLinkURL(link.url) {
				return structureErr("structure_err_gallery_link_url")
			}
			if !validFrontSectionText(link.label, maxGalleryLinkLabelRunes) || !validFrontSectionText(link.labelEn, maxGalleryLinkLabelRunes) {
				return structureErr("structure_err_gallery_link_label", maxGalleryLinkLabelRunes)
			}
		}
		if section.ArticleTag != "" && (utf8.RuneCountInString(section.ArticleTag) > maxGalleryTagRunes || hasControl(section.ArticleTag)) {
			return structureErr("structure_err_gallery_tag")
		}
	}
	if err := validateMenuTree(st.Menu, false); err != nil {
		return err
	}
	if err := validateMenuTree(st.FooterMenu, true); err != nil {
		return err
	}
	if st.FrontPage != "" {
		if err := validateStructureSlug(st.FrontPage); err != nil {
			return err
		}
	}
	return nil
}

// validateMenuTree はメニュー（footer ならフッターのサイトマップ）の項目と子項目の形を検査する。子項目は1階層だけ
// （子項目は Children を持たない）で、見出しのみの項目は最上位に置き、子項目を1つ以上持つ。エラーには何番目の項目・
// 子項目かを付ける。
func validateMenuTree(items []MenuItem, footer bool) error {
	maxTop, countKey := maxMenuItems, "structure_err_menu_count"
	if footer {
		maxTop, countKey = maxFooterColumns, "structure_err_footer_count"
	}
	if len(items) > maxTop {
		return &siteStructureError{Key: countKey, Args: []any{maxTop}, Footer: footer}
	}
	at := func(err error, row, child int) error {
		var se *siteStructureError
		if errors.As(err, &se) {
			se.Row, se.Child, se.Footer = row, child, footer
		}
		return err
	}
	for i, it := range items {
		if err := validateMenuItem(it); err != nil {
			return at(err, i+1, 0)
		}
		if it.Type == MenuItemGroup && len(it.Children) == 0 {
			return at(structureErr("structure_err_group_empty"), i+1, 0)
		}
		if len(it.Children) > maxMenuChildren {
			return at(structureErr("structure_err_children_count", maxMenuChildren), i+1, 0)
		}
		for j, ch := range it.Children {
			if err := validateMenuChild(ch); err != nil {
				return at(err, i+1, j+1)
			}
		}
	}
	return nil
}

// validateMenuChild は子項目の形を検査する。validateMenuItem に加えて、孫項目（2階層目の Children）と見出しのみの
// 項目を断る。公開側の描画でも、保存値が改ざんされていた子項目を出さないために使う。
func validateMenuChild(it MenuItem) error {
	if len(it.Children) > 0 {
		return structureErr("structure_err_menu_depth")
	}
	if it.Type == MenuItemGroup {
		return structureErr("structure_err_group_child")
	}
	return validateMenuItem(it)
}

// validateMenuItem はメニューの1項目の形を検査する（子項目は見ない。validateMenuTree）。公開側の描画でも、保存値が
// 改ざんされていた項目を出さないために使う。
func validateMenuItem(it MenuItem) error {
	if utf8.RuneCountInString(it.Label) > maxMenuLabelRunes {
		return structureErr("structure_err_label_long", maxMenuLabelRunes)
	}
	if hasControl(it.Label) {
		return structureErr("structure_err_control")
	}
	if utf8.RuneCountInString(it.LabelEn) > maxMenuLabelRunes {
		return structureErr("structure_err_label_long", maxMenuLabelRunes)
	}
	if hasControl(it.LabelEn) {
		return structureErr("structure_err_control")
	}
	switch it.Type {
	case MenuItemPage, MenuItemCategory:
		if it.Target == "" {
			return structureErr("structure_err_target_required")
		}
		return validateStructureSlug(it.Target)
	case MenuItemArticles:
		if it.Target != "" {
			return structureErr("structure_err_articles_target")
		}
		return nil
	case MenuItemURL:
		if strings.TrimSpace(it.Label) == "" {
			return structureErr("structure_err_label_required")
		}
		if !validMenuURL(it.Target) {
			return structureErr("structure_err_url")
		}
		return nil
	case MenuItemGroup:
		if strings.TrimSpace(it.Label) == "" {
			return structureErr("structure_err_group_label")
		}
		if it.Target != "" {
			return structureErr("structure_err_group_target")
		}
		return nil
	}
	return structureErr("structure_err_type", string(it.Type))
}

// validateStructureSlug は参照するスラッグの形（長さ・制御文字・区切り文字）を検査する。
func validateStructureSlug(slug string) error {
	if utf8.RuneCountInString(slug) > maxStructureSlugRunes {
		return structureErr("structure_err_slug_long", maxStructureSlugRunes)
	}
	if hasControl(slug) {
		return structureErr("structure_err_control")
	}
	if strings.ContainsAny(slug, "/\\ ") {
		return structureErr("structure_err_slug", slug)
	}
	return nil
}

// validMenuURL は u がメニューに出してよい URL か返す。https:// の絶対 URL か、"/" 始まりのサイト内パス
// （"//host" のように別ホストと解釈されるものは除く）だけを受け付ける。javascript: などのスキームは通さない。
func validMenuURL(u string) bool {
	if u == "" || len(u) > maxMenuURLBytes || hasControl(u) || strings.ContainsAny(u, " \\\"'<>`") {
		return false
	}
	if strings.HasPrefix(u, "/") {
		return isLocalPath(u)
	}
	if !strings.HasPrefix(u, "https://") {
		return false
	}
	p, err := url.Parse(u)
	return err == nil && p.Scheme == "https" && p.Host != "" && p.User == nil
}

// validGalleryLinkURL は u がトップページのフォトギャラリーの「すべて見る」リンクに出してよい URL か返す。メニューの
// URL（validMenuURL）と同じく "/" 始まりのサイト内パスか https:// の絶対 URL を受け付け、加えて http:// の絶対 URL も
// 受け付ける（既存の外部ギャラリーへのリンク用）。javascript: などのスキーム・"//host" は通さない。
func validGalleryLinkURL(u string) bool {
	if rest, ok := strings.CutPrefix(u, "http://"); ok {
		return validMenuURL("https://" + rest)
	}
	return validMenuURL(u)
}

// hasControl は s が制御文字（改行・タブを含む）を含むか返す。
func hasControl(s string) bool {
	return strings.ContainsFunc(s, unicode.IsControl)
}

func validFrontSectionText(value string, maxRunes int) bool {
	return utf8.RuneCountInString(value) <= maxRunes && !hasControl(value)
}

func (section *FrontSection) trim() {
	for _, field := range []*string{
		&section.Tag, &section.Title, &section.TitleEn, &section.Layout,
		&section.LinkURL, &section.LinkLabel, &section.LinkLabelEn,
		&section.SecondaryURL, &section.SecondaryLabel, &section.SecondaryLabelEn,
		&section.ArticleTag,
	} {
		*field = strings.TrimSpace(*field)
	}
}

// loadSiteStructure は保存済みのサイト構成を返す。壊れた JSON は空として読む（公開サイトを止めない）。
func (s *Server) loadSiteStructure(ctx context.Context) SiteStructure {
	return readSiteStructure(ctx, s.db)
}

// structureSettings はサイト構成を保存する settings のキー（1つが、PC と公開サーバーでそろえる1項目）。
var structureSettings = []string{settingSiteMenu, settingSiteFooterMenu, settingFrontPage, settingFrontSections}

// readSiteStructure は loadSiteStructure の本体（トランザクションの中からも読む）。
func readSiteStructure(ctx context.Context, q sqlx.QueryerContext) SiteStructure {
	var rows []struct {
		Key   string `db:"key"`
		Value string `db:"value"`
	}
	var st SiteStructure
	if err := sqlx.SelectContext(ctx, q, &rows, `SELECT key, value FROM settings WHERE key IN (?, ?, ?, ?)`, settingSiteMenu, settingSiteFooterMenu, settingFrontPage, settingFrontSections); err != nil {
		return st
	}
	for _, r := range rows {
		st.setSavedValue(r.Key, r.Value)
	}
	st.fillFrontSections()
	return st
}

// decodeList は JSON の配列 raw を、新しい配列に読む（今の値の上に読むと、JSON に無い欄に前の値が残る）。
func decodeList[T any](raw string) (list []T, ok bool) {
	if json.Unmarshal([]byte(raw), &list) != nil {
		return nil, false
	}
	return list, true
}

// setValue は settings のキー key の値 raw を読み込む。読めない値なら、その項目を空にして false を返す。
func (st *SiteStructure) setValue(key, raw string) (ok bool) {
	switch key {
	case settingSiteMenu:
		st.Menu, ok = decodeList[MenuItem](raw)
	case settingSiteFooterMenu:
		if st.FooterMenu, ok = decodeList[MenuItem](raw); len(st.FooterMenu) == 0 {
			st.FooterMenu = nil
		}
	case settingFrontPage:
		st.FrontPage, ok = strings.TrimSpace(raw), true
	case settingFrontSections:
		st.FrontSections, ok = decodeList[FrontSection](raw)
		ok = ok && st.FrontSections != nil
	}
	return ok
}

// setSavedValue は保存済みの値 raw を読み込む。前の版で保存した、今の決まりに合わない欄は空にして、残りを使う。
func (st *SiteStructure) setSavedValue(key, raw string) bool {
	if !st.setValue(key, raw) {
		return false
	}
	if key != settingFrontSections {
		return true
	}
	for i := range st.FrontSections {
		section := &st.FrontSections[i]
		*section = clearUnusedFrontSectionFields(*section)
		if section.Type == FrontSectionGallery && !slices.Contains(galleryLayouts, section.Layout) {
			section.Layout = galleryLayoutJustified
		}
		for _, link := range []*string{&section.LinkURL, &section.SecondaryURL} {
			if *link != "" && !validGalleryLinkURL(*link) {
				*link = ""
			}
		}
		if !validFrontSectionText(section.TitleEn, maxGalleryTitleRunes) {
			section.TitleEn = ""
		}
		for _, label := range []*string{&section.LinkLabel, &section.LinkLabelEn, &section.SecondaryLabel, &section.SecondaryLabelEn} {
			if !validFrontSectionText(*label, maxGalleryLinkLabelRunes) {
				*label = ""
			}
		}
	}
	return true
}

// value は settings のキー key に保存する値を返す（空のメニューは []）。
func (st SiteStructure) value(key string) string {
	var v any
	switch key {
	case settingSiteMenu:
		v = append([]MenuItem{}, st.Menu...)
	case settingSiteFooterMenu:
		v = append([]MenuItem{}, st.FooterMenu...)
	case settingFrontPage:
		return st.FrontPage
	case settingFrontSections:
		v = append([]FrontSection{}, st.FrontSections...)
	}
	raw, _ := json.Marshal(v) // 文字列と数だけの値なので失敗しない。
	return string(raw)
}

// fillFrontSections は、トップの構成を一度も設定していなければ、既定の構成にする。
func (st *SiteStructure) fillFrontSections() {
	switch {
	case st.FrontSections != nil:
	case st.FrontPage != "":
		st.FrontSections = []FrontSection{{Type: FrontSectionHero}, {Type: FrontSectionArticleList}}
	default:
		st.FrontSections = []FrontSection{{Type: FrontSectionArticleList}}
	}
}

// checkSiteStructure はサイト構成を検査し、保存する形にそろえて返す。記事一覧の表示する記事（article_tag）はカテゴリの名前でも指定
// できるが、名前は変わるため、ここでスラッグに直す（管理画面・MCP・同期のどこから来ても同じ。どのカテゴリにも合わない値はそのまま
// 残し、管理画面が警告する）。
func checkSiteStructure(ctx context.Context, q sqlx.QueryerContext, st SiteStructure) (SiteStructure, error) {
	st.fillFrontSections()
	st.FrontSections = slices.Clone(st.FrontSections)
	for i := range st.FrontSections {
		section := &st.FrontSections[i]
		section.trim()
		*section = clearUnusedFrontSectionFields(*section)
	}
	if err := validateSiteStructure(st); err != nil {
		return st, err
	}
	for i := range st.FrontSections {
		section := &st.FrontSections[i]
		if section.Type == FrontSectionGallery {
			section.Layout = normalizeGalleryLayout(section.Layout)
		}
		if tag := section.ArticleTag; tag != "" {
			err := sqlx.GetContext(ctx, q, &section.ArticleTag, `SELECT slug FROM categories WHERE slug = ? OR name = ? ORDER BY slug = ? DESC LIMIT 1`, tag, tag, tag)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return st, err
			}
		}
	}
	return st, nil
}

// checkStructureItems は、保存済みのサイト構成に values の項目を重ねて検査し、values のサイト構成の値を保存する形に直す。
func checkStructureItems(ctx context.Context, q sqlx.QueryerContext, values map[string]string) error {
	st, changed := readSiteStructure(ctx, q), false
	for _, key := range structureSettings {
		if value, ok := values[key]; ok {
			st.setValue(key, value)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	st, err := checkSiteStructure(ctx, q, st)
	if err != nil {
		return err
	}
	for _, key := range structureSettings {
		if _, ok := values[key]; ok {
			values[key] = st.value(key)
		}
	}
	return nil
}

// renameStructureCategories は、保存済みのサイト構成のうち、スラッグの変わったカテゴリ（renames は前のスラッグから新しいスラッグ）を
// 指すものを新しいスラッグに直す。公開サーバーと最後にそろった値の記録（remote_settings）も同じように直し、カテゴリの改名だけで
// サイト構成が未反映にならないようにする（公開サーバーも、改名を受け取ると自分のサイト構成を直す）。
func renameStructureCategories(ctx context.Context, q dbConn, renames map[string]string) error {
	if len(renames) == 0 {
		return nil
	}
	for _, table := range []string{"settings", "remote_settings"} {
		var rows []struct{ Key, Value string }
		if err := sqlx.SelectContext(ctx, q, &rows, `SELECT key, value FROM `+table+` WHERE key IN (?, ?, ?)`,
			settingSiteMenu, settingSiteFooterMenu, settingFrontSections); err != nil {
			return err
		}
		for _, r := range rows {
			value, changed := renameSettingCategories(r.Key, r.Value, renames)
			if !changed {
				continue
			}
			if _, err := q.ExecContext(ctx, `UPDATE `+table+` SET value = ? WHERE key = ?`, value, r.Key); err != nil {
				return err
			}
		}
	}
	return nil
}

// renameSettingCategories は、settings のキー key の値 raw のうち、renames のカテゴリを指すものを新しいスラッグに直す。
// サイト構成でない・直すものが無ければ、raw のまま false を返す。
func renameSettingCategories(key, raw string, renames map[string]string) (string, bool) {
	var st SiteStructure
	if !slices.Contains(structureSettings, key) || !st.setSavedValue(key, raw) || !st.renameCategories(renames) {
		return raw, false
	}
	return st.value(key), true
}

// renameCategories は、メニューとフッターのカテゴリの項目・サイト内のリンク、トップページのボタンのリンク、記事一覧の表示する記事の
// うち、renames のカテゴリを指すものを新しいスラッグに直し、直したものがあれば true を返す。スラッグの入れ替えも正しく直すよう、
// どの値も一度だけ置き換える。
func (st *SiteStructure) renameCategories(renames map[string]string) bool {
	changed := false
	set := func(field *string, value string) {
		if *field != value {
			*field, changed = value, true
		}
	}
	slug := func(field *string) {
		if to, ok := renames[*field]; ok {
			set(field, to)
		}
	}
	link := func(field *string) { set(field, renameCategoryLink(*field, renames)) }
	var menu func(items []MenuItem)
	menu = func(items []MenuItem) {
		for i := range items {
			switch it := &items[i]; it.Type {
			case MenuItemCategory:
				slug(&it.Target)
			case MenuItemURL:
				link(&it.Target)
			}
			menu(items[i].Children)
		}
	}
	menu(st.Menu)
	menu(st.FooterMenu)
	for i := range st.FrontSections {
		section := &st.FrontSections[i]
		link(&section.LinkURL)
		link(&section.SecondaryURL)
		slug(&section.ArticleTag)
	}
	return changed
}

// renameCategoryLink は、サイト内のリンク raw がカテゴリの一覧（/categories/… と英語の /en/categories/…）なら、スラッグを renames の
// とおりに変える。ページ番号・クエリ・# は残す。ほかのリンクはそのまま返す。
func renameCategoryLink(raw string, renames map[string]string) string {
	u := localContentLinkURL(raw)
	if u == nil {
		return raw
	}
	prefix := ""
	if strings.HasPrefix(u.Path, "/en/") {
		prefix, u.Path = "/en", strings.TrimPrefix(u.Path, "/en")
	}
	slug, _, pathPage := contentLinkCategory(u)
	to, ok := renames[slug]
	if !ok {
		return raw
	}
	target := pagedURL(prefix+categoryPath(to), pathPage)
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		target += raw[i:]
	}
	return target
}

// structureContentRef は公開中の記事・固定ページのスラッグとタイトル。
type structureContentRef struct {
	Slug  string
	Title string
}

// structureRefs はサイト構成が参照する公開中のコンテンツとカテゴリを持つ。
type structureRefs struct {
	Pages           map[string]string
	Categories      map[string]publicCategory
	EnPages         map[string]structureContentRef
	EnPosts         map[string]structureContentRef
	EnCategoryPages map[string]int
}

// resolveStructureRefs は公開中の固定ページとカテゴリを読む。英語表示時は URL の参照先も解決する。
func (s *Server) resolveStructureRefs(ctx context.Context, st SiteStructure, englishLinks bool) (structureRefs, error) {
	var refs structureRefs
	var pageSlugs, postSlugs, catSlugs []string
	categoryPages := map[string]int{}
	collectLink := func(raw string) {
		if !englishLinks {
			return
		}
		u := localContentLinkURL(raw)
		if u == nil {
			return
		}
		if slug, page, _ := contentLinkCategory(u); slug != "" {
			categoryPages[slug] = max(categoryPages[slug], page)
		} else if slug := contentLinkPostSlug(u.Path); slug != "" {
			postSlugs = append(postSlugs, slug)
		} else if slug := contentLinkPageSlug(u.Path); slug != "" {
			pageSlugs = append(pageSlugs, slug)
		}
	}
	collectItem := func(it MenuItem) {
		switch it.Type {
		case MenuItemPage:
			pageSlugs = append(pageSlugs, it.Target)
		case MenuItemCategory:
			catSlugs = append(catSlugs, it.Target)
			if englishLinks {
				categoryPages[it.Target] = max(categoryPages[it.Target], 1)
			}
		case MenuItemURL:
			collectLink(it.Target)
		}
	}
	collect := func(items []MenuItem) {
		for _, it := range items {
			collectItem(it)
			// 子項目は1階層だけ（validateMenuTree）。改ざんされた保存値の深い入れ子は、公開側では出さないため読まない。
			for _, ch := range it.Children {
				collectItem(ch)
			}
		}
	}
	collect(st.Menu)
	collect(st.FooterMenu)
	if st.FrontPage != "" {
		pageSlugs = append(pageSlugs, st.FrontPage)
	}
	for _, section := range st.FrontSections {
		pageSlugs = append(pageSlugs, section.Pages...)
		collectLink(section.LinkURL)
		collectLink(section.SecondaryURL)
	}

	var err error
	refs.Pages, refs.EnPages, err = s.resolveStructureContent(ctx, article.KindPage, pageSlugs)
	if err != nil {
		return refs, err
	}
	_, refs.EnPosts, err = s.resolveStructureContent(ctx, article.KindPost, postSlugs)
	if err != nil {
		return refs, err
	}
	refs.EnCategoryPages, err = s.englishCategoryPages(ctx, categoryPages)
	if err != nil {
		return refs, err
	}
	if len(catSlugs) > 0 {
		q, args, err := sqlx.In(`SELECT `+publicCategoryColumns+` FROM categories c WHERE c.slug IN (?)`, catSlugs)
		if err != nil {
			return refs, err
		}
		var rows []publicCategory
		if err := s.db.SelectContext(ctx, &rows, q, args...); err != nil {
			return refs, err
		}
		refs.Categories = make(map[string]publicCategory, len(rows))
		for _, r := range rows {
			refs.Categories[r.Slug] = r
		}
	}
	return refs, nil
}

// resolveStructureContent は指定された公開スラッグと、同じ種類の公開中の英語版を読む。
func (s *Server) resolveStructureContent(ctx context.Context, kind article.Kind, slugs []string) (map[string]string, map[string]structureContentRef, error) {
	if len(slugs) == 0 {
		return nil, nil, nil
	}
	type row struct {
		Slug               string `db:"slug"`
		Title              string `db:"title"`
		Lang               string `db:"lang"`
		TranslationGroupID string `db:"translation_group_id"`
	}
	now := s.nowFor(ctx)
	q, args, err := sqlx.In(`SELECT a.slug, a.title, a.lang, a.translation_group_id FROM articles a WHERE a.slug IN (?) AND a.kind = ? AND `+
		publishedCondition, slugs, kind, article.StatusPublished, now)
	if err != nil {
		return nil, nil, err
	}
	var rows []row
	if err := s.db.SelectContext(ctx, &rows, q, args...); err != nil {
		return nil, nil, err
	}
	titles := make(map[string]string, len(rows))
	english := make(map[string]structureContentRef, len(rows))
	var groups []string
	for _, r := range rows {
		titles[r.Slug] = r.Title
		if r.Lang == "en" {
			english[r.Slug] = structureContentRef{Slug: r.Slug, Title: r.Title}
		} else if r.TranslationGroupID != "" {
			groups = append(groups, r.TranslationGroupID)
		}
	}
	if len(groups) == 0 {
		return titles, english, nil
	}
	q, args, err = sqlx.In(`SELECT a.slug, a.title, a.lang, a.translation_group_id FROM articles a WHERE a.translation_group_id IN (?) AND a.lang = 'en' AND a.kind = ? AND `+
		publishedCondition, groups, kind, article.StatusPublished, now)
	if err != nil {
		return nil, nil, err
	}
	var enRows []row
	if err := s.db.SelectContext(ctx, &enRows, q, args...); err != nil {
		return nil, nil, err
	}
	byGroup := make(map[string]structureContentRef, len(enRows))
	for _, r := range enRows {
		byGroup[r.TranslationGroupID] = structureContentRef{Slug: r.Slug, Title: r.Title}
	}
	for _, r := range rows {
		if en, ok := byGroup[r.TranslationGroupID]; ok && r.Lang != "en" {
			english[r.Slug] = en
		}
	}
	return titles, english, nil
}

func (s *Server) englishCategoryPages(ctx context.Context, requested map[string]int) (map[string]int, error) {
	if len(requested) == 0 {
		return nil, nil
	}
	cats, err := s.publicCategoriesByLang(ctx, "en")
	if err != nil {
		return nil, err
	}
	pages := make(map[string]int, len(requested))
	for _, cat := range cats {
		switch n := requested[cat.Slug]; {
		case n == 1:
			pages[cat.Slug] = 1
		case n > 1:
			total, err := s.publishedPostCountByLang(ctx, cat.ID, "en")
			if err != nil {
				return nil, err
			}
			pages[cat.Slug] = (total + publicPerPage - 1) / publicPerPage
		}
	}
	return pages, nil
}

// localContentLinkURL はサイト内の相対 URL を解析する。
func localContentLinkURL(raw string) *url.URL {
	if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	return u
}

// contentLinkPageSlug は固定ページを指し得る URL パスからスラッグを取り出す。
func contentLinkPageSlug(path string) string {
	slug := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/")
	if slug == "" || strings.Contains(slug, "/") || article.IsReservedPageSlug(slug) {
		return ""
	}
	return slug
}

func contentLinkPostSlug(path string) string {
	slug, ok := strings.CutPrefix(path, articlesListPath+"/")
	if !ok {
		return ""
	}
	slug = strings.TrimSuffix(slug, "/")
	if strings.Contains(slug, "/") {
		return ""
	}
	return slug
}

// contentLinkCategory はカテゴリのスラッグとページ番号を返す。pathPage はパス形式のページ送りのときだけ入る。
func contentLinkCategory(u *url.URL) (slug string, page, pathPage int) {
	tail, ok := strings.CutPrefix(u.Path, "/categories/")
	if !ok {
		return "", 0, 0
	}
	slug, pathPage, ok = splitPagedParam(strings.TrimSuffix(tail, "/"))
	if !ok || slug == "" || strings.Contains(slug, "/") {
		return "", 0, 0
	}
	if pathPage > 0 {
		return slug, pathPage, pathPage
	}
	page, ok = publicPageNumber(u.Query().Get("page"))
	if !ok {
		return "", 0, 0
	}
	return slug, page, 0
}

// englishContentURL はメニューとトップのリンクを英語表示用に解決する。
func (refs structureRefs) englishContentURL(raw, englishFront string) string {
	u := localContentLinkURL(raw)
	if u == nil {
		return raw
	}
	var target string
	switch u.Path {
	case "/search":
		target = "/en/search"
	case "/", articlesListPath:
		// 最初のページは常に配信する。クエリでページを指定した場合は配信を確認できない。
		if page, ok := publicPageNumber(u.Query().Get("page")); ok && page == 1 {
			target = "/en" + u.Path
		}
	default:
		if slug, page, pathPage := contentLinkCategory(u); slug != "" && page <= refs.EnCategoryPages[slug] {
			target = pagedURL("/en"+categoryPath(slug), pathPage)
		} else if en, ok := refs.EnPosts[contentLinkPostSlug(u.Path)]; ok {
			target = articlePublicPath(article.KindPost, en.Slug, "en")
		} else if en, ok := refs.EnPages[contentLinkPageSlug(u.Path)]; ok {
			target = publicURLPath(article.KindPage, en.Slug, englishFront, "en")
		}
	}
	if target == "" {
		return raw
	}
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		target += raw[i:]
	}
	return target
}

func matchPath(match, current string) bool {
	if match == "" || current == "" {
		return false
	}
	if match == current {
		return true
	}
	mTrim := strings.TrimRight(match, "/")
	cTrim := strings.TrimRight(current, "/")
	if mTrim != "" && mTrim == cTrim {
		return true
	}
	if (match == "/" || match == "") && (current == "/" || current == "") {
		return true
	}
	if (match == "/en/" || match == "/en") && (current == "/en/" || current == "/en") {
		return true
	}
	return false
}

// structureCategorySlugs はサイト構成 st（メニュー・フッターのサイトマップ・トップのボタンとリンク）がリンクする
// カテゴリのスラッグを返す。メニューとフッターは公開ページと同じ解決（publicNav）で、出さない項目のリンクは含めない。
func (s *Server) structureCategorySlugs(ctx context.Context, st SiteStructure) ([]string, error) {
	menu, footer, err := s.publicNav(ctx, st, "", "ja")
	if err != nil {
		return nil, err
	}
	var slugs []string
	add := func(raw string) {
		if u := localContentLinkURL(raw); u != nil {
			if slug, _, _ := contentLinkCategory(u); slug != "" {
				slugs = append(slugs, slug)
			}
		}
	}
	for _, it := range slices.Concat(menu, footer) {
		add(it.URL)
		for _, ch := range it.Children {
			add(ch.URL)
		}
	}
	for _, section := range st.FrontSections {
		add(section.LinkURL)
		add(section.SecondaryURL)
	}
	return slugs, nil
}

// publicMenuItem は公開サイトのナビゲーション・フッターのサイトマップに出す1項目（参照先を解決済み）。
type publicMenuItem struct {
	Label string
	// URL はリンク先。空なら見出しのみ（リンクなし）の項目で、子項目をまとめる見出しとして出す。
	URL string
	// Current は表示中のページを指す項目か（aria-current="page"）。
	Current bool
	// Children は子項目（メニューのドロップダウン・フッターの列のリンク）のうち、参照先があり形の正しいもの。
	Children []publicMenuItem
	// HasCurrent は子項目のどれかが表示中のページを指すか（ドロップダウンの親の項目を強調する）。
	HasCurrent bool
	// ID は子項目の一覧に付ける id（ドロップダウンを開くボタンの aria-controls）。子項目が無ければ空。
	ID string
}

// publicMenu は保存済みのメニューを、表示中のパス currentPath（デコード済み）に合わせて解決する。
// 表示言語が "en" の場合は英語ラベル（LabelEn）や英語ページ・英語カテゴリ名を使用し、英語で配信するリンク先があればその URL を使う。
// 参照先が無い・未公開の項目と、形の正しくない項目は出さない。
func (s *Server) publicMenu(ctx context.Context, st SiteStructure, currentPath string, lang ...string) ([]publicMenuItem, error) {
	menu, _, err := s.publicNav(ctx, st, currentPath, lang...)
	return menu, err
}

// publicNav は保存済みのメニューとフッターのサイトマップを、表示中のパス currentPath に合わせて解決する（参照先は
// 1回で読む）。解決の決まりは publicMenu と同じ。
func (s *Server) publicNav(ctx context.Context, st SiteStructure, currentPath string, lang ...string) (menu, footer []publicMenuItem, err error) {
	if len(st.Menu) == 0 && len(st.FooterMenu) == 0 {
		return nil, nil, nil
	}
	header := st.Menu
	if len(header) > maxMenuItems {
		header = header[:maxMenuItems]
	}
	foot := st.FooterMenu
	if len(foot) > maxFooterColumns {
		foot = foot[:maxFooterColumns]
	}
	isEn := len(lang) > 0 && strings.ToLower(strings.TrimSpace(lang[0])) == "en"
	refs, err := s.resolveStructureRefs(ctx, SiteStructure{Menu: header, FooterMenu: foot, FrontPage: st.FrontPage}, isEn)
	if err != nil {
		return nil, nil, err
	}
	r := menuResolver{
		refs:    refs,
		front:   resolvedFrontPage(st, refs),
		current: currentPath,
		isEn:    isEn,
	}
	return r.tree(header, "site-submenu"), r.tree(foot, ""), nil
}

// menuResolver はメニューの項目を、参照先（refs）と表示中のパス・表示言語に合わせて公開用の項目にする。
type menuResolver struct {
	refs structureRefs
	// front はトップに出している公開中のページのスラッグ（無ければ空）。
	front   string
	current string
	isEn    bool
}

// tree は最上位の項目とその子項目を解決する。参照先の無い親でも、表示名があり子項目が残るなら見出しとして出し、
// 子項目がすべて出せない見出しのみの項目は出さない。idPrefix が空でなければ、子項目のある項目に
// "<idPrefix>-<番号>" の ID を付ける。
func (r menuResolver) tree(items []MenuItem, idPrefix string) []publicMenuItem {
	var out []publicMenuItem
	for i, it := range items {
		if validateMenuItem(it) != nil {
			continue
		}
		var children []publicMenuItem
		hasCurrent := false
		for j, ch := range it.Children {
			if j >= maxMenuChildren {
				break
			}
			if validateMenuChild(ch) != nil {
				continue
			}
			if c, ok := r.item(ch); ok {
				children = append(children, c)
				hasCurrent = hasCurrent || c.Current
			}
		}
		p, ok := r.item(it)
		if !ok {
			label := r.ownLabel(it)
			if label == "" || len(children) == 0 {
				continue
			}
			p = publicMenuItem{Label: label}
		}
		if p.URL == "" && len(children) == 0 {
			continue
		}
		if len(children) > 0 {
			p.Children, p.HasCurrent = children, hasCurrent
			if idPrefix != "" {
				p.ID = fmt.Sprintf("%s-%d", idPrefix, i+1)
			}
		}
		out = append(out, p)
	}
	return out
}

// ownLabel は項目に入力された表示名（英語表示では英語の表示名、空なら日本語の表示名）を返す。
func (r menuResolver) ownLabel(it MenuItem) string {
	return localizedStructureText(it.Label, it.LabelEn, r.isEn)
}

func localizedStructureText(text, textEn string, isEn bool) string {
	if isEn {
		if translated := strings.TrimSpace(textEn); translated != "" {
			return translated
		}
	}
	return strings.TrimSpace(text)
}

// item は1項目の参照先を解決する（子項目は見ない）。参照先が無い・未公開の項目は ok が false。見出しのみの項目は
// URL が空。
func (r menuResolver) item(it MenuItem) (publicMenuItem, bool) {
	var p publicMenuItem
	refs, front, isEn := r.refs, r.front, r.isEn
	switch it.Type {
	case MenuItemPage:
		title, ok := refs.Pages[it.Target]
		if !ok {
			return p, false
		}
		if isEn {
			if enRef, ok := refs.EnPages[it.Target]; ok {
				title = enRef.Title
			}
		}
		p = publicMenuItem{Label: title, URL: publicURLPath(article.KindPage, it.Target, front)}
	case MenuItemCategory:
		cat, ok := refs.Categories[it.Target]
		if !ok {
			return p, false
		}
		lang := "ja"
		if isEn {
			lang = "en"
		}
		p = publicMenuItem{Label: cat.localize(lang).Name, URL: categoryPath(it.Target)}
	case MenuItemArticles:
		p = publicMenuItem{Label: "記事一覧", URL: articlesListPath}
		if isEn {
			p.Label = "Articles"
		}
	case MenuItemURL:
		p.URL = it.Target
	case MenuItemGroup:
		// 見出しのみ: リンクを持たず、現在の項目にもならない。表示名は下で入れる。
	default:
		return p, false
	}

	label := r.ownLabel(it)
	if isEn && it.Type != MenuItemURL && it.Type != MenuItemGroup {
		label = strings.TrimSpace(it.LabelEn)
	}
	if label != "" {
		p.Label = label
	}

	if isEn {
		p.URL = refs.englishContentURL(p.URL, refs.EnPages[front].Slug)
	}
	if u := localContentLinkURL(p.URL); u != nil {
		p.Current = matchPath(u.Path, r.current)
	}
	return p, true
}

// articlesLabelSet は公開サイトで記事の一覧（/articles）を指す文言（articlesLabels）。
type articlesLabelSet struct {
	// Label は一覧の呼び名（見出し・パンくず・タイトル）。例: 「ニュース」・"News"。
	Label string
	// Back は記事ページの戻るリンク（例: 「ニュース一覧へ戻る」・"Back to News"）。
	Back string
	// All はトップの新着記事の下のリンク（例: 「ニュース一覧へ」・"All News"）。
	All string
}

// articlesLabels は st のメニュー（site_menu）の articles 項目の表示名から、記事の一覧を指す文言を作る。
// 日本語は Label、英語は LabelEn を使い、項目が無い・表示名が空なら「記事一覧」・"Articles"。
// 日本語の呼び名が「一覧」で終わるときは「一覧」を重ねない（「記事一覧へ戻る」であって「記事一覧一覧へ戻る」ではない）。
func articlesLabels(st SiteStructure, lang string) articlesLabelSet {
	isEn := lang == "en"
	label := ""
	if it, ok := findArticlesMenuItem(st.Menu); ok {
		if isEn {
			label = strings.TrimSpace(it.LabelEn)
		} else {
			label = strings.TrimSpace(it.Label)
		}
	}
	if isEn {
		if label == "" {
			label = "Articles"
		}
		return articlesLabelSet{Label: label, Back: "Back to " + label, All: "All " + label}
	}
	if label == "" {
		label = "記事一覧"
	}
	list := label + "一覧"
	if strings.HasSuffix(label, "一覧") {
		list = label
	}
	return articlesLabelSet{Label: label, Back: list + "へ戻る", All: list + "へ"}
}

// findArticlesMenuItem はメニューで最初の articles 項目を返す。公開メニュー（menuResolver.tree）と同じく、
// 検証を通る最上位の項目と、その子項目（1階層・最大 maxMenuChildren 件）だけを見て、改ざんされた孫項目などの
// 表示名は使わない。
func findArticlesMenuItem(items []MenuItem) (MenuItem, bool) {
	for i, it := range items {
		if i >= maxMenuItems {
			break
		}
		if validateMenuItem(it) != nil {
			continue
		}
		if it.Type == MenuItemArticles {
			return it, true
		}
		for j, ch := range it.Children {
			if j >= maxMenuChildren {
				break
			}
			if validateMenuChild(ch) == nil && ch.Type == MenuItemArticles {
				return ch, true
			}
		}
	}
	return MenuItem{}, false
}

// frontData は front.html（トップに固定ページを出すときのトップページ）に渡すデータ。
// 埋め込んだ articleData はトップに出すページ（アイキャッチ・タイトル・本文）で、content_head もこれを読む。
type frontData struct {
	articleData
	Sections []renderedFrontSection
	// Cards は cards セクションで参照された固定ページ（公開中のものだけ、設定順）。
	Cards []publicArticle
	// News は新着記事（frontNewsCount 件）。
	News []publicArticle
	// ShowNews は「新着記事」の欄を出すか（showFrontNews）。
	ShowNews bool
}

type renderedFrontSection struct {
	Type           FrontSectionType
	Page           publicPage
	Hero           articleData
	Cards          []publicArticle
	News           []publicArticle
	ShowNews       bool
	Tag            string
	Limit          int
	Title          string
	Layout         string
	LinkURL        string
	LinkLabel      string
	SecondaryURL   string
	SecondaryLabel string
	Index          bool
	ID             string
	IndexArticles  []publicArticle
	Pagination     pagination
}

func (view *renderedFrontSection) localizeEnglish(section FrontSection, refs structureRefs, englishFront string) {
	view.Title = localizedStructureText(section.Title, section.TitleEn, true)
	view.LinkLabel = localizedStructureText(section.LinkLabel, section.LinkLabelEn, true)
	view.SecondaryLabel = localizedStructureText(section.SecondaryLabel, section.SecondaryLabelEn, true)
	view.LinkURL = refs.englishContentURL(section.LinkURL, englishFront)
	view.SecondaryURL = refs.englishContentURL(section.SecondaryURL, englishFront)
}

// fillDefaults は空の見出し・ボタンの文言を、言語 lang の公開ページに出す既定の言葉にする。サイト構成の欄の
// placeholder（settings_structure.html）も同じ i18n のキーを引き、公開ページと食い違わないようにする。
func (view *renderedFrontSection) fillDefaults(lang string) {
	fill := func(text *string, key string) { *text = cmp.Or(*text, i18n.Translate(lang, key)) }
	switch view.Type {
	case FrontSectionHero:
		fill(&view.LinkLabel, "structure_section_hero_link_label_default")
		fill(&view.SecondaryLabel, "structure_section_secondary_label_default")
	case FrontSectionGallery:
		fill(&view.Title, "structure_section_gallery_title_default")
		fill(&view.LinkLabel, "structure_gallery_link_label_default")
	case FrontSectionArticleList:
		fill(&view.Title, "structure_section_article_title_default")
	}
}

func sectionID(kind FrontSectionType, occurrence int) string {
	name := string(kind)
	if kind == FrontSectionArticleList {
		name = "news"
	}
	base := "front-" + name + "-title"
	if occurrence <= 1 {
		return base
	}
	return fmt.Sprintf("%s-%d", base, occurrence)
}

// showFrontNews はトップに固定ページを出すトップページに「新着記事」の欄を出すかを返す。新着記事が1件以上あるか、
// メニューに記事の一覧（articles）の項目があるサイトでは出す。記事を書かないサイト（ドキュメントや固定ページ中心の
// サイト）で、新着記事が無く、メニューからも記事の一覧へ行けないときは、「まだ公開された記事はありません。」だけの欄を出さない。
func showFrontNews(news []publicArticle, menu []MenuItem) bool {
	if len(news) > 0 {
		return true
	}
	_, ok := findArticlesMenuItem(menu)
	return ok
}

// resolvedFrontPage は st の front_page が公開中のページ（refs で解決済み）ならそのスラッグを、未設定・参照切れなら空を返す。
func resolvedFrontPage(st SiteStructure, refs structureRefs) string {
	if st.FrontPage == "" || validateStructureSlug(st.FrontPage) != nil {
		return ""
	}
	if _, ok := refs.Pages[st.FrontPage]; !ok {
		return ""
	}
	return st.FrontPage
}

// frontPageSlug はトップに公開中のページを出しているとき、そのページのスラッグを返す。未設定・参照切れなら空。
// サイトマップ・llms.txt は、このページの URL を / として載せる（/<slug> は / へ転送するため）。
func (s *Server) frontPageSlug(ctx context.Context) (string, error) {
	st := s.loadSiteStructure(ctx)
	refs, err := s.resolveStructureRefs(ctx, SiteStructure{FrontPage: st.FrontPage}, false)
	if err != nil {
		return "", err
	}
	return resolvedFrontPage(st, refs), nil
}

// publicURLPath は記事・ページの公開 URL のパス。トップに出しているページ（front）は / または /en/ にする。
func publicURLPath(kind article.Kind, slug, front string, lang ...string) string {
	l := ""
	if len(lang) > 0 {
		l = lang[0]
	}
	if kind == article.KindPage && front != "" && slug == front {
		if strings.ToLower(strings.TrimSpace(l)) == "en" {
			return "/en/"
		}
		return "/"
	}
	return articlePublicPath(kind, slug, l)
}

// frontPage は保存済みの front_page が公開中のページなら、そのページを返す。未設定・参照切れなら ok=false。
func (s *Server) frontPage(st SiteStructure) (publicArticle, bool, error) {
	if st.FrontPage == "" || validateStructureSlug(st.FrontPage) != nil {
		return publicArticle{}, false, nil
	}
	a, err := s.publishedBySlug(st.FrontPage)
	if errors.Is(err, sql.ErrNoRows) {
		return publicArticle{}, false, nil
	}
	if err != nil {
		return publicArticle{}, false, err
	}
	return a, a.Kind == article.KindPage, nil
}

// frontNews はトップに固定ページを出すトップの、言語 lang の新着記事を frontNewsCount 件まで返す。categoryID が 0 なら
// 全カテゴリ。並べる記事の条件は、記事の一覧ページと同じ publicListCondition。
func (s *Server) frontNews(ctx context.Context, lang string, categoryID int64) ([]publicArticle, error) {
	where, args := publicListCondition(lang, categoryID, "", s.nowFor(ctx))
	news := []publicArticle{}
	if err := s.db.SelectContext(ctx, &news, `SELECT `+publicArticleColumns+publicArticleFrom+`WHERE `+where+
		` ORDER BY julianday(a.published_at) DESC, a.id LIMIT ?`, append(args, frontNewsCount)...); err != nil {
		return nil, err
	}
	for i := range news {
		news[i].ImageHTML = s.responsiveImage(news[i].FeaturedImage, news[i].Title, "card-image")
	}
	return news, nil
}

// renderFront はトップに固定ページ front を出すトップページを描画する。<title>・description・JSON-LD はサイトのトップのまま。
func (s *Server) renderFront(c echo.Context, p publicPage, front publicArticle, st SiteStructure) error {
	ctx := c.Request().Context()
	p.GalleryQueryResolver = s.galleryQueryResolver()
	var scratch publicPage
	base := s.baseURL(c)
	body, err := s.loadArticleBody(c, front, &scratch, base)
	if err != nil {
		return err
	}
	// og:image はページのアイキャッチ、無ければサイト全体の OGP 画像を使う（ページのタイトルを描いた動的 OGP 画像は
	// トップには合わない。トップの <title>・description はサイトのもの）。
	p.OGImage = s.siteOGImageURLFor(base, p.Lang)
	if front.FeaturedImage != "" {
		p.OGImage = scratch.OGImage
	}
	body.GeneratedOGImage = false
	data := frontData{articleData: body}

	refs, err := s.resolveStructureRefs(ctx, SiteStructure{FrontSections: st.FrontSections}, p.Lang == "en")
	if err != nil {
		return err
	}
	var cardSlugs []string
	for _, section := range st.FrontSections {
		if section.Type != FrontSectionCards {
			continue
		}
		for _, slug := range section.Pages {
			if _, ok := refs.Pages[slug]; ok && slug != front.Slug && !slices.Contains(cardSlugs, slug) {
				cardSlugs = append(cardSlugs, slug)
			}
		}
	}
	var lookupSlugs []string
	for _, slug := range cardSlugs {
		targetSlug := slug
		if p.Lang == "en" {
			if enRef, ok := refs.EnPages[slug]; ok && enRef.Slug != "" {
				targetSlug = enRef.Slug
			}
		}
		lookupSlugs = append(lookupSlugs, targetSlug)
	}
	if len(lookupSlugs) > 0 {
		q, args, err := sqlx.In(`SELECT `+publicArticleColumns+publicArticleFrom+`WHERE a.slug IN (?) AND a.kind = 'page' AND `+
			publishedCondition, lookupSlugs, article.StatusPublished, s.nowFor(ctx))
		if err != nil {
			return err
		}
		var rows []publicArticle
		if err := s.db.SelectContext(ctx, &rows, q, args...); err != nil {
			return err
		}
		bySlug := make(map[string]publicArticle, len(rows))
		for _, r := range rows {
			r.ImageHTML = s.responsiveImage(r.FeaturedImage, r.Title, "front-card-image")
			r.Excerpt = articleDescription(r, r.ContentHTML)
			bySlug[r.Slug] = r
		}
		for _, targetSlug := range lookupSlugs {
			if r, ok := bySlug[targetSlug]; ok {
				data.Cards = append(data.Cards, r)
			}
		}
	}

	data.News, err = s.frontNews(ctx, p.Lang, 0)
	if err != nil {
		return err
	}
	data.ShowNews = showFrontNews(data.News, st.Menu)
	sectionOccurrences := map[FrontSectionType]int{}
	for _, section := range st.FrontSections {
		sectionOccurrences[section.Type]++
		layout := section.Layout
		if section.Type == FrontSectionGallery {
			layout = normalizeGalleryLayout(layout)
		}
		limit := section.Limit
		if section.Type == FrontSectionGallery && limit <= 0 {
			limit = 6
		}
		view := renderedFrontSection{Type: section.Type, Page: p, Hero: body, Tag: section.Tag, Limit: limit, Title: section.Title, Layout: layout, LinkURL: section.LinkURL, LinkLabel: section.LinkLabel, SecondaryURL: section.SecondaryURL, SecondaryLabel: section.SecondaryLabel, ID: sectionID(section.Type, sectionOccurrences[section.Type])}
		if p.Lang == "en" {
			view.localizeEnglish(section, refs, front.Slug)
		}
		view.fillDefaults(p.Lang)
		switch section.Type {
		case FrontSectionCards:
			for _, slug := range section.Pages {
				if slug == front.Slug {
					continue
				}
				targetSlug := slug
				if p.Lang == "en" {
					if ref, ok := refs.EnPages[slug]; ok && ref.Slug != "" {
						targetSlug = ref.Slug
					}
				}
				for _, card := range data.Cards {
					if card.Slug == targetSlug {
						view.Cards = append(view.Cards, card)
						break
					}
				}
			}
		case FrontSectionArticleList:
			view.News = data.News
			if section.ArticleTag != "" {
				categoryID, err := s.articleTagCategoryID(section.ArticleTag)
				if err != nil {
					return err
				}
				view.News, err = s.frontNews(ctx, p.Lang, categoryID)
				if err != nil {
					return err
				}
			}
			view.ShowNews = showFrontNews(view.News, st.Menu)
		}
		data.Sections = append(data.Sections, view)
	}
	if s.publicTheme(c).Layout.FrontSidebar {
		docNav, err := s.frontPageHierarchyNav(ctx, front, p.Lang, st)
		if err != nil {
			return err
		}
		p.DocNav = docNav
	}
	p.Data = data
	return s.renderPublic(c, http.StatusOK, "front", p)
}

// --- 管理画面「サイト構成」 ---

// structureOption は選択肢に出すページ・カテゴリ。
type structureOption struct {
	Slug  string `db:"slug"`
	Title string `db:"title"`
}

// structureRow は管理画面のメニュー（またはフッターのサイトマップ）の1行。Missing は参照先が無い・未公開のときの
// 参照先のスラッグで、選択肢に残して保存し直しても失われないようにする。
type structureRow struct {
	MenuItem
	Missing string
	// Index は行の位置（最上位の項目、その子項目、次の最上位の項目…の順に平らに並べた0始まりの番号。行の操作の
	// ボタンの値と欄の id）、Number は最上位の項目の1始まりの番号、Child は子項目の1始まりの番号（最上位の行は 0）。
	Index, Number, Child int
	// First・Last は兄弟（最上位の項目どうし・同じ親の子項目どうし）の最初・最後か（「上へ」「下へ」を押せなくする）。
	First, Last bool
	// Rows は子項目の行（最上位の行だけ）。
	Rows []structureRow
	// CanAddChild は子項目を足せるか（最上位の行）、CanIndent は直前の最上位の項目の子項目にできるか、CanOutdent は
	// 子項目を最上位の項目に出せるか。
	CanAddChild, CanIndent, CanOutdent bool
	// E は行の属する編集欄（欄の名前の接頭辞・選択肢・翻訳）。
	E *structureMenuEditor
}

// IsChild は子項目の行か。
func (r structureRow) IsChild() bool { return r.Child > 0 }

// Lang は行を描く表示言語（テンプレートの {{$ja := ne .Lang "en"}}）。
func (r structureRow) Lang() string { return r.E.Lang }

// structureMenuEditor は管理画面のメニュー・フッターのサイトマップの編集欄（settings_structure.html の
// structure_menu_editor）。2つの欄は同じ部品で描き、欄の名前と操作の値の接頭辞だけを変える。
type structureMenuEditor struct {
	// Translator は編集欄の表示言語（Lang）と {{.T}}・{{.THtml}}。
	i18n.Translator
	// Prefix はフォームの欄の名前（<Prefix>_type など）と id（<Prefix>-type-0 など）の接頭辞（menu・footer）。
	// OpPrefix は行の操作（op）の値の接頭辞（メニューは空、フッターは "footer-"）。
	Prefix, OpPrefix string
	Footer           bool
	Rows             []structureRow
	// CanAdd は最上位の項目（フッターでは列）を足せるか。
	CanAdd                             bool
	MaxTop, MaxChildren, MaxLabelRunes int
	Pages, Categories                  []structureOption
	Types                              []MenuItemType
	// Multilingual は多言語対応が ON か。OFF のあいだは「表示名（英語）」の欄を出さない（値は消えないよう hidden で送り直す）。
	Multilingual bool
}

// ChildTypes は子項目の行で選べる種類（見出しのみは最上位だけ）。
func (e *structureMenuEditor) ChildTypes() []MenuItemType {
	return slices.DeleteFunc(slices.Clone(e.Types), func(t MenuItemType) bool { return t == MenuItemGroup })
}

// structureSelect はトップページ・カードの選択欄。
type structureSelect struct {
	Value   string
	Missing string
	// Number は画面に出す番号（カードの1始まりの番号）。
	Number int
}

type structureSettingsData struct {
	Sections          []frontSectionForm
	FrontSectionTypes []FrontSectionType
	Multilingual      bool
	Japanese          i18n.Translator
	English           i18n.Translator
	Rows              []structureRow
	FrontPage         structureSelect
	FrontCards        []structureSelect
	Pages             []structureOption
	Categories        []structureOption
	GalleryTags       []string
	TopGalleryTag     string
	TopGalleryLimit   int
	TopGalleryTitle   string
	// TopGalleryLimitOptions は表示枚数の選択肢（topGalleryLimitOptions。保存済みの枚数が選択肢に無ければ足す）。
	TopGalleryLimitOptions []int
	// TopGalleryCount は TopGalleryTag の付いた写真の枚数。TopGalleryStatus はその案内の文（表示言語に翻訳済み。
	// JavaScript なしでも出し、JavaScript があれば入力に合わせて書き換える）。
	TopGalleryCount  int
	TopGalleryStatus string
	// TopGalleryLayout は選んでいる並べ方（空なら既定の行揃え）、TopGalleryLayouts は選べる並べ方（画面に出す順）。
	TopGalleryLayout    string
	TopGalleryLayouts   []string
	TopGalleryLinkURL   string
	TopGalleryLinkLabel string
	// MaxGalleryLinkLabelRunes は「すべて見る」リンクの文言の最大文字数（入力欄の maxlength）。
	MaxGalleryLinkLabelRunes int
	Types                    []MenuItemType
	// Menu・Footer はメニューとフッターのサイトマップの編集欄。
	Menu, Footer *structureMenuEditor
	// Warnings は参照先が無い・未公開の項目の警告（表示言語に翻訳済み）。
	Warnings []string
	// Unsaved は行の追加・削除・移動の後で、まだ保存していない表示か。
	Unsaved          bool
	CanAddRow        bool
	MaxMenuItems     int
	MaxMenuChildren  int
	MaxFooterColumns int
	MaxFrontCards    int
	MaxFrontSections int
	MaxLabelRunes    int
	CanPushSettings  bool
	// Opened はフォームの opened（openedValues）。
	Opened    string
	JustSaved bool
}

type frontSectionForm struct {
	FrontSection
	Index             int
	Number            int
	First             bool
	Last              bool
	PagesText         string
	EffectiveLayout   string
	MissingArticleTag string
}

func (s *Server) handleStructureSettings(c echo.Context) error {
	s.refreshSiteSettings(c.Request().Context())
	st := s.loadSiteStructure(c.Request().Context())
	return s.renderStructure(c, http.StatusOK, st, openedValues(st.values()), false, "")
}

// values はサイト構成の項目（structureSettings）ごとの値を返す。
func (st SiteStructure) values() map[string]string {
	values := make(map[string]string, len(structureSettings))
	for _, key := range structureSettings {
		values[key] = st.value(key)
	}
	return values
}

// handleStructureSettingsSave はサイト構成のフォームを受ける。op が add・delete:<i>・up:<i>・down:<i> なら
// JavaScript なしでも行を編集できるよう、保存せずに編集後のフォームを表示し直す。それ以外（save）は保存する。
func (s *Server) handleStructureSettingsSave(c echo.Context) error {
	st, err := structureFromForm(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	// 開いたときの値の印は、表示し直しても保存するまで持ち続ける。
	opened := cmp.Or(c.FormValue("opened"), openedValues(s.loadSiteStructure(ctx).values()))
	op := c.FormValue("op")
	if op != "" && op != "save" {
		if strings.HasPrefix(op, "section-") {
			st.FrontSections = applyFrontSectionOp(st.FrontSections, op)
		} else if rest, ok := strings.CutPrefix(op, footerOpPrefix); ok {
			st.FooterMenu = applyRowOp(st.FooterMenu, rest, maxFooterColumns)
		} else {
			st.Menu = applyRowOp(st.Menu, op, maxMenuItems)
		}
		return s.renderStructure(c, http.StatusOK, st, opened, true, "")
	}
	st.Menu = dropBlankRows(st.Menu)
	st.FooterMenu = dropBlankRows(st.FooterMenu)
	_, err = s.saveOpenedSettings(ctx, opened, st.values(), func() map[string]string { return s.loadSiteStructure(ctx).values() }, func(tx *sqlx.Tx, edited map[string]string) error {
		if _, ok := edited[settingFrontPage]; !ok {
			return nil
		}
		// トップの構成を一度も設定していないサイトの既定は、トップに出すページで変わる。画面に出ていた構成のまま残るよう書く。
		_, err := tx.Exec(`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP) ON CONFLICT(key) DO NOTHING`,
			settingFrontSections, st.value(settingFrontSections))
		return err
	})
	if err != nil {
		var se *siteStructureError
		if errors.As(err, &se) {
			return s.renderStructure(c, http.StatusUnprocessableEntity, st, opened, true, se.localize(string(language(c))))
		}
		return err
	}
	flash := "structure_saved"
	switch s.reflectAfterPublish() {
	case flashPublishedManual:
		flash = "structure_saved_manual"
	case flashPublishedReflecting:
		flash = "structure_saved_reflecting"
	}
	return c.Redirect(http.StatusSeeOther, "/admin/settings/structure?flash="+flash)
}

func applyFrontSectionOp(sections []FrontSection, op string) []FrontSection {
	if op == "section-add" {
		if len(sections) < maxFrontSections {
			sections = append(sections, FrontSection{Type: FrontSectionArticleList})
		}
		return sections
	}
	name, raw, ok := strings.Cut(op, "section-")
	if !ok {
		return sections
	}
	name, raw, ok = strings.Cut(raw, ":")
	if !ok {
		return sections
	}
	i, err := strconv.Atoi(raw)
	if err != nil || i < 0 || i >= len(sections) {
		return sections
	}
	switch name {
	case "delete":
		return slices.Delete(sections, i, i+1)
	case "up":
		if i > 0 {
			sections[i-1], sections[i] = sections[i], sections[i-1]
		}
	case "down":
		if i < len(sections)-1 {
			sections[i], sections[i+1] = sections[i+1], sections[i]
		}
	}
	return sections
}

// footerOpPrefix はフッターのサイトマップの行の操作（op）の値の接頭辞（footer-add・footer-delete:<i> など）。
const footerOpPrefix = "footer-"

// structureFromForm はフォームのメニューの行（menu_type・menu_page・menu_category・menu_url・menu_label・
// menu_label_en・menu_depth の並び）と、フッターのサイトマップの行（footer_ で始まる同じ並び）、トップの設定を読む。
func structureFromForm(c echo.Context) (SiteStructure, error) {
	form, err := c.FormParams()
	if err != nil {
		return SiteStructure{}, echo.NewHTTPError(http.StatusBadRequest, "invalid form")
	}
	var st SiteStructure
	st.Menu = menuFromForm(form, "menu", maxMenuItems)
	st.FooterMenu = menuFromForm(form, "footer", maxFooterColumns)
	st.FrontPage = strings.TrimSpace(form.Get("front_page"))
	types := form["section_type"]
	for i, rawType := range types {
		section := FrontSection{Type: FrontSectionType(strings.TrimSpace(rawType))}
		at := func(key string) string {
			if i < len(form["section_"+key]) {
				return strings.TrimSpace(form["section_"+key][i])
			}
			return ""
		}
		section.Tag = at("tag")
		section.Title, section.TitleEn = at("title"), at("title_en")
		section.Layout = at("layout")
		section.LinkURL, section.LinkLabel, section.LinkLabelEn = at("link_url"), at("link_label"), at("link_label_en")
		section.SecondaryURL, section.SecondaryLabel, section.SecondaryLabelEn = at("secondary_url"), at("secondary_label"), at("secondary_label_en")
		section.ArticleTag = at("article_tag")
		if raw := at("limit"); raw != "" {
			limit, err := strconv.Atoi(raw)
			if err != nil {
				return SiteStructure{}, echo.NewHTTPError(http.StatusBadRequest, "invalid form")
			}
			section.Limit = limit
		}
		if i < len(form["section_pages"]) {
			for _, slug := range strings.Split(form["section_pages"][i], ",") {
				if slug = strings.TrimSpace(slug); slug != "" && !slices.Contains(section.Pages, slug) {
					section.Pages = append(section.Pages, slug)
				}
			}
		}
		st.FrontSections = append(st.FrontSections, clearUnusedFrontSectionFields(section))
	}
	return st, nil
}

// menuFromForm はフォームの接頭辞 prefix（menu・footer）の行を読む。行の種類に応じて、対応する欄の値を Target に
// する。<prefix>_depth が "1" の行は直前の最上位の行の子項目にする（最上位の行より前の子の行は最上位として読む。
// depth の無い古いフォームはすべて最上位）。
func menuFromForm(form url.Values, prefix string, maxTop int) []MenuItem {
	types := form[prefix+"_type"]
	// 不正に大きなフォームで描画を重くしないよう、上限を少し超える行までしか読まない（超過は保存時に検査で拒否する）。
	if limit := maxTop*(maxMenuChildren+1) + 1; len(types) > limit {
		types = types[:limit]
	}
	at := func(name string, i int) string {
		if v := form[prefix+"_"+name]; i < len(v) {
			return strings.TrimSpace(v[i])
		}
		return ""
	}
	var menu []MenuItem
	for i, t := range types {
		it := MenuItem{
			Type:    MenuItemType(t),
			Label:   at("label", i),
			LabelEn: at("label_en", i),
		}
		switch it.Type {
		case MenuItemPage:
			it.Target = at("page", i)
		case MenuItemCategory:
			it.Target = at("category", i)
		case MenuItemURL:
			it.Target = at("url", i)
		}
		if at("depth", i) == "1" && len(menu) > 0 {
			parent := &menu[len(menu)-1]
			parent.Children = append(parent.Children, it)
			continue
		}
		menu = append(menu, it)
	}
	return menu
}

// menuPos は平らに並べた行の位置 i（最上位の項目、その子項目、次の最上位の項目…の順）を、最上位の項目の位置 top と
// 子項目の位置 child（最上位の行なら -1）にする。範囲外なら ok が false。
func menuPos(menu []MenuItem, i int) (top, child int, ok bool) {
	n := 0
	for t, it := range menu {
		if i == n {
			return t, -1, true
		}
		n++
		if i < n+len(it.Children) {
			return t, i - n, true
		}
		n += len(it.Children)
	}
	return 0, 0, false
}

// applyRowOp はメニューの行に op を適用する。add は最上位の項目を足し（maxTop まで）、<name>:<i> は平らに並べた i 番目の
// 行に対して delete（最上位なら子項目ごと）・up・down（兄弟の中で入れ替え）・child（子項目を足す）・indent（直前の
// 最上位の項目の最後の子項目にする）・outdent（子項目を親の直後の最上位の項目にする）を行う。できない操作は何もしない。
func applyRowOp(menu []MenuItem, op string, maxTop int) []MenuItem {
	if op == "add" {
		if len(menu) < maxTop {
			menu = append(menu, MenuItem{Type: MenuItemPage})
		}
		return menu
	}
	name, idx, ok := strings.Cut(op, ":")
	i, err := strconv.Atoi(idx)
	if !ok || err != nil || i < 0 {
		return menu
	}
	top, child, ok := menuPos(menu, i)
	if !ok {
		return menu
	}
	if child < 0 {
		switch name {
		case "delete":
			return slices.Delete(menu, top, top+1)
		case "up":
			if top > 0 {
				menu[top-1], menu[top] = menu[top], menu[top-1]
			}
		case "down":
			if top < len(menu)-1 {
				menu[top], menu[top+1] = menu[top+1], menu[top]
			}
		case "child":
			if len(menu[top].Children) < maxMenuChildren {
				menu[top].Children = append(menu[top].Children, MenuItem{Type: MenuItemPage})
			}
		case "indent":
			if canIndent(menu, top) {
				menu[top-1].Children = append(menu[top-1].Children, menu[top])
				return slices.Delete(menu, top, top+1)
			}
		}
		return menu
	}
	children := menu[top].Children
	switch name {
	case "delete":
		menu[top].Children = nilIfEmpty(slices.Delete(children, child, child+1))
	case "up":
		if child > 0 {
			children[child-1], children[child] = children[child], children[child-1]
		}
	case "down":
		if child < len(children)-1 {
			children[child], children[child+1] = children[child+1], children[child]
		}
	case "outdent":
		if len(menu) < maxTop {
			it := children[child]
			menu[top].Children = nilIfEmpty(slices.Delete(children, child, child+1))
			menu = slices.Insert(menu, top+1, it)
		}
	}
	return menu
}

// canIndent は最上位の top 番目の項目を、直前の最上位の項目の子項目にできるか返す（子項目を持つ項目・見出しのみの
// 項目は子項目にできない）。
func canIndent(menu []MenuItem, top int) bool {
	return top > 0 && top < len(menu) && len(menu[top].Children) == 0 && menu[top].Type != MenuItemGroup &&
		len(menu[top-1].Children) < maxMenuChildren
}

// nilIfEmpty は空の子項目を nil にする（保存する JSON に "children" を出さず、読み直した値と同じにする）。
func nilIfEmpty(items []MenuItem) []MenuItem {
	if len(items) == 0 {
		return nil
	}
	return items
}

// dropBlankRows は何も入力していない行（参照先・表示名とも空の、記事の一覧以外の行）を除く。
// 「行を追加」したまま保存しても、空の行のためにエラーにならないようにする。子項目の残る最上位の行は残す。
func dropBlankRows(menu []MenuItem) []MenuItem {
	blank := func(it MenuItem) bool {
		return it.Type != MenuItemArticles && it.Target == "" && it.Label == "" && it.LabelEn == ""
	}
	for i := range menu {
		menu[i].Children = nilIfEmpty(slices.DeleteFunc(menu[i].Children, blank))
	}
	return slices.DeleteFunc(menu, func(it MenuItem) bool { return blank(it) && len(it.Children) == 0 })
}

// structureRows は編集欄 e の行を、参照先 refs を確かめながら作る（参照先が無い・未公開の行は Missing に入れる）。
func structureRows(e *structureMenuEditor, items []MenuItem, refs structureRefs) []structureRow {
	var rows []structureRow
	index := 0
	for i, it := range items {
		row := structureRow{MenuItem: it, Index: index, Number: i + 1, First: i == 0, Last: i == len(items)-1, E: e,
			CanAddChild: len(it.Children) < maxMenuChildren, CanIndent: canIndent(items, i)}
		row.Missing = missingTarget(it, refs)
		index++
		for j, ch := range it.Children {
			cr := structureRow{MenuItem: ch, Index: index, Number: i + 1, Child: j + 1, First: j == 0, Last: j == len(it.Children)-1, E: e,
				CanOutdent: len(items) < e.MaxTop}
			cr.Missing = missingTarget(ch, refs)
			row.Rows = append(row.Rows, cr)
			index++
		}
		rows = append(rows, row)
	}
	return rows
}

// missingTarget は項目の参照先（ページ・カテゴリ）が無い・未公開ならそのスラッグを、あれば空を返す。
func missingTarget(it MenuItem, refs structureRefs) string {
	if it.Target == "" {
		return ""
	}
	switch it.Type {
	case MenuItemPage:
		if _, ok := refs.Pages[it.Target]; !ok {
			return it.Target
		}
	case MenuItemCategory:
		if _, ok := refs.Categories[it.Target]; !ok {
			return it.Target
		}
	}
	return ""
}

// structureRowWarnings は参照先が無い・未公開の行の警告（表示言語 lang）を返す。表示名が空なら行の番号
// （子項目は「2-3」の形）で示す。
func structureRowWarnings(lang string, rows []structureRow, footer bool) []string {
	pageKey, catKey := "structure_warn_menu_page", "structure_warn_menu_category"
	if footer {
		pageKey, catKey = "structure_warn_footer_page", "structure_warn_footer_category"
	}
	var out []string
	add := func(r structureRow) {
		if r.Missing == "" {
			return
		}
		label := r.Label
		if label == "" {
			label = strconv.Itoa(r.Number)
			if r.Child > 0 {
				label = fmt.Sprintf("%d-%d", r.Number, r.Child)
			}
		}
		key := pageKey
		if r.Type == MenuItemCategory {
			key = catKey
		}
		out = append(out, i18n.Translate(lang, key, label, r.Missing))
	}
	for _, r := range rows {
		add(r)
		for _, cr := range r.Rows {
			add(cr)
		}
	}
	return out
}

// renderStructure はサイト構成の画面を描画する。errMsg が空でなければエラーのトーストとして出す。
// opened はフォームの opened（openedValues）。
func (s *Server) renderStructure(c echo.Context, code int, st SiteStructure, opened string, unsaved bool, errMsg string) error {
	ctx := c.Request().Context()
	lang := string(language(c))
	remote := s.remoteSettingsData(c, s.loadRemoteConfig())
	gallery := FrontSection{Type: FrontSectionGallery, Limit: 6, Layout: galleryLayoutJustified}
	for _, section := range st.FrontSections {
		if section.Type == FrontSectionGallery {
			gallery = section
			break
		}
	}
	d := structureSettingsData{
		FrontSectionTypes: []FrontSectionType{FrontSectionHero, FrontSectionCards, FrontSectionGallery, FrontSectionArticleList},
		Multilingual:      s.isMultilingualEnabled(),
		Japanese:          i18n.Translator{Lang: "ja"},
		English:           i18n.Translator{Lang: "en"},
		Types:             menuItemTypes,
		Unsaved:           unsaved,
		CanAddRow:         len(st.Menu) < maxMenuItems,
		MaxMenuItems:      maxMenuItems,
		MaxMenuChildren:   maxMenuChildren,
		MaxFooterColumns:  maxFooterColumns,
		MaxFrontCards:     maxFrontCards,
		MaxFrontSections:  maxFrontSections,
		MaxLabelRunes:     maxMenuLabelRunes,
		CanPushSettings:   remote.CanPushSettings,
		Opened:            opened,
		JustSaved:         c.QueryParam("flash") == "structure_saved",
		TopGalleryTag:     gallery.Tag,
		TopGalleryLimit:   gallery.Limit,
		TopGalleryTitle:   gallery.Title,
		// 検証で戻した画面では入力したままの値を出す（知らない並べ方は既定の行揃えを選んだ表示にする）。
		TopGalleryLayout:         normalizeGalleryLayout(gallery.Layout),
		TopGalleryLayouts:        galleryLayouts,
		TopGalleryLinkURL:        gallery.LinkURL,
		TopGalleryLinkLabel:      gallery.LinkLabel,
		MaxGalleryLinkLabelRunes: maxGalleryLinkLabelRunes,
	}
	if d.TopGalleryLimit == 0 {
		d.TopGalleryLimit = 6
	}
	d.TopGalleryLimitOptions = slices.Clone(topGalleryLimitOptions)
	if !slices.Contains(d.TopGalleryLimitOptions, d.TopGalleryLimit) {
		d.TopGalleryLimitOptions = append(d.TopGalleryLimitOptions, d.TopGalleryLimit)
		slices.Sort(d.TopGalleryLimitOptions)
	}
	if gallery.Tag != "" {
		where, args := mediaWhere("", gallery.Tag)
		if err := s.db.GetContext(ctx, &d.TopGalleryCount, `SELECT COUNT(*) FROM media m`+where, args...); err != nil {
			return err
		}
	}
	d.TopGalleryStatus = topGalleryStatus(lang, gallery.Tag, d.TopGalleryCount, d.TopGalleryLimit)
	if err := s.db.SelectContext(ctx, &d.Pages, `SELECT a.slug, a.title FROM articles a WHERE a.kind = 'page' AND `+
		publishedCondition+` ORDER BY a.title, a.slug`, article.StatusPublished, s.nowFor(ctx)); err != nil {
		return err
	}
	if err := s.db.SelectContext(ctx, &d.Categories, `SELECT slug, name AS title FROM categories ORDER BY id`); err != nil {
		return err
	}
	var tagValues []string
	if err := s.db.SelectContext(ctx, &tagValues, `SELECT ai_tags FROM media WHERE ai_tags <> ''`); err != nil {
		return err
	}
	seenTags := make(map[string]struct{})
	for _, value := range tagValues {
		for _, tag := range strings.Split(value, ",") {
			tag = strings.TrimSpace(tag)
			if tag == "" {
				continue
			}
			if _, exists := seenTags[tag]; exists {
				continue
			}
			seenTags[tag] = struct{}{}
			d.GalleryTags = append(d.GalleryTags, tag)
		}
	}
	slices.Sort(d.GalleryTags)
	refs, err := s.resolveStructureRefs(ctx, st, false)
	if err != nil {
		return err
	}
	editor := func(prefix, opPrefix string, footer bool, maxTop int, items []MenuItem) *structureMenuEditor {
		e := &structureMenuEditor{Translator: i18n.Translator{Lang: lang}, Prefix: prefix, OpPrefix: opPrefix, Footer: footer, CanAdd: len(items) < maxTop,
			MaxTop: maxTop, MaxChildren: maxMenuChildren, MaxLabelRunes: maxMenuLabelRunes,
			Pages: d.Pages, Categories: d.Categories, Types: menuItemTypes, Multilingual: d.Multilingual}
		e.Rows = structureRows(e, items, refs)
		d.Warnings = append(d.Warnings, structureRowWarnings(lang, e.Rows, footer)...)
		return e
	}
	d.Menu = editor("menu", "", false, maxMenuItems, st.Menu)
	d.Rows = d.Menu.Rows
	d.Footer = editor("footer", footerOpPrefix, true, maxFooterColumns, st.FooterMenu)
	d.FrontPage = structureSelect{Value: st.FrontPage}
	if _, ok := refs.Pages[st.FrontPage]; !ok && st.FrontPage != "" {
		d.FrontPage.Missing = st.FrontPage
		d.Warnings = append(d.Warnings, i18n.Translate(lang, "structure_warn_front_page", st.FrontPage))
	}
	if gallery.Tag != "" && d.TopGalleryCount == 0 {
		// 打ち間違い・まだ写真にタグを付けていないタグでは、トップページにギャラリーが出ない。
		d.Warnings = append(d.Warnings, i18n.Translate(lang, "structure_warn_gallery_empty", gallery.Tag))
	}
	knownCategories := make(map[string]bool, len(d.Categories))
	for _, cat := range d.Categories {
		knownCategories[cat.Slug] = true
	}
	for i, section := range st.FrontSections {
		section = clearUnusedFrontSectionFields(section)
		missingArticleTag := ""
		if section.ArticleTag != "" && !knownCategories[section.ArticleTag] {
			missingArticleTag = section.ArticleTag
		}
		effectiveLayout := ""
		if section.Type == FrontSectionGallery {
			effectiveLayout = normalizeGalleryLayout(section.Layout)
		}
		d.Sections = append(d.Sections, frontSectionForm{
			FrontSection:      section,
			Index:             i,
			Number:            i + 1,
			First:             i == 0,
			Last:              i == len(st.FrontSections)-1,
			PagesText:         strings.Join(section.Pages, ", "),
			EffectiveLayout:   effectiveLayout,
			MissingArticleTag: missingArticleTag,
		})
		for _, slug := range section.Pages {
			if _, ok := refs.Pages[slug]; !ok {
				d.Warnings = append(d.Warnings, i18n.Translate(lang, "structure_warn_front_card", slug))
			}
		}
	}
	title := i18n.Translate(lang, "structure_title")
	if errMsg != "" {
		return s.renderError(c, code, "settings_structure", title, errMsg, d)
	}
	return s.render(c, code, "settings_structure", title, d)
}

// topGalleryStatus はサイト構成の画面で、トップページのフォトギャラリーのタグの下に出す案内の文を返す。文は
// static の JavaScript（settings_structure.html）と同じ辞書の文で、{n}（枚数）・{m}（表示する最大の枚数）を埋める。
func topGalleryStatus(lang, tag string, count, limit int) string {
	key := "structure_gallery_count"
	switch {
	case tag == "":
		key = "structure_gallery_off"
	case count == 0:
		key = "structure_gallery_empty"
	}
	return strings.NewReplacer("{n}", strconv.Itoa(count), "{m}", strconv.Itoa(limit)).Replace(i18n.Translate(lang, key))
}

// LabelKey は管理画面に出す種類の名前の翻訳キー。
func (t MenuItemType) LabelKey() string { return fmt.Sprintf("structure_type_%s", t) }

// LabelKey は管理画面に出すセクションの種類の名前の翻訳キー。
func (t FrontSectionType) LabelKey() string { return fmt.Sprintf("structure_section_type_%s", t) }
