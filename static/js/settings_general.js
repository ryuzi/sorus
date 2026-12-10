// 基本設定の画面（templates/admin/settings_general.html）のスクリプト。
var T = window.sorusT || function (key) { return key; };
(function() {
  // 多言語対応のチェックに合わせて、英語のサイト名の欄を出し入れする。
  var multi = document.getElementById('multilingual_enabled');
  var enField = document.getElementById('site-name-en-field');
  if (multi && enField) multi.addEventListener('change', function() { enField.hidden = !multi.checked; });
})();
(function() {
  var input = document.getElementById('favicon');
  var preview = document.getElementById('favicon-preview');
  var status = document.getElementById('favicon-status');
  if (!input || !preview) return;
  input.addEventListener('change', function() {
    var file = input.files && input.files[0];
    if (!file) return;
    preview.src = URL.createObjectURL(file);
    status.textContent = T('settings_general_selected') + file.name + T('settings_general_applied_when_you_save');
  });
})();
