// MongoView UI behaviours. Loaded in <head> without defer so the theme and sidebar state are applied before
// first paint; everything else is wired with event delegation once the DOM is ready.
(() => {
  'use strict';

  // ---- theme (runs immediately) ----
  const THEME_KEY = 'mv-theme';
  const THEMES = ['light', 'dark', 'system'];
  const darkMedia = window.matchMedia('(prefers-color-scheme: dark)');

  function themePref() {
    try {
      const v = localStorage.getItem(THEME_KEY);
      if (v === 'light' || v === 'dark') return v;
    } catch { /* storage unavailable (privacy mode) */ }
    return 'system';
  }

  function applyTheme() {
    const p = themePref();
    document.documentElement.classList.toggle('dark', p === 'dark' || (p === 'system' && darkMedia.matches));
    document.querySelectorAll('[data-theme-icon]').forEach((el) => el.classList.toggle('hidden', el.dataset.themeIcon !== p));
    document.querySelectorAll('[data-theme-toggle]').forEach((el) => { el.title = 'Theme: ' + p; });
  }

  applyTheme();
  darkMedia.addEventListener('change', applyTheme);

  // ---- desktop sidebar rail (runs immediately) ----
  const RAIL_KEY = 'mv-sidebar';
  try {
    if (localStorage.getItem(RAIL_KEY) === 'collapsed') document.documentElement.classList.add('sidebar-collapsed');
  } catch { /* storage unavailable */ }

  const $ = (sel, root = document) => (sel ? root.querySelector(sel) : null);

  // ---- JSON: formatting (number/string literals kept verbatim so 64-bit ints never lose precision) ----
  const RE_STR = /"(?:[^"\\\u0000-\u001f]|\\(?:["\\/bfnrt]|u[0-9a-fA-F]{4}))*"/y;
  const RE_NUM = /-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?/y;
  const RE_LIT = /true|false|null/y;

  function formatJSON(src) {
    let i = 0;
    const fail = () => { throw new SyntaxError('invalid JSON at ' + i); };
    const ws = () => { while (i < src.length && ' \t\n\r'.includes(src[i])) i++; };
    const tok = (re) => {
      re.lastIndex = i;
      const m = re.exec(src);
      if (!m) fail();
      i = re.lastIndex;
      return m[0];
    };
    const value = (ind) => {
      ws();
      const c = src[i];
      if (c === '{' || c === '[') {
        const close = c === '{' ? '}' : ']';
        i++;
        ws();
        if (src[i] === close) { i++; return c + close; }
        const inner = ind + '  ';
        const parts = [];
        for (;;) {
          ws();
          let key = '';
          if (c === '{') {
            key = tok(RE_STR) + ': ';
            ws();
            if (src[i++] !== ':') fail();
          }
          parts.push(inner + key + value(inner));
          ws();
          const d = src[i++];
          if (d === close) break;
          if (d !== ',') fail();
        }
        return c + '\n' + parts.join(',\n') + '\n' + ind + close;
      }
      if (c === '"') return tok(RE_STR);
      if (c === 't' || c === 'f' || c === 'n') return tok(RE_LIT);
      return tok(RE_NUM);
    };
    const out = value('');
    ws();
    if (i !== src.length) fail();
    return out;
  }

  // ---- JSON: highlighting (DOM nodes + textContent only; user data never touches innerHTML) ----
  const RE_TOKEN = /("(?:[^"\\]|\\.)*")(\s*:)?|(-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?)|\b(true|false|null)\b|([{}[\],])/g;
  const TOKEN_CLASS = {
    key: 'text-accent',
    string: 'text-fg',
    number: 'text-info',
    literal: 'text-warning',
    punct: 'text-faint',
    codeString: 'text-success',
  };

  function paint(pre, re, token) {
    const text = pre.textContent;
    if (text.length > 500000) return;
    const frag = document.createDocumentFragment();
    const span = (cls, s) => {
      const el = document.createElement('span');
      el.className = TOKEN_CLASS[cls];
      el.textContent = s;
      frag.append(el);
    };
    let last = 0;
    for (const m of text.matchAll(re)) {
      if (m.index > last) frag.append(text.slice(last, m.index));
      token(m, span);
      last = m.index + m[0].length;
    }
    if (last < text.length) frag.append(text.slice(last));
    pre.replaceChildren(frag);
  }

  function highlight(pre) {
    paint(pre, RE_TOKEN, (m, span) => {
      if (m[1] !== undefined) {
        span(m[2] ? 'key' : 'string', m[1]);
        if (m[2]) span('punct', m[2]);
      } else if (m[3] !== undefined) span('number', m[3]);
      else if (m[4] !== undefined) span('literal', m[4]);
      else span('punct', m[5]);
    });
  }

  // ---- exported driver code: comments, strings, numbers and common keywords ----
  const RE_CODE = /((?:\/\/|#)[^\n]*)|("(?:[^"\\\n]|\\.)*"|'(?:[^'\\\n]|\\.)*'|`[^`]*`)|\b(\d+(?:\.\d+)?)\b|\b(async|await|class|const|def|for|func|function|if|import|from|new|package|public|return|static|try|using|var|void|true|false|null|nil|None|True|False)\b/g;

  function highlightCode(pre) {
    paint(pre, RE_CODE, (m, span) => {
      span(m[1] !== undefined ? 'punct' : m[2] !== undefined ? 'codeString' : m[3] !== undefined ? 'number' : 'key', m[0]);
    });
  }

  // ---- small helpers ----
  function isEditable(el) {
    return !!el && (el.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName));
  }

  function grow(t) {
    if (t.offsetParent === null) return; // hidden (e.g. closed dialog): scrollHeight would be 0
    t.style.height = 'auto';
    t.style.height = Math.min(t.scrollHeight + 2, window.innerHeight * 0.7) + 'px';
  }

  // execCommand keeps the native undo stack; setRangeText is the fallback.
  function insertAt(t, text) {
    t.focus();
    if (!document.execCommand('insertText', false, text)) {
      t.setRangeText(text, t.selectionStart, t.selectionEnd, 'end');
      t.dispatchEvent(new Event('input', { bubbles: true }));
    }
  }

  function showTip(anchor, text) {
    const r = anchor.getBoundingClientRect();
    const tip = document.createElement('div');
    tip.textContent = text;
    tip.setAttribute('role', 'status');
    tip.className = 'pointer-events-none fixed z-[60] -translate-x-1/2 rounded-md bg-fg px-2 py-1 text-xs font-medium text-bg shadow-md';
    tip.style.left = r.left + r.width / 2 + 'px';
    tip.style.top = Math.max(4, r.top - 32) + 'px';
    (anchor.closest('dialog[open]') || document.body).append(tip);
    setTimeout(() => tip.remove(), 1200);
  }

  async function copyText(text, anchor) {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      return;
    }
    // Plain-HTTP deployments have no async clipboard API.
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.setAttribute('readonly', '');
    ta.className = 'fixed top-0 -left-[9999px] opacity-0';
    (anchor.closest('dialog[open]') || document.body).append(ta);
    ta.select();
    const ok = document.execCommand('copy');
    ta.remove();
    if (!ok) throw new Error('copy failed');
  }

  // A dialog form that saves "what is in the editor now" copies it over when the dialog opens.
  function fillFrom(form) {
    const source = $(form.dataset.fillFrom);
    if (!source) return;
    form.querySelectorAll('input[type=hidden], textarea').forEach((field) => {
      const current = source.elements.namedItem(field.name);
      if (current) field.value = current.value;
    });
  }

  // ---- confirm dialog ----
  const confirmed = new WeakSet();
  let confirmUI = null;
  let pending = null;

  function confirmDialog() {
    if (confirmUI) return confirmUI;
    const d = document.createElement('dialog');
    d.className = 'dialog-panel max-w-md';
    d.innerHTML =
      '<div class="p-6">' +
      '<h2 class="text-base font-semibold tracking-tight" data-c-title></h2>' +
      '<p class="mt-2 text-sm text-muted" data-c-sub></p>' +
      '<div class="mt-5" data-c-wrap>' +
      '<label class="label" for="mv-confirm-input">Type <code class="code rounded bg-bg-subtle px-1 py-0.5 break-all" data-c-name></code> to confirm</label>' +
      '<input id="mv-confirm-input" class="input font-mono" autocomplete="off" spellcheck="false" data-c-input>' +
      '</div></div>' +
      '<div class="flex justify-end gap-2 rounded-b-2xl border-t border-border bg-bg-subtle px-6 py-4">' +
      '<button type="button" class="btn btn-secondary" data-c-cancel>Cancel</button>' +
      '<button type="button" class="btn btn-primary" data-c-ok>Confirm</button>' +
      '</div>';
    document.body.append(d);
    const ui = {
      d,
      title: $('[data-c-title]', d),
      sub: $('[data-c-sub]', d),
      wrap: $('[data-c-wrap]', d),
      name: $('[data-c-name]', d),
      input: $('[data-c-input]', d),
      ok: $('[data-c-ok]', d),
    };
    ui.input.addEventListener('input', () => { ui.ok.disabled = ui.input.value !== ui.name.textContent; });
    ui.input.addEventListener('keydown', (e) => {
      if (e.key === 'Enter') { e.preventDefault(); ui.ok.click(); }
    });
    $('[data-c-cancel]', d).addEventListener('click', () => d.close());
    d.addEventListener('close', () => { pending = null; });
    ui.ok.addEventListener('click', () => {
      if (ui.ok.disabled || !pending) return;
      const { form, submitter } = pending;
      d.close();
      confirmed.add(form);
      try {
        form.requestSubmit(submitter && submitter.form === form ? submitter : undefined);
      } finally {
        confirmed.delete(form);
      }
    });
    confirmUI = ui;
    return ui;
  }

  function askConfirm(form, submitter, source) {
    const ui = confirmDialog();
    const danger = source.hasAttribute('data-confirm-danger');
    const need = source.dataset.confirmInput || '';
    ui.title.textContent = source.dataset.confirm;
    const detail = source.dataset.confirmDetail || '';
    ui.sub.textContent = detail;
    ui.sub.hidden = !detail;
    ui.wrap.hidden = !need;
    ui.name.textContent = need;
    ui.input.value = '';
    ui.ok.className = 'btn ' + (danger ? 'btn-danger' : 'btn-primary');
    const label = submitter ? submitter.textContent.trim() : '';
    ui.ok.textContent = label && label.length <= 32 ? label : 'Confirm';
    ui.ok.disabled = !!need;
    pending = { form, submitter };
    ui.d.showModal();
    (need ? ui.input : ui.ok).focus();
  }

  document.addEventListener('submit', (e) => {
    const form = e.target;
    if (!(form instanceof HTMLFormElement) || confirmed.has(form)) return;
    const source = e.submitter && e.submitter.dataset.confirm ? e.submitter : form.dataset.confirm ? form : null;
    if (!source) return;
    e.preventDefault();
    askConfirm(form, e.submitter, source);
  });

  // ---- form[data-loading]: busy submitter + optional skeleton veil (registered after confirm so prevented submits are skipped) ----
  document.addEventListener('submit', (e) => {
    const form = e.target;
    if (!(form instanceof HTMLFormElement) || !form.hasAttribute('data-loading')) return;
    if (form.dataset.busy) { e.preventDefault(); return; } // already submitting: swallow double submits
    if (e.defaultPrevented) return;
    form.dataset.busy = '1';
    // The submitter stays enabled: disabling it now would drop its name/value from the submitted data.
    const btn = e.submitter || form.querySelector('button[type=submit], button:not([type])');
    if (btn) btn.setAttribute('aria-busy', 'true');
    const target = $(form.dataset.loadingTarget);
    if (target) target.classList.add('is-loading');
  });

  // Pages restored from the back/forward cache must not keep a stuck busy state.
  window.addEventListener('pageshow', (e) => {
    if (!e.persisted) return;
    document.querySelectorAll('form[data-busy]').forEach((f) => delete f.dataset.busy);
    document.querySelectorAll('[aria-busy="true"]').forEach((b) => b.removeAttribute('aria-busy'));
    document.querySelectorAll('.is-loading').forEach((n) => n.classList.remove('is-loading'));
  });

  // ---- sidebar drawer ----
  function setSidebar(open) {
    const aside = $('[data-sidebar]');
    if (!aside) return;
    aside.classList.toggle('-translate-x-full', !open);
    const overlay = $('[data-sidebar-overlay]');
    if (overlay) overlay.classList.toggle('hidden', !open);
    document.body.classList.toggle('overflow-hidden', open);
  }
  const desktop = window.matchMedia('(min-width: 1024px)');
  desktop.addEventListener('change', () => setSidebar(false));

  // ---- desktop icon rail ----
  function syncRailButtons() {
    const on = document.documentElement.classList.contains('sidebar-collapsed');
    document.querySelectorAll('[data-sidebar-collapse]').forEach((b) => {
      const label = on ? 'Expand sidebar' : 'Collapse sidebar';
      b.setAttribute('aria-label', label);
      b.setAttribute('aria-pressed', String(on));
      b.title = label;
    });
  }

  function setRail(collapsed) {
    document.documentElement.classList.toggle('sidebar-collapsed', collapsed);
    try {
      if (collapsed) localStorage.setItem(RAIL_KEY, 'collapsed');
      else localStorage.removeItem(RAIL_KEY);
    } catch { /* storage unavailable */ }
    syncRailButtons();
  }

  // ---- dropdowns ----
  function setDropdown(dd, open) {
    const menu = $('[data-dropdown-menu]', dd);
    const trigger = $('[data-dropdown-trigger]', dd);
    if (!menu) return;
    menu.hidden = !open;
    if (trigger) trigger.setAttribute('aria-expanded', String(open));
    const filter = $('[data-switcher-filter]', menu);
    if (open && filter) {
      setActive(menu, null);
      filter.focus();
      filter.select();
    } else if (!open && trigger && menu.contains(document.activeElement)) {
      trigger.focus(); // focus would otherwise drop to <body> when the panel hides
    }
  }

  // Closes every open dropdown that does not contain `inside` (pass nothing to close all).
  function closeDropdowns(inside) {
    document.querySelectorAll('[data-dropdown]').forEach((dd) => {
      if (inside && dd.contains(inside)) return;
      const menu = $('[data-dropdown-menu]', dd);
      if (menu && !menu.hidden) setDropdown(dd, false);
    });
  }

  // ---- connection switcher (Cmd/Ctrl+J, arrows, Enter) ----
  function switcherItems(menu) {
    return Array.from(menu.querySelectorAll('[data-switcher-item]')).filter((a) => !a.hidden);
  }

  function setActive(menu, item) {
    menu.querySelectorAll('[data-switcher-item][data-active]').forEach((a) => a.removeAttribute('data-active'));
    if (item) {
      item.setAttribute('data-active', '');
      item.scrollIntoView({ block: 'nearest' });
    }
  }

  function toggleSwitcher() {
    const dd = $('[data-switcher]');
    const menu = dd && $('[data-dropdown-menu]', dd);
    if (!menu) return false;
    closeDropdowns(dd);
    setDropdown(dd, menu.hidden);
    return true;
  }

  // ---- search focus (/, Cmd/Ctrl+K, header hint) ----
  function focusSearch() {
    const target = $('main [data-search]') || $('[data-search]');
    if (!target) return false;
    if (target.closest('[data-sidebar]')) {
      if (desktop.matches) {
        if (document.documentElement.classList.contains('sidebar-collapsed')) setRail(false);
      } else {
        setSidebar(true);
      }
    }
    target.focus();
    if (typeof target.select === 'function') target.select();
    return true;
  }

  // ---- grant rows: database suggestions for the chosen connection ----
  const dbCache = new Map(); // connection ID -> Promise<string[]>
  let datalistSeq = 0;

  function databasesOf(conn) {
    if (!dbCache.has(conn)) {
      const p = fetch('/admin/connections/' + encodeURIComponent(conn) + '/databases', {
        credentials: 'same-origin',
        headers: { Accept: 'application/json' },
      })
        .then((r) => (r.ok ? r.json() : []))
        .then((v) => (Array.isArray(v) ? v.filter((x) => typeof x === 'string') : []))
        .catch(() => []);
      dbCache.set(conn, p);
      p.then((list) => { if (!list.length) dbCache.delete(conn); }); // retry later: the server may come back up
    }
    return dbCache.get(conn);
  }

  function rowInput(sel) {
    for (let n = sel.parentElement; n; n = n.parentElement) {
      const input = $('input[data-db-input]', n);
      if (input) return input;
    }
    return null;
  }

  function fillDatabases(sel) {
    const input = rowInput(sel);
    if (!input) return;
    let list = input.list;
    if (!list) {
      list = document.createElement('datalist');
      list.id = 'mv-dbs-' + ++datalistSeq;
      input.after(list);
      input.setAttribute('list', list.id);
    }
    const conn = sel.value;
    sel.dataset.connLoaded = conn;
    if (!conn || conn === '*') { list.replaceChildren(); return; }
    databasesOf(conn).then((names) => {
      if (sel.dataset.connLoaded !== conn) return; // a newer selection won the race
      list.replaceChildren(...names.map((name) => {
        const o = document.createElement('option');
        o.value = name;
        return o;
      }));
    });
  }

  function initConnSelects(root) {
    if (root instanceof Element && root.matches('select[data-conn-select]')) fillDatabases(root);
    root.querySelectorAll('select[data-conn-select]').forEach(fillDatabases);
  }

  // ---- grant rows: plain-language preview and full-access warning ----
  function updateGrantRow(row) {
    const conn = $('select[name=grant_conn]', row);
    const role = $('select[name=grant_role]', row);
    const preview = $('[data-grant-preview]', row);
    const warning = $('[data-grant-warning]', row);
    if (!conn || !role || !preview || !warning) return;
    const value = (name) => {
      const v = $('input[name=' + name + ']', row).value.trim();
      return v === '*' ? '' : v;
    };
    const db = value('grant_db');
    const coll = value('grant_coll');
    let scope = 'all databases';
    if (db) scope = coll ? db + '.' + coll : 'database ' + db;
    else if (coll) scope = 'collection ' + coll + ' in all databases';
    const where = conn.value === '*' ? 'all connections' : conn.selectedOptions[0]?.text;
    preview.textContent = (role.selectedOptions[0]?.text || 'All roles') + ' on ' + scope + ' of ' + where;
    warning.hidden = !(conn.value === '*' && role.value === '*' && !db && !coll);
  }

  function initGrantRows(root) {
    if (root instanceof Element && root.matches('[data-grant-row]')) updateGrantRow(root);
    root.querySelectorAll('[data-grant-row]').forEach(updateGrantRow);
  }

  // ---- connection form: test button ----
  const ICON_OK = '<svg class="size-4 shrink-0" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M20 6 9 17l-5-5"/></svg>';
  const ICON_ERR = '<svg class="size-4 shrink-0" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="12" cy="12" r="10"/><path d="M12 8v4M12 16h.01"/></svg>';

  function showTestResult(box, ok, title, detail) {
    if (!box) return;
    const wrap = document.createElement('div');
    wrap.className = 'alert ' + (ok ? 'alert-success' : 'alert-error');
    wrap.setAttribute('role', ok ? 'status' : 'alert');
    wrap.innerHTML = ok ? ICON_OK : ICON_ERR; // static markup only; server data goes through textContent below
    const body = document.createElement('div');
    body.className = 'min-w-0 break-words';
    const head = document.createElement('p');
    head.className = 'font-medium';
    head.textContent = title;
    body.append(head);
    if (detail) {
      const p = document.createElement('p');
      p.className = 'mt-0.5 opacity-90';
      p.textContent = detail;
      body.append(p);
    }
    wrap.append(body);
    box.replaceChildren(wrap);
    box.hidden = false;
  }

  async function testConnection(btn) {
    const form = btn.closest('form');
    if (!form || btn.getAttribute('aria-busy') === 'true') return;
    const box = $('[data-test-result]', form);
    const uriInput = $('input[name=uri]', form);
    const idInput = $('input[name=id]', form);
    const uri = uriInput ? uriInput.value.trim() : '';
    const id = idInput ? idInput.value : '';
    if (!uri && !id) {
      showTestResult(box, false, 'Enter a connection string first.', '');
      if (uriInput) uriInput.focus();
      return;
    }
    btn.setAttribute('aria-busy', 'true');
    btn.disabled = true;
    if (box) box.classList.add('is-loading');
    try {
      const res = await fetch('/admin/connections/test', {
        method: 'POST',
        credentials: 'same-origin',
        headers: { Accept: 'application/json', 'Content-Type': 'application/x-www-form-urlencoded' },
        body: new URLSearchParams({ uri, id }),
      });
      let data = null;
      try { data = await res.json(); } catch { /* non-JSON error page */ }
      if (data && data.ok) {
        showTestResult(box, true, 'Connected' + (data.version ? ' to MongoDB ' + data.version : ''), data.host ? 'Host: ' + data.host : '');
      } else {
        showTestResult(box, false, 'Connection failed', (data && data.error) || 'The server answered with HTTP ' + res.status + '.');
      }
    } catch {
      showTestResult(box, false, 'Connection test could not run', 'MongoView did not respond. Check that the server is running.');
    } finally {
      btn.removeAttribute('aria-busy');
      btn.disabled = false;
      if (box) box.classList.remove('is-loading');
    }
  }

  // ---- toasts ----
  function dismissToast(t) {
    t.classList.add('opacity-0', '-translate-y-2');
    setTimeout(() => t.remove(), 200);
  }

  function initToast(t) {
    const ms = t.dataset.kind === 'error' ? 9000 : 5000;
    let timer = setTimeout(() => dismissToast(t), ms);
    t.addEventListener('mouseenter', () => clearTimeout(timer));
    t.addEventListener('mouseleave', () => { timer = setTimeout(() => dismissToast(t), 2500); });
  }

  // ---- delegated events ----
  const touched = new WeakSet(); // textareas the user has focused (cursor position is meaningful)
  let dialogDownTarget = null;
  let escapeArmed = null;

  document.addEventListener('focusin', (e) => {
    if (e.target instanceof HTMLTextAreaElement) touched.add(e.target);
  });

  document.addEventListener('mousedown', (e) => { dialogDownTarget = e.target; });

  document.addEventListener('click', (e) => {
    const t = e.target instanceof Element ? e.target : null;
    if (!t) return;

    closeDropdowns(t);

    // Click on a modal's backdrop (press and release both outside the content) closes it.
    if (t instanceof HTMLDialogElement && t.open && dialogDownTarget === t) {
      t.close();
      return;
    }

    let el;
    if ((el = t.closest('[data-theme-toggle]'))) {
      const next = THEMES[(THEMES.indexOf(themePref()) + 1) % THEMES.length];
      try {
        if (next === 'system') localStorage.removeItem(THEME_KEY);
        else localStorage.setItem(THEME_KEY, next);
      } catch { /* storage unavailable */ }
      applyTheme();
    } else if ((el = t.closest('[data-sidebar-toggle]'))) {
      const aside = $('[data-sidebar]');
      setSidebar(!!aside && aside.classList.contains('-translate-x-full'));
    } else if (t.closest('[data-sidebar-overlay]')) {
      setSidebar(false);
    } else if (t.closest('[data-sidebar-collapse]')) {
      setRail(!document.documentElement.classList.contains('sidebar-collapsed'));
    } else if ((el = t.closest('[data-dropdown-trigger]'))) {
      const dd = el.closest('[data-dropdown]');
      const menu = dd && $('[data-dropdown-menu]', dd);
      if (menu) setDropdown(dd, menu.hidden);
    } else if (t.closest('[data-search-focus]')) {
      focusSearch();
    } else if (t.closest('[data-history-back]')) {
      if (history.length > 1) history.back();
      else location.assign('/');
    } else if ((el = t.closest('[data-test-connection]'))) {
      e.preventDefault();
      testConnection(el);
    } else if ((el = t.closest('[data-dialog-open]'))) {
      const d = document.getElementById(el.dataset.dialogOpen);
      if (d && !d.open) {
        e.preventDefault();
        d.querySelectorAll('form[data-fill-from]').forEach(fillFrom);
        d.showModal();
        d.querySelectorAll('textarea[data-json]').forEach(grow);
      }
    } else if ((el = t.closest('[data-dialog-close]'))) {
      const d = el.closest('dialog');
      if (d) { e.preventDefault(); d.close(); }
    } else if ((el = t.closest('[data-toast-close]'))) {
      const toast = el.closest('[data-toast]');
      if (toast) dismissToast(toast);
    } else if ((el = t.closest('[data-copy]'))) {
      e.preventDefault();
      copyText(el.dataset.copy, el).then(() => showTip(el, 'Copied'), () => showTip(el, 'Copy failed'));
    } else if ((el = t.closest('[data-copy-from]'))) {
      e.preventDefault();
      const src = $(el.dataset.copyFrom);
      if (!src) return;
      const text = src instanceof HTMLTextAreaElement ? src.value : src.textContent;
      copyText(text, el).then(() => showTip(el, 'Copied'), () => showTip(el, 'Copy failed'));
    } else if ((el = t.closest('[data-format-json]'))) {
      const ta = $(el.dataset.formatJson);
      if (!ta) return;
      try {
        ta.value = formatJSON(ta.value.trim());
        ta.dispatchEvent(new Event('input', { bubbles: true }));
      } catch {
        showTip(el, 'Not strict JSON — left unchanged');
      }
    } else if ((el = t.closest('[data-clone-template]'))) {
      const tpl = $(el.dataset.cloneTemplate);
      const into = $(el.dataset.cloneInto);
      if (!(tpl instanceof HTMLTemplateElement) || !into) return;
      const frag = tpl.content.cloneNode(true);
      const added = Array.from(frag.children);
      into.append(frag);
      added.forEach((n) => {
        n.querySelectorAll('textarea[data-json]').forEach(grow);
        initConnSelects(n);
        initGrantRows(n);
      });
      const focusable = added.map((n) => n.matches('input,select,textarea') ? n : n.querySelector('input,select,textarea')).find(Boolean);
      if (focusable) focusable.focus();
    } else if ((el = t.closest('[data-remove-closest]'))) {
      const target = el.closest(el.dataset.removeClosest);
      if (target) target.remove();
    } else if ((el = t.closest('[data-insert-text]'))) {
      const ta = $(el.dataset.insertTarget);
      if (!ta) return;
      const text = el.dataset.insertText;
      const blank = ['', '{}', '[]'].includes(ta.value.trim());
      if (el.dataset.insertMode === 'replace' || blank) {
        ta.focus();
        ta.select();
      } else if (!touched.has(ta)) {
        ta.focus();
        ta.setSelectionRange(ta.value.length, ta.value.length);
      }
      insertAt(ta, text);
    }
  });

  document.addEventListener('keydown', (e) => {
    const t = e.target;
    if (t instanceof HTMLTextAreaElement && t.matches('[data-json]')) {
      const armed = escapeArmed === t;
      escapeArmed = e.key === 'Escape' ? t : null;
      // Escape then Tab leaves the editor, so keyboard users are never trapped.
      if (e.key === 'Tab' && !e.shiftKey && !e.ctrlKey && !e.metaKey && !e.altKey && !armed) {
        e.preventDefault();
        insertAt(t, '  ');
        return;
      }
      if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) {
        e.preventDefault();
        if (t.form) t.form.requestSubmit();
        return;
      }
      if (e.key === 'Escape' && t.closest('dialog')) return; // let the dialog close natively
    }

    const switcher = t instanceof Element && t.closest('[data-switcher] [data-dropdown-menu]');
    if (switcher && (e.key === 'ArrowDown' || e.key === 'ArrowUp')) {
      e.preventDefault();
      const items = switcherItems(switcher);
      if (!items.length) return;
      const i = items.findIndex((a) => a.hasAttribute('data-active'));
      const next = e.key === 'ArrowDown' ? (i + 1) % items.length : (i <= 0 ? items.length - 1 : i - 1);
      setActive(switcher, items[next]);
      return;
    }
    if (switcher && e.key === 'Enter' && t.matches('[data-switcher-filter]')) {
      e.preventDefault();
      const item = switcherItems(switcher).find((a) => a.hasAttribute('data-active'));
      if (item) location.assign(item.href);
      return;
    }

    if (e.key === 'Escape') {
      const open = Array.from(document.querySelectorAll('[data-dropdown]')).find((dd) => {
        const menu = $('[data-dropdown-menu]', dd);
        return menu && !menu.hidden;
      });
      if (open) {
        setDropdown(open, false);
        const trigger = $('[data-dropdown-trigger]', open);
        if (trigger) trigger.focus();
      }
      setSidebar(false);
      if (t instanceof HTMLInputElement && t.matches('[data-filter-target]') && t.value) {
        t.value = '';
        t.dispatchEvent(new Event('input', { bubbles: true }));
      }
      return;
    }

    if (document.querySelector('dialog[open]')) return;
    const modJ = (e.metaKey || e.ctrlKey) && !e.altKey && !e.shiftKey && (e.key || '').toLowerCase() === 'j';
    if (modJ && !(t instanceof HTMLTextAreaElement)) {
      if (toggleSwitcher()) e.preventDefault();
      return;
    }
    const modK = (e.metaKey || e.ctrlKey) && !e.altKey && !e.shiftKey && (e.key || '').toLowerCase() === 'k';
    const slash = e.key === '/' && !e.ctrlKey && !e.metaKey && !e.altKey && !isEditable(t);
    if ((modK || slash) && focusSearch()) e.preventDefault();
  });

  document.addEventListener('input', (e) => {
    const t = e.target;
    const grantRow = t instanceof Element && t.closest('[data-grant-row]');
    if (grantRow) updateGrantRow(grantRow); // selects fire input too
    if (t instanceof HTMLTextAreaElement && t.matches('[data-json]')) {
      grow(t);
    } else if (t instanceof HTMLInputElement && t.dataset.filterTarget) {
      const list = $(t.dataset.filterTarget);
      if (!list) return;
      const q = t.value.trim().toLowerCase();
      let shown = 0;
      for (const item of list.children) {
        item.hidden = !!q && !item.textContent.toLowerCase().includes(q);
        if (!item.hidden) shown++;
      }
      const empty = t.dataset.filterEmpty && $(t.dataset.filterEmpty);
      if (empty) empty.hidden = shown > 0;
      const menu = t.closest('[data-switcher] [data-dropdown-menu]');
      if (menu) setActive(menu, q ? switcherItems(menu)[0] : null);
    }
  });

  document.addEventListener('change', (e) => {
    const t = e.target;
    if (!(t instanceof HTMLSelectElement)) return;
    if (t.matches('[data-autosubmit]') && t.form) t.form.requestSubmit();
    else if (t.matches('[data-conn-select]')) fillDatabases(t);
  });

  document.addEventListener('DOMContentLoaded', () => {
    applyTheme();
    syncRailButtons();
    if (!/Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent)) {
      document.querySelectorAll('[data-kbd-mod]').forEach((k) => { k.textContent = 'Ctrl ' + (k.dataset.kbdMod || 'K'); });
    }
    if (!$('[data-search]')) document.querySelectorAll('[data-search-focus]').forEach((b) => { b.hidden = true; });
    document.querySelectorAll('textarea[data-json]').forEach(grow);
    document.querySelectorAll('pre[data-json-highlight]').forEach(highlight);
    document.querySelectorAll('pre[data-code-highlight]').forEach(highlightCode);
    document.querySelectorAll('[data-toast]').forEach(initToast);
    initConnSelects(document);
    initGrantRows(document);
  });
})();
