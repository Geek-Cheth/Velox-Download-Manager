(() => {
  const state = {
    downloads: [],
    awaitRefresh: { active: false },
    settings: {},
    globalSpeed: 0,
    activeCount: 0,
    statusFilter: 'all',
    categoryFilter: 'all',
    search: '',
    refreshTaskId: null,
    speedTaskId: null,
  };

  const el = {
    connPill: document.getElementById('connPill'),
    connDot: document.getElementById('connDot'),
    connText: document.getElementById('connText'),
    speedPill: document.getElementById('speedPill'),
    globalSpeed: document.getElementById('globalSpeed'),
    speedTrace: document.getElementById('speedTrace'),
    folderName: document.getElementById('folderName'),
    awaitBanner: document.getElementById('awaitBanner'),
    awaitFilename: document.getElementById('awaitFilename'),
    awaitPageUrl: document.getElementById('awaitPageUrl'),
    awaitOpenPageBtn: document.getElementById('awaitOpenPageBtn'),
    cancelAwaitBtn: document.getElementById('cancelAwaitBtn'),
    countAll: document.getElementById('countAll'),
    countActive: document.getElementById('countActive'),
    countAttention: document.getElementById('countAttention'),
    countCompleted: document.getElementById('countCompleted'),
    categoryFilter: document.getElementById('categoryFilter'),
    clearCompletedBtn: document.getElementById('clearCompletedBtn'),
    downloadList: document.getElementById('downloadList'),
    emptyState: document.getElementById('emptyState'),
    emptyTitle: document.getElementById('emptyTitle'),
    emptyHint: document.getElementById('emptyHint'),
    resetFilters: document.getElementById('resetFilters'),
    removeForm: document.getElementById('removeForm'),
    removeFile: document.getElementById('removeFile'),
    searchInput: document.getElementById('searchInput'),
    addForm: document.getElementById('addForm'),
    addUrl: document.getElementById('addUrl'),
    addFilename: document.getElementById('addFilename'),
    addConnections: document.getElementById('addConnections'),
    addPageUrl: document.getElementById('addPageUrl'),
    addSaveDir: document.getElementById('addSaveDir'),
    addSpeedLimit: document.getElementById('addSpeedLimit'),
    refreshModal: document.getElementById('refreshModal'),
    refreshFilename: document.getElementById('refreshFilename'),
    refreshProgressInfo: document.getElementById('refreshProgressInfo'),
    refreshError: document.getElementById('refreshError'),
    refreshRetryOriginal: document.getElementById('refreshRetryOriginal'),
    refreshRetryFewer: document.getElementById('refreshRetryFewer'),
    refreshRetrySingle: document.getElementById('refreshRetrySingle'),
    refreshPageUrl: document.getElementById('refreshPageUrl'),
    startAwaitRefreshBtn: document.getElementById('startAwaitRefreshBtn'),
    manualRefreshForm: document.getElementById('manualRefreshForm'),
    refreshNewUrl: document.getElementById('refreshNewUrl'),
    refreshCookie: document.getElementById('refreshCookie'),
    refreshReferer: document.getElementById('refreshReferer'),
    refreshClearCookie: document.getElementById('refreshClearCookie'),
    refreshClearReferer: document.getElementById('refreshClearReferer'),
    speedModal: document.getElementById('speedModal'),
    speedModalFilename: document.getElementById('speedModalFilename'),
    speedPresets: document.getElementById('speedPresets'),
    speedForm: document.getElementById('speedForm'),
    speedLimitInput: document.getElementById('speedLimitInput'),
    settingsForm: document.getElementById('settingsForm'),
    setDownloadDir: document.getElementById('setDownloadDir'),
    setConnections: document.getElementById('setConnections'),
    setAutoReduceConnections: document.getElementById('setAutoReduceConnections'),
    setConcurrent: document.getElementById('setConcurrent'),
    setMinSize: document.getElementById('setMinSize'),
    setIntercept: document.getElementById('setIntercept'),
    toastContainer: document.getElementById('toastContainer'),
    themeToggleBtn: document.getElementById('themeToggleBtn'),
  };

  const ICONS = {
    pause: '<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><rect x="6" y="4" width="4" height="16" rx="1"/><rect x="14" y="4" width="4" height="16" rx="1"/></svg>',
    play: '<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><polygon points="6 4 20 12 6 20 6 4"/></svg>',
    retry: '<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M3 12a9 9 0 1 0 3-6.7L3 8"/><path d="M3 3v5h5"/></svg>',
    refresh: '<svg viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M10 13a5 5 0 0 0 7.54.54l3-3a5 5 0 0 0-7.07-7.07l-1.72 1.71"/><path d="M14 11a5 5 0 0 0-7.54-.54l-3 3a5 5 0 0 0 7.07 7.07l1.71-1.71"/></svg>',
    gauge: '<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="m12 14 4-4"/><path d="M3.34 19a10 10 0 1 1 17.32 0"/></svg>',
    cancel: '<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><path d="M18 6 6 18M6 6l12 12"/></svg>',
    trash: '<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M3 6h18"/><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6"/><path d="M8 6V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2"/></svg>',
    external: '<svg viewBox="0 0 24 24" width="13" height="13" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M15 3h6v6"/><path d="M10 14 21 3"/><path d="M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6"/></svg>',
  };

  function categoryIcon(category) {
    switch (category) {
      case 'compressed':
        return '<svg viewBox="0 0 24 24" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M21 8v13H3V8"/><path d="M1 3h22v5H1z"/><path d="M10 12h4"/></svg>';
      case 'video':
        return '<svg viewBox="0 0 24 24" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><rect x="2" y="6" width="14" height="12" rx="2"/><path d="m22 8-6 4 6 4V8z"/></svg>';
      case 'audio':
        return '<svg viewBox="0 0 24 24" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M9 18V5l12-2v13"/><circle cx="6" cy="18" r="3"/><circle cx="18" cy="16" r="3"/></svg>';
      case 'document':
        return '<svg viewBox="0 0 24 24" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z"/><path d="M14 2v6h6"/><path d="M16 13H8M16 17H8"/></svg>';
      case 'program':
        return '<svg viewBox="0 0 24 24" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><rect x="4" y="4" width="16" height="16" rx="2"/><path d="M9 9h6v6H9z"/></svg>';
      default:
        return '<svg viewBox="0 0 24 24" width="16" height="16" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z"/><path d="M14 2v6h6"/></svg>';
    }
  }

  function applyTheme(theme) {
    const clean = theme === 'light' ? 'light' : 'dark';
    document.documentElement.setAttribute('data-theme', clean);
    try {
      localStorage.setItem('velox_theme', clean);
    } catch (_) {}
    if (el.themeToggleBtn) {
      el.themeToggleBtn.title = clean === 'light' ? 'Switch to dark mode' : 'Switch to light mode';
      el.themeToggleBtn.setAttribute('aria-label', el.themeToggleBtn.title);
    }
  }

  function initTheme() {
    let saved = 'dark';
    try {
      saved = localStorage.getItem('velox_theme') || 'dark';
    } catch (_) {}
    applyTheme(saved);
    if (el.themeToggleBtn) {
      el.themeToggleBtn.addEventListener('click', () => {
        const cur = document.documentElement.getAttribute('data-theme') === 'light' ? 'light' : 'dark';
        applyTheme(cur === 'dark' ? 'light' : 'dark');
      });
    }
  }

  function escapeHtml(str) {
    return String(str ?? '')
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;')
      .replace(/'/g, '&#39;');
  }

  function isHttpUrl(value) {
    try {
      return /^https?:\/\/[^/\\\s?#]/i.test(value) && Boolean(new URL(value).hostname);
    } catch {
      return false;
    }
  }

  function formatBytes(bytes) {
    if (bytes === undefined || bytes === null || bytes < 0) return 'Unknown';
    if (bytes === 0) return '0 B';
    const units = ['B', 'KB', 'MB', 'GB', 'TB'];
    const i = Math.max(0, Math.min(units.length - 1, Math.floor(Math.log(bytes) / Math.log(1024))));
    const val = bytes / Math.pow(1024, i);
    return `${val >= 100 || i === 0 ? val.toFixed(0) : val.toFixed(1)} ${units[i]}`;
  }

  function formatSpeed(bps) {
    if (!bps || bps <= 0) return '0 B/s';
    return `${formatBytes(bps)}/s`;
  }

  function formatETA(sec) {
    if (!sec || sec <= 0) return '—';
    const d = Math.floor(sec / 86400);
    const h = Math.floor((sec % 86400) / 3600);
    const m = Math.floor((sec % 3600) / 60);
    const s = Math.floor(sec % 60);
    if (d > 0) return `${d}d ${h}h`;
    if (h > 0) return `${h}h ${m}m`;
    if (m > 0) return `${m}m ${s}s`;
    return `${s}s`;
  }

  function toast(msg, isError = false) {
    const node = document.createElement('div');
    node.className = `toast${isError ? ' error' : ''}`;
    node.textContent = msg;
    el.toastContainer.appendChild(node);
    setTimeout(() => node.remove(), 3500);
  }

  let apiToken = '';
  let dashboardSocket = null;
  let reconnectTimer = null;
  let connecting = false;

  function setAPIToken(token) {
    apiToken = /^[0-9a-f]{64}$/.test(token) ? token : '';
    try {
      if (apiToken) sessionStorage.setItem('veloxApiToken', apiToken);
      else sessionStorage.removeItem('veloxApiToken');
    } catch (_) {}
  }

  function requireAPIToken() {
    setAPIToken('');
    clearTimeout(reconnectTimer);
    reconnectTimer = null;
    const socket = dashboardSocket;
    dashboardSocket = null;
    socket?.close();
    el.connDot.classList.replace('online', 'offline');
    el.connPill.classList.remove('is-online');
    el.connText.textContent = 'Not connected';
    openModal('authModal');
  }

  async function api(path, options = {}) {
    const token = apiToken;
    const res = await fetch(path, {
      ...options,
      headers: { 'Content-Type': 'application/json', Authorization: `Bearer ${token}`, ...(options.headers || {}) },
      redirect: 'error',
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) {
      if (res.status === 401 && token === apiToken) {
        requireAPIToken();
        throw new Error('Velox didn’t recognize that access key.');
      }
      throw new Error(data.error || `Request failed (${res.status})`);
    }
    return data;
  }

  function openModal(id) {
    const dialog = document.getElementById(id);
    const current = document.querySelector('dialog[open]');
    if (current === dialog) return;
    current?.close();
    dialog.append(el.toastContainer);
    dialog.showModal();
  }

  function closeModal(id) {
    document.getElementById(id).close();
  }

  const samples = Array(51).fill(0);
  let sampleTime = -Infinity;
  function applySnapshot(snap) {
    if (!snap) return;
    state.downloads = Array.isArray(snap.downloads) ? snap.downloads : [];
    state.awaitRefresh = snap.awaitRefresh || { active: false };
    state.settings = snap.settings || {};
    state.globalSpeed = snap.globalSpeed || 0;
    state.activeCount = snap.activeCount || 0;
    const now = performance.now();
    if (!state.activeCount && !state.globalSpeed) {
      sampleTime = -Infinity;
      samples.fill(0);
      el.speedTrace.setAttribute('points', '0,22 100,22');
    } else if (now - sampleTime >= 500) {
      sampleTime = now;
      samples.shift();
      samples.push(state.globalSpeed);
      const peak = Math.max(1, ...samples);
      el.speedTrace.setAttribute('points', samples.map((v, i) => `${i * 2},${22 - Math.round(v / peak * 20)}`).join(' '));
    }
    render();
  }

  const activeStatuses = new Set(['downloading', 'probing', 'queued', 'retrying']);
  const stoppedStatuses = new Set(['paused', 'link_expired', 'error', 'canceled']);
  function getFilteredDownloads() {
    const q = state.search.trim().toLowerCase();
    return state.downloads.filter((d) => {
      if (state.statusFilter === 'active') {
        if (!activeStatuses.has(d.status)) return false;
      } else if (state.statusFilter === 'attention') {
        if (!stoppedStatuses.has(d.status)) return false;
      } else if (state.statusFilter === 'completed') {
        if (d.status !== 'completed') return false;
      }

      if (state.categoryFilter !== 'all') {
        if ((d.category || 'other') !== state.categoryFilter) return false;
      }

      if (q) {
        const hay = `${d.filename || ''} ${d.url || ''} ${d.pageUrl || ''}`.toLowerCase();
        if (!hay.includes(q)) return false;
      }
      return true;
    });
  }

  function setBadgeCount(node, count) {
    if (!node) return;
    node.textContent = String(count);
    node.classList.toggle('hidden', count === 0);
  }

  function statusLabel(status, task) {
    if (status === 'link_expired') return 'Link expired';
    if (status === 'probing') return 'Checking file…';
    if (status === 'queued') return 'Waiting';
    if (status === 'retrying') {
      const attempt = Number(task && task.retryCount || 0);
      const maxR = Number(task && task.maxRetries || 10);
      return attempt > 0 ? `Retrying ${attempt}/${maxR}` : 'Retrying';
    }
    if (status === 'completed') return 'Completed';
    if (status === 'paused') return 'Paused';
    if (status === 'error') return 'Failed';
    if (status === 'canceled') return 'Canceled';
    return status || 'Unknown';
  }

  const cards = new Map();
  const liveFields = ['totalSize', 'downloaded', 'speed', 'eta', 'retryCount', 'maxRetries', 'error',
    'connections', 'effectiveConnections', 'activeConnections', 'recoveryReason'];

  function render() {
    if (el.refreshModal.open) updateRetryOptions();
    el.globalSpeed.textContent = formatSpeed(state.globalSpeed);
    el.folderName.textContent = state.settings.downloadDir || 'Download folder';
    el.speedPill.classList.toggle('is-active', state.globalSpeed > 0 || state.activeCount > 0);

    let active = 0;
    let attention = 0;
    let completed = 0;
    let finished = 0;
    for (const d of state.downloads) {
      if (activeStatuses.has(d.status)) active++;
      if (stoppedStatuses.has(d.status)) attention++;
      if (d.status === 'completed') completed++;
      if (d.status === 'completed' || d.status === 'canceled') finished++;
    }
    setBadgeCount(el.countAll, state.downloads.length);
    setBadgeCount(el.countActive, active);
    setBadgeCount(el.countAttention, attention);
    setBadgeCount(el.countCompleted, completed);
    el.clearCompletedBtn.classList.toggle('hidden', finished === 0);

    if (state.awaitRefresh && state.awaitRefresh.active) {
      el.awaitBanner.classList.remove('hidden');
      el.awaitFilename.textContent = state.awaitRefresh.filename || state.awaitRefresh.taskId;
      const pageUrl = state.awaitRefresh.pageUrl || '';
      el.awaitPageUrl.textContent = isHttpUrl(pageUrl) ? new URL(pageUrl).hostname : 'Open the original page in Chrome or Brave.';
      el.awaitOpenPageBtn.classList.toggle('hidden', !isHttpUrl(pageUrl));
    } else {
      el.awaitBanner.classList.add('hidden');
    }

    const list = getFilteredDownloads();
    const visible = new Set(list.map(d => d.id));
    for (const [id, card] of cards) {
      if (!visible.has(id)) {
        card.node.remove();
        cards.delete(id);
      }
    }
    el.emptyState.classList.toggle('hidden', list.length !== 0);
    if (!list.length) {
      const filtered = state.statusFilter !== 'all' || state.categoryFilter !== 'all' || Boolean(state.search.trim());
      el.emptyTitle.textContent = filtered ? 'No matching downloads' : 'No downloads yet';
      el.emptyHint.textContent = filtered ? 'Try another search or clear your filters.' : 'Drop a link here or choose Add download.';
      el.resetFilters.classList.toggle('hidden', !filtered);
    }
    // Only recreate controls when their task changes, never on speed or progress ticks.
    list.forEach((d, index) => {
      let card = cards.get(d.id);
      const prev = card?.task;
      const rebuild = !prev || ['status', 'category', 'filename', 'url', 'pageUrl', 'speedLimitKbps'].some(k => prev[k] !== d[k]);
      if (rebuild) {
        const node = createCard(d);
        const focused = card?.node.contains(document.activeElement) ? document.activeElement : null;
        card?.node.replaceWith(node);
        if (focused) {
          const selector = focused.dataset.refreshId ? '[data-refresh-id]' :
            focused.dataset.speedId ? '[data-speed-id]' : `[data-action="${focused.dataset.action}"]`;
          (node.querySelector(selector) || node.querySelector('button'))?.focus({ preventScroll: true });
        }
        card = {
          node, fill: node.querySelector('.progress-fill'), progress: node.querySelector('.progress-text'),
          info: node.querySelector('.status-tag'), error: node.querySelector('.dl-error'),
        };
        cards.set(d.id, card);
      }
      const at = el.downloadList.children[index];
      if (at !== card.node) el.downloadList.insertBefore(card.node, at || null);
      if (!rebuild && liveFields.every(k => prev[k] === d[k])) return;
      card.task = d;
      if (rebuild || prev.error !== d.error) {
        card.error.classList.toggle('hidden', !d.error);
        card.error.lastElementChild.textContent = d.error || '';
      }
      const pct = d.totalSize > 0 ? Math.min(100, d.downloaded / d.totalSize * 100) : 0;
      const progress = d.status === 'completed' ? formatBytes(d.downloaded) :
        d.totalSize > 0 ? `${formatBytes(d.downloaded)} / ${formatBytes(d.totalSize)} · ${Math.floor(pct)}%` :
        `${formatBytes(d.downloaded)} downloaded`;
      let info = d.status === 'downloading'
        ? `${formatSpeed(d.speed)}${d.eta > 0 ? ` · ${formatETA(d.eta)} left` : ''}`
        : statusLabel(d.status, d);
      const reduced = (activeStatuses.has(d.status) || d.status === 'paused') &&
        d.effectiveConnections > 0 && d.effectiveConnections < d.connections;
      if (reduced) info += ` · ${d.effectiveConnections}/${d.connections} conn`;
      const hint = reduced ? `Connection limit reduced from ${d.connections} to ${d.effectiveConnections}` : '';
      if (card.info.title !== hint) card.info.title = hint;
      if (card.progress.textContent !== progress) card.progress.textContent = progress;
      if (card.info.textContent !== info) card.info.textContent = info;
      if (rebuild || prev.downloaded !== d.downloaded || prev.totalSize !== d.totalSize) {
        card.fill.style.width = `${pct.toFixed(1)}%`;
      }
    });
    if (el.refreshModal.open && state.refreshTaskId) {
      const task = state.downloads.find(d => d.id === state.refreshTaskId);
      if (!task || !refreshableStatuses.has(task.status)) {
        closeModal('refreshModal');
      } else {
        updateRefreshSummary(task);
        updateRetryOptions();
      }
    }
  }

  const refreshableStatuses = new Set(['paused', 'link_expired', 'error', 'queued', 'retrying']);
  function needsRestartConfirm(task) {
    return Boolean(task && task.downloaded > 0 && (task.supportsRange === false || task.totalSize <= 0));
  }
  function confirmRestartIfNeeded(task) {
    if (!needsRestartConfirm(task)) return true;
    return window.confirm('This download cannot resume from saved progress. Retrying will restart from the beginning. Continue?');
  }
  function updateRefreshSummary(task) {
    el.refreshFilename.textContent = task.filename || task.originalFilename || 'Download';
    const saved = `${formatBytes(task.downloaded)} saved so far`;
    el.refreshProgressInfo.textContent = needsRestartConfirm(task)
      ? `${saved}. Retrying will restart this download from the beginning.` : saved;
  }

  function createCard(d) {
    const isRetrying = d.status === 'retrying';
    const isActive = activeStatuses.has(d.status);
    const canResume = ['paused', 'error'].includes(d.status);
    const canRefresh = ['paused', 'link_expired', 'error', 'queued', 'retrying'].includes(d.status);
    const isExpired = d.status === 'link_expired';

    const cardClasses = [
      'dl-card',
      isActive && !isRetrying ? 'active-dl' : '',
      isExpired ? 'expired' : '',
      isRetrying ? 'retrying' : '',
      d.status === 'error' ? 'error' : '',
      d.status === 'completed' ? 'completed' : '',
    ].filter(Boolean).join(' ');

    const sourceIcon = isHttpUrl(d.pageUrl)
      ? `<a class="icon-action-btn subtle" href="${escapeHtml(d.pageUrl)}" target="_blank" rel="noopener" title="Open original page" aria-label="Open original page">${ICONS.external}</a>`
      : '';

    const actions = [];
    if (isRetrying) {
      actions.push(`<button class="icon-action-btn primary" data-action="resume" data-id="${escapeHtml(d.id)}" title="Resume now" aria-label="Resume now">${ICONS.play}</button>`);
      actions.push(`<button class="icon-action-btn" data-action="pause" data-id="${escapeHtml(d.id)}" title="Pause" aria-label="Pause">${ICONS.pause}</button>`);
    } else if (isActive) {
      actions.push(`<button class="icon-action-btn" data-action="pause" data-id="${escapeHtml(d.id)}" title="Pause" aria-label="Pause">${ICONS.pause}</button>`);
    } else if (canResume) {
      actions.push(`<button class="icon-action-btn primary" data-action="resume" data-id="${escapeHtml(d.id)}" title="Resume" aria-label="Resume">${ICONS.play}</button>`);
    } else if (isExpired || d.status === 'canceled') {
      const title = isExpired ? 'Retry original link' : 'Retry';
      actions.push(`<button class="icon-action-btn" data-action="retry" data-id="${escapeHtml(d.id)}" title="${title}" aria-label="${title}">${ICONS.retry}</button>`);
    }

    if (canRefresh) {
      if (isExpired) {
        actions.push(`<button class="action-pill" data-refresh-id="${escapeHtml(d.id)}">${ICONS.refresh}<span>Replace link</span></button>`);
      } else {
        actions.push(`<button class="icon-action-btn subtle" data-refresh-id="${escapeHtml(d.id)}" title="Refresh link" aria-label="Refresh link">${ICONS.refresh}</button>`);
      }
    }

    if (d.status !== 'completed' && d.status !== 'canceled') {
      const lim = Number(d.speedLimitKbps || 0);
      const limTitle = lim > 0 ? `Speed limit: ${formatBytes(lim * 1024)}/s` : 'Set speed limit';
      actions.push(`<button class="icon-action-btn subtle${lim > 0 ? ' throttled' : ''}" data-speed-id="${escapeHtml(d.id)}" title="${escapeHtml(limTitle)}" aria-label="${escapeHtml(limTitle)}">${ICONS.gauge}</button>`);
    }

    if (isActive || d.status === 'paused') {
      actions.push(`<button class="icon-action-btn subtle" data-action="cancel" data-id="${escapeHtml(d.id)}" title="Cancel download" aria-label="Cancel download">${ICONS.cancel}</button>`);
    }
    actions.push(`<button class="icon-action-btn subtle danger" data-action="delete" data-id="${escapeHtml(d.id)}" title="Remove" aria-label="Remove">${ICONS.trash}</button>`);

    const node = document.createElement('article');
    node.className = cardClasses;
    node.innerHTML = `
        <div class="dl-top">
          <div class="dl-file">
            <span class="file-icon" aria-hidden="true">${categoryIcon(d.category)}</span>
            <div class="dl-name" title="${escapeHtml(d.filename || d.originalFilename || 'Download')}">${escapeHtml(d.filename || d.originalFilename || 'Download')}</div>
          </div>
          <div class="dl-actions">${actions.join('')}</div>
        </div>
        <div class="progress-track">
          <div class="progress-fill"></div>
        </div>
        <div class="dl-bottom">
          <span class="progress-text"></span>
          <span class="dl-bottom-right"><span class="status-tag ${escapeHtml(d.status)}"></span>${sourceIcon}</span>
        </div>
        <details class="dl-error hidden"><summary>Details</summary><span></span></details>
    `;
    return node;
  }

  function openSpeedModal(taskId) {
    const task = state.downloads.find((d) => d.id === taskId);
    if (!task) return;
    state.speedTaskId = taskId;
    const current = Number(task.speedLimitKbps || 0);
    el.speedModalFilename.textContent = task.filename || task.originalFilename || 'Download';
    el.speedLimitInput.value = String(current);
    el.speedPresets.querySelectorAll('[data-preset-kbps]').forEach((btn) => {
      btn.classList.toggle('active', Number(btn.getAttribute('data-preset-kbps')) === current);
    });
    openModal('speedModal');
  }

  async function applySpeedLimit(taskId, kbps) {
    const clean = Math.max(0, parseInt(kbps, 10) || 0);
    try {
      await api(`/api/downloads/${encodeURIComponent(taskId)}/speed-limit`, {
        method: 'PUT',
        body: JSON.stringify({ speedLimitKbps: clean }),
      });
      closeModal('speedModal');
      toast(clean > 0 ? `Speed limit set to ${formatBytes(clean * 1024)}/s` : 'Speed limit removed (Unlimited)');
    } catch (err) {
      toast(err.message, true);
    }
  }

  const headerFields = [
    ['Cookie', el.refreshCookie, el.refreshClearCookie],
    ['Referer', el.refreshReferer, el.refreshClearReferer],
  ];
  for (const [, input, clear] of headerFields) {
    clear.addEventListener('change', () => { input.disabled = clear.checked; });
  }

  function updateRetryOptions() {
    const task = state.downloads.find(d => d.id === state.refreshTaskId);
    const current = task?.effectiveConnections || task?.connections || 8;
    const fewer = Math.max(1, Math.floor(current / 2));
    const disabled = el.startAwaitRefreshBtn.disabled || current <= 1;
    const title = current <= 1 ? 'Already using 1 connection' :
      `Retry with ${fewer} connection${fewer === 1 ? '' : 's'}`;
    if (el.refreshRetryFewer.disabled !== disabled) el.refreshRetryFewer.disabled = disabled;
    if (el.refreshRetryFewer.title !== title) el.refreshRetryFewer.title = title;
    if (el.refreshRetryFewer.value !== String(fewer)) el.refreshRetryFewer.value = String(fewer);
  }

  function openRefreshModal(taskId) {
    const task = state.downloads.find((d) => d.id === taskId);
    if (!task) return;
    state.refreshTaskId = taskId;
    showRefreshError('');
    updateRefreshSummary(task);
    el.refreshPageUrl.value = task.pageUrl || '';
    el.refreshNewUrl.value = '';
    for (const [, input, clear] of headerFields) {
      input.value = '';
      input.disabled = clear.checked = false;
    }
    updateRetryOptions();
    openModal('refreshModal');
  }

  function showRefreshError(message) {
    el.refreshError.textContent = message;
    el.refreshError.classList.toggle('hidden', !message);
    if (message) el.refreshError.scrollIntoView({ block: 'nearest' });
  }

  async function submitRefresh(request, successMessage, checkingLink = false) {
    const taskId = state.refreshTaskId;
    if (!taskId || el.startAwaitRefreshBtn.disabled) return;
    showRefreshError('');
    const submit = el.manualRefreshForm.querySelector('[type="submit"]');
    const label = submit.textContent;
    const controls = [el.startAwaitRefreshBtn, el.refreshRetryOriginal, el.refreshRetryFewer, el.refreshRetrySingle, submit];
    const focused = document.activeElement;
    for (const control of controls) control.disabled = true;
    if (checkingLink) submit.textContent = 'Checking link…';
    try {
      await request(taskId);
      if (state.refreshTaskId === taskId) closeModal('refreshModal');
      toast(successMessage);
    } catch (err) {
      if (state.refreshTaskId === taskId && el.refreshModal.open) {
        showRefreshError(err.message);
      } else {
        toast(err.message, true);
      }
    } finally {
      for (const control of controls) control.disabled = false;
      updateRetryOptions();
      submit.textContent = label;
      if (el.refreshModal.open && state.refreshTaskId === taskId && document.activeElement === document.body) {
        focused?.focus({ preventScroll: true });
      }
    }
  }

  // Event bindings
  document.querySelectorAll('[data-close-modal]').forEach((btn) => {
    btn.addEventListener('click', () => closeModal(btn.getAttribute('data-close-modal')));
  });

  document.querySelectorAll('dialog').forEach((dialog) => {
    dialog.addEventListener('cancel', (event) => {
      if (dialog.id === 'authModal') event.preventDefault();
    });
    dialog.addEventListener('close', () => {
      if (dialog.contains(el.toastContainer)) document.body.append(el.toastContainer);
      if (dialog === el.refreshModal) {
        el.refreshCookie.value = '';
        // A live status update can replace the button that opened the dialog.
        if (document.activeElement === document.body) {
          const card = cards.get(state.refreshTaskId);
          (card?.node.querySelector('[data-refresh-id]') || card?.node.querySelector('button') || el.searchInput).focus({ preventScroll: true });
        }
      }
    });
  });

  function setStatusFilter(status) {
    state.statusFilter = status;
    document.querySelectorAll('[data-status-filter]').forEach((btn) => {
      const selected = btn.dataset.statusFilter === status;
      btn.classList.toggle('active', selected);
      btn.setAttribute('aria-pressed', String(selected));
    });
    render();
  }

  document.querySelectorAll('[data-status-filter]').forEach((btn) => {
    btn.addEventListener('click', () => setStatusFilter(btn.dataset.statusFilter));
  });

  function resetFilters() {
    el.searchInput.value = state.search = '';
    el.categoryFilter.value = state.categoryFilter = 'all';
    setStatusFilter('all');
  }
  el.resetFilters.addEventListener('click', resetFilters);

  el.categoryFilter.addEventListener('change', (e) => {
    state.categoryFilter = e.target.value || 'all';
    render();
  });

  el.searchInput.addEventListener('input', (e) => {
    state.search = e.target.value;
    render();
  });

  function showAddForm(link = '') {
    el.addConnections.value = String(state.settings.defaultConnections || 8);
    if (link) el.addUrl.value = link;
    openModal('addModal');
    el.addUrl.focus();
  }
  document.getElementById('openAddModalBtn').addEventListener('click', () => showAddForm());

  const shell = document.querySelector('.app-shell');
  shell.addEventListener('dragover', (event) => {
    if (!event.dataTransfer.types.some(type => type === 'text/uri-list' || type === 'text/plain')) return;
    event.preventDefault();
    shell.classList.add('dropping');
  });
  shell.addEventListener('dragleave', (event) => {
    if (!shell.contains(event.relatedTarget)) shell.classList.remove('dropping');
  });
  shell.addEventListener('drop', (event) => {
    shell.classList.remove('dropping');
    event.preventDefault();
    const link = (event.dataTransfer.getData('URL') || event.dataTransfer.getData('text/plain')).trim();
    if (isHttpUrl(link)) showAddForm(link);
    else toast('Drop a web link to a file.', true);
  });

  document.getElementById('folderBtn').addEventListener('click', () => {
    document.getElementById('openSettingsBtn').click();
    el.setDownloadDir.focus();
  });
  document.getElementById('openSettingsBtn').addEventListener('click', () => {
    el.setDownloadDir.value = state.settings.downloadDir || '';
    el.setConnections.value = String(state.settings.defaultConnections || 8);
    el.setAutoReduceConnections.checked = state.settings.autoReduceConnections !== false;
    el.setConcurrent.value = String(state.settings.MaxConcurrent || state.settings.maxConcurrent || 3);
    el.setMinSize.value = String(state.settings.minInterceptSizeKb || 0);
    el.setIntercept.checked = Boolean(state.settings.interceptEnabled);
    openModal('settingsModal');
  });

  el.clearCompletedBtn.addEventListener('click', async () => {
    if (!window.confirm('Clear finished and canceled downloads from the list? Finished files will stay on your computer. Partial files for canceled downloads will be removed.')) return;
    try {
      const res = await api('/api/downloads/clear-completed', { method: 'POST' });
      toast(`Removed ${res.removed || 0} from the list`);
    } catch (err) {
      toast(err.message, true);
    }
  });

  el.cancelAwaitBtn.addEventListener('click', async () => {
    try {
      await api('/api/await-refresh/cancel', { method: 'POST' });
      toast('Stopped waiting for a new link');
    } catch (err) {
      toast(err.message, true);
    }
  });

  el.awaitOpenPageBtn.addEventListener('click', async () => {
    const taskId = state.awaitRefresh?.taskId;
    if (!taskId) return;
    if (!isHttpUrl(state.awaitRefresh.pageUrl)) {
      openRefreshModal(taskId);
      showRefreshError('Enter a link to the original page.');
      return;
    }
    try {
      await api(`/api/downloads/${encodeURIComponent(taskId)}/await-refresh`, {
        method: 'POST',
        body: JSON.stringify({ active: true, openPage: true }),
      });
    } catch (err) {
      toast(err.message, true);
    }
  });

  el.addForm.addEventListener('submit', async (e) => {
    e.preventDefault();
    const submit = el.addForm.querySelector('[type=submit]');
    if (submit.disabled) return;
    if (!isHttpUrl(el.addUrl.value.trim())) {
      toast('Use a download link starting with https:// or http://.', true);
      el.addUrl.focus();
      return;
    }
    const pageUrl = el.addPageUrl.value.trim();
    if (pageUrl && !isHttpUrl(pageUrl)) {
      toast('Enter a link to the original page.', true);
      el.addPageUrl.focus();
      return;
    }
    submit.disabled = true;
    try {
      await api('/api/downloads', {
        method: 'POST',
        body: JSON.stringify({
          url: el.addUrl.value.trim(),
          filename: el.addFilename.value.trim(),
          pageUrl,
          saveDir: el.addSaveDir.value.trim(),
          connections: parseInt(el.addConnections.value, 10) || 8,
          speedLimitKbps: Math.max(0, parseInt(el.addSpeedLimit.value, 10) || 0),
        }),
      });
      el.addForm.reset();
      resetFilters();
      closeModal('addModal');
      toast('Download added');
    } catch (err) {
      toast(err.message, true);
    } finally {
      submit.disabled = false;
    }
  });

  function retryOriginal(connections) {
    const task = state.downloads.find(d => d.id === state.refreshTaskId);
    if (!task || !refreshableStatuses.has(task.status)) {
      closeModal('refreshModal');
      return;
    }
    if (!confirmRestartIfNeeded(task)) return;
    return submitRefresh(id => sendAction(id, 'retry', false, connections), 'Retrying the original link.');
  }
  el.refreshRetryOriginal.addEventListener('click', () => retryOriginal());
  el.refreshRetryFewer.addEventListener('click', () => retryOriginal(Number(el.refreshRetryFewer.value)));
  el.refreshRetrySingle.addEventListener('click', () => retryOriginal(1));

  el.startAwaitRefreshBtn.addEventListener('click', async () => {
    if (!state.refreshTaskId) return;
    const pageUrl = el.refreshPageUrl.value.trim();
    if (!isHttpUrl(pageUrl)) {
      showRefreshError('Enter a link to the original page.');
      el.refreshPageUrl.focus();
      return;
    }
    await submitRefresh(id => api(`/api/downloads/${encodeURIComponent(id)}/await-refresh`, {
      method: 'POST', body: JSON.stringify({ active: true, openPage: true, pageUrl }),
    }), 'Waiting for the browser extension to open the source page.');
  });

  el.manualRefreshForm.addEventListener('submit', async (e) => {
    e.preventDefault();
    if (!state.refreshTaskId) return;
    const url = el.refreshNewUrl.value.trim();
    if (!isHttpUrl(url)) {
      showRefreshError('Enter a direct link to the file.');
      el.refreshNewUrl.focus();
      return;
    }
    const headers = {};
    for (const [name, input, clear] of headerFields) {
      if (clear.checked) headers[name] = '';
      else if (input.value.trim()) headers[name] = input.value.trim();
    }

    await submitRefresh(id => api(`/api/downloads/${encodeURIComponent(id)}/refresh-url`, {
      method: 'PUT', body: JSON.stringify({ url, headers }),
    }), 'Link accepted. Resuming the download.', true);
  });

  el.settingsForm.addEventListener('submit', async (e) => {
    e.preventDefault();
    try {
      await api('/api/settings', {
        method: 'PUT',
        body: JSON.stringify({
          downloadDir: el.setDownloadDir.value.trim(),
          defaultConnections: parseInt(el.setConnections.value, 10) || 8,
          autoReduceConnections: el.setAutoReduceConnections.checked,
          maxConcurrent: parseInt(el.setConcurrent.value, 10) || 3,
          minInterceptSizeKb: parseInt(el.setMinSize.value, 10) || 0,
          interceptEnabled: el.setIntercept.checked,
        }),
      });
      closeModal('settingsModal');
      toast('Settings saved');
    } catch (err) {
      toast(err.message, true);
    }
  });

  el.speedPresets.addEventListener('click', (e) => {
    const presetBtn = e.target.closest('[data-preset-kbps]');
    if (!presetBtn || !state.speedTaskId) return;
    applySpeedLimit(state.speedTaskId, presetBtn.getAttribute('data-preset-kbps'));
  });

  el.speedForm.addEventListener('submit', (e) => {
    e.preventDefault();
    if (!state.speedTaskId) return;
    applySpeedLimit(state.speedTaskId, el.speedLimitInput.value);
  });

  el.downloadList.addEventListener('click', async (e) => {
    const speedBtn = e.target.closest('[data-speed-id]');
    if (speedBtn) {
      openSpeedModal(speedBtn.getAttribute('data-speed-id'));
      return;
    }

    const refreshBtn = e.target.closest('[data-refresh-id]');
    if (refreshBtn) {
      openRefreshModal(refreshBtn.getAttribute('data-refresh-id'));
      return;
    }

    const actionBtn = e.target.closest('[data-action]');
    if (!actionBtn) return;

    const id = actionBtn.getAttribute('data-id');
    const action = actionBtn.getAttribute('data-action');
    if (action === 'delete') {
      const task = state.downloads.find((d) => d.id === id);
      if (!task) return;
      const completed = task.status === 'completed';
      el.removeForm.dataset.task = id;
      document.getElementById('removeName').textContent = task.filename || task.originalFilename || 'Download';
      document.getElementById('removeHint').textContent = completed
        ? 'The file will stay on your computer unless you choose to delete it.'
        : 'This will stop the download and discard any saved progress.';
      el.removeFile.checked = false;
      el.removeFile.disabled = !completed;
      document.getElementById('removeFileLabel').classList.toggle('hidden', !completed);
      openModal('removeModal');
      return;
    }
    if (action === 'cancel' && !window.confirm('Cancel this download? To keep your progress, choose Pause instead.')) return;
    if (action === 'retry') {
      const task = state.downloads.find((d) => d.id === id);
      if (!confirmRestartIfNeeded(task)) return;
    }
    await sendAction(id, action).catch(err => toast(err.message, true));
  });

  el.removeForm.addEventListener('submit', async (e) => {
    e.preventDefault();
    const id = el.removeForm.dataset.task;
    const deleteFile = !el.removeFile.disabled && el.removeFile.checked;
    closeModal('removeModal');
    await sendAction(id, 'delete', deleteFile).catch(err => toast(err.message, true));
  });

  async function sendAction(id, action, deleteFile = false, connections) {
    const body = { action };
    if (action === 'delete') body.deleteFile = deleteFile;
    if (Number.isInteger(connections) && connections > 0) body.connections = connections;
    return api(`/api/downloads/${encodeURIComponent(id)}/action`, {
      method: 'POST', body: JSON.stringify(body),
    });
  }

  function connectWS() {
    const ws = new WebSocket(`ws://${window.location.host}/api/ws`, ['velox', `auth.${apiToken}`]);
    dashboardSocket = ws;

    ws.onopen = () => {
      if (dashboardSocket !== ws) return;
      el.connDot.classList.remove('offline');
      el.connDot.classList.add('online');
      el.connPill.classList.add('is-online');
      el.connText.textContent = 'Connected';
    };

    ws.onmessage = (event) => {
      if (dashboardSocket !== ws) return;
      try {
        const msg = JSON.parse(event.data);
        if (msg.type === 'state') {
          applySnapshot(msg.data);
        } else if (msg.type === 'await_refresh') {
          state.awaitRefresh = msg.data || { active: false };
          render();
        } else if (msg.type === 'link_expired' && msg.data && msg.data.id) {
          const idx = state.downloads.findIndex((d) => d.id === msg.data.id);
          if (idx >= 0) {
            state.downloads[idx] = msg.data;
          } else {
            state.downloads.unshift(msg.data);
          }
          render();
          toast(`Link expired for ${msg.data.filename || 'this file'}. Retry the original link or replace it.`, true);
        }
      } catch (_) {}
    };

    ws.onclose = () => {
      if (dashboardSocket !== ws) return;
      dashboardSocket = null;
      el.connDot.classList.remove('online');
      el.connDot.classList.add('offline');
      el.connPill.classList.remove('is-online');
      el.connText.textContent = 'Reconnecting…';
      el.globalSpeed.textContent = '—';
      el.speedTrace.setAttribute('points', '');
      samples.fill(0);
      scheduleDashboardReconnect();
    };

    ws.onerror = () => ws.close();
  }

  function scheduleDashboardReconnect() {
    if (!apiToken || reconnectTimer) return;
    reconnectTimer = setTimeout(() => {
      reconnectTimer = null;
      connectDashboard();
    }, 1500);
  }

  async function connectDashboard() {
    if (!apiToken || connecting || dashboardSocket) return;
    connecting = true;
    try {
      const snap = await api('/api/downloads');
      applySnapshot(snap);
    } catch (err) {
      if (apiToken) {
        el.connText.textContent = 'Reconnecting…';
        if (document.getElementById('authModal').open) toast('Waiting for the Velox desktop app…', true);
        scheduleDashboardReconnect();
      }
      else toast(err.message, true);
      return;
    } finally {
      connecting = false;
    }
    closeModal('authModal');
    const params = new URLSearchParams(window.location.search);
    const refreshId = params.get('refresh');
    if (refreshId) {
      openRefreshModal(refreshId);
      params.delete('refresh');
      const qs = params.toString();
      const cleanUrl = window.location.pathname + (qs ? '?' + qs : '') + window.location.hash;
      window.history.replaceState({}, '', cleanUrl);
    }
    connectWS();
  }

  function init() {
    initTheme();
    const launchToken = new URLSearchParams(window.location.hash.slice(1)).get('token');
    if (launchToken !== null) {
      window.history.replaceState({}, '', window.location.pathname + window.location.search);
      setAPIToken(launchToken);
    } else {
      try { setAPIToken(sessionStorage.getItem('veloxApiToken') || ''); } catch (_) {}
    }
    document.getElementById('authForm').addEventListener('submit', (event) => {
      event.preventDefault();
      if (connecting) return;
      const input = document.getElementById('apiToken');
      setAPIToken(input.value.trim());
      input.value = '';
      if (apiToken) connectDashboard();
      else toast('Enter the 64-character access key from api.token.', true);
    });
    if (apiToken) connectDashboard();
    else requireAPIToken();
  }

  init();
})();
