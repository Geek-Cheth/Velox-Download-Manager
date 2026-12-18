const DEFAULT_DAEMON_URL = 'http://127.0.0.1:6888';
const NATIVE_HOST_NAME = 'com.velox.dlm';
const AUTO_START_RETRY_COOLDOWN_MS = 15000;
const NATIVE_MESSAGE_TIMEOUT_MS = 12000;
const NATIVE_ENSURE_DAEMON_TIMEOUT_MS = 25000;
const DAEMON_REQUEST_TIMEOUT_MS = 8000;
const DETERMINING_FILENAME_FALLBACK_MS = 1200;
const HANDOFF_PENDING_TTL_MS = 45000;
const AWAIT_REFRESH_STALE_MS = 30 * 60 * 1000;
const PENDING_REFRESH_SESSION_KEY = 'veloxPendingRefreshContext';

let daemonUrl = DEFAULT_DAEMON_URL;
let daemonSession = null;
let daemonOnline = false;
let latestState = {
  downloads: [],
  awaitRefresh: { active: false },
  settings: { interceptEnabled: false, minInterceptSizeKb: 0 },
  activeCount: 0,
  globalSpeed: 0,
};
let ws = null;
let reconnectTimer = null;
let recaptureInFlight = false;
// Order health snapshots by request start and WebSocket updates by receipt.
let awaitRefreshSequence = 0;
let appliedAwaitRefreshSequence = 0;
let lastHealthError = null;

// Only IDs accepted by the daemon (or actively suppressed post-acceptance).
const interceptedIds = new Set();
// IDs preserved for Chrome native download (failed handoff, unmatched awaitRefresh, or disabled).
const preservedIds = new Set();
// Active/in-flight download handoffs keyed by Chrome downloadId.
const pendingHandoffs = new Map();

let pendingRefreshContext = null;
let sessionHydrated = false;
let configLoadPromise = null;

let autoStartEnabled = true;
let startingDaemon = false;
const startDaemonPromises = new Map();
let lastAutoStartAttemptAt = 0;
let lastAutoStartError = null;
let nativeHostAvailable = null;

function trackId(set, id, maxSize = 500) {
  set.add(id);
  if (set.size > maxSize) {
    const oldest = set.values().next().value;
    set.delete(oldest);
  }
}

function isHttpUrl(urlStr) {
  return typeof urlStr === 'string' && /^https?:\/\//i.test(urlStr);
}

function getOrigin(urlStr) {
  if (!isHttpUrl(urlStr)) return '';
  try {
    const u = new URL(urlStr);
    return u.origin && u.origin !== 'null' ? u.origin.toLowerCase() : '';
  } catch (_) {
    return '';
  }
}

function sanitizeUrlForDisplay(urlStr) {
  if (!urlStr) return '';
  try {
    const u = new URL(String(urlStr));
    return `${u.origin}${u.pathname}`;
  } catch (_) {
    return String(urlStr)
      .split(/[?#]/)[0]
      .replace(/\/\/[^/@]+@/, '//');
  }
}

function sanitizeErrorMessage(err) {
  const raw = err instanceof Error ? err.message : String(err || 'Unknown error');
  return raw.replace(/https?:\/\/[^\s]+/gi, sanitizeUrlForDisplay).trim();
}

function getExtensionIconUrl() {
  try {
    if (chrome.runtime && typeof chrome.runtime.getURL === 'function') {
      return chrome.runtime.getURL('icons/icon128.png');
    }
  } catch (_) {}
  return 'icons/icon128.png';
}

function persistPendingRefreshContext() {
  try {
    if (!chrome.storage?.session) return;
    if (pendingRefreshContext) {
      Promise.resolve(
        chrome.storage.session.set({ [PENDING_REFRESH_SESSION_KEY]: pendingRefreshContext })
      ).catch(() => {});
    } else {
      Promise.resolve(
        chrome.storage.session.remove([PENDING_REFRESH_SESSION_KEY])
      ).catch(() => {});
    }
  } catch (_) {}
}

function clearPendingRefreshContext() {
  if (!pendingRefreshContext) return;
  pendingRefreshContext = null;
  persistPendingRefreshContext();
}

function parseTimestampMs(raw) {
  if (typeof raw === 'number' && Number.isFinite(raw)) return raw;
  if (!raw) return 0;
  const parsed = Date.parse(raw);
  return Number.isNaN(parsed) ? 0 : parsed;
}

function isAwaitRefreshStale(awaitState, context = pendingRefreshContext, now = Date.now()) {
  if (!awaitState || !awaitState.active || !awaitState.taskId) return true;
  const startedAtMs = parseTimestampMs(awaitState.startedAt);
  if (startedAtMs > 0 && now - startedAtMs > AWAIT_REFRESH_STALE_MS) {
    return true;
  }
  if (!startedAtMs && context?.taskId === awaitState.taskId) {
    const contextStart = parseTimestampMs(context.startedAtMs) || parseTimestampMs(context.updatedAtMs);
    if (contextStart > 0 && now - contextStart > AWAIT_REFRESH_STALE_MS) {
      return true;
    }
  }
  return false;
}

function syncAwaitRefreshState(awaitData, { boundTabId, sequence = ++awaitRefreshSequence } = {}) {
  if (sequence < appliedAwaitRefreshSequence) return;
  appliedAwaitRefreshSequence = sequence;
  const next = awaitData && typeof awaitData === 'object' ? awaitData : { active: false };
  if (isAwaitRefreshStale(next)) {
    latestState.awaitRefresh = { active: false };
    clearPendingRefreshContext();
    return;
  }

  const now = Date.now();
  latestState.awaitRefresh = next;
  const expectedPageUrl = typeof next.pageUrl === 'string' ? next.pageUrl.trim() : '';
  const expectedOrigin = getOrigin(expectedPageUrl);
  const expectedFilename = extractBaseFilename(next.filename || '');
  const startedAtMs = parseTimestampMs(next.startedAt);
  const sameTask = pendingRefreshContext?.taskId === next.taskId &&
    (!startedAtMs || pendingRefreshContext.startedAtMs === startedAtMs);

  let nextBoundTabId = null;
  if (typeof boundTabId === 'number' && boundTabId >= 0) {
    nextBoundTabId = boundTabId;
  } else if (sameTask && typeof pendingRefreshContext.boundTabId === 'number' && pendingRefreshContext.boundTabId >= 0) {
    if (!expectedOrigin || !pendingRefreshContext.expectedOrigin || pendingRefreshContext.expectedOrigin === expectedOrigin) {
      nextBoundTabId = pendingRefreshContext.boundTabId;
    }
  }

  // A live transfer can send several snapshots a second. Only persist changes.
  if (sameTask && pendingRefreshContext.expectedFilename === expectedFilename &&
      pendingRefreshContext.expectedPageUrl === expectedPageUrl &&
      pendingRefreshContext.boundTabId === nextBoundTabId) return;
  pendingRefreshContext = {
    taskId: next.taskId,
    expectedFilename,
    expectedPageUrl,
    expectedOrigin,
    boundTabId: nextBoundTabId,
    startedAtMs: startedAtMs || (sameTask ? pendingRefreshContext.startedAtMs : now),
    updatedAtMs: now,
  };
  persistPendingRefreshContext();
}

async function hydrateSessionContextOnce() {
  if (sessionHydrated) return;
  sessionHydrated = true;
  try {
    if (!chrome.storage?.session) return;
    const stored = await chrome.storage.session.get([PENDING_REFRESH_SESSION_KEY]);
    const ctx = stored && stored[PENDING_REFRESH_SESSION_KEY];
    if (!ctx || typeof ctx !== 'object' || !ctx.taskId) return;
    const now = Date.now();
    const refTime = parseTimestampMs(ctx.updatedAtMs) || parseTimestampMs(ctx.startedAtMs);
    if (refTime > 0 && now - refTime > AWAIT_REFRESH_STALE_MS) {
      await chrome.storage.session.remove([PENDING_REFRESH_SESSION_KEY]);
      return;
    }
    if (!pendingRefreshContext) {
      pendingRefreshContext = ctx;
    }
  } catch (_) {}
}

async function loadConfig() {
  if (configLoadPromise) return configLoadPromise;
  configLoadPromise = (async () => {
    try {
      const stored = await chrome.storage.local.get(['daemonUrl', 'autoStartEnabled']);
      if (stored && stored.daemonUrl) {
        const candidate = String(stored.daemonUrl).trim().replace(/\/+$/, '');
        const target = parseLocalDaemonTarget(candidate);
        if (target) {
          daemonUrl = target.url;
        } else {
          daemonUrl = DEFAULT_DAEMON_URL;
        }
      }
      if (stored && typeof stored.autoStartEnabled === 'boolean') {
        autoStartEnabled = stored.autoStartEnabled;
      }
      await hydrateSessionContextOnce();
    } finally {
      configLoadPromise = null;
    }
  })();
  return configLoadPromise;
}

function getWsUrl() {
  return daemonUrl.replace(/^http/i, 'ws') + '/api/ws?client=background';
}

function isDaemonSelfUrl(urlStr) {
  if (!urlStr || !daemonUrl) return false;
  return urlStr === daemonUrl || urlStr.startsWith(`${daemonUrl}/`);
}

let lastBadge = null;
function updateBadge() {
  let text = '';
  if (startingDaemon) text = '...';
  else if (!daemonOnline) text = 'OFF';
  else if (latestState.awaitRefresh?.active) text = 'WAIT';
  else if (latestState.downloads?.some(d => d.status === 'link_expired')) text = '!';
  else if (latestState.activeCount > 0) text = String(latestState.activeCount);
  if (text === lastBadge) return;
  lastBadge = text;
  Promise.all([
    chrome.action.setBadgeText({ text }),
    chrome.action.setBadgeBackgroundColor({ color: '#181818' }),
  ]).catch(() => { lastBadge = null; });
}

async function fetchDaemon(baseUrl, path, options = {}, timeoutMs = DAEMON_REQUEST_TIMEOUT_MS) {
  const session = daemonSession;
  if (!session || session.url !== baseUrl) throw new Error('Velox API session unavailable');
  const ctrl = new AbortController();
  const timer = setTimeout(() => ctrl.abort(), timeoutMs);
  try {
    const res = await fetch(`${baseUrl}${path}`, {
      ...options,
      headers: { ...options.headers, Authorization: `Bearer ${session.token}` },
      redirect: 'error',
      signal: ctrl.signal,
    });
    if (res.status === 401 && daemonSession === session) daemonSession = null;
    return res;
  } finally {
    clearTimeout(timer);
  }
}

async function fetchHealthAt(baseUrl, timeoutMs = 1000) {
  const sequence = ++awaitRefreshSequence;
  try {
    const res = await fetchDaemon(baseUrl, '/api/health', {}, timeoutMs);
    if (!res.ok) throw new Error(`HTTP ${res.status}`);
    const data = await res.json();
    if (!data.ok || data.name !== 'Velox Download Manager') throw new Error('Invalid Velox health response');
    if (baseUrl === daemonUrl) {
      daemonOnline = true;
      lastHealthError = null;
      syncAwaitRefreshState(data.awaitRefresh, { sequence });
      latestState.settings = data.settings || latestState.settings;
      latestState.activeCount = data.activeCount || 0;
      latestState.globalSpeed = data.globalSpeed || 0;
      updateBadge();
    }
    return { ...data, daemonUrl: baseUrl };
  } catch (err) {
    if (baseUrl === daemonUrl) {
      lastHealthError = sanitizeErrorMessage(err);
      daemonOnline = false;
      updateBadge();
    }
    return null;
  }
}

function fetchHealth(timeoutMs = 1000) {
  return fetchHealthAt(daemonUrl, timeoutMs);
}

function parseLocalDaemonTarget(urlStr) {
  try {
    const u = new URL(urlStr);
    if (u.protocol !== 'http:') return null;
    if (u.username || u.password) return null;
    if ((u.pathname && u.pathname !== '/') || u.search || u.hash) return null;
    const host = u.hostname.toLowerCase();
    const allowed = host === '127.0.0.1' || host === 'localhost' || host === '::1' || host === '[::1]';
    if (!allowed) return null;
    const port = Number(u.port || 80);
    if (!Number.isInteger(port) || port < 1 || port > 65535) return null;
    const normalizedHost = host === 'localhost' ? '127.0.0.1' : host;
    const url = new URL(`http://${normalizedHost}:${port}`).origin;
    return { host: normalizedHost === '[::1]' ? '::1' : normalizedHost, port, url };
  } catch (_) {
    return null;
  }
}

function isNativeHostMissingError(errMsg) {
  const msg = String(errMsg || '').toLowerCase();
  return (
    msg.includes('specified native messaging host not found') ||
    msg.includes('native messaging host not found') ||
    msg.includes('access to the specified native messaging host is forbidden') ||
    (msg.includes('forbidden') && msg.includes('native messaging'))
  );
}

function sendNativeMessage(
  payload,
  timeoutMs = (payload?.action === 'ensure_daemon' ? NATIVE_ENSURE_DAEMON_TIMEOUT_MS : NATIVE_MESSAGE_TIMEOUT_MS)
) {
  return new Promise((resolve, reject) => {
    let settled = false;
    const timer = setTimeout(() => {
      if (settled) return;
      settled = true;
      reject(new Error('Native messaging timed out'));
    }, timeoutMs);

    try {
      chrome.runtime.sendNativeMessage(NATIVE_HOST_NAME, payload, (response) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        if (chrome.runtime.lastError) {
          reject(new Error(chrome.runtime.lastError.message || 'Native messaging failed'));
          return;
        }
        resolve(response);
      });
    } catch (err) {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      reject(err instanceof Error ? err : new Error(String(err)));
    }
  });
}

async function ensureDaemonRunning({ force = false, startIfNeeded = true, reason = 'auto' } = {}) {
  const targetUrl = daemonUrl;
  const target = parseLocalDaemonTarget(targetUrl);
  if (!target) {
    return {
      ok: false,
      nonLocal: true,
      error: 'Only local loopback URLs (http://127.0.0.1, localhost, [::1]) are allowed.',
      daemonUrl: targetUrl,
    };
  }

  const healthFast = await fetchHealthAt(targetUrl, 700);
  if (healthFast) {
    nativeHostAvailable = true;
    lastAutoStartError = null;
    if (targetUrl === daemonUrl) connectWebSocket();
    return { ok: true, alreadyRunning: true, daemonUrl: targetUrl, health: healthFast };
  }

  const targetKey = targetUrl;
  if (startDaemonPromises.has(targetKey)) {
    return startDaemonPromises.get(targetKey);
  }

  const mayStart = startIfNeeded && (force || autoStartEnabled);

  const now = Date.now();
  if (
    !force &&
    nativeHostAvailable === false &&
    lastAutoStartAttemptAt > 0 &&
    now - lastAutoStartAttemptAt < AUTO_START_RETRY_COOLDOWN_MS
  ) {
    return {
      ok: false,
      nativeHostMissing: true,
      error: lastAutoStartError || 'Native messaging host unavailable',
      extensionId: chrome.runtime?.id || '',
      daemonUrl: targetUrl,
      cached: true,
    };
  }

  const promise = (async () => {
    // Yield one microtask so startDaemonPromises.set(targetKey, promise) always runs before finally.
    await Promise.resolve();
    try {
      startingDaemon = true;
      updateBadge();
      lastAutoStartAttemptAt = Date.now();

      const action = mayStart ? 'ensure_daemon' : 'status';
      let resp;
      try {
        resp = await sendNativeMessage(
          {
            action,
            host: target.host,
            port: target.port,
          },
          mayStart ? NATIVE_ENSURE_DAEMON_TIMEOUT_MS : NATIVE_MESSAGE_TIMEOUT_MS
        );
      } catch (err) {
        const error = sanitizeErrorMessage(err);
        const nativeHostMissing = isNativeHostMissingError(error);
        if (nativeHostMissing) {
          nativeHostAvailable = false;
        }
        lastAutoStartError = error;
        return {
          ok: false,
          nativeHostMissing,
          error,
          extensionId: chrome.runtime?.id || '',
          daemonUrl: targetUrl,
          reason,
        };
      }

      if (!resp || typeof resp !== 'object') {
        const error = 'Native messaging host returned an empty response';
        nativeHostAvailable = false;
        lastAutoStartError = error;
        return {
          ok: false,
          nativeHostMissing: true,
          error,
          extensionId: chrome.runtime?.id || '',
          daemonUrl: targetUrl,
          reason,
        };
      }

      if (!resp.ok) {
        nativeHostAvailable = true;
        const error = sanitizeErrorMessage(resp.error || 'Failed to start daemon');
        lastAutoStartError = error;
        return {
          ok: false,
          nativeHostMissing: false,
          error,
          logTail: resp.logTail,
          extensionId: chrome.runtime?.id || '',
          daemonUrl: targetUrl,
          reason,
        };
      }

      nativeHostAvailable = true;
      lastAutoStartError = null;

      if (targetUrl !== daemonUrl) return { ok: false, error: 'Daemon address changed' };
      if (!mayStart && !resp.running) return { ok: false, error: 'Velox daemon is offline', daemonUrl: targetUrl };
      if (parseLocalDaemonTarget(resp.url)?.url !== targetUrl ||
          !/^[0-9a-f]{64}$/.test(resp.token || '')) {
        return { ok: false, error: 'Update the Velox daemon and Native Messaging host to connect.', daemonUrl: targetUrl };
      }
      daemonSession = { url: targetUrl, token: resp.token };

      let verified = await fetchHealthAt(targetUrl, 700);
      if (!verified) {
        const deadline = Date.now() + 1500;
        while (!verified && Date.now() < deadline) {
          await new Promise((r) => setTimeout(r, 250));
          verified = await fetchHealthAt(targetUrl, 700);
        }
      }

      if (!verified) {
        const error = 'Daemon started but health check failed';
        lastAutoStartError = error;
        return { ok: false, error, daemonUrl: targetUrl, reason };
      }

      if (targetUrl === daemonUrl) {
        connectWebSocket();
        updateBadge();
      }
      return {
        ok: true,
        started: resp.status === 'started',
        status: resp.status,
        daemonUrl: targetUrl,
        reason,
        health: verified,
      };
    } catch (err) {
      const error = sanitizeErrorMessage(err);
      lastAutoStartError = error;
      return {
        ok: false,
        nativeHostMissing: isNativeHostMissingError(error),
        error,
        extensionId: chrome.runtime?.id || '',
        daemonUrl: targetUrl,
        reason,
      };
    } finally {
      if (startDaemonPromises.get(targetKey) === promise) {
        startDaemonPromises.delete(targetKey);
      }
      startingDaemon = startDaemonPromises.size > 0;
      updateBadge();
    }
  })();

  startDaemonPromises.set(targetKey, promise);
  return promise;
}

function notifyLinkExpired(task) {
  if (!task || !task.id || !chrome.notifications) return;
  const notifId = `velox-expired-${task.id}`;
  const name = extractBaseFilename(task.filename || '') || sanitizeUrlForDisplay(task.url) || 'Download';
  const detail = 'Click to replace the link and resume your download.';
  try {
    Promise.resolve(
      chrome.notifications.create(notifId, {
        type: 'basic',
        iconUrl: getExtensionIconUrl(),
        title: `Download Link Expired: ${name}`,
        message: detail,
        priority: 2,
        requireInteraction: true,
      })
    ).catch(() => {});
  } catch (_) {}
}

function connectWebSocket() {
  if (daemonSession?.url !== daemonUrl) return;
  if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING)) {
    return;
  }
  let socket;
  try {
    socket = new WebSocket(getWsUrl(), ['velox', `auth.${daemonSession.token}`]);
  } catch (_) {
    scheduleReconnect();
    return;
  }
  ws = socket;

  socket.onopen = () => {
    if (ws !== socket) return;
    daemonOnline = true;
    updateBadge();
  };

  socket.onmessage = (event) => {
    if (ws !== socket) return;
    try {
      const msg = JSON.parse(event.data);
      if (msg.type === 'state' && msg.data) {
        daemonOnline = true;
        latestState = msg.data;
        syncAwaitRefreshState(msg.data.awaitRefresh || { active: false });
        updateBadge();
      } else if (msg.type === 'await_refresh' && msg.data) {
        syncAwaitRefreshState(msg.data);
        updateBadge();
      } else if (msg.type === 'open_refresh_page' && msg.data && msg.data.pageUrl) {
        handleOpenRefreshPage(msg.data);
      } else if (msg.type === 'link_expired' && msg.data) {
        notifyLinkExpired(msg.data);
      }
    } catch (_) {}
  };

  socket.onclose = () => {
    if (ws !== socket) return;
    ws = null;
    daemonOnline = false;
    updateBadge();
    scheduleReconnect();
  };

  socket.onerror = () => {
    if (ws !== socket) return;
    try {
      socket.close();
    } catch (_) {}
  };
}

function scheduleReconnect() {
  if (reconnectTimer) return;
  reconnectTimer = setTimeout(async () => {
    reconnectTimer = null;
    await loadConfig();
    clearStalePendingContexts();
    const health = await fetchHealth(1000);
    if (health) {
      connectWebSocket();
    } else {
      scheduleReconnect();
    }
  }, 3000);
}

async function handleOpenRefreshPage(awaitData) {
  if (!awaitData || !isHttpUrl(awaitData.pageUrl)) return null;
  try {
    syncAwaitRefreshState(awaitData);
    const tab = await chrome.tabs.create({ url: awaitData.pageUrl, active: true });
    if (!isCurrentRefresh(awaitData)) return null;
    if (tab && typeof tab.id === 'number' && tab.id >= 0) {
      syncAwaitRefreshState(latestState.awaitRefresh, { boundTabId: tab.id });
    }
    const displayName = extractBaseFilename(awaitData.filename || '') || 'download';
    notifyUser(
      'Ready for a new link',
      `Click the download button on the opened page to resume: ${displayName}`
    );
    return tab || null;
  } catch (err) {
    console.error('Failed to open refresh page:', sanitizeErrorMessage(err));
    return null;
  }
}

function notifyUser(title, message) {
  try {
    if (!chrome.notifications) return;
    Promise.resolve(
      chrome.notifications.create({
        type: 'basic',
        iconUrl: getExtensionIconUrl(),
        title,
        message,
      })
    ).catch(() => {});
  } catch (_) {}
}

function extractBaseFilename(rawPath) {
  if (!rawPath || typeof rawPath !== 'string') return '';
  const normalized = rawPath.trim().replace(/\\/g, '/');
  const idx = normalized.lastIndexOf('/');
  return idx >= 0 ? normalized.slice(idx + 1).trim() : normalized;
}

function extractFilenameFromUrl(urlStr) {
  if (!isHttpUrl(urlStr)) return '';
  try {
    const u = new URL(urlStr);
    const seg = u.pathname.split('/').filter(Boolean).pop() || '';
    if (!seg) return '';
    let decoded = seg;
    try {
      decoded = decodeURIComponent(seg);
    } catch (_) {}
    return extractBaseFilename(decoded);
  } catch (_) {
    return '';
  }
}

function normalizeFilename(name) {
  return extractBaseFilename(name).toLowerCase();
}

function stripChromeDuplicateSuffix(filename) {
  // Chromium appends " (1)" before extension when a file with the same name exists.
  const dotIdx = filename.lastIndexOf('.');
  if (dotIdx > 0) {
    const stem = filename.slice(0, dotIdx);
    const ext = filename.slice(dotIdx);
    const stripped = stem.replace(/ \(\d+\)$/, '');
    return `${stripped}${ext}`;
  }
  return filename.replace(/ \(\d+\)$/, '');
}

function filenamesMatch(expectedRaw, candidateRaw) {
  const expected = normalizeFilename(expectedRaw);
  const candidate = normalizeFilename(candidateRaw);
  if (!expected || !candidate) return false;
  return stripChromeDuplicateSuffix(expected) === stripChromeDuplicateSuffix(candidate);
}

async function captureSourceContext(tabId, explicitReferrer) {
  const validTabId = typeof tabId === 'number' && tabId >= 0 ? tabId : null;
  let tabUrl = '';
  let openerTabId = null;

  if (validTabId !== null) {
    try {
      const tab = await chrome.tabs.get(validTabId);
      if (tab) {
        if (isHttpUrl(tab.url)) {
          tabUrl = tab.url;
        }
        if (typeof tab.openerTabId === 'number' && tab.openerTabId >= 0) {
          openerTabId = tab.openerTabId;
        }
      }
    } catch (_) {}
  }

  const cleanReferrer = isHttpUrl(explicitReferrer) ? explicitReferrer : '';
  const pageUrl = tabUrl || cleanReferrer || '';

  return {
    tabId: validTabId,
    openerTabId,
    tabUrl,
    referrer: cleanReferrer,
    pageUrl,
    tabOrigin: getOrigin(tabUrl),
    referrerOrigin: getOrigin(cleanReferrer),
  };
}

async function buildDownloadHeaders(downloadUrl, sourceCtx, explicitReferrer) {
  const cleanExplicitRef = isHttpUrl(explicitReferrer) ? explicitReferrer : '';
  const pageUrl = (sourceCtx && sourceCtx.pageUrl) || cleanExplicitRef || '';
  const headers = {
    'User-Agent': typeof navigator !== 'undefined' && navigator.userAgent ? navigator.userAgent : 'Mozilla/5.0',
  };

  // A source tab helps with link recovery but is not a browser-supplied referrer.
  if (cleanExplicitRef) {
    const ref = new URL(cleanExplicitRef);
    const target = new URL(downloadUrl);
    ref.username = ref.password = ref.hash = '';
    if (ref.origin === target.origin) headers.Referer = ref.href;
    else if (ref.protocol !== 'https:' || target.protocol === 'https:') headers.Referer = ref.origin + '/';
  }

  try {
    if (chrome.cookies && typeof chrome.cookies.getAll === 'function') {
      const cookies = await chrome.cookies.getAll({ url: downloadUrl });
      if (Array.isArray(cookies) && cookies.length > 0) {
        headers.Cookie = cookies.map((c) => `${c.name}=${c.value}`).join('; ');
      }
    }
  } catch (_) {}

  return { pageUrl, headers };
}

async function verifyBoundTabStillValid(context) {
  if (!context || typeof context.boundTabId !== 'number' || context.boundTabId < 0) return context;
  try {
    const tab = await chrome.tabs.get(context.boundTabId);
    if (!tab) {
      context.boundTabId = null;
      persistPendingRefreshContext();
      return context;
    }
    if (context.expectedOrigin && isHttpUrl(tab.url)) {
      const currentOrigin = getOrigin(tab.url);
      if (currentOrigin && currentOrigin !== context.expectedOrigin) {
        context.boundTabId = null;
        persistPendingRefreshContext();
      }
    }
  } catch (_) {
    context.boundTabId = null;
    persistPendingRefreshContext();
  }
  return context;
}

function isCurrentRefresh(state) {
  const current = latestState.awaitRefresh;
  return current.active && current.taskId === state.taskId && current.startedAt === state.startedAt;
}

async function getActiveRefreshTab() {
  try {
    const [tab] = await chrome.tabs.query({ active: true, lastFocusedWindow: true });
    return tab;
  } catch (_) {
    return null;
  }
}

function evaluateAutoRecaptureMatch({ awaitState, refreshContext, candidate }) {
  if (!awaitState || !awaitState.active || !awaitState.taskId) {
    return { active: false, matched: false, reason: 'inactive' };
  }
  if (isAwaitRefreshStale(awaitState, refreshContext)) {
    return { active: true, stale: true, matched: false, reason: 'The 30-minute wait for a new link has ended.' };
  }

  const context = refreshContext?.taskId === awaitState.taskId ? refreshContext : null;
  const candidateName = extractBaseFilename(candidate.filename) || extractFilenameFromUrl(candidate.url);
  const expectedNames = [awaitState.filename || context?.expectedFilename, awaitState.originalFilename];
  if (!expectedNames.some((name) => filenamesMatch(name, candidateName))) {
    return { active: true, matched: false, reason: 'The filename differs from the file awaiting a new link.' };
  }

  const expectedOrigin = getOrigin(awaitState.pageUrl || context?.expectedPageUrl);
  const boundTabId = context?.boundTabId;
  const matchesBoundTab = Number.isInteger(boundTabId) && boundTabId >= 0 &&
    (candidate.tabId === boundTabId || candidate.openerTabId === boundTabId);
  const matchesPage = expectedOrigin && (getOrigin(candidate.referrer) === expectedOrigin ||
    (candidate.tabUrl && candidate.tabUrl === awaitState.pageUrl));
  // The caller only supplies the foreground tab when Chromium omitted both source fields.
  const activeTab = candidate.activeTab;
  const matchesActiveTab = activeTab && (activeTab.id === boundTabId ||
    (expectedOrigin && getOrigin(activeTab.url) === expectedOrigin));
  const expectedDownloadUrl = awaitState.expectedUrl ||
    latestState.downloads?.find((task) => task.id === awaitState.taskId)?.url;
  const downloadOrigin = getOrigin(expectedDownloadUrl);
  if (!matchesBoundTab && !matchesPage && !matchesActiveTab &&
      !(downloadOrigin && getOrigin(candidate.url) === downloadOrigin)) {
    return { active: true, matched: false, reason: 'The source could not be linked to the refresh page or download host.' };
  }

  return { active: true, matched: true, taskId: awaitState.taskId };
}

async function sendToDaemon(url, filename, pageUrl, headers, options = {}) {
  const health = options.health || (await fetchHealth(1000));
  if (!health || health.daemonUrl !== daemonUrl) {
    throw new Error('Velox daemon is offline');
  }

  const awaitState = options.refreshState;
  if (awaitState) {
    if (recaptureInFlight || !isCurrentRefresh(awaitState) || isAwaitRefreshStale(awaitState)) {
      throw new Error('Velox is no longer waiting for a new link');
    }
    recaptureInFlight = true;
    try {
      const res = await fetchDaemon(
        health.daemonUrl,
        `/api/downloads/${encodeURIComponent(awaitState.taskId)}/refresh-url`,
        {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ url, pageUrl: awaitState.pageUrl || pageUrl, headers }),
        }
      );
      const data = await res.json().catch(() => ({}));
      if (!res.ok) throw new Error(sanitizeErrorMessage(data.error || `HTTP ${res.status}`));
      const awaitName = extractBaseFilename(awaitState.filename || filename || '') || 'download';
      if (isCurrentRefresh(awaitState)) syncAwaitRefreshState({ active: false });
      updateBadge();
      notifyUser('Link updated', `Resuming ${awaitName}.`);
      return { refreshed: true, data };
    } finally {
      recaptureInFlight = false;
    }
  }

  const res = await fetchDaemon(
    health.daemonUrl,
    '/api/downloads',
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        url,
        filename,
        pageUrl,
        headers,
      }),
    },
    DAEMON_REQUEST_TIMEOUT_MS
  );
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    throw new Error(sanitizeErrorMessage(data.error || `HTTP ${res.status}`));
  }
  return { refreshed: false, data };
}

function isCandidateUrlAndState(item) {
  if (!item || item.incognito || typeof item.id !== 'number') return false;
  const targetUrl = item.finalUrl || item.url;
  if (!isHttpUrl(targetUrl)) return false;
  if (item.state && item.state !== 'in_progress') return false;

  // Ignore old download entries replayed on browser startup.
  if (item.startTime) {
    const ageMs = Date.now() - Date.parse(item.startTime);
    if (!Number.isNaN(ageMs) && ageMs > 30000) return false;
  }
  return true;
}

function mergeDownloadItems(prev, next) {
  if (!prev) return next;
  if (!next) return prev;
  return {
    ...prev,
    ...next,
    url: next.url || prev.url,
    finalUrl: next.finalUrl || prev.finalUrl,
    filename: next.filename || prev.filename,
    referrer: next.referrer || prev.referrer,
    tabId: typeof next.tabId === 'number' && next.tabId >= 0 ? next.tabId : prev.tabId,
    totalBytes: next.totalBytes > 0 ? next.totalBytes : prev.totalBytes,
  };
}

function safeSuggest(suggest) {
  if (typeof suggest !== 'function') return;
  try {
    suggest();
    if (chrome.runtime?.lastError) {
      void chrome.runtime.lastError;
    }
  } catch (_) {}
}

function settleEntrySuggests(entry) {
  if (!entry || !Array.isArray(entry.suggestCallbacks)) return;
  while (entry.suggestCallbacks.length > 0) {
    const cb = entry.suggestCallbacks.shift();
    safeSuggest(cb);
  }
}

function killNativeDownload(downloadId, afterCancel) {
  try {
    chrome.downloads.cancel(downloadId, () => {
      const canceled = !chrome.runtime.lastError;
      afterCancel?.();
      if (!canceled) return;
      // Chromium can finish a file before cancel takes effect. Keep completed
      // files and history. Chromium removes its own partial file on cancel.
      chrome.downloads.search({ id: downloadId }).then(([item]) => {
        if (item?.state === 'interrupted') return chrome.downloads.erase({ id: downloadId });
      }).catch(() => {});
    });
  } catch (_) {
    afterCancel?.();
  }
}

function clearStalePendingContexts(now = Date.now()) {
  if (latestState.awaitRefresh.active && isAwaitRefreshStale(latestState.awaitRefresh, pendingRefreshContext, now)) {
    syncAwaitRefreshState({ active: false });
    updateBadge();
  }

  for (const [id, entry] of pendingHandoffs.entries()) {
    if (now - entry.createdAt > HANDOFF_PENDING_TTL_MS) {
      if (entry.fallbackTimer) {
        clearTimeout(entry.fallbackTimer);
        entry.fallbackTimer = null;
      }
      entry.aborted = true;
      settleEntrySuggests(entry);
      pendingHandoffs.delete(id);
    }
  }
}

async function prepareDaemonForInterception() {
  await loadConfig();
  let health = await fetchHealth(600);
  if (!health && (autoStartEnabled || !daemonSession)) {
    const ensureResult = await ensureDaemonRunning({ force: false, reason: 'download' });
    health = (ensureResult && ensureResult.health) || (await fetchHealth(700));
  }
  return { health };
}

function getOrCreateHandoffEntry(item) {
  let entry = pendingHandoffs.get(item.id);
  if (!entry) {
    entry = {
      id: item.id,
      latestItem: item,
      createdAt: Date.now(),
      determiningFilenameSeen: false,
      aborted: false,
      fallbackTimer: null,
      suggestCallbacks: [],
      sourceContextPromise: null,
      daemonReadyPromise: null,
      handoffPromise: null,
    };
    pendingHandoffs.set(item.id, entry);
  } else {
    entry.latestItem = mergeDownloadItems(entry.latestItem, item);
  }
  return entry;
}

function addSuggestCallback(entry, suggest) {
  if (typeof suggest !== 'function') return;
  let called = false;
  entry.suggestCallbacks.push(() => {
    if (called) return;
    called = true;
    safeSuggest(suggest);
  });
}

function runUnifiedHandoff(entry) {
  if (entry.handoffPromise) return entry.handoffPromise;

  entry.handoffPromise = (async () => {
    try {
      clearStalePendingContexts();

      if (!entry.sourceContextPromise) {
        entry.sourceContextPromise = captureSourceContext(entry.latestItem.tabId, entry.latestItem.referrer);
      }
      if (!entry.daemonReadyPromise) {
        entry.daemonReadyPromise = prepareDaemonForInterception();
      }

      const [sourceCtx, ready] = await Promise.all([entry.sourceContextPromise, entry.daemonReadyPromise]);
      if (pendingRefreshContext) await verifyBoundTabStillValid(pendingRefreshContext);
      const activeTab = latestState.awaitRefresh.active && sourceCtx.tabId === null && !entry.latestItem.referrer
        ? await getActiveRefreshTab() : null;
      const item = entry.latestItem;
      const targetUrl = item.finalUrl || item.url;

      if (entry.aborted || !isCandidateUrlAndState(item) || isDaemonSelfUrl(targetUrl)) {
        trackId(preservedIds, item.id);
        settleEntrySuggests(entry);
        return;
      }

      const health = ready && ready.health;
      if (!health) {
        if (latestState.awaitRefresh.active) {
          if (!item.filename && !entry.determiningFilenameSeen) return;
          notifyUser('Link not updated', 'Velox is offline. Your browser will download this file.');
        }
        trackId(preservedIds, item.id);
        settleEntrySuggests(entry);
        return;
      }

      const awaitState = latestState.awaitRefresh;
      const filename = extractBaseFilename(item.filename);
      let refreshState = null;

      if (awaitState.active && awaitState.taskId) {
        const match = evaluateAutoRecaptureMatch({
          awaitState,
          refreshContext: pendingRefreshContext,
          candidate: {
            url: targetUrl,
            filename,
            tabId: sourceCtx.tabId,
            openerTabId: sourceCtx.openerTabId,
            tabUrl: sourceCtx.tabUrl,
            referrer: item.referrer || sourceCtx.referrer,
            activeTab,
          },
        });
        if (!match.matched) {
          // An opaque URL may gain a Content-Disposition filename after the fallback.
          if (!filename && !entry.determiningFilenameSeen) return;
          notifyUser('Link not updated', `${match.reason} Your browser will download this file.`);
          if (match.stale) clearStalePendingContexts();
          trackId(preservedIds, item.id);
          settleEntrySuggests(entry);
          return;
        }
        refreshState = awaitState;
      } else {
        const settings = health.settings || latestState.settings || { interceptEnabled: false, minInterceptSizeKb: 0 };
        if (!settings.interceptEnabled) {
          trackId(preservedIds, item.id);
          settleEntrySuggests(entry);
          return;
        }
        const minBytes = (settings.minInterceptSizeKb || 0) * 1024;
        if (minBytes > 0 && item.totalBytes > 0 && item.totalBytes < minBytes) {
          trackId(preservedIds, item.id);
          settleEntrySuggests(entry);
          return;
        }
      }

      if (interceptedIds.has(item.id)) {
        settleEntrySuggests(entry);
        return;
      }
      const { pageUrl, headers } = await buildDownloadHeaders(targetUrl, sourceCtx, item.referrer);
      if (entry.aborted) {
        settleEntrySuggests(entry);
        return;
      }

      let result;
      try {
        if (!refreshState && latestState.awaitRefresh.active) {
          throw new Error('Velox is now waiting for a new link. Click the download link again.');
        }
        result = await sendToDaemon(targetUrl, filename, pageUrl, headers, {
          health,
          refreshState,
        });
      } catch (err) {
        // Failed handoff MUST preserve Chrome's download!
        trackId(preservedIds, item.id);
        settleEntrySuggests(entry);
        notifyUser(
          'Velox Error',
          `${sanitizeErrorMessage(err) || 'Failed to queue download'} (keeping Chrome download)`
        );
        return;
      }

      trackId(interceptedIds, item.id);
      killNativeDownload(item.id, () => settleEntrySuggests(entry));

      if (!result.refreshed) {
        const label = filename || sanitizeUrlForDisplay(targetUrl);
        notifyUser('Downloading with Velox', label);
      }
    } catch (err) {
      if (latestState.awaitRefresh.active) {
        notifyUser('Link not updated', `${sanitizeErrorMessage(err)}. Your browser will download this file.`);
      }
      trackId(preservedIds, entry.id);
      settleEntrySuggests(entry);
    } finally {
      if (entry.fallbackTimer) {
        clearTimeout(entry.fallbackTimer);
        entry.fallbackTimer = null;
      }
      if (pendingHandoffs.get(entry.id) === entry) {
        pendingHandoffs.delete(entry.id);
      }
    }
  })();

  return entry.handoffPromise;
}

chrome.downloads.onCreated.addListener((item) => {
  clearStalePendingContexts();
  if (!isCandidateUrlAndState(item)) return;
  if (interceptedIds.has(item.id) || preservedIds.has(item.id)) return;

  const entry = getOrCreateHandoffEntry(item);
  if (!entry.sourceContextPromise) {
    entry.sourceContextPromise = captureSourceContext(item.tabId, item.referrer);
  }
  if (!entry.daemonReadyPromise) {
    entry.daemonReadyPromise = prepareDaemonForInterception();
  }

  // Wait briefly for onDeterminingFilename (which supplies item.filename and suggest);
  // only fall back if onDeterminingFilename never arrives for an active download.
  if (!entry.determiningFilenameSeen && !entry.handoffPromise && !entry.fallbackTimer) {
    entry.fallbackTimer = setTimeout(async () => {
      entry.fallbackTimer = null;
      if (entry.determiningFilenameSeen || entry.handoffPromise || entry.aborted) return;
      try {
        const matches = await chrome.downloads.search({ id: item.id });
        // Filename determination may already have taken over during the lookup.
        if (entry.determiningFilenameSeen || entry.handoffPromise || entry.aborted) return;
        const latest = matches && matches[0] ? matches[0] : null;
        if (!latest || latest.state !== 'in_progress') {
          entry.aborted = true;
          if (pendingHandoffs.get(entry.id) === entry) {
            pendingHandoffs.delete(entry.id);
          }
          return;
        }
        entry.latestItem = mergeDownloadItems(entry.latestItem, latest);
        runUnifiedHandoff(entry);
      } catch (_) {
        if (!entry.handoffPromise && pendingHandoffs.get(entry.id) === entry) {
          pendingHandoffs.delete(entry.id);
        }
      }
    }, DETERMINING_FILENAME_FALLBACK_MS);
  }
});

// Must remain synchronous so returning `true` holds Chromium's filename determination cleanly.
chrome.downloads.onDeterminingFilename?.addListener((item, suggest) => {
  if (!item || typeof item.id !== 'number') {
    safeSuggest(suggest);
    return false;
  }

  if (interceptedIds.has(item.id)) {
    killNativeDownload(item.id, () => safeSuggest(suggest));
    return true;
  }

  if (preservedIds.has(item.id) || !isCandidateUrlAndState(item)) {
    safeSuggest(suggest);
    return false;
  }

  const entry = getOrCreateHandoffEntry(item);
  entry.determiningFilenameSeen = true;
  if (entry.fallbackTimer) {
    clearTimeout(entry.fallbackTimer);
    entry.fallbackTimer = null;
  }
  if (!entry.sourceContextPromise) {
    entry.sourceContextPromise = captureSourceContext(entry.latestItem.tabId, entry.latestItem.referrer);
  }
  if (!entry.daemonReadyPromise) {
    entry.daemonReadyPromise = prepareDaemonForInterception();
  }

  addSuggestCallback(entry, suggest);
  runUnifiedHandoff(entry);
  return true;
});

// Safety net: clean up aborted pending handoffs or lingering accepted downloads.
chrome.downloads.onChanged.addListener((delta) => {
  if (!delta || typeof delta.id !== 'number') return;

  if (pendingHandoffs.has(delta.id)) {
    const curState = delta.state && delta.state.current;
    if (curState === 'interrupted' || curState === 'complete') {
      const entry = pendingHandoffs.get(delta.id);
      if (entry) {
        entry.aborted = true;
        if (entry.fallbackTimer) {
          clearTimeout(entry.fallbackTimer);
          entry.fallbackTimer = null;
        }
        settleEntrySuggests(entry);
      }
      pendingHandoffs.delete(delta.id);
    }
  }


});

chrome.tabs?.onRemoved?.addListener((tabId) => {
  if (pendingRefreshContext && pendingRefreshContext.boundTabId === tabId) {
    pendingRefreshContext.boundTabId = null;
    persistPendingRefreshContext();
  }
});

chrome.tabs?.onUpdated?.addListener((tabId, changeInfo, tab) => {
  if (!pendingRefreshContext) return;
  const updatedUrl = (changeInfo && changeInfo.url) || (tab && tab.url) || '';
  if (!isHttpUrl(updatedUrl)) return;

  const updatedOrigin = getOrigin(updatedUrl);
  if (pendingRefreshContext.boundTabId === tabId &&
      pendingRefreshContext.expectedOrigin && updatedOrigin !== pendingRefreshContext.expectedOrigin) {
    pendingRefreshContext.boundTabId = null;
    persistPendingRefreshContext();
  }

});

function registerContextMenus() {
  try {
    chrome.contextMenus.removeAll(() => {
      void chrome.runtime?.lastError;
      chrome.contextMenus.create({
        id: 'velox-download-target',
        title: 'Download with Velox',
        contexts: ['link', 'video', 'audio', 'image'],
      });
    });
  } catch (_) {}
}

chrome.contextMenus.onClicked.addListener(async (info, tab) => {
  if (info.menuItemId !== 'velox-download-target' || tab?.incognito) return;
  await loadConfig();
  clearStalePendingContexts();

  const targetUrl = info.linkUrl || info.srcUrl;
  if (!isHttpUrl(targetUrl) || isDaemonSelfUrl(targetUrl)) return;

  let health = await fetchHealth(700);
  if (!health) {
    const started = await ensureDaemonRunning({ force: true, reason: 'context_menu' });
    health = (started && started.health) || (await fetchHealth(1000));
  }
  if (!health) {
    notifyUser('Velox is offline', 'Start the Velox desktop app first.');
    return;
  }

  const explicitRef = info.pageUrl || (tab ? tab.url : '');
  const sourceCtx = await captureSourceContext(tab ? tab.id : -1, explicitRef);
  const { pageUrl, headers } = await buildDownloadHeaders(targetUrl, sourceCtx, "");

  if (pendingRefreshContext) {
    await verifyBoundTabStillValid(pendingRefreshContext);
  }

  const awaitState = latestState.awaitRefresh;
  let refreshState = null;
  if (awaitState.active && awaitState.taskId) {
    const match = evaluateAutoRecaptureMatch({
      awaitState,
      refreshContext: pendingRefreshContext,
      candidate: {
        url: targetUrl,
        filename: '',
        tabId: sourceCtx.tabId,
        openerTabId: sourceCtx.openerTabId,
        tabUrl: sourceCtx.tabUrl,
        referrer: sourceCtx.referrer,
      },
    });
    if (match.matched) refreshState = awaitState;
  }

  try {
    const result = await sendToDaemon(targetUrl, '', pageUrl, headers, { health, refreshState });
    if (!result.refreshed) {
      const displayTarget = extractFilenameFromUrl(targetUrl) || sanitizeUrlForDisplay(targetUrl);
      notifyUser('Download Added', displayTarget);
    }
  } catch (err) {
    notifyUser('Couldn’t add download', sanitizeErrorMessage(err) || 'Start the Velox desktop app first.');
  }
});

async function openDashboard(taskId) {
  const result = await ensureDaemonRunning({ reason: 'dashboard' });
  const session = daemonSession;
  if (!result.ok || !session || session.url !== daemonUrl) return { ok: false };
  const dashboard = new URL(session.url);
  if (taskId) dashboard.searchParams.set('refresh', taskId);
  dashboard.hash = `token=${session.token}`;
  await chrome.tabs.create({ url: dashboard.href, active: true });
  return { ok: true };
}

chrome.runtime.onMessage.addListener((msg, sender, sendResponse) => {
  if (!msg || !msg.type) return false;
  const knownTypes = new Set([
    'sync_now',
    'set_daemon_url',
    'ensure_daemon',
    'get_auto_start_status',
    'set_auto_start',
    'open_recapture_page',
    'get_api_session',
    'open_dashboard',
  ]);
  if (!knownTypes.has(msg.type)) return false;

  (async () => {
    try {
      if (msg.type === 'sync_now') {
        await loadConfig();
        clearStalePendingContexts();
        const health = await fetchHealth(1000);
        if (health) connectWebSocket();
        sendResponse({ ok: Boolean(health), daemonUrl });
      } else if (msg.type === 'set_daemon_url') {
        const target = parseLocalDaemonTarget(String(msg.daemonUrl || '').trim());
        if (!target) {
          sendResponse({
            ok: false,
            nonLocal: true,
            error: 'Only local loopback URLs (http://127.0.0.1, localhost, [::1]) are allowed.',
            daemonUrl,
          });
          return;
        }
        daemonUrl = target.url;
        daemonSession = null;
        syncAwaitRefreshState({ active: false });
        updateBadge();
        await chrome.storage.local.set({ daemonUrl });
        const prevWs = ws;
        ws = null;
        try {
          prevWs?.close();
        } catch (_) {}
        let health = await fetchHealth(1000);
        if (!health) {
          await ensureDaemonRunning({ force: true, reason: 'url_change' });
          health = await fetchHealth(1000);
        }
        if (health) connectWebSocket();
        sendResponse({ ok: Boolean(health), daemonUrl });
      } else if (msg.type === 'ensure_daemon') {
        await loadConfig();
        const result = await ensureDaemonRunning({
          force: Boolean(msg.force),
          reason: msg.reason || 'message',
        });
        sendResponse(result);
      } else if (msg.type === 'get_api_session' || msg.type === 'open_dashboard') {
        const senderURL = sender?.url;
        if (sender?.id !== chrome.runtime.id ||
            (senderURL !== chrome.runtime.getURL('popup.html') && senderURL !== chrome.runtime.getURL('sidepanel.html'))) {
          sendResponse({ ok: false, error: 'Velox extension page required' });
          return;
        }
        await loadConfig();
        if (msg.type === 'open_dashboard') {
          sendResponse(await openDashboard());
          return;
        }
        const result = await ensureDaemonRunning({ startIfNeeded: false, reason: 'popup_session' });
        const session = daemonSession;
        if (result.ok && session?.url === daemonUrl) {
          sendResponse({ ok: true, daemonUrl: session.url, token: session.token });
        } else {
          sendResponse({ ok: false, error: result.error || 'Velox daemon is offline' });
        }
      } else if (msg.type === 'get_auto_start_status') {
        await loadConfig();
        sendResponse({
          ok: true,
          autoStartEnabled,
          startingDaemon,
          lastAutoStartAttemptAt,
          lastAutoStartError,
          lastHealthError,
          nativeHostAvailable,
          daemonOnline,
          daemonUrl,
          extensionId: chrome.runtime?.id || '',
        });
      } else if (msg.type === 'set_auto_start') {
        autoStartEnabled = Boolean(msg.enabled);
        await chrome.storage.local.set({ autoStartEnabled });
        let ensureResult = null;
        if (autoStartEnabled && !daemonOnline) {
          ensureResult = await ensureDaemonRunning({ force: true, reason: 'enable_auto_start' });
        }
        sendResponse({ ok: true, autoStartEnabled, ensureResult });
      } else if (msg.type === 'open_recapture_page') {
        await loadConfig();
        clearStalePendingContexts();
        const health = await fetchHealth(1000);
        if (!health) {
          sendResponse({ ok: false, error: 'Velox daemon is offline' });
          return;
        }
        const awaitState = latestState.awaitRefresh;
        if (!awaitState || !awaitState.active || !awaitState.taskId || isAwaitRefreshStale(awaitState)) {
          clearStalePendingContexts();
          sendResponse({ ok: false, error: 'No active Auto Re-Capture state' });
          return;
        }
        if (!isHttpUrl(awaitState.pageUrl)) {
          sendResponse({ ok: false, error: 'No valid refresh page URL in active await state' });
          return;
        }
        const tab = await handleOpenRefreshPage(awaitState);
        if (!tab) {
          sendResponse({ ok: false, error: 'Failed to open refresh page tab' });
          return;
        }
        sendResponse({
          ok: true,
          taskId: awaitState.taskId,
          tabId: typeof tab.id === 'number' ? tab.id : null,
        });
      }
    } catch (err) {
      sendResponse({ ok: false, error: sanitizeErrorMessage(err) });
    }
  })();
  return true;
});

chrome.notifications?.onClicked?.addListener(async (notifId) => {
  if (!notifId || !notifId.startsWith('velox-expired-')) return;
  const taskId = notifId.slice('velox-expired-'.length);
  try {
    chrome.notifications.clear(notifId);
  } catch (_) {}
  if (!taskId) return;

  try {
    await loadConfig();
    await openDashboard(taskId);
  } catch (_) {}
});

// Recreating a named alarm on every service-worker wake postpones its next tick.
chrome.alarms.get('velox-keepalive').then(alarm => {
  if (!alarm) return chrome.alarms.create('velox-keepalive', { periodInMinutes: 1 });
}).catch(() => console.warn('Velox could not schedule the desktop connection check.'));
chrome.alarms.onAlarm.addListener(async (alarm) => {
  if (alarm.name === 'velox-keepalive') {
    await loadConfig();
    clearStalePendingContexts();
    await ensureDaemonRunning({ startIfNeeded: false, reason: 'alarm' });
  }
});

chrome.runtime.onInstalled.addListener(async () => {
  registerContextMenus();
  await loadConfig();
  await ensureDaemonRunning({ force: true, reason: 'installed' });
});

chrome.runtime.onStartup.addListener(async () => {
  registerContextMenus();
  await loadConfig();
  await ensureDaemonRunning({ force: true, reason: 'startup' });
});

(async () => {
  await loadConfig();
  const health = await fetchHealth(1000);
  if (health) {
    connectWebSocket();
  } else {
    await ensureDaemonRunning({ force: false, reason: 'sw_boot' });
  }
})();
