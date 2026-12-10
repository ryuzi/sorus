// settings_sites_delete（templates/admin/settings_sites_delete.html）から外した画面のスクリプト。
(function () {
  'use strict';
  var input = document.getElementById('site-delete-name');
  var submit = document.getElementById('site-delete-submit');
  if (!input || !submit) return;
  var expected = input.getAttribute('data-expected-name') || '';
  function check() {
    submit.disabled = input.value !== expected;
  }
  check();
  input.addEventListener('input', check);
})();
