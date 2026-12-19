package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/mcp"
)

// 公開サーバーの resolve_proposal が、確かめてから書き込むまでの間の変化（別の保存・編集中の印・案の置き換え・ゴミ箱）を、
// 記事の書き込みと同じトランザクションの中で確かめることを、間に割り込みを入れて確かめる。

// interleave は変更案の取り込みで、版を確かめてから書き込みを始めるまでの間に before を、コミットの直後に after を呼ぶ（nil は何もしない）。
func interleave(t *testing.T, before, after func()) {
	t.Helper()
	oldBefore, oldAfter := beforeProposalWrite, afterProposalWrite
	onCleanup(t, func() { beforeProposalWrite, afterProposalWrite = oldBefore, oldAfter })
	beforeProposalWrite = func(string) {
		if before != nil {
			before()
		}
	}
	afterProposalWrite = func(string) {
		if after != nil {
			after()
		}
	}
}

// revisionsOf は公開サーバーの記事 id の版の履歴を古い順に返す。
func (e *syncEnv) revisionsOf(id string) []storedRevision {
	e.t.Helper()
	var revs []storedRevision
	if err := e.db.Select(&revs, `SELECT title, content_markdown, comment, author_id FROM article_revisions
		WHERE article_id = ? ORDER BY revision_num`, id); err != nil {
		e.t.Fatal(err)
	}
	return revs
}

// 版を確かめた直後・書き込む前に、同じ時刻のまま別の本文が保存されても（状態・更新日時・要更新の印はどれも同じ）、書き込みの
// トランザクションの中で保存済みの行から版を計算し直して断る。タイトルだけの案でも、読み込み済みの全文で別の本文を上書きしない。
func TestSyncResolveProposalRechecksVersionInTransaction(t *testing.T) {
	r := newSyncEnv(t)
	id := seedArticle(t, r.db, article.Article{Title: "公開中", Slug: "live", ContentMarkdown: "最初の本文", Status: article.StatusPublished})
	r.seedProposal(id, "rp1", mcp.ProposalChanges{Title: newTitle("AI の題")})
	tok := r.token("佐藤", auth.RoleEditor)
	shown := r.fetchProposal(tok, id)

	at := r.getArticle(id).UpdatedAt
	interleave(t, func() {
		if _, err := r.db.Exec(`UPDATE articles SET content_markdown = ?, updated_at = ? WHERE id = ?`, "割り込んだ本文", at, id); err != nil {
			t.Fatal(err)
		}
	}, nil)
	code, body := r.resolve(tok, id, SyncProposalAccept, "rp1", shown.Version)
	if code != http.StatusConflict {
		t.Fatalf("accept after an interleaved save = %d %s", code, body)
	}
	var sc SyncConflictResponse
	if err := json.Unmarshal([]byte(body), &sc); err != nil || sc.Code != SyncConflictCode || sc.Article.ContentMarkdown != "割り込んだ本文" {
		t.Errorf("conflict body = %+v, %v", sc, err)
	}
	if a := r.getArticle(id); a.Title != "公開中" || a.ContentMarkdown != "割り込んだ本文" || !r.hasProposal(id) || len(r.revisionsOf(id)) != 0 {
		t.Errorf("interleaved save was overwritten or the proposal dropped: %+v (proposal %v, revisions %d)", a, r.hasProposal(id), len(r.revisionsOf(id)))
	}
}

// 応答の記事は、取り込んだトランザクションで書いた記事（採用した版）。コミットの直後に同じ招待で別の保存が入っても、
// その後の編集を採用した案として返さない。
func TestSyncResolveProposalRespondsWithWrittenArticle(t *testing.T) {
	r := newSyncEnv(t)
	id := seedArticle(t, r.db, article.Article{Title: "公開中", Slug: "live", ContentMarkdown: "本文", Status: article.StatusPublished})
	r.seedProposal(id, "rp1", mcp.ProposalChanges{Title: newTitle("AI の題")})
	tok := r.token("佐藤", auth.RoleEditor)
	version := r.fetchProposal(tok, id).Version

	var written time.Time
	interleave(t, nil, func() {
		written = r.getArticle(id).UpdatedAt
		if _, err := r.db.Exec(`UPDATE articles SET title = ?, content_markdown = ?, updated_at = ? WHERE id = ?`,
			"後から直した題", "後から直した本文", written.Add(time.Minute), id); err != nil {
			t.Fatal(err)
		}
	})
	code, body := r.resolve(tok, id, SyncProposalAccept, "rp1", version)
	if code != http.StatusOK {
		t.Fatalf("accept = %d %s", code, body)
	}
	var out SyncResolveProposalResponse
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	if got := out.Article; got.Title != "AI の題" || got.ContentMarkdown != "本文" || !got.UpdatedAt.Equal(written) ||
		got.Category == "" || got.AuthorName == "" || got.PendingProposal != nil {
		t.Errorf("response = %+v, want the written article (updated_at %v)", got, written)
	}
}

// 版を確かめた後に、同じ招待の別の PC が編集中の印を付けたら、書き込みのトランザクションの中で印を読み直して反映しない
// （印は記事の更新日時を変えないため、版では見分けられない）。
func TestSyncResolveProposalRechecksCheckoutInTransaction(t *testing.T) {
	r := newSyncEnv(t)
	id := seedArticle(t, r.db, article.Article{Title: "公開中", Slug: "live", ContentMarkdown: "本文", Status: article.StatusPublished})
	r.seedProposal(id, "rp1", mcp.ProposalChanges{Title: newTitle("AI の題")})
	tok := r.token("佐藤", auth.RoleEditor)
	version := r.fetchProposal(tok, id).Version

	interleave(t, func() {
		if err := r.server.articles.SetCheckout(context.Background(), id, "佐藤", "pc-2", time.Now()); err != nil {
			t.Fatal(err)
		}
	}, nil)
	rec := r.call(tok, SyncRequest{Action: SyncActionResolveProposal, ArticleID: id, ProposalAction: SyncProposalAccept,
		ProposalID: "rp1", BaseVersion: version, ClientID: "pc-1"})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), SyncCheckedOutCode) || !strings.Contains(rec.Body.String(), "別の PC") {
		t.Fatalf("accept while another PC checked out = %d %s", rec.Code, rec.Body)
	}
	if a := r.getArticle(id); a.Title != "公開中" || !r.hasProposal(id) {
		t.Errorf("accept applied despite the checkout: %+v (proposal %v)", a, r.hasProposal(id))
	}
}

// 書き込みのトランザクションの中で案が新しい案に置き換わっていたら（案の削除が0件）、今の案を確かめて 409 を返す（「もう無い」とは
// 答えない）。新しい案は残る。
func TestSyncResolveProposalReplacedDuringAccept(t *testing.T) {
	r := newSyncEnv(t)
	id := seedArticle(t, r.db, article.Article{Title: "公開中", Slug: "live", ContentMarkdown: "本文", Status: article.StatusPublished})
	r.seedProposal(id, "rp1", mcp.ProposalChanges{Title: newTitle("AI の題")})
	tok := r.token("佐藤", auth.RoleEditor)
	version := r.fetchProposal(tok, id).Version

	interleave(t, func() { r.seedProposal(id, "rp2", mcp.ProposalChanges{Title: newTitle("AI の新しい題")}) }, nil)
	code, body := r.resolve(tok, id, SyncProposalAccept, "rp1", version)
	if code != http.StatusConflict || strings.Contains(body, SyncConflictCode) {
		t.Fatalf("accept of a proposal replaced in between = %d %s", code, body)
	}
	if p := loadProposal(t, r.db, id); p == nil || p.ID != "rp2" || r.getArticle(id).Title != "公開中" {
		t.Errorf("replaced proposal handling changed something: %+v", p)
	}
}

// ゴミ箱の記事の案は、反映も破棄もしない（何も変えずに 404）。記事を戻せば案も残っている。
func TestSyncResolveProposalRefusesTrashedArticle(t *testing.T) {
	t.Parallel()
	r := newSyncEnv(t)
	id := seedArticle(t, r.db, article.Article{Title: "公開中", Slug: "live", ContentMarkdown: "本文", Status: article.StatusPublished})
	r.seedProposal(id, "rp1", mcp.ProposalChanges{Title: newTitle("AI の題")})
	tok := r.token("佐藤", auth.RoleEditor)
	version := r.fetchProposal(tok, id).Version
	if err := r.server.articles.SoftDelete(id); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{SyncProposalDiscard, SyncProposalAccept} {
		if code, body := r.resolve(tok, id, action, "rp1", version); code != http.StatusNotFound {
			t.Errorf("%s of a trashed article = %d %s", action, code, body)
		}
	}
	if err := r.server.articles.RestoreFromTrash(id); err != nil {
		t.Fatal(err)
	}
	if a := r.getArticle(id); a.Title != "公開中" || !r.hasProposal(id) {
		t.Errorf("trashed article's proposal was resolved: %+v (proposal %v)", a, r.hasProposal(id))
	}
}

// 抜粋だけの案でも、反映した版を接続名つきで版の履歴に残す（題・本文が前の版と同じでも省かない）。
func TestSyncResolveExcerptOnlyProposalRecordsConnection(t *testing.T) {
	t.Parallel()
	r := newSyncEnv(t)
	id := seedArticle(t, r.db, article.Article{Title: "公開中", Slug: "live", ContentMarkdown: "本文", Excerpt: "元の抜粋", Status: article.StatusPublished})
	r.seedFullProposal(mcp.Proposal{ID: "rp1", ArticleID: id, Kind: mcp.ProposalEdit, ProposedBy: studentA.ID, Connection: "Claude（山田）",
		CreatedAt: time.Now().UTC().Truncate(time.Second), Changes: mcp.ProposalChanges{Excerpt: newTitle("AI の抜粋")}})
	tok := r.token("佐藤", auth.RoleEditor)
	if code, body := r.resolve(tok, id, SyncProposalAccept, "rp1", r.fetchProposal(tok, id).Version); code != http.StatusOK {
		t.Fatalf("accept = %d %s", code, body)
	}
	revs := r.revisionsOf(id)
	if a := r.getArticle(id); a.Excerpt != "AI の抜粋" || len(revs) == 0 || !strings.Contains(revs[len(revs)-1].Comment, "Claude（山田）") {
		t.Errorf("excerpt-only accept left no revision with the connection: %+v, revisions %+v", a, revs)
	}
}

// seedTranslationPair は公開サーバーに日本語の原文と英訳（同じ翻訳グループ）を置き、原文と英訳の ID を返す。
func seedTranslationPair(t *testing.T, r *syncEnv, outdated bool) (ja, en string) {
	t.Helper()
	ja = seedArticle(t, r.db, article.Article{ID: "src-ja", Title: "原文", Slug: "src-ja", ContentMarkdown: "原文の本文", Lang: "ja",
		Status: article.StatusPublished})
	en = seedArticle(t, r.db, article.Article{ID: "tr-en", Title: "Source", Slug: "tr-en", ContentMarkdown: "Source body", Lang: "en",
		TranslationGroupID: ja, SourceArticleID: sql.NullString{String: ja, Valid: true}, IsOutdated: outdated, Status: article.StatusPublished})
	return ja, en
}

// 日本語の原文の本文案を反映すると、同じグループの英訳に要更新の印を、原文の書き込みと同じトランザクションで付ける（コミットの
// 直後に要求が切れても、印が立たないことは無い）。
func TestSyncResolveSourceProposalMarksTranslationsInTransaction(t *testing.T) {
	r := newSyncEnv(t)
	ja, en := seedTranslationPair(t, r, false)
	r.seedProposal(ja, "rp1", mcp.ProposalChanges{ContentMarkdown: newTitle("AI が直した原文")})
	tok := r.token("佐藤", auth.RoleEditor)
	version := r.fetchProposal(tok, ja).Version

	markedAtCommit := false
	interleave(t, nil, func() { markedAtCommit = r.getArticle(en).IsOutdated })
	if code, body := r.resolve(tok, ja, SyncProposalAccept, "rp1", version); code != http.StatusOK {
		t.Fatalf("accept = %d %s", code, body)
	}
	if !markedAtCommit {
		t.Error("the translation was not marked outdated in the source's write transaction")
	}
}

// 翻訳の案の差分には、案を作った後に原文が変わったか（変わった・確かめられない）を添える。差分を見せた後に原文が変わったら、
// 古い原文に基づく訳を反映せず（409）、最新の差分では原文が変わったことを見せる。そのまま反映すると要更新の印は残る。
// 原文が変わっていなければ、反映すると印を外す。
func TestSyncTranslationProposalShowsAndRechecksSource(t *testing.T) {
	t.Parallel()
	r := newSyncEnv(t)
	ja, en := seedTranslationPair(t, r, true)
	src := r.getArticle(ja)
	seedTranslationProposal := func(pid string) {
		r.seedFullProposal(mcp.Proposal{ID: pid, ArticleID: en, Kind: mcp.ProposalTranslationSync, ProposedBy: studentA.ID,
			Connection: "Claude（山田）", CreatedAt: time.Now().UTC().Truncate(time.Second), SourceArticleID: ja,
			SourceBase: mcp.SourceFingerprint(src), SourceLang: "ja", Changes: mcp.ProposalChanges{ContentMarkdown: newTitle("New source body")}})
	}
	seedTranslationProposal("rp1")
	tok := r.token("佐藤", auth.RoleEditor)
	shown := r.fetchProposal(tok, en)
	if pp := shown.PendingProposal; pp == nil || pp.SourceStatus != mcp.ProposalSourceCurrent || pp.SourceTitle != "原文" {
		t.Fatalf("source state on the diff = %+v", pp)
	}

	if _, err := r.db.Exec(`UPDATE articles SET content_markdown = ? WHERE id = ?`, "原文を直した", ja); err != nil {
		t.Fatal(err)
	}
	if code, body := r.resolve(tok, en, SyncProposalAccept, "rp1", shown.Version); code != http.StatusConflict {
		t.Fatalf("accept after the source changed = %d %s", code, body)
	}
	if a := r.getArticle(en); a.ContentMarkdown != "Source body" || !r.hasProposal(en) {
		t.Errorf("stale translation was applied: %+v", a)
	}
	latest := r.fetchProposal(tok, en)
	if pp := latest.PendingProposal; pp == nil || pp.SourceStatus != mcp.ProposalSourceChanged || pp.SourceNote == "" || latest.Version == shown.Version {
		t.Fatalf("latest diff does not show the changed source: %+v (version %s)", pp, latest.Version)
	}
	if code, body := r.resolve(tok, en, SyncProposalAccept, "rp1", latest.Version); code != http.StatusOK {
		t.Fatalf("accept after seeing the change = %d %s", code, body)
	}
	if a := r.getArticle(en); a.ContentMarkdown != "New source body" || !a.IsOutdated {
		t.Errorf("translation of a changed source must stay outdated: %+v", a)
	}

	// 今の原文から作った案は、反映すると印を外す。
	src = r.getArticle(ja)
	seedTranslationProposal("rp2")
	if code, body := r.resolve(tok, en, SyncProposalAccept, "rp2", r.fetchProposal(tok, en).Version); code != http.StatusOK {
		t.Fatalf("accept of a current translation = %d %s", code, body)
	}
	if a := r.getArticle(en); a.IsOutdated {
		t.Errorf("translation of the current source still outdated: %+v", a)
	}
}

// 書き手の招待は、未公開の案を読めない。fetch_proposal は 403 で、記事の本文も案の中身も返さない。自分の下書き・校閲待ちを読む
// pull_article も、案の中身を添えない（ほかの人の公開前の記事の pull_article は 403。TestSyncPullArticle）。
func TestWriterCannotReadProposals(t *testing.T) {
	t.Parallel()
	r := newSyncEnv(t)
	writer, writerID := r.syncMember("田中", auth.RoleWriter)
	id := seedArticle(t, r.db, article.Article{Title: "校閲待ち", Slug: "review", ContentMarkdown: "記事の本文", Status: article.StatusReview, AuthorID: writerID})
	r.seedProposal(id, "rp1", mcp.ProposalChanges{ContentMarkdown: newTitle("AI の秘密の案")})

	rec := r.call(writer, SyncRequest{Action: SyncActionFetchProposal, ArticleID: id})
	if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "AI の秘密の案") || strings.Contains(rec.Body.String(), "記事の本文") {
		t.Errorf("writer fetch_proposal = %d %s", rec.Code, rec.Body)
	}
	rec = r.call(writer, SyncRequest{Action: SyncActionPullArticle, ArticleID: id})
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "AI の秘密の案") || strings.Contains(rec.Body.String(), "pending_proposal") {
		t.Errorf("writer pull_article = %d %s", rec.Code, rec.Body)
	}
}
