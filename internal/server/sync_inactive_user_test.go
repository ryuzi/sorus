package server

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"sorus/internal/auth"
)

// 無効にされた同期ユーザー（is_active = 0）は、記事を書き換える操作だけでなく、読み取り（fetch_pending など）や
// 管理（set_site_access・list_tokens など）を含むすべての action を、処理に入る前に 403 で断る。
func TestSyncDeactivatedUserRejectedForEveryAction(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	tok := env.token("管理者", auth.RoleAdmin)
	// 初めての書き込みで同期ユーザーが作られる。無効にする前は読み取りもできる。
	expectSyncStatus(t, env.call(tok, submitRequest(SyncArticle{Title: "下書き", ContentMarkdown: "本文"})), http.StatusOK)
	expectSyncStatus(t, env.call(tok, SyncRequest{Action: SyncActionFetchPending}), http.StatusOK)

	if res, err := env.db.Exec(`UPDATE users SET is_active = 0 WHERE id LIKE 'sync-tok-%'`); err != nil {
		t.Fatal(err)
	} else if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("deactivated %d users, want 1", n)
	}

	for _, action := range slices.Sorted(maps.Keys(syncPermissions)) {
		rec := env.call(tok, SyncRequest{Action: action, ArticleID: "any"})
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "無効にされています") {
			t.Errorf("%s by deactivated user = %d %s, want 403 (user deactivated)", action, rec.Code, rec.Body)
		}
	}
}

// まだ同期ユーザーが作られていない（初めて使う）有効なトークンは、無効の確認で断らない。
func TestSyncActiveCheckAllowsFirstUse(t *testing.T) {
	t.Parallel()
	env := newSyncEnv(t)
	tok := env.token("編集者", auth.RoleEditor)
	expectSyncStatus(t, env.call(tok, SyncRequest{Action: SyncActionFetchPending}), http.StatusOK)
}
