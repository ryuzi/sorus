package mcp

import (
	"database/sql"
	"slices"
	"testing"

	"sorus/internal/article"
	"sorus/internal/revision"
)

// 原文（日本語）の下書きのタイトル・本文を AI アプリが直接保存したら、管理画面の保存（handlers_article.go）と同じく、
// 同じ翻訳グループの他の言語の版を要更新にする。タイトル・本文が変わらない保存（抜粋だけ）では印を付けない。
func TestSaveDraftMarksTranslationsOutdated(t *testing.T) {
	env := newTestEnv(t, Config{})
	src := env.seed(article.Article{Title: "原文", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusDraft, Lang: "ja"})
	en := env.seed(article.Article{Title: "Source", ContentMarkdown: "Body", AuthorID: writerA.ID, Status: article.StatusPublished,
		Lang: "en", TranslationGroupID: src, SourceArticleID: sql.NullString{String: src, Valid: true}})

	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": src, "excerpt": "抜粋だけ"}, nil)
	if env.article(en).IsOutdated {
		t.Fatal("translation marked outdated although the title and body did not change")
	}
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": src, "content_markdown": "直した本文"}, nil)
	if !env.article(en).IsOutdated {
		t.Error("translation is not marked outdated after the source body changed")
	}
	if env.article(src).IsOutdated {
		t.Error("the source itself was marked outdated")
	}

	mustExec(t, env.db, `UPDATE articles SET is_outdated = 0 WHERE id = ?`, en)
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": src, "title": "直した原文"}, nil)
	if !env.article(en).IsOutdated {
		t.Error("translation is not marked outdated after the source title changed")
	}
}

// WordPress から取り込んだ下書きのように版の無い記事を AI アプリが初めて直接保存するときは、書き換える前の状態を版に残す
// （ai-editing.md E2: 下書きは版の履歴で戻せる）。今のタイトル・本文と同じ版が最新にあれば足さない。タイトル・本文を変えない
// 保存では、保存後の版がそのまま元の状態になるため足さない。
func TestSaveDraftKeepsUnsnapshottedOriginal(t *testing.T) {
	env := newTestEnv(t, Config{})
	imported := env.seed(article.Article{Title: "取り込んだ記事", ContentMarkdown: "取り込んだ本文", AuthorID: writerA.ID, Status: article.StatusDraft})

	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": imported, "content_markdown": "AI が直した本文"}, nil)
	if got := revisionComments(t, env, imported); !slices.Equal(got, []string{"AIアプリの保存前の自動保存", "下書き保存（MCP: test）"}) {
		t.Fatalf("revisions = %v", got)
	}
	first, err := revision.NewService(env.db).GetRevision(t.Context(), imported, 1)
	if err != nil {
		t.Fatal(err)
	}
	if first.Title != "取り込んだ記事" || first.ContentMarkdown != "取り込んだ本文" {
		t.Errorf("revision 1 = %q / %q, want the imported title and body", first.Title, first.ContentMarkdown)
	}

	// 2回目からは最新の版が今の状態と同じため、保存前の版は足さない。
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": imported, "content_markdown": "もう一度直した本文"}, nil)
	if got := revisionComments(t, env, imported); len(got) != 3 || got[2] != "下書き保存（MCP: test）" {
		t.Errorf("revisions after the second save = %v", got)
	}

	// タイトル・本文を変えない保存では、保存後の版が元の状態そのものになる。
	other := env.seed(article.Article{Title: "別の取り込み", ContentMarkdown: "別の本文", AuthorID: writerA.ID, Status: article.StatusDraft})
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": other, "slug": "other-import"}, nil)
	if got := revisionComments(t, env, other); !slices.Equal(got, []string{"下書き保存（MCP: test）"}) {
		t.Errorf("revisions after a slug-only save = %v", got)
	}
}

// 編集ロックは利用者ごとのため、同じ利用者が管理画面で記事を公開する保存は、MCP が下書きを読んでロックを持っている間にも通る。
// その後に MCP の保存が古い下書き（status = draft）を書き戻して公開を取り下げないよう、保存は読んだときの版（状態・更新日時）の
// ままのときだけ行い、変わっていたら何も変えずに読み直すよう伝える。
func TestSaveDraftDoesNotOverwriteArticlePublishedMeanwhile(t *testing.T) {
	env := newTestEnv(t, Config{})
	id := env.seed(article.Article{Title: "下書き", ContentMarkdown: "前の本文", AuthorID: editor.ID, Status: article.StatusDraft})
	orig := beforeDraftWrite
	t.Cleanup(func() { beforeDraftWrite = orig })
	beforeDraftWrite = func(articleID string) {
		a := env.article(articleID)
		a.Status, a.ContentMarkdown = article.StatusPublished, "人が公開した本文"
		if err := article.NewService(env.db).Save(a); err != nil {
			t.Errorf("publish in the admin UI: %v", err)
		}
	}

	expectContains(t, env.toolErr(editor.ID, "cms_save_draft", map[string]any{"article_id": id, "content_markdown": "AI の本文"}),
		"記事が変わった", "保存しませんでした", "cms_get_article")
	a := env.article(id)
	if a.Status != article.StatusPublished || a.ContentMarkdown != "人が公開した本文" {
		t.Errorf("after the refused MCP save = %s %q, want the article published by the person", a.Status, a.ContentMarkdown)
	}
	if got := revisionComments(t, env, id); len(got) != 0 {
		t.Errorf("revisions recorded for a refused save: %v", got)
	}
	if by := lockedBy(t, env, id); by != "" {
		t.Errorf("lock left by %q", by)
	}
}

// 英語版の下書きを読んだ後に日本語の原文が保存されて英語版に要更新の印が立ったら、英語版の保存はその印を消さずに断る（原文の保存は
// 英語版の更新日時を変えないため、印も版に含めて照合する）。抜粋だけの保存は原文に合わせた版ではないため、印を外さない。
func TestSaveTranslationKeepsOutdatedMarkSetMeanwhile(t *testing.T) {
	env := newTestEnv(t, Config{})
	src := env.seed(article.Article{Title: "原文", ContentMarkdown: "本文", AuthorID: writerA.ID, Status: article.StatusDraft, Lang: "ja"})
	en := env.seed(article.Article{Title: "Source", ContentMarkdown: "Body", AuthorID: writerA.ID, Status: article.StatusDraft,
		Lang: "en", TranslationGroupID: src, SourceArticleID: sql.NullString{String: src, Valid: true}})

	orig := beforeDraftWrite
	t.Cleanup(func() { beforeDraftWrite = orig })
	for _, args := range []map[string]any{
		{"article_id": en, "content_markdown": "Translated body"},
		{"article_id": en, "excerpt": "Summary"},
	} {
		mustExec(t, env.db, `UPDATE articles SET is_outdated = 0 WHERE id = ?`, en)
		beforeDraftWrite = func(articleID string) {
			if articleID != en {
				return
			}
			// 英語版を読んだ後に、原文の保存が英語版を要更新にする（別の利用者の管理画面・別の AI 接続など）。
			if err := article.NewService(env.db).MarkTranslationsOutdated(t.Context(), src, src); err != nil {
				t.Error(err)
			}
		}
		expectContains(t, env.toolErr(writerA.ID, "cms_save_draft", args), "記事が変わった", "保存しませんでした")
		if a := env.article(en); !a.IsOutdated || a.ContentMarkdown != "Body" || a.Excerpt != "" {
			t.Errorf("%v: after the refused save outdated=%v body=%q excerpt=%q, want the mark kept and nothing saved",
				args, a.IsOutdated, a.ContentMarkdown, a.Excerpt)
		}
	}
	beforeDraftWrite = orig

	// 印の立った英語版を読み直して抜粋だけを保存しても、印は外さない。本文を直す保存で外す。
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": en, "excerpt": "Summary"}, nil)
	if a := env.article(en); !a.IsOutdated || a.Excerpt != "Summary" {
		t.Errorf("excerpt-only save: outdated=%v excerpt=%q, want the mark kept", a.IsOutdated, a.Excerpt)
	}
	env.toolOK(writerA.ID, "cms_save_draft", map[string]any{"article_id": en, "content_markdown": "Translated body"}, nil)
	if a := env.article(en); a.IsOutdated || a.ContentMarkdown != "Translated body" {
		t.Errorf("body save: outdated=%v body=%q, want the mark cleared", a.IsOutdated, a.ContentMarkdown)
	}
}

// 版の無い下書き（取り込んだ記事など）を AI アプリが直接保存した直後に要求が中断されても（切断・停止）、書き換える前のタイトル・本文は
// 記事の書き込みと同じトランザクションで版に残っており、元の原稿を失わない。
func TestSaveDraftKeepsOriginalWhenInterruptedAfterTheWrite(t *testing.T) {
	env := newTestEnv(t, Config{})
	imported := env.seed(article.Article{Title: "取り込んだ記事", ContentMarkdown: "取り込んだ本文", AuthorID: writerA.ID, Status: article.StatusDraft})
	orig := afterDraftWrite
	t.Cleanup(func() { afterDraftWrite = orig })
	afterDraftWrite = func(string) { panic("request interrupted") }

	r := env.rpc(writerA.ID, "tools/call", map[string]any{"name": "cms_save_draft",
		"arguments": map[string]any{"article_id": imported, "content_markdown": "AI が直した本文"}})
	if r.Error == nil {
		t.Fatalf("the interrupted call returned %s", r.Result)
	}
	if a := env.article(imported); a.ContentMarkdown != "AI が直した本文" {
		t.Fatalf("article = %q, want the saved body (the interruption is after the write)", a.ContentMarkdown)
	}
	first, err := revision.NewService(env.db).GetRevision(t.Context(), imported, 1)
	if err != nil {
		t.Fatalf("the original was not kept as a revision: %v", err)
	}
	if first.Title != "取り込んだ記事" || first.ContentMarkdown != "取り込んだ本文" {
		t.Errorf("revision 1 = %q / %q, want the imported title and body", first.Title, first.ContentMarkdown)
	}
}
