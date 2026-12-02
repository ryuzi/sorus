(function () {
  'use strict';

  const setup = document.getElementById('mcp-setup');
  const snippetTarget = document.querySelector('[data-mcp-url-switch]');
  let snippetToken = snippetTarget?.dataset.localToken;

  function replaceSnippetToken(previous, next) {
    setup.querySelectorAll('[data-mcp-auth]').forEach(function (field) {
      field.textContent = field.textContent.replace('Bearer ' + previous, 'Bearer ' + next);
    });
  }

  function updateSnippets() {
    const remote = snippetTarget.querySelector('input:checked').value === 'remote';
    const url = remote ? snippetTarget.dataset.remoteUrl : snippetTarget.dataset.localUrl;
    const token = remote ? snippetTarget.dataset.remoteToken : snippetTarget.dataset.localToken;
    setup.querySelectorAll('[data-mcp-url]').forEach(function (field) {
      field.textContent = url;
    });
    replaceSnippetToken(snippetToken, token);
    snippetToken = token;
    snippetTarget.querySelector('[data-mcp-target-note]').hidden = !remote;
  }

  if (snippetTarget) {
    snippetTarget.addEventListener('change', updateSnippets);
    updateSnippets();
  }

  function setupTokenDialog(dialog, input) {
    const status = dialog.querySelector('[data-copy-status]');
    dialog.addEventListener('click', async function (event) {
      if (!event.target.closest('[data-copy-target]')) return;
      event.stopPropagation();
      try {
        await navigator.clipboard.writeText(input.value);
      } catch (_) {
        input.select();
        let copied = false;
        try { copied = document.execCommand('copy'); } catch (_) { /* 留まった選択範囲を手動でコピーできる。 */ }
        if (!copied) {
          status.textContent = status.dataset.copyFailed;
          return;
        }
      }
      status.textContent = status.dataset.copied;
    });
    dialog.addEventListener('close', function () {
      input.value = '';
      input.removeAttribute('value');
      status.textContent = '';
    });
  }

  const localDialog = document.getElementById('new-token-dialog');
  if (typeof localDialog?.showModal === 'function') {
    const result = document.getElementById('new-token');
    const input = document.getElementById('new-token-value');
    const token = input.value;
    setupTokenDialog(localDialog, input);
    localDialog.addEventListener('close', function () {
      const placeholder = setup.dataset.tokenPlaceholder;
      if (snippetTarget) {
        snippetTarget.dataset.localToken = placeholder;
        updateSnippets();
      } else {
        replaceSnippetToken(token, placeholder);
      }
      result.remove();
    }, { once: true });
    localDialog.prepend(result);
    result.classList.remove('mb-6', 'rounded-xl', 'border');
    localDialog.showModal();
    result.querySelector('[data-copy-target]').focus();
  }

  document.querySelector('a[href="#mcp-developer"]')?.addEventListener('click', function () {
    document.getElementById('mcp-developer').open = true;
  });

  const root = document.querySelector('[data-remote-mcp]');
  if (!root) return;

  const errorBox = document.getElementById('remote-mcp-error');
  const genericError = root.dataset.errGeneric;

  function showError(message) {
    errorBox.textContent = message;
    errorBox.hidden = !message;
  }

  async function post(url, body) {
    showError('');
    const response = await fetch(url, {
      method: 'POST',
      credentials: 'same-origin',
      headers: { Accept: 'application/json', 'X-CSRF-Token': window.cmsCSRFToken() },
      body: body
    });
    const data = await response.json().catch(function () { return {}; });
    if (!response.ok) throw new Error(data.message || genericError);
    return data;
  }

  const codeButton = document.getElementById('remote-mcp-login-code-btn');
  if (codeButton) {
    codeButton.addEventListener('click', async function () {
      codeButton.disabled = true;
      try {
        const data = await post('/admin/settings/mcp/remote/login-code');
        document.getElementById('remote-mcp-login-code-value').value = data.code;
        document.getElementById('remote-mcp-login-code-box').hidden = false;
      } catch (error) {
        showError(error.message || genericError);
      } finally {
        codeButton.disabled = false;
      }
    });
  }

  const remoteForm = document.getElementById('remote-token-form');
  if (remoteForm) {
    const dialog = document.getElementById('remote-new-token');
    const input = document.getElementById('remote-new-token-value');
    const issueButton = remoteForm.querySelector('button[type="submit"]');
    setupTokenDialog(dialog, input);
    remoteForm.addEventListener('submit', async function (event) {
      event.preventDefault();
      if (issueButton.disabled) return;
      issueButton.disabled = true;
      try {
        const data = await post(remoteForm.action, new URLSearchParams(new FormData(remoteForm)));
        if (!data.token) throw new Error(genericError);
        input.value = data.token;
        dialog.showModal();
        dialog.querySelector('[data-copy-target]').focus();
        remoteForm.reset();
      } catch (error) {
        showError(error.message || genericError);
      } finally {
        issueButton.disabled = false;
      }
    });
  }

  root.addEventListener('click', async function (event) {
    const button = event.target.closest('[data-remote-token-revoke], [data-remote-oauth-revoke]');
    if (!button || button.disabled) return;
    if (!await window.sorusConfirm({ message: button.dataset.confirm, danger: true })) return;

    const tokenID = button.dataset.remoteTokenRevoke;
    const path = tokenID ? 'tokens/' + encodeURIComponent(tokenID) : 'oauth/' + encodeURIComponent(button.dataset.remoteOauthRevoke);
    button.disabled = true;
    try {
      await post('/admin/settings/mcp/remote/' + path + '/revoke');
      button.closest('tr').remove();
    } catch (error) {
      button.disabled = false;
      showError(error.message || genericError);
    }
  });
})();
