// サイト構成の画面（templates/admin/settings_structure.html）のスクリプト。
(function () {
  'use strict';
  let form = document.getElementById('structure-form');
  let pending = false;
  let saving = false;
  const tabs = ['menu', 'footer', 'front'];
  const storageKey = 'sorus-structure-tab';
  const rowSelector = '[data-structure-row], [data-section-row]';

  function initialTab() {
    const hash = window.location.hash.slice(1);
    if (tabs.includes(hash)) return hash;
    try {
      const stored = sessionStorage.getItem(storageKey);
      if (tabs.includes(stored)) return stored;
    } catch (_) {}
    return 'menu';
  }
  let activeTab = initialTab();

  function selectTab(name, remember) {
    activeTab = name;
    for (const tab of form.querySelectorAll('[role="tab"]')) {
      const panel = document.getElementById(tab.getAttribute('aria-controls'));
      const selected = panel.dataset.structurePanel === name;
      tab.setAttribute('aria-selected', String(selected));
      tab.tabIndex = selected ? 0 : -1;
      panel.hidden = !selected;
    }
    if (remember) {
      history.replaceState(history.state, '', '#' + name);
      try { sessionStorage.setItem(storageKey, name); } catch (_) {}
    }
  }

  function beforeUnload(event) {
    if (saving) return;
    event.preventDefault();
    event.returnValue = '';
  }

  function setDirty(dirty) {
    form.querySelector('#structure-unsaved-save').hidden = !dirty;
    if (dirty) window.addEventListener('beforeunload', beforeUnload);
    else window.removeEventListener('beforeunload', beforeUnload);
  }

  function syncGallery(row, type) {
    const preview = row.querySelector('[data-section-gallery-preview]');
    const tagInput = row.querySelector('[name="section_tag"]');
    const limitInput = row.querySelector('[name="section_limit"]');
    const status = preview.querySelector('[role="status"]');
    const thumbs = preview.querySelector('ul');
    let request;
    let timer;

    async function refresh() {
      clearTimeout(timer);
      if (request) request.abort();
      if (!row.isConnected || type.value !== 'gallery') return;
      const tag = tagInput.value.trim();
      const limit = Math.min(Number(limitInput.max), Math.max(1, Number(limitInput.value) || 6));
      thumbs.replaceChildren();
      thumbs.hidden = true;
      status.textContent = preview.dataset[tag ? 'textLoading' : 'textOff'];
      if (!tag) return;
      const controller = request = new AbortController();
      const params = new URLSearchParams({ tag, per_page: limit });
      try {
        const res = await fetch('/admin/api/media?' + params, {
          headers: { 'Accept': 'application/json' }, credentials: 'same-origin', signal: controller.signal
        });
        if (!res.ok) throw new Error('HTTP ' + res.status);
        const data = await res.json();
        if (controller.signal.aborted || !row.isConnected) return;
        status.textContent = data.total > 0
          ? preview.dataset.textCount.replace('{n}', String(data.total)).replace('{m}', String(limit))
          : preview.dataset.textEmpty;
        for (const item of (data.items || []).slice(0, limit)) {
          const src = item.thumbnail_url || item.url;
          if (!src) continue;
          const li = document.createElement('li');
          li.className = 'aspect-square overflow-hidden rounded-md bg-neutral-200';
          const img = document.createElement('img');
          img.className = 'h-full w-full object-cover';
          img.src = src;
          img.alt = item.alt || '';
          img.loading = 'lazy';
          li.append(img);
          thumbs.append(li);
        }
        thumbs.hidden = !thumbs.childElementCount;
      } catch (_) {
        if (!controller.signal.aborted && row.isConnected) status.textContent = preview.dataset.textError;
      }
    }
    function scheduleRefresh() {
      clearTimeout(timer);
      if (request) request.abort();
      timer = setTimeout(refresh, 300);
    }
    preview.hidden = false;
    tagInput.addEventListener('input', scheduleRefresh);
    limitInput.addEventListener('input', scheduleRefresh);
    type.addEventListener('change', refresh);
    refresh();
  }

  function bindSection(row) {
    const type = row.querySelector('[data-section-type]');
    const layout = row.querySelector('[name="section_layout"]');
    const linkLabel = row.querySelector('[data-hero-text]');
    const linkInput = row.querySelector('[name="section_link_label"]');
    function sync() {
      const kind = type.value;
      const hero = kind === 'hero';
      for (const el of row.querySelectorAll('[data-section-show-for]')) {
        el.hidden = !el.dataset.sectionShowFor.split(' ').includes(kind);
      }
      linkLabel.textContent = hero ? linkLabel.dataset.heroText : linkLabel.dataset.galleryText;
      linkInput.placeholder = hero ? linkInput.dataset.heroPlaceholder : linkInput.dataset.galleryPlaceholder;
      layout.value = kind === 'gallery' ? layout.value || 'justified' : '';
    }
    type.addEventListener('change', sync);
    sync();
    syncGallery(row, type);

    const pages = row.querySelector('[name="section_pages"]');
    const tag = row.querySelector('[name="section_tag"]');
    row.addEventListener('click', function (event) {
      const chip = event.target.closest('[data-section-page-chip], [data-section-tag-chip]');
      if (!chip) return;
      const slug = chip.dataset.sectionPageChip;
      const input = slug ? pages : tag;
      const slugs = pages.value.split(',').map(part => part.trim()).filter(Boolean);
      if (slug && !slugs.includes(slug)) slugs.push(slug);
      const next = slug ? slugs.join(', ') : chip.dataset.sectionTagChip;
      if (next !== input.value) {
        input.value = next;
        input.dispatchEvent(new Event('input', { bubbles: true }));
      }
      input.focus();
    });
  }

  function bindForm() {
    const tabBar = form.querySelector('#structure-tabs');
    for (const tab of tabBar.querySelectorAll('[role="tab"]')) {
      const panel = document.getElementById(tab.getAttribute('aria-controls'));
      const name = panel.dataset.structurePanel;
      panel.setAttribute('role', 'tabpanel');
      panel.setAttribute('aria-labelledby', tab.id);
      tab.addEventListener('click', () => selectTab(name, true));
      tab.addEventListener('keydown', function (event) {
        const i = tabs.indexOf(name);
        let next;
        switch (event.key) {
          case 'ArrowRight': next = tabs[(i + 1) % tabs.length]; break;
          case 'ArrowLeft': next = tabs[(i + tabs.length - 1) % tabs.length]; break;
          case 'Home': next = tabs[0]; break;
          case 'End': next = tabs[tabs.length - 1]; break;
          default: return;
        }
        event.preventDefault();
        selectTab(next, true);
        document.getElementById('structure-tab-' + next).focus();
      });
    }
    selectTab(activeTab, tabs.includes(window.location.hash.slice(1)));
    tabBar.hidden = false;
    let validating = false;
    form.addEventListener('invalid', function (event) {
      if (validating) return;
      validating = true;
      setTimeout(() => { validating = false; }, 0);
      const panel = event.target.closest('[data-structure-panel]');
      if (panel && panel.hidden) selectTab(panel.dataset.structurePanel, true);
    }, true);

    for (const row of form.querySelectorAll('[data-structure-row]')) {
      const type = row.querySelector('[data-structure-type]');
      function sync() {
        for (const el of row.querySelectorAll('[data-show-for]')) el.hidden = el.dataset.showFor !== type.value;
      }
      type.addEventListener('change', sync);
      sync();
    }
    form.querySelectorAll('[data-section-row]').forEach(bindSection);
    const unsavedNotice = document.getElementById('structure-unsaved');
    if (unsavedNotice) unsavedNotice.hidden = true;
    setDirty(form.dataset.unsaved === 'true');
    form.addEventListener('input', () => setDirty(true));
    form.addEventListener('change', () => setDirty(true));
    form.addEventListener('submit', submit);
  }

  function hasRowInput(scope) {
    return Array.from(scope.querySelectorAll('input:not([type="hidden"]), select:not([data-structure-type]):not([data-section-type])')).some(input => {
      const value = input.value.trim();
      if (input.name === 'section_limit') return Number(value) !== 0;
      if (input.name === 'section_layout') return value !== '' && value !== 'justified';
      return value !== '';
    });
  }

  // The server numbers rows in document order, including the children under each parent.
  function operationTarget(button) {
    const panel = button.closest('[data-structure-panel]');
    const rows = Array.from(panel.querySelectorAll(rowSelector));
    const [action, rawIndex] = button.value.split(':');
    const op = action.replace(/^(footer|section)-/, '');
    const index = Number(rawIndex);
    const row = rows[index];
    const item = row && row.closest('[data-structure-item]');
    const group = item && Array.from(item.querySelectorAll(rowSelector));
    const parent = group && row === group[0];
    let next = index;
    switch (op) {
      case 'add': next = rows.length; break;
      case 'child': next = index + group.length; break;
      case 'up': next = parent ? rows.indexOf(item.previousElementSibling.querySelector(rowSelector)) : index - 1; break;
      case 'down': next = parent ? index + item.nextElementSibling.querySelectorAll(rowSelector).length : index + 1; break;
      case 'outdent': next = rows.indexOf(group[group.length - 1]); break;
    }
    return { panel: panel.id, next, op, action, deleteScope: parent ? item : row };
  }

  function restoreFocus(target) {
    const panel = document.getElementById(target.panel);
    if (panel.hidden) return;
    const rows = panel.querySelectorAll(rowSelector);
    const row = rows[Math.min(target.next, rows.length - 1)];
    let focus;
    if (row) {
      const opposite = { up: 'down', down: 'up', indent: 'outdent', outdent: 'indent' }[target.op];
      if (opposite) {
        focus = row.querySelector('button[value^="' + target.action + ':"]:not(:disabled)');
        if (!focus) {
          const reverse = target.action.slice(0, -target.op.length) + opposite;
          focus = row.querySelector('button[value^="' + reverse + ':"]:not(:disabled)');
        }
      }
      if (!focus) {
        focus = Array.from(row.querySelectorAll('input:not([type="hidden"])')).find(input => !input.closest('[hidden]'));
        if (row.matches('[data-structure-row]')) focus = row.querySelector('input[name$="_label"]');
        if (!focus) focus = row.querySelector('select');
      }
    }
    if (!focus) focus = panel.querySelector('button[name="op"]') || form.querySelector('#structure-save');
    focus.style.scrollMarginBottom = form.querySelector('#structure-save-bar').offsetHeight + 8 + 'px';
    focus.focus({ preventScroll: true });
    focus.scrollIntoView({ block: 'nearest' });
  }

  async function submit(event) {
    const button = event.submitter;
    if (pending) {
      event.preventDefault();
      return;
    }
    if (!button || !button.matches('button[type="submit"][name="op"]') || button.value === 'save') {
      saving = true;
      return;
    }
    event.preventDefault();
    pending = true;
    const previous = form;
    try {
      const target = operationTarget(button);
      if (target.op === 'delete' && hasRowInput(target.deleteScope)) {
        const message = form.dataset.deleteConfirm;
        const confirmed = await window.sorusConfirm({ message, okLabel: button.textContent.trim(), danger: true });
        if (!confirmed) return;
      }
      const body = new FormData(form);
      body.set('op', button.value);
      // Keep the submitted snapshot intact until the replacement is ready.
      previous.inert = true;
      const response = await fetch(form.getAttribute('action'), { method: 'POST', body, credentials: 'same-origin' });
      if (!response.ok) throw new Error('HTTP ' + response.status);
      const documentUpdate = new DOMParser().parseFromString(await response.text(), 'text/html');
      const replacement = documentUpdate.getElementById('structure-form');
      const notices = documentUpdate.getElementById('structure-notices');
      if (!replacement || !notices) throw new Error('Missing structure form');
      const x = window.scrollX;
      const y = window.scrollY;
      document.getElementById('structure-notices').replaceWith(notices);
      previous.replaceWith(replacement);
      form = replacement;
      bindForm();
      window.scrollTo(x, y);
      restoreFocus(target);
    } catch (_) {
      if (window.cmsToast) window.cmsToast(form.dataset.updateError, 'error');
      else form.querySelector('#structure-update-error').hidden = false;
    } finally {
      previous.inert = false;
      pending = false;
      if (document.activeElement === document.body && button.isConnected) button.focus({ preventScroll: true });
    }
  }

  window.addEventListener('pageshow', () => { saving = false; });
  window.addEventListener('hashchange', function () {
    const name = window.location.hash.slice(1);
    if (tabs.includes(name)) selectTab(name, true);
  });
  bindForm();
})();
