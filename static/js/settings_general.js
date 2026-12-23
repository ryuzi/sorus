// 基本設定の画面（templates/admin/settings_general.html）のスクリプト。
var T = window.sorusT || function (key) { return key; };
(function() {
  // 多言語対応のチェックに合わせて、英語のサイト名と説明の欄を出し入れする。
  var multi = document.getElementById('multilingual_enabled');
  var enField = document.getElementById('site-name-en-field');
  var enDescription = document.getElementById('site-description-en-field');
  if (multi && enField && enDescription) multi.addEventListener('change', function() {
    enField.hidden = !multi.checked;
    enDescription.hidden = !multi.checked;
  });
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
(function() {
  // 「現在の SNS 共有用サムネイル」は、新しく選んだ画像ファイル → 設定済みのカスタム画像 → 選んでいるデザインの見本
  // の順に、その時点で使われるものを表示する。画面を開いたとき（入力の誤りで表示し直したときや、ブラウザが
  // 選択を復元したときを含む）・デザインを選んだとき・画像ファイルを選んだり取り消したりしたときに反映する。
  var preview = document.getElementById('site-og-image-preview');
  var fileInput = document.getElementById('site_og_image');
  var radios = document.querySelectorAll('input[name="og_image_design"]');
  if (!preview) return;
  var customSrc = preview.hasAttribute('data-og-custom') ? preview.getAttribute('src') : '';
  var objectURL = '', objectFile = null;
  function show() {
    var file = fileInput && fileInput.files && fileInput.files[0];
    if (file !== objectFile && objectURL) {
      URL.revokeObjectURL(objectURL);
      objectURL = '';
    }
    objectFile = file || null;
    if (file) {
      if (!objectURL) objectURL = URL.createObjectURL(file);
      preview.src = objectURL;
      return;
    }
    if (customSrc) {
      preview.src = customSrc;
      return;
    }
    var checked = document.querySelector('input[name="og_image_design"]:checked');
    var thumb = checked && checked.parentNode.querySelector('img');
    if (thumb && preview.getAttribute('src') !== thumb.getAttribute('src')) preview.src = thumb.getAttribute('src');
  }
  Array.prototype.forEach.call(radios, function(radio) { radio.addEventListener('change', show); });
  if (fileInput) fileInput.addEventListener('change', show);
  // ブラウザが戻る・進むで画面を復元したときも、復元された選択に合わせる。
  window.addEventListener('pageshow', show);
  show();
})();
