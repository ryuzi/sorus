package server

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// サイト構成がリンクするカテゴリは、記事が0件でも公開サイトにページとリンクがある。追加（リンク先のスラッグで作り直す
// 場合を含む）・改名・スラッグの変更・削除は、サイトへ反映する。
func TestCategoryChangesReflectLinkedCategory(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	out := configureFolderReflect(t, env)
	if err := env.server.saveSiteStructure(context.Background(), SiteStructure{
		Menu:       []MenuItem{{Type: MenuItemCategory, Target: "soon"}},
		FooterMenu: []MenuItem{{Type: MenuItemURL, Label: "これから", Target: "/categories/later"}},
	}); err != nil {
		t.Fatal(err)
	}
	ed := env.loggedIn(chief)
	page := func(slug string) string {
		data, err := os.ReadFile(filepath.Join(out, "categories", slug, "index.html"))
		if err != nil {
			if !os.IsNotExist(err) {
				t.Fatal(err)
			}
			return ""
		}
		return string(data)
	}
	change := func(t *testing.T, path, name, slug, flash string) {
		t.Helper()
		values := categoryValues(name, slug, "")
		if name == "" {
			values = nil // 削除は入力を送らない。
		}
		loc := expectRedirect(t, ed.postForm(path, values), categorySettingsPath)
		expectFlash(t, loc, flash)
		if got := waitReflectDone(t, env.server); !got.OK {
			t.Fatalf("reflect: %+v", got)
		}
	}
	idPath := func(t *testing.T, slug, action string) string {
		t.Helper()
		var id int64
		if err := env.db.Get(&id, `SELECT id FROM categories WHERE slug = ?`, slug); err != nil {
			t.Fatal(err)
		}
		return categorySettingsPath + "/" + strconv.FormatInt(id, 10) + "/" + action
	}

	// URL の項目がリンクするスラッグで作る。
	change(t, categorySettingsPath, "これから", "later", "category_created_reflecting")
	if page("later") == "" {
		t.Error("linked new category was not exported")
	}
	// メニューの項目が指すスラッグで作り、改名する。
	change(t, categorySettingsPath, "準備中", "soon", "category_created_reflecting")
	change(t, idPath(t, "soon", "edit"), "まもなく", "soon", "category_saved_reflecting")
	if !strings.Contains(page("soon"), "まもなく") {
		t.Error("renamed linked category was not reflected")
	}
	// リンクされたスラッグから外すときも、リンクされたスラッグに付けるときも反映する。
	change(t, idPath(t, "soon", "edit"), "まもなく", "moved", "category_saved_reflecting")
	if page("soon") != "" || strings.Contains(page("later"), "/categories/soon") {
		t.Error("old slug of the linked category remains")
	}
	change(t, idPath(t, "moved", "edit"), "まもなく", "soon", "category_saved_reflecting")
	if !strings.Contains(page("soon"), "まもなく") {
		t.Error("category moved back to the linked slug was not exported")
	}
	change(t, idPath(t, "soon", "delete"), "", "", "category_deleted_reflecting")
	if page("soon") != "" {
		t.Error("deleted linked category page remains")
	}
	if strings.Contains(page("later"), "/categories/soon") {
		t.Error("deleted category remains in the menu")
	}
}

// サイト構成がリンクせず公開記事も無いカテゴリの変更は、公開サイトを変えないため反映しない。
func TestCategoryChangesSkipReflectForHiddenCategory(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	configureFolderReflect(t, env)
	ed := env.loggedIn(chief)
	expectRedirect(t, ed.postForm(categorySettingsPath, categoryValues("下書き用", "hidden", "")), categorySettingsPath+"?flash=category_created")
	var id int64
	if err := env.db.Get(&id, `SELECT id FROM categories WHERE slug = 'hidden'`); err != nil {
		t.Fatal(err)
	}
	base := categorySettingsPath + "/" + strconv.FormatInt(id, 10)
	expectRedirect(t, ed.postForm(base+"/edit", categoryValues("下書き", "hidden2", "")), categorySettingsPath+"?flash=category_saved")
	expectRedirect(t, ed.postForm(base+"/delete", nil), categorySettingsPath+"?flash=category_deleted")
	expectNoReflect(t, env, "changes of a category that is not on the public site")
}

// MCP でのカテゴリの作成は、サイト構成がリンクするスラッグでもサイトへ反映しない（MCP からのサイトへの反映は、管理者が
// 許可したときだけ。docs/decisions.md 2026-11-30）。次の反映で出る。
func TestMCPCreateCategoryDoesNotReflect(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	configureFolderReflect(t, env)
	if err := env.server.saveSiteStructure(context.Background(), SiteStructure{
		Menu: []MenuItem{{Type: MenuItemCategory, Target: "soon"}},
	}); err != nil {
		t.Fatal(err)
	}
	token := issueMCPToken(env.loggedIn(chief), "editor", "30")
	mcpOK(t, env, token, "cms_create_category", map[string]any{"name": "準備中", "slug": "soon"})
	expectNoReflect(t, env, "category created through MCP")
}
