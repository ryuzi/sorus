package server

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

func TestStructureUXSectionsAndSaveBar(t *testing.T) {
	t.Parallel()
	adm := newTestEnv(t).loggedIn(admin)
	res := adm.get("/admin/settings/structure")
	expectStatus(t, res, http.StatusOK)
	doc, err := html.Parse(strings.NewReader(res.Body))
	if err != nil {
		t.Fatal(err)
	}
	find := func(root *html.Node, id string) *html.Node {
		t.Helper()
		for node := range root.Descendants() {
			for _, attr := range node.Attr {
				if attr.Key == "id" && attr.Val == id {
					return node
				}
			}
		}
		t.Fatalf("missing #%s", id)
		return nil
	}
	form := find(doc, "structure-form")
	jumps := find(doc, "structure-jumps")
	expectNotContains(t, res.Body, `id="structure-tabs"`, `role="tablist"`, `role="tabpanel"`)
	for _, panel := range []string{"menu", "footer", "front"} {
		link := find(jumps, "structure-jump-"+panel)
		container := find(form, "structure-panel-"+panel)
		fieldset := find(container, "structure-"+panel)
		if fieldset.Data != "fieldset" || structureUXHasAttr(container, "hidden") || structureUXHasAttr(fieldset, "hidden") {
			t.Errorf("%s must be a visible fieldset before JavaScript runs", panel)
		}
		if link.Data != "a" || !structureUXHasAttr(link, "href", "#structure-panel-"+panel) {
			t.Errorf("%s link must jump directly to its section", panel)
		}
	}
	bar := find(form, "structure-save-bar")
	var classes []string
	for _, attr := range bar.Attr {
		if attr.Key == "class" {
			classes = strings.Fields(attr.Val)
		}
	}
	if !slices.Contains(classes, "sticky") || !slices.Contains(classes, "bottom-0") {
		t.Error("the save bar must stick to the bottom of the viewport")
	}
	if save := find(bar, "structure-save"); !structureUXHasAttr(save, "value", "save") {
		t.Error("the save button must submit op=save")
	}
	if !structureUXHasAttr(find(bar, "structure-unsaved-save"), "hidden") {
		t.Error("the unsaved notice must start hidden on a clean form")
	}
	// 保存・未保存の表示は static/js/settings_structure.js が行い、画面はそれを読み込む。
	expectContains(t, res.Body, "/static/js/settings_structure.js")
	script := adm.get("/static/js/settings_structure.js").Body
	expectNotContains(t, script, "sessionStorage", "selectTab", "tabpanel")
	expectContains(t, script, "new FormData(form)", "form.getAttribute('action')", "new DOMParser()",
		"window.sorusConfirm", "window.sorusSetDirty(form, dirty)", "scrollIntoView({ block: 'nearest' })")
	if !structureUXHasAttr(form, "data-dirty-guard") {
		t.Error("the structure form must join the shared unsaved-changes guard (data-dirty-guard)")
	}
}

func structureUXHasAttr(node *html.Node, key string, value ...string) bool {
	for _, attr := range node.Attr {
		if attr.Key == key && (len(value) == 0 || attr.Val == value[0]) {
			return true
		}
	}
	return false
}

func TestStructureUXMultipartOperationKeepsAllPanels(t *testing.T) {
	t.Parallel()
	env := newPagesEnv(t, Config{})
	adm := env.loggedIn(admin)
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for key, value := range map[string]string{
		CSRFFormField:   adm.csrfToken(),
		"op":            "footer-add",
		"menu_type":     "page",
		"menu_page":     "missing-page",
		"menu_label":    "Menu draft",
		"front_page":    "research",
		"section_type":  "article_list",
		"section_title": "Front draft",
	} {
		if err := form.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, env.srv.URL+"/admin/settings/structure", &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	res := adm.do(req)
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `id="structure-form"`, `id="structure-warnings"`, `id="structure-unsaved"`,
		`id="footer-type-0"`, `value="Menu draft"`, `value="research" selected`, `value="Front draft"`)
	res = adm.get("/admin/settings/structure")
	expectNotContainsAny(t, "persisted structure", res.Body, `id="structure-unsaved"`, `value="Menu draft"`, `value="Front draft"`)
}
