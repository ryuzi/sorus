// 記事編集画面の「AI で直す」（docs/specs/browser-ai-editing.md §3）。既にある本文を AI で直す操作は、すべてこの1つの流れにする:
//   対象を決める → 直し方を選ぶ／書く（compose）→ 提案を見る（review: 変更前と変更後）→ 本文に反映
//                                                    └ 追加の指示でやり直す・前の案に戻す
// 画面は templates/admin/partials/ai_modal.html の #ai-modal の compose・review ペイン。ダイアログの開閉・読み込み中・設定の案内と
// AI への要求は editor.js の window.sorusAI、本文への書き込みは window.sorusEditor.replaceRange（Ctrl+Z で戻せる）を使う。
// AI は本文を勝手に書き換えない: 「本文に反映」（全文翻訳では「タイトル・抜粋・本文に反映」）を押すまで編集欄は変わらない。
// 入口は AI ツールバーの「AI で直す」（ai.js が window.sorusAIEdit.open('editor') を呼ぶ）、原文ペインの「選択文を翻訳して挿入」
// （open('source')）、全文 AI 翻訳の確認（editor_translate.js が window.sorusAIEdit.openFields を呼ぶ）。
(function () {
  'use strict';
  var T = window.sorusT || function (key) { return key; };
  var modal = document.getElementById('ai-modal');
  var textarea = document.getElementById('content_markdown');
  var AI = window.sorusAI;
  if (!modal || !textarea || !AI || !window.sorusEditor || !modal.querySelector('[data-ai-pane="compose"]')) return;

  // サーバーと同じ上限（internal/server の maxAITextRunes・ai.MaxInstructionRunes）。
  var MAX_RUNES = 20000;
  var MAX_PROPOSALS = 5;
  var CONTEXT_RUNES = 200;

  function $(id) { return document.getElementById(id); }
  var errorBox = $('ai-edit-error');
  var scopeGroup = $('ai-edit-scope');
  var intentGroup = $('ai-edit-intents');
  var tooLong = $('ai-edit-too-long');
  var instruction = $('ai-edit-instruction');
  var submitButton = $('ai-edit-submit');
  var reviewScope = $('ai-edit-review-scope');
  var reviewCount = $('ai-edit-review-count');
  var prevButton = $('ai-edit-prev');
  var legend = $('ai-edit-legend');
  var notice = $('ai-edit-notice');
  var noChange = $('ai-edit-nochange');
  var result = $('ai-edit-result');
  var retryInput = $('ai-edit-retry-instruction');
  var retryButton = $('ai-edit-retry');
  var applyButton = $('ai-edit-apply');
  var providerLabel = $('ai-edit-provider');
  var toolbar = $('ai-toolbar');
  var translationMode = !!(toolbar && toolbar.dataset.aiMode === 'translation');

  // state は開いている「AI で直す」の状態。閉じたら null。
  //   target   'selection' | 'body' | 'source'（原文から入れる）| 'fields'（全文 AI 翻訳）
  //   original 差分の基準（開いたときの対象テキスト）。何回やり直しても、差分はこれと最新の案を比べる
  //   snapshot 開いたときの本文（全文翻訳では頼んだときの本文）。反映の前に変わっていないかを確かめる
  //   fieldSnapshot 全文翻訳を頼んだときのタイトル・抜粋。本文と同じく反映の前に確かめる
  //   range    本文で置き換える範囲 { start, end }
  //   proposals 案（新しいものが最後。最大 MAX_PROPOSALS）。各案は /admin/ai/edit の応答
  //   fields   全文 AI 翻訳の欄ごとの変更（title・excerpt・body）。本文の案は proposals で持つ
  var state = null;
  var controller = null;

  function runes(s) { return Array.from(s || '').length; }
  function fmtCount(n) { return T('js_ai_edit_chars', n.toLocaleString()); }
  function fieldValue(id) { var el = $(id); return el ? el.value : ''; }
  function latest() { return state.proposals[state.proposals.length - 1]; }
  function articleLang() { return fieldValue('article-lang') || 'ja'; }
  // sourceLang は原文ペインの記事の言語。選んだ文字列から推定すると、日本語の原文から英語の略語（API など）だけを選んだときに
  // 言語を取り違えるので、原文の記事の言語をそのまま送る。
  function sourceLang() { var pane = $('split-source-pane'); return pane ? pane.dataset.sourceLang || '' : ''; }

  function showError(message) {
    errorBox.textContent = message || '';
    errorBox.hidden = !message;
  }

  // --- ラジオボタン相当のチップ（role="radio"）---------------------------------------------------
  function radios(group) {
    return Array.prototype.filter.call(group.querySelectorAll('[role="radio"]'), function (b) { return !b.hidden; });
  }
  function checked(group) {
    return radios(group).filter(function (b) { return b.getAttribute('aria-checked') === 'true'; })[0] || null;
  }
  // check は group の中で btn だけを選ぶ（btn が null なら何も選ばない）。フォーカスは選んだもの（無ければ先頭）に移せるようにする。
  function check(group, btn) {
    var list = radios(group);
    list.forEach(function (b) { b.setAttribute('aria-checked', b === btn ? 'true' : 'false'); });
    tabStop(group, btn || list[0]);
  }
  // tabStop は group の中で Tab で止まるチップを btn だけにする。
  function tabStop(group, btn) {
    radios(group).forEach(function (b) { b.tabIndex = b === btn ? 0 : -1; });
  }
  // 左右（上下）キーでチップを移動する。直すところは移動で選び直し、直し方は移動だけ（押すと選ぶ・外す）。
  function arrowKeys(group, selectOnMove) {
    group.addEventListener('keydown', function (e) {
      var delta = { ArrowRight: 1, ArrowDown: 1, ArrowLeft: -1, ArrowUp: -1 }[e.key];
      if (!delta) return;
      var list = radios(group);
      var i = list.indexOf(document.activeElement);
      if (i < 0) return;
      var next = list[(i + delta + list.length) % list.length];
      e.preventDefault();
      if (selectOnMove) next.click();
      else tabStop(group, next);
      next.focus();
    });
  }

  // --- 頼む画面（compose）----------------------------------------------------------------------
  function scopeText(target) {
    if (target === 'source') return state.sourceText;
    if (target === 'selection') return state.snapshot.slice(state.selection.start, state.selection.end);
    return state.snapshot;
  }

  function currentIntent() {
    var b = checked(intentGroup);
    return b ? { intent: b.dataset.intent, targetLang: b.dataset.targetLang || '' } : null;
  }

  function updateCompose() {
    var target = state.target;
    var count = runes(scopeText(target));
    var over = count > MAX_RUNES;
    radios(scopeGroup).forEach(function (b) {
      var c = b.querySelector('[data-scope-count]');
      var n = runes(scopeText(b.dataset.scope));
      c.textContent = fmtCount(n);
      c.className = n > MAX_RUNES ? 'font-semibold text-rose-700' : '';
    });
    tooLong.hidden = !over;
    var hasRequest = !!currentIntent() || instruction.value.trim() !== '';
    submitButton.disabled = over || count === 0 || !hasRequest;
  }

  // translateTarget は「英語にする / 日本語にする」の翻訳先。翻訳モード・原文から入れるときは記事の言語、
  // 通常の執筆では記事の言語ではないほう。日英以外の記事では翻訳のチップを出さない。
  function translateTarget(origin) {
    var lang = articleLang();
    if (lang !== 'ja' && lang !== 'en') return '';
    if (translationMode || origin === 'source') return lang;
    return lang === 'ja' ? 'en' : 'ja';
  }

  // open は「AI で直す」を開く。origin は 'editor'（本文）か 'source'（原文ペインの選択から本文へ入れる）。
  function open(origin) {
    if (AI.readOnly()) {
      window.cmsToast(T('js_ai_readonly'), 'error');
      return;
    }
    // 翻訳は設定の「翻訳に使う AI」（DeepL など）を使うことがあるので、メインの AI か翻訳に使う AI のどちらかが使えれば開く。
    // 選んだ直し方に使う AI が未設定なら、頼んだときにサーバーの案内（configured:false）を出す。
    if (!AI.configured() && !AI.translateConfigured()) {
      AI.notConfigured('');
      return;
    }
    var value = textarea.value;
    var start = textarea.selectionStart || 0;
    var end = textarea.selectionEnd || 0;
    var s = { origin: origin, snapshot: value, selection: { start: start, end: end }, proposals: [], fields: null, sourceText: '' };
    if (origin === 'source') {
      var sel = window.getSelection ? String(window.getSelection()) : '';
      if (!sel.trim()) {
        window.cmsToast(T('js_ai_edit_select_source'), 'error');
        return;
      }
      s.sourceText = sel;
      s.target = 'source';
      // カーソルが先頭のまま触っていない本文には、末尾に足す。
      if (start === 0 && end === 0 && value.length > 0) start = end = value.length;
      s.selection = { start: start, end: end };
    } else {
      if (!value.trim()) {
        window.cmsToast(T('js_ai_need_body'), 'error');
        return;
      }
      s.target = start !== end ? 'selection' : 'body';
    }
    state = s;
    showError('');

    Array.prototype.forEach.call(scopeGroup.querySelectorAll('[role="radio"]'), function (b) {
      var scope = b.dataset.scope;
      b.hidden = origin === 'source' ? scope !== 'source' : (scope === 'source' || (scope === 'selection' && start === end));
    });
    check(scopeGroup, scopeGroup.querySelector('[data-scope="' + s.target + '"]'));

    var lang = translateTarget(origin);
    Array.prototype.forEach.call(intentGroup.querySelectorAll('[data-intent="translate"]'), function (b) {
      b.hidden = b.dataset.targetLang !== lang;
    });
    // 前回選んだチップは覚えない。原文から入れるときは翻訳を選んだ状態で開く。
    check(intentGroup, origin === 'source' ? intentGroup.querySelector('[data-intent="translate"]:not([hidden])') : null);
    updateCompose();
    AI.showPane('compose', T('ai_edit_open'));
    AI.open();
    var first = checked(intentGroup) || radios(intentGroup)[0];
    if (first) first.focus();
  }

  // targetParams は対象で決まる要求の項目を付ける。原文から入れるときは insert（原文と同じ訳でも本文は変わる）と原文の言語、
  // 選択範囲を直すときは前後の文脈。
  function targetParams(body) {
    if (state.target === 'source') {
      body.set('insert', 'true');
      if (sourceLang()) body.set('source_lang', sourceLang());
    }
    if (state.target !== 'selection') return;
    var v = state.snapshot;
    body.set('before_context', Array.from(v.slice(0, state.range.start)).slice(-CONTEXT_RUNES).join(''));
    body.set('after_context', Array.from(v.slice(state.range.end)).slice(0, CONTEXT_RUNES).join(''));
  }

  function submit() {
    if (!state || submitButton.disabled || state.target === 'fields') return;
    var target = state.target;
    state.original = scopeText(target);
    state.range = target === 'body' ? { start: 0, end: state.snapshot.length } : { start: state.selection.start, end: state.selection.end };
    var body = new URLSearchParams();
    body.set('text', state.original);
    var picked = currentIntent();
    if (picked) {
      body.set('intent', picked.intent);
      if (picked.intent === 'translate') body.set('target_lang', picked.targetLang);
    }
    if (instruction.value.trim()) body.set('instruction', instruction.value.trim());
    targetParams(body);
    send(body, 'compose');
  }

  // --- 要求と確認画面（review）------------------------------------------------------------------
  // send は /admin/ai/edit に送り、案を足して確認画面を出す。失敗したら from の画面に戻ってエラーを出す。
  function send(body, from) {
    if (controller) controller.abort();
    var current = controller = new AbortController();
    var s = state;
    showError('');
    AI.showLoading(T('ai_edit_open'), T('js_ai_edit_loading'));
    AI.request('/admin/ai/edit', body, current.signal).then(function (json) {
      if (current !== controller || s !== state) return;
      if (!json.configured) {
        AI.notConfigured(json.guide);
        return;
      }
      s.proposals.push(json);
      if (s.proposals.length > MAX_PROPOSALS) s.proposals.shift();
      retryInput.value = '';
      renderReview();
    }).catch(function (err) {
      if (current !== controller || s !== state || err.name === 'AbortError') return;
      AI.showPane(from, T('ai_edit_open'));
      showError(err.message || T('js_ai_failed'));
    }).finally(function () {
      if (current === controller) controller = null;
    });
  }

  // retry は表示中の（最新の）案を、クイックチップ（intent）か追加の指示でさらに書き直す。差分の基準は original のまま。
  function retry(intent, text) {
    if (!state || !state.proposals.length) return;
    if (!intent && !text) {
      retryInput.focus();
      return;
    }
    var body = new URLSearchParams();
    body.set('text', latest().text || '');
    body.set('original', state.original);
    if (intent) body.set('intent', intent);
    if (text) body.set('instruction', text);
    targetParams(body);
    send(body, 'review');
  }

  // block は1欄の「変更前と変更後」。同じ言語なら差分（サーバーでエスケープ済みの <ins>/<del> だけ）、言語が変わるなら
  // 左右（狭い画面は上下）に並べる。
  // 原文から入れるとき（sideBySide）は、訳が原文と同じ文字列でも本文に足す内容が分かるよう、いつも並べる。
  function block(proposal, before, sideBySide) {
    if (proposal.lang_changed || sideBySide) {
      var grid = document.createElement('div');
      grid.className = 'grid gap-3 sm:grid-cols-2';
      [[T('js_ai_edit_before'), before], [T('js_ai_edit_after'), proposal.text || '']].forEach(function (pair) {
        var col = document.createElement('div');
        var h = document.createElement('p');
        h.className = 'mb-1 text-xs font-semibold text-neutral-500';
        h.textContent = pair[0];
        var box = document.createElement('div');
        box.className = 'diff-view rounded-lg border border-neutral-200 bg-white p-3 text-sm leading-relaxed';
        box.textContent = pair[1];
        col.appendChild(h);
        col.appendChild(box);
        grid.appendChild(col);
      });
      return grid;
    }
    var view = document.createElement('div');
    view.className = 'diff-view rounded-lg border border-neutral-200 bg-white p-4 text-sm leading-relaxed';
    view.innerHTML = proposal.diff_html || '';
    return view;
  }

  function fieldLabel(name) {
    return { title: T('col_title'), excerpt: T('offline_draft_field_excerpt'), body: T('offline_draft_field_body') }[name] || name;
  }

  function renderReview() {
    var p = latest();
    result.textContent = '';
    var changed = !!p.changed;
    var inserting = state.target === 'source';
    var diffShown = !p.lang_changed && !inserting;
    if (state.fields) {
      state.fields.forEach(function (f) {
        var section = document.createElement('section');
        var h = document.createElement('h3');
        h.className = 'mb-1 text-xs font-semibold text-neutral-500';
        h.textContent = fieldLabel(f.field);
        section.appendChild(h);
        section.appendChild(f.field === 'body' ? block(p, f.before) : block(f, f.before));
        result.appendChild(section);
        if (f.field !== 'body' && f.changed) changed = true;
      });
      diffShown = true;
    } else if (changed) {
      result.appendChild(block(p, state.original, inserting));
    }
    noChange.hidden = changed;
    result.hidden = !changed && !state.fields;
    legend.hidden = !diffShown || (!changed && !state.fields);
    // 反映は案が変わったときだけ出す。ペインの切り替え（AI.showPane）も data-ai-off を見て出さない。
    applyButton.toggleAttribute('data-ai-off', !changed);
    applyButton.textContent = state.fields ? applyButton.dataset.labelFields : applyButton.dataset.labelBody;
    reviewScope.textContent = scopeLabel();
    reviewScope.hidden = !reviewScope.textContent;
    reviewCount.textContent = T('js_ai_edit_count', state.proposals.length);
    prevButton.hidden = state.proposals.length < 2;
    var label = T('js_ai_edit_provider', p.provider || '');
    if (AI.useRAG() && !p.rag_used) label += ' ' + T('js_ai_edit_no_rag');
    providerLabel.textContent = label;
    AI.showPane('review', T('ai_edit_open'));
    focusReview();
  }

  // focusReview は確認画面の結果（変更が無ければその知らせ）にフォーカスを移し、続けてやり直しへ Tab で進めるようにする。
  // 変更なしの知らせが出ているときは（全文翻訳で3欄とも変わらず、結果の欄も出ているときを含め）いつもその知らせにする。
  function focusReview() {
    (noChange.hidden ? result : noChange).focus();
  }

  // scopeLabel は確認画面の上に出す対象と文字数（頼む画面で選んだ「直すところ」のチップと同じ表示）。
  function scopeLabel() {
    var b = state.target === 'fields' ? null : scopeGroup.querySelector('[data-scope="' + state.target + '"]');
    return b ? b.textContent.replace(/\s+/g, ' ').trim() : '';
  }

  // apply は表示中の案を本文に反映する。開いたときから本文（全文翻訳ではタイトル・抜粋も）が変わっていたら反映しない。
  function apply() {
    if (!state || !state.proposals.length || AI.readOnly()) return;
    var s = state;
    var changedSince = textarea.value !== s.snapshot;
    if (s.fields) changedSince = changedSince || fieldValue('title') !== s.fieldSnapshot.title || fieldValue('excerpt') !== s.fieldSnapshot.excerpt;
    if (changedSince) {
      showError(T(s.fields ? 'js_ai_translate_changed' : 'js_ai_edit_changed'));
      return;
    }
    var text = latest().text || '';
    AI.close();
    if (s.fields) {
      var values = {};
      s.fields.forEach(function (f) { values[f.field] = f.field === 'body' ? text : f.after; });
      s.onApply(values);
      return;
    }
    if (s.target === 'source') {
      // 本文の末尾に足すときは、空行を1つはさむ。
      var value = textarea.value;
      if (s.range.start === value.length && value.length > 0 && !/\n\n$/.test(value)) text = (/\n$/.test(value) ? '\n' : '\n\n') + text;
    }
    window.sorusEditor.replaceRange(s.range.start, s.range.end, text, true);
    window.cmsToast(T('js_ai_edit_applied'), 'success');
  }

  // openFields は全文 AI 翻訳（/admin/articles/translate の応答）を、同じ確認画面で見せる。やり直しは本文欄だけに行う。
  //   opts.fields   [{field, before, after, diff_html, changed}]
  //   opts.provider・opts.rag_used  使った AI と過去記事を参照したか
  //   opts.snapshot 翻訳を頼んだときの3欄 { title, excerpt, content }。反映の前に、編集欄がこれと同じかを確かめる
  //                 （応答を待つ間や確認中に書いた内容を、古い差分のまま上書きしない）
  //   opts.notices  確認画面の上に出す注意（誰がいつ保存した内容を置き換えるか・保存していない変更がある、など）
  //   opts.onApply  「タイトル・抜粋・本文に反映」で呼ぶ。引数は { title, excerpt, body } の反映する値
  function openFields(opts) {
    var fields = opts.fields || [];
    var snap = opts.snapshot;
    var body = fields.filter(function (f) { return f.field === 'body'; })[0] || { field: 'body', before: snap.content, after: '', diff_html: '', changed: false };
    state = {
      origin: 'translate', target: 'fields', snapshot: snap.content, original: body.before,
      fieldSnapshot: { title: snap.title, excerpt: snap.excerpt },
      range: { start: 0, end: snap.content.length }, fields: fields, onApply: opts.onApply,
      proposals: [{ text: body.after, diff_html: body.diff_html, changed: body.changed, lang_changed: false, provider: opts.provider, rag_used: opts.rag_used }]
    };
    showError('');
    notice.textContent = '';
    (opts.notices || []).forEach(function (n) {
      if (!n) return;
      var line = document.createElement('p');
      line.textContent = n;
      notice.appendChild(line);
    });
    notice.hidden = !notice.childElementCount;
    retryInput.value = '';
    renderReview();
    AI.open();
    focusReview();
  }

  // --- 操作 --------------------------------------------------------------------------------
  scopeGroup.addEventListener('click', function (e) {
    var b = e.target.closest('[role="radio"]');
    if (!b || !state) return;
    state.target = b.dataset.scope;
    check(scopeGroup, b);
    updateCompose();
  });
  intentGroup.addEventListener('click', function (e) {
    var b = e.target.closest('[role="radio"]');
    if (!b || !state) return;
    // もう一度押すと外れる。
    check(intentGroup, b.getAttribute('aria-checked') === 'true' ? null : b);
    tabStop(intentGroup, b);
    updateCompose();
  });
  arrowKeys(scopeGroup, true);
  arrowKeys(intentGroup, false);
  instruction.addEventListener('input', function () { if (state) updateCompose(); });
  modal.querySelector('[data-ai-pane="compose"]').addEventListener('keydown', function (e) {
    if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) {
      e.preventDefault();
      submit();
    }
  });
  submitButton.addEventListener('click', submit);

  modal.querySelectorAll('[data-retry-intent]').forEach(function (b) {
    b.addEventListener('click', function () { retry(b.dataset.retryIntent, ''); });
  });
  retryButton.addEventListener('click', function () { retry('', retryInput.value.trim()); });
  retryInput.addEventListener('keydown', function (e) {
    if (e.key === 'Enter' && !e.isComposing) {
      e.preventDefault();
      retry('', retryInput.value.trim());
    }
  });
  prevButton.addEventListener('click', function () {
    if (!state || state.proposals.length < 2) return;
    state.proposals.pop();
    renderReview();
  });
  applyButton.addEventListener('click', apply);

  // 閉じたら（やめる・Esc・外側クリック）何も変えない。実行中の要求は止め、自由指示も捨てる。
  modal.addEventListener('close', function () {
    if (controller) controller.abort();
    controller = null;
    state = null;
    instruction.value = '';
    retryInput.value = '';
    showError('');
    notice.hidden = true;
  });

  var sourceButton = document.getElementById('source-partial-translate-btn');
  if (sourceButton) {
    // 押したときに原文の選択が消えないよう、ボタンにフォーカスを移さない。
    sourceButton.addEventListener('mousedown', function (e) { e.preventDefault(); });
    sourceButton.addEventListener('click', function () { open('source'); });
  }

  window.sorusAIEdit = { open: open, openFields: openFields };
})();
