package server

import (
	"encoding/json"
	"testing"
)

// 「サイトに反映」と「公開先」は管理者だけが使える。編集者には、公開・非公開の通知で、無いボタンや画面の名前を出さず、
// 管理者に頼むと伝える。
func TestPublishNoticesAskTheAdminWhenTheUserCannotReflect(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	configureFolderReflect(t, env)
	if err := upsertSetting(env.db, publishSettingAutoReflect, "0"); err != nil {
		t.Fatal(err)
	}
	ed := env.loggedIn(chief)
	const published = "記事を公開しました。サイトへの反映は管理者に頼んでください"
	const unpublished = "記事を非公開にしました。サイトへの反映は管理者に頼んでください"
	notice := func(loc, want string) {
		t.Helper()
		body := ed.get(loc).Body
		expectContains(t, body, `data-flash="`+want+`"`, `data-flash-key=""`)
		expectNotContainsAny(t, loc, body, "『サイトに反映』", "「サイトに反映」")
	}

	// 作って公開、非公開に戻す、ゴミ箱へ移す（記事一覧からの取り下げ）。
	loc := expectRedirect(t, ed.postForm("/admin/articles/new", articleFormFor("編集者の記事", "editor-post", "publish")), "/admin/articles/")
	notice(loc, published)
	id := editPathPattern.FindStringSubmatch(loc)[1]
	notice(expectRedirect(t, ed.postForm("/admin/articles/"+id, articleFormFor("編集者の記事", "editor-post", "draft")),
		"/admin/articles/"+id+"/edit"), unpublished)
	notice(expectRedirect(t, ed.postForm("/admin/articles/"+id, articleFormFor("編集者の記事", "editor-post", "publish")),
		"/admin/articles/"+id+"/edit"), published)
	notice(expectRedirect(t, ed.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted"), unpublished)

	// 画面を開き直さない承認の応答。
	writer := env.loggedIn(studentA)
	review := writer.createArticle("承認する記事", "本文")
	expectRedirect(t, writer.submitReview(review, nil), "/admin/articles?status=review")
	res := ed.postWorkflowAPI(review, "approve-publish", nil)
	var msg struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(res.Body), &msg); err != nil || msg.Message != published {
		t.Errorf("approve body = %s (%v)", res.Body, err)
	}

	// 公開先が決まっていないときの通知と、編集画面に残す「次にすること」。
	body := ed.get("/admin/articles/" + review + "/edit?flash=" + flashPublishedNoTarget).Body
	expectContains(t, body, `data-flash="記事を公開しました。読者に届けるには、管理者に公開先の設定を頼んでください"`,
		`id="publish-next-step-ask-admin"`)
	expectNotContainsAny(t, "editor next step", body, "「サイトに反映」を押す", "「公開先」の画面で、送り先")

	// 管理者には、今までどおり自分の次の操作を伝える。
	expectContains(t, env.loggedIn(admin).get("/admin/articles/"+review+"/edit?flash="+flashPublishedManual).Body,
		"公開先へ反映するには『サイトに反映』を実行してください")
}
