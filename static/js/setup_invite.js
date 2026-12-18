(() => {
  'use strict';

  const picker = document.getElementById('setup-mode-picker');
  if (!picker) return;

  const createForm = document.getElementById('setup-form');
  const inviteForm = document.getElementById('setup-invite-form');
  const code = document.getElementById('setup-invite-code');
  const preview = document.getElementById('setup-invite-preview');
  const warning = preview.querySelector('p');
  const details = preview.querySelector('[data-preview-details]');
  const server = preview.querySelector('[data-preview-server]');
  const name = preview.querySelector('[data-preview-name]');
  const role = preview.querySelector('[data-preview-role]');

  for (const choice of picker.querySelectorAll('[data-setup-choose]')) {
    choice.addEventListener('click', () => {
      const create = choice.dataset.setupChoose === 'create';
      picker.hidden = true;
      createForm.hidden = !create;
      inviteForm.hidden = create;
      (create ? document.getElementById('display_name') : code).focus();
    });
  }

  for (const back of document.querySelectorAll('[data-setup-back]')) {
    back.hidden = false;
    back.addEventListener('click', () => {
      const mode = createForm.hidden ? 'invite' : 'create';
      createForm.hidden = true;
      inviteForm.hidden = true;
      picker.hidden = false;
      picker.querySelector(`[data-setup-choose="${mode}"]`).focus();
    });
  }

  const prefix = 'sorus-invite:';
  const base64url = /^[A-Za-z0-9_-]+$/;
  const utf8 = new TextDecoder('utf-8', { fatal: true });

  function decodeJSON(encoded) {
    if (!base64url.test(encoded)) throw new Error();
    const binary = atob(encoded.replace(/-/g, '+').replace(/_/g, '/'));
    return JSON.parse(utf8.decode(Uint8Array.from(binary, char => char.charCodeAt(0))));
  }

  // The preview reads claims locally. The setup submission validates the invitation.
  function decodeInvite(value) {
    if (!value.startsWith(prefix) || value.length > 8192) throw new Error();
    const invite = decodeJSON(value.slice(prefix.length));
    if (invite?.v !== 1 || typeof invite.url !== 'string' || typeof invite.token !== 'string') {
      throw new Error();
    }
    const rawURL = invite.url.trim();
    if (!/^https?:\/\/[^/]/i.test(rawURL) || /[?#\\]/.test(rawURL)) throw new Error();
    const url = new URL(rawURL);
    const loopback = /^(localhost|127(?:\.\d{1,3}){3}|\[::1\]|\[::ffff:7f[0-9a-f]{2}:[0-9a-f]{1,4}\])$/.test(url.hostname);
    if (url.username || url.password || (url.protocol === 'http:' && !loopback)) throw new Error();

    const token = invite.token.trim().split('.');
    if (token.length !== 3 || !token.every(part => base64url.test(part))) throw new Error();
    const claims = decodeJSON(token[1]);
    if (typeof claims?.sub !== 'string' || !claims.sub.trim() ||
        !['writer', 'editor', 'admin'].includes(claims.role) ||
        !Number.isSafeInteger(claims.exp) || claims.exp <= 0) {
      throw new Error();
    }
    return { host: url.host, claims };
  }

  function updatePreview() {
    const value = code.value.replace(/\s/g, '');
    let message = '';
    let invite;
    if (value) {
      try {
        invite = decodeInvite(value);
        if (Math.floor(Date.now() / 1000) >= invite.claims.exp) message = preview.dataset.expired;
      } catch {
        message = preview.dataset.invalid;
      }
    }

    details.hidden = !invite || Boolean(message);
    warning.hidden = !message;
    warning.textContent = message;
    if (!details.hidden) {
      server.textContent = invite.host;
      name.textContent = invite.claims.sub;
      role.textContent = preview.dataset[invite.claims.role];
    }
  }

  code.addEventListener('input', updatePreview);
  code.addEventListener('paste', () => requestAnimationFrame(updatePreview));
  updatePreview();
})();
