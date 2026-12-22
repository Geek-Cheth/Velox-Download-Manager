(() => {
  const el = Object.fromEntries(Array.from(document.querySelectorAll('[id]'), node => [node.id, node]));
  const state = {
    online: false,
    downloads: [],
    awaitRefresh: { active: false },
    settings: { interceptEnabled: false },
    globalSpeed: 0,
    activeCount: 0,
  };
  let ws = null;
  let reconnectTimer = null;
  let apiSession = null;
  let connecting = null;
  let editor = null;
  let platform;
  let windowId;
  let hostMissing = false;
  const cards = new Map();

  function text(node, value) {
    if (node.textContent !== value) node.textContent = value;
  }

  function hide(node, hidden) {
    if (node.hidden !== hidden) node.hidden = hidden;
  }

  function label(button, title) {
    if (button.title === title) return;
    button.title = title;
    button.setAttribute('aria-label', title);
  }

  function applyTheme(theme) {
    const clean = theme === 'light' ? 'light' : 'dark';
    document.documentElement.dataset.theme = clean;
    label(el.themeToggleBtn, clean === 'light' ? 'Switch to dark mode' : 'Switch to light mode');
    try {
      localStorage.setItem('velox_theme', clean);
    } catch (_) {}
  }

  try {
    applyTheme(localStorage.getItem('velox_theme'));
  } catch (_) {
    applyTheme('dark');
  }
  el.themeToggleBtn.addEventListener('click', async () => {
    const next = document.documentElement.dataset.theme === 'light' ? 'dark' : 'light';
    applyTheme(next);
    try {
      await chrome.storage.local.set({ veloxTheme: next });
    } catch (_) {}
  });
  chrome.storage.onChanged?.addListener((changes, area) => {
    if (area === 'local' && changes.veloxTheme) applyTheme(changes.veloxTheme.newValue);
  });

  function formatBytes(bytes) {
    if (!Number.isFinite(bytes) || bytes < 0) return 'Unknown';
    if (bytes === 0) return '0 B';
    const units = ['B', 'KB', 'MB', 'GB', 'TB'];
    const i = Math.min(units.length - 1, Math.floor(Math.log(bytes) / Math.log(1024)));
    const val = bytes / Math.pow(1024, i);
    return `${val >= 100 || i === 0 ? val.toFixed(0) : val.toFixed(1)} ${units[i]}`;
  }

  function formatSpeed(bps) {
    return `${formatBytes(bps || 0)}/s`;
  }

  function formatETA(sec) {
    const d = Math.floor(sec / 86400);
    const h = Math.floor((sec % 86400) / 3600);
    const m = Math.floor((sec % 3600) / 60);
    const s = Math.floor(sec % 60);
    if (d > 0) return `${d}d ${h}h`;
    if (h > 0) return `${h}h ${m}m`;
    if (m > 0) return `${m}m ${s}s`;
    return `${s}s`;
  }

  function message(err) {
    const detail = String(err?.message || err || 'Something went wrong. Please try again.');
    if (/no active auto re-capture/i.test(detail)) return 'Velox is no longer waiting for a link. Choose Update link to try again.';
    if (/no valid refresh page/i.test(detail)) return 'Enter the address of the original download page.';
    if (/update the Velox daemon/i.test(detail)) return 'Update Velox on this computer, then run setup again.';
    if (/native messaging timed out/i.test(detail)) return 'Velox took too long to respond. Try starting it again.';
    if (/failed to fetch/i.test(detail)) return 'Could not reach Velox. Check the connection and try again.';
    return detail.replace(/(?:Velox |local )?daemon\b/gi, 'Velox');
  }

  function showError(err) {
    el.notice.hidden = false;
    text(el.noticeText, message(err));
  }

  el.dismissNotice.addEventListener('click', () => { el.notice.hidden = true; });

  // Keep the initiating control focusable while blocking duplicate submissions.
  async function run(control, action, onError = showError) {
    if (control.getAttribute('aria-disabled') === 'true') return;
    control.setAttribute('aria-disabled', 'true');
    el.notice.hidden = true;
    try {
      await action();
    } catch (err) {
      onError(err);
    } finally {
      control.removeAttribute('aria-disabled');
    }
  }

  async function api(path, options = {}, retryUnauthorized = true) {
    if (!apiSession) {
      const session = await chrome.runtime.sendMessage({ type: 'get_api_session' });
      if (!session?.ok || !session.daemonUrl || !/^[0-9a-f]{64}$/.test(session.token || '')) {
        throw new Error(session?.error || 'Velox is offline');
      }
      apiSession = session;
      if (document.activeElement !== el.daemonUrlInput) el.daemonUrlInput.value = session.daemonUrl;
    }
    const session = apiSession;
    let res;
    try {
      res = await fetch(`${session.daemonUrl}${path}`, {
        ...options,
        headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${session.token}`, ...(options.headers || {}) },
        redirect: 'error',
      });
    } catch (err) {
      if (apiSession === session) apiSession = null;
      throw err;
    }
    const data = await res.json().catch(() => ({}));
    if (!res.ok) {
      if (res.status === 401) {
        if (apiSession === session) apiSession = null;
        if (retryUnauthorized) return api(path, options, false);
      }
      throw new Error(data.error || `HTTP ${res.status}`);
    }
    return data;
  }

  // The server broadcasts a snapshot after changes. Only fetch one if live updates are unavailable.
  async function change(path, method, body) {
    const result = await api(path, { method, body: JSON.stringify(body) });
    if (ws?.readyState !== WebSocket.OPEN) connect();
    return result;
  }

  const statusLabels = {
    queued: 'Queued', probing: 'Checking link', downloading: 'Downloading',
    paused: 'Paused', completed: 'Finished', canceled: 'Canceled',
    link_expired: 'Link expired', error: 'Failed', retrying: 'Retrying',
  };

  function finished(task) {
    return task.status === 'completed' || task.status === 'canceled';
  }

  // Parse icons and controls once. All download data goes through DOM properties.
  const template = document.createElement('template');
  template.innerHTML = `
    <li class="card">
      <div class="row">
        <h3 dir="auto"></h3>
        <div class="actions" role="group">
          <button class="icon" data-action="resume" title="Retry now" aria-label="Retry now">
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6 4 20 12 6 20Z"/></svg>
          </button>
          <button class="icon" data-toggle>
            <svg viewBox="0 0 24 24" aria-hidden="true"><path/></svg>
          </button>
          <button class="icon" data-action="refresh" aria-expanded="false" aria-controls="inlineRefreshPanel" title="Update link" aria-label="Update link">
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M10 13a5 5 0 0 0 7.54.54l3-3a5 5 0 0 0-7.07-7.07l-1.72 1.71M14 11a5 5 0 0 0-7.54-.54l-3 3a5 5 0 0 0 7.07 7.07l1.71-1.71"/></svg>
            <span hidden>Update link</span>
          </button>
          <button class="icon" data-action="speed" aria-expanded="false" aria-controls="inlineSpeedPanel">
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="m12 14 4-4M3.34 19a10 10 0 1 1 17.32 0"/></svg>
          </button>
          <button class="icon" data-action="delete">
            <svg viewBox="0 0 24 24" aria-hidden="true"><path d="M3 6h18M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6M8 6V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2"/></svg>
          </button>
        </div>
      </div>
      <div class="meta"><strong></strong><span class="figure rate"></span></div>
      <progress max="100"></progress>
      <div class="meta figure size"><span></span><span></span></div>
      <p class="card-error" hidden></p>
    </li>`;

  function createCard(id) {
    const node = template.content.firstElementChild.cloneNode(true);
    node.dataset.id = id;
    const find = selector => node.querySelector(selector);
    return {
      node, name: find('h3'), actions: find('.actions'), toggle: find('[data-toggle]'),
      retry: find('[data-action="resume"]'), refresh: find('[data-action="refresh"]'),
      speed: find('[data-action="speed"]'), remove: find('[data-action="delete"]'),
      status: find('strong'), rate: find('.rate'), progress: find('progress'),
      size: find('.size').firstElementChild, percent: find('.size').lastElementChild,
      error: find('.card-error'),
    };
  }

  function updateControls(card, task) {
    const { status, speedLimitKbps: limit } = task;
    const expired = status === 'link_expired';
    const resume = status === 'paused' || status === 'error';
    card.retry.hidden = !expired && status !== 'retrying';
    card.retry.dataset.action = expired ? 'retry' : 'resume';
    label(card.retry, expired ? 'Retry original link' : 'Retry now');
    card.toggle.hidden = expired || finished(task);
    card.toggle.dataset.action = resume ? 'resume' : 'pause';
    label(card.toggle, resume ? 'Resume' : 'Pause');
    card.toggle.querySelector('path').setAttribute('d', resume ? 'M6 4 20 12 6 20Z' : 'M8 5v14M16 5v14');
    card.refresh.hidden = !['paused', 'link_expired', 'error', 'queued', 'retrying'].includes(status);
    card.refresh.className = expired ? 'primary' : 'icon';
    card.refresh.querySelector('span').hidden = !expired;
    card.speed.hidden = finished(task);
    card.speed.classList.toggle('limited', limit > 0);
    label(card.speed, limit > 0 ? `Change speed limit (${formatSpeed(limit * 1024)})` : 'Set speed limit');
    label(card.remove, finished(task) ? 'Remove from list' : 'Remove download');
    if (card.actions.contains(document.activeElement) && document.activeElement.hidden) {
      card.actions.querySelector('button:not([hidden])').focus({ preventScroll: true });
    }
  }

  const visibleFields = ['filename', 'url', 'status', 'downloaded', 'totalSize', 'speed',
    'eta', 'speedLimitKbps', 'retryCount', 'maxRetries', 'error',
    'effectiveConnections', 'connections', 'recoveryReason'];

  function updateCard(card, task) {
    const prev = card.task;
    card.task = task;
    if (prev && visibleFields.every(key => prev[key] === task[key])) return;
    if (!prev || prev.filename !== task.filename || prev.url !== task.url) {
      const name = task.filename || task.originalFilename || 'Download';
      text(card.name, name);
      card.name.title = name;
      card.actions.setAttribute('aria-label', `Actions for ${name}`);
      card.progress.setAttribute('aria-label', `Download progress for ${name}`);
    }
    if (!prev || prev.status !== task.status || prev.speedLimitKbps !== task.speedLimitKbps) {
      updateControls(card, task);
    }
    const { status, downloaded, totalSize, speed, eta } = task;
    const statusText = status === 'retrying' && task.retryCount > 0
      ? `Retry ${task.retryCount}/${task.maxRetries || 10}` : statusLabels[status] || status;
    const reduced = ['downloading', 'probing', 'queued', 'retrying'].includes(status) &&
      task.effectiveConnections > 0 && task.effectiveConnections < task.connections;
    text(card.status, reduced ? `${statusText} · ${task.effectiveConnections}/${task.connections} conn` : statusText);
    const rate = status === 'downloading' ? formatSpeed(speed) : '';
    const time = status === 'downloading' && eta > 0 ? ` · ${formatETA(eta)} left` : '';
    const size = formatBytes(downloaded);
    text(card.rate, finished(task) ? size : rate + time);
    const known = totalSize > 0;
    hide(card.progress, finished(task) || !known);
    hide(card.size.parentElement, finished(task));
    if (!finished(task)) {
      const pct = known ? Math.max(0, Math.min(100, (downloaded / totalSize) * 100)) : 0;
      if (card.progress.value !== pct || !card.progress.hasAttribute('value')) card.progress.value = pct;
      text(card.size, known ? `${size} / ${formatBytes(totalSize)}` : `${size} downloaded`);
      text(card.percent, known ? `${Math.floor(pct)}%` : '');
    }
    hide(card.error, !task.error);
    text(card.error, task.error ? message(task.error) : '');
  }

  function renderDownloads() {
    const list = el.downloadsContainer;
    const ids = new Set(state.downloads.map(task => task.id));
    let restoreFocus = false;
    for (const [id, card] of cards) {
      if (ids.has(id)) continue;
      if (card.node.contains(document.activeElement)) restoreFocus = true;
      card.node.remove();
      cards.delete(id);
    }
    let next = list.firstElementChild;
    let longest = 0;
    let hasFinished = false;
    for (const task of state.downloads) {
      let card = cards.get(task.id);
      if (!card) {
        card = createCard(task.id);
        cards.set(task.id, card);
      }
      updateCard(card, task);
      // Newest first: prepending new downloads leaves existing controls attached.
      if (card.node !== next) {
        const focused = document.activeElement;
        list.insertBefore(card.node, next);
        if (card.node.contains(focused)) focused.focus({ preventScroll: true });
      }
      next = card.node.nextElementSibling;
      if (finished(task)) hasFinished = true;
      if (task.status === 'downloading' && task.eta > longest) longest = task.eta;
    }
    if (editor && (!ids.has(editor.id) || finished(cards.get(editor.id).task) || editor.trigger.hidden)) closeEditor();
    if (restoreFocus || (!hasFinished && document.activeElement === el.clearDoneBtn)) el.quickUrl.focus();
    hide(el.clearDoneBtn, !hasFinished);
    hide(el.emptyState, ids.size !== 0);
    text(el.footerCount, String(ids.size));
    text(el.activeCount, `${state.activeCount} active`);
    text(el.footerSpeed, formatSpeed(state.globalSpeed) + (longest ? ` · ~${formatETA(longest)} left` : ''));
  }

  function renderAwait() {
    const waiting = state.awaitRefresh;
    hide(el.awaitBanner, !state.online || !waiting.active);
    if (!waiting.active) {
      if (el.awaitBanner.contains(refreshPageError)) refreshPageError.remove();
      return;
    }
    text(el.awaitFilename, waiting.filename || waiting.taskId);
    hide(el.awaitOpenBtn, !waiting.pageUrl);
  }

  function setOnline(online) {
    state.online = online;
    if (online) hostMissing = false;
    text(el.statusDot, online ? 'Connected' : 'Offline');
    el.statusDot.classList.toggle('online', online);
    el.interceptToggle.disabled = !online;
    el.offlineBox.hidden = online;
    el.listHeader.hidden = !online;
    el.downloadsContainer.hidden = !online;
    if (editor) editor.panel.hidden = !online;
    if (!online) {
      el.emptyState.hidden = true;
      el.awaitBanner.hidden = true;
      text(el.activeCount, 'Browser handles downloads');
      text(el.footerSpeed, '');
    }
  }

  function applySnapshot(snap) {
    if (!state.online) setOnline(true);
    state.downloads = Array.isArray(snap.downloads) ? snap.downloads : [];
    state.awaitRefresh = snap.awaitRefresh || { active: false };
    state.settings = snap.settings || state.settings;
    state.globalSpeed = snap.globalSpeed || 0;
    state.activeCount = snap.activeCount || 0;
    const enabled = Boolean(state.settings.interceptEnabled);
    if (el.interceptToggle.checked !== enabled && !el.interceptToggle.hasAttribute('aria-disabled')) {
      el.interceptToggle.checked = enabled;
    }
    renderAwait();
    renderDownloads();
  }

  function showOffline(result) {
    setOnline(false);
    if (result) hostMissing = Boolean(result.nativeHostMissing);
    const missing = hostMissing;
    const supported = !platform || (platform.os === 'win' && ['x86-64', 'arm64'].includes(platform.arch)) || (platform.os === 'linux' && platform.arch === 'x86-64');
    el.offlineSetupHint.hidden = !missing || !supported;
    el.startDaemonBtn.hidden = el.connectForm.hidden = !supported;
    if (!supported) {
      text(el.offlineTitle, 'Desktop app unavailable');
      text(el.offlineDesc, 'Velox currently supports Windows (x64 and ARM64) and Linux (x64). Your browser will handle downloads here.');
      return;
    }
    text(el.offlineTitle, missing ? 'Set up Velox' : 'Velox is offline');
    if (missing) {
      const windows = platform ? platform.os === 'win' : /Windows/i.test(navigator.userAgent);
      const shell = windows ? 'PowerShell' : 'a terminal';
      const binary = windows ? '.\\dlm-windows-amd64.exe' : './dlm-linux-amd64';
      text(el.offlineDesc, `Keep the Velox desktop app in a permanent folder. Open ${shell} in that folder (dist if you have the full project), run this command, then select Start Velox.`);
      const makeExecutable = windows ? '' : `chmod +x ${binary} && `;
      text(el.setupCmdText, `${makeExecutable}${binary} --install --extension-id ${chrome.runtime.id}`);
      text(el.setupExtId, result.extensionId || chrome.runtime.id);
    } else {
      text(el.offlineDesc, result?.error ? message(result.error) : 'Start Velox on this computer to manage your downloads.');
    }
  }

  function scheduleReconnect() {
    if (reconnectTimer) return;
    reconnectTimer = setTimeout(async () => {
      reconnectTimer = null;
      if (!await connect()) scheduleReconnect();
    }, 2000);
  }

  function connectWS() {
    if (!apiSession || ws) return;
    const wsUrl = apiSession.daemonUrl.replace(/^http/i, 'ws') + '/api/ws';
    let socket;
    try {
      socket = new WebSocket(wsUrl, ['velox', `auth.${apiSession.token}`]);
      ws = socket;
    } catch (_) {
      scheduleReconnect();
      return;
    }
    socket.onmessage = event => {
      if (ws !== socket) return;
      let msg;
      try {
        msg = JSON.parse(event.data);
      } catch (_) {
        return;
      }
      if (!msg.data) return;
      if (msg.type === 'state') {
        applySnapshot(msg.data);
      } else if (msg.type === 'await_refresh') {
        state.awaitRefresh = msg.data;
        renderAwait();
      } else if (msg.type === 'link_expired' && msg.data.id) {
        const idx = state.downloads.findIndex(d => d.id === msg.data.id);
        if (idx >= 0) state.downloads[idx] = msg.data;
        else state.downloads.unshift(msg.data);
        renderDownloads();
        if (!editor && document.activeElement === document.body && !el.removeDialog.open) {
          openEditor(msg.data.id, 'refresh', false);
        }
      }
    };
    socket.onclose = () => {
      if (ws !== socket) return;
      ws = null;
      apiSession = null;
      showOffline();
      scheduleReconnect();
    };
    socket.onerror = () => socket.close();
  }

  async function loadDownloads(start) {
    let snapshot;
    try {
      snapshot = await api('/api/downloads');
    } catch (_) {
      if (!start) {
        showOffline();
        return false;
      }
      text(el.statusDot, 'Starting…');
      text(el.startDaemonBtn, 'Starting…');
      const result = await chrome.runtime.sendMessage({ type: 'ensure_daemon', force: true, reason: 'popup' });
      if (!result?.ok) {
        showOffline(result);
        return false;
      }
      apiSession = null;
      snapshot = await api('/api/downloads');
    }
    applySnapshot(snapshot);
    clearTimeout(reconnectTimer);
    reconnectTimer = null;
    connectWS();
    return true;
  }

  function connect(start = false) {
    if (connecting) return connecting;
    el.startDaemonBtn.disabled = true;
    el.saveDaemonUrlBtn.disabled = true;
    connecting = loadDownloads(start).catch(err => {
      showOffline({ error: err });
      return false;
    }).finally(() => {
      connecting = null;
      el.startDaemonBtn.disabled = false;
      el.saveDaemonUrlBtn.disabled = false;
      text(el.startDaemonBtn, 'Start Velox');
    });
    return connecting;
  }

  const refreshPageError = document.createElement('p');
  refreshPageError.className = 'card-error';
  refreshPageError.setAttribute('role', 'alert');

  function showRefreshPageError(container, err) {
    refreshPageError.textContent = message(err);
    container.append(refreshPageError);
  }

  async function openRecapturePage() {
    const result = await chrome.runtime.sendMessage({ type: 'open_recapture_page' });
    if (!result?.ok) throw new Error(result?.error || 'Could not open the original page.');
  }

  function closeEditor() {
    if (!editor) return;
    const { panel, trigger } = editor;
    const restore = panel.contains(document.activeElement);
    editor = null;
    panel.hidden = true;
    trigger.setAttribute('aria-expanded', 'false');
    if (restore) (trigger.isConnected && !trigger.hidden ? trigger : el.quickUrl).focus();
  }

  function openEditor(id, type, focus = true) {
    const card = cards.get(id);
    if (!card) return;
    const trigger = card[type];
    if (editor?.trigger === trigger) {
      closeEditor();
      return;
    }
    closeEditor();
    refreshPageError.remove();
    let panel, input;
    if (type === 'speed') {
      panel = el.inlineSpeedPanel;
      input = el.inlineSpeedInput;
      const current = String(card.task.speedLimitKbps || 0);
      text(el.inlineSpeedName, card.name.title);
      input.value = current;
      for (const btn of el.inlineSpeedPresets.children) {
        btn.setAttribute('aria-pressed', String(btn.dataset.speedPreset === current));
      }
    } else {
      panel = el.inlineRefreshPanel;
      input = el.inlineRefreshPageUrl;
      text(el.inlineRefreshName, card.name.title);
      input.value = card.task.pageUrl || '';
      el.inlineRefreshNewUrl.value = '';
    }
    editor = { id, panel, trigger };
    trigger.setAttribute('aria-expanded', 'true');
    panel.hidden = false;
    if (focus) {
      panel.scrollIntoView({ block: 'nearest' });
      input.focus({ preventScroll: true });
      input.select();
    }
  }

  el.closeInlineRefreshBtn.addEventListener('click', closeEditor);
  el.closeInlineSpeedBtn.addEventListener('click', closeEditor);
  document.addEventListener('keydown', event => {
    if (event.key !== 'Escape' || !editor || el.removeDialog.open) return;
    event.preventDefault();
    closeEditor();
  });

  function submitEdit(action) {
    const current = editor;
    if (!current) return;
    refreshPageError.remove();
    run(current.panel, async () => {
      await action(`/api/downloads/${encodeURIComponent(current.id)}`);
      if (editor === current) closeEditor();
    }, err => {
      if (editor === current) showRefreshPageError(current.panel, err);
      else showError(err);
    });
  }

  function applyInlineSpeed(kbps) {
    submitEdit(path => change(`${path}/speed-limit`, 'PUT', { speedLimitKbps: Number(kbps) }));
  }

  el.inlineSpeedPresets.addEventListener('click', e => {
    const preset = e.target.closest('[data-speed-preset]');
    if (preset) applyInlineSpeed(preset.dataset.speedPreset);
  });
  el.inlineSpeedForm.addEventListener('submit', e => {
    e.preventDefault();
    applyInlineSpeed(el.inlineSpeedInput.value);
  });
  function confirmRestartIfNeeded(task) {
    if (!task || !(task.downloaded > 0 && (task.supportsRange === false || task.totalSize <= 0))) return true;
    return window.confirm('This download cannot resume from saved progress. Retrying will restart from the beginning. Continue?');
  }
  el.inlineRetryOriginal.addEventListener('click', () => {
    const card = editor && cards.get(editor.id);
    if (!card || !confirmRestartIfNeeded(card.task)) return;
    submitEdit(path => change(`${path}/action`, 'POST', { action: 'retry' }));
  });
  el.inlineRetrySingle.addEventListener('click', () => {
    const card = editor && cards.get(editor.id);
    if (!card || !confirmRestartIfNeeded(card.task)) return;
    submitEdit(path => change(`${path}/action`, 'POST', { action: 'retry', connections: 1 }));
  });
  el.pageForm.addEventListener('submit', e => {
    e.preventDefault();
    const pageUrl = el.inlineRefreshPageUrl.value.trim();
    submitEdit(async path => {
      await change(`${path}/await-refresh`, 'POST', { active: true, openPage: false, pageUrl });
      await openRecapturePage();
    });
  });
  el.inlineManualRefreshForm.addEventListener('submit', e => {
    e.preventDefault();
    const url = el.inlineRefreshNewUrl.value.trim();
    submitEdit(path => change(`${path}/refresh-url`, 'PUT', { url }));
  });
  el.awaitOpenBtn.addEventListener('click', () => {
    refreshPageError.remove();
    run(el.awaitOpenBtn, openRecapturePage, err => showRefreshPageError(el.awaitBanner, err));
  });
  el.awaitCancelBtn.addEventListener('click', () => {
    run(el.awaitCancelBtn, () => change('/api/await-refresh/cancel', 'POST'));
  });

  el.interceptToggle.addEventListener('click', event => {
    if (el.interceptToggle.hasAttribute('aria-disabled')) event.preventDefault();
  });
  el.interceptToggle.addEventListener('change', () => {
    const toggle = el.interceptToggle;
    run(toggle, async () => {
      state.settings = await change('/api/settings', 'PUT', { interceptEnabled: toggle.checked });
      toggle.checked = state.settings.interceptEnabled;
      await chrome.runtime.sendMessage({ type: 'sync_now' });
    }, err => {
      toggle.checked = state.settings.interceptEnabled;
      showError(err);
    });
  });
  el.openSidepanelBtn.addEventListener('click', () => {
    run(el.openSidepanelBtn, async () => {
      if (!chrome.sidePanel?.open || !Number.isInteger(windowId)) {
        throw new Error('The side panel is unavailable in this window.');
      }
      await chrome.sidePanel.open({ windowId });
      window.close();
    });
  });
  el.openDashboardBtn.addEventListener('click', () => {
    run(el.openDashboardBtn, async () => {
      if (!state.online && !await connect(true)) return;
      const result = await chrome.runtime.sendMessage({ type: 'open_dashboard' });
      if (!result?.ok) throw new Error(result?.error || 'Could not open the dashboard.');
    });
  });
  el.startDaemonBtn.addEventListener('click', () => run(el.startDaemonBtn, () => connect(true)));
  el.copySetupCmdBtn.addEventListener('click', () => {
    run(el.copySetupCmdBtn, async () => {
      await navigator.clipboard.writeText(el.setupCmdText.textContent);
      text(el.copySetupCmdBtn, 'Copied');
      setTimeout(() => text(el.copySetupCmdBtn, 'Copy'), 1200);
    });
  });
  el.quickAddForm.addEventListener('submit', e => {
    e.preventDefault();
    const url = el.quickUrl.value.trim();
    if (!url) return;
    run(el.quickAddForm.querySelector('button'), async () => {
      if (!state.online && !await connect(true)) return;
      await change('/api/downloads', 'POST', { url });
      if (el.quickUrl.value.trim() === url) el.quickUrl.value = '';
    });
  });
  function clearFinished() {
    run(el.clearDoneBtn, () => change('/api/downloads/clear-completed', 'POST'));
  }
  el.clearDoneBtn.addEventListener('click', () => {
    if (!state.downloads.some(task => task.status === 'canceled')) return clearFinished();
    el.clearDialog.returnValue = '';
    el.clearDialog.showModal();
  });
  el.clearDialog.addEventListener('close', () => {
    if (el.clearDialog.returnValue === 'clear' && state.online) clearFinished();
  });
  el.connectForm.addEventListener('submit', e => {
    e.preventDefault();
    const raw = el.daemonUrlInput.value.trim().replace(/\/+$/, '');
    run(el.saveDaemonUrlBtn, async () => {
      clearTimeout(reconnectTimer);
      reconnectTimer = null;
      const res = await chrome.runtime.sendMessage({ type: 'set_daemon_url', daemonUrl: raw });
      if (res?.nonLocal) throw new Error('Use a local address such as http://127.0.0.1:6888.');
      if (!res?.daemonUrl) throw new Error(res?.error || 'Could not connect to Velox.');
      el.daemonUrlInput.value = res.daemonUrl;
      apiSession = null;
      ws?.close();
      ws = null;
      await connect();
    });
  });

  function taskAction(card, action, button) {
    const body = action === 'delete' ? { action, deleteFile: false } : { action };
    const current = editor;
    run(button, async () => {
      await change(`/api/downloads/${encodeURIComponent(card.task.id)}/action`, 'POST', body);
      if (action === 'retry' && editor === current && current?.trigger === card.refresh) closeEditor();
    });
  }

  el.downloadsContainer.addEventListener('click', e => {
    const button = e.target.closest('[data-action]');
    if (!button || button.hasAttribute('aria-disabled')) return;
    const id = button.closest('.card').dataset.id;
    const card = cards.get(id);
    const action = button.dataset.action;
    if (action === 'speed' || action === 'refresh') {
      openEditor(id, action);
    } else if (action === 'delete' && card.task.status !== 'completed') {
      text(el.removeName, card.name.title);
      el.removeDialog.returnValue = '';
      el.removeDialog.showModal();
      el.removeDialog.addEventListener('close', () => {
        if (el.removeDialog.returnValue === 'remove' && cards.get(id) === card && state.online) {
          taskAction(card, action, button);
        }
      }, { once: true });
    } else if (action === 'retry') {
      if (!confirmRestartIfNeeded(card.task)) return;
      taskAction(card, action, button);
    } else {
      taskAction(card, action, button);
    }
  });

  async function init() {
    if (document.body.dataset.mode === 'popup') {
      el.openSidepanelBtn.disabled = true;
      try { windowId = (await chrome.windows.getCurrent()).id; } catch (_) {}
      el.openSidepanelBtn.disabled = false;
    }
    try {
      platform = await chrome.runtime.getPlatformInfo();
    } catch (_) {}
    try {
      const stored = await chrome.storage.local.get(['daemonUrl', 'veloxTheme']);
      if (stored.veloxTheme) applyTheme(stored.veloxTheme);
      if (stored.daemonUrl) el.daemonUrlInput.value = stored.daemonUrl.replace(/\/+$/, '');
    } catch (_) {}
    await connect(true);
  }

  init();
})();
