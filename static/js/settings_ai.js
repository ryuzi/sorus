// AI 設定の画面の接続テスト（templates/admin/settings_ai.html）のスクリプト。
var T = window.sorusT || function (key) { return key; };
(function () {
  var form = document.getElementById('ai-settings-form');
  if (!form) return;

  // メインAIを選び直したら、そのプロバイダーのカードを開いてキーを入力しやすくする。
  var mainSelect = document.getElementById('ai-main-provider');
  if (mainSelect) {
    mainSelect.addEventListener('change', function () {
      var card = document.getElementById('ai-provider-' + mainSelect.value);
      if (card) card.open = true;
    });
  }

  // 接続テスト。各カードのボタンが、入力中のフォーム全体と test_provider（テストするプロバイダーのキー）を送る。
  // 結果（AI の応答・エラーの文）は textContent で表示し、HTML として解釈しない。
  var box = document.getElementById('ai-test-result');
  var statusEl = document.getElementById('ai-test-status');
  var messageEl = document.getElementById('ai-test-message');
  var titlesEl = document.getElementById('ai-test-titles');
  function show(ok, status, message, titles) {
    if (!box || !statusEl || !messageEl || !titlesEl) return;
    box.hidden = false;
    box.className = 'notice ' + (ok ? 'notice-success' : 'notice-error');
    statusEl.textContent = status;
    messageEl.textContent = message || '';
    titlesEl.textContent = '';
    (titles || []).forEach(function (t) {
      var li = document.createElement('li');
      li.textContent = t;
      titlesEl.appendChild(li);
    });
  }
  var buttons = form.querySelectorAll('[data-ai-test]');
  buttons.forEach(function (button) {
    button.addEventListener('click', function () {
      var key = button.getAttribute('data-ai-test');
      var body = new FormData(form);
      body.set('test_provider', key);
      buttons.forEach(function (b) { b.disabled = true; });
      show(true, T('settings_ai_checking_connection'), '', []);
      if (box) box.scrollIntoView({ block: 'nearest' });
      fetch('/admin/settings/ai/test', {
        method: 'POST',
        headers: { 'X-CSRF-Token': window.cmsCSRFToken ? window.cmsCSRFToken() : '' },
        body: body,
        credentials: 'same-origin'
      }).then(function (res) {
        if (!res.ok) throw new Error('HTTP ' + res.status);
        return res.json();
      }).then(function (data) {
        var seconds = ((data.elapsed_ms || 0) / 1000).toFixed(1);
        if (data.ok) {
          var label = (key === 'deepl' || (data.provider && data.provider.indexOf('DeepL') !== -1)) ? T('settings_ai_translation_test_result') : T('settings_ai_title_suggestions');
          show(true, T('settings_ai_connected_data_provider_response_in_seconds').replace('{provider}', data.provider || '').replace('{seconds}', seconds), label, data.titles);
        } else {
          show(false, T('js_connect_failed'), data.message || '', []);
        }
      }).catch(function () {
        show(false, T('js_connect_failed'), T('settings_ai_the_connection_test_failed_reload_the'), []);
      }).finally(function () { buttons.forEach(function (b) { b.disabled = false; }); });
    });
  });
})();
