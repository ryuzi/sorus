package static

import (
	"strings"
	"testing"
)

// TestDesignPreviewScripts は「公開デザインで確認」（docs/specs/live-theme-preview.md §3.7）のクライアントの処理を確かめる。
// admin.js は [data-design-preview] の処理1つで、記事フォームを送らず（保存用の submit の処理を動かさない）隠しフォームへ写して
// form.submit() で送り、デスクトップ版は /admin/design-preview/open が 204 でなければ同じ送信に切り替える。古い
// a[data-desktop-preview] の処理は無い。public.js は帯の「閉じる」でタブを閉じる。
func TestDesignPreviewScripts(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	admin := read("js/admin.js")
	for _, want := range []string{
		`closest('[data-design-preview]')`,
		`source.id !== 'article-form'`,
		`title.reportValidity();`,
		`new FormData(source)`,
		`form.submit();`,
		`fetch('/admin/design-preview/open', {`,
		`if (r.status !== 204) throw new Error('design-preview-open');`,
		`submitDesignPreview(form, values);`,
	} {
		if !strings.Contains(admin, want) {
			t.Errorf("admin.js is missing %s", want)
		}
	}
	for _, bad := range []string{`data-desktop-preview`, `/preview-open`} {
		if strings.Contains(admin, bad) {
			t.Errorf("admin.js should not contain %s", bad)
		}
	}
	// 記事フォームを送る（submit イベントを起こす）方法は使わない。
	block := admin[strings.Index(admin, `var DESIGN_PREVIEW_FIELDS`):]
	block = block[:strings.Index(block, `submitDesignPreview(form, values);
    });
  });`)]
	for _, bad := range []string{`requestSubmit`, `dispatchEvent`, `source.submit`, `formaction`, `formtarget`} {
		if strings.Contains(block, bad) {
			t.Errorf("design preview handler should not use %s", bad)
		}
	}
	// 送る欄は記事フォームの欄（保存と同じ readArticleForm で読む欄）だけ。action（保存・公開）や _csrf 以外の操作の欄は写さない。
	fields := admin[strings.Index(admin, `var DESIGN_PREVIEW_FIELDS`):]
	fields = fields[:strings.Index(fields, `];`)]
	for _, bad := range []string{`'action'`, `'publish_at'`, `'status'`} {
		if strings.Contains(fields, bad) {
			t.Errorf("DESIGN_PREVIEW_FIELDS should not include %s", bad)
		}
	}

	media := read("js/media.js")
	if !strings.Contains(media, `title.setAttribute('data-design-preview', a.id);`) || strings.Contains(media, `data-desktop-preview`) {
		t.Error("media.js should use data-design-preview for unpublished articles")
	}

	public := read("js/public.js")
	if !strings.Contains(public, `closest("[data-preview-close]")`) || !strings.Contains(public, `window.close();`) {
		t.Error("public.js should close the preview tab from the band's close button")
	}
}

func TestThemePreviewScripts(t *testing.T) {
	b, err := FS.ReadFile("js/admin.js")
	if err != nil {
		t.Fatal(err)
	}
	_, handler, found := strings.Cut(string(b), "e.target.closest('[data-theme-preview]')")
	if !found {
		t.Fatal("admin.js has no delegated theme preview handler")
	}
	handler, _, _ = strings.Cut(handler, "    var link = externalLink(e);")
	for _, want := range []string{
		`if (!a || !document.body.dataset.openExternal) return;`,
		`e.preventDefault();`,
		`new URLSearchParams({ theme: a.dataset.themePreview })`,
		`fetch('/admin/settings/theme/preview/open', {`,
		`method: 'POST', credentials: 'same-origin'`,
		`'X-CSRF-Token': csrfToken()`,
		`if (r.status !== 204) throw new Error('theme-preview-open');`,
		`}).catch(function () {
      window.open(a.href, '_blank', 'noopener');`,
	} {
		if !strings.Contains(handler, want) {
			t.Errorf("theme preview handler is missing %s", want)
		}
	}

	b, err = FS.ReadFile("js/public.js")
	if err != nil {
		t.Fatal(err)
	}
	_, handler, found = strings.Cut(string(b), `var page = e.target.closest(".theme-preview-pages a");`)
	if !found {
		t.Fatal("public.js has no theme preview page switch handler")
	}
	handler, _, _ = strings.Cut(handler, "  });")
	for _, want := range []string{`e.preventDefault();`, `window.location.replace(page.href);`} {
		if !strings.Contains(handler, want) {
			t.Errorf("theme preview page switch handler is missing %s", want)
		}
	}
}
