// ai_tabs（templates/admin/partials/ai_tabs.html）から外した画面のスクリプト。
// OFF にするときだけ確かめ（data-confirm）、連携の解除の選択は OFF にするときだけ出す。
(function () {
  var form = document.getElementById('ai-integrations-form');
  var toggle = document.getElementById('ai-int-enabled');
  var save = document.getElementById('ai-int-save');
  var revoke = document.getElementById('ai-int-revoke');
  if (!form || !toggle || !save) return;
  var confirmText = save.getAttribute('data-confirm');
  function sync() {
    var turningOff = !toggle.checked;
    if (revoke) revoke.hidden = toggle.checked;
    if (turningOff && confirmText) save.setAttribute('data-confirm', confirmText);
    else save.removeAttribute('data-confirm');
  }
  toggle.addEventListener('change', sync);
  sync();
})();
