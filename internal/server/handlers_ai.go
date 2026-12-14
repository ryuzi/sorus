package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"

	"sorus/internal/ai"
)

// aiResponse は AI アシスタント API の JSON レスポンス。使う項目は操作ごとに異なる。
type aiResponse struct {
	// Configured が false なら API キーが未設定で、Guide に設定方法を入れて返す。
	Configured bool   `json:"configured"`
	Provider   string `json:"provider,omitempty"`
	Guide      string `json:"guide,omitempty"`
	// RAGUsed は過去記事を参照したか。
	RAGUsed bool `json:"rag_used"`

	// タイトル提案（/admin/ai/suggest-titles）
	Titles []string `json:"titles,omitempty"`
	// リード文生成（/admin/ai/summarize）
	Summary string `json:"summary,omitempty"`
	// 下書き（/admin/ai/draft）
	Draft *ai.DraftResult `json:"draft,omitempty"`
}

// factCheckResponse は /admin/ai/fact-check の JSON レスポンス（判定の summary が aiResponse.Summary と重ならないよう分ける）。
type factCheckResponse struct {
	Configured bool   `json:"configured"`
	Provider   string `json:"provider,omitempty"`
	RAGUsed    bool   `json:"rag_used"`
	*ai.FactCheckResult
}

// handleAIDraft converts a topic and interview notes into an editable article draft.
func (s *Server) handleAIDraft(c echo.Context) error {
	topic := strings.TrimSpace(normalizeNewlines(c.FormValue("topic")))
	notes := strings.TrimSpace(normalizeNewlines(c.FormValue("notes")))
	extraContext := strings.TrimSpace(normalizeNewlines(c.FormValue("context")))
	combinedNotes := notes
	if extraContext != "" {
		if combinedNotes != "" {
			combinedNotes += "\n\n補足・トーン指定:\n" + extraContext
		} else {
			combinedNotes = "補足・トーン指定:\n" + extraContext
		}
	}
	if topic == "" {
		return echo.NewHTTPError(http.StatusBadRequest, newLocalizedError("ai_err_topic_required"))
	}
	call, err := s.prepareAI(c, aiFormRequest(c, strings.TrimSpace(topic+"\n\n"+combinedNotes)))
	if call == nil {
		return err
	}
	defer call.Cancel()
	generator, ok := call.Provider.(ai.DraftGenerator)
	if !ok {
		return s.aiErrorFor(c, call.Provider, ai.ErrNotConfigured)
	}
	draft, err := generator.GenerateDraft(call.Ctx, topic, combinedNotes)
	if err != nil {
		return s.aiErrorFor(c, call.Provider, err)
	}
	return c.JSON(http.StatusOK, aiResponse{Configured: true, Provider: call.Provider.Name(), RAGUsed: call.RAGUsed, Draft: draft})
}

// handleAISuggestTitles はフォームの text（記事本文）からタイトル候補を返す。
func (s *Server) handleAISuggestTitles(c echo.Context) error {
	text := normalizeNewlines(c.FormValue("text"))
	call, err := s.prepareAI(c, aiFormRequest(c, text))
	if call == nil {
		return err
	}
	defer call.Cancel()
	titles, err := call.Provider.SuggestTitles(call.Ctx, text)
	if err != nil {
		return s.aiErrorFor(c, call.Provider, err)
	}
	return c.JSON(http.StatusOK, aiResponse{Configured: true, Provider: call.Provider.Name(), RAGUsed: call.RAGUsed, Titles: titles})
}

// handleAISummarize はフォームの text（記事本文）からリード文を返す。
func (s *Server) handleAISummarize(c echo.Context) error {
	text := normalizeNewlines(c.FormValue("text"))
	call, err := s.prepareAI(c, aiFormRequest(c, text))
	if call == nil {
		return err
	}
	defer call.Cancel()
	summary, err := call.Provider.Summarize(call.Ctx, text)
	if err != nil {
		return s.aiErrorFor(c, call.Provider, err)
	}
	return c.JSON(http.StatusOK, aiResponse{Configured: true, Provider: call.Provider.Name(), RAGUsed: call.RAGUsed, Summary: summary})
}

// handleAIFactCheck は記事本文を検証し、判定と Google 検索の根拠を返す。
func (s *Server) handleAIFactCheck(c echo.Context) error {
	text := normalizeNewlines(c.FormValue("text"))
	call, err := s.prepareAI(c, aiFormRequest(c, text))
	if call == nil {
		return err
	}
	defer call.Cancel()
	checker, ok := call.Provider.(ai.FactChecker)
	if !ok {
		return s.aiErrorFor(c, call.Provider, ai.ErrNotConfigured)
	}
	result, err := checker.FactCheck(call.Ctx, text)
	if err != nil {
		return s.aiErrorFor(c, call.Provider, err)
	}
	return c.JSON(http.StatusOK, factCheckResponse{Configured: true, Provider: call.Provider.Name(), RAGUsed: call.RAGUsed, FactCheckResult: result})
}

// aiSetupGuide は AI アシスタント（メインのプロバイダー）を有効にする方法の案内文を返す。
func (s *Server) aiSetupGuide() string { return aiSetupGuideFor(s.aiProvider()) }

// aiSetupGuideFor はプロバイダー p を有効にする方法の案内文を返す。
func aiSetupGuideFor(p ai.Provider) string {
	if d, ok := p.(*ai.Dummy); ok {
		return d.SetupGuide()
	}
	return ai.NewDummy("").SetupGuide()
}

// aiErrorStatus は AI の呼び出しの失敗を、応答の HTTP ステータスと書き手に分かる文言（辞書のキー）にする。API の生のエラー
// （Google のメッセージなど）は含めない。呼び出し側がログにだけ残す。API キーが無効・未認可のとき（ai.IsAuthError）は、
// Google が 400 で返す API_KEY_INVALID・FAILED_PRECONDITION なども含めて ai_err_auth にする。
func aiErrorStatus(err error) (int, *localizedError) {
	var apiErr *ai.APIError
	switch {
	case errors.Is(err, context.Canceled):
		// ブラウザが閉じられた等。応答は誰にも届かない。
		return http.StatusServiceUnavailable, newLocalizedError("ai_err_canceled")
	case errors.Is(err, context.DeadlineExceeded) || isTimeout(err):
		return http.StatusGatewayTimeout, newLocalizedError("ai_err_timeout")
	case errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusTooManyRequests:
		return http.StatusServiceUnavailable, newLocalizedError("ai_err_rate_limited")
	case ai.IsAuthError(err):
		return http.StatusBadGateway, newLocalizedError("ai_err_auth")
	case errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound:
		return http.StatusBadGateway, newLocalizedError("ai_err_model_not_found")
	case errors.Is(err, ai.ErrEmptyResponse):
		return http.StatusBadGateway, newLocalizedError("ai_err_empty_response")
	case errors.Is(err, ai.ErrTruncated):
		return http.StatusBadGateway, newLocalizedError("ai_err_truncated")
	case errors.Is(err, ai.ErrProtectedContentMissing):
		return http.StatusBadGateway, newLocalizedError("ai_err_protected_missing")
	}
	return http.StatusBadGateway, newLocalizedError("ai_err_failed")
}

// aiError は AI の呼び出しの失敗を、書き手に分かる文言の HTTP エラーにする。詳細（API の生のエラー）は
// ログ（デスクトップモードでは sorus.log）にだけ残す。
func (s *Server) aiError(c echo.Context, err error) error {
	return s.aiErrorFor(c, s.aiProvider(), err)
}

// aiErrorFor は aiError と同じ。ログと設定ガイドには、要求で使ったプロバイダー p を使う。
func (s *Server) aiErrorFor(c echo.Context, p ai.Provider, err error) error {
	if errors.Is(err, ai.ErrNotConfigured) {
		return c.JSON(http.StatusOK, aiResponse{Guide: aiSetupGuideFor(p)})
	}
	c.Logger().Warnf("ai: %s: %v", p.Name(), err)
	code, msg := aiErrorStatus(err)
	return echo.NewHTTPError(code, msg)
}

// isTimeout は err が net/http のクライアントタイムアウトかを返す。
func isTimeout(err error) bool {
	var t interface{ Timeout() bool }
	return errors.As(err, &t) && t.Timeout()
}
