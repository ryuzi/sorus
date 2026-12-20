package article

import (
	"slices"
	"testing"
)

// EmptyTrashOf は渡した記事のうちゴミ箱にあるものだけを消す。渡していないゴミ箱の記事・ゴミ箱に無い記事・無い記事は消さない。
func TestEmptyTrashOfOnlyListed(t *testing.T) {
	s, _ := newTestService(t)
	listed := mustSave(t, s, newArticle("Listed", "listed", ""))
	unlisted := mustSave(t, s, newArticle("Unlisted", "unlisted", ""))
	live := mustSave(t, s, newArticle("Live", "live", ""))
	for _, a := range []*Article{listed, unlisted} {
		if err := s.SoftDelete(a.ID); err != nil {
			t.Fatal(err)
		}
	}
	res, err := s.EmptyTrashOf([]string{listed.ID, live.ID, "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.IDs, []string{listed.ID}) {
		t.Fatalf("purged = %v, want only %s", res.IDs, listed.ID)
	}
	if _, err := s.GetByID(listed.ID); err == nil {
		t.Error("the listed trashed article is still there")
	}
	for _, a := range []*Article{unlisted, live} {
		if _, err := s.GetByID(a.ID); err != nil {
			t.Errorf("%s was purged: %v", a.Title, err)
		}
	}
	if res, err := s.EmptyTrashOf(nil); err != nil || len(res.IDs) != 0 {
		t.Errorf("empty list purged %v, %v", res.IDs, err)
	}
}
