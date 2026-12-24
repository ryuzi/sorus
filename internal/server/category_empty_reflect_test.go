package server

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// 静的サイトは記事が0件のカテゴリもページを出すため、追加・改名・削除をサイトへ反映する。
func TestEmptyCategoryChangesReflect(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	out := configureFolderReflect(t, env)
	ed := env.loggedIn(chief)
	change := func(path string, values url.Values, flash, slug, want string) {
		t.Helper()
		expectRedirect(t, ed.postForm(path, values), categorySettingsPath+"?flash="+flash+"&reflect="+flashPublishedReflecting)
		if got := waitReflectDone(t, env.server); !got.OK {
			t.Fatalf("reflect: %+v", got)
		}
		page, err := os.ReadFile(filepath.Join(out, "categories", slug, "index.html"))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if !strings.Contains(string(page), want) || want == "" && len(page) > 0 {
			t.Errorf("%s: /categories/%s does not show %q", flash, slug, want)
		}
	}
	change(categorySettingsPath, categoryValues("準備中", "soon", ""), "category_created", "soon", "準備中")
	base := categorySettingsPath + "/" + strconv.FormatInt(categoryID(t, env.db, "soon"), 10)
	change(base+"/edit", categoryValues("まもなく", "later", ""), "category_saved", "later", "まもなく")
	change(base+"/delete", nil, "category_deleted", "later", "")
}

// MCP でのカテゴリの作成は、サイトへ反映しない（MCP からのサイトへの反映は、管理者が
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
