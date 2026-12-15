package templates

import (
	"strings"
	"testing"
)

// 版の履歴・変更案・このブラウザに残った入力は、どれも記事を変えない「候補」（docs/specs/article-lifecycle-ux.md §2・§5）。
// 差分は共通のパーシャル（candidate_diff.html）で「今の編集欄 → 反映したあと」の向きに出し、「編集欄に反映」は
// window.sorusEditor.applyFields で編集欄に入れるだけ。記事を変えるのは保存のボタンだけで、即時の復元は残さない。
func TestRevisionHistoryHasNoRestore(t *testing.T) {
	modal := readTemplate(t, "admin", "partials", "revision_modal.html")
	expectNone(t, "revision_modal.html", modal, "/restore", "revision-restore-form", "revision-restore-button", "data-confirm",
		`method="post"`, "revision_modal_restore", "revision_modal_red_marks_text_in_this_version", "revision_modal_version_current_content",
		"CanRestore", "base_version")
	expectAll(t, "revision_modal.html", modal, `{{template "candidate_diff" .Diff}}`, `{{if .CanApply}}`,
		`data-revision-apply="{{.Num}}" data-candidate-label="{{$.T "revision_modal_version" .Num}}"`, `{{$.T "article_edit_apply_to_editor"}}`)

	diff := readTemplate(t, "admin", "partials", "candidate_diff.html")
	expectAll(t, "candidate_diff.html", diff, `{{define "candidate_diff"}}`, `{{$.THtml "candidate_diff_note"}}`,
		`{{$.T "candidate_diff_same"}}`, `<textarea hidden data-candidate-field="{{.Name}}">`+"\n{{.Value}}</textarea>")
}

func TestProposalDiffIsLoadedOnOpen(t *testing.T) {
	edit := readTemplate(t, "admin", "article_edit.html")
	expectAll(t, "article_edit.html", edit, `<input type="hidden" name="revision_from" id="revision-from" value="">`,
		`data-diff-url="/admin/articles/{{$d.Form.ID}}/proposal/diff"`, `<div id="proposal-diff" aria-live="polite">`,
		`{{$.T "article_edit_approving_in_the_ai_app_does"}}`)
	// ページを作るときの差分（保存内容との差分）と、ページに埋め込んだ案の値は使わない。
	expectNone(t, "article_edit.html", edit, ".TitleDiff", ".ExcerptDiff", ".BodyDiff", "proposal-title-value", "proposal-content-value",
		"proposal-excerpt-value", "article_edit_proposal_diff_note_and_approval", "data-has-body=")
}

func TestCandidatesApplyThroughApplyFields(t *testing.T) {
	editor := readTemplate(t, "..", "static", "js", "editor.js")
	expectAll(t, "editor.js", editor,
		"applyFields: applyFields,", "loadCandidateDiff: loadCandidateDiff,", "candidateValues: candidateValues,",
		// 本文は Ctrl+Z で戻せる書き込み、ほかの欄は input・change を起こす。
		"replaceRange(0, textarea.value.length, value, 0, 0)", "field.dispatchEvent(new Event('change', { bubbles: true }));",
		// 反映の印（変更案・版）はここだけで入れ替える。
		"var marks = { 'proposal-id': '', 'proposal-base': '', 'proposal-source': '', 'revision-from': '' };",
		"marks['revision-from'] = String(origin.num || '');", "T('candidate_applied', origin.label)",
		"headers: { 'X-CSRF-Token': csrf, 'HX-Request': 'true' }", "if (pane.sorusDiffSeq !== seq) return false;",
		"loadCandidateDiff(item.dataset.revisionDiff, diffPane);")
	// 版の履歴の復元フォーム・未保存の確認・送信中の印は残さない。「公開する」の前の裏保存もしない（2回の保存で版のメモが消えるため）。
	expectNone(t, "editor.js", editor, "js_unsaved_restore", "revision-restore-form", "submitter.id === 'publish-button'")
	// 開いたダイアログの外の本文にはフォーカスできないため、ダイアログを閉じてから反映する。
	expectSequence(t, "editor.js", editor, "closeRevisions();\n      applyFields(values, { kind: 'revision'")

	translate := readTemplate(t, "..", "static", "js", "editor_translate.js")
	expectAll(t, "editor_translate.js", translate, "editor.loadCandidateDiff(d.diffUrl, proposalDiff, { proposal_id: d.proposalId })",
		"applyProposalBtn.disabled = !ok;", "editor.candidateValues(proposalDiff)",
		"kind: 'proposal', id: d.proposalId, base: d.proposalBase, source: d.proposalSource")
	expectNone(t, "editor_translate.js", translate, "function setField", "clearAppliedProposal", "proposal-title-value", "replaceRange(")
	expectSequence(t, "editor_translate.js", translate, "closeDialog(proposalModal);\n      editor.applyFields(values, {")

	offline := readTemplate(t, "..", "static", "js", "offline_draft.js")
	expectNone(t, "offline_draft.js", offline, "function setField", "field.value = value")
}

// 反映の印（変更案・版）は、その候補が編集欄に残っているあいだだけ送る。Ctrl+Z などで反映で変わった欄がすべて反映する前の値に
// 戻ったら印を外し、知らせも閉じる（その前の候補が残っていればその印に戻す）。入力のたびと、送る直前に合わせ直す。
func TestCandidateMarksFollowUndo(t *testing.T) {
	editor := readTemplate(t, "..", "static", "js", "editor.js")
	expectAll(t, "editor.js", editor,
		// 反映で変わった欄の、反映する前の値を覚える（値の同じ欄は書き換えない）。
		"if (field.value === value) {\n          unchanged.push(name);\n          return;\n        }\n        before[name] = field.value;",
		"if (value === before[name]) {\n          delete before[name];\n          unchanged.push(name);\n        } else {\n          after[name] = value;\n        }",
		// 値の変わらなかった欄（同じ候補を続けて反映したときなど）は、その値を入れて残っている候補の反映の前・後を引き継ぐ。
		// 1回の Ctrl+Z で両方とも取り消され、手で書き足しても前の候補の印が残らない。
		"appliedCandidates.forEach(trackUndo);\n    applyingCandidate = true;",
		"var source = latestRemaining(function (entry) { return entry.after[name] === value; });\n        if (!source) return;\n        before[name] = source.before[name];\n        after[name] = source.after[name];",
		"var entry = { before: before, after: after, undone: false, marks: marks, message: message };", "appliedCandidates.push(entry);",
		// 反映で変わった欄がすべて反映する前の値に戻ったら取り消し。取り消したあとに書き足しても取り消したままで、
		// 反映したあとの値にそろったら（やり直し）戻す。
		"if (!entry.undone && fieldsMatch(entry.before)) entry.undone = true;",
		"else if (entry.undone && fieldsMatch(entry.after)) entry.undone = false;",
		// 取り消していないいちばん新しい候補の印にする（無ければ空）。前の候補の知らせが出たままなら閉じる。
		"if (!appliedCandidates[i].undone && match(appliedCandidates[i])) return appliedCandidates[i];",
		"var current = latestRemaining(function () { return true; });",
		"if (el) el.value = entry ? entry.marks[id] : '';",
		"text.textContent === prev.message) noticeBanner.classList.add('hidden');",
		"form.addEventListener('input', refreshCandidateMarks);", "form.addEventListener('change', refreshCandidateMarks);",
		"form.addEventListener('submit', refreshCandidateMarks, true);")
	// 反映の途中の input・change では合わせ直さない（反映し終えてから新しい候補の印にする）。
	expectSequence(t, "editor.js", editor, "if (applyingCandidate || !appliedCandidates.length) return;")
}

// 差分を頼んだら、届くまで前の候補の差分（と「編集欄に反映」）を読み込み中の表示に置き換え、前の要求は取りやめる。版の一覧で
// 別の版を選んでいる間に、前の版を反映できないようにする（遅れて届いた応答は要求の番号で捨てる）。
func TestCandidateDiffDropsStaleApply(t *testing.T) {
	editor := readTemplate(t, "..", "static", "js", "editor.js")
	expectAll(t, "editor.js", editor,
		"var seq = cancelCandidateDiff(pane);", "new AbortController()", "signal: controller ? controller.signal : undefined",
		"pane.replaceChildren(loading);", "if (pane.sorusDiffAbort) pane.sorusDiffAbort.abort();",
		"cancelCandidateDiff(diffPane);\n      diffPane.innerHTML = placeholder;")
	expectNone(t, "editor.js", editor, "diffPane.sorusDiffSeq = (diffPane.sorusDiffSeq || 0) + 1;")
	translate := readTemplate(t, "..", "static", "js", "editor_translate.js")
	expectAll(t, "editor_translate.js", translate, "if (load === proposalLoads) applyProposalBtn.disabled = !ok;")
}

// expectSequence は、続けて書くべき文の並び want が content にそのまま（間に別の文を挟まずに）あることを確かめる。
func expectSequence(t *testing.T, name, content, want string) {
	t.Helper()
	if !strings.Contains(content, want) {
		t.Errorf("%s: missing the sequence %q", name, want)
	}
}
