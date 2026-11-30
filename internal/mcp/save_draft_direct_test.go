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
