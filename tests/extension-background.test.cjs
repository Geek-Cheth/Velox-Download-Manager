const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const BACKGROUND_JS_PATH = path.join(__dirname, '..', 'extension', 'background.js');
const BACKGROUND_JS_SRC = fs.readFileSync(BACKGROUND_JS_PATH, 'utf8');
const TEST_TOKEN = 'a'.repeat(64);
const TEST_DAEMON_URL = 'http://127.0.0.1:6888';
const EXTENSION_PAGE = { id: 'test-ext-id', url: 'chrome-extension://test-ext-id/popup.html' };

function nativeResponse(action, running = true) {
  return { ok: true, running, url: TEST_DAEMON_URL, token: running ? TEST_TOKEN : '', status: action === 'ensure_daemon' ? 'started' : undefined };
}

function createHarness({
  initialLocalStorage = {},
  initialSessionStorage = {},
  tabs = {},
  cookies = {},
  fetchImpl,
  sendNativeMessageImpl,
  autoBootOnline = true,
  existingAlarm = false,
} = {}) {
  const localStore = { ...initialLocalStorage };
  const sessionStore = { ...initialSessionStorage };
  const listeners = {
    downloadsCreated: [],
    downloadsDeterminingFilename: [],
    downloadsChanged: [],
    contextMenusClicked: [],
    runtimeMessage: [],
    runtimeInstalled: [],
    runtimeStartup: [],
    notificationsClicked: [],
    alarms: [],
    tabsRemoved: [],
    tabsUpdated: [],
  };

  const calls = {
    cancel: [],
    removeFile: [],
    erase: [],
    notifications: [],
    tabsCreated: [],
    nativeMessages: [],
    fetch: [],
    badgeText: [],
    uiOptions: [],
    alarmsCreated: [],
  };

  const tabMap = new Map(Object.entries(tabs).map(([k, v]) => [Number(k), { id: Number(k), ...v }]));
  let nextCreatedTabId = 900;
  const createdSockets = [];

  class MockWebSocket {
    constructor(url, protocols) {
      this.url = url;
      this.protocols = Array.from(protocols);
      this.readyState = 0; // CONNECTING
      this.onopen = null;
      this.onmessage = null;
      this.onclose = null;
      this.onerror = null;
      createdSockets.push(this);
    }
    close() {
      this.readyState = 3;
      queueMicrotask(() => this.onclose && this.onclose());
    }
  }
  MockWebSocket.CONNECTING = 0;
  MockWebSocket.OPEN = 1;
  MockWebSocket.CLOSING = 2;
  MockWebSocket.CLOSED = 3;

  const defaultFetch = async (url, options = {}) => {
    calls.fetch.push({ url, options });
    assert.equal(options.headers.Authorization, `Bearer ${TEST_TOKEN}`);
    assert.equal(options.redirect, 'error');
    if (fetchImpl) {
      return fetchImpl(url, options, calls);
    }
    if (String(url).endsWith('/api/health')) {
      if (!autoBootOnline) {
        throw new Error('ECONNREFUSED');
      }
      return {
        ok: true,
        status: 200,
        json: async () => ({
          ok: true,
          name: 'Velox Download Manager',
          awaitRefresh: { active: false },
          settings: { interceptEnabled: true, minInterceptSizeKb: 0 },
          activeCount: 0,
          globalSpeed: 0,
        }),
      };
    }
    return { ok: true, status: 201, json: async () => ({ task: { id: 't1' }, refreshed: false }) };
  };

  const chrome = {
    runtime: {
      id: 'test-ext-id',
      lastError: null,
      getURL: (p) => `chrome-extension://test-ext-id/${p}`,
      sendNativeMessage: (host, payload, cb) => {
        calls.nativeMessages.push({ host, payload });
        if (sendNativeMessageImpl) {
          sendNativeMessageImpl(host, payload, cb, chrome);
          return;
        }
        queueMicrotask(() => cb(nativeResponse(payload.action)));
      },
      onMessage: { addListener: (fn) => listeners.runtimeMessage.push(fn) },
      onInstalled: { addListener: (fn) => listeners.runtimeInstalled.push(fn) },
      onStartup: { addListener: (fn) => listeners.runtimeStartup.push(fn) },
    },
    storage: {
      local: {
        get: async (keys) => {
          const out = {};
          for (const k of keys) {
            if (k in localStore) out[k] = localStore[k];
          }
          return out;
        },
        set: async (obj) => {
          Object.assign(localStore, obj);
        },
      },
      session: {
        get: async (keys) => {
          const out = {};
          for (const k of keys) {
            if (k in sessionStore) out[k] = sessionStore[k];
          }
          return out;
        },
        set: async (obj) => {
          Object.assign(sessionStore, obj);
        },
        remove: async (keys) => {
          for (const k of keys) delete sessionStore[k];
        },
      },
    },
    downloads: {
      onCreated: { addListener: (fn) => listeners.downloadsCreated.push(fn) },
      onDeterminingFilename: { addListener: (fn) => listeners.downloadsDeterminingFilename.push(fn) },
      onChanged: { addListener: (fn) => listeners.downloadsChanged.push(fn) },
      cancel: (id, cb) => {
        calls.cancel.push(id);
        queueMicrotask(() => cb && cb());
      },
      removeFile: (id, cb) => {
        calls.removeFile.push(id);
        queueMicrotask(() => cb && cb());
      },
      erase: (query, cb) => {
        calls.erase.push(query);
        queueMicrotask(() => cb && cb());
      },
      search: async ({ id }) => [{ id, state: 'in_progress' }],
      setUiOptions: (opts) => calls.uiOptions.push(opts),
    },
    tabs: {
      query: async ({ active, lastFocusedWindow }) => {
        assert.equal(active, true);
        assert.equal(lastFocusedWindow, true);
        return [...tabMap.values()].filter((tab) => tab.active);
      },
      get: async (id) => {
        if (!tabMap.has(id)) throw new Error(`No tab with id: ${id}`);
        return tabMap.get(id);
      },
      create: async ({ url, active }) => {
        const created = { id: nextCreatedTabId++, url, active };
        if (active) for (const tab of tabMap.values()) tab.active = false;
        tabMap.set(created.id, created);
        calls.tabsCreated.push(created);
        return created;
      },
      onRemoved: { addListener: (fn) => listeners.tabsRemoved.push(fn) },
      onUpdated: { addListener: (fn) => listeners.tabsUpdated.push(fn) },
    },
    cookies: {
      getAll: async ({ url }) => cookies[url] || [],
    },
    contextMenus: {
      removeAll: (cb) => queueMicrotask(() => cb && cb()),
      create: () => {},
      onClicked: { addListener: (fn) => listeners.contextMenusClicked.push(fn) },
    },
    notifications: {
      create: (...args) => {
        calls.notifications.push(args);
        return Promise.resolve('notif-id');
      },
      clear: () => {},
      onClicked: { addListener: (fn) => listeners.notificationsClicked.push(fn) },
    },
    action: {
      setBadgeText: (arg) => {
        calls.badgeText.push(arg);
        return Promise.resolve();
      },
      setBadgeBackgroundColor: () => Promise.resolve(),
    },
    alarms: {
      get: async name => existingAlarm ? { name, periodInMinutes: 1 } : undefined,
      create: (name, info) => calls.alarmsCreated.push({ name, info }),
      onAlarm: { addListener: (fn) => listeners.alarms.push(fn) },
    },
    sidePanel: {
      open: async () => {},
    },
  };

  const timers = new Set();
  const wrappedSetTimeout = (fn, ms, ...args) => {
    const t = setTimeout(() => {
      timers.delete(t);
      fn(...args);
    }, ms);
    timers.add(t);
    return t;
  };
  const wrappedClearTimeout = (t) => {
    timers.delete(t);
    clearTimeout(t);
  };

  const sandbox = {
    chrome,
    fetch: defaultFetch,
    WebSocket: MockWebSocket,
    AbortController,
    URL,
    Set,
    Map,
    Promise,
    Date,
    Error,
    Number,
    String,
    Boolean,
    Array,
    Object,
    JSON,
    Math,
    navigator: { userAgent: 'VeloxTestAgent/1.0' },
    console: { log: () => {}, warn: () => {}, error: () => {} },
    setTimeout: wrappedSetTimeout,
    clearTimeout: wrappedClearTimeout,
    queueMicrotask,
  };

  const ctx = vm.createContext(sandbox);
  vm.runInContext(BACKGROUND_JS_SRC, ctx, { filename: 'background.js' });

  const cleanup = () => {
    for (const t of timers) clearTimeout(t);
    timers.clear();
  };

  const sendRuntimeMessage = (msg, sender = EXTENSION_PAGE) =>
    new Promise((resolve) => {
      let resolved = false;
      let ret;
      ret = listeners.runtimeMessage[0](msg, sender, (resp) => {
        resolved = true;
        resolve({ async: ret === true, resp });
      });
      if (ret !== true && !resolved) {
        resolve({ async: false, resp: undefined });
      }
    });

  return {
    ctx,
    chrome,
    listeners,
    calls,
    tabMap,
    localStore,
    sessionStore,
    createdSockets,
    sendRuntimeMessage,
    cleanup,
    eval: (expr) => vm.runInContext(expr, ctx),
  };
}

function flushMicrotasks(ticks = 6) {
  let p = Promise.resolve();
  for (let i = 0; i < ticks; i++) {
    p = p.then(() => new Promise((r) => setImmediate(r)));
  }
  return p;
}

test('onDeterminingFilename holds download until daemon accepts, and unifies onCreated + onDeterminingFilename into one handoff', async (t) => {
  let resolvePost;
  const postPromise = new Promise((r) => {
    resolvePost = r;
  });
  let postCount = 0;
  let postedBody = null;

  const h = createHarness({
    tabs: {
      10: { url: 'https://releases.example.org/files' },
    },
    fetchImpl: async (url, options) => {
      if (String(url).endsWith('/api/health')) {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            ok: true,
            name: 'Velox Download Manager',
            awaitRefresh: { active: false },
            settings: { interceptEnabled: true, minInterceptSizeKb: 0 },
          }),
        };
      }
      if (String(url).endsWith('/api/downloads') && options.method === 'POST') {
        postCount++;
        postedBody = JSON.parse(options.body);
        await postPromise;
        return { ok: true, status: 201, json: async () => ({ task: { id: 'task-1' }, refreshed: false }) };
      }
      throw new Error(`Unexpected fetch: ${url}`);
    },
  });
  t.after(h.cleanup);

  await flushMicrotasks();

  const itemOnCreated = {
    id: 42,
    url: 'https://cdn.example.org/download?token=secret123',
    filename: '',
    tabId: 10,
    referrer: 'https://releases.example.org/files',
    state: 'in_progress',
    totalBytes: 5000000,
    startTime: new Date().toISOString(),
  };

  h.listeners.downloadsCreated[0](itemOnCreated);
  // Chrome must still keep its download right after onCreated.
  assert.equal(h.calls.cancel.length, 0);
  assert.equal(postCount, 0);

  let suggestCount = 0;
  const ret = h.listeners.downloadsDeterminingFilename[0](
    {
      ...itemOnCreated,
      filename: '/home/user/Downloads/distro.iso',
    },
    () => {
      suggestCount++;
    }
  );

  // Must synchronously return boolean `true` (not a Promise!) in MV3.
  assert.equal(ret, true);

  await flushMicrotasks();
  assert.equal(postCount, 1);
  assert.equal(postedBody.filename, 'distro.iso');
  assert.equal(postedBody.pageUrl, 'https://releases.example.org/files');
  // While POST is still pending, Chrome's download must NOT be cancelled or suggested yet.
  assert.equal(h.calls.cancel.length, 0);
  assert.equal(suggestCount, 0);

  // Now daemon accepts!
  resolvePost();
  await flushMicrotasks(10);

  assert.equal(postCount, 1);
  assert.deepEqual(h.calls.cancel, [42]);
  assert.deepEqual(h.calls.removeFile, []);
  assert.equal(suggestCount, 1);
});

test('failed handoff preserves Chrome download and settles suggest without cancelling', async (t) => {
  const h = createHarness({
    tabs: { 12: { url: 'https://example.com/dl' } },
    fetchImpl: async (url, options) => {
      if (String(url).endsWith('/api/health')) {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            ok: true,
            name: 'Velox Download Manager',
            awaitRefresh: { active: false },
            settings: { interceptEnabled: true, minInterceptSizeKb: 0 },
          }),
        };
      }
      if (String(url).endsWith('/api/downloads') && options.method === 'POST') {
        return {
          ok: false,
          status: 500,
          json: async () => ({ error: 'disk full at https://user:secret@example.com/file?token=abc' }),
        };
      }
      throw new Error('unexpected');
    },
  });
  t.after(h.cleanup);

  await flushMicrotasks();

  const item = {
    id: 77,
    url: 'https://user:pass@cdn.example.com/archive.zip?token=supersecret',
    filename: 'archive.zip',
    tabId: 12,
    state: 'in_progress',
    startTime: new Date().toISOString(),
  };

  h.listeners.downloadsCreated[0](item);
  let suggestCount = 0;
  const ret = h.listeners.downloadsDeterminingFilename[0](item, () => {
    suggestCount++;
  });
  assert.equal(ret, true);

  await flushMicrotasks(10);

  // Chrome download preserved: no cancel/removeFile/erase, suggest settled once.
  assert.equal(h.calls.cancel.length, 0);
  assert.equal(h.calls.removeFile.length, 0);
  assert.equal(h.calls.erase.length, 0);
  assert.equal(suggestCount, 1);

  // Subsequent onChanged complete event does NOT kill preserved download.
  h.listeners.downloadsChanged[0]({ id: 77, state: { current: 'complete' } });
  await flushMicrotasks();
  assert.equal(h.calls.cancel.length, 0);

  // Notification must not echo credentials or query token.
  const notifText = JSON.stringify(h.calls.notifications);
  assert.equal(notifText.includes('supersecret'), false);
  assert.equal(notifText.includes('user:secret'), false);
  assert.equal(notifText.includes('token=abc'), false);
});

test('Auto Re-Capture matches expected filename + bound tab/origin and preserves non-matching manual downloads', async (t) => {
  const refreshCalls = [];
  const addCalls = [];
  let awaitRefreshState = {
    active: true,
    taskId: 'exp-1',
    filename: 'movie.mp4',
    pageUrl: 'https://host.example.com/watch/123',
    startedAt: new Date().toISOString(),
  };

  const h = createHarness({
    tabs: {
      50: { url: 'https://other-site.example.org/docs' },
    },
    fetchImpl: async (url, options) => {
      if (String(url).endsWith('/api/health')) {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            ok: true,
            name: 'Velox Download Manager',
            awaitRefresh: awaitRefreshState,
            settings: { interceptEnabled: true, minInterceptSizeKb: 0 },
          }),
        };
      }
      if (String(url).includes('/api/downloads/exp-1/refresh-url') && options.method === 'PUT') {
        refreshCalls.push(JSON.parse(options.body));
        awaitRefreshState = { active: false };
        return { ok: true, status: 200, json: async () => ({ ok: true }) };
      }
      if (String(url).endsWith('/api/downloads') && options.method === 'POST') {
        addCalls.push(JSON.parse(options.body));
        return { ok: true, status: 201, json: async () => ({ task: { id: 'new-1' }, refreshed: false }) };
      }
      throw new Error(`Unexpected fetch: ${url}`);
    },
  });
  t.after(h.cleanup);

  await flushMicrotasks();

  // Bind tab via open_recapture_page message (uses authoritative await state).
  const openRes = await h.sendRuntimeMessage({ type: 'open_recapture_page' });
  assert.equal(openRes.async, true);
  assert.equal(openRes.resp.ok, true);
  assert.equal(openRes.resp.taskId, 'exp-1');
  const boundTabId = openRes.resp.tabId;
  assert.ok(typeof boundTabId === 'number' && boundTabId >= 900);

  // 1) Unrelated manual download (different filename & different tab/origin) -> preserved in Chrome, does NOT hijack!
  let unrelatedSuggest = 0;
  h.listeners.downloadsCreated[0]({
    id: 201,
    url: 'https://other-site.example.org/report.pdf',
    filename: '',
    tabId: 50,
    referrer: 'https://other-site.example.org/docs',
    state: 'in_progress',
    startTime: new Date().toISOString(),
  });
  h.listeners.downloadsDeterminingFilename[0](
    {
      id: 201,
      url: 'https://other-site.example.org/report.pdf',
      filename: 'report.pdf',
      tabId: 50,
      referrer: 'https://other-site.example.org/docs',
      state: 'in_progress',
      startTime: new Date().toISOString(),
    },
    () => {
      unrelatedSuggest++;
    }
  );
  await flushMicrotasks(8);
  assert.equal(unrelatedSuggest, 1);
  assert.equal(refreshCalls.length, 0);
  assert.equal(addCalls.length, 0);
  assert.equal(h.calls.cancel.length, 0);

  assert.match(h.calls.notifications.at(-1)[0].message, /filename differs/);

  // 2) Same tab/origin, WRONG filename -> preserved in Chrome, does NOT hijack!
  let wrongFileSuggest = 0;
  const wrongFileItem = {
    id: 202,
    url: 'https://cdn.example.net/trailer.mp4',
    filename: 'trailer.mp4',
    tabId: boundTabId,
    referrer: 'https://host.example.com/watch/123',
    state: 'in_progress',
    startTime: new Date().toISOString(),
  };
  h.listeners.downloadsCreated[0](wrongFileItem);
  h.listeners.downloadsDeterminingFilename[0](wrongFileItem, () => {
    wrongFileSuggest++;
  });
  await flushMicrotasks(8);
  assert.equal(wrongFileSuggest, 1);
  assert.equal(refreshCalls.length, 0);

  // An unrelated foreground tab provides no evidence for this filename-only match.
  h.tabMap.get(boundTabId).active = false;
  h.tabMap.get(50).active = true;
  let missingCtxSuggest = 0;
  const missingCtxItem = {
    id: 203,
    url: 'https://cdn.example.net/movie.mp4',
    filename: 'movie.mp4',
    tabId: -1,
    referrer: '',
    state: 'in_progress',
    startTime: new Date().toISOString(),
  };
  h.listeners.downloadsCreated[0](missingCtxItem);
  h.listeners.downloadsDeterminingFilename[0](missingCtxItem, () => {
    missingCtxSuggest++;
  });
  await flushMicrotasks(8);
  assert.equal(missingCtxSuggest, 1);
  assert.equal(refreshCalls.length, 0);

  assert.match(h.calls.notifications.at(-1)[0].message, /source could not be linked/);

  // 4) Matching filename (with Chrome duplicate suffix) & openerTabId === boundTabId & matching origin -> REFRESHES!
  h.tabMap.set(950, {
    id: 950,
    url: 'https://host.example.com/watch/123?dl=1',
    openerTabId: boundTabId,
  });
  let matchSuggest = 0;
  const matchItem = {
    id: 204,
    url: 'https://cdn.example.net/stream/movie.mp4?sig=fresh',
    filename: 'movie (1).mp4',
    tabId: 950,
    referrer: 'https://host.example.com/watch/123',
    state: 'in_progress',
    startTime: new Date().toISOString(),
  };
  h.listeners.downloadsCreated[0](matchItem);
  h.listeners.downloadsDeterminingFilename[0](matchItem, () => {
    matchSuggest++;
  });
  await flushMicrotasks(10);

  assert.equal(matchSuggest, 1);
  assert.equal(refreshCalls.length, 1);
  assert.equal(refreshCalls[0].url, 'https://cdn.example.net/stream/movie.mp4?sig=fresh');
  assert.deepEqual(h.calls.cancel, [204]);
  assert.equal(h.eval('pendingRefreshContext'), null);

  // 5) Once awaitRefresh is cleared, a manual download with missing context (tabId -1, no referrer) STILL works!
  const manualNoCtx = {
    id: 205,
    url: 'https://files.example.org/manual.bin',
    filename: '',
    tabId: -1,
    referrer: '',
    state: 'in_progress',
    startTime: new Date().toISOString(),
  };
  h.listeners.downloadsCreated[0](manualNoCtx);
  h.listeners.downloadsDeterminingFilename[0](manualNoCtx, () => {});
  await flushMicrotasks(10);
  assert.equal(addCalls.length, 1);
  assert.equal(addCalls[0].url, 'https://files.example.org/manual.bin');
});

test('stale pending contexts (expired awaitRefresh, closed/navigated tab, stale handoffs) are cleared', async (t) => {
  const staleStartedAt = new Date(Date.now() - 45 * 60 * 1000).toISOString();
  const h = createHarness({
    initialSessionStorage: {
      veloxPendingRefreshContext: {
        taskId: 'stale-1',
        expectedFilename: 'old.zip',
        expectedPageUrl: 'https://old.example.com/',
        expectedOrigin: 'https://old.example.com',
        boundTabId: 33,
        startedAtMs: Date.now() - 45 * 60 * 1000,
        updatedAtMs: Date.now() - 45 * 60 * 1000,
      },
    },
    tabs: {
      33: { url: 'https://old.example.com/' },
    },
  });
  t.after(h.cleanup);

  await flushMicrotasks();
  assert.equal(h.eval('pendingRefreshContext'), null);
  assert.equal(h.sessionStore.veloxPendingRefreshContext, undefined);

  // Active awaitRefresh that navigates away or closes tab clears boundTabId
  h.eval(`syncAwaitRefreshState(${JSON.stringify({
    active: true,
    taskId: 't-nav',
    filename: 'a.zip',
    pageUrl: 'https://origin-a.example/dl',
    startedAt: new Date().toISOString(),
  })}, { boundTabId: 33 })`);
  assert.equal(h.eval('pendingRefreshContext.boundTabId'), 33);

  h.listeners.tabsUpdated[0](33, { url: 'https://origin-b.example/' }, { id: 33, url: 'https://origin-b.example/' });
  assert.equal(h.eval('pendingRefreshContext.boundTabId'), null);

  // Stale awaitRefresh timestamp from daemon does not match downloads
  const match = h.eval(`evaluateAutoRecaptureMatch({
    awaitState: { active: true, taskId: 't-old', filename: 'x.zip', pageUrl: 'https://a.example', startedAt: '${staleStartedAt}' },
    refreshContext: null,
    candidate: { url: 'https://a.example/x.zip', filename: 'x.zip', tabId: 33, tabUrl: 'https://a.example', referrer: 'https://a.example' }
  })`);
  assert.equal(match.matched, false);
  assert.equal(match.stale, true);

  // Stale pendingHandoffs entry settles suggest() and clears
  let staleSuggestCalls = 0;
  h.ctx.__onStaleSuggest = () => {
    staleSuggestCalls++;
  };
  h.eval(`pendingHandoffs.set(999, { id: 999, createdAt: Date.now() - 120000, suggestCallbacks: [] })`);
  h.eval(`addSuggestCallback(pendingHandoffs.get(999), __onStaleSuggest)`);
  h.eval('clearStalePendingContexts()');
  assert.equal(h.eval('pendingHandoffs.size'), 0);
  assert.equal(staleSuggestCalls, 1);
});

test('failed native start promise is evicted safely and retryable (including after disabled or error)', async (t) => {
  let daemonUp = false;
  let nativeAttempt = 0;

  const h = createHarness({
    autoBootOnline: false,
    initialLocalStorage: { autoStartEnabled: false },
    fetchImpl: async (url) => {
      if (String(url).endsWith('/api/health')) {
        if (!daemonUp) throw new Error('ECONNREFUSED');
        return {
          ok: true,
          status: 200,
          json: async () => ({
            ok: true,
            name: 'Velox Download Manager',
            awaitRefresh: { active: false },
            settings: { interceptEnabled: true, minInterceptSizeKb: 0 },
          }),
        };
      }
      return { ok: true, status: 200, json: async () => ({}) };
    },
    sendNativeMessageImpl: (host, payload, cb, chrome) => {
      if (payload.action === 'status') {
        queueMicrotask(() => cb(nativeResponse(payload.action, daemonUp)));
        return;
      }
      nativeAttempt++;
      if (nativeAttempt === 1) {
        queueMicrotask(() => {
          chrome.runtime.lastError = { message: 'Temporary native launch failure' };
          cb(undefined);
          chrome.runtime.lastError = null;
        });
        return;
      }
      daemonUp = true;
      queueMicrotask(() => cb(nativeResponse(payload.action)));
    },
  });
  t.after(h.cleanup);

  await flushMicrotasks();

  // 1) Non-forced call while autoStartEnabled=false must NOT poison startDaemonPromises!
  const r0 = await h.sendRuntimeMessage({ type: 'ensure_daemon', force: false });
  assert.equal(r0.resp.ok, false);
  assert.ok(h.calls.nativeMessages.every(({ payload }) => payload.action === 'status'));
  assert.equal(h.eval('startDaemonPromises.size'), 0);

  // 2) Forced call fails on 1st native attempt -> promise must be evicted and startingDaemon reset.
  const r1 = await h.sendRuntimeMessage({ type: 'ensure_daemon', force: true });
  assert.equal(r1.resp.ok, false);
  assert.equal(nativeAttempt, 1);
  assert.equal(h.eval('startDaemonPromises.size'), 0);
  assert.equal(h.eval('startingDaemon'), false);

  // 3) Retry succeeds on 2nd native attempt!
  const r2 = await h.sendRuntimeMessage({ type: 'ensure_daemon', force: true });
  assert.equal(r2.resp.ok, true);
  assert.equal(nativeAttempt, 2);
  assert.equal(h.eval('startDaemonPromises.size'), 0);
  assert.equal(h.eval('startingDaemon'), false);
});

test('parseLocalDaemonTarget rejects credentials and unknown runtime messages return false synchronously', async (t) => {
  const h = createHarness();
  t.after(h.cleanup);

  await flushMicrotasks();

  assert.equal(h.eval(`parseLocalDaemonTarget('http://user:pass@127.0.0.1:6888')`), null);
  assert.equal(h.eval(`parseLocalDaemonTarget('http://127.0.0.1:6888?token=abc')`), null);
  assert.deepEqual(
    JSON.parse(JSON.stringify(h.eval(`parseLocalDaemonTarget('http://127.0.0.1:6888')`))),
    { host: '127.0.0.1', port: 6888, url: TEST_DAEMON_URL }
  );

  const unknown = await h.sendRuntimeMessage({ type: 'unknown_message_type' });
  assert.equal(unknown.async, false);

  // open_recapture_page when inactive returns { ok: false } cleanly
  const inactiveOpen = await h.sendRuntimeMessage({ type: 'open_recapture_page' });
  assert.equal(inactiveOpen.async, true);
  assert.equal(inactiveOpen.resp.ok, false);
});

test('context menu does not hijack unrelated active awaitRefresh and works normally when inactive', async (t) => {
  let awaitActive = true;
  const postUrls = [];
  const refreshUrls = [];

  const h = createHarness({
    tabs: {
      20: { url: 'https://blog.example.org/post' },
    },
    fetchImpl: async (url, options) => {
      if (String(url).endsWith('/api/health')) {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            ok: true,
            name: 'Velox Download Manager',
            awaitRefresh: awaitActive
              ? {
                  active: true,
                  taskId: 'exp-cm',
                  filename: 'ubuntu.iso',
                  pageUrl: 'https://releases.ubuntu.com/',
                  startedAt: new Date().toISOString(),
                }
              : { active: false },
            settings: { interceptEnabled: true, minInterceptSizeKb: 0 },
          }),
        };
      }
      if (String(url).includes('/refresh-url')) {
        refreshUrls.push(JSON.parse(options.body).url);
        return { ok: true, status: 200, json: async () => ({ ok: true }) };
      }
      if (String(url).endsWith('/api/downloads') && options.method === 'POST') {
        postUrls.push(JSON.parse(options.body).url);
        return { ok: true, status: 201, json: async () => ({ task: { id: 'cm-1' }, refreshed: false }) };
      }
      throw new Error(`Unexpected: ${url}`);
    },
  });
  t.after(h.cleanup);

  await flushMicrotasks();

  // Unmatched context menu clicks queue separately without refreshing the armed task.
  await h.listeners.contextMenusClicked[0](
    { menuItemId: 'velox-download-target', linkUrl: 'https://blog.example.org/notes.pdf', pageUrl: 'https://blog.example.org/post' },
    { id: 20, url: 'https://blog.example.org/post' }
  );
  assert.deepEqual(postUrls, ['https://blog.example.org/notes.pdf']);
  assert.equal(refreshUrls.length, 0);

  // When awaitRefresh is inactive, context menu adds download normally.
  awaitActive = false;
  await h.listeners.contextMenusClicked[0](
    { menuItemId: 'velox-download-target', linkUrl: 'https://blog.example.org/notes.pdf?secret=123', pageUrl: 'https://blog.example.org/post' },
    { id: 20, url: 'https://blog.example.org/post' }
  );
  assert.deepEqual(postUrls, ['https://blog.example.org/notes.pdf', 'https://blog.example.org/notes.pdf?secret=123']);
  assert.equal(JSON.stringify(h.calls.notifications).includes('secret=123'), false);
});

test('onDeterminingFilename works alone without onCreated and deduplicates repeated events', async (t) => {
  let postCount = 0;
  const h = createHarness({
    tabs: { 30: { url: 'https://example.org/' } },
    fetchImpl: async (url, options) => {
      if (String(url).endsWith('/api/health')) {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            ok: true,
            name: 'Velox Download Manager',
            awaitRefresh: { active: false },
            settings: { interceptEnabled: true, minInterceptSizeKb: 0 },
          }),
        };
      }
      if (String(url).endsWith('/api/downloads') && options.method === 'POST') {
        postCount++;
        return { ok: true, status: 201, json: async () => ({ task: { id: 't-solo' }, refreshed: false }) };
      }
      throw new Error(`Unexpected: ${url}`);
    },
  });
  t.after(h.cleanup);

  await flushMicrotasks();

  const item = {
    id: 505,
    url: 'https://example.org/pkg.deb',
    filename: 'pkg.deb',
    tabId: 30,
    state: 'in_progress',
    startTime: new Date().toISOString(),
  };

  let suggestCount = 0;
  assert.equal(h.listeners.downloadsDeterminingFilename[0](item, () => suggestCount++), true);
  // Late onCreated for same id must not trigger a second handoff.
  h.listeners.downloadsCreated[0](item);
  await flushMicrotasks(10);

  assert.equal(postCount, 1);
  assert.equal(suggestCount, 1);
  assert.deepEqual(h.calls.cancel, [505]);
});

test('only Velox UI pages receive a daemon session and the socket authenticates', async (t) => {
  const h = createHarness();
  t.after(h.cleanup);
  await flushMicrotasks();

  const rejected = await h.sendRuntimeMessage({ type: 'get_api_session' }, { id: EXTENSION_PAGE.id, url: 'https://example.com/' });
  assert.equal(rejected.resp.ok, false);
  assert.equal(rejected.resp.token, undefined);

  const session = await h.sendRuntimeMessage({ type: 'get_api_session' });
  assert.equal(session.resp.ok, true);
  assert.equal(session.resp.token, TEST_TOKEN);
  assert.equal(session.resp.daemonUrl, TEST_DAEMON_URL);
  assert.equal(h.createdSockets[0].url, 'ws://127.0.0.1:6888/api/ws?client=background');
  assert.deepEqual(h.createdSockets[0].protocols, ['velox', `auth.${TEST_TOKEN}`]);

  const opened = await h.sendRuntimeMessage({ type: 'open_dashboard' });
  assert.equal(opened.resp.ok, true);
  assert.equal(new URL(h.calls.tabsCreated[0].url).hash, `#token=${TEST_TOKEN}`);
});

function createRecaptureHarness(t, { awaitRefresh, interceptEnabled = false, ...options }) {
  let healthState = awaitRefresh;
  let nextHealth;
  const refreshes = [];
  const h = createHarness({
    ...options,
    fetchImpl: async (url, request) => {
      if (url.endsWith('/api/health')) {
        const data = { ok: true, name: 'Velox Download Manager', awaitRefresh: healthState, settings: { interceptEnabled } };
        if (nextHealth) {
          const wait = nextHealth;
          nextHealth = null;
          await wait();
        }
        return { ok: true, json: async () => data };
      }
      if (request.method === 'PUT' && url.endsWith('/refresh-url')) {
        refreshes.push({ url, body: JSON.parse(request.body) });
        healthState = { active: false };
        return { ok: true, json: async () => ({ ok: true }) };
      }
      throw new Error(`Unexpected request: ${request.method} ${url}`);
    },
  });
  t.after(h.cleanup);
  return Object.assign(h, {
    refreshes,
    delayNextHealth(wait) { nextHealth = wait; },
    applyWebSocketState(next) {
      healthState = next;
      h.createdSockets.at(-1).onmessage({ data: JSON.stringify({ type: 'await_refresh', data: next }) });
    },
  });
}

const archiveRefresh = {
  active: true,
  taskId: 'archive-task',
  filename: 'archive.zip',
  pageUrl: 'https://source.example/downloads/42?lang=en',
  startedAt: new Date().toISOString(),
};
const archiveItem = {
  id: 10,
  state: 'in_progress',
  url: 'https://cdn.example/signed/opaque',
  filename: 'archive.zip',
  referrer: '',
};

async function determineFilename(h, item) {
  let suggested = 0;
  h.listeners.downloadsDeterminingFilename[0](item, () => suggested++);
  await flushMicrotasks();
  assert.equal(suggested, 1);
}

function assertArchiveRefreshed(h) {
  assert.equal(h.refreshes.length, 1);
  assert.equal(h.refreshes[0].url, TEST_DAEMON_URL + '/api/downloads/archive-task/refresh-url');
  assert.equal(h.refreshes[0].body.url, archiveItem.url);
  assert.equal(h.refreshes[0].body.pageUrl, archiveRefresh.pageUrl);
  assert.deepEqual(h.calls.cancel, [archiveItem.id]);
  assert.equal(h.eval('latestState.awaitRefresh.active'), false);
}

test('Chromium DownloadItem without tabId matches a cross-origin CDN download by origin-only referrer', async (t) => {
  const h = createRecaptureHarness(t, { awaitRefresh: archiveRefresh });
  await flushMicrotasks();
  await determineFilename(h, { ...archiveItem, referrer: 'https://source.example/' });
  assertArchiveRefreshed(h);
  assert.equal(h.refreshes[0].body.headers.Referer, 'https://source.example/');
});

for (const bound of [true, false]) {
  test(`Chromium no-referrer download matches the active ${bound ? 'bound refresh tab' : 'tab on the refresh origin'}`, async (t) => {
    const h = createRecaptureHarness(t, {
      awaitRefresh: archiveRefresh,
      tabs: bound ? {} : { 14: { active: true, url: 'https://source.example/library' } },
    });
    await flushMicrotasks();
    if (bound) assert.equal((await h.sendRuntimeMessage({ type: 'open_recapture_page' })).resp.ok, true);
    await determineFilename(h, archiveItem);
    assertArchiveRefreshed(h);
    assert.equal(h.refreshes[0].body.headers.Referer, undefined);
  });
}

for (const names of [{ filename: 'archive (1).zip' }, { filename: 'local-name.zip', originalFilename: 'archive.zip' }]) {
  test(`same CDN origin recaptures when the daemon's filename is ${names.filename}`, async (t) => {
    const h = createRecaptureHarness(t, {
      awaitRefresh: { ...archiveRefresh, ...names, expectedUrl: 'https://cdn.example' },
    });
    await flushMicrotasks();
    await determineFilename(h, archiveItem);
    assertArchiveRefreshed(h);
  });
}

test('the task snapshot provides the expected CDN origin for older daemon payloads', async (t) => {
  const h = createRecaptureHarness(t, { awaitRefresh: archiveRefresh });
  await flushMicrotasks();
  h.createdSockets.at(-1).onmessage({ data: JSON.stringify({
    type: 'state',
    data: { downloads: [{ id: archiveRefresh.taskId, url: 'https://cdn.example/expired' }], awaitRefresh: archiveRefresh },
  }) });
  await determineFilename(h, archiveItem);
  assertArchiveRefreshed(h);
});

test('late Content-Disposition filename is still evaluated after the onCreated fallback', { timeout: 5000 }, async (t) => {
  const h = createRecaptureHarness(t, { awaitRefresh: archiveRefresh });
  await flushMicrotasks();
  const pending = { ...archiveItem, filename: '', referrer: 'https://source.example/' };
  const fallback = new Promise((resolve) => {
    h.chrome.downloads.search = async () => { resolve(); return [pending]; };
  });
  h.listeners.downloadsCreated[0](pending);
  await fallback;
  await flushMicrotasks();
  assert.equal(h.eval('preservedIds.has(10)'), false);
  assert.equal(h.refreshes.length, 0);
  await determineFilename(h, { ...pending, filename: archiveItem.filename });
  assertArchiveRefreshed(h);
});

for (const arm of [true, false]) {
  for (const inFlight of [true, false]) {
    test(`WebSocket ${arm ? 'arm' : 'cancel'} supersedes ${inFlight ? 'in-flight' : 'cached'} onCreated health`, async (t) => {
      const h = createRecaptureHarness(t, { awaitRefresh: arm ? { active: false } : archiveRefresh });
      await flushMicrotasks();
      let releaseHealth;
      if (inFlight) h.delayNextHealth(() => new Promise((resolve) => { releaseHealth = resolve; }));
      const item = { ...archiveItem, referrer: 'https://source.example/' };
      h.listeners.downloadsCreated[0]({ ...item, filename: '' });
      await flushMicrotasks();
      h.applyWebSocketState(arm ? archiveRefresh : { active: false });
      if (inFlight) releaseHealth();
      await determineFilename(h, item);
      if (arm) {
        assertArchiveRefreshed(h);
      } else {
        assert.equal(h.refreshes.length, 0);
        assert.deepEqual(h.calls.cancel, []);
        assert.equal(h.eval('latestState.awaitRefresh.active'), false);
      }
    });
  }
}

test('an expired health snapshot clears WAIT and releases the bound tab', async (t) => {
  const h = createRecaptureHarness(t, { awaitRefresh: archiveRefresh });
  await flushMicrotasks();
  assert.equal(h.calls.badgeText.at(-1).text, 'WAIT');
  h.eval('clearStalePendingContexts(Date.now() + AWAIT_REFRESH_STALE_MS + 1)');
  assert.equal(h.eval('latestState.awaitRefresh.active'), false);
  assert.notEqual(h.calls.badgeText.at(-1).text, 'WAIT');
  h.applyWebSocketState({ ...archiveRefresh, startedAt: new Date(Date.now() - 31 * 60 * 1000).toISOString() });
  assert.equal(h.eval('latestState.awaitRefresh.active'), false);
  assert.equal(h.eval('pendingRefreshContext'), null);
  assert.notEqual(h.calls.badgeText.at(-1).text, 'WAIT');
});

test('service worker creates a missing connection alarm without resetting an existing one', async (t) => {
  for (const existingAlarm of [true, false]) {
    const h = createHarness({ existingAlarm });
    t.after(h.cleanup);
    await flushMicrotasks();
    assert.equal(h.calls.alarmsCreated.length, existingAlarm ? 0 : 1);
    if (!existingAlarm) assert.equal(h.calls.alarmsCreated[0].name, 'velox-keepalive');
  }
});

test('progress snapshots do not repeatedly write badge or session state, or hide browser downloads', async (t) => {
  const h = createRecaptureHarness(t, { awaitRefresh: archiveRefresh });
  await flushMicrotasks();
  let writes = 0;
  h.chrome.storage.session.set = async () => writes++;
  const badges = h.calls.badgeText.length;
  for (let i = 0; i < 10; i++) h.applyWebSocketState(archiveRefresh);
  assert.equal(writes, 0);
  assert.equal(h.calls.badgeText.length, badges);
  assert.deepEqual(h.calls.uiOptions, []);
  h.applyWebSocketState({ ...archiveRefresh, filename: 'changed.zip' });
  assert.equal(writes, 1);
});

test('private downloads stay in the browser, including explicit menu actions', async (t) => {
  const h = createHarness();
  t.after(h.cleanup);
  await flushMicrotasks();
  const item = { ...archiveItem, incognito: true };
  h.listeners.downloadsCreated[0](item);
  await determineFilename(h, item);
  await h.listeners.contextMenusClicked[0]({ menuItemId: 'velox-download-target', linkUrl: item.url }, { incognito: true });
  assert.deepEqual(h.calls.cancel, []);
  assert.equal(h.calls.fetch.some(c => c.url.endsWith('/api/downloads')), false);
  assert.equal(h.eval('pendingHandoffs.size'), 0);
});

test('a late fallback lookup cannot abort filename determination that already took over', async (t) => {
  const h = createHarness();
  t.after(h.cleanup);
  await flushMicrotasks();
  let finishLookup;
  const started = new Promise(resolve => {
    h.chrome.downloads.search = () => new Promise(release => {
      finishLookup = release;
      resolve();
    });
  });
  h.listeners.downloadsCreated[0]({ ...archiveItem, filename: '' });
  await started;
  let suggested = 0;
  h.listeners.downloadsDeterminingFilename[0](archiveItem, () => suggested++);
  finishLookup([]);
  await flushMicrotasks();
  assert.equal(suggested, 1);
  assert.deepEqual(h.calls.cancel, [archiveItem.id]);
  assert.equal(h.calls.fetch.filter(c => c.url.endsWith('/api/downloads')).length, 1);
});

test('page recovery context never overrides browser referrer privacy', async t => {
  const h = createHarness();
  t.after(h.cleanup);
  const build = h.eval('buildDownloadHeaders');
  const source = { pageUrl: 'https://site.example/page?private=1#part' };
  for (const [target, ref, expected] of [
    ['https://files.example/data', '', undefined],
    ['https://files.example/data', source.pageUrl, 'https://site.example/'],
    ['http://site.example/data', source.pageUrl, undefined],
    ['https://site.example/data', source.pageUrl, 'https://site.example/page?private=1'],
  ]) {
    const result = await build(target, source, ref);
    assert.equal(result.headers.Referer, expected);
    assert.equal(result.pageUrl, source.pageUrl);
  }
});

test('extractBaseFilename and download handoff strip Windows backslash and mixed paths', async (t) => {
  let postedBody = null;
  const h = createHarness({
    tabs: { 60: { url: 'https://downloads.example.org/win' } },
    fetchImpl: async (url, options) => {
      if (String(url).endsWith('/api/health')) {
        return {
          ok: true,
          status: 200,
          json: async () => ({
            ok: true,
            name: 'Velox Download Manager',
            awaitRefresh: { active: false },
            settings: { interceptEnabled: true, minInterceptSizeKb: 0 },
          }),
        };
      }
      if (String(url).endsWith('/api/downloads') && options.method === 'POST') {
        postedBody = JSON.parse(options.body);
        return { ok: true, status: 201, json: async () => ({ task: { id: 'win-1' }, refreshed: false }) };
      }
      throw new Error(`Unexpected fetch: ${url}`);
    },
  });
  t.after(h.cleanup);

  await flushMicrotasks();

  assert.equal(h.eval(`extractBaseFilename('C:\\\\Users\\\\Alice\\\\Downloads\\\\archive.zip')`), 'archive.zip');
  assert.equal(h.eval(`extractBaseFilename('sub\\\\dir\\\\setup.exe')`), 'setup.exe');
  assert.equal(h.eval(`extractBaseFilename('C:\\\\Users/Alice\\\\Downloads/mixed.iso')`), 'mixed.iso');
  assert.equal(h.eval(`extractBaseFilename('C:\\\\Users\\\\Alice\\\\Downloads\\\\')`), '');
  assert.equal(h.eval(`extractBaseFilename('C:\\\\Users\\\\Alice\\\\Downloads/')`), '');

  let suggestCount = 0;
  const item = {
    id: 606,
    url: 'https://cdn.example.org/win/setup.exe',
    filename: 'C:\\Users\\Alice\\Downloads\\setup.exe',
    tabId: 60,
    state: 'in_progress',
    startTime: new Date().toISOString(),
  };
  assert.equal(h.listeners.downloadsDeterminingFilename[0](item, () => suggestCount++), true);
  await flushMicrotasks(10);

  assert.equal(suggestCount, 1);
  assert.equal(postedBody.filename, 'setup.exe');
  assert.deepEqual(h.calls.cancel, [606]);
});

test('ensure_daemon uses 25000ms native messaging timeout while status uses 12000ms and preserves timeout errors', async (t) => {
  let lateEnsureCallback = null;
  const h = createHarness({
    autoBootOnline: false,
    initialLocalStorage: { autoStartEnabled: false },
    fetchImpl: async (url) => {
      if (String(url).endsWith('/api/health')) {
        throw new Error('ECONNREFUSED');
      }
      throw new Error(`Unexpected fetch: ${url}`);
    },
    sendNativeMessageImpl: (host, payload, cb) => {
      if (payload.action === 'status') {
        queueMicrotask(() => cb(nativeResponse('status', false)));
        return;
      }
      // Leave ensure_daemon unanswered so the native messaging timeout fires.
      lateEnsureCallback = cb;
    },
  });
  t.after(h.cleanup);

  await flushMicrotasks();

  const recordedTimeouts = [];
  const origSetTimeout = h.ctx.setTimeout;
  h.ctx.setTimeout = (fn, ms, ...args) => {
    recordedTimeouts.push(ms);
    if (ms === 25000) {
      queueMicrotask(() => fn(...args));
      return 0;
    }
    return origSetTimeout(fn, ms, ...args);
  };

  const statusRes = await h.sendRuntimeMessage({ type: 'ensure_daemon', force: false });
  assert.equal(statusRes.resp.ok, false);
  assert.equal(h.calls.nativeMessages.at(-1).payload.action, 'status');
  assert.ok(recordedTimeouts.includes(12000));

  const ensureRes = await h.sendRuntimeMessage({ type: 'ensure_daemon', force: true });
  assert.equal(ensureRes.resp.ok, false);
  assert.equal(ensureRes.resp.nativeHostMissing, false);
  assert.equal(ensureRes.resp.error, 'Native messaging timed out');
  assert.equal(h.calls.nativeMessages.at(-1).payload.action, 'ensure_daemon');
  assert.ok(recordedTimeouts.includes(25000));
  assert.equal(h.eval('startDaemonPromises.size'), 0);
  assert.equal(h.eval('startingDaemon'), false);

  // A late native callback after timeout settles must be ignored cleanly.
  assert.doesNotThrow(() => lateEnsureCallback(nativeResponse('ensure_daemon')));
});
