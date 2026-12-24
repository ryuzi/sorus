package server

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/i18n"
)

const (
	categorySettingsPath = "/admin/settings/categories"
	maxCategoryNameRunes = 100
	maxCategoryDescRunes = 1000
)

func init() {
	if !slices.Contains(pageNames, "settings_categories") {
		pageNames = append(pageNames, "settings_categories")
	}
	if !slices.Contains(pageNames, "settings_category_edit") {
		pageNames = append(pageNames, "settings_category_edit")
	}
	// 通知の文言は辞書（internal/i18n）の同じ名前のキーから表示言語で引く（registerFlash）。公開サイトに出ているカテゴリ
	// （categoryOnPublicSite）の追加・保存・削除は、サイトへの反映の結果（categoryReflectFlash）を付けた通知にする。
	registerFlash(categoryFlashKeys...)
}

// categoryFlashKeys はカテゴリの設定が出す通知のキー。
var categoryFlashKeys = []string{
	"category_created", "category_created_reflecting", "category_created_manual", "category_created_no_target",
	"category_saved", "category_saved_reflecting", "category_saved_manual", "category_saved_no_target",
	"category_deleted", "category_deleted_reflecting", "category_deleted_manual", "category_deleted_no_target",
}

type managedCategory struct {
	ID int64 `db:"id"`
	SyncCategory
}

// categoryForm はカテゴリの入力。
type categoryForm = SyncCategory

// categoryFormValues は要求の入力を、保存する形にして読む。
func categoryFormValues(c echo.Context) categoryForm {
	var form categoryForm
	for _, f := range categoryFields {
		*f.value(&form) = c.FormValue(f.name)
	}
	return normalizeCategory(form)
}

// normalizeCategory はカテゴリの内容を、保存する・比べる形にする（前後の空白を除き、改行を LF にする。文字の設定の
// normalizeSiteSetting と同じ）。
func normalizeCategory(c SyncCategory) SyncCategory {
	for _, f := range categoryFields {
		*f.value(&c) = strings.TrimSpace(normalizeNewlines(*f.value(&c)))
	}
	return c
}

type categorySettingsData struct {
	Categories   []managedCategory
	DefaultID    int64           // 未分類（消せない）。
	Locked       map[string]bool // この PC では変えられない・消せないカテゴリ（lockedCategories）。
	Form         categoryForm
	Errors       []string
	DefaultError bool
}

type categoryEditData struct {
	Category  managedCategory
	Form      categoryForm
	Errors    []string
	Opened    string // フォームの opened（openedValues）。
	SlugFixed bool   // スラッグを変えられないか（categorySlugFixed）。
}

func (s *Server) registerCategoryRoutes(authed *echo.Group, editorOrAdmin echo.MiddlewareFunc) {
	authed.GET("/settings/categories", s.handleCategories, editorOrAdmin)
	authed.POST("/settings/categories", s.handleCategoryCreate, editorOrAdmin)
	authed.GET("/settings/categories/:id/edit", s.handleCategoryEdit, editorOrAdmin)
	authed.POST("/settings/categories/:id/edit", s.handleCategorySave, editorOrAdmin)
	authed.POST("/settings/categories/:id/delete", s.handleCategoryDelete, editorOrAdmin)
}

func (s *Server) handleCategories(c echo.Context) error {
	s.refreshSiteSettings(c.Request().Context())
	categories, err := loadCategories(c.Request().Context(), s.db)
	if err != nil {
		return err
	}
	locked, err := s.lockedCategories(c.Request().Context())
	if err != nil {
		return err
	}
	defaultID, err := s.defaultCategoryID()
	if err != nil {
		return err
	}
	return s.render(c, http.StatusOK, "settings_categories", i18n.Translate(string(language(c)), "categories"), categorySettingsData{
		Categories: categories, DefaultID: defaultID, Locked: locked, DefaultError: c.QueryParam("error") == "category_default",
	})
}

func (s *Server) handleCategoryCreate(c echo.Context) error {
	form := categoryFormValues(c)
	id, errs, conflict, err := s.createCategory(c.Request().Context(), form)
	if err != nil {
		return err
	}
	if len(errs) > 0 {
		status := http.StatusBadRequest
		if conflict {
			status = http.StatusConflict
		}
		return s.render(c, status, "settings_categories", i18n.Translate(string(language(c)), "categories"), categorySettingsData{Form: form, Errors: categoryErrors(c, errs)})
	}
	// サイト構成がすでにリンクしているスラッグなら、作った時点で公開サイトに出るため反映する。反映はこの画面の操作だけで行う
	// （MCP の作成は createCategory までで、サイトへの反映は管理者が許可したときだけ）。
	onSite, err := s.categoryOnPublicSite(c.Request().Context(), id, form.Slug)
	if err != nil {
		return err
	}
	flash := "category_created"
	if onSite {
		flash = categoryReflectFlash(flash, s.reflectAfterPublish())
	}
	return c.Redirect(http.StatusSeeOther, categorySettingsPath+"?flash="+flash)
}

// categoryOnPublicSite は、id・slug のカテゴリが公開サイトに出ているかを返す。公開記事がある（言語を問わない）か、
// サイト構成（メニュー・フッター・トップのボタンと記事一覧）が指すカテゴリは出ている。追加・保存・削除は、変更の前後の
// どちらかで出ていれば、サイトへ反映する。
func (s *Server) categoryOnPublicSite(ctx context.Context, id int64, slug string) (bool, error) {
	var published bool
	if err := s.db.GetContext(ctx, &published, `SELECT EXISTS (SELECT 1 FROM articles a WHERE a.category_id = ? AND `+publishedCondition+`)`,
		id, article.StatusPublished, s.now()); err != nil || published {
		return published, err
	}
	st := s.loadSiteStructure(ctx)
	slugs, err := s.structureCategorySlugs(ctx, st)
	return slices.Contains(slugs, slug) || slices.ContainsFunc(st.FrontSections, func(f FrontSection) bool { return f.ArticleTag == slug }), err
}

// categorySlugFixed は、カテゴリ cat のスラッグ（URL の名前）を変えられないかを返す。公開サーバーに届いた、または公開サイトに出ている
// カテゴリの URL を変えると、外からのリンクもサイト構成のリンクも切れるため。
func (s *Server) categorySlugFixed(ctx context.Context, cat managedCategory) (bool, error) {
	var sent bool
	if err := s.db.GetContext(ctx, &sent, `SELECT EXISTS (SELECT 1 FROM remote_categories WHERE uid = ?)`, cat.UID); err != nil || sent {
		return sent, err
	}
	return s.categoryOnPublicSite(ctx, cat.ID, cat.Slug)
}

// createCategory は form（前後の空白を除いたもの）のカテゴリを、管理画面のカテゴリ設定と同じ検査を通して追加し、ID を返す。
// 入力の誤りは i18n のキー（category_err_*）で errs に返し、名前・スラッグがすでに使われているときは conflict も true にする。
// 管理画面と MCP の cms_create_category（mcp_bridge.go）が使う。
func (s *Server) createCategory(ctx context.Context, form categoryForm) (id int64, errs []string, conflict bool, err error) {
	if errs := validateCategoryForm(form); len(errs) > 0 {
		return 0, errs, false, nil
	}
	if err := s.ensureCategoryValuesAvailable(form, 0); err != nil {
		switch {
		case errors.Is(err, errCategoryNameTaken):
			return 0, []string{"category_err_name_taken"}, true, nil
		case errors.Is(err, errCategorySlugTaken):
			return 0, []string{"category_err_slug_taken"}, true, nil
		}
		return 0, nil, false, err
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO categories (name, slug, description, name_en, description_en) VALUES (?, ?, ?, ?, ?)`,
		form.Name, form.Slug, form.Description, form.NameEn, form.DescriptionEn)
	if err != nil {
		return 0, nil, false, err
	}
	id, err = res.LastInsertId()
	return id, nil, false, err
}

func (s *Server) handleCategoryEdit(c echo.Context) error {
	s.refreshSiteSettings(c.Request().Context())
	cat, err := s.editableCategory(c)
	if err != nil {
		return err
	}
	return s.renderCategoryEdit(c, http.StatusOK, categoryEditData{Category: cat, Form: cat.SyncCategory, Opened: openedValues(categoryFieldValues(normalizeCategory(cat.SyncCategory)))})
}

func (s *Server) renderCategoryEdit(c echo.Context, code int, d categoryEditData) (err error) {
	if d.SlugFixed, err = s.categorySlugFixed(c.Request().Context(), d.Category); err != nil {
		return err
	}
	return s.render(c, code, "settings_category_edit", localizedMessage(c, "category_edit"), d)
}

// categoryFieldValues はカテゴリの項目（categoryFields）ごとの値を返す。
func categoryFieldValues(c SyncCategory) map[string]string {
	values := make(map[string]string, len(categoryFields))
	for _, f := range categoryFields {
		values[f.name] = *f.value(&c)
	}
	return values
}

func (s *Server) handleCategorySave(c echo.Context) error {
	ctx := c.Request().Context()
	cat, err := s.editableCategory(c)
	if err != nil {
		return err
	}
	form := categoryFormValues(c)
	// 多言語対応が OFF の画面では英語の欄を出さない。送られてこなかった欄は変えない。
	values := categoryFieldValues(form)
	for key := range values {
		if !formHas(c, key) {
			delete(values, key)
		}
	}
	wasOnSite, err := s.categoryOnPublicSite(ctx, cat.ID, cat.Slug)
	if err != nil {
		return err
	}
	saved, errs, conflict, err := s.saveCategory(ctx, cat, c.FormValue("opened"), values)
	if err != nil {
		return err
	}
	if len(errs) > 0 {
		status := http.StatusBadRequest
		if conflict {
			status = http.StatusConflict
		}
		return s.renderCategoryEdit(c, status, categoryEditData{Category: cat, Form: form, Errors: categoryErrors(c, errs), Opened: c.FormValue("opened")})
	}
	// スラッグを変えた先がサイト構成のリンク先なら、変更の後だけ出ている。
	onSite, err := s.categoryOnPublicSite(ctx, cat.ID, saved.Slug)
	if err != nil {
		return err
	}
	flash := "category_saved"
	if wasOnSite || onSite {
		flash = categoryReflectFlash(flash, s.reflectAfterPublish())
	}
	return c.Redirect(http.StatusSeeOther, categorySettingsPath+"?flash="+flash)
}

// saveCategory は、画面のフォームの値 values（項目 → 値）のうち利用者が変えた項目だけをカテゴリ cat に保存し、保存した内容を返す
// （opened と、開いた後に公開サーバーから取り込んだ項目の扱いは saveOpenedSettings と同じ）。入力の誤りは createCategory と同じ形で返す。
func (s *Server) saveCategory(ctx context.Context, cat managedCategory, opened string, values map[string]string) (form categoryForm, errs []string, conflict bool, err error) {
	s.remoteDirtyMu.Lock() // 読んでから書くまでの間に、取り込み（alignSite）を挟まない。
	defer s.remoteDirtyMu.Unlock()
	if err := s.db.GetContext(ctx, &form, `SELECT `+categoryColumns+` FROM categories WHERE id = ?`, cat.ID); err != nil {
		return form, nil, false, err
	}
	saved := form
	edited, overtaken := editedValues(opened, values, categoryFieldValues(normalizeCategory(saved)))
	for _, f := range categoryFields {
		if value, ok := edited[f.name]; ok {
			*f.value(&form) = value
		}
	}
	if errs := validateCategoryForm(form); len(errs) > 0 {
		return form, errs, false, nil
	}
	if form.Slug != saved.Slug {
		if fixed, err := s.categorySlugFixed(ctx, managedCategory{cat.ID, saved}); err != nil || fixed {
			return form, []string{"category_slug_fixed"}, false, err
		}
	}
	if err := s.ensureCategoryValuesAvailable(form, cat.ID); err != nil {
		switch {
		case errors.Is(err, errCategoryNameTaken):
			return form, []string{"category_err_name_taken"}, true, nil
		case errors.Is(err, errCategorySlugTaken):
			return form, []string{"category_err_slug_taken"}, true, nil
		}
		return form, nil, false, err
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return form, nil, false, err
	}
	defer tx.Rollback()
	if len(overtaken) > 0 {
		// 取り込んだ内容を見ないまま変えたので、公開サーバーの内容と重なるようにして、反映するときに尋ねる。
		if _, err := tx.ExecContext(ctx, `UPDATE remote_categories SET name = '' WHERE (`+categoryColumns+`) = (SELECT `+categoryColumns+` FROM categories WHERE id = ?)`, cat.ID); err != nil {
			return form, nil, false, err
		}
	}
	if err := updateCategory(ctx, tx, cat.ID, form); err != nil {
		return form, nil, false, err
	}
	return form, nil, false, tx.Commit()
}

func (s *Server) handleCategoryDelete(c echo.Context) error {
	cat, err := s.editableCategory(c)
	if err != nil {
		return err
	}
	// 削除の後は出ないため、前の状態だけで決める。
	wasOnSite, err := s.categoryOnPublicSite(c.Request().Context(), cat.ID, cat.Slug)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	fallbackID, err := defaultCategoryID(ctx, tx)
	if err != nil {
		return err
	}
	if fallbackID == cat.ID {
		return c.Redirect(http.StatusSeeOther, categorySettingsPath+"?error=category_default")
	}
	if err := removeCategory(ctx, tx, cat.ID, fallbackID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	flash := "category_deleted"
	if wasOnSite {
		flash = categoryReflectFlash(flash, s.reflectAfterPublish())
	}
	return c.Redirect(http.StatusSeeOther, categorySettingsPath+"?flash="+flash)
}

func categoryReflectFlash(base, result string) string {
	switch result {
	case flashPublishedReflecting:
		return base + "_reflecting"
	case flashPublishedManual:
		return base + "_manual"
	case flashPublishedNoTarget:
		return base + "_no_target"
	default:
		return base
	}
}

// editableCategory は URL の ID のカテゴリを返す。この PC で変えられないカテゴリ（lockedCategories）なら断る。
func (s *Server) editableCategory(c echo.Context) (managedCategory, error) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		return managedCategory{}, echo.NewHTTPError(http.StatusNotFound)
	}
	var cat managedCategory
	if err := s.db.GetContext(c.Request().Context(), &cat, `SELECT id, `+categoryColumns+` FROM categories WHERE id = ?`, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return managedCategory{}, echo.NewHTTPError(http.StatusNotFound)
		}
		return managedCategory{}, err
	}
	locked, err := s.lockedCategories(c.Request().Context())
	if err != nil {
		return managedCategory{}, err
	}
	if locked[cat.UID] {
		return managedCategory{}, errSiteSettingsReadOnly(c)
	}
	return cat, nil
}

var (
	errCategoryNameTaken = errors.New("category name already exists")
	errCategorySlugTaken = errors.New("category slug already exists")
)

func validateCategoryForm(form categoryForm) []string {
	var errs []string
	switch {
	case form.Name == "":
		errs = append(errs, "category_err_name_required")
	case utf8.RuneCountInString(form.Name) > maxCategoryNameRunes:
		errs = append(errs, "category_err_name_long")
	}
	switch {
	case form.Slug == "":
		errs = append(errs, "category_err_slug_required")
	case validateStructureSlug(form.Slug) != nil:
		errs = append(errs, "category_err_slug_invalid")
	}
	if utf8.RuneCountInString(form.Description) > maxCategoryDescRunes {
		errs = append(errs, "category_err_desc_long")
	}
	if utf8.RuneCountInString(form.NameEn) > maxCategoryNameRunes {
		errs = append(errs, "category_err_name_en_long")
	}
	if utf8.RuneCountInString(form.DescriptionEn) > maxCategoryDescRunes {
		errs = append(errs, "category_err_desc_en_long")
	}
	return errs
}

func (s *Server) ensureCategoryValuesAvailable(form categoryForm, exceptID int64) error {
	var nameCount, slugCount int
	if err := s.db.Get(&nameCount, `SELECT COUNT(*) FROM categories WHERE name = ? AND id <> ?`, form.Name, exceptID); err != nil {
		return err
	}
	if nameCount != 0 {
		return errCategoryNameTaken
	}
	if err := s.db.Get(&slugCount, `SELECT COUNT(*) FROM categories WHERE slug = ? AND id <> ?`, form.Slug, exceptID); err != nil {
		return err
	}
	if slugCount != 0 {
		return errCategorySlugTaken
	}
	return nil
}

func categoryErrors(c echo.Context, keys []string) []string {
	lang := string(language(c))
	result := make([]string, 0, len(keys))
	for _, key := range keys {
		result = append(result, i18n.Translate(lang, key))
	}
	return result
}
