// settings_import_result（templates/admin/settings_import_result.html）から外した画面のスクリプト。
(function () {
  'use strict';
  var form = document.getElementById('import-run-form');
  var button = document.getElementById('import-run');
  if (!form || !button) return;
  form.addEventListener('submit', function () {
    document.getElementById('import-status').classList.remove('hidden');
    // 送信を止めないよう、ボタンは送信が始まってから無効にする（二重送信を防ぐ）。
    setTimeout(function () { button.disabled = true; }, 0);
  });
})();
