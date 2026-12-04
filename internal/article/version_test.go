package article

import (
	"context"
	"errors"
	"testing"

	"github.com/jmoiron/sqlx"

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

	if err := s.ReassignAuthor(t.Context(), testAuthorID, "missing"); err == nil {
		t.Fatal("reassignment to an unknown user succeeded")
	}
	for _, a := range []*Article{draft, trash} {
		got := mustGet(t, s, a.ID)
		if got.AuthorID != testAuthorID || got.Version != a.Version {
			t.Fatalf("failed reassignment changed %q: author=%q version=%d", a.ID, got.AuthorID, got.Version)
		}
	}
	if err := s.ReassignAuthor(t.Context(), testAuthorID, "next"); err != nil {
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
