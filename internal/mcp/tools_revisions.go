package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"sorus/internal/auth"
	"sorus/internal/revision"
)

// 版の履歴の閲覧。保存・校閲申請・公開のたびに記録したタイトル・本文の版を、管理画面の「版の履歴」と同じく
// 執筆チーム（執筆者・編集者・管理者）が見られる。版のメモ（comment）には、AI アプリから変えた版なら「（MCP: 接続の名前）」が
// 入っている。版への復元の道具は作らない（版を取り出して cms_save_draft で保存するのと同じため）。人が戻すときは編集画面の「版の履歴」→「編集欄に反映」へ案内する。

type listRevisionsArgs struct {
	ArticleID string `json:"article_id"`
}

type getRevisionArgs struct {
	ArticleID   string `json:"article_id"`
	RevisionNum int    `json:"revision_num"`
}

// revisionRow は cms_list_revisions の1行。
type revisionRow struct {
	RevisionNum int       `json:"revision_num"`
	CreatedAt   time.Time `json:"created_at"`
	Author      string    `json:"author"`
	// Comment は版のメモ（「下書き保存（MCP: 接続の名前）」など）。
	Comment string `json:"comment"`
	Title   string `json:"title"`
	// Chars は本文の文字数。
	Chars int `json:"chars"`
	// IsCurrent は今の記事とタイトル・本文が同じ版か。
	IsCurrent bool `json:"is_current,omitempty"`
}

type listRevisionsResult struct {
	ArticleID string        `json:"article_id"`
	Revisions []revisionRow `json:"revisions"`
	// HistoryURL は人が差分を見て版に戻せる SORUS の編集画面の「版の履歴」。管理画面の無い公開サーバーでは空。
	HistoryURL string `json:"history_url,omitempty"`
	Message    string `json:"message"`
}

type getRevisionResult struct {
	ArticleID       string    `json:"article_id"`
	RevisionNum     int       `json:"revision_num"`
	CreatedAt       time.Time `json:"created_at"`
	Author          string    `json:"author"`
	Comment         string    `json:"comment"`
	Title           string    `json:"title"`
	ContentMarkdown string    `json:"content_markdown"`
	IsCurrent       bool      `json:"is_current"`
	HistoryURL      string    `json:"history_url,omitempty"`
	Message         string    `json:"message"`
}

// revisionTools は版の履歴のツールを返す。
func (s *Server) revisionTools() []*tool {
	return []*tool{
		{
			info: toolInfo{
				Name:  "cms_list_revisions",
				Title: "版の履歴",
				Description: fmt.Sprintf("記事の版（保存・校閲申請・公開のたびに記録したタイトルと本文。最大 %d 版）を新しい順に一覧します。", revision.MaxRevisions) +
					"各版の番号・日時・保存した人・メモ（AI アプリから変えた版は「（MCP: 接続の名前）」付き）・タイトル・本文の文字数を返します。" +
					"版の本文は cms_get_revision で取得できます。版に戻すには、cms_get_revision で取り出したタイトル・本文を cms_save_draft で保存します（下書きはそのまま保存、公開中・予約中・校閲待ちの記事は変更案になります）。人が戻すときは、編集画面の「版の履歴」で「編集欄に反映」して保存します（history_url を利用者に伝えてください）。" +
					"記録されるのはタイトルと本文だけです（抜粋・スラッグ・カテゴリは含みません）。執筆者・編集者・管理者が使えます。",
				InputSchema: objectSchema(map[string]any{"article_id": stringProp("記事の ID")}, "article_id"),
				Annotations: &toolAnnotations{Title: "版の履歴", ReadOnlyHint: true, IdempotentHint: true},
			},
			run: s.toolListRevisions,
		},
		{
			info: toolInfo{
				Name:  "cms_get_revision",
				Title: "版の取得",
				Description: "記事の版のタイトルと本文（Markdown）を取得します。版の番号は cms_list_revisions で分かります。" +
					"版に戻すには、ここで取り出したタイトル・本文を cms_save_draft で保存してください（下書きはそのまま保存、公開中・予約中・校閲待ちの記事は変更案になり、人が編集画面で差分を確かめて反映します）。" +
					"人が戻すときは、編集画面の「版の履歴」で「編集欄に反映」して保存します。執筆者・編集者・管理者が使えます。",
				InputSchema: objectSchema(map[string]any{
					"article_id":   stringProp("記事の ID"),
					"revision_num": integerProp("版の番号（1始まり）", 1, 0),
				}, "article_id", "revision_num"),
				Annotations: &toolAnnotations{Title: "版の取得", ReadOnlyHint: true, IdempotentHint: true},
			},
			run: s.toolGetRevision,
		},
	}
}

// historyURL は記事 id の編集画面の「版の履歴」の URL を返す。管理画面の無い公開サーバーでは空。
func (s *Server) historyURL(id string) string {
	_, url := s.editLinks(id)
	if url == "" {
		return ""
	}
	return url + "#revisions"
}

func (s *Server) restoreMessage(ctx context.Context) string {
	if s.cfg.PublicOnly {
		return tr(ctx, "mcp_msg_restore_on_pc")
	}
	return tr(ctx, "mcp_msg_restore_on_editor")
}

func (s *Server) toolListRevisions(ctx context.Context, user *auth.User, raw json.RawMessage) (any, error) {
	if err := teamOnly(user, "mcp_err_179"); err != nil {
		return nil, err
	}
	var args listRevisionsArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	a, err := s.loadArticle(user, strings.TrimSpace(args.ArticleID), "")
	if err != nil {
		return nil, err
	}
	revs, err := s.revisions.ListRevisions(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	names, err := s.userNamesByID(ctx, revs)
	if err != nil {
		return nil, err
	}
	rows := make([]revisionRow, 0, len(revs))
	for _, r := range revs {
		rows = append(rows, revisionRow{
			RevisionNum: r.RevisionNum, CreatedAt: r.CreatedAt, Author: names[r.AuthorID], Comment: r.Comment,
			Title: r.Title, Chars: utf8.RuneCountInString(r.ContentMarkdown),
			IsCurrent: r.Title == a.Title && r.ContentMarkdown == a.ContentMarkdown,
		})
	}
	msg := s.restoreMessage(ctx)
	if len(rows) == 0 {
		msg = tr(ctx, "mcp_msg_no_revisions", msg)
	}
	return listRevisionsResult{ArticleID: a.ID, Revisions: rows, HistoryURL: s.historyURL(a.ID), Message: msg}, nil
}

func (s *Server) toolGetRevision(ctx context.Context, user *auth.User, raw json.RawMessage) (any, error) {
	if err := teamOnly(user, "mcp_err_179"); err != nil {
		return nil, err
	}
	var args getRevisionArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if args.RevisionNum < 1 {
		return nil, toolErrKey("mcp_err_125")
	}
	a, err := s.loadArticle(user, strings.TrimSpace(args.ArticleID), "")
	if err != nil {
		return nil, err
	}
	r, err := s.revisions.GetRevision(ctx, a.ID, args.RevisionNum)
	if errors.Is(err, revision.ErrNotFound) {
		return nil, toolErrKey("mcp_err_126", args.RevisionNum)
	}
	if err != nil {
		return nil, err
	}
	names, err := s.userNamesByID(ctx, []*revision.Revision{r})
	if err != nil {
		return nil, err
	}
	return getRevisionResult{
		ArticleID: a.ID, RevisionNum: r.RevisionNum, CreatedAt: r.CreatedAt, Author: names[r.AuthorID], Comment: r.Comment,
		Title: r.Title, ContentMarkdown: r.ContentMarkdown,
		IsCurrent:  r.Title == a.Title && r.ContentMarkdown == a.ContentMarkdown,
		HistoryURL: s.historyURL(a.ID), Message: s.restoreMessage(ctx),
	}, nil
}

// userNamesByID は版を保存した人の表示名（無ければユーザー名、消えたユーザーは「不明」）を ID ごとに返す。
func (s *Server) userNamesByID(ctx context.Context, revs []*revision.Revision) (map[string]string, error) {
	names := map[string]string{}
	for _, r := range revs {
		if _, ok := names[r.AuthorID]; ok {
			continue
		}
		var found []string
		if err := s.db.SelectContext(ctx, &found, `SELECT COALESCE(NULLIF(display_name, ''), username, '') FROM users WHERE id = ?`, r.AuthorID); err != nil {
			return nil, fmt.Errorf("revision authors: %w", err)
		}
		names[r.AuthorID] = tr(ctx, "mcp_term_unknown_person")
		if len(found) > 0 && found[0] != "" {
			names[r.AuthorID] = found[0]
		}
	}
	return names, nil
}
