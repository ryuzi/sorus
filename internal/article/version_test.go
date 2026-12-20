package article

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"sorus/internal/auth"
	"sorus/internal/database"
)

func TestMigrateV19ArticleVersionsAndUserActivity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   string
		version int64
		editor  string
		active  bool
	}{
		{name: "v19 defaults", version: 1, active: true},
		{name: "partially migrated", setup: `ALTER TABLE articles ADD COLUMN version INTEGER NOT NULL DEFAULT 1;
			UPDATE articles SET version = 7`, version: 7, active: true},
		{name: "existing editor and inactive user", setup: `ALTER TABLE articles ADD COLUMN last_edited_by TEXT NOT NULL DEFAULT '';
			ALTER TABLE users ADD COLUMN is_active INTEGER NOT NULL DEFAULT 1;
			UPDATE articles SET last_edited_by = 'known-editor';
			UPDATE users SET is_active = 0`, version: 1, editor: "known-editor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := database.Connect(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			if err := database.MigrateTo(db, 19); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`INSERT INTO users(id, username, password_hash, role) VALUES ('author', 'author', 'hash', 'writer');
				INSERT INTO categories(id, name, slug) VALUES (1, 'General', 'general');
				INSERT INTO articles(id, title, slug, author_id, category_id) VALUES ('old', 'Old article', 'old', 'author', 1)`); err != nil {
				t.Fatal(err)
			}
			if tc.setup != "" {
				if _, err := db.Exec(tc.setup); err != nil {
					t.Fatal(err)
				}
			}
			if err := database.MigrateTo(db, 20); err != nil {
				t.Fatal(err)
			}
			a := mustGet(t, NewService(db), "old")
			if a.Version != tc.version || a.LastEditedBy != tc.editor || a.AuthorID != "author" {
				t.Errorf("migrated article: version=%d editor=%q author=%q", a.Version, a.LastEditedBy, a.AuthorID)
			}
			var active bool
			if err := db.Get(&active, "SELECT is_active FROM users WHERE id = 'author'"); err != nil || active != tc.active {
				t.Errorf("is_active = %v, %v; want %v", active, err, tc.active)
			}
		})
	}
}

func TestArticleSaveVersionAndEditor(t *testing.T) {
	s, _ := newTestService(t)
	a := newArticle("Article", "article", "first")
	a.Version = 99
	if err := s.Create(a); err != nil {
		t.Fatal(err)
	}
	check := func(a *Article, version int64, editor string) {
		t.Helper()
		if a.Version != version || a.LastEditedBy != editor || a.AuthorID != testAuthorID {
			t.Fatalf("version=%d editor=%q author=%q, want %d %q %q", a.Version, a.LastEditedBy, a.AuthorID, version, editor, testAuthorID)
		}
	}
	check(a, 1, testAuthorID)
	check(mustGet(t, s, a.ID), 1, testAuthorID)

	a.AuthorID, a.LastEditedBy, a.Version = "different-author", "editor", 42
	mustSave(t, s, a)
	check(a, 2, "editor")
	read := mustGet(t, s, a.ID)
	check(read, 2, "editor")

	a.LastEditedBy = "reviewer"
	if err := s.SaveIfUnchanged(a, read, nil); err != nil {
		t.Fatal(err)
	}
	check(a, 3, "reviewer")
	read = mustGet(t, s, a.ID)
	check(read, 3, "reviewer")

	a.AuthorID, a.LastEditedBy = "different-author", "sync-editor"
	err := s.SaveTransfer(t.Context(), a, read, true, nil, func(_ context.Context, _ *sqlx.Conn, saved *Article) error {
		check(saved, 4, "sync-editor")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	check(a, 4, "sync-editor")
	check(mustGet(t, s, a.ID), 4, "sync-editor")
}

func TestReassignAuthorIncludesTrash(t *testing.T) {
	s, db := newTestService(t)
	if _, err := db.Exec(`INSERT INTO users(id, username, password_hash, role) VALUES ('next', 'next', 'hash', 'writer')`); err != nil {
		t.Fatal(err)
	}
	draft := newArticle("Draft", "draft", "")
	draft.LastEditedBy = "editor"
	mustSave(t, s, draft)
	trash := mustSave(t, s, newArticle("Trash", "trash", ""))
	if err := s.SoftDelete(trash.ID); err != nil {
		t.Fatal(err)
	}
	trash = mustGet(t, s, trash.ID)
	other := newArticle("Other", "other", "")
	other.AuthorID = "next"
	mustSave(t, s, other)

	if err := s.ReassignAuthor(t.Context(), testAuthorID, "missing", nil); err == nil {
		t.Fatal("reassignment to an unknown user succeeded")
	}
	for _, a := range []*Article{draft, trash} {
		got := mustGet(t, s, a.ID)
		if got.AuthorID != testAuthorID || got.Version != a.Version {
			t.Fatalf("failed reassignment changed %q: author=%q version=%d", a.ID, got.AuthorID, got.Version)
		}
	}
	if err := s.ReassignAuthor(t.Context(), testAuthorID, "next", nil); err != nil {
		t.Fatal(err)
	}
	for _, a := range []*Article{draft, trash} {
		got := mustGet(t, s, a.ID)
		if got.AuthorID != "next" || got.Version != a.Version+1 || got.Status != a.Status ||
			!got.UpdatedAt.Equal(a.UpdatedAt) || got.LastEditedBy != a.LastEditedBy {
			t.Errorf("reassigned %q: %+v", a.ID, got)
		}
	}
	if got := mustGet(t, s, other.ID); got.Version != other.Version || got.AuthorID != other.AuthorID {
		t.Errorf("unrelated article changed: %+v", got)
	}
	if err := s.SaveIfUnchanged(draft, draft, nil); !errors.Is(err, ErrChanged) {
		t.Errorf("save after ownership change: got %v, want ErrChanged", err)
	}
}

// 引き継ぎは記事・ページ・ゴミ箱の記事の作成者に加えて、その人の版の履歴・内部コメント・添付資料（ほかの人の記事に残したもの
// も含む）を、同じトランザクションで引き継ぎ先に移す。引き継いだ後に元の人を削除しても、外部キーの ON DELETE CASCADE で
// 1件も消えない。途中で失敗したら（inTx が断ったら）何も移さない。
func TestReassignAuthorKeepsHistoryCommentsAndAttachments(t *testing.T) {
	s, db := newTestService(t)
	if _, err := db.Exec(`INSERT INTO users(id, username, password_hash, role) VALUES
		('next', 'next', 'hash', 'writer'), ('other', 'other', 'hash', 'writer'), ('boss', 'boss', 'hash', 'admin')`); err != nil {
		t.Fatal(err)
	}
	post := mustSave(t, s, newArticle("Post", "post", ""))
	page := newArticle("Page", "page", "")
	page.Kind = KindPage
	mustSave(t, s, page)
	trash := mustSave(t, s, newArticle("Trash", "trash", ""))
	if err := s.SoftDelete(trash.ID); err != nil {
		t.Fatal(err)
	}
	others := newArticle("Others", "others", "")
	others.AuthorID = "other"
	mustSave(t, s, others)
	for i, a := range []*Article{post, page, trash, others} {
		if _, err := db.Exec(`INSERT INTO article_revisions (id, article_id, revision_num, title, content_markdown, author_id)
			VALUES (?, ?, 1, ?, '', ?), (?, ?, 2, ?, '', 'other')`, a.ID+"-r1", a.ID, a.Title, testAuthorID, a.ID+"-r2", a.ID, a.Title); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO article_comments (id, article_id, user_id, content) VALUES (?, ?, ?, 'note'), (?, ?, 'other', 'note')`,
			a.ID+"-c1", a.ID, testAuthorID, a.ID+"-c2", a.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO attachments (id, article_id, filename, file_path, file_size, mime_type, uploaded_by)
			VALUES (?, ?, 'a.pdf', ?, 1, 'application/pdf', ?)`, a.ID+"-f", a.ID, a.ID+"-"+string(rune('a'+i))+".pdf", testAuthorID); err != nil {
			t.Fatal(err)
		}
	}
	counts := func() [3]int {
		t.Helper()
		var n [3]int
		for i, table := range []string{"article_revisions", "article_comments", "attachments"} {
			if err := db.Get(&n[i], `SELECT COUNT(*) FROM `+table); err != nil {
				t.Fatal(err)
			}
		}
		return n
	}
	owned := func(user string) [4]int {
		t.Helper()
		var n [4]int
		for i, q := range []string{`SELECT COUNT(*) FROM articles WHERE author_id = ?`, `SELECT COUNT(*) FROM article_revisions WHERE author_id = ?`,
			`SELECT COUNT(*) FROM article_comments WHERE user_id = ?`, `SELECT COUNT(*) FROM attachments WHERE uploaded_by = ?`} {
			if err := db.Get(&n[i], q, user); err != nil {
				t.Fatal(err)
			}
		}
		return n
	}
	before := counts()

	refused := errors.New("refused")
	if err := s.ReassignAuthor(t.Context(), testAuthorID, "next", func(context.Context, *sqlx.Conn, time.Time) error { return refused }); !errors.Is(err, refused) {
		t.Fatalf("reassign with a failing hook: %v", err)
	}
	if got := owned(testAuthorID); got != [4]int{3, 4, 4, 4} {
		t.Fatalf("a failed reassignment moved rows: %v", got)
	}

	called := false
	if err := s.ReassignAuthor(t.Context(), testAuthorID, "next", func(context.Context, *sqlx.Conn, time.Time) error { called = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Error("reassign did not run the hook in its transaction")
	}
	if got := owned(testAuthorID); got != [4]int{} {
		t.Errorf("rows left with the former user: %v", got)
	}
	if got := owned("next"); got != [4]int{3, 4, 4, 4} {
		t.Errorf("rows moved to the new user: %v (articles, revisions, comments, attachments)", got)
	}
	for _, a := range []*Article{post, page, trash} {
		if got := mustGet(t, s, a.ID); got.AuthorID != "next" || got.Kind != a.Kind {
			t.Errorf("article %q after reassignment: author %q kind %q", a.Title, got.AuthorID, got.Kind)
		}
	}
	if got := mustGet(t, s, others.ID); got.AuthorID != "other" {
		t.Errorf("another user's article changed author: %q", got.AuthorID)
	}

	if err := auth.DeleteUser(db, "boss", testAuthorID); err != nil {
		t.Fatalf("delete the former user: %v", err)
	}
	if got := counts(); got != before {
		t.Errorf("rows after deleting the former user = %v, want %v (revisions, comments, attachments)", got, before)
	}
}
