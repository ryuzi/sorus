// 記事の編集画面（templates/admin/article_edit.html）の「日時を決めて予約」。
// 予約の日時の入力欄は、開いているときだけ送る。「予約する」以外のボタン（「公開する」など）で送るときは外し、
// 日時を入れたまま「公開する」を押しても今すぐ公開する。
(function () {
  'use strict';
  var box = document.getElementById('schedule-box');
  var input = document.getElementById('schedule-publish-at');
  var form = document.getElementById('article-form');
  if (!box || !input || !form) return;
  box.addEventListener('toggle', function () { input.disabled = !box.open; });
  form.addEventListener('click', function (e) {
    var button = e.target.closest && e.target.closest('button[type="submit"]');
    if (!button) return;
    input.disabled = !box.open || button.id !== 'schedule-button';
    // 送信する値はクリックの処理の中で決まる。入力の不備で送られなかったときも、続けて日時を入れられるよう戻す。
    setTimeout(function () { input.disabled = !box.open; }, 0);
  }, true);
})();
