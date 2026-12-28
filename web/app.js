'use strict';
const byId = (id) => document.getElementById(id);
const endpoint = new URL('../../../management/plugins/reserved-quota/', location.href);
const names = { claude: 'Claude', codex: 'Codex', weekly: 'Weekly', five_hour: '5-hour' };
// The default locale is the browser's interface language, not the preferred one.
const clock = { hour: '2-digit', minute: '2-digit' };
const localTime = (seconds) =>
  new Date(seconds * 1000).toLocaleString(navigator.languages, {
    month: 'short',
    day: 'numeric',
    ...clock,
  });
const remaining = (used) => `${Number((100 - used).toFixed(2))}%`;
let key = '',
  cursor = null,
  saving = 0,
  loading = false;
const dirty = new Set();
const lock = (on) => ['refresh', 'more', 'clear'].forEach((id) => (byId(id).disabled = on));

function el(tag, text = '', className = '') {
  const node = document.createElement(tag);
  node.textContent = text;
  node.className = className;
  return node;
}

// The embedded panel has a floating header. CPA represents its default
// paper theme by removing data-theme; auto resolves to white or dark.
const root = document.documentElement;
root.classList.toggle('embedded', window.parent !== window);
let hostRoot;
try {
  if (window.parent !== window) hostRoot = window.parent.document.documentElement;
} catch {
  /* No same-origin parent. */
}

function applyTheme() {
  let theme = hostRoot?.dataset.theme;
  if (
    !theme &&
    hostRoot &&
    window.parent.getComputedStyle(hostRoot).getPropertyValue('--bg-secondary')
  ) {
    theme = 'light';
  }
  if (!theme) {
    try {
      const saved = JSON.parse(localStorage.getItem('cli-proxy-theme'));
      theme = saved?.state?.theme ?? saved?.theme;
    } catch {
      /* System color scheme is the CSS default. */
    }
  }
  if (['light', 'white', 'dark'].includes(theme)) root.dataset.theme = theme;
  else delete root.dataset.theme;
}
if (hostRoot)
  new MutationObserver(applyTheme).observe(hostRoot, { attributeFilter: ['data-theme'] });
applyTheme();

// Adapted from the upstream plugin's rememberedLogin. CPA's v2 storage
// format is obfuscation, not a vault. Only reuse an explicitly saved login;
// do not create another persistent or session-storage copy of the key.
function rememberedLogin() {
  try {
    const value = localStorage.getItem('cli-proxy-auth'),
      prefix = 'enc::v2::';
    if (!value?.startsWith(prefix)) return '';
    const mask = new TextEncoder().encode('cli-proxy-api-webui::secure-storage|' + location.host);
    const bytes = Uint8Array.from(
      atob(value.slice(prefix.length)),
      (c, i) => c.charCodeAt(0) ^ mask[i % mask.length]
    );
    const state = JSON.parse(new TextDecoder().decode(bytes)).state;
    if (
      state?.rememberPassword !== true ||
      localStorage.getItem('isLoggedIn') !== 'true' ||
      typeof state.apiBase !== 'string' ||
      typeof state.managementKey !== 'string'
    )
      return '';
    // Match the exact backend, including reverse proxy prefix. Never use a
    // stored URL as the destination of a request.
    const base = new URL(state.apiBase);
    if (
      base.origin !== location.origin ||
      base.username ||
      base.password ||
      base.search ||
      base.hash ||
      base.pathname.replace(/\/+$/, '') + '/' !== new URL('../../../../', endpoint).pathname
    )
      return '';
    return state.managementKey.trim();
  } catch {
    return '';
  }
}

let fromCPA = false;
function signOut(message) {
  key = '';
  fromCPA = false;
  dirty.clear();
  cursor = null;
  byId('panel').hidden = true;
  byId('accounts').replaceChildren();
  byId('events').replaceChildren();
  byId('login').hidden = false;
  byId('notice').textContent = message;
}

function checkSession() {
  if (fromCPA && rememberedLogin() !== key) signOut('CPA sign-in changed. Reload to reconnect.');
}
window.addEventListener('storage', (event) => {
  if (!event.key || event.key === 'cli-proxy-theme') applyTheme();
  if (!event.key || ['cli-proxy-auth', 'isLoggedIn'].includes(event.key)) checkSession();
});
window.addEventListener('pageshow', () => {
  checkSession();
  applyTheme();
});

async function api(path, body) {
  checkSession();
  const active = key;
  if (!active) throw new Error('Sign in to continue.');
  const response = await fetch(new URL(path, endpoint), {
    method: body ? 'POST' : 'GET',
    redirect: 'error',
    cache: 'no-store',
    mode: 'same-origin',
    headers: { Authorization: `Bearer ${active}`, 'Content-Type': 'application/json' },
    body: body && JSON.stringify(body),
    signal: AbortSignal.timeout(15000),
  });
  if (response.status === 401 || response.status === 403) {
    signOut('Check the management key and access permissions.');
    throw new Error('Access denied');
  }
  const data = await response.json();
  checkSession();
  if (active !== key) throw new Error('Sign-in changed.');
  if (!response.ok) throw new Error(typeof data === 'string' ? data : 'Request failed');
  return data;
}

function control(account, kind) {
  const current = account.policy[kind];
  const wrapper = el('div'),
    line = el('div', '', 'control');
  const enabled = el('input'),
    percent = el('input');
  enabled.type = 'checkbox';
  enabled.checked = current.enabled;
  const title = `${names[kind]} reserve for ${account.name}`;
  enabled.setAttribute('aria-label', title);
  percent.setAttribute('aria-label', `${title} (%)`);
  Object.assign(percent, {
    type: 'number',
    min: 1,
    max: 99,
    required: true,
    value: current.percent,
    disabled: !enabled.checked,
  });
  enabled.onchange = () => {
    if (!enabled.checked && !percent.validity.valid) percent.value = account.policy[kind].percent;
    percent.disabled = !enabled.checked;
  };
  const toggle = el('label'),
    amount = el('label', '', 'amount');
  toggle.append(enabled, names[kind]);
  amount.append(percent, '%');
  line.append(toggle, amount);
  const status = el('small');
  function describe(rule) {
    const sample = account.readings[kind];
    const r = sample && sample.reset * 1000 > Date.now() ? sample : null;
    const blocked = rule.enabled && r && r.used >= 100 - rule.percent;
    status.className = rule.enabled && (!r || blocked) ? 'blocked' : '';
    status.textContent = !rule.enabled
      ? 'Off'
      : !r
        ? 'No reading · not blocking'
        : blocked
          ? `Quota remaining: ${remaining(r.used)} · held until ${localTime(r.reset)}`
          : `Quota remaining: ${remaining(r.used)}`;
  }
  describe(current);
  wrapper.append(line, status);
  return {
    wrapper,
    describe,
    read: () => ({
      enabled: enabled.checked,
      percent:
        percent.validity.valid && percent.value
          ? percent.valueAsNumber
          : account.policy[kind].percent,
    }),
  };
}

function accountForm(account) {
  const form = el('form', '', 'account');
  const identity = el('div', '', 'identity');
  identity.append(el('h3', names[account.provider]), el('small', account.name));
  if (account.problem) {
    identity.append(el('small', account.problem + ' · not blocking', 'error'));
    form.append(identity);
    return form;
  }
  if (account.disabled) identity.append(el('small', 'Disabled in CPA'));
  else if (account.failed) identity.append(el('small', 'Quota check failed', 'error'));
  const weekly = control(account, 'weekly'),
    short = control(account, 'five_hour');
  const actions = el('div', '', 'actions'),
    save = el('button', 'Save', 'primary'),
    result = el('output');
  save.disabled = true;
  actions.append(save, result);
  form.append(identity, weekly.wrapper, short.wrapper, actions);
  form.oninput = () => {
    dirty.add(form);
    save.disabled = false;
    result.textContent = '';
  };
  form.onsubmit = async (event) => {
    event.preventDefault();
    if (loading || save.disabled) return;
    saving++;
    lock(true);
    const policy = {
      weekly: weekly.read(),
      five_hour: short.read(),
      revision: account.policy.revision,
    };
    const controls = [...form.querySelectorAll('input:not(:disabled),button')];
    controls.forEach((node) => (node.disabled = true));
    result.className = '';
    result.textContent = 'Saving…';
    try {
      account.policy = await api('settings', { key: account.key, policy });
      dirty.delete(form);
      weekly.describe(account.policy.weekly);
      short.describe(account.policy.five_hour);
      result.textContent = 'Saved';
    } catch (error) {
      result.className = 'error';
      result.textContent = error.message;
    } finally {
      saving--;
      lock(saving > 0);
      controls.forEach((node) => (node.disabled = false));
      save.disabled = !dirty.has(form);
    }
  };
  return form;
}

async function load(append = false) {
  if (loading || saving) return;
  if (!append && key && dirty.size && !confirm('Discard unsaved changes?')) return;
  loading = true;
  byId('accounts').disabled = true;
  lock(true);
  try {
    const data = await api(append ? `status?before=${cursor}` : 'status');
    byId('notice').textContent = [
      data.inventory_failed && 'Account list unavailable. Retry refresh.',
      data.storage_failed && 'Storage error. Check the database and disk space.',
      data.passive && 'Waiting for host proxy settings. Using response headers only.',
    ]
      .filter(Boolean)
      .join(' ');
    if (!append) {
      byId('snapshot').textContent =
        `Updated ${new Date().toLocaleTimeString(navigator.languages, clock)}`;
      dirty.clear();
      byId('accounts').replaceChildren(...data.accounts.map(accountForm));
      if (!data.accounts.length)
        byId('accounts').append(
          el(
            'p',
            data.ready
              ? 'No Claude or Codex OAuth accounts found.'
              : 'Waiting for OAuth accounts. Refresh shortly.'
          )
        );
      byId('events').replaceChildren();
    }
    for (const e of data.events) {
      const row = el('tr');
      for (const text of [
        localTime(e.at),
        `${names[e.provider]} · ${e.name}`,
        names[e.kind],
        `${e.reserve}%`,
        remaining(e.used),
        localTime(e.reset),
      ])
        row.append(el('td', text));
      byId('events').append(row);
      cursor = e.id;
    }
    byId('more').hidden = !data.more;
    byId('empty').hidden = !!byId('events').children.length;
    byId('clear').hidden = !byId('empty').hidden;
    byId('login').hidden = true;
    byId('panel').hidden = false;
  } catch (error) {
    if (key && byId('panel').hidden)
      signOut('Unable to connect. Check the management key and try again.');
    else if (key) byId('notice').textContent = error.message;
  } finally {
    byId('accounts').disabled = false;
    loading = false;
    lock(false);
  }
}

async function clearEvents() {
  if (loading || saving) return;
  loading = true;
  byId('accounts').disabled = true;
  lock(true);
  try {
    await api('clear', {});
    byId('notice').textContent = '';
    byId('events').replaceChildren();
    cursor = null;
    byId('more').hidden = byId('clear').hidden = true;
    byId('empty').hidden = false;
  } catch (error) {
    if (key) byId('notice').textContent = error.message;
  } finally {
    byId('accounts').disabled = false;
    loading = false;
    lock(false);
  }
}
byId('login').onsubmit = (event) => {
  event.preventDefault();
  if (loading || saving) return;
  key = byId('key').value.trim();
  byId('key').value = '';
  if (key) load();
};
byId('refresh').onclick = () => load();
byId('more').onclick = () => load(true);
byId('clear').onclick = clearEvents;

key = rememberedLogin();
fromCPA = Boolean(key);
if (fromCPA) load();
else byId('login').hidden = false;
