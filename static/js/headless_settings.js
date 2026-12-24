// headless_settings（templates/admin/publish_headless.html。「ほかのサイトやアプリで使う」）の画面のスクリプト。
// 「読者が見るサイト」を空から入れて保存するときだけ確かめ（data-confirm）、「試しに送る」で試しの知らせを送って結果を1行で出す。
(function () {
  'use strict';
  var form = document.getElementById('headless-form');
  if (!form) return;
  var site = document.getElementById('headless-external-site');
  function syncConfirm() {
    if (form.getAttribute('data-external-saved') !== 'true' && site.value.trim() !== '') {
      form.setAttribute('data-confirm', form.getAttribute('data-external-confirm'));
    } else {
      form.removeAttribute('data-confirm');
    }
  }
  // 公開サイトの設定を変えられない PC では、「読者が見るサイト」と知らせる URL の欄が無い。
  if (site) {
    site.addEventListener('input', syncConfirm);
    site.addEventListener('change', syncConfirm);
    syncConfirm();
  }

  for (var copy of form.querySelectorAll('[data-copy-target]')) copy.hidden = false;
  var test = form.querySelector('[data-headless-test]');
  if (!test) return;
  test.hidden = false;
  var result = form.querySelector('[data-headless-test-result]');
  test.addEventListener('click', function () {
    var body = new FormData();
    body.append('deploy_hook_url', document.getElementById('headless-hook-url').value);
    test.disabled = true;
    function show(ok, text) {
      result.textContent = text;
      result.className = 'mt-2 text-sm ' + (ok ? 'text-emerald-700' : 'text-rose-700');
    }
    window.sorus.postJSON('/admin/publish/headless/test', body).then(function (res) {
      show(res.ok && res.data.ok, res.data.message || form.getAttribute('data-test-offline'));
    }).catch(function () {
      show(false, form.getAttribute('data-test-offline'));
    }).then(function () { test.disabled = false; });
  });
})();
