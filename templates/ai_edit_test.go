package templates

import (
	"strings"
	"testing"
)

// 「AI で直す」（docs/specs/browser-ai-editing.md）: 本文を直す入口は AI ツールバーの「AI で直す」1つで、
// #ai-modal の頼む画面（compose）と確認画面（review）だけを使う。旧ダイアログ・メニュー項目は残さない（§5）。
func TestAIEditDialogMarkup(t *testing.T) {
	modal := readTemplate(t, "admin", "partials", "ai_modal.html")
	expectAll(t, "ai_modal.html", modal,
		`id="ai-edit-open" data-ai-edit`, `{{$.T "ai_edit_open"}}`,
		`data-ai-pane="compose"`, `data-ai-pane="review"`,
		// 直すところ・直し方はラジオボタン相当のチップ（role="radio"）。
		`id="ai-edit-scope" role="radiogroup"`, `data-scope="selection"`, `data-scope="body"`, `data-scope="source"`,
		`id="ai-edit-intents" role="radiogroup"`,
		`data-intent="proofread"`, `data-intent="simplify"`, `data-intent="style-check"`, `data-intent="shorten"`,
		`data-intent="polite"`, `data-intent="structure"`, `data-intent="translate" data-target-lang="en"`, `data-intent="translate" data-target-lang="ja"`,
		`id="ai-edit-instruction"`, `maxlength="300"`,
		// 確認画面: 差分の領域にフォーカスを移して読み上げ、やり直し（クイックチップと追加の指示）と前の案に戻す。
		`id="ai-edit-result" tabindex="-1" aria-live="polite"`, `id="ai-edit-prev"`, `id="ai-edit-nochange"`,
		`data-retry-intent="more-short"`, `data-retry-intent="more-polite"`, `data-retry-intent="more-plain"`,
		`id="ai-edit-retry-instruction"`, `id="ai-edit-retry"`,
		`id="ai-edit-submit" data-ai-footer="compose"`, `id="ai-edit-apply" data-ai-footer="review"`, `id="ai-edit-provider" data-ai-footer="review"`)
	expectNone(t, "ai_modal.html", modal,
		"data-ai-partial", `data-ai-action="proofread"`, `data-ai-action="simplify"`, `data-ai-action="translate"`,
		`data-ai-pane="proofread"`, `data-ai-pane="academic-text"`, "ai-apply-proofread", "ai-apply-academic",
		"ai_modal_polish_text", "ai_modal_revise_with_your_own_instructions", "ai_modal_translate_polish_selection")
	// 事実関係の確認は本文を書き換えないので「仕上げ・告知 ▾」に入れる。
	finish := modal[strings.Index(modal, `{{$.T "ai_modal_finish_share"}}`):]
	finish = finish[:strings.Index(finish, "</details>")]
	expectAll(t, "ai_modal.html (finish menu)", finish, `data-ai-action="fact-check"`, `data-ai-action="suggest-titles"`,
		`data-ai-action="summarize"`, `id="social-open-button"`)

	edit := readTemplate(t, "admin", "article_edit.html")
	expectNone(t, "article_edit.html", edit, `id="partial-translate-modal"`, `id="translate-confirm-modal"`, "partial-style")
	expectAll(t, "article_edit.html", edit, `id="source-partial-translate-btn"`, `js/ai_edit.js`)
	if i, j, k := strings.Index(edit, `js/editor.js`), strings.Index(edit, `js/ai_edit.js`), strings.Index(edit, `js/editor_translate.js`); !(i < j && j < k) {
		t.Error("ai_edit.js must load after editor.js (window.sorusAI) and before editor_translate.js (window.sorusAIEdit)")
	}
}

// ai_edit.js は本文を「本文に反映」でだけ書き換え（Ctrl+Z で戻せる window.sorusEditor.replaceRange）、反映の前に本文が
// 変わっていないかを確かめる。差分の HTML はサーバーでエスケープ済みの diff_html だけを入れ、ほかは textContent で作る。
func TestAIEditScript(t *testing.T) {
	js := readTemplate(t, "..", "static", "js", "ai_edit.js")
	expectAll(t, "ai_edit.js", js,
		"window.sorusEditor.replaceRange(", "textarea.value !== s.snapshot", "'js_ai_edit_changed'",
		"AI.request('/admin/ai/edit'", "new AbortController()", "controller.abort()",
		"var MAX_RUNES = 20000;", "var MAX_PROPOSALS = 5;", "s.proposals.shift()", "state.proposals.pop()",
		"body.set('original', state.original)", "proposal.lang_changed", "sm:grid-cols-2",
		"view.innerHTML = proposal.diff_html || ''", "T('js_ai_edit_no_rag')",
		"window.sorusAIEdit = { open: open, openFields: openFields }", "getElementById('source-partial-translate-btn')")
	expectNone(t, "ai_edit.js", js, "setRangeText", "textarea.value =", "fetch(", "/admin/ai/proofread", "/admin/ai/academic")
	if n := strings.Count(js, ".innerHTML"); n != 1 {
		t.Errorf("ai_edit.js uses innerHTML %d times; only the server-escaped diff_html may be inserted as HTML", n)
	}

	editor := readTemplate(t, "..", "static", "js", "editor.js")
	expectAll(t, "editor.js", editor, "window.sorusEditor = {", "replaceRange: function (start, end, text, select)",
		"window.sorusAI = {", "'sorus:ai-use-rag'")
	expectNone(t, "editor.js", editor, "'proofread':", "'simplify':", "'translate':", "renderProofread", "renderAcademicText",
		"ai-apply-proofread", "ai-apply-academic", "/admin/ai/academic")
	ai := readTemplate(t, "..", "static", "js", "ai.js")
	expectAll(t, "ai.js", ai, "[data-ai-edit]", "window.sorusAIEdit.open('editor')")
	expectNone(t, "ai.js", ai, "data-ai-partial", "sorusOpenPartialTranslate")
}

// 独立レビューの指摘（応答待ちの入力の保護・反映ボタンの出し分け・原文からの挿入・全文翻訳の反映の文言・フォーカス・
// AI ごとの設定状態）が戻らないことを確かめる。
func TestAIEditReviewRegressions(t *testing.T) {
	modal := readTemplate(t, "admin", "partials", "ai_modal.html")
	aiEdit := readTemplate(t, "..", "static", "js", "ai_edit.js")
	translate := readTemplate(t, "..", "static", "js", "editor_translate.js")
	editor := readTemplate(t, "..", "static", "js", "editor.js")
	jsI18n := readTemplate(t, "admin", "partials", "js_i18n.html")

	// 1. 全文翻訳は頼んだときの3欄をスナップショットにし、応答直後に比べ（変わっていれば見せも反映もしない）、
	//    確認画面にも渡して反映の直前に比べる。確認画面は応答後の編集欄を基準にし直さない。
	expectAll(t, "editor_translate.js", translate, "var snap = editorSnapshot();", "if (!sameAsSnapshot(snap))",
		"T('js_ai_translate_changed')", "snapshot: snap,")
	if i, j := strings.Index(translate, "if (!sameAsSnapshot(snap))"), strings.Index(translate, "if (!hasContent)"); i < 0 || j < 0 || i > j {
		t.Error("editor_translate.js must compare the snapshot before applying to an empty editor")
	}
	expectAll(t, "ai_edit.js", aiEdit, "var snap = opts.snapshot;", "snapshot: snap.content",
		"fieldSnapshot: { title: snap.title, excerpt: snap.excerpt }", "T(s.fields ? 'js_ai_translate_changed' : 'js_ai_edit_changed')")
	expectNone(t, "ai_edit.js", aiEdit, "snapshot: textarea.value", "fieldSnapshot: { title: fieldValue('title')")

	// 2. 反映の出し分けはペインの切り替えでも保つ。原文から入れるときは insert を送り、訳をいつも並べて見せる。
	expectAll(t, "ai_edit.js", aiEdit, "applyButton.toggleAttribute('data-ai-off', !changed)",
		"body.set('insert', 'true');", "block(p, state.original, inserting)")
	expectNone(t, "ai_edit.js", aiEdit, "applyButton.hidden =")
	expectAll(t, "editor.js", editor, "el.dataset.aiFooter !== name || el.hasAttribute('data-ai-off')")

	// 4. 全文翻訳の反映ボタンは3欄に入れると分かる文言にし、反映後の通知で Ctrl+Z の範囲（本文だけ）を伝える。
	expectAll(t, "ai_modal.html", modal, `data-label-body="{{$.T "ai_modal_apply_to_body"}}" data-label-fields="{{$.T "ai_edit_apply_fields"}}"`)
	expectAll(t, "ai_edit.js", aiEdit, "state.fields ? applyButton.dataset.labelFields : applyButton.dataset.labelBody")
	expectAll(t, "editor_translate.js", translate, "showNotification(T('js_ai_translate_applied'), false)")
	expectAll(t, "js_i18n.html", jsI18n, `"js_ai_translate_changed":`, `"js_ai_translate_applied":`)

	// 5. 変更が無いときは、その知らせにフォーカスを移して読み上げる。
	expectAll(t, "ai_modal.html", modal, `id="ai-edit-nochange" tabindex="-1" role="status"`)
	//    全文翻訳で3欄とも変わらないとき（結果の欄も出ている）も、出ている知らせにフォーカスする。
	expectAll(t, "ai_edit.js", aiEdit, "(noChange.hidden ? result : noChange).focus()")
	expectNone(t, "ai_edit.js", aiEdit, "(result.hidden ? noChange : result).focus()")

	// 7. 未設定の案内は要求に使った AI だけのもの。画面全体の configured を書き換えず、全文翻訳・原文からの挿入は
	//    メインの AI の設定状態で止めない（翻訳に使う AI はサーバーが決めて、未設定なら案内を返す）。
	expectNone(t, "editor.js", editor, "configured = false")
	expectNone(t, "editor_translate.js", translate, "AI.configured()")
	//    「AI で直す」は、メインの AI か翻訳に使う AI のどちらかが使えれば開く（翻訳専用の AI だけでも本文の翻訳はできる）。
	expectAll(t, "ai_modal.html", modal, `data-ai-translate-configured="{{.AITranslateConfigured}}"`)
	expectAll(t, "editor.js", editor, "toolbarAI.dataset.aiTranslateConfigured === 'true'",
		"translateConfigured: function () { return translateConfigured; }")
	expectAll(t, "ai_edit.js", aiEdit, "if (!AI.configured() && !AI.translateConfigured())")
	expectNone(t, "ai_edit.js", aiEdit, "if (origin !== 'source' && !AI.configured())")
}

// 原文から入れるときは、選んだ文字列から言語を推定せず（日本語の原文の「API」だけを選んでも英語と取り違えない）、
// 原文の記事の言語を source_lang として送る。
func TestAIEditInsertSendsSourceLang(t *testing.T) {
	edit := readTemplate(t, "admin", "article_edit.html")
	expectAll(t, "article_edit.html", edit, `<section id="split-source-pane" data-source-lang="{{$d.SourceArticle.Lang}}"`)
	aiEdit := readTemplate(t, "..", "static", "js", "ai_edit.js")
	expectAll(t, "ai_edit.js", aiEdit, "$('split-source-pane')", "pane.dataset.sourceLang",
		"body.set('insert', 'true');\n      if (sourceLang()) body.set('source_lang', sourceLang());")
}
