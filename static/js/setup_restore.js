// はじめにの画面（templates/admin/setup.html）の「バックアップから始める」。
// 選んだ ZIP を /admin/setup/restore へ送り、終わったら案内された画面へ進む。通信は sorus.postJSON、文言は window.sorusT。
(function () {
  'use strict';
  var T = window.sorusT || function (key) { return key; };
  var form = document.getElementById('setup-restore-form');
  if (!form) return;
  var input = document.getElementById('setup-restore-file');
  var nameEl = document.getElementById('setup-restore-name');
  var status = document.getElementById('setup-restore-status');
  var submit = document.getElementById('setup-restore-submit');
  var maxBytes = Number(form.getAttribute('data-max-bytes')) || 0;
  var file = null;

  input.addEventListener('change', function () {
    file = input.files && input.files[0];
    nameEl.textContent = '';
    status.textContent = '';
    submit.disabled = true;
    if (!file) return;
    if (!/\.zip$/i.test(file.name)) {
      status.textContent = T('setup_choose_a_sorus_backup_zip');
      file = null;
    } else if (maxBytes && file.size > maxBytes) {
      status.textContent = T('setup_the_file_is_too_large');
      file = null;
    } else {
      nameEl.textContent = file.name;
      submit.disabled = false;
    }
  });

  function reenable(message) {
    status.textContent = message;
    input.disabled = false;
    submit.disabled = false;
  }

  form.addEventListener('submit', function (e) {
    e.preventDefault();
    if (!file) return;
    var data = new FormData();
    data.append('backup', file, file.name);
    submit.disabled = true;
    input.disabled = true;
    status.textContent = T('setup_loading_the_backup_please_wait');
    sorus.postJSON(form.action, data).then(function (res) {
      if (!res.ok) {
        reenable(res.data.message || T('setup_could_not_restore_please_try'));
        return;
      }
      status.textContent = res.data.message || '';
      var next = typeof res.data.redirect === 'string' && res.data.redirect.indexOf('/admin') === 0 ? res.data.redirect : '/admin/login';
      setTimeout(function () { window.location.href = next; }, 1200);
    }).catch(function () {
      reenable(T('setup_loading_failed_please_try_again'));
    });
  });
})();
