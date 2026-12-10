// settings_import（templates/admin/settings_import.html）から外した画面のスクリプト。
(function () {
  'use strict';
  var form = document.getElementById('import-form');
  if (!form) return;
  var source = document.getElementById('import-source');
  var input = document.getElementById('import-file');
  var drop = document.getElementById('import-drop');
  var nameEl = document.getElementById('import-file-name');
  var submit = document.getElementById('import-submit');
  var dryRun = document.getElementById('import-dry-run');
  var status = document.getElementById('import-status');
  var maxBytes = Number(form.getAttribute('data-max-bytes')) || 0;
  function syncSource() {
    var markdown = source.value === 'markdown';
    input.accept = markdown ? '.md,.zip,text/markdown,application/zip' : '.xml,text/xml,application/xml';
    document.getElementById('import-source-title-text').textContent = markdown
      ? form.dataset.titleMarkdown
      : form.dataset.titleWordpress;
    document.getElementById('import-wordpress-help').hidden = markdown;
    document.getElementById('import-markdown-help').hidden = !markdown;
    document.getElementById('import-drop-label').textContent = markdown
      ? form.dataset.dropMarkdown
      : form.dataset.dropWordpress;
    document.querySelectorAll('[data-import-wordpress-option]').forEach(function (el) { el.hidden = markdown; });
    check();
  }

  function formatSize(n) {
    if (n >= 1048576) return (n / 1048576).toFixed(1) + ' MB';
    if (n >= 1024) return (n / 1024).toFixed(1) + ' KB';
    return n + ' B';
  }

  // 「先に確認する」の有無で、送り先（確認・取り込み）とボタンの文言を切り替える。
  // 取り込む（確認しない）ときだけ data-confirm を付け、送る前に共通の確認モーダル（static/js/admin.js）で確かめる。
  function syncMode() {
    var preview = dryRun.checked;
    form.action = form.getAttribute(preview ? 'data-preview-action' : 'data-run-action');
    submit.textContent = form.getAttribute(preview ? 'data-label-preview' : 'data-label-run');
    if (preview) form.removeAttribute('data-confirm');
    else form.setAttribute('data-confirm', form.getAttribute('data-confirm-template'));
  }

  function check() {
    var f = input.files && input.files[0];
    nameEl.textContent = '';
    submit.disabled = true;
    if (!f) return;
    var validExtension = source.value === 'markdown' ? /\.(md|zip)$/i.test(f.name) : /\.xml$/i.test(f.name);
    if (!validExtension) {
      window.cmsToast(form.getAttribute('data-err-source'), 'error');
      return;
    }
    if (maxBytes && f.size > maxBytes) {
      window.cmsToast(form.getAttribute('data-err-size'), 'error');
      return;
    }
    nameEl.textContent = f.name + ' (' + formatSize(f.size) + ')';
    submit.disabled = false;
  }

  input.addEventListener('change', check);
  source.addEventListener('change', syncSource);
  dryRun.addEventListener('change', syncMode);
  ['dragenter', 'dragover'].forEach(function (type) {
    drop.addEventListener(type, function (e) {
      e.preventDefault();
      drop.classList.add('border-zinc-500', 'bg-neutral-100');
    });
  });
  ['dragleave', 'drop'].forEach(function (type) {
    drop.addEventListener(type, function (e) {
      e.preventDefault();
      drop.classList.remove('border-zinc-500', 'bg-neutral-100');
    });
  });
  drop.addEventListener('drop', function (e) {
    if (e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files.length) {
      input.files = e.dataTransfer.files;
      check();
    }
  });

  form.addEventListener('submit', function (e) {
    if (submit.disabled) { e.preventDefault(); return; }
    status.classList.remove('hidden');
    // 送信を止めないよう、ボタンは送信が始まってから無効にする（二重送信を防ぐ）。
    setTimeout(function () { submit.disabled = true; }, 0);
  });

  // 戻るボタンで戻ったとき（ページのキャッシュから表示したとき）も、処理中の表示を消して選び直せるようにする。
  window.addEventListener('pageshow', function () {
    status.classList.add('hidden');
    syncMode();
    check();
  });
  syncSource();
  syncMode();
  check();
})();
