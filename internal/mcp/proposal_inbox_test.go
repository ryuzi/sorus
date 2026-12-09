package mcp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sorus/internal/article"
	"sorus/internal/auth"
	"sorus/internal/lock"
)

func seedTestProposal(t *testing.T, env *testEnv, p Proposal) Proposal {
	t.Helper()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now().UTC().Truncate(time.Second)
	}
	tx, err := env.db.BeginTxx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := SaveProposalIn(context.Background(), tx, &p); err != nil {
		t.Fatalf("SaveProposalIn: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestListArticlesPendingProposalAndFilter(t *testing.T) {
	env := newTestEnv(t, Config{})
	withProp1 := env.seed(article.Article{Title: "提案あり1", Slug: "prop-1", ContentMarkdown: "本文1", AuthorID: writerA.ID, Status: article.StatusPublished})
	withProp2 := env.seed(article.Article{Title: "提案あり2", Slug: "prop-2", ContentMarkdown: "本文2", AuthorID: writerB.ID, Status: article.StatusReview})
	withoutProp := env.seed(article.Article{Title: "提案なし", Slug: "no-prop", ContentMarkdown: "本文3", AuthorID: writerA.ID, Status: article.StatusPublished})
	brokenProp := env.seed(article.Article{Title: "不正JSON", Slug: "broken-prop", ContentMarkdown: "本文4", AuthorID: writerA.ID, Status: article.StatusDraft})

	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": withProp1, "title": "新タイトル1"}, nil)
	env.toolOK(writerB.ID, "cms_save_draft", map[string]any{"article_id": withProp2, "content_markdown": "新本文2"}, nil)
	// 不正な JSON は変更案なしとして扱う。
	mustExec(t, env.db, `INSERT INTO settings (key, value) VALUES (?, ?)`, ProposalKeyPrefix+brokenProp, "{broken-json")

	var all listArticlesResult
	env.toolOK(writerA.ID, "cms_list_articles", nil, &all)
	gotHas := map[string]bool{}
	for _, a := range all.Articles {
		gotHas[a.ID] = a.HasPendingProposal
	}
	if !gotHas[withProp1] || !gotHas[withProp2] || gotHas[withoutProp] || gotHas[brokenProp] {
		t.Fatalf("has_pending_proposal = %+v", gotHas)
	}

	var onlyWith listArticlesResult
	env.toolOK(writerA.ID, "cms_list_articles", map[string]any{"has_proposal": true, "limit": 1}, &onlyWith)
	if onlyWith.Total != 2 || len(onlyWith.Articles) != 1 || !onlyWith.Articles[0].HasPendingProposal || onlyWith.NextOffset == nil || *onlyWith.NextOffset != 1 {
		t.Fatalf("has_proposal=true page 1 = %+v", onlyWith)
	}
	var onlyWithPage2 listArticlesResult
	env.toolOK(writerA.ID, "cms_list_articles", map[string]any{"has_proposal": true, "limit": 1, "offset": 1}, &onlyWithPage2)
	if len(onlyWithPage2.Articles) != 1 || onlyWithPage2.NextOffset != nil {
		t.Fatalf("has_proposal=true page 2 = %+v", onlyWithPage2)
	}
	gotWith := sortedIDs(onlyWith.Articles[0].ID, onlyWithPage2.Articles[0].ID)
	if !slices.Equal(gotWith, sortedIDs(withProp1, withProp2)) {
		t.Errorf("has_proposal=true ids = %v", gotWith)
	}

	var onlyWithout listArticlesResult
	env.toolOK(writerA.ID, "cms_list_articles", map[string]any{"has_proposal": false}, &onlyWithout)
	if onlyWithout.Total != 2 || !slices.Equal(listIDs(onlyWithout), sortedIDs(withoutProp, brokenProp)) {
		t.Errorf("has_proposal=false = %+v", onlyWithout)
	}

	// 閲覧者（チーム外）には変更案の有無を返さない。
	reader := &auth.User{ID: "reader-1", Role: auth.RoleReader}
	res, rpcErr := env.server.callTool(context.Background(), reader, callToolParams{
		Name:      "cms_list_articles",
		Arguments: json.RawMessage(`{"has_proposal": true}`),
	})
	if rpcErr != nil {
		t.Fatalf("reader list error: %v", rpcErr)
	}
	tr := res.(callToolResult)
	var readerList listArticlesResult
	if err := json.Unmarshal([]byte(tr.Content[0].Text), &readerList); err != nil {
		t.Fatal(err)
	}
	if len(readerList.Articles) != 0 {
		t.Errorf("reader saw articles with has_proposal=true: %+v", readerList.Articles)
	}
}

// cms_get_action_items はダッシュボードの「確認・対応が必要な項目」と同じ数え方: 記事と固定ページを合わせ、日本語の記事にまとめる
// 英語の翻訳は数えない。要更新の翻訳は参考に返すが合計に含めない。サイト反映待ちは管理者にだけ、Config.PublishPending
// （internal/server の mcpPublishPending。ダッシュボードと同じ判定）で返す。
func TestGetActionItems(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var pending atomic.Bool
	env := newTestEnv(t, Config{Now: func() time.Time { return now },
		PublishPending: func(context.Context) (bool, error) { return pending.Load(), nil }})

	draftID := env.seed(article.Article{Title: "下書き", AuthorID: writerA.ID, Status: article.StatusDraft, Lang: "ja"})
	// 日本語の下書きの英訳（下書き）は日本語の記事にまとめるため、下書きの数に入れない。
	env.seed(article.Article{Title: "Draft EN", AuthorID: writerA.ID, Status: article.StatusDraft, Lang: "en", TranslationGroupID: draftID,
		SourceArticleID: sql.NullString{String: draftID, Valid: true}})
	// 日本語の記事が無い英語だけの記事は1件に数える。
	env.seed(article.Article{Title: "English only page", Kind: article.KindPage, AuthorID: writerA.ID, Status: article.StatusReview, Lang: "en"})
	env.seed(article.Article{Title: "校閲待ち", AuthorID: writerA.ID, Status: article.StatusReview})
	future := now.Add(2 * time.Hour)
	schedID := env.seed(article.Article{Title: "予約中", AuthorID: writerA.ID, Status: article.StatusPublished, PublishedAt: &future})
	past := now.Add(-2 * time.Hour)
	pubID := env.seed(article.Article{Title: "公開中", AuthorID: writerA.ID, Status: article.StatusPublished, PublishedAt: &past, Lang: "ja"})
	deletedID := env.seed(article.Article{Title: "ゴミ箱", AuthorID: writerA.ID, Status: article.StatusDeleted})
	// 要更新の翻訳（公開中・日本語の記事にまとめる）は合計に入れない。
	env.seed(article.Article{Title: "要更新翻訳", AuthorID: writerA.ID, Status: article.StatusPublished, PublishedAt: &past, Lang: "en",
		TranslationGroupID: pubID, SourceArticleID: sql.NullString{String: pubID, Valid: true}, IsOutdated: true})

	// 変更案を2件（公開中・予約中）＋ゴミ箱記事に1件（数えない）＋不正JSON（数えない）
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": pubID, "title": "公開中の変更案"}, nil)
	env.toolOK(writerB.ID, "cms_save_draft", map[string]any{"article_id": schedID, "excerpt": "予約中の変更案"}, nil)
	title := "ゴミ箱の案"
	seedTestProposal(t, env, Proposal{ArticleID: deletedID, Kind: ProposalEdit, ProposedBy: writerA.ID, Channel: ProposalChannelMCP, Changes: ProposalChanges{Title: &title}})
	mustExec(t, env.db, `INSERT INTO settings (key, value) VALUES (?, ?)`, ProposalKeyPrefix+draftID, "{invalid")

	want := actionItemsResult{DraftCount: 1, ReviewCount: 2, ScheduledCount: 1, PendingProposalCount: 2, OutdatedTranslationCount: 1, TotalActionItems: 6}
	var res actionItemsResult
	env.toolOK(writerA.ID, "cms_get_action_items", nil, &res)
	if res != want {
		t.Fatalf("action items = %+v, want %+v", res, want)
	}

	// サイト反映待ちは管理者にだけ返し、合計に1件として加える。執筆者・編集者には返さない（ダッシュボードと同じ）。
	pending.Store(true)
	for _, u := range []testUser{writerA, editor} {
		res = actionItemsResult{}
		env.toolOK(u.ID, "cms_get_action_items", nil, &res)
		if res != want {
			t.Errorf("%s action items with publish pending = %+v, want %+v", u.Username, res, want)
		}
	}
	res = actionItemsResult{}
	env.toolOK(admin.ID, "cms_get_action_items", nil, &res)
	wantAdmin := want
	wantAdmin.PublishPending, wantAdmin.TotalActionItems = true, want.TotalActionItems+1
	if res != wantAdmin {
		t.Fatalf("admin action items = %+v, want %+v", res, wantAdmin)
	}

	// 公開先の判定を渡さない構成・PublicOnly では常に publish_pending=false。
	noHook := newTestEnv(t, Config{})
	var noHookRes actionItemsResult
	noHook.toolOK(admin.ID, "cms_get_action_items", nil, &noHookRes)
	if noHookRes.PublishPending || noHookRes.TotalActionItems != 0 {
		t.Fatalf("action items without PublishPending = %+v", noHookRes)
	}
	pubEnv := newTestEnv(t, Config{
		PublicOnly:     true,
		PublishPending: func(context.Context) (bool, error) { return true, nil },
	})
	var pubRes actionItemsResult
	pubEnv.toolOK(admin.ID, "cms_get_action_items", nil, &pubRes)
	if pubRes.PublishPending || pubRes.TotalActionItems != 0 {
		t.Fatalf("publicOnly action items = %+v", pubRes)
	}

	// 閲覧者は拒否される。
	readerRes, rpcErr := env.server.callTool(context.Background(), &auth.User{ID: "r1", Role: auth.RoleReader}, callToolParams{Name: "cms_get_action_items"})
	if rpcErr != nil || !readerRes.(callToolResult).IsError {
		t.Fatalf("reader cms_get_action_items = %+v, %v", readerRes, rpcErr)
	}
}

func TestListProposals(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	env := newTestEnv(t, Config{BaseURL: "https://cms.example.jp", Now: func() time.Time { return base }})

	pubID := env.seed(article.Article{Title: "公開記事", Slug: "pub-article", ContentMarkdown: "元の本文", AuthorID: writerA.ID, Status: article.StatusPublished})
	future := base.Add(3 * time.Hour)
	schedID := env.seed(article.Article{Title: "予約記事", Slug: "sched-article", ContentMarkdown: "予約本文", AuthorID: writerB.ID, Status: article.StatusPublished, PublishedAt: &future})
	revID := env.seed(article.Article{Title: "校閲記事", Slug: "rev-article", ContentMarkdown: "校閲本文", AuthorID: writerA.ID, Status: article.StatusReview})
	delID := env.seed(article.Article{Title: "削除記事", Slug: "del-article", ContentMarkdown: "削除本文", AuthorID: writerA.ID, Status: article.StatusDeleted})

	t1, t2, t3 := "公開の修正", "予約の修正", "校閲の修正"
	p1 := seedTestProposal(t, env, Proposal{ArticleID: pubID, Kind: ProposalEdit, ProposedBy: writerA.ID, Channel: ProposalChannelMCP, Connection: "Claude", Changes: ProposalChanges{Title: &t1}, CreatedAt: base.Add(1 * time.Minute)})
	p2 := seedTestProposal(t, env, Proposal{ArticleID: schedID, Kind: ProposalEdit, ProposedBy: writerB.ID, Channel: ProposalChannelSync, Connection: "PC SORUS", Changes: ProposalChanges{ContentMarkdown: &t2}, CreatedAt: base.Add(3 * time.Minute)})
	p3 := seedTestProposal(t, env, Proposal{ArticleID: revID, Kind: ProposalTranslation, ProposedBy: editor.ID, Channel: ProposalChannelMCP, Connection: "Cursor", Changes: ProposalChanges{Title: &t3}, CreatedAt: base.Add(2 * time.Minute)})
	seedTestProposal(t, env, Proposal{ArticleID: delID, Kind: ProposalEdit, ProposedBy: writerA.ID, Channel: ProposalChannelMCP, Changes: ProposalChanges{Title: &t1}, CreatedAt: base.Add(4 * time.Minute)})

	var page1 listProposalsResult
	env.toolOK(writerA.ID, "cms_list_proposals", map[string]any{"limit": 2, "offset": 0}, &page1)
	if page1.Total != 3 || len(page1.Proposals) != 2 || page1.NextOffset == nil || *page1.NextOffset != 2 {
		t.Fatalf("page1 = %+v", page1)
	}
	// 新しい順: p2 (3m) -> p3 (2m) -> p1 (1m)
	if page1.Proposals[0].ArticleID != schedID || page1.Proposals[0].ProposalID != p2.ID ||
		page1.Proposals[0].ArticleStatus != article.StatusScheduled || page1.Proposals[0].Channel != ProposalChannelSync ||
		page1.Proposals[0].Connection != "PC SORUS" || page1.Proposals[0].ProposedBy != "鈴木" ||
		!slices.Equal(page1.Proposals[0].ChangedFields, []string{"content_markdown"}) ||
		page1.Proposals[0].ConfirmURL != "https://cms.example.jp/admin/articles/"+schedID+"/edit#article-proposal" {
		t.Errorf("first item = %+v", page1.Proposals[0])
	}
	if page1.Proposals[1].ArticleID != revID || page1.Proposals[1].ProposalID != p3.ID || page1.Proposals[1].Kind != ProposalTranslation {
		t.Errorf("second item = %+v", page1.Proposals[1])
	}

	var page2 listProposalsResult
	env.toolOK(writerA.ID, "cms_list_proposals", map[string]any{"limit": 2, "offset": 2}, &page2)
	if len(page2.Proposals) != 1 || page2.NextOffset != nil || page2.Proposals[0].ProposalID != p1.ID {
		t.Fatalf("page2 = %+v", page2)
	}

	var pastEnd listProposalsResult
	env.toolOK(writerA.ID, "cms_list_proposals", map[string]any{"limit": 2, "offset": 10}, &pastEnd)
	if len(pastEnd.Proposals) != 0 || pastEnd.Total != 3 || pastEnd.NextOffset != nil {
		t.Fatalf("pastEnd = %+v", pastEnd)
	}

	expectContains(t, env.toolErr(writerA.ID, "cms_list_proposals", map[string]any{"limit": maxListLimit + 1}), "limit")
	expectContains(t, env.toolErr(writerA.ID, "cms_list_proposals", map[string]any{"offset": -1}), "limit")

	// PublicOnly では confirm_url を返さない。
	pubOnly := newTestEnv(t, Config{PublicOnly: true, BaseURL: "https://example.jp"})
	pid := pubOnly.seed(article.Article{Title: "公開中", AuthorID: writerA.ID, Status: article.StatusPublished})
	pubOnly.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": pid, "title": "新題"}, nil)
	var pubList listProposalsResult
	pubOnly.toolOK(writerA.ID, "cms_list_proposals", nil, &pubList)
	if len(pubList.Proposals) != 1 || pubList.Proposals[0].ConfirmURL != "" {
		t.Errorf("PublicOnly confirm_url leaked: %+v", pubList.Proposals)
	}
}

func TestGetProposal(t *testing.T) {
	env := newTestEnv(t, Config{BaseURL: "https://cms.example.jp"})
	jaID := env.seed(article.Article{Title: "原文タイトル", ContentMarkdown: "原文本文", AuthorID: writerA.ID, Status: article.StatusPublished, Lang: "ja"})
	enID := env.seed(article.Article{
		Title: "Old EN Title", Excerpt: "Old excerpt", ContentMarkdown: "Old EN body",
		FeaturedImage: "/media/old.webp", AuthorID: writerA.ID, Status: article.StatusPublished,
		Lang: "en", TranslationGroupID: jaID, SourceArticleID: sql.NullString{String: jaID, Valid: true},
	})
	src := env.article(jaID)

	newTitle := "New EN Title"
	newBody := "New EN body"
	emptyExcerpt := ""
	p := seedTestProposal(t, env, Proposal{
		ArticleID:       enID,
		Kind:            ProposalTranslationSync,
		ProposedBy:      writerB.ID,
		Channel:         ProposalChannelMCP,
		Connection:      "Claude Code",
		SourceArticleID: jaID,
		SourceBase:      SourceFingerprint(src),
		SourceLang:      "ja",
		Changes: ProposalChanges{
			Title:           &newTitle,
			ContentMarkdown: &newBody,
			Excerpt:         &emptyExcerpt,
		},
	})

	var got getProposalResult
	env.toolOK(writerA.ID, "cms_get_proposal", map[string]any{"article_id": enID}, &got)
	if got.ProposalID != p.ID || got.Kind != ProposalTranslationSync || got.ProposedBy != "鈴木" ||
		got.Channel != ProposalChannelMCP || got.Connection != "Claude Code" ||
		got.ProposedTitle == nil || *got.ProposedTitle != newTitle ||
		got.ProposedContentMarkdown == nil || *got.ProposedContentMarkdown != newBody ||
		got.ProposedExcerpt == nil || *got.ProposedExcerpt != "" ||
		got.ProposedFeaturedImageURL != nil ||
		got.CurrentTitle != "Old EN Title" || got.CurrentContentMarkdown != "Old EN body" || got.CurrentExcerpt != "Old excerpt" ||
		got.SourceArticleID != jaID || got.SourceStatus != ProposalSourceCurrent ||
		got.ConfirmURL != "https://cms.example.jp/admin/articles/"+enID+"/edit#article-proposal" {
		t.Fatalf("get_proposal (current) = %+v", got)
	}

	// 原文が変わったら source_status が changed になる。
	mustExec(t, env.db, `UPDATE articles SET content_markdown = '更新後の原文本文' WHERE id = ?`, jaID)
	got = getProposalResult{}
	env.toolOK(editor.ID, "cms_get_proposal", map[string]any{"article_id": enID}, &got)
	if got.SourceStatus != ProposalSourceChanged || got.SourceNote == "" {
		t.Errorf("get_proposal (changed source) = %+v", got)
	}

	// 提案が無い記事・存在しない記事はエラー。
	expectContains(t, env.toolErr(editor.ID, "cms_get_proposal", map[string]any{"article_id": jaID}), "確認待ちの変更案はありません")
	expectContains(t, env.toolErr(editor.ID, "cms_get_proposal", map[string]any{"article_id": "missing"}), "見つからない")
}

func TestDiscardProposal(t *testing.T) {
	var logs bytes.Buffer
	env := newTestEnv(t, Config{Logger: log.New(&logs, "", 0)})
	const secret = "SECRET-DISCARD-9f1a"
	id := env.seed(article.Article{Title: "公開中の記事", ContentMarkdown: "元の公開本文", AuthorID: writerA.ID, Status: article.StatusPublished})

	// 執筆者は自分の MCP 経路の変更案を破棄できる。
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": id, "content_markdown": secret}, nil)
	p, err := LoadProposal(context.Background(), env.db, id)
	if err != nil || p == nil {
		t.Fatalf("LoadProposal = %+v, %v", p, err)
	}

	// proposal_id は必須で、一致しなければ破棄しない。
	expectContains(t, env.toolErr(writerA.ID, "cms_discard_proposal", map[string]any{"article_id": id}), "proposal_id を指定してください")
	expectContains(t, env.toolErr(writerA.ID, "cms_discard_proposal", map[string]any{"article_id": id, "proposal_id": "wrong-id"}), "新しい案に置き換わったか、すでに破棄されています")
	if still, _ := LoadProposal(context.Background(), env.db, id); still == nil || still.ID != p.ID {
		t.Fatalf("proposal deleted on id mismatch: %+v", still)
	}

	var res discardProposalResult
	env.toolOK(writerA.ID, "cms_discard_proposal", map[string]any{"article_id": id, "proposal_id": p.ID}, &res)
	if res.ArticleID != id || res.ProposalID != p.ID {
		t.Fatalf("discard result = %+v", res)
	}
	if gone, _ := LoadProposal(context.Background(), env.db, id); gone != nil {
		t.Fatalf("proposal still exists after discard: %+v", gone)
	}
	// 記事本文・リビジョンは一切変更されず、監査ログに記録される（本文は漏らさない）。
	if a := env.article(id); a.ContentMarkdown != "元の公開本文" || a.Status != article.StatusPublished {
		t.Errorf("article modified by discard: %+v", a)
	}
	if revs := revisionComments(t, env, id); len(revs) != 0 {
		t.Errorf("revisions created by discard: %v", revs)
	}
	logOut := logs.String()
	expectContains(t, logOut, `mcp: write tool=cms_discard_proposal article=`+id+` user="yamada"`)
	if strings.Contains(logOut, secret) {
		t.Errorf("secret leaked in logs: %s", logOut)
	}

	// 管理画面と同じ規則（CanDiscardProposal）: 執筆者は自分が出した案ならどの経路でも破棄でき、公開中の記事のほかの人の案は
	// 破棄できない（自分の記事でも）。編集者以上は破棄できる。
	body := "他人の提案"
	for _, tc := range []struct {
		name    string
		by      string
		channel string
		allowed bool
	}{
		{"other user mcp", writerB.ID, ProposalChannelMCP, false},
		{"other user sync", writerB.ID, ProposalChannelSync, false},
		{"own sync", writerA.ID, ProposalChannelSync, true},
		{"own legacy", writerA.ID, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prop := seedTestProposal(t, env, Proposal{
				ArticleID: id, Kind: ProposalEdit, ProposedBy: tc.by, Channel: tc.channel,
				Changes: ProposalChanges{ContentMarkdown: &body},
			})
			args := map[string]any{"article_id": id, "proposal_id": prop.ID}
			if tc.allowed {
				env.toolOK(writerA.ID, "cms_discard_proposal", args, nil)
			} else {
				expectContains(t, env.toolErr(writerA.ID, "cms_discard_proposal", args), "破棄する権限がありません")
				if still, _ := LoadProposal(context.Background(), env.db, id); still == nil || still.ID != prop.ID {
					t.Fatalf("writer discarded forbidden proposal: %+v", still)
				}
				env.toolOK(editor.ID, "cms_discard_proposal", args, nil)
			}
			if gone, _ := LoadProposal(context.Background(), env.db, id); gone != nil {
				t.Fatalf("proposal left after discard: %+v", gone)
			}
		})
	}

	// 執筆者は、自分の下書き・校閲待ちの記事なら、ほかの人の案も破棄できる（管理画面で記事を保存できる人）。
	ownReview := env.seed(article.Article{Title: "山田の校閲待ち", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusReview})
	rp := seedTestProposal(t, env, Proposal{ArticleID: ownReview, Kind: ProposalEdit, ProposedBy: writerB.ID, Channel: ProposalChannelMCP,
		Changes: ProposalChanges{ContentMarkdown: &body}})
	env.toolOK(writerA.ID, "cms_discard_proposal", map[string]any{"article_id": ownReview, "proposal_id": rp.ID}, nil)

	// 他の人が編集中（ロック中）は破棄できない。
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": id, "content_markdown": "再度提案"}, nil)
	again, _ := LoadProposal(context.Background(), env.db, id)
	locker := lock.NewLocker(env.db, 0)
	if _, err := locker.Acquire(context.Background(), id, writerB.ID); err != nil {
		t.Fatal(err)
	}
	expectContains(t, env.toolErr(editor.ID, "cms_discard_proposal", map[string]any{"article_id": id, "proposal_id": again.ID}), "編集中")
	_ = locker.Release(context.Background(), id, writerB.ID)
}

// ゴミ箱の記事の変更案は、cms_list_proposals・管理画面のまとめての破棄・cms_apply_proposal と同じく、cms_get_proposal・
// cms_discard_proposal でも扱わない（記事を戻したときに確かめられるよう残す）。
func TestTrashedArticleProposalIsLeftAlone(t *testing.T) {
	env := newTestEnv(t, Config{})
	id := env.seed(article.Article{Title: "ゴミ箱", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusDeleted})
	title := "ゴミ箱の案"
	p := seedTestProposal(t, env, Proposal{ArticleID: id, Kind: ProposalEdit, ProposedBy: writerA.ID, Channel: ProposalChannelMCP,
		Changes: ProposalChanges{Title: &title}})
	for _, u := range []testUser{writerA, editor, admin} {
		expectContains(t, env.toolErr(u.ID, "cms_get_proposal", map[string]any{"article_id": id}), "ゴミ箱の記事の変更案は表示できません")
		expectContains(t, env.toolErr(u.ID, "cms_discard_proposal", map[string]any{"article_id": id, "proposal_id": p.ID}), "ゴミ箱の記事の変更案は破棄できません")
	}
	if still, _ := LoadProposal(context.Background(), env.db, id); still == nil || still.ID != p.ID {
		t.Fatalf("trashed article proposal removed: %+v", still)
	}
}

// cms_apply_proposal は proposal_id を必須にし、文章以外の項目（スラッグ・カテゴリなど）を含む案は、黙って落とさずに断って
// 編集画面へ案内する（記事も案も変えない）。
func TestApplyProposalRequiresIDAndRefusesNonContentFields(t *testing.T) {
	env := newReaderActionTestEnv(t, Config{BaseURL: "https://example.jp"})
	id := env.seed(article.Article{Title: "公開中", Slug: "live", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusPublished})
	title, slug := "新しい題", "new-slug"
	cat := int64(categoryResearch)
	p := seedTestProposal(t, env, Proposal{ArticleID: id, Kind: ProposalEdit, ProposedBy: writerA.ID, Channel: ProposalChannelSync,
		Changes: ProposalChanges{Title: &title, Slug: &slug, CategoryID: &cat}})

	expectContains(t, env.toolErr(editor.ID, "cms_apply_proposal", map[string]any{"article_id": id}), "proposal_id を指定してください")
	msg := env.toolErr(editor.ID, "cms_apply_proposal", map[string]any{"article_id": id, "proposal_id": p.ID})
	expectContains(t, msg, "slug・category_id", "反映しませんでした", "https://example.jp/admin/articles/"+id+"/edit#article-proposal")
	if a := env.article(id); a.Title != "公開中" || a.Slug != "live" {
		t.Errorf("article changed by refused apply: %+v", a)
	}
	if still, _ := LoadProposal(context.Background(), env.db, id); still == nil || still.ID != p.ID {
		t.Fatalf("proposal removed by refused apply: %+v", still)
	}
}

// 変更案を預かったときの案内と、案を作る道具の説明は、cms_apply_proposal がオンかで変わる。オフなら AI アプリの側では反映
// できないと、オンなら利用者が確かめた上で反映できると伝える。
func TestProposalGuidanceFollowsApplySetting(t *testing.T) {
	env := newTestEnv(t, Config{})
	id := env.seed(article.Article{Title: "公開中", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusPublished})
	description := func(name string) string {
		var tools struct {
			Tools []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(env.call(writerA.ID, "tools/list", nil), &tools); err != nil {
			t.Fatal(err)
		}
		for _, tl := range tools.Tools {
			if tl.Name == name {
				return tl.Description
			}
		}
		t.Fatalf("tool %s not listed", name)
		return ""
	}

	var off saveDraftResult
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": id, "title": "案1"}, &off)
	expectContains(t, off.Message, "AI アプリの側で承認しても反映されません")
	for _, name := range []string{"cms_save_draft", "cms_create_translation", "cms_sync_translation"} {
		d := description(name)
		expectContains(t, d, "AI アプリの側で承認しても反映されません")
		if strings.Contains(d, "cms_apply_proposal") {
			t.Errorf("%s mentions cms_apply_proposal while it is off: %s", name, d)
		}
	}

	env.allowReaderActions(applyProposalTool)
	var on saveDraftResult
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": id, "title": "案2"}, &on)
	expectContains(t, on.Message, "cms_apply_proposal で反映することもできます")
	if strings.Contains(on.Message, "AI アプリの側で承認しても反映されません") {
		t.Errorf("message still says AI apps cannot apply: %s", on.Message)
	}
	for _, name := range []string{"cms_save_draft", "cms_create_translation", "cms_sync_translation"} {
		expectContains(t, description(name), "cms_apply_proposal で反映することもできます")
	}
}

// 確認待ちの変更案の有無（has_pending_proposal）は公開前の情報のため、読者には一覧・詳細・翻訳状態のどれでも返さない。
func TestReaderNeverSeesPendingProposalFlag(t *testing.T) {
	env := newTestEnv(t, Config{})
	jaID := env.seed(article.Article{Title: "公開中の原文", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusPublished, Lang: "ja"})
	enID := env.seed(article.Article{Title: "Published EN", ContentMarkdown: "Body", AuthorID: writerA.ID, Status: article.StatusPublished, Lang: "en",
		TranslationGroupID: jaID, SourceArticleID: sql.NullString{String: jaID, Valid: true}, IsOutdated: true})
	untranslated := env.seed(article.Article{Title: "訳していない記事", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusPublished, Lang: "ja"})
	title := "案"
	for _, id := range []string{enID, untranslated} {
		seedTestProposal(t, env, Proposal{ArticleID: id, Kind: ProposalEdit, ProposedBy: writerA.ID, Channel: ProposalChannelMCP, Changes: ProposalChanges{Title: &title}})
	}

	call := func(user *auth.User, args string) getTranslationStatusResult {
		t.Helper()
		res, rpcErr := env.server.callTool(context.Background(), user, callToolParams{Name: "cms_get_translation_status", Arguments: json.RawMessage(args)})
		if rpcErr != nil {
			t.Fatalf("cms_get_translation_status: %v", rpcErr)
		}
		tr := res.(callToolResult)
		if tr.IsError {
			t.Fatalf("cms_get_translation_status: %s", tr.Content[0].Text)
		}
		var out getTranslationStatusResult
		if err := json.Unmarshal([]byte(tr.Content[0].Text), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	flags := func(out getTranslationStatusResult) map[string]bool {
		m := map[string]bool{}
		for _, r := range append(out.Untranslated, out.Outdated...) {
			m[r.ID] = r.HasPendingProposal
		}
		return m
	}

	reader := &auth.User{ID: "reader-1", Role: auth.RoleReader}
	got := flags(call(reader, `{"target_lang": "en"}`))
	if _, ok := got[untranslated]; !ok {
		t.Fatalf("reader translation status lacks the untranslated article: %v", got)
	}
	for id, has := range got {
		if has {
			t.Errorf("reader sees has_pending_proposal on %s", id)
		}
	}
	readerOutdated := call(reader, `{"target_lang": "en"}`).Outdated
	if len(readerOutdated) != 1 || readerOutdated[0].ID != enID || readerOutdated[0].HasPendingProposal {
		t.Errorf("reader outdated = %+v", readerOutdated)
	}

	// 執筆チームには返す。
	team := flags(call(&auth.User{ID: writerA.ID, Role: auth.RoleWriter}, `{"target_lang": "en"}`))
	if !team[untranslated] || !team[enID] {
		t.Errorf("team translation status flags = %v", team)
	}

	// 詳細（cms_get_article）でも読者には返さない。
	res, rpcErr := env.server.callTool(context.Background(), reader, callToolParams{Name: "cms_get_article", Arguments: json.RawMessage(`{"article_id": "` + enID + `"}`)})
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	var detail map[string]any
	if err := json.Unmarshal([]byte(res.(callToolResult).Content[0].Text), &detail); err != nil {
		t.Fatal(err)
	}
	if detail["has_pending_proposal"] != false || detail["pending_proposal"] != nil {
		t.Errorf("reader article detail exposes proposal: %v / %v", detail["has_pending_proposal"], detail["pending_proposal"])
	}
}

func TestApplyProposal(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var logs bytes.Buffer
	var publishedCalls atomic.Int32
	env := newReaderActionTestEnv(t, Config{
		Now:                func() time.Time { return now },
		Logger:             log.New(&logs, "", 0),
		OnArticlePublished: func() { publishedCalls.Add(1) },
		MediaByURL: func(_ context.Context, u string) (*MediaItem, error) {
			if u == "/media/valid.webp" {
				return &MediaItem{ID: "m1", URL: u}, nil
			}
			return nil, nil
		},
	})

	past := now.Add(-2 * time.Hour)
	future := now.Add(2 * time.Hour)
	pubID := env.seed(article.Article{Title: "公開中タイトル", Slug: "live-post", ContentMarkdown: "公開本文", Excerpt: "元の抜粋", FeaturedImage: "/media/old.webp", AuthorID: writerA.ID, CategoryID: categoryResearch, Status: article.StatusPublished, PublishedAt: &past})
	schedID := env.seed(article.Article{Title: "予約中タイトル", Slug: "sched-post", ContentMarkdown: "予約本文", AuthorID: writerA.ID, Status: article.StatusPublished, PublishedAt: &future})
	reviewID := env.seed(article.Article{Title: "校閲中タイトル", Slug: "rev-post", ContentMarkdown: "校閲本文", AuthorID: writerA.ID, Status: article.StatusReview})
	draftID := env.seed(article.Article{Title: "下書きタイトル", Slug: "draft-post", ContentMarkdown: "下書き本文", AuthorID: writerA.ID, Status: article.StatusDraft})

	// 公開記事への変更案（title, content_markdown, excerpt, featured_image_url）
	const secretBody = "## 新見出し\n\nSECRET-APPLIED-BODY"
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{
		"article_id":         pubID,
		"title":              "更新後タイトル",
		"content_markdown":   secretBody,
		"excerpt":            "",
		"featured_image_url": "/media/valid.webp",
	}, nil)
	prop, err := LoadProposal(context.Background(), env.db, pubID)
	if err != nil || prop == nil {
		t.Fatalf("LoadProposal = %+v, %v", prop, err)
	}

	// 執筆者は自分の案であっても反映できない。
	expectContains(t, env.toolErr(writerA.ID, "cms_apply_proposal", map[string]any{"article_id": pubID}), "編集者・管理者のみ")
	// proposal_id ミスマッチは拒否。
	expectContains(t, env.toolErr(editor.ID, "cms_apply_proposal", map[string]any{"article_id": pubID, "proposal_id": "wrong-id"}), "新しい案に置き換わったか、すでに破棄されています")
	if still, _ := LoadProposal(context.Background(), env.db, pubID); still == nil {
		t.Fatal("proposal vanished after failed apply")
	}

	// 編集者が反映する。
	var res applyProposalResult
	env.toolOK(editor.ID, "cms_apply_proposal", map[string]any{"article_id": pubID, "proposal_id": prop.ID}, &res)
	if res.ProposalID != prop.ID || res.AppliedKind != ProposalEdit || res.Article.Status != article.StatusPublished ||
		res.Article.Title != "更新後タイトル" || res.Article.Slug != "live-post" || res.Article.CategoryID != categoryResearch {
		t.Fatalf("apply result = %+v", res)
	}
	if gone, _ := LoadProposal(context.Background(), env.db, pubID); gone != nil {
		t.Errorf("proposal not deleted after apply: %+v", gone)
	}
	a := env.article(pubID)
	if a.Status != article.StatusPublished || a.Title != "更新後タイトル" || a.ContentMarkdown != secretBody ||
		!strings.Contains(a.ContentHTML, "<h2") || a.Excerpt != "" || a.FeaturedImage != "/media/valid.webp" ||
		a.PublishedAt == nil || !a.PublishedAt.Equal(past) || a.LastEditedBy != editor.ID {
		t.Errorf("applied published article = %+v", a)
	}
	if revs := revisionComments(t, env, pubID); len(revs) != 2 || revs[0] != "変更案を反映する前の版" || !strings.HasPrefix(revs[1], "変更案を反映") {
		t.Errorf("revisions = %v", revs)
	}
	if !slices.Contains(env.changedIDs(), pubID) {
		t.Errorf("OnArticleChanged not called for %s", pubID)
	}
	if publishedCalls.Load() != 1 {
		t.Errorf("OnArticlePublished calls = %d, want 1", publishedCalls.Load())
	}
	if strings.Contains(logs.String(), secretBody) {
		t.Errorf("secret body leaked into audit log: %s", logs.String())
	}
	expectContains(t, logs.String(), `mcp: write tool=cms_apply_proposal article=`+pubID+` user="sato"`)

	// scheduled / review / draft の各ステータスが保持される。
	for _, tc := range []struct {
		id         string
		wantStatus article.Status
	}{
		{schedID, article.StatusScheduled},
		{reviewID, article.StatusReview},
		{draftID, article.StatusDraft},
	} {
		newT := "変更後-" + tc.id
		tp := seedTestProposal(t, env, Proposal{
			ArticleID: tc.id, Kind: ProposalEdit, ProposedBy: writerA.ID, Channel: ProposalChannelMCP,
			Changes: ProposalChanges{Title: &newT},
		})
		var r applyProposalResult
		env.toolOK(admin.ID, "cms_apply_proposal", map[string]any{"article_id": tc.id, "proposal_id": tp.ID}, &r)
		if r.Article.Status != tc.wantStatus || env.article(tc.id).Title != newT {
			t.Errorf("%s: got status=%s title=%q, want status=%s", tc.id, r.Article.Status, env.article(tc.id).Title, tc.wantStatus)
		}
	}
}

func TestApplyProposalTranslationAndOutdated(t *testing.T) {
	env := newReaderActionTestEnv(t, Config{})
	jaID := env.seed(article.Article{Title: "日本語原文", ContentMarkdown: "原文の本文", AuthorID: writerA.ID, Status: article.StatusPublished, Lang: "ja"})
	enID := env.seed(article.Article{
		Title: "Old EN", ContentMarkdown: "Old body", AuthorID: writerA.ID, Status: article.StatusPublished,
		Lang: "en", TranslationGroupID: jaID, SourceArticleID: sql.NullString{String: jaID, Valid: true}, IsOutdated: true,
	})
	src := env.article(jaID)

	// 原文が最新なら is_outdated をクリアする。
	t1, b1 := "Synced EN", "Synced body"
	p1 := seedTestProposal(t, env, Proposal{
		ArticleID: enID, Kind: ProposalTranslationSync, ProposedBy: writerA.ID, Channel: ProposalChannelMCP,
		SourceArticleID: jaID, SourceBase: SourceFingerprint(src), SourceLang: "ja",
		Changes: ProposalChanges{Title: &t1, ContentMarkdown: &b1},
	})
	var r1 applyProposalResult
	env.toolOK(editor.ID, "cms_apply_proposal", map[string]any{"article_id": enID, "proposal_id": p1.ID}, &r1)
	if env.article(enID).IsOutdated || r1.SourceWarning != "" {
		t.Errorf("expected outdated cleared for current source, got outdated=%v warning=%q", env.article(enID).IsOutdated, r1.SourceWarning)
	}

	// 原文が案の作成後に更新された場合、反映後も is_outdated=true のまま残し source_warning を返す。
	oldFingerprint := SourceFingerprint(env.article(jaID))
	mustExec(t, env.db, `UPDATE articles SET content_markdown = '更新された原文' WHERE id = ?`, jaID)
	t2, b2 := "Stale EN", "Stale body"
	p2 := seedTestProposal(t, env, Proposal{
		ArticleID: enID, Kind: ProposalTranslationSync, ProposedBy: writerA.ID, Channel: ProposalChannelMCP,
		SourceArticleID: jaID, SourceBase: oldFingerprint, SourceLang: "ja",
		Changes: ProposalChanges{Title: &t2, ContentMarkdown: &b2},
	})
	var r2 applyProposalResult
	env.toolOK(editor.ID, "cms_apply_proposal", map[string]any{"article_id": enID, "proposal_id": p2.ID}, &r2)
	if !env.article(enID).IsOutdated || r2.SourceWarning == "" {
		t.Errorf("expected outdated kept and warning set, got outdated=%v warning=%q", env.article(enID).IsOutdated, r2.SourceWarning)
	}

	// 日本語原文に変更案を反映したら、同じグループの翻訳に is_outdated=1 が立つ。
	mustExec(t, env.db, `UPDATE articles SET is_outdated = 0 WHERE id = ?`, enID)
	newJaBody := "日本語の本文を変更"
	p3 := seedTestProposal(t, env, Proposal{
		ArticleID: jaID, Kind: ProposalEdit, ProposedBy: writerA.ID, Channel: ProposalChannelMCP,
		Changes: ProposalChanges{ContentMarkdown: &newJaBody},
	})
	env.toolOK(editor.ID, "cms_apply_proposal", map[string]any{"article_id": jaID, "proposal_id": p3.ID}, nil)
	if !env.article(enID).IsOutdated {
		t.Errorf("expected peer EN translation to become outdated after JA source proposal applied")
	}
}

func TestApplyProposalPublicOnlyAndValidation(t *testing.T) {
	// PublicOnly では DB 上で有効にしていても拒否され tools/list に出ない（API トークン / OAuth 両方）。
	f := newOAuthFixture(t, Config{PublicOnly: true, BaseURL: "https://example.jp"})
	f.store.SetClock(time.Now)
	env := f.env
	env.allowReaderActions(ReaderActions()...)
	id := env.seed(article.Article{Title: "公開中", ContentMarkdown: "元の本文", AuthorID: writerA.ID, Status: article.StatusPublished})
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": id, "content_markdown": "提案本文"}, nil)

	set, err := f.store.ExchangeCode(context.Background(), f.issueCode(t, admin.ID), f.client.ClientID, testRedirect, testVerifier)
	if err != nil {
		t.Fatal(err)
	}
	oauth := map[string]string{"Authorization": "Bearer " + set.AccessToken}
	for _, headers := range []map[string]string{nil, oauth} {
		var listed struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": map[string]any{}})
		r := env.post(admin.ID, string(b), headers)
		if r.Status != http.StatusOK {
			t.Fatalf("tools/list status = %d", r.Status)
		}
		if err := json.Unmarshal(checkEnvelope(t, []byte(r.Body)).Result, &listed); err != nil {
			t.Fatal(err)
		}
		for _, tl := range listed.Tools {
			if tl.Name == "cms_apply_proposal" {
				t.Errorf("PublicOnly exposed cms_apply_proposal")
			}
		}
		callBody, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{
			"name": "cms_apply_proposal", "arguments": map[string]any{"article_id": id},
		}})
		cr := env.post(admin.ID, string(callBody), headers)
		var res toolResult
		if err := json.Unmarshal(checkEnvelope(t, []byte(cr.Body)).Result, &res); err != nil {
			t.Fatal(err)
		}
		if !res.IsError {
			t.Fatalf("PublicOnly allowed cms_apply_proposal")
		}
		expectContains(t, res.Content[0].Text, "公開サーバーでは AI アプリから使えません")
	}
	if env.article(id).ContentMarkdown != "元の本文" {
		t.Errorf("article modified on PublicOnly")
	}

	// バリデーション: 空タイトルや無効なアイキャッチ画像は反映を拒否し、変更案を残す。
	local := newReaderActionTestEnv(t, Config{
		MediaByURL: func(context.Context, string) (*MediaItem, error) { return nil, nil },
	})
	lid := local.seed(article.Article{Title: "元のタイトル", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusPublished})
	blank := "   "
	pb := seedTestProposal(t, local, Proposal{ArticleID: lid, Kind: ProposalEdit, ProposedBy: writerA.ID, Channel: ProposalChannelMCP, Changes: ProposalChanges{Title: &blank}})
	expectContains(t, local.toolErr(editor.ID, "cms_apply_proposal", map[string]any{"article_id": lid, "proposal_id": pb.ID}), "title を空にはできません")
	if p, _ := LoadProposal(context.Background(), local.db, lid); p == nil {
		t.Error("proposal deleted despite validation error")
	}

	badImg := "/media/missing.webp"
	pi := seedTestProposal(t, local, Proposal{ArticleID: lid, Kind: ProposalEdit, ProposedBy: writerA.ID, Channel: ProposalChannelMCP, Changes: ProposalChanges{FeaturedImage: &badImg}})
	expectContains(t, local.toolErr(editor.ID, "cms_apply_proposal", map[string]any{"article_id": lid, "proposal_id": pi.ID}), "メディアライブラリ")
	if p, _ := LoadProposal(context.Background(), local.db, lid); p == nil {
		t.Error("proposal deleted despite invalid featured image")
	}

	// ロック中・チェックアウト中は反映を拒否し、変更案も記事もそのまま残す。
	locker := lock.NewLocker(local.db, 0)
	if _, err := locker.Acquire(context.Background(), lid, writerB.ID); err != nil {
		t.Fatal(err)
	}
	expectContains(t, local.toolErr(editor.ID, "cms_apply_proposal", map[string]any{"article_id": lid, "proposal_id": pi.ID}), "編集中")
	_ = locker.Release(context.Background(), lid, writerB.ID)
	if p, _ := LoadProposal(context.Background(), local.db, lid); p == nil {
		t.Error("proposal deleted while locked")
	}

	// ゴミ箱の記事には反映できない。
	trashed := local.seed(article.Article{Title: "ゴミ箱", AuthorID: writerA.ID, Status: article.StatusDeleted})
	newTitle := "ゴミ箱への提案"
	pt := seedTestProposal(t, local, Proposal{ArticleID: trashed, Kind: ProposalEdit, ProposedBy: writerA.ID, Channel: ProposalChannelMCP, Changes: ProposalChanges{Title: &newTitle}})
	expectContains(t, local.toolErr(editor.ID, "cms_apply_proposal", map[string]any{"article_id": trashed, "proposal_id": pt.ID}), "ゴミ箱")
}
