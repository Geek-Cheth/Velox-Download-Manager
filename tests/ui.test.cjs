const test = require('node:test');
const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { createHash } = require('node:crypto');
const path = require('node:path');
const { Script, createContext, runInContext } = require('node:vm');

const read = file => readFileSync(path.join(__dirname, '..', file), 'utf8');
const manifest = JSON.parse(read('extension/manifest.json'));

test('unpacked extension ID matches the desktop browser registration', () => {
  const hash = createHash('sha256').update(Buffer.from(manifest.key, 'base64')).digest('hex');
  const id = hash.slice(0, 32).replace(/./g, digit => 'abcdefghijklmnop'[parseInt(digit, 16)]);
  const registration = read('daemon/internal/nativehost/protocol.go');
  assert.match(registration, new RegExp(`DefaultExtensionID\\s+= "${id}"`));
  assert.ok(!manifest.permissions.includes('downloads.ui'));
});

const dashboard = 'daemon/internal/ui/static';
for (const [html, js] of [
  [`${dashboard}/index.html`, `${dashboard}/app.js`],
  [`extension/${manifest.action.default_popup}`, 'extension/popup.js'],
  [`extension/${manifest.side_panel.default_path}`, 'extension/popup.js'],
]) {
  test(`${html} has one document and all required controls`, () => {
    const page = read(html);
    const script = read(js);
    new Script(script, { filename: js });
    assert.equal(page.match(/<!doctype html>/gi)?.length, 1);
    assert.equal(page.match(/<script /g)?.length, 1);
    const ids = Array.from(page.matchAll(/\bid="([^"]+)"/g), match => match[1]);
    const unique = new Set(ids);
    assert.equal(unique.size, ids.length);
    const refs = js.endsWith('/popup.js')
      ? script.matchAll(/\bel\.(\w+)/g)
      : script.matchAll(/(?:getElementById|openModal|closeModal)\('([^']+)'\)/g);
    for (const [, id] of refs) assert.ok(unique.has(id), `missing #${id}`);
    for (const [, id] of page.matchAll(/(?:aria-labelledby|aria-describedby|for|data-close-modal)="([^"]+)"/g)) {
      assert.ok(unique.has(id), `unresolved reference to #${id}`);
    }
  });
}

function createStubElement(id = '') {
  const classes = new Set();
  const attrs = new Map();
  const listeners = new Map();
  return {
    id,
    textContent: '',
    value: '',
    hidden: false,
    disabled: false,
    checked: false,
    title: '',
    className: '',
    open: false,
    returnValue: '',
    dataset: {},
    children: [],
    firstElementChild: null,
    lastElementChild: null,
    nextElementSibling: null,
    parentElement: null,
    classList: {
      add: name => classes.add(name),
      remove: name => classes.delete(name),
      toggle: (name, force) => {
        if (force === undefined) {
          if (classes.has(name)) {
            classes.delete(name);
            return false;
          }
          classes.add(name);
          return true;
        }
        if (force) classes.add(name);
        else classes.delete(name);
        return Boolean(force);
      },
      contains: name => classes.has(name),
    },
    addEventListener: (event, listener) => listeners.set(event, listener),
    emit: (event, target) => listeners.get(event)({ target, preventDefault() {} }),
    setAttribute: (k, v) => attrs.set(k, String(v)),
    getAttribute: k => (attrs.has(k) ? attrs.get(k) : null),
    hasAttribute: k => attrs.has(k),
    removeAttribute: k => attrs.delete(k),
    querySelector: () => createStubElement(),
    append: () => {},
    appendChild: () => {},
    remove: () => {},
    contains: () => false,
    focus: () => {},
    select: () => {},
    scrollIntoView: () => {},
    showModal() { this.open = true; },
    close() { this.open = false; },
    closest: () => null,
  };
}

// Drive the actual event handlers with daemon snapshots and capture outgoing requests.
async function recoveryUI(page, script) {
  const ids = [...read(page).matchAll(/\bid="([^"]+)"/g)].map(match => match[1]);
  const el = Object.fromEntries(ids.map(id => [id, createStubElement(id)]));
  const list = el.downloadList || el.downloadsContainer;
  list.insertBefore = node => { list.firstElementChild = list.children[0] = node; };
  function cardNode() {
    const node = createStubElement();
    const parts = new Map();
    node.querySelector = selector => {
      if (!parts.has(selector)) {
        const part = createStubElement();
        part.style = {};
        part.firstElementChild = createStubElement();
        part.lastElementChild = createStubElement();
        part.firstElementChild.parentElement = part;
        parts.set(selector, part);
      }
      return parts.get(selector);
    };
    node.replaceWith = list.insertBefore;
    return node;
  }
  const document = {
    body: createStubElement(), documentElement: createStubElement(),
    getElementById: id => el[id],
    querySelectorAll: selector => selector === '[id]' ? Object.values(el) : [],
    querySelector: selector => selector === '.app-shell' ? createStubElement() : null,
    createElement(tag) {
      if (tag === 'template') return { content: { firstElementChild: { cloneNode: cardNode } } };
      return tag === 'article' ? cardNode() : createStubElement();
    },
    addEventListener() {},
  };
  let socket;
  const calls = [];
  const token = 'a'.repeat(64);
  const daemonUrl = 'http://127.0.0.1:6888';
  const sandbox = {
    document, URL, URLSearchParams, performance, clearTimeout, setTimeout() {},
    window: { location: new URL(daemonUrl) },
    sessionStorage: { getItem: () => token, setItem() {} },
    chrome: {
      runtime: { sendMessage: async () => ({ ok: true, token, daemonUrl }) },
      storage: { local: { get: async () => ({}) } },
    },
    WebSocket: class {
      static OPEN = 1;
      constructor() { socket = this; this.readyState = 1; }
    },
    fetch: async (url, { method, body }) => {
      if (method) calls.push({ path: new URL(url, daemonUrl).pathname, method, body: JSON.parse(body) });
      return { ok: true, json: async () => ({ downloads: [] }) };
    },
  };
  runInContext(read(script), createContext(sandbox), { filename: script });
  await new Promise(resolve => setImmediate(resolve));
  const snapshot = (task, settings = {}) => {
    const data = { downloads: task ? [{ id: 'file', downloaded: 100, totalSize: 200, ...task }] : [], settings };
    socket.onmessage({ data: JSON.stringify({ type: 'state', data }) });
  };
  return { el, list, calls, snapshot };
}

const dashboardUI = () => recoveryUI(`${dashboard}/index.html`, `${dashboard}/app.js`);
const openRefresh = list => list.emit('click', {
  closest: selector => selector === '[data-refresh-id]' ? { getAttribute: () => 'file' } : null,
});

test('dashboard retries the original URL with optional connection limits in a single action', async () => {
  const { el, list, snapshot, calls } = await dashboardUI();
  snapshot({ status: 'link_expired', connections: 12, effectiveConnections: 5 });
  assert.match(list.firstElementChild.innerHTML, /data-action="retry"[^>]*title="Retry original link"/);
  assert.match(list.firstElementChild.innerHTML, /Replace link/);
  const retry = createStubElement();
  retry.setAttribute('data-id', 'file');
  retry.setAttribute('data-action', 'retry');
  await list.emit('click', { closest: selector => selector === '[data-action]' ? retry : null });
  assert.deepEqual(calls.shift(), { path: '/api/downloads/file/action', method: 'POST', body: { action: 'retry' } });
  for (const [button, body] of [
    [el.refreshRetryOriginal, { action: 'retry' }],
    [el.refreshRetryFewer, { action: 'retry', connections: 2 }],
    [el.refreshRetrySingle, { action: 'retry', connections: 1 }],
  ]) {
    await openRefresh(list);
    assert.equal(button.disabled, false);
    await button.emit('click');
    assert.deepEqual(calls.splice(0), [{ path: '/api/downloads/file/action', method: 'POST', body }]);
    assert.equal(el.refreshModal.open, false);
  }
  await openRefresh(list);
  snapshot({ status: 'link_expired', connections: 8, effectiveConnections: 1 });
  assert.equal(el.refreshRetryFewer.disabled, true);
  snapshot({ status: 'link_expired', connections: 6 });
  assert.equal(el.refreshRetryFewer.disabled, false);
  await el.refreshRetryFewer.emit('click');
  assert.deepEqual(calls.shift().body, { action: 'retry', connections: 3 });
});

test('dashboard clears only explicitly selected saved headers and resets options on reopen', async () => {
  const { el, list, snapshot, calls } = await dashboardUI();
  snapshot({ status: 'link_expired' });
  const url = 'https://example.org/file';
  await openRefresh(list);
  el.refreshNewUrl.value = url;
  el.refreshCookie.value = 'stale';
  el.refreshReferer.value = 'invalid';
  for (const checkbox of [el.refreshClearCookie, el.refreshClearReferer]) {
    checkbox.checked = true;
    checkbox.emit('change');
  }
  assert.ok(el.refreshCookie.disabled && el.refreshReferer.disabled);
  await el.manualRefreshForm.emit('submit');
  assert.deepEqual(calls[0], {
    path: '/api/downloads/file/refresh-url', method: 'PUT', body: { url, headers: { Cookie: '', Referer: '' } },
  });
  await openRefresh(list);
  assert.ok(!el.refreshCookie.disabled && !el.refreshReferer.disabled);
  el.refreshNewUrl.value = url;
  el.refreshReferer.value = 'https://example.org/';
  await el.manualRefreshForm.emit('submit');
  assert.deepEqual(calls[1].body.headers, { Referer: 'https://example.org/' });
});

test('dashboard defaults auto-reduction on and saves explicit settings in both directions', async () => {
  const { el, snapshot, calls } = await dashboardUI();
  for (const [settings, enabled] of [[{}, true], [{ autoReduceConnections: false }, false]]) {
    snapshot(null, settings);
    el.openSettingsBtn.emit('click');
    assert.equal(el.setAutoReduceConnections.checked, enabled);
    el.setAutoReduceConnections.checked = !enabled;
    await el.settingsForm.emit('submit');
    const call = calls.shift();
    assert.equal(call.path, '/api/settings');
    assert.equal(call.method, 'PUT');
    assert.equal(call.body.autoReduceConnections, !enabled);
  }
});

test('dashboard updates reduced connection counts without replacing card controls', async () => {
  const { list, snapshot } = await dashboardUI();
  for (const status of ['downloading', 'retrying', 'paused']) {
    snapshot({ status, connections: 8 });
    const card = list.firstElementChild;
    const info = card.querySelector('.status-tag');
    assert.doesNotMatch(info.textContent, /conn/);
    snapshot({ status, connections: 8, effectiveConnections: 4 });
    assert.equal(list.firstElementChild, card);
    assert.match(info.textContent, /4\/8 conn/);
    snapshot({ status, connections: 4, effectiveConnections: 4 });
    assert.doesNotMatch(info.textContent, /conn/);
  }
});

for (const page of ['extension/popup.html', 'extension/sidepanel.html']) {
  test(`${page} retries expired links, keeps Retry now and shows adaptive limits`, async () => {
    const { el, list, snapshot, calls } = await recoveryUI(page, 'extension/popup.js');
    snapshot({ status: 'link_expired' });
    const card = list.firstElementChild;
    const retry = card.querySelector('[data-action="resume"]');
    assert.equal(retry.hidden, false);
    assert.equal(retry.dataset.action, 'retry');
    assert.equal(retry.title, 'Retry original link');
    assert.equal(retry.getAttribute('aria-label'), retry.title);
    const clickCard = button => {
      button.closest = () => card;
      list.emit('click', { closest: () => button });
    };
    const refresh = card.querySelector('[data-action="refresh"]');
    refresh.dataset.action = 'refresh';
    clickCard(refresh);
    clickCard(retry);
    await new Promise(resolve => setImmediate(resolve));
    assert.deepEqual(calls.shift(), { path: '/api/downloads/file/action', method: 'POST', body: { action: 'retry' } });
    assert.equal(el.inlineRefreshPanel.hidden, true);
    for (const [button, body] of [
      [el.inlineRetryOriginal, { action: 'retry' }],
      [el.inlineRetrySingle, { action: 'retry', connections: 1 }],
    ]) {
      clickCard(refresh);
      assert.equal(el.inlineRefreshPanel.hidden, false);
      button.emit('click');
      await new Promise(resolve => setImmediate(resolve));
      assert.deepEqual(calls.splice(0), [{ path: '/api/downloads/file/action', method: 'POST', body }]);
      assert.equal(el.inlineRefreshPanel.hidden, true);
    }
    snapshot({ status: 'retrying', connections: 8 });
    assert.equal(retry.dataset.action, 'resume');
    assert.equal(retry.title, 'Retry now');
    snapshot({ status: 'retrying', connections: 8, effectiveConnections: 4 });
    assert.match(card.querySelector('strong').textContent, /4\/8 conn/);
    snapshot({ status: 'downloading', connections: 8, effectiveConnections: 8 });
    assert.equal(retry.hidden, true);
    assert.doesNotMatch(card.querySelector('strong').textContent, /conn/);
  });
}

async function runPopupOffline(platform, extensionId = 'test-popup-ext-id') {
  const page = read('extension/popup.html');
  const script = read('extension/popup.js');
  const ids = Array.from(page.matchAll(/\bid="([^"]+)"/g), m => m[1]);
  const elements = new Map(ids.map(id => [id, createStubElement(id)]));
  const document = {
    documentElement: createStubElement('html'),
    body: createStubElement('body'),
    activeElement: null,
    querySelectorAll: selector => {
      assert.equal(selector, '[id]');
      return [...elements.values()];
    },
    createElement: tag => {
      const node = createStubElement(tag);
      if (tag === 'template') node.content = { firstElementChild: createStubElement('template-child') };
      return node;
    },
    addEventListener: () => {},
  };

  const sandbox = {
    document,
    window: { confirm: () => true, close: () => {} },
    navigator: { userAgent: 'Mozilla/5.0', clipboard: { writeText: async () => {} } },
    localStorage: { getItem: () => null, setItem: () => {} },
    chrome: {
      runtime: {
        id: extensionId,
        getPlatformInfo: async () => platform,
        sendMessage: async msg => {
          if (msg.type === 'get_api_session') return { ok: false, error: 'Velox is offline' };
          if (msg.type === 'ensure_daemon') return { ok: false, nativeHostMissing: true, extensionId };
          return { ok: false };
        },
      },
      storage: {
        local: { get: async () => ({}), set: async () => {} },
        onChanged: { addListener: () => {} },
      },
    },
    fetch: async () => {
      throw new Error('Unexpected fetch during offline popup test');
    },
    WebSocket: function WebSocket() {},
    setTimeout,
    clearTimeout,
    Promise,
    Error,
    Number,
    String,
    Boolean,
    Array,
    Object,
    JSON,
    Math,
    RegExp,
    Set,
    Map,
    encodeURIComponent,
  };

  const ctx = createContext(sandbox);
  runInContext(script, ctx, { filename: 'extension/popup.js' });
  for (let i = 0; i < 6; i++) {
    await new Promise(resolve => setImmediate(resolve));
  }
  return Object.fromEntries(elements);
}

for (const arch of ['x86-64', 'arm64']) {
  test(`popup.js supports Windows ${arch} and generates PowerShell setup command`, async () => {
    const extensionId = 'win-ext-id-123';
    const el = await runPopupOffline({ os: 'win', arch }, extensionId);
    assert.equal(el.offlineBox.hidden, false);
    assert.equal(el.offlineSetupHint.hidden, false);
    assert.equal(el.offlineTitle.textContent, 'Set up Velox');
    assert.match(el.offlineDesc.textContent, /PowerShell/);
    assert.equal(el.setupCmdText.textContent, `.\\dlm-windows-amd64.exe --install --extension-id ${extensionId}`);
    assert.equal(el.setupExtId.textContent, extensionId);
  });
}

test('popup.js supports Linux x86-64 and generates terminal setup command', async () => {
  const extensionId = 'linux-ext-id-456';
  const el = await runPopupOffline({ os: 'linux', arch: 'x86-64' }, extensionId);
  assert.equal(el.offlineBox.hidden, false);
  assert.equal(el.offlineSetupHint.hidden, false);
  assert.equal(el.offlineTitle.textContent, 'Set up Velox');
  assert.match(el.offlineDesc.textContent, /a terminal/);
  assert.equal(el.setupCmdText.textContent, `chmod +x ./dlm-linux-amd64 && ./dlm-linux-amd64 --install --extension-id ${extensionId}`);
  assert.equal(el.setupExtId.textContent, extensionId);
});

for (const platform of [
  { os: 'mac', arch: 'arm64' },
  { os: 'mac', arch: 'x86-64' },
  { os: 'linux', arch: 'arm64' },
]) {
  test(`popup.js marks ${platform.os} ${platform.arch} as unavailable`, async () => {
    const el = await runPopupOffline(platform);
    assert.equal(el.offlineBox.hidden, false);
    assert.equal(el.offlineSetupHint.hidden, true);
    assert.equal(el.offlineTitle.textContent, 'Desktop app unavailable');
    assert.equal(
      el.offlineDesc.textContent,
      'Velox currently supports Windows (x64 and ARM64) and Linux (x64). Your browser will handle downloads here.'
    );
  });
}
