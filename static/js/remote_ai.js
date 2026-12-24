// 「サイト運用」画面（settings_operations.html）の「公開サーバーの AI 連携」。
// 画面を開くと公開サーバーの状態を読み込み（GET /admin/remote/ai）、読み込めたときだけ、反対の状態にするボタンを出す（POST。反転ではなく、
// 状態を指定して送る）。読み込めない・結果が分からない・公開サーバーの環境変数で固定されているときは、理由だけを出す。
// 文言は画面の data-* 属性（表示言語）から読む。
(function () {
  'use strict';
  var root = document.getElementById('remote-ai');
  if (!root) return;
  var text = root.dataset;
  var status = document.getElementById('remote-ai-status');
  var summary = document.getElementById('remote-ai-summary');
  var checked = document.getElementById('remote-ai-checked');
  var reload = document.getElementById('remote-ai-reload');
  var toggle = document.getElementById('remote-ai-toggle');
  var enabled = false;

  function show(message, tone, state) {
    status.className = 'mt-4 notice notice-' + tone;
    summary.textContent = message;
    checked.textContent = state ? state.checked_label : '';
    toggle.hidden = !state || state.locked;
    if (!state) return;
    enabled = state.enabled;
    toggle.textContent = enabled ? text.stop : text.start;
  }

  function send(method, body) {
    reload.disabled = toggle.disabled = true;
    if (method === 'GET') show(text.loading, 'neutral');
    window.sorus.requestJSON(method, '/admin/remote/ai', body).then(function (res) {
      if (!res.ok) return show(res.data.message || text.errorGeneric, 'error');
      show(res.data.summary, res.data.enabled ? 'success' : 'neutral', res.data);
    }, function () {
      show(text.errorLocal, 'error');
    }).then(function () {
      reload.disabled = toggle.disabled = false;
    });
  }

  reload.addEventListener('click', function () { send('GET'); });
  toggle.addEventListener('click', function () { send('POST', new URLSearchParams({ enabled: enabled ? '0' : '1' })); });
  send('GET');
})();
