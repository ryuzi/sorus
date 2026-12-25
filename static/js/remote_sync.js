// 公開サーバーのスクリプト: 連携設定画面の接続テスト・サイト設定の反映、記事エディタの下書き提出、
// 編集者向けの「公開サーバーの校閲待ち記事」一覧（プレビュー・ローカルへの取り込み・承認して本番公開・日時を決めて予約）と、
// 公開サーバーで予約中の記事の「予約を取り消す」。
// ブラウザはローカルの /admin/remote/* だけを呼び、トークンはローカル CMS のサーバー側から公開サーバーへ送られる。
(function () {
  'use strict';
  var T = window.sorusT || function (key) { return key; };
  // 管理画面の共通バナー（layout.html）と各画面の両方から読み込まれても、ボタンの処理を二重に付けない（二重に送信しない）。
  if (window.__sorusRemoteSyncLoaded) return;
  window.__sorusRemoteSyncLoaded = true;

  // 共通の部品（CSRF・通知・要求・日時・差分の表・引き継ぎの確認）は sorus_common.js の window.sorus を使う。
  var sorus = window.sorus;
  var el = sorus.el;
  var toast = sorus.toast;
  var fmtDate = sorus.fmtDate;
  var reopenWith = sorus.reopenWith;

  // request は CSRF トークン付きでローカルの API を呼び（sorus.requestJSON・sorus.postJSON）、JSON を返す。
  // 失敗時は応答の message を持つ Error を投げる。
  function request(method, url, body) {
    var call = method === 'POST' ? sorus.postJSON(url, body) : sorus.requestJSON(method, url, body);
    return call.then(function (res) {
      if (!res.ok) {
        var err = new Error(res.data.message || T('js_remote_failed_status', res.status));
        err.data = res.data;
        err.status = res.status;
        throw err;
      }
      return res.data;
    }, function () {
      throw new Error(T('js_remote_local_unreachable'));
    });
  }

  // takeover は send(force) で操作を送り、ほかの人が PC で編集中（409・code: checked_out・need_force）なら、確かめてから
  // force=1 で送り直す（引き継ぐ）。相手が保存していない編集内容は上書きされる可能性があることを添える。
  // 引き継がなかったときは cancelled の付いた Error で断る（呼び出し側は知らせない）。
  function takeover(send) {
    return send(false).catch(function (err) {
      var d = err.data || {};
      if (d.code !== 'checked_out' || !d.need_force) throw err;
      var message = (err.message || '') + '\n' + T('js_takeover_overwrite_warn');
      return sorus.confirmTakeover(message).then(function (ok) {
        if (ok) return send(true);
        var stop = new Error('');
        stop.cancelled = true;
        throw stop;
      });
    });
  }

  // ensureSaved は、編集画面で「公開サーバーへ提出」「公開サーバーとの違いを確認する」を押したとき、未保存の変更があれば
  // 裏で自動的にローカル保存（editor.js の sorusEnsureSaved）してから送る・比べる。「保存し忘れで古い原稿を送る」事故を防ぐ。
  function ensureSaved() {
    if (typeof window.sorusEnsureSaved === 'function') return window.sorusEnsureSaved();
    return Promise.resolve(true);
  }

  // inboxPreviewURL は、届いた原稿 id の中身と差分を見せる「届いた原稿」の画面の URL。
  function inboxPreviewURL(id) { return '/admin/manuscripts#remote-' + encodeURIComponent(id); }

  // goReview は公開サーバーの記事 id が、この PC で取り込んだ後に変わっていた（409・code: conflict）ときに、
  // 「届いた原稿」の画面で今の内容と差分を見せる（受け取り直してから公開・予約する）。同じ画面にいれば読み込み直す。
  function goReview(id, message) {
    toast(message || T('js_remote_failed_status', 409), 'error');
    if (window.location.pathname === '/admin/manuscripts') {
      window.location.hash = 'remote-' + encodeURIComponent(id);
      window.location.reload();
      return;
    }
    window.location.href = inboxPreviewURL(id);
  }

  // --- 連携設定画面: 接続テスト ---
  var testButton = document.getElementById('remote-test-button');
  var testResult = document.getElementById('remote-test-result');
  var permissionLabels = [
    ['submit_draft', T('js_perm_submit_draft')],
    ['fetch_pending', T('js_perm_fetch_pending')],
    ['publish_article', T('js_perm_publish_article')],
    ['sync_settings', T('js_perm_sync_settings')]
  ];

  function showTestResult(data) {
    testResult.textContent = '';
    testResult.classList.remove('hidden', 'border-rose-200', 'bg-rose-50', 'text-rose-700', 'border-emerald-200', 'bg-emerald-50', 'text-emerald-800');
    if (data.ok) testResult.classList.add('border-emerald-200', 'bg-emerald-50', 'text-emerald-800');
    else testResult.classList.add('border-rose-200', 'bg-rose-50', 'text-rose-700');
    testResult.setAttribute('data-ok', data.ok ? 'true' : 'false');
    testResult.appendChild(el('p', 'font-medium', data.message || (data.ok ? T('js_connected') : T('js_connect_failed'))));
    if (data.role) {
      var meta = T('js_remote_test_meta', data.role, data.expires_at || '-');
      if (data.ok && data.latency_ms !== undefined) meta += T('js_remote_test_latency', data.latency_ms);
      testResult.appendChild(el('p', 'mt-1 text-xs', meta));
      var allowed = permissionLabels.filter(function (p) { return data.permissions && data.permissions[p[0]]; })
        .map(function (p) { return p[1]; });
      testResult.appendChild(el('p', 'mt-1 text-xs', T('js_remote_allowed', allowed.length ? allowed.join(T('js_list_separator')) : T('js_none'))));
    }
  }

  if (testButton && testResult) {
    testButton.addEventListener('click', function () {
      var body = new URLSearchParams();
      var urlInput = document.getElementById('remote_url');
      var tokenInput = document.getElementById('remote_token');
      if (urlInput) body.set('remote_url', urlInput.value);
      if (tokenInput) body.set('remote_token', tokenInput.value);
      testButton.disabled = true;
      testButton.textContent = T('js_connecting');
      request('POST', '/admin/remote/test', body).then(showTestResult).catch(function (err) {
        showTestResult({ ok: false, message: err.message });
      }).then(function () {
        testButton.disabled = false;
        testButton.textContent = T('js_connection_test');
      });
    });
  }

  // --- 共通バナー（layout.html）: 公開サーバーへの反映 ---
  // 結果（何が変わったか・変わっていないか・分からないか）は、消えずに読めるよう、ボタンのあるバナーに出す。保存した直後の自動の反映が
  // 届いたときだけは、バナーを出さずに、保存できたことと1つの通知で伝える。
  var pushButton = document.getElementById('remote-push-settings');
  var pushResult = document.getElementById('remote-push-result');
  function showPushResult(message, isError) {
    if (!pushResult) return;
    document.getElementById('remote-dirty-banner').hidden = false; // 見えるようにしてから文を入れる（読み上げソフトに伝わる順）。
    pushResult.className = 'text-sm ' + (isError ? 'font-medium text-rose-700' : 'text-neutral-700');
    pushResult.setAttribute('role', isError ? 'alert' : 'status');
    pushResult.textContent = message;
  }
  // 要求の応答を待つ間（pushing）と、裏で記事を送っている間（sendingArticles）は、ボタンを押せないようにする。
  var pushing = false;
  var sendingArticles = false;
  function updatePushButton() {
    pushButton.disabled = pushing || sendingArticles;
    pushButton.textContent = pushButton.getAttribute(pushButton.disabled ? 'data-running-label' : 'data-label');
  }
  if (pushButton) {
    // 変えた項目と、公開サーバーで変わっていない記事しか送らないため、確かめずに反映する。
    pushButton.addEventListener('click', function () { pushSettings(); });
    // 自動の反映がオンなら、保存した直後に、ボタンと同じ処理を始める（admin.js・media.js が呼ぶ）。saved は保存できたことの文（無ければ空）。
    if (document.getElementById('remote-dirty-banner').getAttribute('data-auto-send') !== null) {
      sorus.sendSaved = function (saved) { pushSettings(null, saved || ''); };
    }
  }
  function updateDirtyArticles(articles) {
    if (!articles) return;
    var items = document.getElementById('remote-dirty-articles');
    if (items) {
      items.hidden = sendingArticles || !articles.count;
      items.querySelector('a').textContent = articles.text;
      items.querySelector('a').href = articles.href || '/admin';
    }
    document.querySelectorAll('[data-remote-article-badge]').forEach(function (badge) {
      if (!articles.articles[badge.getAttribute('data-remote-article-badge')]) badge.remove();
    });
    var warning = document.getElementById('remote-article-warning');
    if (warning) {
      var article = articles.articles[warning.getAttribute('data-remote-article-warning')];
      warning.hidden = !article;
      // 届いていない予約は、その時刻に公開されない。届いたのは予約の取り消しかもしれないので、出すのは画面を開いたときだけ。
      var schedule = document.getElementById('schedule-banner');
      if (schedule && article) schedule.hidden = true;
      if (article) {
        var reason = warning.querySelector('[data-remote-article-reason]');
        reason.textContent = article.reason;
        reason.hidden = !article.reason;
        warning.querySelectorAll('[data-remote-choice]').forEach(function (buttons) {
          buttons.hidden = buttons.getAttribute('data-remote-choice') !== article.choice;
        });
      }
    }
    var settings = document.getElementById('remote-dirty-items');
    // 食い違いを選ぶのを待つ記事だけなら、押しても送るものが無い（layout.html の #remote-push-settings と同じ決まり）。
    if (pushButton) {
      if (articles.retryable) pushButton.setAttribute('data-retryable', '');
      else pushButton.removeAttribute('data-retryable');
      pushButton.hidden = !sendingArticles && !articles.retryable && (!settings || settings.hidden);
    }
    var banner = document.getElementById('remote-dirty-banner');
    if (banner && !sendingArticles && (!pushResult || !pushResult.textContent)) banner.hidden = !articles.count && (!settings || settings.hidden);
  }

  // followSend は、裏で続く記事の送信の進み具合 view をバナーに出し、終わるまで読み続ける。終わったら、結果と残った記事を出す。note は、
  // 記事の前に送った設定を反映できなかったときの文。
  var sendBox = document.getElementById('remote-send');
  var sendTimer = null;
  function followSend(view, note) {
    clearTimeout(sendTimer);
    sendingArticles = view.running;
    updatePushButton();
    sendBox.hidden = !view.running;
    if (view.running) {
      document.getElementById('remote-send-text').textContent = view.text;
      var bar = document.getElementById('remote-send-bar');
      bar.style.width = view.percent + '%';
      bar.parentNode.setAttribute('aria-valuenow', String(view.percent));
      document.getElementById('remote-dirty-articles').hidden = true;
      pushButton.hidden = false;
      document.getElementById('remote-dirty-banner').hidden = false;
      pollSend(1000, note);
      return;
    }
    updateDirtyArticles(view.dirty_articles);
    var message = [note, view.message].filter(Boolean).join(' ');
    if (message) showPushResult(message, view.failed || !!note);
  }
  function pollSend(wait, note) {
    sendTimer = setTimeout(function () {
      request('GET', '/admin/remote/settings/push').then(function (view) { followSend(view, note); }, function (err) {
        if (err.status) followSend({ running: false }, note); // 送れる人でなくなった（招待を替えた・ログアウトした）ら、読むのをやめる。
        else pollSend(5000, note);
      });
    }, wait);
  }
  if (sendBox && sendBox.hasAttribute('data-running') && pushButton) {
    sendingArticles = true;
    pollSend(1000, '');
  }
  function updatePushState(data) {
    if (data && 'dirty_settings' in data) {
      sorus.remoteDirty.clear();
      (data.dirty_settings || []).forEach(function (key) { sorus.remoteDirty.add(key); });
    }
    if (data) updateDirtyArticles(data.dirty_articles);
  }
  // saved は、保存した直後の自動の反映（sorus.sendSaved）のときだけ渡す。保存できたことと、進み具合・届いたことを1つの通知で伝える。届かな
  // かったときと、選ぶのをやめたときは、保存できたことだけを通知で伝え、結果は押し直せるバナーに出す。続けて保存したら、結果は最後の反映
  // （pushTurn）だけを出す。
  var pushTurn = 0;
  function pushSettings(choices, saved) {
    var auto = saved !== undefined;
    var turn = ++pushTurn;
    var say = function (text) { return saved ? T('js_saved_then', saved.replace(/[。.]$/, ''), text) : text; };
    window.cmsClearReflectErrors();
    var progress = auto ? window.cmsToast(say(T('js_pub_running')), 'success', null, { sticky: true }) : null;
    var superseded = function () {
      if (progress) progress.sorusDismiss();
      return turn !== pushTurn;
    };
    // report は結果を1か所だけに出す。
    var report = function (message, failed) {
      if (auto && !failed) { toast(say(message), 'success'); return; }
      if (saved) toast(saved, 'success');
      showPushResult(message, failed);
    };
    pushing = true;
    updatePushButton();
    if (pushResult) pushResult.textContent = '';
    var body = new URLSearchParams();
    // まだ送っていない記事は、利用者がボタンを押したときだけ送る。
    if (!auto) body.set('articles', '1');
    if (choices) body.set('choices', JSON.stringify(choices));
    request('POST', '/admin/remote/settings/push', body).then(function (data) {
      if (superseded()) {
        if (data.sending) followSend(data.sending, '');
        return;
      }
      var done = say(data.message);
      var pending = data.dirty_articles && data.dirty_articles.failed > 0;
      var kept = choices && choices.some(function (choice) { return choice.keep; }) && window.location.pathname.indexOf('/admin/settings/') === 0;
      if ((kept || document.querySelector('[data-remote-waiting]')) && !document.querySelector('form[data-dirty-guard][data-sorus-dirty="1"]')) {
        // 公開サーバーの内容を選んだ項目の前の値や、「反映待ち」の言葉が画面に残らないよう、開き直す。
        reopenWith(done, pending ? 'reflect-error' : 'success');
        return;
      }
      updatePushState(data);
      if (data.sending) {
        followSend(data.sending, '');
        if (!auto) return; // 結果は、記事を送り終えてから1つにまとめて知らせる。
      }
      report(data.message, pending);
    }).catch(function (err) {
      if (superseded()) return;
      if (err.data && err.data.conflicts && err.data.conflicts.length) {
        var conflicts = err.data.conflicts;
        chooseConflicts(conflicts, !!choices).then(function (chosen) {
          if (!chosen) {
            updatePushState(err.data);
            showPushResult(err.message, false);
            toast(saved, 'success');
            pushButton.focus(); // 送っている間に無効にしたボタンには、画面を閉じてもフォーカスが戻らない。
            return;
          }
          // もう一度尋ねられたのは、選んでいる間に変わった項目だけ。ほかの項目は前に選んだ結果を付けて送り直す。
          var kept = (choices || []).filter(function (choice) {
            return !conflicts.some(function (item) { return item.key === choice.key; });
          });
          pushSettings(kept.concat(chosen), saved);
        });
        return;
      }
      updatePushState(err.data);
      report(err.message, true);
      if (err.data && err.data.sending) followSend(err.data.sending, err.message);
    }).then(function () {
      if (turn !== pushTurn) return;
      pushing = false;
      updatePushButton();
    });
  }

  // chooseConflicts は、どちらの内容にするかを決められない項目 conflicts を並べ、項目ごとに「公開サーバーの内容」と「この PC の内容」のどちらにするかを
  // 選んでもらう（layout.html の #settings-conflict-modal）。選んだ結果を、やめたときは null を返す。again は、選んでいる間に内容が
  // 変わったためもう一度尋ねるか。
  function chooseConflicts(conflicts, again) {
    var dialog = document.getElementById('settings-conflict-modal');
    var list = document.getElementById('settings-conflict-items');
    var template = document.getElementById('settings-conflict-item');
    list.textContent = '';
    var picks = conflicts.map(function (item, i) {
      var view = template.content.cloneNode(true).querySelector('fieldset');
      view.querySelector('[data-conflict-label]').textContent = item.label;
      ['server', 'local'].forEach(function (side) {
        view.querySelector('[data-conflict-text="' + side + '"]').textContent = item[side].text;
        if (!item[side].image) return;
        var image = view.querySelector('[data-conflict-image="' + side + '"]');
        image.src = item[side].image;
        if (item.icon) image.className = 'settings-conflict-icon';
        image.hidden = false;
      });
      var note = view.querySelector('[data-conflict-note]');
      note.textContent = item.note || '';
      note.hidden = !item.note;
      var radios = view.querySelectorAll('input[type="radio"]');
      radios.forEach(function (radio) { radio.name = 'settings-conflict-' + i; });
      list.appendChild(view);
      return function () {
        var server = Array.prototype.some.call(radios, function (radio) { return radio.value === 'server' && radio.checked; });
        return { key: item.key, seen: item.seen, mine: item.mine, keep: server };
      };
    });
    document.getElementById('settings-conflict-again').hidden = !again;
    document.getElementById('settings-conflict-cancel').onclick = function () { dialog.close(''); };
    dialog.returnValue = '';
    return new Promise(function (resolve) {
      dialog.addEventListener('close', function () {
        resolve(dialog.returnValue === 'apply' ? picks.map(function (pick) { return pick(); }) : null);
      }, { once: true });
      dialog.showModal();
      list.querySelector('input[type="radio"]').focus();
      list.scrollTop = 0;
    });
  }

  // --- 記事エディタ: 公開サーバーへ提出（書き手）・この PC の内容で上書き（編集者） ---
  // action は 'submit'（書き手の下書きの提出）か 'publish'（違いの画面で選んだ、この PC で公開中の記事の内容を送る）。
  // 公開サーバーの記事が、この PC で最後に送った・取り込んだ後に変わっていたら（409・code: conflict）、違いの画面
  // （#remote-conflict-modal）で「サーバー版を取り込む」か「この PC の内容で上書き」（server_updated_at を base_updated_at に
  // 付けて同じ操作を送り直す）を選ぶ。ほかの人が PC で編集中（code: checked_out）なら、確かめてから force=1 で引き継ぐ。
  // 変更案（data-remote-revision の付いた提出ボタン）は、この PC に保存できない公開中の記事を直した書き手の提出で、
  // 保存せずに編集欄の入力（タイトル・抜粋・本文・アイキャッチ）をそのまま送る。送り直し（上書き・引き継ぎ）でも毎回付ける。
  var revisionFields = ['title', 'excerpt', 'content_markdown', 'featured_image_url'];
  function isRevision(button) { return !!(button && button.hasAttribute && button.hasAttribute('data-remote-revision')); }

  // sendArticle は記事 id を公開サーバーへ送る（action は submit・publish）。next があれば、結果（成功・失敗とも）を通知に残して
  // next の画面を開く（新しい記事の「保存して提出」。保存は済んでいるため、保存した記事の編集画面で結果を知らせる）。
  function sendArticle(button, id, action, extra, next) {
    var label = button.textContent;
    var revision = isRevision(button);
    var leaving = false;
    window.cmsClearReflectErrors();
    button.disabled = true;
    button.textContent = T(action === 'publish' ? 'js_sending' : 'js_submitting');
    var body = new URLSearchParams();
    Object.keys(extra || {}).forEach(function (k) { body.set(k, extra[k]); });
    var form = document.getElementById('article-form');
    if (revision && form) {
      body.set('revision', '1');
      revisionFields.forEach(function (name) {
        var input = form.elements.namedItem(name);
        if (input && typeof input.value === 'string') body.set(name, input.value);
      });
    }
    return request('POST', '/admin/remote/articles/' + encodeURIComponent(id) + '/' + action, body).then(function (data) {
      if (revision) {
        // 変更案はこの PC の記事を変えない。送った入力を「保存済み」とみなし、このブラウザの保存していない入力を消す
        // （editor.js・offline_draft.js が受け取る）。
        document.dispatchEvent(new CustomEvent('sorus:revision-submitted'));
      }
      if (data.replaced || next || form && form.dataset.readOnly === 'true') {
        // 提出でこの PC の記事が公開サーバーの版で置き換わった（更新日時も状態も変わる）ため、
        // 古い版のまま保存すると 409 になる。編集画面を開き直して新しい版で続ける。食い違いのため閲覧専用で開いていた記事も、
        // 送り直せたら編集できるように開き直す。
        // 成功の通知は開き直しの後に消えないよう、読み直す前に残しておく。
        leaving = true;
        reopenWith(data.message || T('js_submitted_draft'), 'success', next);
        return;
      }
      toast(data.message || T('js_submitted_draft'), 'success');
      // 公開サーバーがスラッグを付け直したら、この画面の入力欄も合わせる（次の保存で元に戻さない）。
      var slug = document.querySelector('input[name="slug"]');
      if (data.slug_adopted && slug && data.article && data.article.slug) slug.value = data.article.slug;
      updateDirtyArticles(data.dirty_articles);
    }).catch(function (err) {
      if (next) {
        leaving = true;
        reopenWith(err.message, 'reflect-error', next);
        return;
      }
      var d = err.data || {};
      if (d.code === 'conflict') { showConflict(button, id, action, d); return; }
      if (d.code === 'checked_out' && d.need_force) {
        var message = (err.message || '') + '\n' + T('js_takeover_overwrite_warn');
        return sorus.confirmTakeover(message).then(function (ok) {
          if (ok) {
            button.disabled = false;
            button.textContent = label;
            var next = Object.assign({}, extra || {}, { force: '1' });
            return sendArticle(button, id, action, next);
          }
        });
      }
      // 違いの画面で上書きするときに無くなっていたら、選び直してもらう。
      leaving = action === 'publish' && reopenIfGone(err);
      if (!leaving) toast(err.message, 'reflect-error');
    }).then(function () {
      if (leaving) return;
      button.disabled = false;
      button.textContent = label;
    });
  }

  // submitNew は新しい記事の「保存して提出」。下書きとして保存し（editor.js の sorusCreateDraft）、続けて公開サーバーへ提出して、
  // 保存した記事の編集画面を開く。保存できなければこの画面のまま（入力を直して押し直せる）。
  function submitNew(button) {
    if (typeof window.sorusCreateDraft !== 'function') return;
    var label = button.textContent;
    button.disabled = true;
    button.textContent = T('js_submitting');
    window.sorusCreateDraft().then(function (saved) {
      button.disabled = false;
      button.textContent = label;
      if (saved) sendArticle(button, saved.id, 'submit', {}, saved.url);
    });
  }

  // showConflict は 409 の応答 d（左がこの PC、右が公開サーバー）を違いの画面に描いて開く。
  function showConflict(button, id, action, d) {
    var modal = document.getElementById('remote-conflict-modal');
    if (!modal) { toast(d.message, 'error'); return; }
    var rowsEl = modal.querySelector('[data-remote-conflict-rows]');
    modal.querySelector('[data-remote-conflict-left]').textContent = modal.getAttribute('data-label-local');
    modal.querySelector('[data-remote-conflict-right]').textContent = modal.getAttribute('data-label-server');
    var meta = [];
    if (d.server_author_name) meta.push(d.server_author_name);
    if (d.server_updated_at) meta.push(fmtDate(d.server_updated_at));
    modal.querySelector('[data-remote-conflict-meta]').textContent = meta.join(' · ');
    sorus.diffTable(d.rows, {
      tbody: rowsEl,
      titleRow: d.title_row,
      sameText: function (n) { return (modal.getAttribute('data-label-same') || '%s').replace('%s', n); }
    });
    // タイトル・本文のほかに違う項目（抜粋・カテゴリー・スラッグ・アイキャッチ・公開日時）。どちらを選んでも置き換わる。
    var fields = d.fields || [];
    var fieldsEl = modal.querySelector('[data-remote-conflict-fields]');
    fieldsEl.textContent = '';
    fields.forEach(function (f) {
      var tr = document.createElement('tr');
      [f.label, f.local, f.server].forEach(function (v, i) {
        var td = document.createElement('td');
        td.className = 'px-2 py-1 align-top break-words' + (i === 0 ? ' font-semibold text-neutral-600' : '');
        td.textContent = v;
        tr.appendChild(td);
      });
      fieldsEl.appendChild(tr);
    });
    modal.querySelector('[data-remote-conflict-fields-box]').hidden = fields.length === 0;
    // 取り込みの確認: 履歴に残る（版の履歴から戻せる）のはタイトル・本文だけ。ほかの項目は戻せないと伝える。
    var pullMessage = modal.getAttribute('data-pull-confirm') || '';
    if (d.text_changed) pullMessage += modal.getAttribute('data-pull-history') || '';
    if (fields.length) {
      pullMessage += (modal.getAttribute('data-pull-lost') || '%s').replace('%s', fields.map(function (f) { return f.label; }).join(modal.getAttribute('data-list-sep') || ', '));
    }
    pullMessage += modal.getAttribute('data-pull-question') || '';

    var close = function () {
      setPullPrimary(false);
      if (typeof modal.close === 'function') modal.close();
      else modal.removeAttribute('open');
    };
    // ボタンは開くたびに付け直す（前の衝突の server_updated_at を使わない）。
    ['[data-remote-conflict-close]', '[data-remote-conflict-pull]', '[data-remote-conflict-overwrite]'].forEach(function (sel) {
      var b = modal.querySelector(sel);
      var fresh = b.cloneNode(true);
      b.replaceWith(fresh);
    });
    modal.querySelector('[data-remote-conflict-close]').addEventListener('click', close);
    var overwrite = modal.querySelector('[data-remote-conflict-overwrite]');
    overwrite.hidden = action === 'review-takedown' || action === 'review-update';
    overwrite.addEventListener('click', function () {
      close();
      sendArticle(button, id, action, { base_updated_at: d.server_updated_at, base_fingerprint: d.server_fingerprint });
    });
    var pull = modal.querySelector('[data-remote-conflict-pull]');
    function setPullPrimary(primary) {
      pull.classList.toggle('btn-primary', primary);
      pull.classList.toggle('btn-secondary', !primary);
    }
    setPullPrimary(action === 'review-update');
    modal.onclose = function () {
      if (!modal.open) setPullPrimary(false);
    };
    // 変更案では、公開中の記事をこの PC へ取り込めない（公開の権限が要る）ため、「サーバー版を取り込む」を出さない。
    // 公開サーバーの今の記事に対する案として出し直す（上書き）か、閉じるかを選ぶ。
    pull.hidden = isRevision(button);
    pull.addEventListener('click', function () {
      window.sorusConfirm({ message: pullMessage }).then(function (ok) {
        if (!ok || pull.disabled) return;
        pull.disabled = true;
        // 比較後に入力した変更も保存してから取り込む。ローカルの版が変わったら、保存後の差分をもう一度表示する。
        var ready = action === 'review-update' ? ensureSaved() : Promise.resolve(true);
        ready.then(function (saved) {
          if (!saved) return;
          return takeover(function (force) {
            var body = new URLSearchParams({ base_updated_at: d.server_updated_at, base_fingerprint: d.server_fingerprint });
            if (d.local_version) body.set('base_local_version', d.local_version);
            if (force) body.set('force', '1');
            return request('POST', pullLatestURL(id), body);
          });
        }).then(function (data) {
          if (!data) return;
          close();
          reopenWith(data.message || T('js_imported'), 'success', data.edit_url);
        }).catch(function (err) {
          if (err.cancelled) return;
          if (err.data && err.data.code === 'conflict') {
            close();
            showConflict(button, id, action, err.data);
            return;
          }
          if (!reopenIfGone(err)) toast(err.message, 'error');
        }).then(function () { pull.disabled = false; });
      });
    });
    if (typeof modal.showModal === 'function') modal.showModal();
    else modal.setAttribute('open', '');
  }

  // reopenIfGone は、公開サーバーに記事が無いと断られたら（err）、編集画面を開き直す。開くと、もう一度公開するか・公開をやめるかを選べる。
  function reopenIfGone(err) {
    if (!err.data || err.data.code !== 'article_not_found') return false;
    reopenWith(err.message, 'error');
    return true;
  }

  function pullLatestURL(id) { return '/admin/remote/pending/' + encodeURIComponent(id) + '/pull-latest'; }

  var updateButton = document.querySelector('[data-remote-check-update]');
  if (updateButton) {
    var updateBanner = document.getElementById('remote-update-banner');
    var updateID = updateButton.getAttribute('data-remote-check-update');
    function checkRemoteUpdate(openDiff) {
      updateButton.disabled = true;
      request('POST', pullLatestURL(updateID), new URLSearchParams({ check: '1' })).then(function () {
        updateBanner.hidden = true;
        if (openDiff) toast(T('js_remote_no_differences'), 'success');
      }).catch(function (err) {
        var diff = err.data;
        if (diff && diff.code === 'conflict' && diff.changed) {
          updateBanner.hidden = false;
          if (openDiff) showConflict(updateButton, updateID, 'review-update', diff);
        } else if (openDiff) {
          toast(err.message, 'error');
        } else {
          updateBanner.hidden = true;
        }
      }).then(function () { updateButton.disabled = false; });
    }
    updateButton.addEventListener('click', function () { checkRemoteUpdate(true); });
    checkRemoteUpdate(false);
  }

  // 「公開サーバーとの違いを確認する」（届いていない記事の知らせ）。違いの画面を開くだけで、何も送らない（基準を付けない pull-latest は、
  // どちらの記事も変えずに違いを返す）。どちらの内容にするかは、違いの画面で選ぶ。
  var review = document.querySelector('[data-remote-review]');
  if (review) {
    review.addEventListener('click', function () {
      var id = review.getAttribute('data-remote-review');
      review.disabled = true;
      ensureSaved().then(function (saved) {
        if (!saved) return;
        return request('POST', pullLatestURL(id)).then(function (data) {
          toast(data.message || T('js_remote_no_differences'), 'success');
        });
      }).catch(function (err) {
        if (err.data && err.data.code === 'conflict') showConflict(review, id, review.getAttribute('data-remote-review-action'), err.data);
        else if (!reopenIfGone(err)) toast(err.message, 'error');
      }).then(function () { review.disabled = false; });
    });
  }

  document.addEventListener('click', function (e) {
    if (!e.target.closest) return;
    var submit = e.target.closest('[data-remote-submit]');
    if (submit && !submit.disabled) {
      window.sorusConfirmFor(submit).then(function (ok) {
        if (!ok || submit.disabled) return;
        // 新しい記事（記事 ID が空）は、下書きとして保存してから提出する。
        if (!submit.getAttribute('data-remote-submit')) { submitNew(submit); return; }
        // 変更案は保存せずに入力をそのまま送る（この PC の公開中の記事は書き換えない）。
        (isRevision(submit) ? Promise.resolve(true) : ensureSaved()).then(function (saved) {
          if (!saved || submit.disabled) return;
          sendArticle(submit, submit.getAttribute('data-remote-submit'), 'submit', {});
        });
      });
    }
  });

  // --- 編集者: 日時を決めて予約・予約を取り消す（「届いた原稿」と、下の校閲待ち記事の一覧で共通） ---
  // 予約・取り消しが済んだら remote-sync:changed を送り、一覧を読み直させる。data-reload の付いた部品
  // （サーバーで描いた「届いた原稿」の画面）では、画面ごと読み込み直す。
  function changed(source) {
    if (source.closest && source.closest('[data-reload]')) {
      window.location.reload();
      return;
    }
    document.dispatchEvent(new CustomEvent('remote-sync:changed'));
  }

  document.addEventListener('submit', function (e) {
    var form = e.target.closest && e.target.closest('form[data-remote-schedule-form]');
    if (!form) return;
    e.preventDefault();
    var id = form.getAttribute('data-remote-schedule-form');
    var input = form.querySelector('input[name="publish_at"]');
    var button = form.querySelector('button[type="submit"]');
    if (!id || !input || (button && button.disabled)) return;
    // 確認（data-confirm）は管理画面共通の送信の処理（admin.js）が、この処理より先に済ませている。
    // 入力欄の日時は日本時間のまま送り、この PC の sorus が UTC にして公開サーバーへ送る。
    var publishAt = input.value;
    var base = form.getAttribute('data-server-updated-at');
    var title = form.getAttribute('data-remote-article-title');
    if (button) button.disabled = true;
    takeover(function (force) {
      var body = new URLSearchParams();
      body.set('publish_at', publishAt);
      if (base) body.set('base_updated_at', base);
      if (title) body.set('title', title);
      if (force) body.set('force', '1');
      return request('POST', '/admin/remote/pending/' + encodeURIComponent(id) + '/schedule', body);
    }).then(function (data) {
      toast(data.message || T('js_scheduled'), 'success');
      var box = form.closest('details');
      if (box) box.open = false;
      changed(form);
    }).catch(function (err) {
      if (err.cancelled) return;
      if (err.data && err.data.code === 'conflict') { goReview(id, err.message); return; }
      toast(err.message, 'error');
    }).then(function () { if (button) button.disabled = false; });
  });

  document.addEventListener('click', function (e) {
    var button = e.target.closest && e.target.closest('[data-remote-unschedule]');
    if (!button || button.disabled) return;
    var id = button.getAttribute('data-remote-unschedule');
    if (!id) return;
    window.sorusConfirmFor(button).then(function (ok) {
      if (!ok || button.disabled) return;
      var base = button.getAttribute('data-server-updated-at');
      var title = button.getAttribute('data-remote-article-title');
      button.disabled = true;
      takeover(function (force) {
        var body = new URLSearchParams();
        if (base) body.set('base_updated_at', base);
        if (title) body.set('title', title);
        if (force) body.set('force', '1');
        return request('POST', '/admin/remote/scheduled/' + encodeURIComponent(id) + '/unschedule', body);
      }).then(function (data) {
        toast(data.message || T('js_unscheduled'), 'success');
        changed(button);
      }).catch(function (err) {
        if (err.cancelled) return;
        toast(err.message, 'error');
      }).then(function () { button.disabled = false; });
    });
  });

  // --- 編集者: 公開サーバーの校閲待ち記事 ---
  var panel = document.querySelector('[data-remote-pending]');
  if (!panel) return;

  var list = panel.querySelector('[data-remote-pending-list]');
  var countEl = panel.querySelector('[data-remote-pending-count]');
  var statusEl = panel.querySelector('[data-remote-pending-status]');
  var refreshButton = panel.querySelector('[data-remote-pending-refresh]');
  var modal = document.getElementById('remote-sync-modal');
  var modalTitle = document.getElementById('remote-sync-modal-title');
  var modalMeta = document.getElementById('remote-sync-modal-meta');
  var modalExcerpt = document.getElementById('remote-sync-modal-excerpt');
  var modalBody = document.getElementById('remote-sync-modal-body');
  var modalImport = document.getElementById('remote-sync-modal-import');
  var modalPublish = document.getElementById('remote-sync-modal-publish');
  var modalSchedule = document.getElementById('remote-sync-modal-schedule');
  var scheduledBox = panel.querySelector('[data-remote-scheduled]');
  var scheduledList = panel.querySelector('[data-remote-scheduled-list]');
  var scheduledCount = panel.querySelector('[data-remote-scheduled-count]');
  var scheduleTemplate = panel.querySelector('template[data-remote-schedule-template]');
  var articles = [];
  var scheduled = [];
  // schedule は「日時を決めて予約」を出すか（available）と、入力欄の初期値・最小値。予約に対応していない公開サーバーでは
  // 選択肢を出さない（即時公開に切り替えたりはしない）。
  var schedule = {};
  var current = null;
  var localStatusLabels = { draft: T('js_local_draft'), review: T('js_local_review'), published: T('js_local_published'), scheduled: T('js_local_scheduled') };

  function setStatus(text, link) {
    statusEl.textContent = text || '';
    if (link) {
      statusEl.appendChild(document.createTextNode(' '));
      var a = el('a', 'underline', link);
      a.href = link;
      a.target = '_blank';
      a.rel = 'noopener';
      statusEl.appendChild(a);
    }
    statusEl.hidden = !text;
  }

  function metaText(a) {
    var parts = [];
    if (a.author_name) parts.push(T('js_meta_author', a.author_name));
    if (a.category_name) parts.push(T('js_meta_category', a.category_name));
    if (a.updated_at) parts.push(T('js_meta_updated', a.updated_at));
    return parts.join(' / ');
  }

  // setupPicker は「日時を決めて予約」の入力欄 root を記事 a 用にする。
  function setupPicker(root, a) {
    var form = root.querySelector('form[data-remote-schedule-form]');
    if (!form) return;
    form.setAttribute('data-remote-schedule-form', a.id);
    form.setAttribute('data-remote-article-title', a.title || '');
    if (a.server_updated_at) form.setAttribute('data-server-updated-at', a.server_updated_at);
    else form.removeAttribute('data-server-updated-at');
    var confirmText = form.getAttribute('data-confirm-template') || '';
    form.setAttribute('data-confirm', confirmText.replace('%s', a.title || T('js_untitled')));
    var input = form.querySelector('input[name="publish_at"]');
    if (input) {
      input.value = schedule.default || '';
      if (schedule.min) input.min = schedule.min;
    }
  }

  function schedulePicker(a) {
    if (!schedule.available || !scheduleTemplate) return null;
    var frag = scheduleTemplate.content.cloneNode(true);
    setupPicker(frag, a);
    return frag;
  }

  function renderScheduled() {
    if (!scheduledBox) return;
    scheduledList.textContent = '';
    scheduledCount.textContent = String(scheduled.length);
    scheduledBox.hidden = !scheduled.length;
    scheduled.forEach(function (a) {
      var li = el('li', 'flex flex-wrap items-center justify-between gap-2 py-2.5');
      li.setAttribute('data-remote-scheduled-item', a.id);
      var info = el('div', 'min-w-0');
      var line = el('p', 'flex flex-wrap items-center gap-2 text-sm');
      line.appendChild(el('span', 'status-scheduled rounded-full px-2 py-0.5 text-xs font-medium', a.label));
      line.appendChild(el('span', 'font-medium text-neutral-900', a.title || T('js_untitled')));
      info.appendChild(line);
      var meta = metaText({ author_name: a.author_name, category_name: a.category_name });
      if (meta) info.appendChild(el('p', 'text-xs text-neutral-500', meta));
      var cancel = el('button', 'btn btn-secondary btn-sm',
        panel.getAttribute('data-unschedule-label') || T('js_unschedule'));
      cancel.type = 'button';
      cancel.setAttribute('data-remote-unschedule', a.id);
      cancel.setAttribute('data-remote-article-title', a.title || '');
      if (a.server_updated_at) cancel.setAttribute('data-server-updated-at', a.server_updated_at);
      cancel.setAttribute('data-confirm', a.unschedule_confirm || '');
      li.appendChild(info);
      li.appendChild(cancel);
      scheduledList.appendChild(li);
    });
  }

  function renderList() {
    countEl.textContent = String(articles.length);
    list.textContent = '';
    renderScheduled();
    if (!articles.length) {
      setStatus(T('js_no_pending'));
      return;
    }
    articles.forEach(function (a) {
      var li = el('li', 'flex flex-wrap items-center justify-between gap-2 py-2.5');
      li.setAttribute('data-remote-article', a.id);
      var info = el('div', 'min-w-0');
      var title = el('button', 'block max-w-full truncate text-left text-sm font-medium text-neutral-900 hover:underline', a.title || T('js_untitled'));
      title.type = 'button';
      title.addEventListener('click', function () { openModal(a); });
      info.appendChild(title);
      var meta = el('p', 'text-xs text-neutral-500', metaText(a));
      if (a.local_status) {
        meta.appendChild(document.createTextNode(' '));
        meta.appendChild(el('span', 'rounded-full bg-neutral-100 px-2 py-0.5 text-neutral-600', localStatusLabels[a.local_status] || a.local_status));
      }
      info.appendChild(meta);
      var actions = el('div', 'flex shrink-0 flex-wrap items-start gap-2');
      var view = el('button', 'btn btn-secondary btn-sm', T('js_view'));
      view.type = 'button';
      view.addEventListener('click', function () { openModal(a); });
      var importBtn = el('button', 'btn btn-secondary btn-sm', T('js_import_local'));
      importBtn.type = 'button';
      importBtn.addEventListener('click', function () { importArticle(a, importBtn); });
      var publishBtn = el('button', 'btn btn-primary btn-sm', T('js_approve_publish_live'));
      publishBtn.type = 'button';
      publishBtn.addEventListener('click', function () { publishArticle(a, publishBtn); });
      actions.appendChild(view);
      actions.appendChild(importBtn);
      actions.appendChild(publishBtn);
      var picker = schedulePicker(a);
      if (picker) actions.appendChild(picker);
      li.appendChild(info);
      li.appendChild(actions);
      list.appendChild(li);
    });
    setStatus('');
  }

  function load() {
    refreshButton.disabled = true;
    setStatus(T('js_loading'));
    request('GET', '/admin/remote/pending').then(function (data) {
      articles = data.articles || [];
      scheduled = data.scheduled || [];
      schedule = data.schedule || {};
      renderList();
      // 校閲待ちも予約中も無いあいだは、この枠ごと出さない（読み込めなかったときは理由を見せるため出す）。
      panel.hidden = !articles.length && !scheduled.length;
      // ダッシュボードの「AI からの変更案」に、いま読んだ公開サーバーの案を加えて描き直す（サーバーが描いた HTML。読むだけ）。
      var slot = document.querySelector('[data-ai-proposals]');
      if (slot && typeof data.ai_proposals_html === 'string') slot.innerHTML = data.ai_proposals_html;
    }).catch(function (err) {
      countEl.textContent = '-';
      list.textContent = '';
      scheduled = [];
      schedule = {};
      renderScheduled();
      panel.hidden = false;
      setStatus(err.message);
    }).then(function () { refreshButton.disabled = false; });
  }

  function openModal(a) {
    if (!modal) return;
    current = a;
    modalTitle.textContent = a.title || T('js_untitled');
    modalMeta.textContent = metaText(a);
    modalExcerpt.textContent = a.excerpt || '';
    modalExcerpt.hidden = !a.excerpt;
    // html はローカルの sorus が Markdown から生成し、サニタイズ済みのプレビュー。
    modalBody.innerHTML = a.html || '';
    modalImport.disabled = false;
    modalPublish.disabled = false;
    if (modalSchedule) {
      modalSchedule.hidden = !schedule.available;
      var box = modalSchedule.querySelector('details');
      if (box) box.open = false;
      setupPicker(modalSchedule, a);
    }
    if (typeof modal.showModal === 'function') modal.showModal();
    else modal.setAttribute('open', '');
  }

  function closeModal() {
    current = null;
    if (!modal) return;
    if (typeof modal.close === 'function') modal.close();
    else modal.removeAttribute('open');
  }

  function removeArticle(id) {
    articles = articles.filter(function (a) { return a.id !== id; });
    renderList();
  }

  function importArticle(a, button) {
    // この PC に同じ記事があれば、差分を確かめてから上書きできる「届いた原稿」の画面で受け取る。
    if (a.local_status) {
      window.location.href = inboxPreviewURL(a.id);
      return;
    }
    button.disabled = true;
    takeover(function (force) {
      var body = new URLSearchParams();
      if (force) body.set('force', '1');
      return request('POST', '/admin/remote/pending/' + encodeURIComponent(a.id) + '/import', body);
    }).then(function (data) {
      toast(data.message || T('js_imported'), data.images_failed ? 'error' : 'success');
      var done = function () {
        a.local_status = data.status || 'review';
        closeModal();
        renderList();
      };
      if (!data.edit_url) { done(); return; }
      return window.sorusConfirm({ message: T('js_imported_open_editor') }).then(function (open) {
        if (open) {
          window.location.href = data.edit_url;
          return;
        }
        done();
      });
    }).catch(function (err) {
      if (err.cancelled) return;
      if (err.data && err.data.need_confirm) {
        window.location.href = inboxPreviewURL(a.id);
        return;
      }
      toast(err.message, 'error');
    }).then(function () { button.disabled = false; });
  }

  function publishArticle(a, button) {
    window.sorusConfirm({ message: T('js_publish_remote_confirm', a.title || T('js_untitled')) }).then(function (ok) {
      if (!ok || button.disabled) return;
      button.disabled = true;
      takeover(function (force) {
        var body = new URLSearchParams();
        if (a.server_updated_at) body.set('base_updated_at', a.server_updated_at);
        if (a.title) body.set('title', a.title);
        if (force) body.set('force', '1');
        return request('POST', '/admin/remote/pending/' + encodeURIComponent(a.id) + '/publish', body);
      }).then(function (data) {
        toast(data.message || T('js_published'), 'success');
        closeModal();
        removeArticle(a.id);
        if (data.url) setStatus(T('js_published_colon'), data.url);
      }).catch(function (err) {
        if (err.cancelled) return;
        if (err.data && err.data.code === 'conflict') { goReview(a.id, err.message); return; }
        toast(err.message, 'error');
      }).then(function () { button.disabled = false; });
    });
  }

  refreshButton.addEventListener('click', load);
  document.addEventListener('remote-sync:changed', function () {
    closeModal();
    load();
  });
  if (modal) {
    modal.querySelectorAll('[data-remote-modal-close]').forEach(function (b) { b.addEventListener('click', closeModal); });
    modalImport.addEventListener('click', function () { if (current) importArticle(current, modalImport); });
    modalPublish.addEventListener('click', function () { if (current) publishArticle(current, modalPublish); });
  }
  load();
})();
