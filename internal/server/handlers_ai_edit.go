package server

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/labstack/echo/v4"

	"sorus/internal/ai"
)

// maxEditContextRunes は「AI で直す」で選択範囲の前後から文脈として送る上限（それぞれの文字数）。
const maxEditContextRunes = 200

// aiEditResponse は /admin/ai/edit の JSON レスポンス。
type aiEditResponse struct {
	Configured bool   `json:"configured"`
	Provider   string `json:"provider"`
	// Text は最新の案。やり直しでは次の要求の text にそのまま送る。
	Text string `json:"text"`
	// DiffHTML は original と Text の差分（ai.RenderDiffHTML でエスケープ済み）。言語が変わるときは空。
	DiffHTML    string `json:"diff_html"`
	Changed     bool   `json:"changed"`
	LangChanged bool   `json:"lang_changed"`
	RAGUsed     bool   `json:"rag_used"`
}

// handleAIEdit は本文を直す操作（推敲・平易化・表記統一・要約・敬語・構成・翻訳・やり直し）をまとめて受け付ける。
// サーバーは会話の状態を持たない。やり直しはブラウザが「最新の案（text）＋指示」と、差分の基準（original）を毎回送る。
func (s *Server) handleAIEdit(c echo.Context) error {
	intent := strings.TrimSpace(c.FormValue("intent"))
	if !ai.IsKnownIntent(intent) {
		return echo.NewHTTPError(http.StatusBadRequest, newLocalizedError("ai_err_edit_unknown_intent"))
	}
	instruction := strings.TrimSpace(normalizeNewlines(c.FormValue("instruction")))
	if utf8.RuneCountInString(instruction) > ai.MaxInstructionRunes {
		return echo.NewHTTPError(http.StatusBadRequest, newLocalizedError("ai_err_edit_instruction_too_long", ai.MaxInstructionRunes))
	}
	if intent == "" && instruction == "" {
		return echo.NewHTTPError(http.StatusBadRequest, newLocalizedError("ai_err_edit_need_intent"))
	}
	text := normalizeNewlines(c.FormValue("text"))
	original := text
	if c.Request().Form.Has("original") {
		original = normalizeNewlines(c.FormValue("original"))
		if err := checkAITextLength(original); err != nil {
			return err
		}
	}
	var sourceLang, targetLang string
	if intent == ai.IntentTranslate {
		targetLang = strings.TrimSpace(c.FormValue("target_lang"))
		sourceLang = strings.TrimSpace(c.FormValue("source_lang"))
		if sourceLang == "" {
			sourceLang = ai.LangEnglish
			if ai.IsMostlyJapanese(text) {
				sourceLang = ai.LangJapanese
			}
		}
		if !isEditLang(targetLang) || !isEditLang(sourceLang) {
			return echo.NewHTTPError(http.StatusBadRequest, newLocalizedError("ai_err_edit_bad_lang"))
		}
	}
	// insert は原文ペインの選択を訳して本文に入れる要求か（差分の基準 original は原文で、本文の置き換えではない）。
	insert := strings.EqualFold(c.FormValue("insert"), "true")
	before := lastRunes(normalizeNewlines(c.FormValue("before_context")), maxEditContextRunes)
	after := firstRunes(normalizeNewlines(c.FormValue("after_context")), maxEditContextRunes)

	req := aiFormRequest(c, text)
	req.PlainTranslate = intent == ai.IntentTranslate && instruction == ""
	call, err := s.prepareAI(c, req)
	if call == nil {
		return err
	}
	defer call.Cancel()

	var improved string
	if intent == ai.IntentTranslate {
		opts := s.translateOptions(instruction)
		opts.BeforeContext, opts.AfterContext = before, after
		improved, err = call.Provider.Translate(call.Ctx, text, sourceLang, targetLang, opts)
	} else {
		var r *ai.ProofreadResult
		r, err = call.Provider.(ai.Editor).Edit(call.Ctx, text, ai.EditOptions{
			Intent: intent, Instruction: instruction, BeforeContext: before, AfterContext: after,
		})
		if r != nil {
			improved = r.ImprovedText
		}
	}
	if err != nil {
		return s.aiErrorFor(c, call.Provider, err)
	}

	res := aiEditResponse{Configured: true, Provider: call.Provider.Name(), Text: improved, RAGUsed: call.RAGUsed}
	res.LangChanged = ai.IsMostlyJapanese(original) != ai.IsMostlyJapanese(improved)
	if res.LangChanged {
		res.Changed = original != improved
	} else {
		diffs := ai.Diff(original, improved)
		res.DiffHTML, res.Changed = ai.RenderDiffHTML(diffs), ai.HasChanges(diffs)
	}
	if insert {
		// 原文から入れるときは、案を本文に足す。原文と同じ文字列（略語・固有名詞など）でも本文は変わるので、
		// 「直すところは無い」とはしない。
		res.Changed = strings.TrimSpace(improved) != ""
	}
	return c.JSON(http.StatusOK, res)
}

// isEditLang は「AI で直す」の翻訳で扱える言語か（internal/ai の翻訳は日英だけ）。
func isEditLang(lang string) bool { return lang == ai.LangJapanese || lang == ai.LangEnglish }

// lastRunes は s の末尾 n 文字を返す。
func lastRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[len(r)-n:])
	}
	return s
}

// firstRunes は s の先頭 n 文字を返す。
func firstRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// translateOptions はサイトの設定（用語集・文章トーン・サイトの説明）と自由指示で翻訳の設定を作る。
func (s *Server) translateOptions(instruction string) ai.TranslateOptions {
	saved, _ := s.loadAIConfig()
	siteName, siteDesc := s.getSiteInfo()
	var parts []string
	for _, p := range []string{siteName, siteDesc} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return ai.TranslateOptions{
		Glossary:     parseGlossary(saved.Glossary),
		WritingStyle: saved.WritingStyle,
		Instruction:  instruction,
		SiteContext:  strings.Join(parts, " - "),
	}
}
