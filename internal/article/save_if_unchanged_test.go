package article

import (
	"context"
	"errors"
	"testing"
	"time"
)

// 2 回の保存が同じ updated_at で記録された場合でも、古い読み取りからは保存できない。
func TestConditionalSaveWithIdenticalTimestamps(t *testing.T) {
	for _, transfer := range []bool{false, true} {
		name := "SaveIfUnchanged"
		if transfer {
			name = "SaveTransfer"
		}
		t.Run(name, func(t *testing.T) {
			s, db := newTestService(t)
			a := mustSave(t, s, newArticle("Original", "article", "first"))
			stale := *a
			a.ContentMarkdown = "second"
			mustSave(t, s, a)
			if _, err := db.Exec("UPDATE articles SET updated_at = ? WHERE id = ?", stale.UpdatedAt, a.ID); err != nil {
				t.Fatal(err)
			}
			next := stale
			var err error
			if transfer {
				err = s.SaveTransfer(t.Context(), &next, &stale, true, nil, nil)
			} else {
				err = s.SaveIfUnchanged(&next, &stale, nil)
			}
			if !errors.Is(err, ErrChanged) {
				t.Fatalf("save from older version with identical timestamp: got %v, want ErrChanged", err)
			}
			if got := mustGet(t, s, a.ID); got.ContentMarkdown != "second" {
				t.Fatalf("stored content = %q, want second", got.ContentMarkdown)
			}
		})
	}
}

// SaveIfUnchanged は、保存済みの記事の状態と更新日時が読み込んだときと同じときだけ保存する。確かめと保存は同じ書き込みの中で
// 行い、違えば（記事が無いときも）何も変えずに ErrChanged を返す。
func TestSaveIfUnchanged(t *testing.T) {
	s, db := newTestService(t)
	draft := mustSave(t, s, newArticle("下書き", "draft", "前の本文"))
	read := mustGet(t, s, draft.ID)

	// 読んだ後に、同じ記事が公開された（管理画面での公開など）。
	published := mustGet(t, s, draft.ID)
	published.Status = StatusPublished
	published.ContentMarkdown = "公開した本文"
	time.Sleep(time.Millisecond)
	mustSave(t, s, published)

	stale := *read
	stale.ContentMarkdown = "古い下書きからの保存"
	if err := s.SaveIfUnchanged(&stale, read, nil); !errors.Is(err, ErrChanged) {
		t.Fatalf("save over a published article: err = %v, want ErrChanged", err)
	}
	if got := mustGet(t, s, draft.ID); got.Status != StatusPublished || got.ContentMarkdown != "公開した本文" {
		t.Errorf("after the refused save = %s %q, want the published article", got.Status, got.ContentMarkdown)
	}

	// 状態が同じでも、更新日時が違えば（別の保存が入った）断る。
	current := mustGet(t, s, draft.ID)
	older := *current
	older.UpdatedAt = current.UpdatedAt.Add(-time.Second)
	if err := s.SaveIfUnchanged(current, &older, nil); !errors.Is(err, ErrChanged) {
		t.Errorf("stale updated_at: err = %v, want ErrChanged", err)
	}
	// 読んだときのままなら Save と同じく保存する。
	current.Title = "公開中の題"
	if err := s.SaveIfUnchanged(current, mustGet(t, s, draft.ID), nil); err != nil {
		t.Fatalf("unchanged article: %v", err)
	}
	if got := mustGet(t, s, draft.ID); got.Title != "公開中の題" || got.Status != StatusPublished {
		t.Errorf("after the save = %+v", got)
	}
	// 無い記事は作らない。
	missing := newArticle("無い記事", "missing", "")
	missing.ID = "missing-id"
	if err := s.SaveIfUnchanged(missing, missing, nil); !errors.Is(err, ErrChanged) {
		t.Errorf("missing article: err = %v, want ErrChanged", err)
	}
	var n int
	if err := db.Get(&n, `SELECT COUNT(*) FROM articles WHERE id = 'missing-id'`); err != nil || n != 0 {
		t.Errorf("a missing article was created: %d, %v", n, err)
	}
}

// 原文の保存は翻訳の更新日時を変えずに要更新の印を立てる。印が立つ前に読んだ翻訳の保存は、その印を上書きして消さずに ErrChanged を返す。
func TestSaveIfUnchangedKeepsAnOutdatedMarkSetAfterTheRead(t *testing.T) {
	s, _ := newTestService(t)
	ctx := context.Background()
	ja := mustSave(t, s, newArticle("原文", "source", "本文"))
	enArt := newArticle("Translation", "translation", "Body")
	enArt.Lang, enArt.TranslationGroupID = "en", ja.TranslationGroupID
	en := mustSave(t, s, enArt)
	read := mustGet(t, s, en.ID)

	if err := s.MarkTranslationsOutdated(ctx, ja.TranslationGroupID, ja.ID); err != nil {
		t.Fatal(err)
	}
	next := *read
	next.Excerpt = "Summary"
	if err := s.SaveIfUnchanged(&next, read, nil); !errors.Is(err, ErrChanged) {
		t.Fatalf("save of a translation read before the outdated mark: err = %v, want ErrChanged", err)
	}
	if got := mustGet(t, s, en.ID); !got.IsOutdated || got.Excerpt != "" {
		t.Errorf("after the refused save: outdated=%v excerpt=%q, want the mark kept and nothing saved", got.IsOutdated, got.Excerpt)
	}
	// 印の立った版を読み直せば保存できる。
	reread := mustGet(t, s, en.ID)
	next = *reread
	next.Excerpt = "Summary"
	if err := s.SaveIfUnchanged(&next, reread, nil); err != nil {
		t.Fatal(err)
	}
	if got := mustGet(t, s, en.ID); !got.IsOutdated || got.Excerpt != "Summary" {
		t.Errorf("after the save: outdated=%v excerpt=%q", got.IsOutdated, got.Excerpt)
	}
}

// 保存（SaveIfUnchanged・Save）は編集ロックの列を書き換えない。ロックを獲得・解除する前に読んだ記事を保存しても、
// その後に付いた・外れたロックを古い値で巻き戻さず、保存後の a には保存済みのロックの列を写す。
func TestSaveDoesNotWriteBackStaleLock(t *testing.T) {
	s, db := newTestService(t)
	a := mustSave(t, s, newArticle("ロック", "lock", "本文"))
	read := mustGet(t, s, a.ID)
	if read.LockedBy != nil {
		t.Fatalf("new article locked_by = %v, want nil", *read.LockedBy)
	}

	// 読んだ後に、編集ロックが付いた（lock.Locker.Acquire と同じ列の更新）。
	lockedAt := time.Now().UTC().Truncate(time.Second)
	if _, err := db.Exec(`UPDATE articles SET locked_by = ?, locked_at = ? WHERE id = ?`, testAuthorID, lockedAt, a.ID); err != nil {
		t.Fatal(err)
	}
	next := *read
	next.ContentMarkdown = "ロック中の保存"
	if err := s.SaveIfUnchanged(&next, read, nil); err != nil {
		t.Fatalf("SaveIfUnchanged: %v", err)
	}
	got := mustGet(t, s, a.ID)
	if got.LockedBy == nil || *got.LockedBy != testAuthorID || got.LockedAt == nil || !got.LockedAt.Equal(lockedAt) {
		t.Fatalf("stored lock after save from a pre-lock read = (%v, %v), want (%s, %v)", got.LockedBy, got.LockedAt, testAuthorID, lockedAt)
	}
	if next.LockedBy == nil || *next.LockedBy != testAuthorID {
		t.Fatalf("saved article LockedBy = %v, want the stored lock holder", next.LockedBy)
	}

	// ロックが外れた後に、ロック中に読んだ記事を保存しても、外したロックを戻さない。
	lockedRead := mustGet(t, s, a.ID)
	if _, err := db.Exec(`UPDATE articles SET locked_by = NULL, locked_at = NULL WHERE id = ?`, a.ID); err != nil {
		t.Fatal(err)
	}
	again := *lockedRead
	again.ContentMarkdown = "解除後の保存"
	if err := s.Save(&again); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got := mustGet(t, s, a.ID); got.LockedBy != nil || got.LockedAt != nil || got.ContentMarkdown != "解除後の保存" {
		t.Fatalf("stored article after save from a locked read = locked_by %v locked_at %v content %q, want unlocked", got.LockedBy, got.LockedAt, got.ContentMarkdown)
	}
}
