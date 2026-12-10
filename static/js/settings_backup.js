// バックアップのダウンロード表示と復元のアップロード（templates/admin/settings_backup.html）。通信は sorus.postJSON、文言は window.sorusT。
(function () {
  'use strict';
  var T = window.sorusT || function (key) { return key; };

  // バックアップのダウンロードは作成に時間がかかるため、二重送信を防ぎ、待つように知らせる。
  var downloadForm = document.getElementById('backup-download-form');
  if (downloadForm) {
    downloadForm.addEventListener('submit', function () {
      var btn = document.getElementById('backup-download');
      var status = document.getElementById('backup-download-status');
      status.textContent = T('settings_backup_creating_the_backup_the_download_starts');
      setTimeout(function () { btn.disabled = true; }, 0);
      setTimeout(function () { btn.disabled = false; status.textContent = ''; }, 8000);
    });
  }

  var form = document.getElementById('restore-form');
  if (!form) return;
  var input = document.getElementById('restore-file');
  var drop = document.getElementById('restore-drop');
  var nameEl = document.getElementById('restore-file-name');
  var submit = document.getElementById('restore-submit');
  var dialog = document.getElementById('restore-confirm');
  var check = document.getElementById('restore-confirm-check');
  var ok = document.getElementById('restore-confirm-ok');
  var wrap = document.getElementById('restore-progress-wrap');
  var progress = document.getElementById('restore-progress');
  var status = document.getElementById('restore-status');
  var maxBytes = Number(form.getAttribute('data-max-bytes')) || 0;
  var file = null;

  function formatSize(n) {
    if (n >= 1073741824) return (n / 1073741824).toFixed(1) + ' GB';
    if (n >= 1048576) return (n / 1048576).toFixed(1) + ' MB';
    if (n >= 1024) return (n / 1024).toFixed(1) + ' KB';
    return n + ' B';
  }

  function choose(f) {
    file = null;
    submit.disabled = true;
    nameEl.textContent = '';
    if (!f) return;
    if (!/\.zip$/i.test(f.name)) {
      window.cmsToast(T('settings_backup_choose_a_backup_file_in_zip'), 'error');
      return;
    }
    if (maxBytes && f.size > maxBytes) {
      window.cmsToast(T('settings_backup_the_file_is_too_large_limit').replace('{size}', formatSize(maxBytes)), 'error');
      return;
    }
    file = f;
    nameEl.textContent = f.name + ' (' + formatSize(f.size) + ')';
    submit.disabled = false;
  }

  input.addEventListener('change', function () { choose(input.files && input.files[0]); });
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
    choose(e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files[0]);
  });

  form.addEventListener('submit', function (e) {
    e.preventDefault();
    if (!file) return;
    document.getElementById('restore-confirm-name').textContent = file.name;
    check.checked = false;
    ok.disabled = true;
    dialog.returnValue = '';
    dialog.showModal();
  });
  check.addEventListener('change', function () { ok.disabled = !check.checked; });
  dialog.addEventListener('close', function () {
    if (dialog.returnValue === 'restore' && check.checked) upload();
  });

  function fail(message) {
    wrap.classList.add('hidden');
    status.textContent = '';
    input.disabled = false;
    submit.disabled = !file;
    window.cmsToast(message, 'error');
  }

  // 本文をログイン確認の前に読ませないよう、CSRF トークンは必ずヘッダーで送る（sorus.postJSON が付ける）。
  function upload() {
    var data = new FormData();
    data.append('backup', file, file.name);
    input.disabled = true;
    submit.disabled = true;
    wrap.classList.remove('hidden');
    // 送信中の進み具合は分からないため、バーは「処理中」の表示にする。
    progress.removeAttribute('value');
    status.textContent = T('settings_backup_uploading_the_backup');
    sorus.postJSON(form.action, data).then(function (res) {
      if (!res.ok) {
        fail((res.data.message || T('settings_backup_restore_failed')) + ' (' + res.status + ')');
        return;
      }
      progress.value = 100;
      status.textContent = res.data.message || '';
      window.cmsToast(res.data.message || T('settings_backup_restored'), 'success');
      var next = typeof res.data.redirect === 'string' && res.data.redirect.indexOf('/admin') === 0 ? res.data.redirect : '/admin/settings/backup';
      setTimeout(function () { window.location.href = next; }, 1200);
    }).catch(function () {
      fail(T('settings_backup_the_upload_failed_check_the_network'));
    });
  }
})();
