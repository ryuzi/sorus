package templates

import (
	"strings"
	"testing"
)

// TestArticlePreviewBand は、公開レイアウトに「公開デザインで確認」の帯（docs/specs/live-theme-preview.md §3.5）が
// プレビューのときだけ（.ArticlePreview）出て、1行の文言と「閉じる」ボタンだけを持ち、テーマ本体の header より前に置かれる
// ことを確かめる。帯の見た目はテーマのプレビューと同じ theme_preview.css を、プレビューのときだけ読み込む。
func TestArticlePreviewBand(t *testing.T) {
	data, err := FS.ReadFile("public/layout.html")
	if err != nil {
		t.Fatal(err)
	}
	layout := string(data)
	if !strings.Contains(layout, `{{if or .Preview .ArticlePreview}}<link rel="stylesheet" href="{{asset "css/theme_preview.css"}}">{{end}}`) {
		t.Error("theme_preview.css should be loaded for the article preview band too")
	}
	start := strings.Index(layout, `{{with .ArticlePreview}}`)
	if start < 0 {
		t.Fatal("layout.html has no {{with .ArticlePreview}} band")
	}
	band := layout[start:]
	band = band[:strings.Index(band, `{{end}}`)]
	for _, want := range []string{
		`class="theme-preview-bar article-preview-bar" role="region" aria-label="{{.T "article_preview_bar"}}"`,
		`<p class="theme-preview-title">{{.T "article_preview_notice"}}</p>`,
		`<button type="button" data-preview-close>{{.T "close"}}</button>`,
	} {
		if !strings.Contains(band, want) {
			t.Errorf("article preview band is missing %s", want)
		}
	}
	for _, bad := range []string{`<a `, `<form`, `<script`, ` on`} {
		if strings.Contains(band, bad) {
			t.Errorf("article preview band should hold only the notice and the close button, found %q", bad)
		}
	}
	if strings.Index(layout, `{{with .ArticlePreview}}`) > strings.Index(layout, `<header class="site-header`) {
		t.Error("article preview band should come before the theme header")
	}
}

// TestDesignPreviewButtonMarkup は、編集画面の「公開デザインで確認 ↗」が状態で分岐しないボタン（data-design-preview）で、
// 記事フォームの外に送信用の隠しフォームがあり、古いリンク・案内・ツールチップの分岐が残っていないことを確かめる。
func TestDesignPreviewButtonMarkup(t *testing.T) {
	data, err := FS.ReadFile("admin/article_edit.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(data)
	for _, want := range []string{
		`<button type="button" id="translation-public-design-link" data-design-preview="{{$previewID}}"`,
		`<button type="button" id="public-design-link" data-design-preview="{{$previewID}}"`,
		`<form id="design-preview-form" method="post" action="/admin/design-preview" target="_blank" rel="noopener" hidden>`,
	} {
		if strings.Count(page, want) != 1 {
			t.Errorf("article_edit.html should contain %s exactly once", want)
		}
	}
	for _, bad := range []string{`$canDesign`, `$designURL`, `$previewOpen`, `data-desktop-preview`, `public-design-hint`,
		`article_edit_save_a_draft_to_check_it`, `article_edit_open_it_with_the_site_theme`, `/preview-open`} {
		if strings.Contains(page, bad) {
			t.Errorf("article_edit.html still contains %s", bad)
		}
	}
	// 送信用のフォームは記事フォームの外（記事フォームの </form> の後）。
	articleEnd := strings.Index(page, `id="article-form"`)
	articleEnd += strings.Index(page[articleEnd:], `</form>`)
	if strings.Index(page, `id="design-preview-form"`) < articleEnd {
		t.Error("design-preview-form should be outside the article form")
	}
}
