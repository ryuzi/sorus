package server

import (
	"database/sql"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/article"
)

// 版の履歴は記事を変えない候補（docs/specs/article-lifecycle-ux.md §3.2・§5.2）。差分は送った編集欄の値から第N版への向きで作り、
// 「編集欄に反映」は版のタイトル・本文を編集欄に入れるだけ。記事を変えるのは、いつもの保存（revision_from は版のメモだけ）。

// revisionDiff は、版の履歴で第 num 版を選んだときと同じく、編集欄の値 editor を送って差分のパーシャルを受け取る。
func revisionDiff(c *client, id string, num int, editor url.Values) *response {
	c.t.Helper()
	return c.postHX("/admin/articles/"+id+"/revisions/"+strconv.Itoa(num)+"/diff", editor)
}

var candidateFieldPattern = regexp.MustCompile(`(?s)<textarea hidden data-candidate-field="([a-z_]+)">\n(.*?)</textarea>`)

// candidateValues は差分のパーシャルの隠しの欄（「編集欄に反映」で入る値）を、欄の name ごとに返す。
func candidateValues(t *testing.T, body string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, m := range candidateFieldPattern.FindAllStringSubmatch(body, -1) {
		out[m[1]] = html.UnescapeString(m[2])
	}
	return out
}

const revisionApplyButton = `id="revision-apply-button"`

func TestRevisionHistoryDiffAgainstEditor(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	writer := env.loggedIn(studentA)
	id := writer.createArticle("リビジョンの記事", "1行目\n2行目")
	save := func(title, body string) {
		t.Helper()
		form := url.Values{"title": {title}, "category_id": {"1"}, "content_markdown": {body}, "action": {"draft"}}
		expectRedirect(t, writer.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit")
	}
	save("リビジョンの記事", "1行目\n2行目を<b>修正</b>\n3行目")
	save("リビジョンの記事", "1行目\n2行目を<b>修正</b>\n3行目") // 内容が同じなら版を増やさない。
	save("改題した記事", "1行目\n2行目を<b>修正</b>\n3行目")
	if got := env.revisionComments(id); len(got) != 3 || got[0] != "作成" || got[1] != "下書き保存" {
		t.Fatalf("revisions = %q", got)
	}

	// 一覧は新しい順で、今の記事（保存してある内容）と同じ版・作成者・文字数の増減を示す。差分は POST で頼む。
	res := writer.getHX("/admin/articles/" + id + "/revisions")
	expectStatus(t, res, http.StatusOK)
	// "+" は html/template が &#43; にエスケープする。
	expectContains(t, res.Body, "第3版", "第2版", "第1版", "今の記事", "山田", "作成", "&#43;14")
	if strings.Index(res.Body, "第3版") > strings.Index(res.Body, "第1版") {
		t.Error("revisions are not in newest-first order")
	}
	expectContains(t, res.Body, `data-revision-diff="/admin/articles/`+id+`/revisions/1/diff"`)

	// 保存してある内容を開いた編集欄から第1版への差分。向きは「今の編集欄 → 第1版」（赤 = 編集欄から消える、緑 = 入る）で、
	// 説明の1行は変更案と同じ。本文の HTML はエスケープし、<ins>/<del> だけを出す。版の値は隠しの欄で返す。
	a := env.mustGetArticle(id)
	editor := url.Values{"title": {a.Title}, "content_markdown": {a.ContentMarkdown}}
	res = revisionDiff(writer, id, 1, editor)
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, "第1版", "赤の取り消し線</del> は編集欄から消える部分", `<del class="diff-del">`, "&lt;b&gt;修正&lt;/b&gt;",
		`<del class="diff-del">改題した</del><ins class="diff-add">リビジョンの</ins>`, revisionApplyButton,
		`data-revision-apply="1" data-candidate-label="第1版"`, "編集欄に反映")
	expectNotContains(t, res.Body, "<b>修正", "→ 現在の内容", "/restore", "data-confirm", "このバージョンに復元")
	if got := candidateValues(t, res.Body); got["title"] != "リビジョンの記事" || got["content_markdown"] != "1行目\n2行目" || len(got) != 2 {
		t.Errorf("candidate values = %q, want the first revision's title and body", got)
	}

	// 編集欄が版と同じなら「編集欄と同じです」と出し、「編集欄に反映」は出さない。
	res = revisionDiff(writer, id, 3, editor)
	expectContains(t, res.Body, "編集欄と同じです")
	expectNotContains(t, res.Body, revisionApplyButton, `class="diff-del"`)

	// 入力の途中で開くと、その入力も「消える部分」として出る（差分の基準は保存内容ではなく編集欄）。今の記事と同じ版を
	// 反映すれば、未保存の入力を捨てて保存内容に戻せる。
	editing := cloneValues(editor)
	editing.Set("content_markdown", a.ContentMarkdown+"\n足した行")
	res = revisionDiff(writer, id, 3, editing)
	expectContains(t, res.Body, "足した行</del>", revisionApplyButton)
	if got := candidateValues(t, res.Body)["content_markdown"]; got != a.ContentMarkdown {
		t.Errorf("current revision value = %q, want the saved body", got)
	}

	// 見るだけなので記事も版も変わらない。
	if got := env.mustGetArticle(id); got.Version != a.Version || len(env.revisionComments(id)) != 3 {
		t.Fatalf("diff changed the article: version %d, revisions %q", got.Version, env.revisionComments(id))
	}
	for _, p := range []string{"/revisions/99/diff", "/revisions/0/diff", "/revisions/abc/diff"} {
		expectStatus(t, writer.postHX("/admin/articles/"+id+p, editor), http.StatusNotFound)
	}
	expectStatus(t, writer.postHX("/admin/articles/nonexistent/revisions/1/diff", editor), http.StatusNotFound)
	expectStatus(t, writer.getHX("/admin/articles/nonexistent/revisions"), http.StatusNotFound)
}

// 即時の復元はやめた（記事を変えるのは保存だけ）。復元のルートは無く、差分も GET では受け付けない。
func TestRevisionRestoreRouteIsGone(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	id := ed.createArticle("復元しない記事", "第1版の本文")
	expectRedirect(t, ed.postForm("/admin/articles/"+id, url.Values{"title": {"復元しない記事"}, "category_id": {"1"},
		"content_markdown": {"今の本文"}, "action": {"draft"}}), "/admin/articles/"+id+"/edit")
	before := env.mustGetArticle(id)
	revisions := env.revisionComments(id)

	for name, res := range map[string]*response{
		"restore":  ed.postForm("/admin/articles/"+id+"/revisions/1/restore", url.Values{"base_version": {strconv.FormatInt(before.Version, 10)}}),
		"GET diff": ed.getHX("/admin/articles/" + id + "/revisions/1/diff"),
	} {
		if res.StatusCode != http.StatusNotFound && res.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s status = %d, want 404 or 405", name, res.StatusCode)
		}
	}
	if got := env.mustGetArticle(id); got.ContentMarkdown != "今の本文" || got.Version != before.Version {
		t.Fatalf("removed restore route changed the article: %q version %d", got.ContentMarkdown, got.Version)
	}
	if got := env.revisionComments(id); len(got) != len(revisions) {
		t.Fatalf("removed restore route left revisions %q, want %q", got, revisions)
	}
	expectNotContains(t, ed.get("/admin/articles/"+id+"/edit?flash=restored").Body, "過去のバージョンに復元しました")
}

// 差分は閲覧専用の人も見られる（requireArticleAccess の閲覧）。「編集欄に反映」は、編集画面で入力欄を直せるとき
// （editData.EditableFields）だけ出す: ほかの人・PC が編集中のとき、公開の権限の無い書き手が公開中の記事を開いたときは出さない。
func TestRevisionDiffApplyFollowsEditableFields(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ed := env.loggedIn(chief)
	writer := env.loggedIn(studentA)
	other := env.loggedIn(studentB)

	draftID := writer.createArticle("Aの下書き", "第1版")
	expectRedirect(t, writer.postForm("/admin/articles/"+draftID, url.Values{"title": {"Aの下書き"}, "category_id": {"1"},
		"content_markdown": {"第2版"}, "action": {"draft"}}), "/admin/articles/"+draftID+"/edit")
	editor := url.Values{"title": {"Aの下書き"}, "content_markdown": {"第2版"}}

	// 編集ロックを持つ本人は反映できる。ほかの人が編集中なら、編集者でも差分だけ。
	expectContains(t, revisionDiff(writer, draftID, 1, editor).Body, revisionApplyButton)
	res := revisionDiff(ed, draftID, 1, editor)
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `<del class="diff-del">2</del><ins class="diff-add">1</ins>`)
	expectNotContains(t, res.Body, revisionApplyButton)
	// ほかの書き手の下書きは見られない（編集画面と同じ）。
	expectStatus(t, revisionDiff(other, draftID, 1, editor), http.StatusForbidden)

	// ロックが外れれば、編集者も反映できる。別の PC で編集中（チェックアウト）なら出さない。
	expectStatus(t, writer.postAPI("/admin/articles/"+draftID+"/unlock", "", nil), http.StatusNoContent)
	expectContains(t, revisionDiff(ed, draftID, 1, editor).Body, revisionApplyButton)
	if err := env.server.articles.SetCheckout(t.Context(), draftID, "佐藤PC", "pc-1", env.server.now().UTC()); err != nil {
		t.Fatal(err)
	}
	expectNotContains(t, revisionDiff(ed, draftID, 1, editor).Body, revisionApplyButton)

	// 公開中の記事: 公開の権限の無い書き手は（作成者でも）差分だけ。編集者は反映できる。
	pubID := ed.createArticle("公開済み", "旧本文")
	expectRedirect(t, ed.postForm("/admin/articles/"+pubID, url.Values{"title": {"公開済み"}, "category_id": {"1"},
		"content_markdown": {"新本文"}, "action": {"publish"}}), "/admin/articles/"+pubID+"/edit?flash=published")
	pubEditor := url.Values{"title": {"公開済み"}, "content_markdown": {"新本文"}}
	expectContains(t, revisionDiff(ed, pubID, 1, pubEditor).Body, revisionApplyButton)
	expectStatus(t, ed.postAPI("/admin/articles/"+pubID+"/unlock", "", nil), http.StatusNoContent)
	res = revisionDiff(writer, pubID, 1, pubEditor)
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `<del class="diff-del">新</del><ins class="diff-add">旧</ins>`)
	expectNotContains(t, res.Body, revisionApplyButton)
}

// 公開中の記事を前の版に戻す（§3.2 の比較・§11.2 の 1）: 差分の値を編集欄に入れ、「更新して公開」で保存する。保存の処理が
// 公開内容・版・翻訳の要更新・公開先への反映をいつもと同じ規則で行う。最新の版と同じ内容なら「保存前の自動保存」は増えず、
// 版のメモは「第N版をもとに公開」になる。
func TestRevisionApplyThenPublishGoesThroughSave(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	configureFolderReflect(t, env)
	if err := upsertSetting(env.db, publishSettingAutoReflect, "0"); err != nil {
		t.Fatal(err)
	}
	ed := env.loggedIn(chief)
	loc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("春のお知らせ", "spring-news", "publish")), "/admin/articles/")
	id := editPathPattern.FindStringSubmatch(loc)[1]
	enID := seedArticle(t, env.db, article.Article{Title: "Spring news", Slug: "spring-news-en", ContentMarkdown: "Spring body",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), Lang: "en", TranslationGroupID: id,
		SourceArticleID: sql.NullString{String: id, Valid: true}})
	if _, err := env.db.Exec(`UPDATE articles SET translation_group_id = ? WHERE id = ?`, id, id); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"第2稿の本文", "第3稿の本文"} {
		form := articleFormFor("春のお知らせ", "spring-news", "publish")
		form.Set("content_markdown", body)
		expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit")
	}
	if a := env.mustGetArticle(enID); a.IsOutdated {
		if _, err := env.db.Exec(`UPDATE articles SET is_outdated = 0 WHERE id = ?`, enID); err != nil {
			t.Fatal(err)
		}
	}
	revisions := env.revisionComments(id)

	// 版の履歴で第1版を選び、差分の値を「編集欄に反映」する。ここではまだ記事も公開ページも変わらない。
	cur := env.mustGetArticle(id)
	res := revisionDiff(ed, id, 1, url.Values{"title": {cur.Title}, "content_markdown": {cur.ContentMarkdown}})
	expectContains(t, res.Body, revisionApplyButton, `<del class="diff-del">第3稿</del><ins class="diff-add">春のお知らせ</ins>`)
	values := candidateValues(t, res.Body)
	if values["content_markdown"] != "春のお知らせの本文" {
		t.Fatalf("candidate values = %q", values)
	}
	if got := env.mustGetArticle(id); got.ContentMarkdown != "第3稿の本文" {
		t.Fatalf("applying to the editor changed the article: %q", got.ContentMarkdown)
	}
	expectContains(t, env.newClient().get("/articles/spring-news").Body, "第3稿の本文")

	// 「更新して公開」: いつもの保存（フォームの送信1回）に、反映した版の番号（revision_from）が付く。
	form := articleFormFor(values["title"], "spring-news", "publish")
	form.Set("content_markdown", values["content_markdown"])
	form.Set("revision_from", "1")
	form.Set("base_version", strconv.FormatInt(cur.Version, 10))
	expectRedirect(t, ed.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit?flash=published_manual")
	got := env.mustGetArticle(id)
	if got.ContentMarkdown != "春のお知らせの本文" || got.Status != article.StatusPublished || got.Version != cur.Version+1 {
		t.Fatalf("after publishing the first revision: %+v", got)
	}
	after := env.revisionComments(id)
	if len(after) != len(revisions)+1 || after[len(after)-1] != "第1版をもとに公開" {
		t.Fatalf("revisions = %q, want one more %q after %q", after, "第1版をもとに公開", revisions)
	}
	if !env.mustGetArticle(enID).IsOutdated {
		t.Error("the English translation is not marked as needing an update")
	}
	expectContains(t, env.newClient().get("/articles/spring-news").Body, "春のお知らせの本文")
}

// 版の無い記事（取り込んだ記事など）でも、最初の保存で元の内容が「保存前の自動保存」として版に残り、その版を編集欄に反映して
// 保存すれば戻せる。
func TestRevisionHistoryKeepsUnsnapshottedContent(t *testing.T) {
	t.Parallel()
	var id string
	env := newTestEnvWith(t, Config{}, func(db *sqlx.DB) {
		seedCategory(t, db, "未分類", "uncategorized", "")
		id = seedArticle(t, db, article.Article{Title: "旧記事", ContentMarkdown: "移行前の本文"})
	})
	writer := env.loggedIn(studentA)
	expectContains(t, writer.getHX("/admin/articles/"+id+"/revisions").Body, "まだ履歴はありません")

	form := url.Values{"title": {"旧記事"}, "category_id": {"1"}, "content_markdown": {"書き換えた本文"}, "action": {"draft"}}
	expectRedirect(t, writer.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit")
	res := revisionDiff(writer, id, 1, url.Values{"title": {"旧記事"}, "content_markdown": {"書き換えた本文"}})
	expectContains(t, res.Body, "保存前の自動保存", revisionApplyButton)
	values := candidateValues(t, res.Body)
	form.Set("content_markdown", values["content_markdown"])
	form.Set("revision_from", "1")
	expectRedirect(t, writer.postForm("/admin/articles/"+id, form), "/admin/articles/"+id+"/edit")
	if got := env.revisionComments(id); len(got) != 3 || got[0] != "保存前の自動保存" || got[1] != "下書き保存" || got[2] != "第1版をもとに保存" {
		t.Fatalf("revisions = %q, want autosave, draft save and the save based on the first revision", got)
	}
	if got := env.mustGetArticle(id).ContentMarkdown; got != "移行前の本文" {
		t.Errorf("body = %q, want imported content", got)
	}
}
