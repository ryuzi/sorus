// 記事の編集画面（templates/admin/article_edit.html）の全文 AI 翻訳と、AI アプリ（MCP）からの変更案の反映。
// 全文 AI 翻訳の要求は editor.js の window.sorusAI、確認（変更前と変更後・やり直し）は ai_edit.js の「AI で直す」と同じ確認画面
// （window.sorusAIEdit.openFields）を使う。編集欄への書き込みは、ほかの候補と同じ window.sorusEditor.applyFields（本文は Ctrl+Z で
// 戻せる）。変更案の差分は、ダイアログを開くたびに編集欄の値と比べて作る（window.sorusEditor.loadCandidateDiff）。
// 文言は window.sorusT（partials/js_i18n.html）で引く。本文の入力・保存・プレビューは editor.js、端末の下書きは offline_draft.js。
(function () {
  'use strict';
  var T = window.sorusT || function (key) { return key; };
  var articleForm = document.getElementById('article-form');
  if (!articleForm) return;

  var sourceIdInput = document.getElementById('source-article-id');
  var editor = window.sorusEditor;

  // 文言の {name} を値に置き換える（置き換える値に $ が入っていてもそのまま入れる）。
  function fillText(text, vars) {
    return text.replace(/\{(\w+)\}/g, function (match, name) {
      return Object.prototype.hasOwnProperty.call(vars, name) ? vars[name] : match;
    });
  }

  var showNotification = editor.notify;

  function fieldValue(id) {
    var el = document.getElementById(id);
    return el ? el.value : '';
  }

  // 編集欄の読み込み時の値。AI翻訳で置き換える前の確認で、保存していない変更があるかを示すために使う。
  var loadedValues = { title: fieldValue('title'), excerpt: fieldValue('excerpt'), content: fieldValue('content_markdown') };

  function openDialog(dialog) {
    if (typeof dialog.showModal === 'function') dialog.showModal();
    else dialog.setAttribute('open', '');
  }
  function closeDialog(dialog) {
    if (typeof dialog.close === 'function') dialog.close();
    else dialog.removeAttribute('open');
  }

  // --- 全文の AI 翻訳（原文がある翻訳版） ---
  // applyTranslation は翻訳（欄ごとの値 { title, excerpt, body }）を編集欄に入れる（反映した変更案・版の印は外れる）。
  // Ctrl+Z で戻せるのは本文だけ（タイトル・抜粋は通常の入力欄のため）なので、通知でもそう伝える。
  function applyTranslation(values) {
    editor.applyFields({ title: values.title || '', excerpt: values.excerpt || '', content_markdown: values.body || '' }, { kind: 'ai' });
    showNotification(T('js_ai_translate_applied'), false);
  }

  // editorSnapshot は全文翻訳を頼んだときの3欄。応答を待つ間に書いた内容を、翻訳で黙って上書きしないために比べる。
  function editorSnapshot() {
    return { title: fieldValue('title'), excerpt: fieldValue('excerpt'), content: fieldValue('content_markdown') };
  }
  function sameAsSnapshot(snap) {
    var now = editorSnapshot();
    return now.title === snap.title && now.excerpt === snap.excerpt && now.content === snap.content;
  }

  // replaceNotices は、すでに入っている編集欄を置き換える前に、誰がいつ保存した内容か・保存していない変更があるかを示す文。
  function replaceNotices() {
    var savedBy = articleForm.dataset.savedBy;
    var who = (articleForm.dataset.savedByKnown === 'true' && savedBy)
      ? fillText(T('article_edit_content_saved_by'), { name: savedBy })
      : T('article_edit_saved_by_unknown');
    var savedAt = articleForm.dataset.savedAt || '';
    var notices = [savedAt
      ? fillText(T('article_edit_editor_content_to_be_replaced_saved'), { who: who, time: savedAt })
      : fillText(T('article_edit_editor_content_to_be_replaced_unsaved'), { who: who })];
    var dirty = fieldValue('title') !== loadedValues.title || fieldValue('excerpt') !== loadedValues.excerpt ||
      fieldValue('content_markdown') !== loadedValues.content;
    if (dirty) notices.push(T('article_edit_the_editor_contains_unsaved_changes_replacing'));
    return notices;
  }

  function doTranslate(btn) {
    var sourceId = sourceIdInput ? sourceIdInput.value : '';
    if (!sourceId || !window.sorusAI || !window.sorusAIEdit) return;
    var AI = window.sorusAI;
    // 全文翻訳は設定の「翻訳に使う AI」を使うことがあるので、メインの AI の設定状態では止めない。
    // 使う AI が未設定なら、サーバーがその AI の設定の案内（configured:false）を返す。
    var originalText = btn.textContent;
    btn.disabled = true;
    btn.textContent = T('article_edit_translating');
    var snap = editorSnapshot();
    var title = snap.title, excerpt = snap.excerpt, content = snap.content;
    var hasContent = title.trim() !== '' || excerpt.trim() !== '' || content.trim() !== '';

    var body = new URLSearchParams();
    body.set('source_article_id', sourceId);
    body.set('target_lang', fieldValue('article-lang') || 'en');
    body.set('current_title', title);
    body.set('current_excerpt', excerpt);
    body.set('current_markdown', content);
    AI.request('/admin/articles/translate', body).then(function (json) {
      if (!json.configured) {
        AI.notConfigured(json.guide);
        return;
      }
      var fields = json.fields;
      if (!Array.isArray(fields)) {
        // 欄ごとの変更が無い応答は成功扱いせず、置き換えを中止して通常のエラーとして通知する。
        showNotification(T('translate_diff_unreadable'), true);
        return;
      }
      if (!sameAsSnapshot(snap)) {
        // 応答を待つ間に編集欄が変わった。差分は頼んだときの内容と比べたものなので、見せも反映もしない。
        showNotification(T('js_ai_translate_changed'), true);
        return;
      }
      var values = {};
      fields.forEach(function (f) { values[f.field] = f.after; });
      if (!hasContent) {
        // 失うものが無いので、確かめずに入れる。
        applyTranslation(values);
      } else if (!fields.some(function (f) { return f.changed; })) {
        showNotification(T('article_edit_the_ai_translation_is_the_same'), false);
      } else {
        window.sorusAIEdit.openFields({
          fields: fields, provider: json.provider, rag_used: json.rag_used, snapshot: snap,
          notices: replaceNotices(), onApply: applyTranslation
        });
      }
    }).catch(function (err) {
      showNotification(err.message || T('article_edit_an_error_occurred_while_translating'), true);
    }).then(function () {
      btn.disabled = false;
      btn.textContent = originalText;
    });
  }

  ['translate-article-btn', 'retranslate-button'].forEach(function (id) {
    var btn = document.getElementById(id);
    if (btn) btn.addEventListener('click', function () { doTranslate(btn); });
  });

  // --- AI アプリ（MCP）から届いた変更案 ---
  // ダイアログを開くたびに、編集欄の今の値を付けて差分を頼み（POST .../proposal/diff）、差分の部分を差し替える。差分の基準は
  // 開いた時点の編集欄で、版の履歴と同じ。「編集欄に反映」で編集欄に入れ、保存はいつもの保存ボタンで行う。そのときにサーバーが、
  // 確かめた案（proposal_id）と記事の内容（proposal_base）が変わっていないかを確かめる。
  var proposalModal = document.getElementById('proposal-modal');
  if (proposalModal) {
    var d = proposalModal.dataset;
    var proposalDiff = document.getElementById('proposal-diff');
    var applyProposalBtn = document.getElementById('proposal-apply-btn');
    var proposalLoads = 0;
    var openProposal = function () {
      openDialog(proposalModal);
      if (!proposalDiff) return;
      // 差分（と反映する値）が届くまでは反映させない。開き直したときは、前に頼んだ差分の結果でボタンを変えない。
      applyProposalBtn.disabled = true;
      var load = ++proposalLoads;
      editor.loadCandidateDiff(d.diffUrl, proposalDiff, { proposal_id: d.proposalId }).then(function (ok) {
        if (load === proposalLoads) applyProposalBtn.disabled = !ok;
      });
    };
    var openProposalBtn = document.getElementById('proposal-open-btn');
    if (openProposalBtn) openProposalBtn.addEventListener('click', openProposal);
    proposalModal.querySelectorAll('[data-proposal-close]').forEach(function (b) {
      b.addEventListener('click', function () { closeDialog(proposalModal); });
    });
    applyProposalBtn.addEventListener('click', function () {
      if (applyProposalBtn.disabled) return;
      var values = proposalDiff ? editor.candidateValues(proposalDiff) : {};
      if (d.hasSlug === 'true') values.slug = d.slug || '';
      if (d.kind) values.kind = d.kind;
      if (d.categoryId) values.category_id = d.categoryId;
      if (d.lang) values.lang = d.lang;
      if (d.translationGroupId) values.translation_group_id = d.translationGroupId;
      if (d.sourceArticleId) values.source_article_id = d.sourceArticleId;
      if (d.hasFeaturedImage === 'true') values.featured_image_url = d.featuredImage || '';
      var note = '';
      if (d.sourceStatus === 'changed' || d.sourceStatus === 'unknown') {
        // 原文が変わる前の（または確かめられない）翻訳の案。保存しても要更新の印は外れない（handlers_proposal.go）。
        note = d.sourceStatus === 'changed'
          ? T('article_edit_the_original_changed_after_the_proposal')
          : T('article_edit_the_original_could_not_be_checked');
      }
      // 開いたままのダイアログの外の本文にはフォーカスできないため、閉じてから入れる。
      closeDialog(proposalModal);
      editor.applyFields(values, {
        kind: 'proposal', id: d.proposalId, base: d.proposalBase, source: d.proposalSource,
        label: T('candidate_proposal'), note: note
      });
    });
    if (location.hash === '#article-proposal') openProposal();
  }
})();
