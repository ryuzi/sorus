// メディアライブラリ（/admin/media）: 画像の詳細ダイアログ（メタデータの編集・AI 自動生成・URL のコピー）、
// 削除の確認ダイアログ、ドラッグ＆ドロップでの一括アップロード、複数選択と一括のタグの付け外し。
(function () {
  'use strict';

  var csrf = window.cmsCSRFToken();
  var messages = document.getElementById('media-messages');
  var results = document.getElementById('media-results');
  var grid = document.getElementById('media-grid');
  var syncStatus = document.getElementById('media-sync-status');
  function msg(name, n) {
    var text = messages ? messages.getAttribute('data-' + name) || '' : '';
    return n === undefined ? text : text.replace('{n}', String(n));
  }

  // 画像を変えたら message で知らせ、未反映の画像があれば（応答の remote_dirty）公開サーバーへ反映する（remote_sync.js の sorus.sendSaved）。
  // 自動の反映がオフなら、画面上部の共通バナー（layout.html の #remote-dirty-banner。この画面では未反映が無くても隠して置いてある）の
  // 「フォトギャラリー／メディア」を足す・外す（sorus_common.js）。
  function mediaSaved(json, message) {
    if (json.remote_dirty && window.sorus.sendSaved) {
      window.sorus.sendSaved(message);
      return;
    }
    window.cmsToast(message, 'success');
    if (json.remote_dirty) window.sorus.remoteDirty.add('media');
    else window.sorus.remoteDirty.remove('media');
  }

  // カードのタグの表示を tags（", " 区切り）にする。タグが無ければ「タグなし」と分かるように出す。
  function setTagPreview(card, tags) {
    var preview = card.querySelector('.media-tags-preview');
    if (!preview) return;
    preview.textContent = tags || msg('no-tags');
    preview.classList.toggle('is-empty', !tags);
  }

  // 一括のタグ操作の後は一覧を読み直す（絞り込みの結果とタグの枚数を新しくする）。結果の通知（admin.js が data-flash から出す）と、公開サーバーへの
  // 自動の反映（?reflect=）は、読み直した後に行う。
  var flashKey = 'sorus-media-flash';
  try {
    var flash = window.sessionStorage.getItem(flashKey);
    if (flash) {
      window.sessionStorage.removeItem(flashKey);
      document.getElementById('toast-container').setAttribute('data-flash', flash);
    }
  } catch (e) { /* 保存できない環境では通知を出さないだけ */ }
  function reloadWithToast(text) {
    try { window.sessionStorage.setItem(flashKey, text); } catch (e) { /* 通知なしで読み直す */ }
    var url = new URL(window.location.href);
    url.searchParams.delete('flash');
    url.searchParams.set('reflect', 'remote_sending');
    window.location.replace(url);
  }

  // --- 複数選択と一括のタグ操作 -------------------------------------------------
  // 「このページをすべて選択」（#media-select-all）は、選んだ数に合わせて、全部ならチェック、一部なら中間の表示にする。
  var bulkBar = document.getElementById('media-bulk-bar');
  function bulkChecks() { return Array.from(grid.querySelectorAll('.media-select-checkbox')); }
  var bulkCount = document.getElementById('media-bulk-count');
  var selectAll = document.getElementById('media-select-all');
  function selectedChecks() { return bulkChecks().filter(function (box) { return box.checked; }); }
  function refreshBulkBar() {
    var selected = selectedChecks();
    if (selectAll) {
      var count = bulkChecks().length;
      document.getElementById('media-select-controls').hidden = count === 0;
      selectAll.checked = count > 0 && selected.length === count;
      selectAll.indeterminate = selected.length > 0 && selected.length < count;
    }
    if (!bulkBar) return;
    bulkBar.classList.toggle('hidden', selected.length === 0);
    if (bulkCount) bulkCount.textContent = msg('bulk-selected', selected.length);
  }
  grid.addEventListener('change', function (e) {
    if (e.target.matches('.media-select-checkbox')) refreshBulkBar();
  });
  if (selectAll) selectAll.addEventListener('change', function () {
    bulkChecks().forEach(function (box) { box.checked = selectAll.checked; });
    refreshBulkBar();
  });
  var bulkClear = document.getElementById('media-bulk-clear');
  if (bulkClear) bulkClear.addEventListener('click', function () {
    bulkChecks().forEach(function (box) { box.checked = false; });
    refreshBulkBar();
  });
  function cardTags(card) {
    return (card.dataset.tags || '').split(',').map(function (t) { return t.trim(); }).filter(Boolean);
  }
  // knownTagStats は、タグを足すときの候補（これまでに使ったタグ）。GET /admin/api/media/tags を1回だけ読み、
  // { tags: タグ名の順, popular: [{tag, count}] 多い順 } にする。読めなければこの画面に出ている写真のタグを使う。
  var knownTagsPromise = null;
  function knownTagStats() {
    if (!knownTagsPromise) {
      var onPage = [];
      document.querySelectorAll('.media-card').forEach(function (card) {
        cardTags(card).forEach(function (t) { if (onPage.indexOf(t) < 0) onPage.push(t); });
      });
      var fallback = function () {
        onPage.sort();
        return { tags: onPage, popular: onPage.map(function (t) { return { tag: t, count: 0 }; }) };
      };
      knownTagsPromise = fetch('/admin/api/media/tags', { credentials: 'same-origin', headers: { 'Accept': 'application/json' } })
        .then(function (res) { if (!res.ok) throw new Error('tags'); return res.json(); })
        .then(function (json) {
          if (!Array.isArray(json.tags)) return fallback();
          var popular = Array.isArray(json.popular) ? json.popular : json.tags.map(function (t) { return { tag: t, count: 0 }; });
          return { tags: json.tags, popular: popular };
        })
        .catch(function () { knownTagsPromise = null; return fallback(); });
    }
    return knownTagsPromise;
  }
  function knownTags() {
    return knownTagStats().then(function (stats) { return stats.tags; });
  }
  // タグの入力は管理画面共通の入力モーダル（window.sorusPrompt）で行う。足すときはこれまでのタグ、外すときは選んだ写真に
  // 付いているタグを、押すと入力欄に入る候補として並べる。
  function applyBulkTags(mode) {
    var selected = selectedChecks();
    if (!selected.length) return;
    var suggestions;
    if (mode === 'add') {
      suggestions = knownTags();
    } else {
      var onSelected = [];
      selected.forEach(function (box) {
        cardTags(box.closest('li').querySelector('.media-card')).forEach(function (t) { if (onSelected.indexOf(t) < 0) onSelected.push(t); });
      });
      suggestions = Promise.resolve(onSelected.sort());
    }
    suggestions.then(function (list) {
      return window.sorusPrompt({
        title: msg(mode === 'add' ? 'bulk-title-add' : 'bulk-title-remove'),
        message: msg(mode === 'add' ? 'bulk-prompt-add' : 'bulk-prompt-remove'),
        label: msg('bulk-tags-label'),
        placeholder: msg('bulk-tags-placeholder'),
        okLabel: msg(mode === 'add' ? 'bulk-title-add' : 'bulk-title-remove'),
        suggestions: list,
        suggestionsLabel: msg(mode === 'add' ? 'bulk-suggest-add' : 'bulk-suggest-remove')
      });
    }).then(function (entered) {
      if (entered === null) return;
      sendBulkTags(mode, selected, entered);
    });
  }
  function sendBulkTags(mode, selected, entered) {
    var tags = entered.split(/[,，、]/).map(function (tag) { return tag.trim(); }).filter(Boolean);
    if (!tags.length) return;
    var payload = { media_ids: selected.map(function (box) { return box.closest('li').querySelector('.media-card').dataset.mediaId; }), add_tags: mode === 'add' ? tags : [], remove_tags: mode === 'remove' ? tags : [] };
    fetch('/admin/api/media/bulk-tags', {
      method: 'POST', credentials: 'same-origin',
      headers: { 'X-CSRF-Token': csrf, 'Accept': 'application/json', 'Content-Type': 'application/json' },
      body: JSON.stringify(payload)
    }).then(function (res) {
      return res.json().catch(function () { return {}; }).then(function (json) {
        if (!res.ok) throw new Error(json.message || msg('bulk-error'));
        return json;
      });
    }).then(function (json) {
      reloadWithToast(msg('bulk-success', json.updated_count));
    }).catch(function (err) { window.cmsToast(err && err.message && err.message !== 'Failed to fetch' ? err.message : msg('bulk-error'), 'error'); });
  }
  var bulkAdd = document.getElementById('media-bulk-add');
  var bulkRemove = document.getElementById('media-bulk-remove');
  if (bulkAdd) bulkAdd.addEventListener('click', function () { applyBulkTags('add'); });
  if (bulkRemove) bulkRemove.addEventListener('click', function () { applyBulkTags('remove'); });
  refreshBulkBar();

  // --- 詳細ダイアログ ---------------------------------------------------------
  var inspector = document.getElementById('media-inspector');
  var inspectorImage = document.getElementById('media-inspector-image');
  var inspectorVideo = document.getElementById('media-inspector-video');
  var inspectorPreviewStatus = document.getElementById('media-inspector-preview-status');
  var metaForm = document.getElementById('media-meta-form');
  var saveButton = document.getElementById('media-save');
  var aiPanel = document.getElementById('media-ai-panel');
  var analyzeButton = document.getElementById('media-ai-analyze');
  var analyzeLabel = analyzeButton ? analyzeButton.textContent : '';
  var aiSuggestions = document.getElementById('media-ai-suggestions');
  var deleteDialog = document.getElementById('media-delete-dialog');
  var deleteForm = document.getElementById('media-delete-form');
  var current = null;

  function setText(id, text) {
    var el = document.getElementById(id);
    if (el) el.textContent = text || '';
  }
  function setValue(id, value) {
    var el = document.getElementById(id);
    if (el) el.value = value || '';
  }
  function showUsage(el, n) {
    if (!el) return;
    n = parseInt(n, 10) || 0;
    el.hidden = n === 0;
    el.textContent = el.getAttribute('data-template').replace('{n}', String(n));
  }

  // --- 詳細ダイアログのタグ ---------------------------------------------------------
  // 送る値はカンマ区切りの欄（#media-tags）だけで、ここの部品はすべてその欄を読み書きする。
  //   付いているタグ: × 付きのチップ（#media-tag-selected）。× で外す。
  //   探して足す: 1つの欄（#media-tag-search、combobox）。部分一致の候補（最大 8 件）を出し、既存に無ければ先頭に
  //     「新しいタグとして追加」を出す。↑↓ で選び Enter で追加、Esc で閉じる、空欄で Backspace なら最後のタグを外す。
  //   よく使うタグ（多い順・年以外の上位）と年のタグ（YYYY年）、すべてのタグは押すと付け外しできるチップ。
  var tagInput = document.getElementById('media-tags');
  var tagEditor = document.getElementById('media-tag-editor');
  var tagSelected = document.getElementById('media-tag-selected');
  var tagSearch = document.getElementById('media-tag-search');
  var tagOptions = document.getElementById('media-tag-options');
  var tagStatus = document.getElementById('media-tag-status');
  var tagChips = document.getElementById('media-tag-chips');
  var tagPopularGroup = document.getElementById('media-tag-popular-group');
  var tagYears = document.getElementById('media-tag-years');
  var tagYearGroup = document.getElementById('media-tag-year-group');
  var tagAll = document.getElementById('media-tag-all-tags');
  var tagAllList = document.getElementById('media-tag-all-tags-list');
  var POPULAR_TAG_LIMIT = 12;
  var MAX_TAG_OPTIONS = 8;
  // 年のタグ（例: 2026年）の書き方は画面から受け取る（data-year-tag-suffix。タグはデータなので表示言語によらない）。
  var yearTagSuffix = (tagEditor && tagEditor.getAttribute('data-year-tag-suffix')) || '';
  var YEAR_TAG = new RegExp('^(\\d{4})' + yearTagSuffix.replace(/[.*+?^${}()|[\]\\]/g, '\\$&') + '$');
  var tagStats = { tags: [], popular: [] };
  var activeOption = -1;

  function editorMsg(name, values) {
    var text = (tagEditor && tagEditor.getAttribute('data-msg-' + name)) || '';
    Object.keys(values || {}).forEach(function (k) { text = text.split('{' + k + '}').join(values[k]); });
    return text;
  }
  function inputTags() {
    var out = [];
    if (!tagInput) return out;
    tagInput.value.split(/[,，、]/).forEach(function (t) {
      t = t.trim();
      if (t && out.indexOf(t) < 0) out.push(t);
    });
    return out;
  }
  function setInputTags(list) {
    tagInput.value = list.join(', ');
    syncTagChips();
  }
  function toggleTag(tag) {
    var now = inputTags();
    var at = now.indexOf(tag);
    if (at >= 0) now.splice(at, 1);
    else now.push(tag);
    setInputTags(now);
  }
  function addTag(tag) {
    tag = String(tag || '').replace(/[,，、]/g, ' ').trim();
    if (!tag) return;
    var now = inputTags();
    if (now.indexOf(tag) < 0) now.push(tag);
    setInputTags(now);
  }
  // normalizeTag は検索用に、全角・半角（NFKC）と大文字・小文字、ひらがな・カタカナの違いをそろえる。
  function normalizeTag(t) {
    var s = String(t || '');
    if (s.normalize) s = s.normalize('NFKC');
    return s.toLowerCase().replace(/[\u30a1-\u30f6]/g, function (c) { return String.fromCharCode(c.charCodeAt(0) - 0x60); }).trim();
  }
  function chipButton(tag, count) {
    var b = document.createElement('button');
    b.type = 'button';
    b.className = 'tag-chip';
    b.setAttribute('data-tag', tag);
    b.setAttribute('aria-pressed', 'false');
    b.textContent = tag;
    if (count) {
      var n = document.createElement('span');
      n.className = 'tag-chip-count';
      n.textContent = String(count);
      b.appendChild(n);
    }
    return b;
  }
  // syncTagChips は付いているタグのチップと、各チップの押下状態を欄の値に合わせる。
  function syncTagChips() {
    if (!tagInput) return;
    var now = inputTags();
    if (tagSelected) {
      tagSelected.textContent = '';
      now.forEach(function (t) {
        var li = document.createElement('li');
        li.className = 'tag-chip is-selected';
        li.setAttribute('data-selected-tag', t);
        var name = document.createElement('span');
        name.textContent = t;
        var x = document.createElement('button');
        x.type = 'button';
        x.className = 'tag-chip-remove';
        x.setAttribute('data-remove-tag', t);
        x.setAttribute('aria-label', editorMsg('remove', { t: t }));
        x.textContent = '×';
        li.appendChild(name);
        li.appendChild(x);
        tagSelected.appendChild(li);
      });
      if (!now.length) {
        var empty = document.createElement('li');
        empty.className = 'text-xs text-neutral-400';
        empty.textContent = editorMsg('none');
        tagSelected.appendChild(empty);
      }
    }
    if (tagEditor) {
      Array.prototype.forEach.call(tagEditor.querySelectorAll('button[data-tag]'), function (chip) {
        chip.setAttribute('aria-pressed', now.indexOf(chip.getAttribute('data-tag')) >= 0 ? 'true' : 'false');
      });
    }
    if (tagSearch && tagSearch.value.trim()) renderTagOptions();
  }
  // renderTagChips はよく使うタグ・年のタグ・すべてのタグを、これまでに使ったタグから作り直す。
  function renderTagChips() {
    if (!tagInput) return;
    syncTagChips();
    knownTagStats().then(function (stats) {
      tagStats = stats;
      var popular = [];
      var years = [];
      (stats.popular || []).forEach(function (tc) {
        if (YEAR_TAG.test(tc.tag)) years.push(tc.tag);
        else if (popular.length < POPULAR_TAG_LIMIT) popular.push(tc);
      });
      // 年は新しい順。今年のタグがまだ無くても、押すだけで付けられるよう候補に出す。
      var thisYear = new Date().getFullYear() + yearTagSuffix;
      if (yearTagSuffix && years.indexOf(thisYear) < 0) years.push(thisYear);
      years.sort(function (a, b) { return b.localeCompare(a); });
      if (tagChips) {
        tagChips.textContent = '';
        popular.forEach(function (tc) { tagChips.appendChild(chipButton(tc.tag, tc.count)); });
        tagPopularGroup.hidden = popular.length === 0;
      }
      if (tagYears) {
        tagYears.textContent = '';
        years.forEach(function (t) { tagYears.appendChild(chipButton(t)); });
        tagYearGroup.hidden = years.length === 0;
      }
      var others = (stats.tags || []).filter(function (t) { return !YEAR_TAG.test(t); });
      if (tagAll && tagAllList) {
        tagAllList.textContent = '';
        others.forEach(function (t) { tagAllList.appendChild(chipButton(t)); });
        tagAll.querySelector('summary').textContent = editorMsg('all', { n: String(others.length) });
        tagAll.hidden = others.length <= popular.length;
      }
      syncTagChips();
    });
  }
  // tagMatches は欄に入力中の語に部分一致する、まだ付いていないタグ（前方一致を先に）を返す。
  function tagMatches(q) {
    var nq = normalizeTag(q);
    if (!nq) return [];
    var now = inputTags();
    var head = [];
    var rest = [];
    (tagStats.popular || []).forEach(function (tc) {
      if (now.indexOf(tc.tag) >= 0) return;
      var at = normalizeTag(tc.tag).indexOf(nq);
      if (at === 0) head.push(tc);
      else if (at > 0) rest.push(tc);
    });
    return head.concat(rest).slice(0, MAX_TAG_OPTIONS);
  }
  function closeTagOptions() {
    if (!tagOptions) return;
    tagOptions.hidden = true;
    tagOptions.textContent = '';
    activeOption = -1;
    tagSearch.setAttribute('aria-expanded', 'false');
    tagSearch.removeAttribute('aria-activedescendant');
  }
  function renderTagOptions() {
    var q = tagSearch.value.replace(/[,，、]/g, ' ').trim();
    tagOptions.textContent = '';
    activeOption = -1;
    tagSearch.removeAttribute('aria-activedescendant');
    if (!q) { closeTagOptions(); return; }
    var options = [];
    var exact = (tagStats.tags || []).some(function (t) { return normalizeTag(t) === normalizeTag(q); }) || inputTags().indexOf(q) >= 0;
    if (!exact) options.push({ tag: q, isNew: true });
    tagMatches(q).forEach(function (tc) { options.push({ tag: tc.tag, count: tc.count }); });
    options.forEach(function (o, i) {
      var li = document.createElement('li');
      li.id = 'media-tag-option-' + i;
      li.setAttribute('role', 'option');
      li.setAttribute('aria-selected', 'false');
      li.setAttribute('data-option-tag', o.tag);
      li.className = 'flex cursor-pointer items-center justify-between gap-2 px-3 py-2 hover:bg-neutral-100' + (o.isNew ? ' font-medium text-neutral-900' : ' text-neutral-700');
      var name = document.createElement('span');
      name.className = 'min-w-0 truncate';
      name.textContent = o.isNew ? editorMsg('add-new', { t: o.tag }) : o.tag;
      li.appendChild(name);
      if (o.count) {
        var n = document.createElement('span');
        n.className = 'shrink-0 text-xs text-neutral-400';
        n.textContent = String(o.count);
        li.appendChild(n);
      }
      tagOptions.appendChild(li);
    });
    tagOptions.hidden = options.length === 0;
    tagSearch.setAttribute('aria-expanded', options.length ? 'true' : 'false');
    if (tagStatus) tagStatus.textContent = editorMsg('results', { n: String(options.length) });
    if (options.length) moveTagOption(0);
  }
  function moveTagOption(i) {
    var items = tagOptions.querySelectorAll('[role="option"]');
    if (!items.length) return;
    activeOption = (i + items.length) % items.length;
    Array.prototype.forEach.call(items, function (li, k) {
      var on = k === activeOption;
      li.setAttribute('aria-selected', on ? 'true' : 'false');
      li.classList.toggle('bg-neutral-100', on);
    });
    tagSearch.setAttribute('aria-activedescendant', items[activeOption].id);
  }
  function chooseTagOption(li) {
    addTag(li ? li.getAttribute('data-option-tag') : tagSearch.value);
    tagSearch.value = '';
    closeTagOptions();
    tagSearch.focus();
  }
  if (tagEditor && tagInput) {
    tagEditor.addEventListener('click', function (e) {
      var remove = e.target.closest('[data-remove-tag]');
      if (remove) {
        var now = inputTags();
        var at = now.indexOf(remove.getAttribute('data-remove-tag'));
        if (at >= 0) now.splice(at, 1);
        setInputTags(now);
        if (tagSearch) tagSearch.focus();
        return;
      }
      var chip = e.target.closest('button[data-tag]');
      if (chip) toggleTag(chip.getAttribute('data-tag'));
    });
    tagInput.addEventListener('input', syncTagChips);
  }
  if (tagSearch && tagOptions) {
    tagSearch.addEventListener('input', function () {
      // カンマを打ったら、その前までをタグとして足す。
      if (/[,，、]/.test(tagSearch.value)) {
        var parts = tagSearch.value.split(/[,，、]/);
        tagSearch.value = parts.pop();
        parts.forEach(addTag);
      }
      renderTagOptions();
    });
    tagSearch.addEventListener('keydown', function (e) {
      if (e.isComposing || e.keyCode === 229) return;
      if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
        if (tagOptions.hidden) renderTagOptions();
        moveTagOption(activeOption + (e.key === 'ArrowDown' ? 1 : -1));
        e.preventDefault();
      } else if (e.key === 'Enter') {
        // Enter は詳細の保存（フォームの送信）ではなく、タグの追加にする。
        e.preventDefault();
        var items = tagOptions.querySelectorAll('[role="option"]');
        if (tagSearch.value.trim()) chooseTagOption(items[activeOption] || null);
      } else if (e.key === 'Escape') {
        if (!tagOptions.hidden || tagSearch.value) {
          // ダイアログを閉じず、候補と入力だけを消す。
          e.preventDefault();
          e.stopPropagation();
          tagSearch.value = '';
          closeTagOptions();
        }
      } else if (e.key === 'Backspace' && !tagSearch.value) {
        var now = inputTags();
        if (now.length) {
          now.pop();
          setInputTags(now);
        }
      }
    });
    tagOptions.addEventListener('mousedown', function (e) {
      // 候補を押した瞬間に欄のフォーカスが外れて候補が消えないようにする。
      e.preventDefault();
    });
    tagOptions.addEventListener('click', function (e) {
      var li = e.target.closest('[role="option"]');
      if (li) chooseTagOption(li);
    });
    tagSearch.addEventListener('blur', function () { setTimeout(closeTagOptions, 150); });
  }

  function showInspectorPreview(d) {
    var pending = d.syncing === 'true';
    var isVideo = d.mime.startsWith('video/');
    inspectorPreviewStatus.textContent = msg('preview-pending');
    inspectorPreviewStatus.hidden = !pending;
    inspectorImage.hidden = pending || isVideo;
    inspectorVideo.hidden = pending || !isVideo;
    if (inspectorImage.hidden) inspectorImage.removeAttribute('src');
    if (inspectorVideo.hidden && inspectorVideo.hasAttribute('src')) {
      inspectorVideo.removeAttribute('src');
      inspectorVideo.load();
    }
    if (!inspectorVideo.hidden) {
      inspectorVideo.src = d.url;
      inspectorVideo.setAttribute('aria-label', d.alt || d.filename);
    }
    if (!inspectorImage.hidden) {
      inspectorImage.src = d.url;
      inspectorImage.alt = d.alt;
    }
    if (analyzeButton && !analyzeButton.hasAttribute('aria-busy')) analyzeButton.disabled = pending;
  }

  // showMeta は説明の欄に値を入れ、その値を opened に覚える。保存するときにいっしょに送り、開いている間に公開サーバーから届いた説明を、
  // 変えていない欄の古い値で戻さないようにする（サーバーは変えた欄だけを保存する）。
  var opened = {};
  function showMeta(alt, caption, tags) {
    opened = { opened_alt: alt, opened_caption: caption, opened_ai_tags: tags };
    setValue('media-alt', alt);
    setValue('media-caption', caption);
    setValue('media-tags', tags);
  }

  // showLocked は、この PC で変えられない画像なら、変える操作の代わりに理由（data-locked）を出す。説明も見るだけの PC（#media-meta-view が
  // ある）では、欄の代わりに文で見せる。
  function showLocked(d) {
    var locked = !!d.locked;
    setText('media-locked', d.locked || '');
    document.getElementById('media-locked').hidden = !locked;
    var remove = document.getElementById('media-delete');
    if (remove) remove.hidden = locked;
    var view = document.getElementById('media-meta-view');
    if (!view) return;
    view.hidden = !locked;
    metaForm.hidden = locked;
    ['alt', 'caption', 'tags'].forEach(function (name) { setText('media-view-' + name, d[name] || '-'); });
  }

  function openInspector(card) {
    current = card;
    var d = card.dataset;
    var isVideo = d.mime.startsWith('video/');
    setText('media-inspector-title', d.filename);
    showInspectorPreview(d);
    if (aiPanel) aiPanel.hidden = isVideo;
    ['media-inspector-size-label', 'media-inspector-size', 'media-url-image-label', 'media-url-other-sizes'].forEach(function (id) {
      document.getElementById(id).hidden = isVideo;
    });
    document.getElementById('media-url-video-label').hidden = !isVideo;
    setText('media-inspector-size', d.width + ' x ' + d.height + ' px');
    setText('media-inspector-mime', d.mime);
    setText('media-inspector-created', d.created);
    setText('media-inspector-uploader', d.uploader || '-');
    showUsage(document.getElementById('media-inspector-usage'), d.usage);
    setValue('media-url-markdown', d.markdown);
    setValue('media-url-large', d.url);
    setText('media-url-original', d.original);
    setText('media-url-medium', d.medium);
    setText('media-url-small', d.small);
    metaForm.action = '/admin/media/' + encodeURIComponent(d.mediaId);
    showMeta(d.alt, d.caption, d.tags);
    showLocked(d);
    if (tagSearch) { tagSearch.value = ''; closeTagOptions(); }
    clearAISuggestions();
    renderTagChips();
    inspector.showModal();
  }

  // update は保存後の値（サーバーが整えた値）をカードと詳細ダイアログに反映する。
  function update(card, item) {
    var d = card.dataset;
    d.alt = item.alt;
    d.caption = item.caption;
    d.tags = item.ai_tags;
    d.markdown = item.markdown;
    d.usage = String(item.usage_count);
    var thumb = card.querySelector('img');
    if (thumb) thumb.alt = item.alt;
    // 応答を待つ間にダイアログで別の画像を開いていれば、入力欄はその画像のまま残す。
    if (current !== card) return;
    if (d.mime.startsWith('video/')) inspectorVideo.setAttribute('aria-label', item.alt || d.filename);
    showMeta(item.alt, item.caption, item.ai_tags);
    setValue('media-url-markdown', item.markdown);
    syncTagChips();
  }

  if (inspector) {
    grid.addEventListener('click', function (e) {
      var card = e.target.closest('.media-card');
      if (card) openInspector(card);
    });
    [inspectorImage, inspectorVideo].forEach(function (preview) {
      preview.addEventListener('error', function () {
        if (preview.hidden) return;
        preview.hidden = true;
        inspectorPreviewStatus.textContent = msg('preview-unavailable');
        inspectorPreviewStatus.hidden = false;
      });
    });
    inspector.querySelectorAll('[data-media-close]').forEach(function (b) {
      b.addEventListener('click', function () { inspector.close(); });
    });
    inspector.addEventListener('click', function (e) { if (e.target === inspector) inspector.close(); });
    inspector.addEventListener('close', function () {
      if (!inspector.open && inspectorVideo.hasAttribute('src')) {
        inspectorVideo.pause();
        inspectorVideo.removeAttribute('src');
        inspectorVideo.load();
      }
    });

    metaForm.addEventListener('submit', function (e) {
      e.preventDefault();
      if (!current) return;
      var card = current;
      var body = new URLSearchParams(new FormData(metaForm));
      Object.keys(opened).forEach(function (name) { body.set(name, opened[name]); });
      saveButton.disabled = true;
      fetch(metaForm.action, {
        method: 'POST',
        headers: { 'X-CSRF-Token': csrf, 'Accept': 'application/json' },
        body: body,
        credentials: 'same-origin'
      }).then(function (res) {
        return res.json().catch(function () { return {}; }).then(function (json) {
          if (!res.ok) throw new Error(json.message || msg('save-error'));
          return json;
        });
      }).then(function (item) {
        setTagPreview(card, item.ai_tags || '');
        knownTagsPromise = null; // 新しく入力したタグも、次からは候補に出す。
        update(card, item);
        if (current === card) {
          clearAISuggestions();
          renderTagChips();
        }
        mediaSaved(item, msg('saved'));
      }).catch(function (err) {
        window.cmsToast(err.message || msg('save-error'), 'error');
      }).finally(function () { saveButton.disabled = false; });
    });
  }

  // --- AI 自動生成 -------------------------------------------------------------
  // 画像を AI に解析させ、空欄を結果で埋める。入力済みの説明は案だけを示し、保存は利用者が選んだ後に行う。
  // タグはサーバーが今のタグを残したまま AI のタグを足して保存する（応答の ai_tags）。
  // 解析中にダイアログで別の画像を開いた場合も、結果は解析を始めた画像のカードに反映する（update を参照）。
  if (inspector && analyzeButton) {
    analyzeButton.addEventListener('click', function () {
      if (!current || aiPanel.hidden) return;
      var card = current;
      analyzeButton.disabled = true;
      saveButton.disabled = true;
      analyzeButton.textContent = msg('analyzing');
      analyzeButton.setAttribute('aria-busy', 'true');
      fetch('/admin/api/media/' + encodeURIComponent(card.dataset.mediaId) + '/analyze', {
        method: 'POST',
        headers: { 'X-CSRF-Token': csrf, 'Accept': 'application/json' },
        credentials: 'same-origin'
      }).then(function (res) {
        return res.json().catch(function () { return {}; }).then(function (json) {
          if (!res.ok) throw new Error(json.message || msg('analyze-error'));
          return json;
        });
      }).then(function (item) {
        setTagPreview(card, item.ai_tags || '');
        knownTagsPromise = null;
        update(card, item);
        if (current === card) {
          showAISuggestions(item);
          renderTagChips();
        }
        mediaSaved(item, msg('analyzed'));
      }).catch(function (err) {
        window.cmsToast(err.message || msg('analyze-error'), 'error');
      }).finally(function () {
        analyzeButton.disabled = current && current.dataset.syncing === 'true';
        saveButton.disabled = false;
        analyzeButton.textContent = analyzeLabel;
        analyzeButton.removeAttribute('aria-busy');
      });
    });
  }

  function showAISuggestions(item) {
    if (!aiSuggestions) return;
    aiSuggestions.replaceChildren();
    var rows = [
      {key: 'alt', field: 'media-alt', title: aiSuggestions.dataset.titleAlt},
      {key: 'caption', field: 'media-caption', title: aiSuggestions.dataset.titleCaption}
    ].filter(function (row) { return item['suggested_' + row.key]; });
    aiSuggestions.hidden = rows.length === 0;
    if (!rows.length) return;
    var note = document.createElement('p');
    note.className = 'text-xs text-neutral-600';
    note.textContent = aiSuggestions.dataset.note;
    aiSuggestions.appendChild(note);
    rows.forEach(function (row) {
      var box = document.createElement('div');
      box.className = 'rounded-md border border-amber-200 bg-white p-2 text-xs';
      var title = document.createElement('p');
      title.className = 'font-semibold text-neutral-800';
      title.textContent = row.title;
      box.appendChild(title);
      [[aiSuggestions.dataset.current, document.getElementById(row.field).value],
        [aiSuggestions.dataset.suggestion, item['suggested_' + row.key]]].forEach(function (pair) {
        var line = document.createElement('p');
        line.className = 'mt-1 whitespace-pre-wrap break-words text-neutral-700';
        var label = document.createElement('strong');
        label.textContent = pair[0] + ': ';
        line.appendChild(label);
        line.appendChild(document.createTextNode(pair[1]));
        box.appendChild(line);
      });
      var use = document.createElement('button');
      use.type = 'button';
      use.className = 'mt-2 rounded border border-neutral-300 px-2 py-1 font-medium text-neutral-800 hover:bg-neutral-50';
      use.textContent = aiSuggestions.dataset.use;
      use.addEventListener('click', function () {
        document.getElementById(row.field).value = item['suggested_' + row.key];
      });
      box.appendChild(use);
      aiSuggestions.appendChild(box);
    });
  }

  function clearAISuggestions() {
    if (!aiSuggestions) return;
    aiSuggestions.replaceChildren();
    aiSuggestions.hidden = true;
  }

  // --- 削除の確認ダイアログ ---------------------------------------------------
  var deleteOpen = document.getElementById('media-delete-open');
  if (deleteOpen && deleteDialog) {
    deleteOpen.addEventListener('click', function () {
      if (!current) return;
      deleteForm.action = '/admin/media/' + encodeURIComponent(current.dataset.mediaId) + '/delete';
      setText('media-delete-name', current.dataset.filename);
      showUsage(document.getElementById('media-delete-usage'), current.dataset.usage);
      deleteDialog.showModal();
    });
    deleteDialog.querySelectorAll('[data-media-delete-cancel]').forEach(function (b) {
      b.addEventListener('click', function () { deleteDialog.close(); });
    });
  }

  // 取得中のカードはプレビューだけを差し替え、詳細画面で編集中の項目を保つ。
  function showReadyThumbnail(card, item) {
    var frame = card.querySelector('[data-media-preview]');
    var ready = frame.querySelector('template').content.cloneNode(true);
    var thumb = ready.querySelector('img, video');
    if (thumb.tagName === 'IMG') thumb.alt = card.dataset.alt;
    frame.replaceChildren(ready);
    thumb.src = item.thumbnail_url + (thumb.tagName === 'VIDEO' ? '#t=0.001' : '');
    delete card.dataset.syncing;
    if (current === card && inspector.open) showInspectorPreview(card.dataset);
  }

  grid.addEventListener('error', function (e) {
    var frame = e.target.closest('[data-media-preview]');
    if (!frame || !e.target.matches('img, video')) return;
    var fallback = document.createElement('span');
    fallback.className = 'flex h-full items-center justify-center px-2 text-center text-xs text-neutral-600';
    fallback.textContent = msg('preview-unavailable');
    frame.replaceChildren(fallback);
  }, true);

  function setSyncStatus(syncing) {
    syncStatus.hidden = !syncing;
    document.getElementById('media-empty-pending').hidden = !syncing;
    document.getElementById('media-empty-message').hidden = syncing;
  }

  // 残すカード card を、読み直した一覧のカード fresh の値（説明・タグ・使用数などの data-* と、タグ・代替テキストの警告・
  // 使用数の表示）にそろえる。プレビューは取得中かどうかが変わったときだけ差し替え、表示中の画像は読み直さない。
  // 選択のチェックと詳細ダイアログで編集中の項目は保つ。
  function refreshCard(card, fresh) {
    var wasSyncing = card.dataset.syncing === 'true';
    var nowSyncing = fresh.dataset.syncing === 'true';
    Array.from(card.attributes).forEach(function (a) {
      if (a.name.indexOf('data-') === 0 && !fresh.hasAttribute(a.name)) card.removeAttribute(a.name);
    });
    Array.from(fresh.attributes).forEach(function (a) {
      if (a.name.indexOf('data-') === 0) card.setAttribute(a.name, a.value);
    });
    Array.from(card.children).forEach(function (el) {
      if (wasSyncing !== nowSyncing || !el.hasAttribute('data-media-preview')) el.remove();
    });
    Array.from(fresh.children).forEach(function (el) {
      if (el.hasAttribute('data-media-preview') && wasSyncing === nowSyncing) return;
      card.appendChild(el);
    });
    var thumb = card.querySelector('[data-media-preview] img');
    if (thumb) thumb.alt = card.dataset.alt;
    if (current === card) showLocked(card.dataset);
    if (wasSyncing !== nowSyncing && current === card && inspector && inspector.open) showInspectorPreview(card.dataset);
  }

  // 新しい画像で一覧の内容が変わったときは、権限・使用数・ページ送りを含むサーバーの表示を使う。一覧に残る画像は、選択と
  // 詳細ダイアログを保つため同じ要素のまま、表示をサーバーの値にそろえる（refreshCard）。
  function refreshResults(url, cards) {
    return fetch(url, { cache: 'no-store', credentials: 'same-origin' }).then(function (res) {
      if (!res.ok) throw new Error('media');
      return res.text();
    }).then(function (html) {
      var parsed = document.createElement('template');
      parsed.innerHTML = html;
      var fresh = parsed.content.querySelector('#media-results');
      if (!fresh) throw new Error('media');
      var rows = Array.from(fresh.querySelector('#media-grid').children).map(function (row) {
        var freshCard = row.querySelector('.media-card');
        var card = cards.get(freshCard.dataset.mediaId);
        if (!card) return row;
        refreshCard(card, freshCard);
        return card.parentElement;
      });
      var retained = new Set(rows);
      var focus = document.activeElement;
      Array.from(grid.children).forEach(function (row) {
        if (!retained.has(row)) row.remove();
      });
      rows.forEach(function (row, index) {
        var at = grid.children[index];
        if (row !== at) grid.insertBefore(row, at || null);
      });
      if (grid.contains(focus) && document.activeElement !== focus) focus.focus({ preventScroll: true });
      ['media-count', 'media-empty', 'media-pagination'].forEach(function (id) {
        document.getElementById(id).replaceWith(fresh.querySelector('#' + id));
      });
      var filters = document.getElementById('media-tag-filters');
      var freshFilters = parsed.content.querySelector('#media-tag-filters');
      var tags = filters.querySelector('details');
      var freshTags = freshFilters.querySelector('details');
      if (tags && freshTags) freshTags.open = tags.open;
      filters.replaceWith(freshFilters);
      results.dataset.total = fresh.dataset.total;
      knownTagsPromise = null;
      refreshBulkBar();
      return !fresh.querySelector('#media-sync-status').hidden;
    });
  }

  if (!syncStatus.hidden) {
    var params = new URLSearchParams();
    var pageParams = new URLSearchParams(window.location.search);
    ['q', 'tag', 'untagged', 'sort', 'page'].forEach(function (key) {
      if (pageParams.has(key)) params.set(key, pageParams.get(key));
    });
    var query = '?' + params.toString();
    var attempts = 0;
    function pollMedia() {
      fetch('/admin/api/media' + query, {
        headers: { 'Accept': 'application/json' },
        cache: 'no-store',
        credentials: 'same-origin'
      }).then(function (res) {
        if (!res.ok) throw new Error('media');
        return res.json();
      }).then(function (json) {
        var cards = new Map(Array.from(grid.querySelectorAll('.media-card'), function (card) {
          return [card.dataset.mediaId, card];
        }));
        var cardIDs = Array.from(cards.keys());
        json.items.forEach(function (item) {
          var card = cards.get(item.id);
          if (card && card.dataset.syncing === 'true' && item.syncing !== true) showReadyThumbnail(card, item);
        });
        var syncing = json.syncing === true || json.items.some(function (item) { return item.syncing === true; });
        if (syncing) return true;
        if (results.dataset.total !== String(json.total) ||
            cardIDs.length !== json.items.length ||
            json.items.some(function (item, i) { return item.id !== cardIDs[i]; })) {
          return refreshResults('/admin/media' + query, cards);
        }
        return false;
      }).catch(function () { return true; }).then(function (syncing) {
        attempts++;
        setSyncStatus(syncing && attempts < 80);
        if (syncing && attempts < 80) setTimeout(pollMedia, 1500);
      });
    }
    setTimeout(pollMedia, 1500);
  }

  // --- 一括アップロード ---------------------------------------------------------
  var dropzone = document.getElementById('media-dropzone');
  var dropLabel = document.getElementById('media-dropzone-label');
  var fileInput = document.getElementById('media-upload-input');
  if (!dropzone || !fileInput) return;
  var defaultLabel = dropLabel.textContent;
  var uploadQueue = Promise.resolve();
  var pendingFiles = 0;
  var uploaded = 0;
  var failed = 0;

  // uploadNotice は、選んだファイルを送る前に、ファイルの欄の data-* に出した条件（mediaUploadPolicy）で確かめる
  // （editor.js の uploadNotice と同じ規則）。MOV・M4V・MKV・AVI は、このパソコンで変換できなければ送らずに MP4 への変換を
  // 案内する（refuse）。公開先の Cloudflare に置けない大きさの動画は、知らせたうえで送る（warn）。MOV などの変換した後の
  // 大きさは、アップロードの結果（応答の warning）で知らせる。
  function uploadNotice(file, isVideo) {
    if (!isVideo) return null;
    if (/\.(mov|m4v|mkv|avi)$/i.test(file.name || '')) {
      var needsMP4 = fileInput.getAttribute('data-needs-mp4');
      return needsMP4 ? { refuse: needsMP4 } : null;
    }
    var max = Number(fileInput.getAttribute('data-cloudflare-max-bytes')) || 0;
    return max > 0 && file.size > max ? { warn: fileInput.getAttribute('data-cloudflare-warning') } : null;
  }

  // 注意（warn）は、すべて送り終えて一覧を読み直した後にも出し直す（読み直すと消えるため）。
  var warningsKey = 'sorus-media-upload-warnings';
  var warnings = [];
  try {
    var savedWarnings = JSON.parse(window.sessionStorage.getItem(warningsKey) || '[]');
    window.sessionStorage.removeItem(warningsKey);
    savedWarnings.forEach(function (text) { window.cmsToast(text, 'warn'); });
  } catch (e) { /* 保存できない環境では、読み直す前に出した注意だけになる */ }
  function warn(text) {
    warnings.push(text);
    window.cmsToast(text, 'warn');
  }

  function uploadOne(file, isVideo) {
    var data = new FormData();
    data.append('file', file, file.name || (isVideo ? 'video.mp4' : 'image.png'));
    return fetch('/admin/media/upload', {
      method: 'POST',
      headers: { 'X-CSRF-Token': csrf, 'Accept': 'application/json' },
      body: data,
      credentials: 'same-origin'
    }).then(function (res) {
      return res.json().catch(function () { return {}; }).then(function (json) {
        if (!res.ok) throw new Error((file.name ? file.name + ': ' : '') + (json.message || msg('upload-error')));
        return json;
      });
    });
  }

  // 動画の変換でサーバーを詰まらせないよう、追加で受け付けたファイルも順番に処理する。
  function uploadAll(files) {
    var list = [];
    var invalid = 0;
    Array.prototype.forEach.call(files, function (file) {
      var isVideo = /^video\/(mp4|webm|quicktime|x-m4v|x-matroska|x-msvideo|avi)$/i.test(file.type) ||
        /\.(mov|m4v|mkv|avi|mp4|webm)$/i.test(file.name);
      var isImage = /^image\/(jpeg|png|webp)$/i.test(file.type) || /\.(jpe?g|png|webp)$/i.test(file.name);
      var label = file.name ? file.name + ': ' : '';
      var notice = (isVideo || isImage) ? uploadNotice(file, isVideo) : null;
      if (notice && notice.refuse) {
        invalid++;
        window.cmsToast(label + notice.refuse, 'error');
      } else if (isVideo || isImage) {
        list.push({ file: file, isVideo: isVideo, label: label, notice: notice });
      } else {
        invalid++;
        window.cmsToast((file.name ? file.name + ': ' : '') + msg('upload-type'), 'error');
      }
    });
    if (pendingFiles + list.length === 0) return;
    failed += invalid;
    pendingFiles += list.length;
    list.forEach(function (entry) {
      uploadQueue = uploadQueue.then(function () {
        dropLabel.textContent = entry.isVideo ? msg('video-processing') : msg('uploading', pendingFiles);
        var preliminary = entry.notice && window.cmsToast(entry.label + entry.notice.warn, 'warn');
        return uploadOne(entry.file, entry.isVideo).then(function (json) {
          uploaded++;
          if (json.warning) warn(entry.label + json.warning);
        }, function (err) {
          failed++;
          window.cmsToast(err.message, 'error');
        }).finally(function () {
          if (preliminary) preliminary.sorusDismiss();
          pendingFiles--;
          if (pendingFiles > 0) return;
          dropLabel.textContent = defaultLabel;
          if (failed === 0) {
            if (warnings.length > 0) {
              try { window.sessionStorage.setItem(warningsKey, JSON.stringify(warnings)); } catch (e) { /* 注意なしで読み直す */ }
            }
            window.location.href = '/admin/media?flash=media_uploaded';
          } else if (uploaded > 0) {
            window.cmsToast(msg('upload-partial', uploaded), 'success');
          }
          uploaded = 0;
          failed = 0;
          warnings = [];
        });
      });
    });
  }

  dropzone.addEventListener('dragover', function (e) {
    if (e.dataTransfer && Array.prototype.indexOf.call(e.dataTransfer.types, 'Files') >= 0) {
      e.preventDefault();
      dropzone.classList.add('is-dragover');
    }
  });
  dropzone.addEventListener('dragleave', function () { dropzone.classList.remove('is-dragover'); });
  dropzone.addEventListener('drop', function (e) {
    dropzone.classList.remove('is-dragover');
    if (e.dataTransfer && e.dataTransfer.files.length > 0) {
      e.preventDefault();
      uploadAll(e.dataTransfer.files);
    }
  });
  fileInput.addEventListener('change', function () {
    uploadAll(fileInput.files);
    fileInput.value = '';
  });
})();

// 画像の詳細ダイアログの「使用中の記事」: カードを開いたとき、その画像を使っている記事の一覧を読み込む。
(function () {
  var container = document.getElementById('media-inspector-articles-container');
  var list = document.getElementById('media-inspector-articles');
  if (!container || !list) return;

  function label(name) { return container.getAttribute('data-label-' + name) || ''; }

  // 公開ページへのリンクが無ければ、開ける記事だけ保存済みの内容をプレビューする。
  function articleRow(a) {
    var li = document.createElement('li');
    li.className = 'flex items-baseline justify-between gap-2 py-1.5';
    li.setAttribute('data-article-id', a.id);
    var id = encodeURIComponent(a.id);
    var text = a.title || a.slug || a.id;
    var title;
    if (a.published && a.public_url) {
      title = document.createElement('a');
      title.href = a.public_url;
      title.target = '_blank';
      title.rel = 'noopener noreferrer';
    } else if (a.can_open) {
      title = document.createElement('button');
      title.type = 'button';
      title.setAttribute('data-design-preview', a.id);
      if (a.published) title.title = label('preview');
    }
    if (title) {
      title.className = 'media-used-title min-w-0 break-all text-left font-medium text-zinc-800 underline hover:text-zinc-600';
      title.textContent = text;
      var sr = document.createElement('span');
      sr.className = 'sr-only';
      sr.textContent = label('new-tab');
      title.appendChild(sr);
    } else {
      title = document.createElement('span');
      title.className = 'media-used-title min-w-0 break-all font-medium text-zinc-800';
      title.textContent = text;
    }
    var left = document.createElement('span');
    left.className = 'min-w-0';
    left.appendChild(title);
    // どこで使っているか（アイキャッチ・本文）と、未公開かを小さなバッジで添える。
    function addBadge(name, kind) {
      var badge = document.createElement('span');
      badge.className = 'ml-1.5 whitespace-nowrap rounded bg-neutral-100 px-1.5 py-0.5 text-[10px] text-neutral-600';
      badge.setAttribute('data-usage', kind);
      badge.textContent = label(name);
      left.appendChild(badge);
    }
    if (a.as_featured) addBadge('featured', 'featured');
    if (a.in_body) addBadge('body', 'body');
    if (!a.published) addBadge('draft', 'draft');
    li.appendChild(left);
    if (a.can_open) {
      var edit = document.createElement('a');
      edit.href = '/admin/articles/' + id + '/edit';
      edit.className = 'media-used-edit shrink-0 text-[11px] text-neutral-500 underline hover:text-neutral-800';
      edit.textContent = label('edit');
      li.appendChild(edit);
    }
    return li;
  }

  function loadArticles(mediaId) {
    container.hidden = true;
    list.textContent = '';
    if (!mediaId) return;

    fetch('/admin/api/media/' + encodeURIComponent(mediaId) + '/articles', {
      headers: { 'Accept': 'application/json' },
      credentials: 'same-origin'
    }).then(function(res) {
      if (!res.ok) throw new Error('HTTP ' + res.status);
      return res.json();
    }).then(function(data) {
      list.textContent = '';
      if (data && data.articles && data.articles.length > 0) {
        data.articles.forEach(function(a) {
          list.appendChild(articleRow(a));
        });
        container.hidden = false;
      } else {
        container.hidden = true;
      }
    }).catch(function() {
      container.hidden = true;
    });
  }

  document.getElementById('media-grid').addEventListener('click', function (e) {
    var card = e.target.closest('.media-card');
    if (!card) return;
    var usage = parseInt(card.dataset.usage, 10) || 0;
    if (usage > 0 && card.dataset.mediaId) {
      loadArticles(card.dataset.mediaId);
    } else {
      container.hidden = true;
      list.textContent = '';
    }
  });
})();
