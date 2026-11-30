package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"sorus/internal/auth"
	"sorus/internal/mcp"
)

// 同じ記事の変更案は新しい案が前の案を置き換える。公開サーバーから写す案と、PC の AI アプリ（MCP）の案のあいだでも同じにする:
// PC の案が新しければ、古い公開サーバーの案で上書きせず、公開サーバーの案を消す。PC の案が写した案を置き換えたときも、
// 公開サーバーの案を消す（つながらなければ印を残し、次に一覧を読んだときに消し直す）。

func pcAgentProposal(t *testing.T, e *remoteEnv, id, title string) string {
	t.Helper()
	token := issueMCPToken(e.local.loggedIn(chief), "PC のエージェント", "30")
	res := mcpOK(t, e.local, token, "cms_save_draft", map[string]any{"article_id": id, "title": title})
	if res["needs_confirmation"] != true {
		t.Fatalf("PC proposal not staged: %v", res)
	}
	p := loadProposal(t, e.local.db, id)
	if p == nil || p.Remote || p.Changes.Title == nil || *p.Changes.Title != title {
		t.Fatalf("PC proposal = %+v", p)
	}
	return p.ID
}

// 公開サーバーの古い案を PC が写す前に、PC で新しい案を作った: 一覧を読んでも PC の案を上書きせず、公開サーバーの古い案を消す。
func TestRemoteProposalSyncKeepsNewerLocalProposal(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "本文")
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: "rp-old", ArticleID: id, ProposedBy: studentA.ID,
		CreatedAt: time.Now().UTC().Add(-time.Hour).Truncate(time.Second), Changes: mcp.ProposalChanges{Title: newTitle("公開サーバーの古い題")}})
	local := pcAgentProposal(t, e, id, "PC の新しい題")

	expectStatus(t, ed.get("/admin/manuscripts"), http.StatusOK)
	if p := loadProposal(t, e.local.db, id); p == nil || p.ID != local || p.Remote {
		t.Fatalf("newer PC proposal overwritten by the older remote one: %+v", p)
	}
	if e.remote.hasProposal(id) {
		t.Error("older publish server proposal was not dismissed")
	}
	if done, _ := e.local.server.remoteProposalDone(context.Background(), id); done != "" {
		t.Errorf("done mark left: %q", done)
	}
	expectNotContains(t, ed.get("/admin/manuscripts").Body, `id="manuscript-proposals"`)
	if p := loadProposal(t, e.local.db, id); p == nil || p.ID != local {
		t.Errorf("PC proposal lost on second load: %+v", p)
	}
}

// 公開サーバーの案が PC の案より新しければ、今までどおり写して置き換える。
func TestRemoteProposalSyncReplacesOlderLocalProposal(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "本文")
	seedProposalRow(t, e.local.db, mcp.Proposal{ID: "local-old", ArticleID: id, ProposedBy: chief.ID,
		CreatedAt: time.Now().UTC().Add(-time.Hour).Truncate(time.Second), Changes: mcp.ProposalChanges{Title: newTitle("PC の古い題")}})
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: "rp-new", ArticleID: id, ProposedBy: studentA.ID,
		CreatedAt: time.Now().UTC().Truncate(time.Second), Changes: mcp.ProposalChanges{Title: newTitle("公開サーバーの新しい題")}})

	expectStatus(t, ed.get("/admin/manuscripts"), http.StatusOK)
	if p := loadProposal(t, e.local.db, id); p == nil || p.ID != "rp-new" || !p.Remote {
		t.Fatalf("newer remote proposal not mirrored: %+v", p)
	}
	if !e.remote.hasProposal(id) {
		t.Error("mirrored remote proposal was removed from the publish server")
	}
}

// PC の AI アプリの案が、写した公開サーバーの案を置き換えたら、公開サーバーの案を消す。つながらないときは印を残し、
// 次に一覧を読んだときに PC の案を上書きせず、公開サーバーの案を消し直す。
func TestLocalProposalReplacingMirrorDismissesRemote(t *testing.T) {
	e := newPCUXEnv(t, "佐藤", auth.RoleEditor)
	ed := e.local.loggedIn(chief)
	const id = "live-1"
	newLivePair(t, e, id, "公開中の記事", "本文")
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: "rp1", ArticleID: id, ProposedBy: studentA.ID,
		CreatedAt: time.Now().UTC().Truncate(time.Second), Changes: mcp.ProposalChanges{Title: newTitle("公開サーバーの題")}})
	expectStatus(t, ed.get("/admin/manuscripts"), http.StatusOK)
	if p := loadProposal(t, e.local.db, id); p == nil || p.ID != "rp1" || !p.Remote {
		t.Fatalf("not mirrored: %+v", p)
	}

	local := pcAgentProposal(t, e, id, "PC の題")
	if e.remote.hasProposal(id) {
		t.Error("replaced remote proposal still on the publish server")
	}
	if done, _ := e.local.server.remoteProposalDone(context.Background(), id); done != "" {
		t.Errorf("done mark left: %q", done)
	}

	// つながらない間に置き換えたら印を残し、つながったら写し直さずに消す。
	seedProposalRow(t, e.remote.db, mcp.Proposal{ID: "rp2", ArticleID: id, ProposedBy: studentA.ID,
		CreatedAt: time.Now().UTC().Add(time.Second).Truncate(time.Second), Changes: mcp.ProposalChanges{Title: newTitle("公開サーバーの次の題")}})
	expectStatus(t, ed.get("/admin/manuscripts"), http.StatusOK)
	if p := loadProposal(t, e.local.db, id); p == nil || p.ID != "rp2" {
		t.Fatalf("newer remote proposal not mirrored: %+v (local was %s)", p, local)
	}
	cfg := e.local.server.loadRemoteConfig()
	broken := cfg
	broken.URL = "http://127.0.0.1:1"
	if err := e.local.server.saveRemoteConfig(broken); err != nil {
		t.Fatal(err)
	}
	local = pcAgentProposal(t, e, id, "PC の次の題")
	if done, _ := e.local.server.remoteProposalDone(context.Background(), id); done != "rp2" {
		t.Fatalf("done mark while offline = %q", done)
	}
	if !e.remote.hasProposal(id) {
		t.Fatal("publish server proposal removed while offline")
	}
	if err := e.local.server.saveRemoteConfig(cfg); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, ed.get("/admin/manuscripts"), http.StatusOK)
	if p := loadProposal(t, e.local.db, id); p == nil || p.ID != local || p.Remote {
		t.Errorf("PC proposal overwritten after reconnect: %+v", p)
	}
	if e.remote.hasProposal(id) {
		t.Error("publish server proposal not dismissed after reconnect")
	}
}
