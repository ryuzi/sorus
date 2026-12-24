package server

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"sorus/internal/ai"
)

func TestMediaAnalyzeKeepsWrittenDescriptionsUntilSaved(t *testing.T) {
	t.Parallel()
	fake := &fakeVisionAI{result: &ai.ImageAnalysis{Alt: "AIの代替テキスト", Caption: "AIの説明", Tags: []string{"AIタグ"}}}
	env := newTestEnvWith(t, Config{AI: fake}, nil)
	c := env.loggedIn(studentA)
	m := c.mustUpload("campus.png", "手入力の代替テキスト", "手入力の説明")

	res := c.postAPI(analyzePath(m.ID), "", nil)
	expectStatus(t, res, http.StatusOK)
	if n := env.countRows(`SELECT COUNT(*) FROM media WHERE id = ? AND alt = ? AND caption = ?`, m.ID, "手入力の代替テキスト", "手入力の説明"); n != 1 {
		t.Fatalf("AI analysis replaced written descriptions: rows=%d", n)
	}
	expectContains(t, res.Body, `"suggested_alt":"AIの代替テキスト"`, `"suggested_caption":"AIの説明"`)
	page := c.get("/admin/media")
	expectContains(t, page.Body, `id="media-ai-suggestions"`, "現在の内容", "AIの案", "この案を入力欄に入れる")

	// The user can review the suggestion, put it in the fields, and save it explicitly.
	res = c.postForm("/admin/media/"+m.ID, url.Values{"alt": {"AIの代替テキスト"}, "caption": {"AIの説明"}, "ai_tags": {"AIタグ"}})
	expectRedirect(t, res, "/admin/media?flash=media_saved")
	if n := env.countRows(`SELECT COUNT(*) FROM media WHERE id = ? AND alt = ? AND caption = ?`, m.ID, "AIの代替テキスト", "AIの説明"); n != 1 {
		t.Fatalf("explicitly saved descriptions were not applied: rows=%d", n)
	}
}

func TestMediaAnalyzeFillsBlankDescriptions(t *testing.T) {
	t.Parallel()
	fake := &fakeVisionAI{result: &ai.ImageAnalysis{Alt: "AIの代替テキスト", Caption: "AIの説明"}}
	env := newTestEnvWith(t, Config{AI: fake}, nil)
	c := env.loggedIn(studentA)
	m := c.mustUpload("campus.png", "", "")
	res := c.postAPI(analyzePath(m.ID), "", nil)
	expectStatus(t, res, http.StatusOK)
	if n := env.countRows(`SELECT COUNT(*) FROM media WHERE id = ? AND alt = ? AND caption = ?`, m.ID, "AIの代替テキスト", "AIの説明"); n != 1 {
		t.Fatalf("blank descriptions were not filled: rows=%d", n)
	}
}

// 版の履歴から前の版に戻すのも、いつもの「更新して公開」（保存の処理）で行うため、公開中の記事は記事公開時の自動反映の設定に
// 従って公開先に反映される（版を編集欄に反映して保存する。article-lifecycle-ux.md §3.2）。
func TestRevisionApplyAutoReflectsPublishedArticle(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	out := configureFolderReflect(t, env)
	ed := env.loggedIn(chief)
	loc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("復元記事", "restore-reflect", "publish")), "/admin/articles/")
	id := editPathPattern.FindStringSubmatch(loc)[1]
	if got := waitReflectDone(t, env.server); !got.OK {
		t.Fatalf("initial reflect: %+v", got)
	}
	form := articleFormFor("更新記事", "restore-reflect", "save")
	expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit")
	if got := waitReflectDone(t, env.server); !got.OK {
		t.Fatalf("reflect after edit: %+v", got)
	}
	values := candidateValues(t, revisionDiff(ed, id, 1, url.Values{"title": {"更新記事"}, "content_markdown": {"更新記事の本文"}}).Body)
	form = articleFormFor(values["title"], "restore-reflect", "publish")
	form.Set("content_markdown", values["content_markdown"])
	form.Set("revision_from", "1")
	loc = expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit")
	expectFlash(t, loc, flashPublishedReflecting)
	if got := waitReflectDone(t, env.server); !got.OK || got.Trigger != publishTriggerArticlePublish {
		t.Fatalf("reflect after applying the revision: %+v", got)
	}
	page, err := filepath.Glob(filepath.Join(out, "articles", "restore-reflect", "index.html"))
	if err != nil || len(page) != 1 {
		t.Fatalf("published page not reflected: %v %v", page, err)
	}
	body := env.newClient().get("/articles/restore-reflect").Body
	if !strings.Contains(body, "復元記事の本文") {
		t.Errorf("public content after applying the revision = %q", body)
	}
}

func TestRevisionApplyWithAutoReflectOffDoesNotStartReflect(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	configureFolderReflect(t, env)
	if err := upsertSetting(env.db, publishSettingAutoReflect, "0"); err != nil {
		t.Fatal(err)
	}
	ed := env.loggedIn(chief)
	loc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("復元記事", "restore-manual", "publish")), "/admin/articles/")
	id := editPathPattern.FindStringSubmatch(loc)[1]
	form := articleFormFor("更新記事", "restore-manual", "save")
	expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit")
	values := candidateValues(t, revisionDiff(ed, id, 1, url.Values{"title": {"更新記事"}, "content_markdown": {"更新記事の本文"}}).Body)
	form = articleFormFor(values["title"], "restore-manual", "publish")
	form.Set("content_markdown", values["content_markdown"])
	form.Set("revision_from", "1")
	expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit?flash="+flashPublishedManual)
	expectNoReflect(t, env, "applying a revision with automatic reflect off")
}

func TestCategoryChangesAutoReflectPublishedArticles(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	out := configureFolderReflect(t, env)
	ed := env.loggedIn(chief)
	_, err := env.db.Exec(`INSERT INTO categories (name, slug, description) VALUES ('お知らせ', 'news', '')`)
	if err != nil {
		t.Fatal(err)
	}
	var catID int64
	if err := env.db.Get(&catID, `SELECT id FROM categories WHERE slug = 'news'`); err != nil {
		t.Fatal(err)
	}
	form := articleFormFor("カテゴリ記事", "category-reflect", "publish")
	form.Set("category_id", strconv.FormatInt(catID, 10))
	loc := expectRedirect(t, ed.postForm("/admin/articles/new", form), "/admin/articles/")
	if got := waitReflectDone(t, env.server); !got.OK {
		t.Fatalf("initial reflect: %+v", got)
	}
	editPath := categorySettingsPath + "/" + strconv.FormatInt(catID, 10) + "/edit"
	loc = expectRedirect(t, ed.postForm(editPath, categoryValues("お知らせ更新", "news", "説明")), categorySettingsPath+"?flash=category_saved&reflect="+flashPublishedReflecting)
	expectContains(t, env.loggedIn(admin).get(loc).Body, "カテゴリを更新しました。公開サイトへの反映を始めました")
	if got := waitReflectDone(t, env.server); !got.OK {
		t.Fatalf("reflect after category rename: %+v", got)
	}
	page, err := os.ReadFile(filepath.Join(out, "categories", "news", "index.html"))
	if err != nil || !strings.Contains(string(page), "お知らせ更新") {
		t.Errorf("renamed category page was not reflected (err %v)", err)
	}
	loc = expectRedirect(t, ed.postForm(categorySettingsPath+"/"+strconv.FormatInt(catID, 10)+"/delete", nil), categorySettingsPath+"?flash=category_deleted&reflect="+flashPublishedReflecting)
	if got := waitReflectDone(t, env.server); !got.OK {
		t.Fatalf("reflect after category delete: %+v", got)
	}
	page, err = os.ReadFile(filepath.Join(out, "categories", "uncategorized", "index.html"))
	if err != nil || !strings.Contains(string(page), "カテゴリ記事") {
		t.Errorf("deleted category article was not reflected under its fallback category (err %v)", err)
	}
}

func TestCategoryChangeWithAutoReflectOffDoesNotStartReflect(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	configureFolderReflect(t, env)
	if err := upsertSetting(env.db, publishSettingAutoReflect, "0"); err != nil {
		t.Fatal(err)
	}
	ed := env.loggedIn(chief)
	_, err := env.db.Exec(`INSERT INTO categories (name, slug, description) VALUES ('お知らせ', 'news', '')`)
	if err != nil {
		t.Fatal(err)
	}
	var catID int64
	if err := env.db.Get(&catID, `SELECT id FROM categories WHERE slug = 'news'`); err != nil {
		t.Fatal(err)
	}
	form := articleFormFor("カテゴリ記事", "category-manual", "publish")
	form.Set("category_id", strconv.FormatInt(catID, 10))
	loc := expectRedirect(t, ed.postForm("/admin/articles/new", form), "/admin/articles/")
	expectFlash(t, loc, flashPublishedManual)
	if reflects, pending := reflectState(env.server); reflects != 0 || pending {
		t.Fatalf("article publish with auto reflect off: reflects=%d pending=%v", reflects, pending)
	}
	loc = expectRedirect(t, ed.postForm(categorySettingsPath+"/"+strconv.FormatInt(catID, 10)+"/edit", categoryValues("更新", "news", "")), categorySettingsPath+"?flash=category_saved&reflect="+flashPublishedManual)
	expectContains(t, env.loggedIn(admin).get(loc).Body, "カテゴリを更新しました。「サイトに反映」を押すと公開サイトも変わります")
	expectNoReflect(t, env, "category change with automatic reflect off")
}
