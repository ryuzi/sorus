package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
)

// 公開サーバーの記事にほかの人や AI アプリの確認待ちの変更案があって提出を断られた（409 proposal_pending）ときは、通信の
// 失敗（502）にせず、案が片付くまで送れないことをこの PC の表示言語の文で 409 のまま伝える。どちらの記事も先の案も変えない。
func TestRemoteSubmitProposalPendingStaysConflict(t *testing.T) {
	t.Parallel()
	e := newPCUXEnv(t, "花子", auth.RoleWriter)
	id := seedArticle(t, e.remote.db, article.Article{Title: "公開元記事", Slug: "pending-proposal", ContentMarkdown: "公開本文",
		Status: article.StatusPublished, PublishedAt: ago(time.Hour), AuthorID: studentA.ID})
	w := e.local.loggedIn(studentA)
	expectStatus(t, w.postJSON("/admin/remote/published/"+id+"/import", nil, nil), http.StatusOK)
	e.remote.seedProposal(id, "ai-proposal", mcp.ProposalChanges{Title: strPtr("AI の題")})
	local := e.local.mustGetArticle(id)
	remote := e.remote.getArticle(id)

	submit := func() (code, message string) {
		t.Helper()
		res := w.postJSON("/admin/remote/articles/"+id+"/submit", nil, nil)
		expectStatus(t, res, http.StatusConflict)
		var out struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal([]byte(res.Body), &out); err != nil {
			t.Fatalf("decode %s: %v", res.Body, err)
		}
		return out.Code, out.Message
	}
	if code, msg := submit(); code != syncProposalPendingCode || !strings.Contains(msg, "確認待ちの変更案") {
		t.Errorf("ja response = %q %q, want %s with the pending proposal message", code, msg, syncProposalPendingCode)
	}
	w.useEnglish()
	if code, msg := submit(); code != syncProposalPendingCode || !strings.Contains(msg, "waiting for review") || strings.ContainsRune(msg, 'の') {
		t.Errorf("en response = %q %q, want %s in English", code, msg, syncProposalPendingCode)
	}

	if p, err := mcp.LoadProposal(t.Context(), e.remote.db, id); err != nil || p == nil || p.ID != "ai-proposal" {
		t.Fatalf("pending proposal = %+v, %v, want ai-proposal kept", p, err)
	}
	if got := e.remote.getArticle(id); got.Title != remote.Title || got.ContentMarkdown != remote.ContentMarkdown || !got.UpdatedAt.Equal(remote.UpdatedAt) {
		t.Fatalf("remote article changed: %+v", got)
	}
	if got := e.local.mustGetArticle(id); got.Version != local.Version || got.ContentMarkdown != local.ContentMarkdown {
		t.Fatalf("local article changed: version %d content %q", got.Version, got.ContentMarkdown)
	}
}
