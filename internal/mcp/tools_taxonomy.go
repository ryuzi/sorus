package mcp

import (
	"context"
	"encoding/json"
	"strings"

	"sorus/internal/auth"
)

// カテゴリの作成（cms_create_category）。管理画面のカテゴリ設定と同じく編集者・管理者だけが行え、検査も同じ
// （Config.CreateCategory）。作ったばかりのカテゴリには記事が無い。サイト構成がそのスラッグへ先にリンクしていれば
// 次の反映でサイトに出るが、この作成からは反映を始めない（サイトへの反映は管理者が許可したときだけ）。名前・スラッグの変更と
// 削除は公開中の記事の URL や一覧を変えるため、MCP では扱わない（管理画面で行う）。

// NewCategory は cms_create_category で作るカテゴリ。値は前後の空白を除いてから渡す。
type NewCategory struct {
	Name        string
	Slug        string
	Description string
	// NameEn・DescriptionEn は英語ページに出す名前と説明（任意。空なら日本語の値を出す）。
	NameEn        string
	DescriptionEn string
}

// Category はカテゴリ1件。
type Category struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Slug          string `json:"slug"`
	Description   string `json:"description,omitempty"`
	NameEn        string `json:"name_en,omitempty"`
	DescriptionEn string `json:"description_en,omitempty"`
}

type createCategoryArgs struct {
	Name          string `json:"name"`
	Slug          string `json:"slug"`
	Description   string `json:"description"`
	NameEn        string `json:"name_en"`
	DescriptionEn string `json:"description_en"`
}

type createCategoryResult struct {
	Category Category `json:"category"`
	Message  string   `json:"message"`
}

// taxonomyTools はカテゴリのツールを返す。
func (s *Server) taxonomyTools() []*tool {
	return []*tool{{
		info: toolInfo{
			Name:  "cms_create_category",
			Title: "カテゴリの作成",
			Description: "記事を分類するカテゴリを新しく作り、ID を返します。作る前に cms_get_site_context の categories で、似たカテゴリが無いか確かめてください。" +
				"名前（100文字以内）とスラッグ（URL の一部。/・空白は不可）は必須で、すでに使われている名前・スラッグは使えません（管理画面のカテゴリ設定と同じ検査）。" +
				"作ったカテゴリは cms_save_draft の category_id で記事に付けられます。管理画面と同じく編集者・管理者だけが使えます。" +
				"カテゴリの名前の変更・削除はできません（管理画面で行います）。",
			InputSchema: objectSchema(map[string]any{
				"name":           stringProp("カテゴリの名前（100文字以内）"),
				"slug":           stringProp("スラッグ（URL の一部。英小文字・数字・ハイフンが無難。/ と空白は使えない）"),
				"description":    stringProp("説明（任意、1000文字以内）"),
				"name_en":        stringProp("英語ページに出す名前（任意、100文字以内。空なら name を出す）"),
				"description_en": stringProp("英語ページに出す説明（任意、1000文字以内。空なら description を出す）"),
			}, "name", "slug"),
			Annotations: &toolAnnotations{Title: "カテゴリの作成"},
		},
		run: s.toolCreateCategory,
	}}
}

func (s *Server) toolCreateCategory(ctx context.Context, user *auth.User, raw json.RawMessage) (any, error) {
	if user == nil || !canSeeAll(user) {
		return nil, toolErrKey("mcp_err_133")
	}
	if s.cfg.PublicOnly {
		// 公開サーバーのカテゴリは PC の SORUS から反映する（同期で上書きされる）。
		return nil, toolErrKey("mcp_err_134")
	}
	if s.cfg.CreateCategory == nil {
		return nil, toolErrKey("mcp_err_135")
	}
	var args createCategoryArgs
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	c, err := s.cfg.CreateCategory(ctx, NewCategory{
		Name: strings.TrimSpace(args.Name), Slug: strings.TrimSpace(args.Slug), Description: strings.TrimSpace(args.Description),
		NameEn: strings.TrimSpace(args.NameEn), DescriptionEn: strings.TrimSpace(args.DescriptionEn),
	})
	if err != nil {
		return nil, err
	}
	return createCategoryResult{Category: c, Message: tr(ctx, "mcp_msg_category_created")}, nil
}
