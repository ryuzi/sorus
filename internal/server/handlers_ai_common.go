package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/labstack/echo/v4"

	"sorus/internal/ai"
)

// maxAITextRunes は AI に送る本文の上限（文字数）。長すぎる本文で API の上限やタイムアウトに当たらないようにする。
const maxAITextRunes = 20000

// aiRequestTimeout は AI を呼ぶ1回の要求の上限時間。すべての /admin/ai/* と全文翻訳で同じにする。
const aiRequestTimeout = 2 * time.Minute

// aiRequest は prepareAI に渡す、AI を呼ぶ要求の共通の入力。
type aiRequest struct {
	// Kind は要求で選ばれた「使う AI」（空ならメイン）。
	Kind string
	// PlainTranslate は自由指示の無い翻訳か。そうなら設定の「翻訳に使う AI」を優先し、DeepL も使える。
	// それ以外の操作は文章を書ける AI（ai.Editor）が要る。
	PlainTranslate bool
	// Text は空・2万字の検査と、過去記事の検索に使う入力。
	Text string
	// AllowEmpty は Text が空でもよいか（全文翻訳で本文が空の記事など）。
	AllowEmpty bool
	// UseRAG・ArticleID は過去記事を参照するか、と参照から除く記事。
	UseRAG    bool
	ArticleID string
}

// aiCall は prepareAI が決めた、1回の AI 呼び出しに使うもの。
type aiCall struct {
	Provider ai.Provider
	// Ctx は aiRequestTimeout と、参照する過去記事（RAGUsed のとき）を持つ。使い終わったら Cancel を呼ぶ。
	Ctx    context.Context
	Cancel context.CancelFunc
	// RAGUsed は過去記事を参考資料として AI に1件以上渡したか（検索が無効・ヒットなし・DeepL では false）。
	RAGUsed bool
}

// aiFormRequest はフォームの provider・use_rag・article_id で aiRequest を作る。
func aiFormRequest(c echo.Context, text string) aiRequest {
	return aiRequest{
		Kind:      c.FormValue("provider"),
		Text:      text,
		UseRAG:    strings.EqualFold(c.FormValue("use_rag"), "true"),
		ArticleID: c.FormValue("article_id"),
	}
}

// prepareAI はすべての /admin/ai/* と全文翻訳が通る共通の前処理。プロバイダーを決め、入力を検査し、過去記事を
// 参照するなら取得して、タイムアウト付きの ctx を返す。プロバイダーが未設定なら設定ガイド（configured:false）を
// 応答してから (nil, nil) を返すので、呼び出し側は call が nil ならその err をそのまま返す。
func (s *Server) prepareAI(c echo.Context, req aiRequest) (*aiCall, error) {
	provider, err := s.providerForAIRequest(c, req)
	if err != nil {
		return nil, err
	}
	if !ai.IsConfigured(provider) {
		return nil, c.JSON(http.StatusOK, aiResponse{Guide: aiSetupGuideFor(provider)})
	}
	_, canWrite := provider.(ai.Editor)
	if !req.PlainTranslate && !canWrite {
		return nil, echo.NewHTTPError(http.StatusBadRequest, newLocalizedError("ai_err_edit_needs_llm"))
	}
	if !req.AllowEmpty && strings.TrimSpace(req.Text) == "" {
		return nil, echo.NewHTTPError(http.StatusBadRequest, newLocalizedError("ai_err_body_required"))
	}
	if err := checkAITextLength(req.Text); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(c.Request().Context(), aiRequestTimeout)
	call := &aiCall{Provider: provider, Ctx: ctx, Cancel: cancel}
	// DeepL（文章を書けない翻訳専用の AI）は過去記事を参考にできないので取得しない。
	if req.UseRAG && canWrite {
		chunks, err := ai.RetrieveRAGContext(ctx, s.ragService.Load(), req.Text, req.ArticleID)
		if err != nil {
			cancel()
			c.Logger().Warnf("rag: retrieve context: %v", err)
			return nil, echo.NewHTTPError(http.StatusBadGateway, newLocalizedError("ai_err_rag_failed"))
		}
		call.Ctx = ai.WithRAGContext(ctx, chunks)
		call.RAGUsed = ai.HasRAGContext(chunks)
	}
	return call, nil
}

// checkAITextLength は text が AI に送れる長さ（2万字まで）かを確かめ、超えていれば 413 を返す。
// どのエンドポイントでも同じ文言にする。
func checkAITextLength(text string) error {
	if utf8.RuneCountInString(text) > maxAITextRunes {
		return echo.NewHTTPError(http.StatusRequestEntityTooLarge, newLocalizedError("ai_err_text_too_long"))
	}
	return nil
}

// providerForAIRequest は要求に使うプロバイダーを決める。自由指示の無い翻訳は、設定の「翻訳に使う AI」が決まって
// いればそれを使う（用語集・DeepL を使い分けるために管理者が決めた設定のため）。それ以外は「使う AI」（無ければ
// メイン）。プロバイダーは要求ごとに1度だけ決め、処理の途中で設定が保存されても同じプロバイダーで最後まで行う。
func (s *Server) providerForAIRequest(c echo.Context, req aiRequest) (ai.Provider, error) {
	kind := strings.TrimSpace(req.Kind)
	if req.PlainTranslate {
		if saved, _ := s.loadAIConfig(); saved.TranslationProvider != "" {
			kind = saved.TranslationProvider
		}
	}
	p, err := s.aiProviderFor(kind)
	if errors.Is(err, errUnknownAIProvider) {
		return nil, echo.NewHTTPError(http.StatusBadRequest, newLocalizedError("ai_err_unknown_provider"))
	}
	if err != nil {
		c.Logger().Warnf("ai: build requested provider: %v", err)
		return nil, echo.NewHTTPError(http.StatusBadGateway, newLocalizedError("ai_err_settings_unreadable"))
	}
	return p, nil
}
