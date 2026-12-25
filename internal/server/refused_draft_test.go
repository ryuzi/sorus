package server

import (
	"net/http"
	"strings"
	"testing"

	"sorus/internal/article"
	"sorus/internal/i18n"
)

// 自動で送り直す下書き・ゴミ箱の操作も、公開サーバーに断られた（409）なら、つながっても届かない。「自動で同期します」と言わず、件数に数えて
// 理由を出し、画面を開くたびに送り直さない。理由が無くなれば、いつもの「公開サーバーへ反映する」で届く。
func TestDraftRefusedByServerIsShown(t *testing.T) {
	t.Parallel()
	const automatic = "公開サーバーには接続後に自動で同期します"
	for name, tc := range map[string]struct {
		status int
		code   string
		reason string // 空なら、知らせず、自動で送り直す。
	}{
		"waiting proposal":         {http.StatusConflict, syncProposalPendingCode, "確認待ちの変更案が公開サーバーに届いているため、送れませんでした"},
		"same article in the site": {http.StatusConflict, SyncRestoreConflictCode, "同じ記事がすでに公開サーバーにあるため、戻せませんでした"},
		"another conflict":         {http.StatusConflict, "", "公開サーバーで競合が起きました"},
		"unavailable":              {http.StatusServiceUnavailable, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, adm := newCategoryEnv(t)
			fail, calls := remoteArticleFailureProxy(t, e, SyncActionSaveDraft, tc.status, tc.code)
			id := syncedDraft(t, e, adm, "届かない下書き", "refused", article.KindPost)
			fail.Store(true)
			form := articleFormFor("届かない下書き", "refused", actionDraft)
			form.Set("content_markdown", "PC で直した下書き")
			loc := expectRedirect(t, adm.postForm("/admin/articles/"+id, form), "/admin/articles/")
			sent := calls.Load()

			body := adm.get(loc).Body
			if tc.reason == "" {
				expectContains(t, body, automatic)
				expectNotContains(t, body, `id="remote-article-warning"`)
				expectUnsent(t, "not connected", adm, 0)
				fail.Store(false)
				expectStatus(t, adm.get("/admin/articles"), http.StatusOK)
			} else {
				expectFlash(t, loc, "article_sync_draft_local")
				expectNotContains(t, body, automatic)
				warning := between(t, body, `id="remote-article-warning"`, `</section>`)
				if got := choicesIn(t, warning); len(got) != 0 || !strings.Contains(warning, tc.reason) {
					t.Errorf("choices = %q, want none with %q in\n%s", got, tc.reason, warning)
				}
				expectUnsent(t, "refused", adm, 1)
				for range 2 {
					expectStatus(t, adm.get("/admin/articles"), http.StatusOK)
				}
				if n := calls.Load() - sent; n != 0 {
					t.Errorf("opening the list sent the refused draft %d times", n)
				}
				fail.Store(false)
				sendUnsent(t, adm)
			}
			expectUnsent(t, "sent", adm, 0)
			if got := e.remote.mustGetArticle(id); got.ContentMarkdown != "PC で直した下書き" {
				t.Errorf("on the public server: %q", got.ContentMarkdown)
			}
		})
	}

	// ゴミ箱から戻した下書き。公開サーバーには、同じ言語の版がほかにある。
	t.Run("restored from the trash", func(t *testing.T) {
		t.Parallel()
		e, adm := newCategoryEnv(t)
		_, calls := remoteArticleFailureProxy(t, e, SyncActionRestoreArticle, 0, "")
		id := syncedDraft(t, e, adm, "戻す下書き", "restored", article.KindPost)
		expectRedirect(t, adm.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted")
		other := seedArticle(t, e.remote.db, article.Article{Title: "同じ言語の版", Slug: "same-language", Status: article.StatusDraft,
			TranslationGroupID: e.remote.mustGetArticle(id).TranslationGroupID})
		expectRedirect(t, adm.postForm("/admin/articles/"+id+"/restore", nil), "/admin/")
		sent := calls.Load()
		body := adm.get("/admin/articles/" + id + "/edit").Body
		expectNotContains(t, body, automatic)
		expectContains(t, between(t, body, `id="remote-article-warning"`, `</section>`), "同じ記事がすでに公開サーバーにあるため、戻せませんでした")
		expectUnsent(t, "refused", adm, 1)
		expectStatus(t, adm.get("/admin/articles"), http.StatusOK)
		if n := calls.Load() - sent; n != 0 {
			t.Errorf("opening the list sent the refused restore %d times", n)
		}
		if err := e.remote.server.articles.SoftDelete(other); err != nil {
			t.Fatal(err)
		}
		sendUnsent(t, adm)
		expectUnsent(t, "sent", adm, 0)
		expectOnServer(t, e, article.StatusDraft, id)
	})

	t.Run("deleted for good", func(t *testing.T) {
		t.Parallel()
		e, adm := newCategoryEnv(t)
		fail, calls := remoteArticleFailureProxy(t, e, SyncActionPurgeArticle, http.StatusConflict, "")
		id := syncedDraft(t, e, adm, "消す下書き", "purged", article.KindPost)
		expectRedirect(t, adm.postForm("/admin/articles/"+id+"/delete", nil), "/admin/articles?status=deleted")
		fail.Store(true)
		expectRedirect(t, adm.postForm("/admin/articles/"+id+"/purge", nil), "/admin/articles?status=deleted")
		sent := calls.Load()
		expectUnsent(t, "refused", adm, 1)
		expectStatus(t, adm.get("/admin/articles"), http.StatusOK)
		if n := calls.Load() - sent; n != 0 {
			t.Errorf("opening the list sent the refused deletion %d times", n)
		}
		fail.Store(false)
		sendUnsent(t, adm)
		expectUnsent(t, "sent", adm, 0)
		if got := serverCopy(t, e, id); got != "" {
			t.Errorf("on the public server: %s, want it gone", got)
		}
	})
}

// 確認待ちの変更案があって断られた理由は、英語でも、エラーの番号ではなく文で伝える。
func TestWaitingProposalReasonInEnglish(t *testing.T) {
	t.Parallel()
	item := remoteDirtyArticle{Op: remoteArticleSaveDraft, ErrorCode: syncProposalPendingCode, RemoteStatus: http.StatusConflict}
	if got := item.Reason(string(i18n.EN)); !strings.Contains(got, "waiting for review") {
		t.Errorf("reason = %q", got)
	}
}
