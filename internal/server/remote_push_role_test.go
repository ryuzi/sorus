package server

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// 「公開サーバーへ反映する」は、いまの利用者がいまの招待で送れるものだけを未反映に数え、押したらそれを送る。

// TestPushButtonFollowsWhatThisPersonCanSend は、この PC の利用者の役割と招待の役割のすべての組み合わせで、バナーに出す未反映と、押したときに
// 送るものを確かめる。
func TestPushButtonFollowsWhatThisPersonCanSend(t *testing.T) {
	t.Parallel()
	const settings, content = 1, 2 // 送れるもの: 設定と、記事・画像
	for _, tt := range []struct {
		name   string
		user   testUser
		invite auth.Role
		sends  int
	}{
		{"管理者・管理者の招待", admin, auth.RoleAdmin, settings | content},
		{"管理者・編集者の招待", admin, auth.RoleEditor, content},
		{"管理者・執筆者の招待", admin, auth.RoleWriter, 0},
		{"編集者・管理者の招待", chief, auth.RoleAdmin, content},
		{"編集者・編集者の招待", chief, auth.RoleEditor, content},
		{"編集者・執筆者の招待", chief, auth.RoleWriter, 0},
		{"執筆者・管理者の招待", studentA, auth.RoleAdmin, 0},
		{"執筆者・編集者の招待", studentA, auth.RoleEditor, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newRemoteEnv(t)
			env.configure("root", auth.RoleAdmin)
			fail, _ := remoteArticleFailureProxy(t, env, SyncActionPublishArticle, http.StatusPreconditionFailed, "version_mismatch")
			adm := env.local.loggedIn(admin)
			m := adm.mustUpload("gate.png", "正門", "")
			form := structureForm(nil, "")
			setGalleryFormField(form, "tag", "学校")
			expectRedirect(t, adm.postForm("/admin/settings/structure", form), "/admin/settings/structure")
			expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, nil), http.StatusOK)

			// 未反映の設定・画像のタグ・公開できなかった記事を作ってから、招待を替える。
			saveStructure(t, adm, "まだ反映していないメニュー")
			form = structureForm(nil, "")
			setGalleryFormField(form, "tag", "学校")
			expectRedirect(t, adm.postForm("/admin/settings/structure", form), "/admin/settings/structure")
			saveGeneral(t, adm, map[string][]string{"copyright": {"まだ反映していない表記"}})
			expectStatus(t, bulkTags(t, adm, `{"media_ids":["`+m.ID+`"],"add_tags":["学校"]}`), http.StatusOK)
			fail.Store(true)
			loc := expectRedirect(t, adm.postForm("/admin/articles/new", articleFormFor("届かなかった記事", "unsent-article", "publish")), "/admin/articles/")
			id := editPathPattern.FindStringSubmatch(loc)[1]
			fail.Store(false)
			cfg := env.local.server.loadRemoteConfig()
			cfg.Token = env.remote.token("person", tt.invite)
			if err := env.local.server.saveRemoteConfig(cfg); err != nil {
				t.Fatal(err)
			}

			c := env.local.loggedIn(tt.user)
			page := c.get("/admin")
			expectStatus(t, page, http.StatusOK)
			for text, want := range map[string]bool{
				`id="remote-push-settings"`:        tt.sends != 0,
				`data-remote-dirty-item="general"`: tt.sends&settings != 0,
				`data-remote-dirty-item="media"`:   tt.sends&content != 0,
				"届かなかった記事）":                        tt.sends&content != 0,
			} {
				if got := strings.Contains(page.Body, text); got != want {
					t.Errorf("%q shown = %t, want %t", text, got, want)
				}
			}
			expectNotContains(t, page.Body, "依頼してください")
			if tt.user != studentA {
				edit := c.get("/admin/articles/" + id + "/edit").Body
				if got := strings.Contains(edit, `id="remote-article-warning"`); got != (tt.sends&content != 0) {
					t.Errorf("article warning shown = %t", got)
				}
				expectNotContains(t, edit, "依頼してください")
			}

			var out settingsPushResult
			res := c.postJSON("/admin/remote/settings/push", nil, &out)
			if tt.sends == 0 {
				expectStatus(t, res, http.StatusForbidden)
			} else {
				expectStatus(t, res, http.StatusOK)
				if len(out.DirtySettings) != 0 || out.DirtyArticles.Count != 0 {
					t.Errorf("still unsent = %v, %+v", out.DirtySettings, out.DirtyArticles)
				}
				if strings.Contains(out.Message, "基本設定") != (tt.sends&settings != 0) {
					t.Errorf("message = %q", out.Message)
				}
				expectNotContains(t, c.get("/admin").Body, `id="remote-dirty-banner"`)
			}
			if got := env.remote.server.getSetting("copyright", "") == "まだ反映していない表記"; got != (tt.sends&settings != 0) {
				t.Errorf("settings sent = %t", got)
			}
			if got := env.remote.countRows(`SELECT COUNT(*) FROM media WHERE id = ? AND ai_tags = '学校'`, m.ID) == 1; got != (tt.sends&content != 0) {
				t.Errorf("media sent = %t", got)
			}
			if got := env.remote.countRows(`SELECT COUNT(*) FROM articles WHERE id = ? AND status = ?`, id, article.StatusPublished) == 1; got != (tt.sends&content != 0) {
				t.Errorf("article sent = %t", got)
			}
		})
	}
}

// TestEditorTagChangesReachTheGallery は、編集者の招待の PC で変えた画像のタグと説明が、押した後の公開サイトのギャラリーに出る（外したタグの
// 画像は消える）ことを、ほかの人が公開サーバーに入れた画像でも確かめる。
func TestEditorTagChangesReachTheGallery(t *testing.T) {
	t.Parallel()
	env := newRemoteEnv(t)
	env.configure("root", auth.RoleAdmin)
	adm := env.local.loggedIn(admin)
	form := structureForm(nil, "")
	setGalleryFormField(form, "tag", "学校")
	expectRedirect(t, adm.postForm("/admin/settings/structure", form), "/admin/settings/structure")
	mine := adm.mustUpload("mine.png", "正門", "")
	theirs := adm.mustUpload("theirs.png", "講堂", "")
	expectStatus(t, bulkTags(t, adm, `{"media_ids":["`+theirs.ID+`"],"add_tags":["学校"]}`), http.StatusOK)
	expectStatus(t, adm.postJSON("/admin/remote/settings/push", nil, nil), http.StatusOK)
	gallery := func() string { return env.remote.newClient().get("/").Body }
	expectContains(t, gallery(), `alt="講堂"`)

	env.configure("person", auth.RoleEditor) // 「講堂」を公開サーバーに入れた人とは別の人。
	editor := env.local.loggedIn(chief)
	push := func() {
		t.Helper()
		var out settingsPushResult
		expectStatus(t, editor.postJSON("/admin/remote/settings/push", nil, &out), http.StatusOK)
		if out.Message != "フォトギャラリーの画像を公開サーバーへ反映しました" {
			t.Errorf("message = %q", out.Message)
		}
		if dirty := env.local.server.remoteDirty(t.Context()); slices.Contains(dirty, remoteDirtyMedia) {
			t.Errorf("dirty after push = %v", dirty)
		}
	}
	expectStatus(t, bulkTags(t, editor, `{"media_ids":["`+mine.ID+`"],"add_tags":["学校"]}`), http.StatusOK)
	push()
	expectContains(t, gallery(), `alt="正門"`, `alt="講堂"`)

	expectStatus(t, bulkTags(t, editor, `{"media_ids":["`+theirs.ID+`"],"remove_tags":["学校"]}`), http.StatusOK)
	expectStatus(t, editor.postJSON("/admin/media/"+mine.ID, map[string][]string{"alt": {"新しい正門"}, "ai_tags": {"学校"}}, nil), http.StatusOK)
	push()
	body := gallery()
	expectContains(t, body, `alt="新しい正門"`)
	expectNotContains(t, body, `alt="講堂"`)
	if n := env.local.countRows("SELECT COUNT(*) FROM media WHERE local_dirty_meta != 0"); n != 0 {
		t.Errorf("unsent descriptions after push = %d", n)
	}
}
