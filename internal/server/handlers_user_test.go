package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"sorus/internal/article"
	"sorus/internal/auth"
)

// userErrorRedirect はユーザー管理画面へのエラー付きリダイレクトを検証し、エラー文言を返す。
func userErrorRedirect(t *testing.T, res *response) string {
	t.Helper()
	loc := expectRedirect(t, res, "/admin/users?error=")
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("parse Location %q: %v", loc, err)
	}
	return u.Query().Get("error")
}

func (e *testEnv) userRole(id string) auth.Role {
	e.t.Helper()
	var role auth.Role
	if err := e.db.Get(&role, `SELECT role FROM users WHERE id = ?`, id); err != nil {
		e.t.Fatalf("select role of %q: %v", id, err)
	}
	return role
}

func (e *testEnv) userIDByName(username string) string {
	e.t.Helper()
	var id string
	if err := e.db.Get(&id, `SELECT id FROM users WHERE username = ?`, username); err != nil {
		e.t.Fatalf("select user %q: %v", username, err)
	}
	return id
}

func TestUsersListShowsAllUsers(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	adm := env.loggedIn(admin)

	res := adm.get("/admin/users")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, "ユーザー管理", "登録ユーザー一覧（4名）",
		studentA.Username, studentB.Username, admin.Username, chief.Username,
		"ライター (Writer)", "編集者 (Editor)", "管理者 (Admin)", "あなた")
	// 自分自身には削除ボタンを出さない。
	if strings.Contains(res.Body, `action="/admin/users/`+admin.ID+`/delete"`) {
		t.Error("delete form for the current user is rendered")
	}
	expectContains(t, res.Body, `action="/admin/users/`+studentA.ID+`/delete"`)
}

// 権限の <select> は選んだだけでは送らない。行ごとの「変更」ボタンで送り、管理者にする・外すときだけ確認の文を持つ。
// 画面の操作は onclick= / onchange= ではなく data 属性（static/js/admin.js が委譲）で行う。
func TestUsersRoleChangeNeedsExplicitButton(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	res := env.loggedIn(admin).get("/admin/users")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body,
		`id="add-user-open" data-dialog-open="add-user-modal"`,
		`data-dialog-open="password-modal-`+studentA.ID+`"`,
		`aria-label="`+studentA.Username+` の権限"`,
		`aria-label="`+studentA.Username+` の権限を変更"`,
		`<option value="admin" data-confirm="「`+studentA.Username+`」を管理者にします。`)
	// 再現テスト: 確認は選び直した先の <option> の data-confirm で行う（static/js/admin.js）。管理者から外す確認は、
	// いま管理者のユーザー（admin）の行のライター・編集者の選択肢だけが持つ（以前はもとの <option> の文を探していたため、
	// 選択肢に付いた「外します」の確認が出なかった）。
	remove := `data-confirm="「` + admin.Username + `」を管理者から外します。`
	expectContains(t, res.Body, `<option value="writer" `+remove, `<option value="editor" `+remove)
	if got := strings.Count(res.Body, remove); got != 2 {
		t.Errorf("the remove-admin confirmation appears %d times, want 2 (the admin row only)", got)
	}
	for _, bad := range []string{"onchange=", "onclick=", "onsubmit=", "this.form.submit()"} {
		if strings.Contains(res.Body, bad) {
			t.Errorf("users page still contains inline handler %q", bad)
		}
	}
}

func TestUserCreate(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	adm := env.loggedIn(admin)

	res := adm.postForm("/admin/users", url.Values{
		"username": {"tanaka"}, "display_name": {"田中"}, "password": {"tanaka-pass"}, "role": {"writer"},
	})
	expectRedirect(t, res, "/admin/users?flash=user_created")
	id := env.userIDByName("tanaka")
	if got := env.userRole(id); got != auth.RoleWriter {
		t.Fatalf("role = %q, want writer", got)
	}

	// 作成したユーザーでログインできる。
	c := env.newClient()
	expectRedirect(t, c.login("tanaka", "tanaka-pass"), "/admin")

	res = adm.get("/admin/users?flash=user_created")
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, "ユーザーを作成しました", "tanaka", "田中")

	// 入力不備はエラー付きで一覧に戻り、ユーザーは増えない。
	cases := []struct {
		name string
		form url.Values
		want string
	}{
		{"duplicate", url.Values{"username": {"tanaka"}, "password": {"tanaka-pass"}, "role": {"writer"}}, "既に使用されています"},
		{"invalid username", url.Values{"username": {"a!"}, "password": {"long-enough"}, "role": {"writer"}}, "ユーザー名は3〜32文字"},
		{"short password", url.Values{"username": {"kato"}, "password": {"short"}, "role": {"writer"}}, "8文字以上"},
		{"invalid role", url.Values{"username": {"kato"}, "password": {"long-enough"}, "role": {"reader"}}, "ロール"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := env.countRows(`SELECT COUNT(*) FROM users`)
			msg := userErrorRedirect(t, adm.postForm("/admin/users", tc.form))
			if !strings.Contains(msg, tc.want) {
				t.Errorf("error = %q, want it to contain %q", msg, tc.want)
			}
			if after := env.countRows(`SELECT COUNT(*) FROM users`); after != before {
				t.Errorf("user count = %d, want %d", after, before)
			}
		})
	}

	// エラー文言は一覧画面に表示される。
	res = adm.get("/admin/users?error=" + url.QueryEscape("このユーザー名は既に使用されています"))
	expectStatus(t, res, http.StatusOK)
	expectContains(t, res.Body, `role="alert"`, "このユーザー名は既に使用されています")
}

func TestUserRoleUpdate(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	adm := env.loggedIn(admin)

	res := adm.postForm("/admin/users/"+studentA.ID+"/edit", url.Values{
		"display_name": {"山田（昇格）"}, "role": {"editor"},
	})
	expectRedirect(t, res, "/admin/users?flash=user_updated")
	if got := env.userRole(studentA.ID); got != auth.RoleEditor {
		t.Fatalf("role = %q, want editor", got)
	}
	var name string
	if err := env.db.Get(&name, `SELECT display_name FROM users WHERE id = ?`, studentA.ID); err != nil {
		t.Fatal(err)
	}
	if name != "山田（昇格）" {
		t.Errorf("display_name = %q", name)
	}

	// 昇格したユーザーは次のリクエストから編集者として承認操作ができる（403 にならない）。
	ed := env.loggedIn(studentA)
	id := env.loggedIn(studentB).createArticle("校閲対象", "本文")
	res = ed.postForm("/admin/articles/"+id+"/reject-review", url.Values{"comment": {"確認"}})
	if res.StatusCode == http.StatusForbidden {
		t.Fatal("promoted editor got 403 on reject-review")
	}

	// 無効なロールは拒否される。
	msg := userErrorRedirect(t, adm.postForm("/admin/users/"+studentB.ID+"/edit", url.Values{"role": {"root"}}))
	if !strings.Contains(msg, "権限が無効") {
		t.Errorf("error = %q", msg)
	}
	if got := env.userRole(studentB.ID); got != auth.RoleWriter {
		t.Errorf("role = %q, want writer", got)
	}
}

func TestUserLastAdminProtection(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	adm := env.loggedIn(admin)

	// 管理者が1人だけのときは降格できない。
	msg := userErrorRedirect(t, adm.postForm("/admin/users/"+admin.ID+"/edit", url.Values{
		"display_name": {admin.DisplayName}, "role": {"editor"},
	}))
	if !strings.Contains(msg, "最後の管理者") {
		t.Errorf("error = %q", msg)
	}
	if got := env.userRole(admin.ID); got != auth.RoleAdmin {
		t.Fatalf("role = %q, want admin", got)
	}

	// 2人目の管理者を作れば、最初の管理者を削除できる。ただし残る1人は削除・降格できない。
	expectRedirect(t, adm.postForm("/admin/users/"+chief.ID+"/edit", url.Values{
		"display_name": {chief.DisplayName}, "role": {"admin"},
	}), "/admin/users?flash=user_updated")
	adm2 := env.loggedIn(chief)
	expectRedirect(t, adm2.postForm("/admin/users/"+admin.ID+"/delete", nil), "/admin/users?flash=user_deleted")
	if n := env.countRows(`SELECT COUNT(*) FROM users WHERE id = ?`, admin.ID); n != 0 {
		t.Fatalf("admin still exists (count %d)", n)
	}

	msg = userErrorRedirect(t, adm2.postForm("/admin/users/"+chief.ID+"/edit", url.Values{
		"display_name": {chief.DisplayName}, "role": {"writer"},
	}))
	if !strings.Contains(msg, "最後の管理者") {
		t.Errorf("error = %q", msg)
	}
	if got := env.userRole(chief.ID); got != auth.RoleAdmin {
		t.Fatalf("role = %q, want admin", got)
	}
	// HTTP では最後の管理者は自分自身でもあるため、削除は自己削除防止で先に拒否される。
	// 管理者以外のアカウントからの削除はモデル層の最後の管理者保護で拒否される。
	if err := auth.DeleteUser(env.db, studentA.ID, chief.ID); !errors.Is(err, auth.ErrCannotDeleteLastAdmin) {
		t.Fatalf("DeleteUser(last admin) = %v, want ErrCannotDeleteLastAdmin", err)
	}
}

func TestUserPasswordChange(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	a := env.loggedIn(studentA)

	res := adm.postForm("/admin/users/"+studentA.ID+"/password", url.Values{"password": {"new-password-1"}})
	expectRedirect(t, res, "/admin/users?flash=user_password_updated")

	// 既存セッションは破棄され、再ログインが必要になる。
	expectRedirect(t, a.get("/admin/articles"), "/admin/login")

	c := env.newClient()
	expectStatus(t, c.login(studentA.Username, testPassword), http.StatusUnauthorized)
	expectRedirect(t, c.login(studentA.Username, "new-password-1"), "/admin")

	// 短すぎるパスワードは拒否され、パスワードは変わらない。
	msg := userErrorRedirect(t, adm.postForm("/admin/users/"+studentA.ID+"/password", url.Values{"password": {"short"}}))
	if !strings.Contains(msg, "8文字以上") {
		t.Errorf("error = %q", msg)
	}
	expectRedirect(t, env.newClient().login(studentA.Username, "new-password-1"), "/admin")

	// 存在しないユーザーはエラーになる。
	userErrorRedirect(t, adm.postForm("/admin/users/no-such-user/password", url.Values{"password": {"long-enough"}}))
}

func TestUserDeleteSelfRejected(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	// 管理者が2人いても自分自身は削除できない（最後の管理者保護とは別の理由で拒否される）。
	if _, err := env.db.Exec(`UPDATE users SET role = 'admin' WHERE id = ?`, chief.ID); err != nil {
		t.Fatal(err)
	}
	adm := env.loggedIn(admin)

	msg := userErrorRedirect(t, adm.postForm("/admin/users/"+admin.ID+"/delete", nil))
	if !strings.Contains(msg, "自分自身") {
		t.Errorf("error = %q", msg)
	}
	if n := env.countRows(`SELECT COUNT(*) FROM users WHERE id = ?`, admin.ID); n != 1 {
		t.Fatal("admin deleted itself")
	}
}

func TestUserDeleteWithArticlesRejected(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	env.loggedIn(studentA).createArticle("山田の記事", "本文")
	adm := env.loggedIn(admin)

	msg := userErrorRedirect(t, adm.postForm("/admin/users/"+studentA.ID+"/delete", nil))
	if !strings.Contains(msg, "記事・ページがあるユーザーは削除できません") || !strings.Contains(msg, "引き継ぐ") {
		t.Errorf("error = %q", msg)
	}
	if n := env.countRows(`SELECT COUNT(*) FROM users WHERE id = ?`, studentA.ID); n != 1 {
		t.Fatal("user with articles was deleted")
	}

	// 記事を持たないユーザーは削除でき、セッションも無効になる。
	b := env.loggedIn(studentB)
	expectRedirect(t, adm.postForm("/admin/users/"+studentB.ID+"/delete", nil), "/admin/users?flash=user_deleted")
	if n := env.countRows(`SELECT COUNT(*) FROM users WHERE id = ?`, studentB.ID); n != 0 {
		t.Fatal("user without articles was not deleted")
	}
	if n := env.countRows(`SELECT COUNT(*) FROM sessions WHERE user_id = ?`, studentB.ID); n != 0 {
		t.Errorf("sessions of deleted user = %d, want 0", n)
	}
	expectRedirect(t, b.get("/admin/articles"), "/admin/login")
}

func TestUserManagementForbiddenForNonAdmins(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	for _, u := range []testUser{studentA, chief} {
		t.Run(string(u.Role), func(t *testing.T) {
			c := env.loggedIn(u)
			expectStatus(t, c.get("/admin/users"), http.StatusForbidden)
			expectStatus(t, c.postForm("/admin/users", url.Values{
				"username": {"intruder"}, "password": {"intruder-pass"}, "role": {"admin"},
			}), http.StatusForbidden)
			expectStatus(t, c.postForm("/admin/users/"+studentB.ID+"/edit", url.Values{"role": {"admin"}}), http.StatusForbidden)
			expectStatus(t, c.postForm("/admin/users/"+studentB.ID+"/password", url.Values{"password": {"hijacked-pass"}}), http.StatusForbidden)
			expectStatus(t, c.postForm("/admin/users/"+studentB.ID+"/delete", nil), http.StatusForbidden)
		})
	}
	if n := env.countRows(`SELECT COUNT(*) FROM users WHERE username = 'intruder'`); n != 0 {
		t.Error("non-admin created a user")
	}
	if got := env.userRole(studentB.ID); got != auth.RoleWriter {
		t.Errorf("studentB role = %q, want writer", got)
	}
	expectRedirect(t, env.newClient().login(studentB.Username, testPassword), "/admin")

	// 未ログインはログイン画面へ誘導される。
	expectRedirect(t, env.newClient().get("/admin/users"), "/admin/login")
}

func (e *testEnv) callUserHandler(fn func(echo.Context) error, actor *auth.User, targetID string, form url.Values) *response {
	e.t.Helper()
	body := ""
	if form != nil {
		body = form.Encode()
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/users/"+targetID, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	c := e.server.echo.NewContext(req, rec)
	c.SetParamNames("id")
	c.SetParamValues(targetID)
	auth.SetUser(c, actor)
	if err := fn(c); err != nil {
		e.t.Fatalf("handler returned unexpected error: %v", err)
	}
	return &response{Response: rec.Result(), Body: rec.Body.String()}
}

func TestUserReassignHandler(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	admUser, err := auth.GetUserByID(env.db, admin.ID)
	if err != nil {
		t.Fatal(err)
	}
	draftID := seedArticle(t, env.db, article.Article{
		Title: "Aの下書き", Slug: "a-draft", ContentMarkdown: "本文A", Status: article.StatusDraft, AuthorID: studentA.ID,
	})
	deletedID := seedArticle(t, env.db, article.Article{
		Title: "Aのゴミ箱", Slug: "a-trash", ContentMarkdown: "本文ゴミ", Status: article.StatusDeleted, AuthorID: studentA.ID,
	})
	otherID := seedArticle(t, env.db, article.Article{
		Title: "Bの下書き", Slug: "b-draft", ContentMarkdown: "本文B", Status: article.StatusDraft, AuthorID: studentB.ID,
	})

	// 不正な引き継ぎ先（空・同一ユーザー・存在しないユーザー）はエラーでリダイレクトする。
	for name, tc := range map[string]struct{ from, to string }{
		"empty to":     {studentA.ID, ""},
		"same user":    {studentA.ID, studentA.ID},
		"missing from": {"no-such-user", studentB.ID},
		"missing to":   {studentA.ID, "no-such-user"},
	} {
		t.Run(name, func(t *testing.T) {
			res := env.callUserHandler(env.server.handleUserReassign, admUser, tc.from, url.Values{"to_user_id": {tc.to}})
			if msg := userErrorRedirect(t, res); msg == "" {
				t.Error("expected non-empty error query parameter")
			}
			var author string
			if err := env.db.Get(&author, `SELECT author_id FROM articles WHERE id = ?`, draftID); err != nil {
				t.Fatal(err)
			}
			if author != studentA.ID {
				t.Errorf("author changed unexpectedly to %q", author)
			}
		})
	}

	// 正常系: ゴミ箱を含む全記事が studentB に引き継がれ、その後 studentA を削除できる。
	res := env.callUserHandler(env.server.handleUserReassign, admUser, studentA.ID, url.Values{"to_user_id": {studentB.ID}})
	expectRedirect(t, res, "/admin/users?flash=user_reassigned")
	for _, id := range []string{draftID, deletedID, otherID} {
		var author string
		if err := env.db.Get(&author, `SELECT author_id FROM articles WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
		if author != studentB.ID {
			t.Errorf("article %s author_id = %q, want %q", id, author, studentB.ID)
		}
	}
	expectRedirect(t, env.loggedIn(admin).postForm("/admin/users/"+studentA.ID+"/delete", nil), "/admin/users?flash=user_deleted")
}

func TestUserToggleActiveHandler(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	admUser, err := auth.GetUserByID(env.db, admin.ID)
	if err != nil {
		t.Fatal(err)
	}
	admin2, err := auth.CreateUser(env.db, "admin2", "副管理者", "admin2pass123", auth.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}

	// 不正な active 値・自己無効化・存在しないユーザーは拒否される。
	if msg := userErrorRedirect(t, env.callUserHandler(env.server.handleUserToggleActive, admUser, studentA.ID, url.Values{"active": {"invalid"}})); msg == "" {
		t.Error("expected error for invalid active value")
	}
	if msg := userErrorRedirect(t, env.callUserHandler(env.server.handleUserToggleActive, admUser, admin.ID, url.Values{"active": {"0"}})); !strings.Contains(msg, "自分自身") {
		t.Errorf("self-deactivate message = %q", msg)
	}
	if msg := userErrorRedirect(t, env.callUserHandler(env.server.handleUserToggleActive, admUser, "no-such-user", url.Values{"active": {"0"}})); msg == "" {
		t.Error("expected error for unknown user")
	}

	// 2人目の管理者を無効化したあと、最後の有効な管理者（admin）は別ユーザーからも無効化できない。
	expectRedirect(t, env.callUserHandler(env.server.handleUserToggleActive, admUser, admin2.ID, url.Values{"active": {"false"}}), "/admin/users?flash=user_updated")
	if u, err := auth.GetUserByID(env.db, admin2.ID); err != nil || u.IsActive {
		t.Fatalf("admin2 after deactivate = %+v (%v)", u, err)
	}
	if msg := userErrorRedirect(t, env.callUserHandler(env.server.handleUserToggleActive, admin2, admin.ID, url.Values{"active": {"0"}})); !strings.Contains(msg, "最後の有効な管理者") {
		t.Errorf("last-admin deactivate message = %q", msg)
	}

	// 一般ユーザーの無効化と再有効化。
	writerClient := env.loggedIn(studentA)
	expectStatus(t, writerClient.get("/admin/articles"), http.StatusOK)

	expectRedirect(t, env.callUserHandler(env.server.handleUserToggleActive, admUser, studentA.ID, url.Values{"active": {"0"}}), "/admin/users?flash=user_updated")
	if u, err := auth.GetUserByID(env.db, studentA.ID); err != nil || u.IsActive {
		t.Fatalf("studentA after deactivate = %+v (%v)", u, err)
	}
	expectRedirect(t, writerClient.get("/admin/articles"), "/admin/login")
	expectStatus(t, env.newClient().login(studentA.Username, testPassword), http.StatusUnauthorized)

	expectRedirect(t, env.callUserHandler(env.server.handleUserToggleActive, admUser, studentA.ID, url.Values{"active": {"1"}}), "/admin/users?flash=user_updated")
	if u, err := auth.GetUserByID(env.db, studentA.ID); err != nil || !u.IsActive {
		t.Fatalf("studentA after reactivate = %+v (%v)", u, err)
	}
	expectRedirect(t, env.newClient().login(studentA.Username, testPassword), "/admin/articles")
}

// 「引き継ぐ」は記事・ページ・ゴミ箱の記事と、その人の版の履歴・内部コメント・添付資料を引き継ぎ先に移す。引き継いだ後に
// 元の人を削除しても、それらは1件も消えない。画面の文言も記事とページの両方を移すことを伝える。
func TestUserReassignMovesArticlesPagesAndKeepsHistory(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	adm := env.loggedIn(admin)
	post := seedArticle(t, env.db, article.Article{Title: "引き継ぐ記事", Slug: "handover-post", Status: article.StatusDraft, AuthorID: studentA.ID})
	page := seedArticle(t, env.db, article.Article{Title: "引き継ぐページ", Slug: "handover-page", Kind: article.KindPage, Status: article.StatusPublished,
		PublishedAt: ago(time.Hour), AuthorID: studentA.ID})
	trash := seedArticle(t, env.db, article.Article{Title: "ゴミ箱の記事", Slug: "handover-trash", Status: article.StatusDeleted, AuthorID: studentA.ID})
	others := seedArticle(t, env.db, article.Article{Title: "ほかの人の記事", Slug: "others", Status: article.StatusDraft, AuthorID: studentB.ID})
	for _, id := range []string{post, page, trash, others} {
		if _, err := env.db.Exec(`INSERT INTO article_revisions (id, article_id, revision_num, title, content_markdown, author_id)
			VALUES (?, ?, 1, 't', '', ?)`, id+"-r", id, studentA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := env.db.Exec(`INSERT INTO article_comments (id, article_id, user_id, content) VALUES (?, ?, ?, 'note')`, id+"-c", id, studentA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := env.db.Exec(`INSERT INTO attachments (id, article_id, filename, file_path, file_size, mime_type, uploaded_by)
			VALUES (?, ?, 'a.pdf', ?, 1, 'application/pdf', ?)`, id+"-f", id, id+".pdf", studentA.ID); err != nil {
			t.Fatal(err)
		}
	}
	rows := func() int {
		return env.countRows(`SELECT (SELECT COUNT(*) FROM article_revisions) + (SELECT COUNT(*) FROM article_comments) + (SELECT COUNT(*) FROM attachments)`)
	}
	before := rows()

	list := adm.get("/admin/users")
	expectStatus(t, list, http.StatusOK)
	expectContains(t, list.Body, "記事・ページを別の人へ引き継ぐ", "この人の記事・ページをすべて引き継ぎ先に移します。")
	expectRedirect(t, adm.postForm("/admin/users/"+studentA.ID+"/reassign", url.Values{"to_user_id": {chief.ID}}), "/admin/users?flash=user_reassigned")
	for _, id := range []string{post, page, trash} {
		if got := env.mustGetArticle(id).AuthorID; got != chief.ID {
			t.Errorf("author of %s = %q, want %q", id, got, chief.ID)
		}
	}
	if got := env.mustGetArticle(others).AuthorID; got != studentB.ID {
		t.Errorf("another user's article moved to %q", got)
	}
	if n := env.countRows(`SELECT (SELECT COUNT(*) FROM article_revisions WHERE author_id = ?) + (SELECT COUNT(*) FROM article_comments WHERE user_id = ?)
		+ (SELECT COUNT(*) FROM attachments WHERE uploaded_by = ?)`, studentA.ID, studentA.ID, studentA.ID); n != 0 {
		t.Errorf("%d history, comment or attachment rows still belong to the former user", n)
	}
	expectRedirect(t, adm.postForm("/admin/users/"+studentA.ID+"/delete", nil), "/admin/users?flash=user_deleted")
	if got := rows(); got != before {
		t.Errorf("history, comment and attachment rows after deleting the former user = %d, want %d", got, before)
	}
	// 引き継ぎ先の人は、引き継いだ記事・ページを自分の記事として編集できる。
	expectStatus(t, env.loggedIn(chief).get("/admin/articles/"+post+"/edit"), http.StatusOK)
}

// 公開サーバーに接続した PC で、ある人が編集を引き継いでいた（この PC が編集中の印を持つ）記事・ページは、ユーザー管理の
// 「引き継ぐ」で引き継ぎ先の人の「自分の記事」に移り、元の人を削除しても残る。
func TestUserReassignMovesCheckoutsToTheNewUser(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	adm := e.local.loggedIn(admin)
	page := seedArticle(t, e.remote.db, article.Article{Title: "引き継いだページ", Slug: "held-page", Kind: article.KindPage, ContentMarkdown: "本文",
		Status: article.StatusDraft, AuthorID: studentB.ID})
	expectStatus(t, ed.postJSON("/admin/remote/pending/"+page+"/import", nil, nil), http.StatusOK)
	expectOwnList(t, e.local, ed, nil, []string{page})
	expectOwnList(t, e.local, adm, nil, nil)

	expectRedirect(t, adm.postForm("/admin/users/"+chief.ID+"/reassign", url.Values{"to_user_id": {admin.ID}}), "/admin/users?flash=user_reassigned")
	expectRedirect(t, adm.postForm("/admin/users/"+chief.ID+"/delete", nil), "/admin/users?flash=user_deleted")
	expectOwnList(t, e.local, adm, nil, []string{page})
	if got := e.remote.getArticle(page).CheckedOutClient; got != e.local.server.remoteClientID(t.Context()) {
		t.Errorf("server checkout after the reassignment belongs to %q", got)
	}
}
