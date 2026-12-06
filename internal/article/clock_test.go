package article

import (
	"sync/atomic"
	"testing"
	"time"
)

// WithNow で渡した時計（サーバーの時計）が、保存の更新日時・公開日時、公開一覧の「公開日時を迎えたか」、ゴミ箱への移動・
// 戻し・30日後の削除のすべてに使われること。実時間（time.Now）が混ざると、時計を進めた試験と画面の表示が食い違う。
func TestServiceClockDrivesSaveListTrashAndPurge(t *testing.T) {
	db := openDB(t, ":memory:")
	start := time.Date(2031, 4, 1, 9, 0, 0, 0, time.UTC)
	var now atomic.Int64
	now.Store(start.UnixNano())
	clock := func() time.Time { return time.Unix(0, now.Load()).UTC() }
	s := NewService(db, WithNow(clock))

	a := newArticle("未来の時計", "future-clock", "本文")
	a.Status = StatusPublished
	mustSave(t, s, a)
	if !a.UpdatedAt.Equal(start) || a.PublishedAt == nil || !a.PublishedAt.Equal(start) {
		t.Fatalf("saved UpdatedAt = %v, PublishedAt = %v, want both %v (the injected clock)", a.UpdatedAt, a.PublishedAt, start)
	}

	// 実時間ではまだ先の公開日時でも、サーバーの時計で迎えていれば公開一覧に出る。
	list, err := s.ListPublished(10, 0)
	if err != nil {
		t.Fatalf("ListPublished: %v", err)
	}
	if len(list) != 1 || list[0].ID != a.ID {
		t.Fatalf("ListPublished = %v, want [%s] (published at the injected clock's now)", ids(list), a.ID)
	}

	trashedAt := start.Add(time.Hour)
	now.Store(trashedAt.UnixNano())
	if err := s.SoftDelete(a.ID); err != nil {
		t.Fatalf("SoftDelete: %v", err)
	}
	if got := mustGet(t, s, a.ID).UpdatedAt; !got.Equal(trashedAt) {
		t.Fatalf("trashed UpdatedAt = %v, want %v", got, trashedAt)
	}

	restoredAt := trashedAt.Add(time.Hour)
	now.Store(restoredAt.UnixNano())
	if err := s.RestoreFromTrash(a.ID); err != nil {
		t.Fatalf("RestoreFromTrash: %v", err)
	}
	if got := mustGet(t, s, a.ID); got.Status != StatusDraft || !got.UpdatedAt.Equal(restoredAt) {
		t.Fatalf("restored = %s at %v, want draft at %v", got.Status, got.UpdatedAt, restoredAt)
	}

	if err := s.SoftDelete(a.ID); err != nil {
		t.Fatalf("SoftDelete again: %v", err)
	}
	// ゴミ箱に入れた直後は消さず、サーバーの時計で保存期間を過ぎたら消す。
	if res, err := s.PurgeExpiredTrash(TrashRetention); err != nil || len(res.IDs) != 0 {
		t.Fatalf("PurgeExpiredTrash right after trashing = %v, %v; want nothing purged", res.IDs, err)
	}
	now.Store(restoredAt.Add(TrashRetention + time.Minute).UnixNano())
	if res, err := s.PurgeExpiredTrash(TrashRetention); err != nil || len(res.IDs) != 1 || res.IDs[0] != a.ID {
		t.Fatalf("PurgeExpiredTrash after the retention = %v, %v; want [%s]", res.IDs, err, a.ID)
	}
}
