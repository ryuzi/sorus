// 管理画面共通のスクリプト: トースト通知、確認・入力のモーダル（sorusConfirm・sorusPrompt、data-confirm 付きフォーム）、
// data-copy-target 付きボタンのクリップボードへのコピー。
(function () {
  'use strict';
  // sorusT は管理画面の文言を、layout.html が埋め込む辞書（window.SORUS_I18N、partials/js_i18n.html）から引く。
  // 文言の %s は、引数で前から順に置き換える。辞書に無いキーはキー名をそのまま返す。
  window.sorusT = function (key) {
    var dict = window.SORUS_I18N || {};
    var text = Object.prototype.hasOwnProperty.call(dict, key) ? String(dict[key]) : key;
    var args = Array.prototype.slice.call(arguments, 1);
    return text.replace(/%s/g, function () { return args.length ? String(args.shift()) : ''; });
  };
  var T = window.sorusT;

  // モーダル（showModal した <dialog>）の外は幕の下になり、押せず読み上げもされない（inert）。placeToasts は通知の入れ物を、
  // いちばん手前（後から開いたもの）のモーダルの中へ移し、モーダルが無ければ元の場所へ戻す。開くのと閉じるのは open 属性の
  // 変化で分かる。その知らせは後から届くため、通知を足す直前にも呼ぶ（閉じた直後のモーダルの中に足すと、読み上げられない）。
  var toastBox = document.getElementById('toast-container');
  var toastHome = toastBox && toastBox.parentNode;
  var openModals = []; // 開いた順
  function placeToasts() {
    openModals = openModals.filter(function (d) { return d.matches(':modal'); });
    Array.prototype.forEach.call(document.querySelectorAll('dialog:modal'), function (d) {
      if (openModals.indexOf(d) < 0) openModals.push(d);
    });
    var host = openModals[openModals.length - 1] || toastHome;
    if (toastBox.parentNode !== host) host.appendChild(toastBox);
  }
  if (toastBox) new MutationObserver(placeToasts).observe(document.documentElement, { subtree: true, attributes: true, attributeFilter: ['open'] });

  // cmsToast は画面右下にトースト通知を表示する。kind は 'success'、'warn'、'error'、'reflect-error' のいずれか。
  // 'reflect-error' は公開サーバー・公開先への反映の失敗で、見た目は 'error' と同じ。押し直すときに cmsClearReflectErrors で消す
  // （成功した後に、前の失敗の通知が残らないようにする）。
  // 注意・エラーと、操作（action）付き・opts.sticky のトーストは、自動では消えず「閉じる」ボタンを付ける。
  // それ以外は3秒で消えるが、マウスを載せている間やフォーカスがある間は消えない。
  // 戻り値のトースト要素の sorusDismiss() で、通知の側から消せる（反映の進み具合の通知を終えるときに使う）。
  window.cmsToast = function (message, kind, action, opts) {
    if (!toastBox || !message) return null;
    var reflectError = kind === 'reflect-error';
    if (reflectError) kind = 'error';
    var sticky = !!(opts && opts.sticky) || kind === 'error' || kind === 'warn' || !!(action && action.label);
    var color = 'bg-emerald-600';
    if (kind === 'error') color = 'bg-rose-600';
    if (kind === 'warn') color = 'toast-warn';
    var el = document.createElement('div');
    el.className = 'toast is-hidden pointer-events-auto flex items-center gap-1 rounded-lg px-4 py-3 text-sm font-medium text-white shadow-lg ' +
      color;
    el.setAttribute('role', kind === 'error' ? 'alert' : 'status');
    if (reflectError) el.setAttribute('data-reflect-error', '');
    var text = document.createElement('span');
    text.textContent = message;
    el.appendChild(text);
    var timer = null;
    var gone = false;
    function dismiss() {
      if (gone) return;
      gone = true;
      clearTimeout(timer);
      el.classList.add('is-hidden');
      setTimeout(function () { el.remove(); }, 400);
    }
    el.sorusDismiss = dismiss;
    if (action && action.label) {
      var control;
      if (action.href) {
        control = document.createElement('a');
        control.href = action.href;
        if (action.newTab !== false) {
          control.target = '_blank';
          control.rel = 'noopener noreferrer';
        }
      } else {
        control = document.createElement('button');
        control.type = 'button';
        control.addEventListener('click', function () {
          dismiss();
          if (action.onClick) action.onClick();
        });
      }
      control.className = 'ml-3 inline-block rounded-md bg-white/15 px-2.5 py-1 font-semibold underline';
      control.textContent = action.label;
      el.appendChild(control);
    }
    if (sticky) {
      var close = document.createElement('button');
      close.type = 'button';
      close.className = 'ml-2 rounded-md px-2 py-1 font-semibold leading-none hover:bg-white/15';
      close.setAttribute('aria-label', T('js_close'));
      close.textContent = '\u00d7';
      close.addEventListener('click', dismiss);
      el.appendChild(close);
    }
    placeToasts();
    toastBox.appendChild(el);
    requestAnimationFrame(function () { el.classList.remove('is-hidden'); });
    if (!sticky) {
      var arm = function () { clearTimeout(timer); timer = setTimeout(dismiss, 3000); };
      el.addEventListener('mouseenter', function () { clearTimeout(timer); });
      el.addEventListener('mouseleave', arm);
      el.addEventListener('focusin', function () { clearTimeout(timer); });
      el.addEventListener('focusout', arm);
      arm();
    }
    return el;
  };

  window.cmsClearReflectErrors = function () {
    document.querySelectorAll('#toast-container [data-reflect-error]').forEach(function (el) { el.sorusDismiss(); });
  };

  function csrfToken() {
    var meta = document.querySelector('meta[name="csrf-token"]');
    return meta ? meta.content : '';
  }

  // 保存画面から始めた公開反映を見届け、成功時は公開サイトへのリンクを出す。
  // 小さなサイトの反映は1秒の確認間隔より早く終わることがあるため、「反映中」を見たかではなく、
  // 最後に終わった反映の終了日時が見始めたときから変わったかで完了を判断する。
  // progress は「反映中」を伝えているトースト。結果を出すとき（失敗を含む）に閉じる。
  function watchPublish(start, progress) {
    var baseline = null;
    var startedAt = Date.now();
    function finishedAt(status) { return (status.last && status.last.finished_at) || ''; }
    function settle() { if (progress && progress.sorusDismiss) progress.sorusDismiss(); }
    function getStatus() {
      return fetch('/admin/publish/status', { credentials: 'same-origin', headers: { Accept: 'application/json' } })
        .then(function (r) { if (!r.ok) throw new Error('status'); return r.json(); });
    }
    function tick() {
      getStatus()
        .then(function (status) {
          if (baseline === null) baseline = finishedAt(status);
          if (!status.running && finishedAt(status) !== baseline) {
            settle();
            var outcome = status.last || {};
            var action = window.sorus.publishAction(outcome, 'js_open_site');
            window.cmsToast(outcome.message || T('js_reflect_done'), outcome.ok ? 'success' : 'reflect-error', action);
            return;
          }
          if (Date.now() - startedAt > 600000) {
            settle();
            window.cmsToast(T('js_reflect_status_unknown'), 'reflect-error');
            return;
          }
          setTimeout(tick, 1000);
        })
        .catch(function () {
          settle();
          window.cmsToast(T('js_reflect_status_load_failed'), 'reflect-error');
        });
    }
    if (start) {
      window.cmsClearReflectErrors();
      // 反映を始める前の終了日時を基準にしてから始める。始めたことは「反映中…」で伝え、結果を出すときに閉じる。
      if (!progress) progress = window.cmsToast(T('js_pub_running'), 'success', null, { sticky: true });
      getStatus().then(function (status) {
        baseline = finishedAt(status);
        return fetch('/admin/publish/run', {
          method: 'POST', credentials: 'same-origin',
          headers: { Accept: 'application/json', 'X-CSRF-Token': csrfToken() }
        });
      }).then(function (r) {
        return r.json().then(function (body) {
          if (!r.ok) throw new Error(body.message || T('js_reflect_start_failed'));
          setTimeout(tick, 1000);
        });
      }).catch(function (err) { settle(); window.cmsToast(err.message || T('js_reflect_start_failed'), 'reflect-error'); });
    } else {
      // 保存後の反映は debounce（10秒）の後に始まるため、最初の確認で基準を取る。
      tick();
    }
  }

  // cmsCSRFToken はレイアウトのメタタグから CSRF トークンを返す。
  window.cmsCSRFToken = function () {
    var meta = document.querySelector('meta[name="csrf-token"]');
    return meta ? meta.content : '';
  };

  // cmsCopy は text をクリップボードにコピーし、結果をトーストで知らせる。
  // navigator.clipboard が使えない環境（HTTP 配信など）では選択範囲のコピーで代替する。
  window.cmsCopy = function (text, label) {
    function done() { window.cmsToast(T('js_copied', label || T('js_copy_default_label')), 'success'); }
    function fallback() {
      var ta = document.createElement('textarea');
      ta.value = text;
      ta.setAttribute('readonly', '');
      ta.style.position = 'fixed';
      ta.style.opacity = '0';
      // モーダル（dialog）の中からでもコピーできるよう、開いている dialog の中に置く。
      (document.querySelector('dialog[open]') || document.body).appendChild(ta);
      ta.select();
      var ok = false;
      try { ok = document.execCommand('copy'); } catch (e) { ok = false; }
      ta.remove();
      if (ok) done();
      else window.cmsToast(T('js_copy_failed'), 'error');
    }
    if (navigator.clipboard && window.isSecureContext) {
      navigator.clipboard.writeText(text).then(done, fallback);
    } else {
      fallback();
    }
  };

  document.addEventListener('click', function (e) {
    var btn = e.target.closest && e.target.closest('[data-copy-target]');
    if (!btn) return;
    var target = document.querySelector(btn.getAttribute('data-copy-target'));
    if (target) window.cmsCopy('value' in target ? target.value : target.textContent);
  });

  // --- 確認・入力のモーダル -----------------------------------------------------
  // 管理画面ではブラウザ標準の確認・入力ダイアログを使わず、layout.html の #confirm-modal（ai-modal）で確かめる。
  // window.sorusConfirm({title, message, okLabel, danger}) は Promise<boolean> を返す（Esc・キャンセルは false）。
  // window.sorusPrompt({title, message, label, value, placeholder, okLabel, danger, suggestions, suggestionsLabel}) は
  // 入力欄付きで開き、Promise<string|null> を返す（キャンセルは null。入力欄が空のうちは実行できない）。
  // suggestions（文字列の配列）は、押すと入力欄にカンマ区切りで足す（もう一度押すと外す）候補のボタンにする。
  // 開いている間に次を開くと、前のものはキャンセルとして終わる。モーダルが無い画面では実行しない（false / null）。
  var modalPending = null;
  var modalPrompt = false;
  function modalPart(name) { return document.getElementById('confirm-modal-' + name); }
  function splitList(value) {
    return String(value || '').split(/[,，、]/).map(function (v) { return v.trim(); }).filter(Boolean);
  }
  function syncPromptState() {
    var input = modalPart('input');
    var ok = modalPart('ok');
    if (!input || !ok) return;
    ok.disabled = modalPrompt && !input.value.trim();
    var chosen = splitList(input.value);
    var box = modalPart('suggestions');
    if (!box) return;
    Array.prototype.forEach.call(box.querySelectorAll('button[data-value]'), function (b) {
      b.setAttribute('aria-pressed', chosen.indexOf(b.getAttribute('data-value')) >= 0 ? 'true' : 'false');
    });
  }
  function renderSuggestions(list, label) {
    var box = modalPart('suggestions');
    var heading = modalPart('suggestions-label');
    if (!box) return;
    box.textContent = '';
    var values = [];
    (list || []).forEach(function (v) {
      v = String(v || '').trim();
      if (v && values.indexOf(v) < 0) values.push(v);
    });
    values.forEach(function (v) {
      var b = document.createElement('button');
      b.type = 'button';
      b.setAttribute('data-value', v);
      b.className = 'confirm-modal-chip';
      b.textContent = v;
      box.appendChild(b);
    });
    box.hidden = values.length === 0;
    if (heading) {
      heading.textContent = label || heading.getAttribute('data-default') || '';
      heading.hidden = values.length === 0;
    }
  }
  function openModal(opts, withInput) {
    opts = opts || {};
    var dlg = document.getElementById('confirm-modal');
    if (!dlg || typeof dlg.showModal !== 'function') return Promise.resolve(withInput ? null : false);
    if (modalPending) { var prev = modalPending; modalPending = null; prev(false); }
    var okBtn = modalPart('ok');
    var input = modalPart('input');
    var field = modalPart('field');
    var message = modalPart('message');
    modalPart('title').textContent = opts.title || dlg.getAttribute('data-default-title') || '';
    message.textContent = opts.message || '';
    message.hidden = !opts.message;
    okBtn.textContent = opts.okLabel || dlg.getAttribute('data-default-ok') || 'OK';
    okBtn.className = 'btn btn-md ' + (opts.danger ? 'btn-danger' : 'btn-primary');
    modalPrompt = !!withInput;
    if (field) field.hidden = !withInput;
    if (withInput) {
      modalPart('input-label').textContent = opts.label || '';
      input.value = opts.value || '';
      input.placeholder = opts.placeholder || '';
      renderSuggestions(opts.suggestions, opts.suggestionsLabel);
    }
    syncPromptState();
    dlg.returnValue = '';
    return new Promise(function (resolve) {
      modalPending = function (ok) {
        if (!withInput) { resolve(ok); return; }
        resolve(ok && input.value.trim() ? input.value : null);
      };
      if (!dlg.open) dlg.showModal();
      (withInput ? input : modalPart('cancel')).focus();
    });
  }
  window.sorusConfirm = function (opts) { return openModal(opts, false); };
  window.sorusPrompt = function (opts) { return openModal(opts, true); };
  (function () {
    var dlg = document.getElementById('confirm-modal');
    if (!dlg) return;
    dlg.addEventListener('close', function () {
      var done = modalPending;
      modalPending = null;
      if (done) done(dlg.returnValue === 'ok');
    });
    var input = modalPart('input');
    if (input) {
      input.addEventListener('input', syncPromptState);
      // フォームの Enter は先頭の「キャンセル」を押したことになるため、入力欄の Enter は「実行」にする（日本語の変換中は除く）。
      input.addEventListener('keydown', function (e) {
        if (e.key !== 'Enter' || e.isComposing || e.keyCode === 229) return;
        e.preventDefault();
        if (input.value.trim()) dlg.close('ok');
      });
    }
    var box = modalPart('suggestions');
    if (box && input) box.addEventListener('click', function (e) {
      var b = e.target.closest && e.target.closest('button[data-value]');
      if (!b) return;
      var v = b.getAttribute('data-value');
      var values = splitList(input.value);
      var at = values.indexOf(v);
      if (at >= 0) values.splice(at, 1); else values.push(v);
      input.value = values.join(', ');
      syncPromptState();
      input.focus();
    });
  })();

  // sorusResubmit は、確かめ終えたフォームを押したボタン（submitter）のまま送り直す。送り直す間だけ data-confirm の確認を
  // 飛ばし、ほかの submit の処理（fetch で送るものなど）にはふつうに渡す。画面ごとに別の確認を挟むときも、
  // 確かめたあとにこれで送り直す。
  window.sorusResubmit = function (form, submitter) {
    if (!form) return;
    form.sorusConfirmed = true;
    try {
      if (typeof form.requestSubmit === 'function') {
        if (submitter && submitter.form === form) form.requestSubmit(submitter);
        else form.requestSubmit();
      } else if (form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))) {
        if (submitter && submitter.name && submitter.form === form) {
          var extra = document.createElement('input');
          extra.type = 'hidden';
          extra.name = submitter.name;
          extra.value = submitter.value;
          form.appendChild(extra);
        }
        form.submit();
      }
    } finally {
      form.sorusConfirmed = false;
    }
  };

  // 確認は、確かめる要素に付けた data-confirm="<確認の文>" ひとつで決める（data-confirm-title・data-confirm-ok で見出しと
  // 実行のボタンの文を変え、data-confirm-danger で実行のボタンを赤にする）。文を画面の状態で組み立てる・一部の状態でだけ
  // 確かめるときは、画面のスクリプトが data-confirm-template（{n} などを埋める前の文）から作った文を data-confirm に入れる。
  //
  // sorusConfirmFor は要素 el の data-confirm で確かめ、確かめ終えたら（文が無ければすぐに）true で解決する。フォームの送信
  // （下の submit の処理）も、画面のスクリプトがボタンの操作で確かめるときも、これを使う。danger が true なら実行のボタンを赤にする。
  window.sorusConfirmFor = function (el, danger) {
    var msg = el && el.getAttribute && el.getAttribute('data-confirm');
    if (!msg) return Promise.resolve(true);
    return window.sorusConfirm({
      title: el.getAttribute('data-confirm-title'),
      message: msg,
      okLabel: el.getAttribute('data-confirm-ok'),
      danger: !!danger || el.hasAttribute('data-confirm-danger')
    });
  };

  // chosenOptionToConfirm は、フォームの <select> で選び直した <option> のうち data-confirm を持つものを返す（無ければ null）。
  // その項目に変えるときだけ確かめる（ユーザーの権限を管理者にする・管理者から外すときなど）。
  function chosenOptionToConfirm(form) {
    var selects = form.querySelectorAll ? form.querySelectorAll('select') : [];
    for (var i = 0; i < selects.length; i++) {
      var sel = selects[i];
      var chosen = sel.options[sel.selectedIndex];
      var initial = null;
      for (var j = 0; j < sel.options.length; j++) if (sel.options[j].defaultSelected) initial = sel.options[j];
      if (chosen && initial && chosen !== initial && chosen.getAttribute('data-confirm')) return chosen;
    }
    return null;
  }

  // data-confirm を付けたフォーム（または送信のボタン。そのボタンで送るときだけ確かめる。選び直した <option> も）は、送る前に
  // 確認のモーダルで確かめる。押したボタンが赤（btn-danger）なら実行のボタンも赤にする。確かめるまでは送信を止め、ほかの
  // submit の処理にも渡さない（キャンセルなら何もしない）。
  document.addEventListener('submit', function (e) {
    var form = e.target;
    if (!form || !form.getAttribute || form.sorusConfirmed) return;
    var submitter = e.submitter || null;
    var source = submitter && submitter.hasAttribute && submitter.hasAttribute('data-confirm') ? submitter : form;
    if (!source.getAttribute('data-confirm')) source = chosenOptionToConfirm(form);
    if (!source) return;
    e.preventDefault();
    e.stopImmediatePropagation();
    window.sorusConfirmFor(source, !!(submitter && submitter.classList && submitter.classList.contains('btn-danger'))).then(function (ok) {
      if (ok) window.sorusResubmit(form, submitter);
    });
  }, true);

  // デスクトップモード（body の data-open-external）では、管理画面はアプリ風の独立したウィンドウで開くため、外部リンクと
  // 新しいタブで開くリンクは、そのウィンドウのブラウザのタブではなく OS の既定のブラウザで開く（サーバーに頼む）。
  // 修飾キー付き・中クリック、ダウンロード、ページ内リンク、javascript: はブラウザに任せる。同じオリジンの /admin の
  // ページはログインの Cookie が要るため、既定のブラウザには渡さない。頼めなかったときだけ新しいタブで開く。
  // 左上のサイトの切り替え（data-no-external-intercept）と、同じ PC の別のポートで動くほかのサイトの管理画面（ホスト名が
  // 同じで /admin 配下）も、既定のブラウザ（Chrome など）に逃がさず、このアプリのウィンドウの中で開く。既定のブラウザで
  // 開くと、そこでもログインが要るうえ、そのブラウザが開いている画面の接続を保ち続けて sorus が終わらなくなる。
  function externalLink(e) {
    var endpoint = document.body && document.body.dataset.openExternal;
    if (!endpoint || e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return null;
    var a = e.target.closest && e.target.closest('a[href]');
    if (!a || a.hasAttribute('download') || a.hasAttribute('data-no-external-intercept')) return null;
    var href = a.getAttribute('href') || '';
    if (href.charAt(0) === '#' || /^\s*javascript:/i.test(href)) return null;
    if (!/^https?:$/.test(a.protocol)) return null;
    var sameOrigin = a.origin === window.location.origin;
    if (sameOrigin && a.target !== '_blank') return null;
    // 同じオリジン、または同じホスト名で別のポート（同じ PC のほかのサイト）の /admin のページ。
    if (a.hostname === window.location.hostname && /^\/admin(\/|$)/.test(a.pathname)) return null;
    return { endpoint: endpoint, a: a };
  }

  // 「公開デザインで確認 ↗」（[data-design-preview]。docs/specs/live-theme-preview.md §3.7）: いま入力している内容を、保存せずに
  // 適用中の公開テーマで別タブ（デスクトップ版は OS の既定のブラウザ）に開く。値は data-design-preview の記事 ID（新規は空）。
  // 記事フォーム（#article-form）の中のボタンは、その現在の値を記事フォームの外の #design-preview-form に写して送る。
  // 記事フォームそのものは送らない（保存用の submit の処理＝編集ロック・保存していない入力・ボタンの無効化を動かさない）。
  // 記事フォームの外（メディア画面）は記事 ID だけを送り、保存済みの内容を開く。
  var DESIGN_PREVIEW_FIELDS = ['title', 'slug', 'kind', 'category_id', 'parent_id', 'sort_order', 'excerpt', 'featured_image_url',
    'content_markdown', 'doi', 'journal_name', 'conference_name', 'co_authors', 'lang', 'translation_group_id', 'source_article_id'];

  function designPreviewForm() {
    var form = document.getElementById('design-preview-form');
    if (!form) {
      form = document.createElement('form');
      form.id = 'design-preview-form';
      form.method = 'post';
      form.action = '/admin/design-preview';
      form.target = '_blank';
      form.setAttribute('rel', 'noopener');
      form.hidden = true;
      document.body.appendChild(form);
    }
    return form;
  }

  // designPreviewValues は送る値（[名前, 値] の並び）を返す。記事フォームのタイトルが入力されていなければ、ブラウザ標準の
  // 入力チェックを出して null を返す（空のタブを開かない）。
  function designPreviewValues(el) {
    var values = [['article_id', el.getAttribute('data-design-preview') || '']];
    var source = el.closest('form');
    if (!source || source.id !== 'article-form') return values;
    var title = source.elements.namedItem('title');
    if (title && !title.disabled && !title.checkValidity()) {
      title.reportValidity();
      return null;
    }
    var data = new FormData(source);
    DESIGN_PREVIEW_FIELDS.forEach(function (name) {
      data.getAll(name).forEach(function (v) {
        if (typeof v === 'string') values.push([name, v]);
      });
    });
    return values;
  }

  function submitDesignPreview(form, values) {
    Array.prototype.slice.call(form.querySelectorAll('input[data-design-preview-value]')).forEach(function (input) {
      input.remove();
    });
    if (!form.querySelector('input[name="_csrf"]')) {
      var csrf = document.createElement('input');
      csrf.type = 'hidden';
      csrf.name = '_csrf';
      csrf.value = csrfToken();
      form.appendChild(csrf);
    }
    values.forEach(function (kv) {
      var input = document.createElement('input');
      input.type = 'hidden';
      input.name = kv[0];
      input.value = kv[1];
      input.setAttribute('data-design-preview-value', '');
      form.appendChild(input);
    });
    // form.submit() は submit イベントを起こさない。クリックの処理の中なのでポップアップとして止められない。
    form.submit();
  }

  document.addEventListener('click', function (e) {
    if (e.defaultPrevented || e.button !== 0) return;
    var el = e.target.closest && e.target.closest('[data-design-preview]');
    if (!el) return;
    e.preventDefault();
    var values = designPreviewValues(el);
    if (!values) return;
    var form = designPreviewForm();
    if (!document.body.dataset.openExternal) {
      submitDesignPreview(form, values);
      return;
    }
    // デスクトップ版: 管理画面のプレビューはログインの Cookie が要るため、サーバーに既定のブラウザで開かせる（開けたのは
    // 204 のときだけ。ログインが切れているとログイン画面へ送られて 200 になる）。開けなかったときだけこのウィンドウの新しい
    // タブで開く。
    var body = new URLSearchParams();
    values.forEach(function (kv) { body.append(kv[0], kv[1]); });
    fetch('/admin/design-preview/open', {
      method: 'POST', credentials: 'same-origin', body: body,
      headers: { Accept: 'application/json', 'X-CSRF-Token': csrfToken() }
    }).then(function (r) {
      if (r.status !== 204) throw new Error('design-preview-open');
    }).catch(function () {
      submitDesignPreview(form, values);
    });
  });

  // テーマのカードから、閲覧専用のプレビューを OS の既定のブラウザで開く。
  document.addEventListener('click', function (e) {
    if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    var a = e.target.closest && e.target.closest('[data-theme-preview]');
    if (!a || !document.body.dataset.openExternal) return;
    e.preventDefault();
    fetch('/admin/settings/theme/preview/open', {
      method: 'POST', credentials: 'same-origin',
      body: new URLSearchParams({ theme: a.dataset.themePreview }),
      headers: { Accept: 'application/json', 'X-CSRF-Token': csrfToken() }
    }).then(function (r) {
      if (r.status !== 204) throw new Error('theme-preview-open');
    }).catch(function () {
      window.open(a.href, '_blank', 'noopener');
    });
  });

  document.addEventListener('click', function (e) {
    var link = externalLink(e);
    if (!link) return;
    e.preventDefault();
    var href = link.a.href;
    fetch(link.endpoint, {
      method: 'POST', credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json', Accept: 'application/json', 'X-CSRF-Token': csrfToken() },
      body: JSON.stringify({ url: href })
    }).then(function (r) {
      // ログインが切れていると、ログイン画面へ送られて 200 になる。開けたのは 204 のときだけ。
      if (r.status !== 204) throw new Error('open-external');
    }).catch(function () {
      window.open(href, '_blank', 'noopener');
    });
  });

  // --- インラインのイベント属性（onclick= など）の代わりの共通の委譲 --------------------------------
  // CSP のため、テンプレートに onclick= などは書かない。次の data 属性で同じことをする。
  //   data-dialog-open="<dialog の id>"   押すとそのモーダル（<dialog>）を開く。
  //   data-dialog-close                   押すと、そのボタンを含むモーダルを閉じる。
  //   data-auto-submit                    <select> などを変えたら、そのフォームを送る（検索の並び順など、変えるだけで済むもの）。
  //   data-submit-lock                    フォームを送ったら、送信のボタンを押せなくして二重送信を防ぐ。
  //   data-dirty-guard                    フォームを書き換えたままリンク・別のフォームの送信で画面を離れようとしたら、共通の確認モーダルで確かめる（そのフォーム自身の送信では出さない）。
  //   data-history-back / data-reload     「戻る」「再読み込み」のリンク・ボタン（オフライン画面など）。
  document.addEventListener('click', function (e) {
    var t = e.target.closest && e.target.closest('[data-dialog-open],[data-dialog-close],[data-history-back],[data-reload]');
    if (!t) return;
    if (t.hasAttribute('data-dialog-open')) {
      var dlg = document.getElementById(t.getAttribute('data-dialog-open'));
      if (dlg && typeof dlg.showModal === 'function' && !dlg.open) dlg.showModal();
    } else if (t.hasAttribute('data-dialog-close')) {
      var own = t.closest('dialog');
      if (own) own.close();
    } else if (t.hasAttribute('data-history-back')) {
      e.preventDefault();
      history.back();
    } else {
      window.location.reload();
    }
  });

  document.addEventListener('change', function (e) {
    var t = e.target;
    if (!t || !t.hasAttribute || !t.hasAttribute('data-auto-submit') || !t.form) return;
    if (typeof t.form.requestSubmit === 'function') t.form.requestSubmit();
    else t.form.submit();
  });

  // 送信したあとにボタンを無効にすると、そのボタンの値が送られなくなるため、送信の処理が終わってから無効にする。
  // 確認のモーダルで止められた送信（defaultPrevented）では無効にしない。
  document.addEventListener('submit', function (e) {
    var form = e.target;
    if (!form || !form.hasAttribute || !form.hasAttribute('data-submit-lock')) return;
    setTimeout(function () {
      if (e.defaultPrevented) return;
      Array.prototype.forEach.call(form.querySelectorAll('button[type=submit], button:not([type])'), function (b) { b.disabled = true; });
    }, 0);
  });

  // 英語の欄（data-placeholder-from）は、空なら日本語の欄の値を使う。その値を placeholder に出し、日本語の欄の入力に合わせる。
  document.addEventListener('input', function (e) {
    var id = e.target && e.target.id;
    if (!id) return;
    Array.prototype.forEach.call(document.querySelectorAll('[data-placeholder-from="' + id + '"]'), function (el) {
      el.placeholder = e.target.value;
    });
  });

  // 保存していない入力は、data-dirty-guard のフォーム自身に data-sorus-dirty="1" として持つ。DOM にあるフォームだけを
  // 調べるため、画面のスクリプトが差し替えて外したフォームは自然に数えられなくなる。画面のスクリプトが自分で未保存を
  // 決めるフォーム（サイト構成など）は window.sorusSetDirty で知らせる。
  // 画面を離れる確認はブラウザ標準の離脱ダイアログではなく、共通の確認モーダル（sorusConfirm）で出す。
  function setDirty(form, dirty) {
    if (dirty) form.dataset.sorusDirty = '1';
    else delete form.dataset.sorusDirty;
  }
  window.sorusSetDirty = setDirty;
  // confirmLeave は、保存していない入力を捨てて画面を移るかを共通の確認モーダルで確かめる（リンク・別のフォームの送信で共通）。
  function confirmLeave() {
    return window.sorusConfirm({ message: T('js_unsaved_leave_confirm'), okLabel: T('js_unsaved_leave_ok'), danger: false });
  }
  function isDirty() {
    return document.querySelector('form[data-dirty-guard][data-sorus-dirty="1"]') !== null;
  }
  ['input', 'change'].forEach(function (type) {
    document.addEventListener(type, function (e) {
      var form = e.target && e.target.form;
      if (form && form.hasAttribute('data-dirty-guard')) setDirty(form, true);
    });
  });
  // 下の 2 つは window で受ける。document で受ける画面のスクリプト（reflect.js など、あとから読み込むもの）が止めて fetch で
  // 送る送信まで済んでから、止められたか（defaultPrevented）を見るため。
  //
  // 1 画面に data-dirty-guard のフォームが複数あるとき（テーマの画面など）、別のフォームに保存していない入力があるまま
  // 画面を移る送信をしたら、その入力は失われるため、共通の確認モーダルで確かめてから送る。data-confirm の確認は、先に
  // （capture の処理で）済んでいる。続けるなら未保存を外してから sorusResubmit で送り直すため、2 回目はここで止まらない。
  // やめたら、どのフォームの未保存もそのまま残す。別のタブ・ウィンドウへ送るもの、method="dialog" は確かめない。
  window.addEventListener('submit', function (e) {
    var form = e.target;
    if (e.defaultPrevented || !form || !form.getAttribute || !document.getElementById('confirm-modal')) return;
    var submitter = e.submitter || null;
    var target = (submitter && submitter.getAttribute && submitter.getAttribute('formtarget')) || form.getAttribute('target');
    if ((target && target !== '_self') || form.method === 'dialog') return;
    var others = Array.prototype.filter.call(document.querySelectorAll('form[data-dirty-guard][data-sorus-dirty="1"]'), function (f) { return f !== form; });
    if (!others.length) return;
    e.preventDefault();
    confirmLeave().then(function (ok) {
      if (!ok) return;
      others.forEach(function (f) { setDirty(f, false); });
      window.sorusResubmit(form, submitter);
    });
  });
  // 送信・取り消し（reset）では未保存を外す。止められたもの（defaultPrevented）は外さない。確認のモーダルで止めた送信や、
  // 画面のスクリプトが止めて fetch で送る送信は画面に残り、保存できたら画面のスクリプトが外す。
  ['submit', 'reset'].forEach(function (type) {
    window.addEventListener(type, function (e) {
      var form = e.target;
      if (e.defaultPrevented || !form || !form.hasAttribute || !form.hasAttribute('data-dirty-guard')) return;
      setDirty(form, false);
    });
  });
  // 保存していない入力があるまま、リンクで別の画面へ移ろうとしたら、共通の確認モーダルで確かめてから移る。
  // 修飾キー付き・中クリック、ダウンロード、別のタブ・ウィンドウで開くリンク、ページ内リンク、javascript: は確かめない。
  // 外部リンクをデスクトップ版で既定のブラウザに渡す処理（上の externalLink）など、先に処理したクリックにも触れない。
  document.addEventListener('click', function (e) {
    if (e.defaultPrevented || e.button !== 0 || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
    if (!isDirty() || !document.getElementById('confirm-modal')) return;
    var a = e.target.closest && e.target.closest('a[href]');
    if (!a || a.hasAttribute('download') || (a.target && a.target !== '_self')) return;
    var href = (a.getAttribute('href') || '').trim();
    if (!href || href.charAt(0) === '#' || /^javascript:/i.test(href)) return;
    if (a.hash && a.origin === window.location.origin && a.pathname === window.location.pathname && a.search === window.location.search) return;
    e.preventDefault();
    confirmLeave().then(function (ok) {
      if (ok) window.location.assign(a.href);
    });
  });

  // 統一ヘルプポップオーバー（.help-tip）。「?」ボタンのクリックで説明の吹き出しを開閉する。
  // 同時に開くのは1つだけ。Esc・外側のクリックで閉じ、吹き出しは画面の端からはみ出さない位置に置く。
  var openTip = null;
  var tipSeq = 0;
  var TIP_MARGIN = 8;

  function tipParts(tip) {
    return { btn: tip.querySelector('.help-tip-btn'), pop: tip.querySelector('.help-tip-pop') };
  }

  // placeTip は吹き出しをボタンの下（下に入らなければ上）に置き、左右は画面内に収める。
  function placeTip(tip) {
    var p = tipParts(tip);
    if (!p.btn || !p.pop) return;
    var vw = document.documentElement.clientWidth || window.innerWidth;
    var vh = window.innerHeight;
    var r = p.btn.getBoundingClientRect();
    p.pop.style.maxWidth = Math.max(160, Math.min(352, vw - TIP_MARGIN * 2)) + 'px';
    var w = p.pop.offsetWidth;
    var h = p.pop.offsetHeight;
    var left = Math.min(Math.max(TIP_MARGIN, r.left), vw - w - TIP_MARGIN);
    var top = r.bottom + 6;
    if (top + h > vh - TIP_MARGIN && r.top - 6 - h >= TIP_MARGIN) top = r.top - 6 - h;
    p.pop.style.left = Math.max(TIP_MARGIN, left) + 'px';
    p.pop.style.top = Math.max(TIP_MARGIN, top) + 'px';
  }

  function closeTip(returnFocus) {
    if (!openTip) return;
    var p = tipParts(openTip);
    if (p.pop) p.pop.hidden = true;
    if (p.btn) {
      p.btn.setAttribute('aria-expanded', 'false');
      if (returnFocus) p.btn.focus();
    }
    openTip = null;
  }

  function openHelpTip(tip) {
    var p = tipParts(tip);
    if (!p.btn || !p.pop) return;
    closeTip(false);
    if (!p.pop.id) p.pop.id = 'help-tip-' + (++tipSeq);
    p.btn.setAttribute('aria-controls', p.pop.id);
    p.pop.hidden = false;
    p.btn.setAttribute('aria-expanded', 'true');
    openTip = tip;
    placeTip(tip);
  }

  document.addEventListener('click', function (e) {
    var btn = e.target.closest && e.target.closest('.help-tip-btn');
    if (btn) {
      // ラベルや <summary> の中に置いても、チェックボックスの切り替えや折りたたみの開閉を起こさない。
      e.preventDefault();
      e.stopPropagation();
      var tip = btn.closest('.help-tip');
      if (tip === openTip) closeTip(false);
      else if (tip) openHelpTip(tip);
      return;
    }
    if (openTip && !(e.target.closest && e.target.closest('.help-tip-pop'))) closeTip(false);
  }, true);

  document.addEventListener('keydown', function (e) {
    if (openTip && (e.key === 'Escape' || e.key === 'Esc')) {
      e.preventDefault();
      closeTip(true);
    }
  });

  window.addEventListener('resize', function () { if (openTip) placeTip(openTip); });
  window.addEventListener('scroll', function () { if (openTip) placeTip(openTip); }, true);



  // 保存・公開・復元のあとの通知（?flash=・?reflect=）。公開サイトへの反映に関わるキー（管理者の画面にだけ渡る）は、末尾で次のように扱う。
  //   *_reflecting: 反映を始めたことを伝え、完了か失敗まで見届けて結果を知らせる。
  //   *_manual:     自動反映がオフ。「今すぐサイトに反映」を添える。
  //   *_no_target:  公開先が未設定。公開先の画面へ進む操作を添える。
  // remote_sending は、保存した変更をこの画面から公開サーバーへ反映すること（remote_sync.js の sorus.sendSaved が、進み具合と結果まで知らせる）。
  function showFlash(flash, key, isError) {
    key = key || '';
    if (!isError && /_manual$/.test(key)) {
      window.cmsToast(flash, 'success',
        { label: T('js_reflect_now'), onClick: function () { watchPublish(true); } });
    } else if (!isError && /_no_target$/.test(key)) {
      window.cmsToast(flash, 'success', { label: T('js_pub_check_destination'), href: '/admin/publish', newTab: false });
    } else if (!isError && /_reflecting$/.test(key)) {
      var progress = window.cmsToast(flash, 'success', null, { sticky: true });
      watchPublish(false, progress);
    } else {
      // 画面を開いたときの赤い通知（公開サーバーへ反映できなかったなど）も、この画面から反映し直すときに消す。
      window.cmsToast(flash, isError ? 'reflect-error' : 'success');
    }
  }

  document.addEventListener('DOMContentLoaded', function () {
    var container = document.getElementById('toast-container');
    if (!container) return;
    var flash = container.getAttribute('data-flash');
    var flashKey = container.getAttribute('data-flash-key');
    var url = new URL(window.location.href);
    if (url.searchParams.get('reflect') === 'remote_sending') {
      // 開き直したときに、もう一度知らせたり反映したりしない。
      ['flash', 'theme_flash', 'reflect'].forEach(function (name) { url.searchParams.delete(name); });
      window.history.replaceState(null, '', url);
    }
    if (flashKey === 'remote_sending') {
      var failed = container.getAttribute('data-flash-error') === 'true';
      if (failed) window.cmsToast(flash, 'error');
      window.sorus.sendSaved(failed ? '' : flash);
      return;
    }
    // ログイン画面はフォーム内に通知（#login-flash）やエラーを表示するため、トーストは重ねない。
    if (flash && !document.getElementById('login-flash') &&
        !(container.getAttribute('data-flash-error') === 'true' && document.getElementById('password'))) {
      showFlash(flash, flashKey, container.getAttribute('data-flash-error') === 'true');
    }
  });
})();
