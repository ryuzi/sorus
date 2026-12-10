// 記事の編集画面（templates/admin/article_edit.html）の AI 翻訳・部分翻訳・変更案の反映。
// 通信は sorus.postJSON、文言は window.sorusT（partials/js_i18n.html）で引く。
// 本文の入力・保存・プレビューは editor.js、端末の下書きは offline_draft.js が受け持つ。
(function () {
  'use strict';
  var T = window.sorusT || function (key) { return key; };
  var articleForm = document.getElementById('article-form');
  if (!articleForm) return;

  var sourceIdInput = document.getElementById('source-article-id');
  var notifBanner = document.getElementById('translation-notification-banner');

  // 文言の {name} を値に置き換える（置き換える値に $ が入っていてもそのまま入れる）。
  function fillText(text, vars) {
    return text.replace(/\{(\w+)\}/g, function (match, name) {
      return Object.prototype.hasOwnProperty.call(vars, name) ? vars[name] : match;
    });
  }

  function showNotification(msg, isError) {
    if (!notifBanner) return;
    var text = document.getElementById('translation-notification-text');
    if (text) text.textContent = msg;
    notifBanner.className = 'notice ' + (isError ? 'notice-error' : 'notice-success') + ' mb-4 p-4';
  }

  function fieldValue(id) {
    var el = document.getElementById(id);
    return el ? el.value : '';
  }

  // 編集欄の読み込み時の値。AI翻訳で置き換える前の確認で、保存していない変更があるかを示すために使う。
  var loadedValues = { title: fieldValue('title'), excerpt: fieldValue('excerpt'), content: fieldValue('content_markdown') };

  function insertOrReplaceInTextarea(textarea, start, end, text) {
    textarea.focus();
    textarea.setSelectionRange(start, end);
    var ok = false;
    try {
      ok = document.execCommand('insertText', false, text);
    } catch (e) {
      ok = false;
    }
    if (!ok) {
      if (typeof textarea.setRangeText === 'function') {
        textarea.setRangeText(text, start, end, 'end');
      } else {
        textarea.value = textarea.value.substring(0, start) + text + textarea.value.substring(end);
      }
    }
    textarea.dispatchEvent(new Event('input', { bubbles: true }));
  }

  function setField(id, value) {
    var el = document.getElementById(id);
    if (!el) return;
    if (el.tagName === 'TEXTAREA') {
      insertOrReplaceInTextarea(el, 0, el.value.length, value);
      return;
    }
    el.value = value;
    el.dispatchEvent(new Event('input', { bubbles: true }));
    el.dispatchEvent(new Event('change', { bubbles: true }));
  }

  // 編集欄に反映した変更案を保存のフォームから外す（AI翻訳などで別の内容に置き換えたとき）。
  function clearAppliedProposal() {
    ['proposal-id', 'proposal-base', 'proposal-source'].forEach(function (id) {
      var el = document.getElementById(id);
      if (el) el.value = '';
    });
  }

  function openDialog(dialog) {
    if (typeof dialog.showModal === 'function') dialog.showModal();
    else dialog.setAttribute('open', '');
  }
  function closeDialog(dialog) {
    if (typeof dialog.close === 'function') dialog.close();
    else dialog.removeAttribute('open');
  }

  // --- 全文のAI翻訳（原文がある英語版） ---
  function applyTranslation(data) {
    var contentInput = document.getElementById('content_markdown');
    if (data.title) setField('title', data.title);
    if (data.excerpt !== undefined) setField('excerpt', data.excerpt);
    if (contentInput && data.markdown) insertOrReplaceInTextarea(contentInput, 0, contentInput.value.length, data.markdown);
    clearAppliedProposal();
    showNotification(T('article_edit_ai_translation_applied_check_and_correct'), false);
  }

  // すでにタイトル・本文が入っている編集欄を置き換える前に、誰が保存した何がどう変わるかを見せて確かめる。
  var translateConfirm = document.getElementById('translate-confirm-modal');
  var pendingTranslation = null;
  function closeTranslateConfirm() {
    pendingTranslation = null;
    if (translateConfirm && translateConfirm.open) translateConfirm.close();
  }
  function confirmTranslation(data) {
    if (!translateConfirm) {
      window.sorusConfirm({ message: T('article_edit_replace_the_title_and_body_in') })
        .then(function (ok) { if (ok) applyTranslation(data); });
      return;
    }
    pendingTranslation = data;
    var savedBy = articleForm.dataset.savedBy;
    var who = (articleForm.dataset.savedByKnown === 'true' && savedBy)
      ? fillText(T('article_edit_content_saved_by'), { name: savedBy })
      : T('article_edit_saved_by_unknown');
    var savedAt = articleForm.dataset.savedAt || '';
    document.getElementById('translate-confirm-saved').textContent = savedAt
      ? fillText(T('article_edit_editor_content_to_be_replaced_saved'), { who: who, time: savedAt })
      : fillText(T('article_edit_editor_content_to_be_replaced_unsaved'), { who: who });
    var dirty = fieldValue('title') !== loadedValues.title || fieldValue('excerpt') !== loadedValues.excerpt ||
      fieldValue('content_markdown') !== loadedValues.content;
    document.getElementById('translate-confirm-unsaved').hidden = !dirty;
    // 差分の HTML はサーバーが ai.RenderDiffHTML でエスケープ済み（<ins>/<del> だけを含む）。
    document.getElementById('translate-confirm-title-diff').innerHTML = data.diff.title_html || '';
    document.getElementById('translate-confirm-excerpt-diff').innerHTML = data.diff.excerpt_html || '';
    document.getElementById('translate-confirm-body-diff').innerHTML = data.diff.body_html || '';
    translateConfirm.showModal();
  }
  if (translateConfirm) {
    translateConfirm.querySelectorAll('[data-translate-confirm-cancel]').forEach(function (b) {
      b.addEventListener('click', function () {
        closeTranslateConfirm();
        showNotification(T('article_edit_ai_translation_replacement_canceled_the_editor'), false);
      });
    });
    translateConfirm.addEventListener('cancel', function () { pendingTranslation = null; });
    document.getElementById('translate-confirm-apply').addEventListener('click', function () {
      var data = pendingTranslation;
      closeTranslateConfirm();
      if (data) applyTranslation(data);
    });
  }

  function doTranslate(btn) {
    var sourceId = sourceIdInput ? sourceIdInput.value : '';
    if (!sourceId) return;
    var originalText = btn.textContent;
    btn.disabled = true;
    btn.textContent = T('article_edit_translating');
    var title = fieldValue('title');
    var content = fieldValue('content_markdown');
    var hasContent = title.trim() !== '' || content.trim() !== '';

    sorus.postJSON('/admin/articles/translate', {
      source_article_id: sourceId,
      target_lang: 'en',
      current_title: title,
      current_excerpt: fieldValue('excerpt'),
      current_markdown: content
    }).then(function (res) {
      if (!res.ok || !res.data.ok) throw new Error(res.data.error || T('article_edit_translation_failed'));
      var data = res.data;
      if (!data.diff || typeof data.diff.changed !== 'boolean') {
        // 差分が無い応答は成功扱いせず、置き換えを中止して通常のエラーとして通知する。
        showNotification(T('translate_diff_unreadable'), true);
      } else if (!hasContent) {
        applyTranslation(data);
      } else if (!data.diff.changed) {
        showNotification(T('article_edit_the_ai_translation_is_the_same'), false);
      } else {
        confirmTranslation(data);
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
  // 差分を確かめ、「編集欄に反映」で編集欄に入れる。保存はいつもの保存ボタンで行い、そのときにサーバーが、
  // 確かめた案（proposal_id）と記事の内容（proposal_base）が変わっていないかを確かめる。
  var proposalModal = document.getElementById('proposal-modal');
  if (proposalModal) {
    var openProposalBtn = document.getElementById('proposal-open-btn');
    if (openProposalBtn) openProposalBtn.addEventListener('click', function () { openDialog(proposalModal); });
    proposalModal.querySelectorAll('[data-proposal-close]').forEach(function (b) {
      b.addEventListener('click', function () { closeDialog(proposalModal); });
    });
    document.getElementById('proposal-apply-btn').addEventListener('click', function () {
      var d = proposalModal.dataset;
      if (d.hasTitle === 'true') setField('title', document.getElementById('proposal-title-value').value);
      if (d.hasExcerpt === 'true') setField('excerpt', document.getElementById('proposal-excerpt-value').value);
      if (d.hasBody === 'true') setField('content_markdown', document.getElementById('proposal-content-value').value);
      if (d.hasSlug === 'true') setField('slug', d.slug || '');
      if (d.kind) setField('kind', d.kind);
      if (d.categoryId) setField('category_id', d.categoryId);
      if (d.lang) setField('article-lang', d.lang);
      if (d.translationGroupId) {
        var group = articleForm.querySelector('input[name="translation_group_id"]');
        if (group) group.value = d.translationGroupId;
      }
      if (d.sourceArticleId) setField('source-article-id', d.sourceArticleId);
      if (d.hasFeaturedImage === 'true') document.dispatchEvent(new CustomEvent('cms:set-featured-image', { detail: { url: d.featuredImage || '' } }));
      document.getElementById('proposal-id').value = d.proposalId;
      document.getElementById('proposal-base').value = d.proposalBase;
      document.getElementById('proposal-source').value = d.proposalSource || '';
      var message = T('article_edit_proposal_applied_to_the_editor_check');
      if (d.sourceStatus === 'changed' || d.sourceStatus === 'unknown') {
        // 原文が変わる前の（または確かめられない）翻訳の案。保存しても要更新の印は外れない（handlers_proposal.go）。
        message += d.sourceStatus === 'changed'
          ? T('article_edit_the_original_changed_after_the_proposal')
          : T('article_edit_the_original_could_not_be_checked');
      }
      closeDialog(proposalModal);
      showNotification(message, false);
    });
    if (location.hash === '#article-proposal') openDialog(proposalModal);
  }

  // --- 部分翻訳・推敲 ---
  // 本文側は AI ツールバーの「文章を整える ▾」（翻訳モードでは先頭のボタン）、原文側は「選択文を翻訳して挿入」から開く。
  var partialModal = document.getElementById('partial-translate-modal');
  if (!partialModal) return;
  var partialInput = document.getElementById('partial-translate-input');
  var partialInstruction = document.getElementById('partial-translate-instruction');
  var partialStatus = document.getElementById('partial-translate-status');
  var partialSubmit = document.getElementById('partial-translate-submit');
  var editorTextarea = document.getElementById('content_markdown');
  var articleLangInput = document.getElementById('article-lang');

  var originPane = 'editor';
  var selStart = 0;
  var selEnd = 0;
  var activeAbort = null;

  function abortPending() {
    if (activeAbort) {
      activeAbort.abort();
      activeAbort = null;
    }
  }

  function showPartialStatus(text) {
    partialStatus.textContent = text;
    partialStatus.classList.remove('hidden');
  }

  function openPartialModal(origin) {
    abortPending();
    originPane = origin;
    partialStatus.classList.add('hidden');
    partialStatus.textContent = '';
    partialInstruction.value = '';

    var selectedText = '';
    if (origin === 'editor' && editorTextarea) {
      selStart = editorTextarea.selectionStart || 0;
      selEnd = editorTextarea.selectionEnd || 0;
      if (selStart !== selEnd) selectedText = editorTextarea.value.substring(selStart, selEnd);
    } else if (origin === 'source') {
      var sel = window.getSelection();
      if (sel) selectedText = sel.toString();
      if (editorTextarea) {
        // カーソルが先頭のまま触っていない編集欄には、末尾に足す。
        var start = editorTextarea.selectionStart;
        var end = editorTextarea.selectionEnd;
        var len = editorTextarea.value.length;
        if (start === 0 && end === 0 && len > 0) {
          selStart = selEnd = len;
        } else {
          selStart = typeof start === 'number' ? start : len;
          selEnd = typeof end === 'number' ? end : len;
        }
      }
    }

    partialInput.value = selectedText;
    var defaultRadio = partialModal.querySelector('input[name="partial-style"][value="natural"]');
    if (defaultRadio) defaultRadio.checked = true;
    openDialog(partialModal);
  }

  function closePartialModal() {
    abortPending();
    closeDialog(partialModal);
  }

  // AI ツールバーの「選択範囲を AI 推敲（翻訳・推敲）」（data-ai-partial）から static/js/ai.js が呼ぶ。
  window.sorusOpenPartialTranslate = function (origin) {
    openPartialModal(origin === 'source' ? 'source' : 'editor');
  };
  var sourcePartialBtn = document.getElementById('source-partial-translate-btn');
  if (sourcePartialBtn) sourcePartialBtn.addEventListener('click', function () { openPartialModal('source'); });
  ['partial-translate-close-x', 'partial-translate-cancel'].forEach(function (id) {
    var btn = document.getElementById(id);
    if (btn) btn.addEventListener('click', closePartialModal);
  });
  partialModal.addEventListener('cancel', abortPending);

  // 原文側から挿入するときは、末尾なら空行を1つはさんで足す。
  function insertionFor(translated) {
    var start = selStart;
    var end = selEnd;
    var text = translated;
    if (originPane === 'source') {
      var value = editorTextarea.value;
      if (start === 0 && end === 0 && value.length > 0) start = end = value.length;
      if (start === value.length && value.length > 0 && !value.endsWith('\n\n')) {
        text = (value.endsWith('\n') ? '\n' : '\n\n') + text;
      }
    }
    return { start: start, end: end, text: text };
  }

  partialSubmit.addEventListener('click', function () {
    var text = partialInput.value.trim();
    if (!text) {
      showPartialStatus(T('article_edit_enter_or_select_the_target_text'));
      return;
    }
    var styleInput = partialModal.querySelector('input[name="partial-style"]:checked');
    var beforeContext = '';
    var afterContext = '';
    if (editorTextarea && originPane === 'editor') {
      beforeContext = editorTextarea.value.substring(Math.max(0, selStart - 200), selStart);
      afterContext = editorTextarea.value.substring(selEnd, Math.min(editorTextarea.value.length, selEnd + 200));
    }

    var originalLabel = partialSubmit.textContent;
    partialSubmit.disabled = true;
    partialSubmit.textContent = T('article_edit_ai_translating_polishing');
    partialStatus.classList.add('hidden');

    abortPending();
    var abort = activeAbort = new AbortController();

    sorus.postJSON('/admin/articles/translate', {
      text: text,
      target_lang: (articleLangInput && articleLangInput.value) || 'en',
      source_lang: originPane === 'source' ? 'ja' : '',
      style: styleInput ? styleInput.value : 'natural',
      instruction: partialInstruction.value.trim(),
      source_article_id: sourceIdInput ? sourceIdInput.value : '',
      before_context: beforeContext,
      after_context: afterContext
    }, { signal: abort.signal }).then(function (res) {
      if (!res.ok || !res.data.ok) throw new Error(res.data.error || T('article_edit_processing_failed'));
      if (editorTextarea) {
        var at = insertionFor(res.data.translated_text || '');
        insertOrReplaceInTextarea(editorTextarea, at.start, at.end, at.text);
      }
      closePartialModal();
      showNotification(res.data.warning
        ? fillText(T('article_edit_ai_translation_polishing_of_the_selection_warning'), { warning: res.data.warning })
        : T('article_edit_ai_translation_polishing_of_the_selection'), false);
    }).catch(function (err) {
      if (err.name === 'AbortError') return;
      showPartialStatus(err.message || T('article_edit_a_network_error_occurred'));
    }).then(function () {
      activeAbort = null;
      partialSubmit.disabled = false;
      partialSubmit.textContent = originalLabel;
    });
  });
})();
