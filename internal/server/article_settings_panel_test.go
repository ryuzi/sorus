package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
)

// TestArticleEditSettingsPanel は、編集画面のメタ情報（種類・カテゴリ・URL の末尾・抜粋・アイキャッチ）が、タイトルの直下の
// 閉じた「記事の設定」パネルに集まり、記事のフォームの中に残ること（閉じていても送られる）、1行のサマリーに今の設定が出ること、
// 固定ページでは階層の欄がパネルの中に出ること、英語の表示では英語になることを確かめる。
func TestArticleEditSettingsPanel(t *testing.T) {
	t.Parallel()
	env := newTestEnvWith(t, Config{}, func(db *sqlx.DB) {
		seedCategory(t, db, "ニュース", "news", "")
		seedCategory(t, db, "未分類", "uncategorized", "")
	})
	ed := env.loggedIn(chief)

	body := ed.get("/admin/articles/new")
	expectStatus(t, body, http.StatusOK)
	page := body.Body

	panelTag := tagWithID(t, page, "article-settings-panel")
	if !strings.HasPrefix(panelTag, "<details") || strings.Contains(panelTag, " open") {
		t.Errorf("settings panel should be a closed <details>, got %s", panelTag)
	}
	// タイトル → 設定パネル → AI ツールバー・本文 の順。入力欄は閉じたパネルの中、記事のフォームの中にある。
	order := []string{`id="title"`, `id="article-settings-panel"`, `id="article-settings-summary"`, `id="kind"`, `id="category_id"`,
		`id="slug"`, `id="excerpt"`, `id="featured_image_url"`, `id="editor-tabs"`, `id="content_markdown"`}
	prev := -1
	for _, id := range order {
		at := strings.Index(page, id)
		if at < 0 || at < prev {
			t.Fatalf("%s should appear after the previous item (at %d, previous %d)", id, at, prev)
		}
		prev = at
	}
	formStart := strings.Index(page, `id="article-form"`)
	formEnd := formStart + strings.Index(page[formStart:], `</form>`)
	for _, id := range []string{"article-settings-panel", "title", "kind", "category_id", "slug", "excerpt", "featured_image_url"} {
		if at := strings.Index(page, `id="`+id+`"`); at < formStart || at > formEnd {
			t.Errorf("%s should be inside #article-form", id)
		}
	}
	panelStart := strings.Index(page, `id="article-settings-panel"`)
	panelEnd := panelStart + strings.Index(page[panelStart:], `</details>`)
	panel := page[panelStart:panelEnd]
	for _, want := range []string{`id="category-manage-link"`, `id="slug-preview"`, `id="featured-image-field"`, `基本設定`, `紹介・見た目`, `記事の設定`,
		`id="article-settings-summary"`, `data-label-image-none="アイキャッチなし"`, `data-label-image-set="アイキャッチあり"`} {
		if !strings.Contains(panel, want) {
			t.Errorf("settings panel is missing %s", want)
		}
	}
	// 記事では階層の欄は出さない。入力が disabled になっていない。
	expectNotContains(t, page, `id="page-hierarchy-field"`)
	for _, id := range []string{"kind", "category_id", "slug", "excerpt"} {
		if disabledAttr.MatchString(tagWithID(t, page, id)) {
			t.Errorf("%s should not be disabled", id)
		}
	}
	// 要約の中身（記事・カテゴリ・URL・アイキャッチなし）。
	summary := page[strings.Index(page, `id="article-settings-summary"`):]
	summary = summary[:strings.Index(summary, `</summary>`)]
	expectContains(t, summary, `data-summary="kind"`, `>記事</span>`, `アイキャッチなし</span>`, `/articles/`)

	// 保存状態の行は、空のあいだ場所を取らない。
	expectContains(t, tagWithID(t, page, "offline-save-status"), "empty:hidden")

	// 固定ページでは階層（親ページ・並び順）が、パネルの基本設定に入る。
	newPage := ed.get("/admin/articles/new?kind=page")
	expectStatus(t, newPage, http.StatusOK)
	ps := strings.Index(newPage.Body, `id="article-settings-panel"`)
	pe := ps + strings.Index(newPage.Body[ps:], `</details>`)
	pp := newPage.Body[ps:pe]
	expectContains(t, pp, `id="page-hierarchy-field"`, `id="parent_id"`, `id="sort_order"`)
	if strings.Index(pp, `id="page-hierarchy-field"`) > strings.Index(pp, `紹介・見た目`) {
		t.Error("the page hierarchy belongs to the basic settings group")
	}
	expectContains(t, newPage.Body, `data-label-kind-page="ページ"`)

	// 英語の表示。
	ed.useEnglish()
	en := ed.get("/admin/articles/new").Body
	expectContains(t, en, `Article settings`, `Basics`, `Intro and look`, `data-label-image-none="No featured image"`, `data-label-excerpt-set="Excerpt added"`)
	expectNotContains(t, en[strings.Index(en, `id="article-settings-panel"`):strings.Index(en, `id="editor-tabs"`)], `記事の設定`, `基本設定`, `アイキャッチ`)
}
