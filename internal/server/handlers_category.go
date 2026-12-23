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
	ID            int64  `db:"id"`
	Name          string `db:"name"`
	Slug          string `db:"slug"`
	Description   string `db:"description"`
	NameEn        string `db:"name_en"`
	DescriptionEn string `db:"description_en"`
}

// categoryForm はカテゴリの入力。NameEn・DescriptionEn は英語ページに出す値で、空なら日本語の値を出す（localized）。
type categoryForm struct {
	Name, Slug, Description, NameEn, DescriptionEn string
}

// categoryFormValues は要求の入力を前後の空白を除いて読む。
func categoryFormValues(c echo.Context) categoryForm {
	return categoryForm{
		Name: strings.TrimSpace(c.FormValue("name")), Slug: strings.TrimSpace(c.FormValue("slug")),
		Description: strings.TrimSpace(c.FormValue("description")),
		NameEn:      strings.TrimSpace(c.FormValue("name_en")), DescriptionEn: strings.TrimSpace(c.FormValue("description_en")),
	}
}

type categorySettingsData struct {
	Categories   []managedCategory
	Form         categoryForm
	Errors       []string
	DefaultError bool
}

type categoryEditData struct {
	Category managedCategory
	Form     categoryForm
	Errors   []string
}

func (s *Server) registerCategoryRoutes(authed *echo.Group, editorOrAdmin echo.MiddlewareFunc) {
	authed.GET("/settings/categories", s.handleCategories, editorOrAdmin)
	authed.POST("/settings/categories", s.handleCategoryCreate, editorOrAdmin)
	authed.GET("/settings/categories/:id/edit", s.handleCategoryEdit, editorOrAdmin)
	authed.POST("/settings/categories/:id/edit", s.handleCategorySave, editorOrAdmin)
	authed.POST("/settings/categories/:id/delete", s.handleCategoryDelete, editorOrAdmin)
}

func (s *Server) handleCategories(c echo.Context) error {
	var categories []managedCategory
	if err := s.db.Select(&categories, `SELECT id, name, slug, description, name_en, description_en FROM categories ORDER BY id`); err != nil {
		return err
	}
	return s.render(c, http.StatusOK, "settings_categories", i18n.Translate(string(language(c)), "categories"), categorySettingsData{
		Categories: categories, DefaultError: c.QueryParam("error") == "category_default",
	})
}

func (s *Server) handleCategoryCreate(c echo.Context) error {
	form := categoryFormValues(c)
	_, reflected, errs, conflict, err := s.createCategory(c.Request().Context(), form)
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
	return c.Redirect(http.StatusSeeOther, categorySettingsPath+"?flash="+categoryReflectFlash("category_created", reflected))
}

// categoryOnPublicSite は、id・slug のカテゴリが公開サイトに出ているかを返す。公開記事がある（言語を問わない）か、
// サイト構成（メニュー・フッター・トップのボタン）がリンクするカテゴリは出ている。追加・保存・削除は、変更の前後の
// どちらかで出ていれば、サイトへ反映する。
func (s *Server) categoryOnPublicSite(ctx context.Context, id int64, slug string) (bool, error) {
	var published bool
	if err := s.db.GetContext(ctx, &published, `SELECT EXISTS (SELECT 1 FROM articles a WHERE a.category_id = ? AND `+publishedCondition+`)`,
		id, article.StatusPublished, s.now()); err != nil || published {
		return published, err
	}
	slugs, err := s.structureCategorySlugs(ctx, s.loadSiteStructure(ctx))
	return slices.Contains(slugs, slug), err
}

// createCategory は form（前後の空白を除いたもの）のカテゴリを、管理画面のカテゴリ設定と同じ検査を通して追加し、ID を返す。
// サイト構成がすでにリンクしているスラッグならサイトへ反映し、その結果（reflectAfterPublish）を reflected に返す。
// 入力の誤りは i18n のキー（category_err_*）で errs に返し、名前・スラッグがすでに使われているときは conflict も true にする。
// 管理画面と MCP の cms_create_category（mcp_bridge.go）が使う。
func (s *Server) createCategory(ctx context.Context, form categoryForm) (id int64, reflected string, errs []string, conflict bool, err error) {
	if errs := validateCategoryForm(form); len(errs) > 0 {
		return 0, "", errs, false, nil
	}
	if err := s.ensureCategoryValuesAvailable(form, 0); err != nil {
		switch {
		case errors.Is(err, errCategoryNameTaken):
			return 0, "", []string{"category_err_name_taken"}, true, nil
		case errors.Is(err, errCategorySlugTaken):
			return 0, "", []string{"category_err_slug_taken"}, true, nil
		}
		return 0, "", nil, false, err
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO categories (name, slug, description, name_en, description_en) VALUES (?, ?, ?, ?, ?)`,
		form.Name, form.Slug, form.Description, form.NameEn, form.DescriptionEn)
	if err != nil {
		return 0, "", nil, false, err
	}
	if id, err = res.LastInsertId(); err != nil {
		return 0, "", nil, false, err
	}
	onSite, err := s.categoryOnPublicSite(ctx, id, form.Slug)
	if onSite {
		reflected = s.reflectAfterPublish()
	}
	return id, reflected, nil, false, err
}

func (s *Server) handleCategoryEdit(c echo.Context) error {
	cat, err := s.categoryByID(c)
	if err != nil {
		return err
	}
	form := categoryForm{Name: cat.Name, Slug: cat.Slug, Description: cat.Description, NameEn: cat.NameEn, DescriptionEn: cat.DescriptionEn}
	return s.render(c, http.StatusOK, "settings_category_edit", i18n.Translate(string(language(c)), "category_edit"), categoryEditData{Category: cat, Form: form})
}

func (s *Server) handleCategorySave(c echo.Context) error {
	cat, err := s.categoryByID(c)
	if err != nil {
		return err
	}
	form := categoryFormValues(c)
	// 多言語対応が OFF の画面では英語の欄を出さない。欄が送られてこなければ保存済みの値を残す。
	if !formHas(c, "name_en") {
		form.NameEn = cat.NameEn
	}
	if !formHas(c, "description_en") {
		form.DescriptionEn = cat.DescriptionEn
	}
	errs := validateCategoryForm(form)
	if len(errs) > 0 {
		return s.render(c, http.StatusBadRequest, "settings_category_edit", i18n.Translate(string(language(c)), "category_edit"), categoryEditData{Category: cat, Form: form, Errors: categoryErrors(c, errs)})
	}
	if err := s.ensureCategoryValuesAvailable(form, cat.ID); err != nil {
		if errors.Is(err, errCategoryNameTaken) || errors.Is(err, errCategorySlugTaken) {
			key := "category_err_name_taken"
			if errors.Is(err, errCategorySlugTaken) {
				key = "category_err_slug_taken"
			}
			return s.render(c, http.StatusConflict, "settings_category_edit", i18n.Translate(string(language(c)), "category_edit"), categoryEditData{Category: cat, Form: form, Errors: categoryErrors(c, []string{key})})
		}
		return err
	}
	wasOnSite, err := s.categoryOnPublicSite(c.Request().Context(), cat.ID, cat.Slug)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(c.Request().Context(), `UPDATE categories SET name = ?, slug = ?, description = ?, name_en = ?, description_en = ? WHERE id = ?`,
		form.Name, form.Slug, form.Description, form.NameEn, form.DescriptionEn, cat.ID); err != nil {
		return err
	}
	// スラッグを変えた先がサイト構成のリンク先なら、変更の後だけ出ている。
	onSite, err := s.categoryOnPublicSite(c.Request().Context(), cat.ID, form.Slug)
	if err != nil {
		return err
	}
	flash := "category_saved"
	if wasOnSite || onSite {
		flash = categoryReflectFlash(flash, s.reflectAfterPublish())
	}
	return c.Redirect(http.StatusSeeOther, categorySettingsPath+"?flash="+flash)
}

func (s *Server) handleCategoryDelete(c echo.Context) error {
	cat, err := s.categoryByID(c)
	if err != nil {
		return err
	}
	if isUncategorized(cat) {
		return c.Redirect(http.StatusSeeOther, categorySettingsPath+"?error=category_default")
	}
	// 削除の後は出ないため、前の状態だけで決める。
	wasOnSite, err := s.categoryOnPublicSite(c.Request().Context(), cat.ID, cat.Slug)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTxx(c.Request().Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var fallbackID int64
	if err := tx.GetContext(c.Request().Context(), &fallbackID, `SELECT id FROM categories WHERE id = 1 OR slug = 'uncategorized' ORDER BY slug = 'uncategorized' DESC, id LIMIT 1`); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return echo.NewHTTPError(http.StatusConflict, "default category is missing")
		}
		return err
	}
	if fallbackID == cat.ID {
		return c.Redirect(http.StatusSeeOther, categorySettingsPath+"?error=category_default")
	}
	// 記事の版を進め、削除の前に開いた編集画面からの保存（SaveIfUnchanged）を古い保存として断る。更新日時は変えない
	// （ゴミ箱の保存期限の起点のため。カテゴリの名前を変えたときも記事の更新日時は変わらない）。
	if _, err := tx.ExecContext(c.Request().Context(), `UPDATE articles SET category_id = ?, version = version + 1 WHERE category_id = ?`, fallbackID, cat.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(c.Request().Context(), `DELETE FROM categories WHERE id = ?`, cat.ID); err != nil {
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

func (s *Server) categoryByID(c echo.Context) (managedCategory, error) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		return managedCategory{}, echo.NewHTTPError(http.StatusNotFound)
	}
	var cat managedCategory
	if err := s.db.GetContext(c.Request().Context(), &cat, `SELECT id, name, slug, description, name_en, description_en FROM categories WHERE id = ?`, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return managedCategory{}, echo.NewHTTPError(http.StatusNotFound)
		}
		return managedCategory{}, err
	}
	return cat, nil
}

func isUncategorized(cat managedCategory) bool { return cat.ID == 1 || cat.Slug == "uncategorized" }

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
