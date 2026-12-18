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
    addEventListener: () => {},
    setAttribute: (k, v) => attrs.set(k, String(v)),
    getAttribute: k => (attrs.has(k) ? attrs.get(k) : null),
    hasAttribute: k => attrs.has(k),
    removeAttribute: k => attrs.delete(k),
    querySelector: () => createStubElement(),
    append: () => {},
    remove: () => {},
    contains: () => false,
    focus: () => {},
    select: () => {},
    scrollIntoView: () => {},
    showModal: () => {},
    closest: () => null,
  };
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
