package templates

import (
	"strings"
	"testing"
)

// TestArticleSettingsPanelMarkup は、記事編集画面のメタ情報（種類・カテゴリ・URL の末尾・ページの階層・抜粋・アイキャッチ）が、
// タイトルの直下の閉じた <details id="article-settings-panel"> に集まり、すべて記事のフォームの中に残ることを確かめる。
// タイトルは独立した入力欄で、保存状態の行は空のとき場所を取らない。
func TestArticleSettingsPanelMarkup(t *testing.T) {
	data, err := FS.ReadFile("admin/article_edit.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(data)

	open := strings.Index(page, `<details id="article-settings-panel"`)
	if open < 0 || strings.Count(page, `id="article-settings-panel"`) != 1 {
		t.Fatal(`article_edit.html should have exactly one <details id="article-settings-panel">`)
	}
	tag := page[open : open+strings.Index(page[open:], ">")+1]
	if strings.Contains(tag, "open") {
		t.Errorf("the settings panel should start closed, got %s", tag)
	}
	end := open + strings.Index(page[open:], `</details>`)
	panel := page[open:end]

	// タイトルが先、要約のバー（summary）が次、入力欄は <details> の中。
	title := strings.Index(page, `<input id="title" name="title"`)
	if title < 0 || title > open {
		t.Error("the title input should sit right above the settings panel, outside it")
	}
	if strings.Contains(panel, `id="title"`) {
		t.Error("the title must not be inside the collapsed settings panel")
	}
	banner := strings.Index(page, `id="source-article-banner"`)
	if banner < 0 || banner > title {
		t.Error("source-article-banner should come before the title")
	}
	label := strings.Index(page, `<label for="title" class="`)
	if label < 0 || label > title || strings.Contains(page[label:title], "sr-only") {
		t.Error("the title keeps a visible label")
	}

	summary := panel[:strings.Index(panel, `</summary>`)]
	for _, want := range []string{`<summary id="article-settings-bar"`, `{{$.T "article_settings_title"}}`, `id="article-settings-summary"`,
		`data-label-kind-post=`, `data-label-kind-page=`, `data-label-image-set=`, `data-label-image-none=`, `data-label-excerpt-set=`,
		`data-summary="kind"`, `data-summary="category"`, `data-summary-slug-value`, `data-summary="image"`, `data-summary="excerpt"`,
		`settings-chevron`} {
		if !strings.Contains(summary, want) {
			t.Errorf("settings summary bar is missing %s", want)
		}
	}

	// 内側の入力欄・要素はすべてパネルの中にあり、2つのグループ（基本設定・紹介・見た目）に分かれる。
	body := panel[len(summary):]
	for _, id := range []string{`id="kind"`, `id="category-field"`, `id="category_id"`, `id="category-manage-link"`, `id="slug"`,
		`id="slug-preview"`, `id="page-hierarchy-field"`, `id="parent_id"`, `id="sort_order"`, `id="excerpt"`,
		`id="featured-image-field"`, `id="featured_image_url"`} {
		if !strings.Contains(body, id) {
			t.Errorf("the settings panel should contain %s", id)
		}
	}
	for _, want := range []string{`md:grid-cols-2`, `article_settings_group_basic`, `article_settings_group_appearance`} {
		if !strings.Contains(body, want) {
			t.Errorf("the settings panel body is missing %s", want)
		}
	}
	if strings.Index(body, `article_settings_group_basic`) > strings.Index(body, `id="kind"`) ||
		strings.Index(body, `id="slug"`) > strings.Index(body, `article_settings_group_appearance`) ||
		strings.Index(body, `article_settings_group_appearance`) > strings.Index(body, `id="excerpt"`) {
		t.Error("kind, category, URL end and page hierarchy belong to the basic group; excerpt and featured image to the appearance group")
	}
	if strings.Contains(panel, "<fieldset disabled") || strings.Contains(panel, "<fieldset class=\"min-w-0 space-y-3\" disabled") {
		t.Error("fieldsets in the settings panel must not be disabled")
	}

	// パネルは記事のフォームの中（フォームの外に出すと送られない）。
	formStart := strings.Index(page, `<form id="article-form"`)
	formEnd := formStart + strings.Index(page[formStart:], `</form>`)
	if open < formStart || end > formEnd {
		t.Error("the settings panel should be inside #article-form")
	}

	// 空の保存状態の行は高さも余白も取らない。
	status := page[strings.Index(page, `<span id="offline-save-status"`):]
	status = status[:strings.Index(status, `</span>`)+len(`</span>`)]
	if !strings.Contains(status, "empty:hidden") || !strings.HasSuffix(status, `></span>`) {
		t.Errorf("offline-save-status should hide itself while empty, got %s", status)
	}
	if strings.Contains(page, `<div class="mb-4 flex justify-end"><span id="offline-save-status"`) {
		t.Error("offline-save-status should not sit in a wrapper that keeps its margin when empty")
	}
}
