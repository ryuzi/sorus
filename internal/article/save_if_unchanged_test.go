package article

import (
	"errors"
	"testing"
	"time"
)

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
	if err := s.SaveIfUnchanged(&stale, read.Status, read.UpdatedAt); !errors.Is(err, ErrChanged) {
		t.Fatalf("save over a published article: err = %v, want ErrChanged", err)
	}
	if got := mustGet(t, s, draft.ID); got.Status != StatusPublished || got.ContentMarkdown != "公開した本文" {
		t.Errorf("after the refused save = %s %q, want the published article", got.Status, got.ContentMarkdown)
	}

	// 状態が同じでも、更新日時が違えば（別の保存が入った）断る。
	current := mustGet(t, s, draft.ID)
	if err := s.SaveIfUnchanged(current, current.Status, current.UpdatedAt.Add(-time.Second)); !errors.Is(err, ErrChanged) {
		t.Errorf("stale updated_at: err = %v, want ErrChanged", err)
	}
	// 読んだときのままなら Save と同じく保存する。
	current.Title = "公開中の題"
	if err := s.SaveIfUnchanged(current, current.Status, current.UpdatedAt); err != nil {
		t.Fatalf("unchanged article: %v", err)
	}
	if got := mustGet(t, s, draft.ID); got.Title != "公開中の題" || got.Status != StatusPublished {
		t.Errorf("after the save = %+v", got)
	}
	// 無い記事は作らない。
	missing := newArticle("無い記事", "missing", "")
	missing.ID = "missing-id"
	if err := s.SaveIfUnchanged(missing, StatusDraft, time.Now()); !errors.Is(err, ErrChanged) {
		t.Errorf("missing article: err = %v, want ErrChanged", err)
	}
	var n int
	if err := db.Get(&n, `SELECT COUNT(*) FROM articles WHERE id = 'missing-id'`); err != nil || n != 0 {
		t.Errorf("a missing article was created: %d, %v", n, err)
	}
}
