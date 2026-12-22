package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var ErrTaskNotFound = errors.New("download task not found")

type persistedState struct {
	Settings  Settings        `json:"settings"`
	Downloads []*DownloadTask `json:"downloads"`
}

// Manager coordinates the download queue, state persistence, speed tracking, and link refresh state.
type Manager struct {
	mu           sync.Mutex
	tasks        map[string]*DownloadTask
	order        []string
	settings     Settings
	awaitRefresh AwaitRefreshState
	statePath    string

	rootCtx    context.Context
	rootCancel context.CancelFunc
	wg         sync.WaitGroup

	subMu       sync.Mutex
	subscribers map[uint64]chan Event
	nextSubID   uint64

	saveMu sync.Mutex

	retrySchedule        []time.Duration
	restrictionSchedule  []time.Duration
	ambiguous403Cooldown time.Duration
	maxAutoRetryAfter    time.Duration
	maxRestrictionRounds int
	bodyReadTimeout      time.Duration
}

func absolutePath(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("failed to resolve %q: %w", path, err)
	}
	return filepath.Clean(abs), nil
}

// NewManager initializes a Manager, restores persisted state from configDir, and starts background tracking.
func NewManager(configDir, defaultDownloadDir string) (*Manager, error) {
	if err := os.MkdirAll(configDir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create config dir: %w", err)
	}
	// MkdirAll does not tighten an existing directory; enforce private mode.
	if err := os.Chmod(configDir, 0700); err != nil {
		return nil, fmt.Errorf("failed to secure config dir: %w", err)
	}
	if defaultDownloadDir == "" {
		home, _ := os.UserHomeDir()
		defaultDownloadDir = filepath.Join(home, "Downloads")
	}

	defaultDownloadDir, err := absolutePath(defaultDownloadDir)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		tasks:                make(map[string]*DownloadTask),
		statePath:            filepath.Join(configDir, "state.json"),
		rootCtx:              ctx,
		rootCancel:           cancel,
		bodyReadTimeout:      30 * time.Second,
		restrictionSchedule:  []time.Duration{time.Second, 3 * time.Second, 6 * time.Second, 12 * time.Second, 25 * time.Second, 45 * time.Second},
		ambiguous403Cooldown: 300 * time.Millisecond,
		maxAutoRetryAfter:    120 * time.Second,
		maxRestrictionRounds: 6,
		subscribers:          make(map[uint64]chan Event),
		settings: Settings{
			DownloadDir:           defaultDownloadDir,
			DefaultConnections:    8,
			AutoReduceConnections: true,
			MaxConcurrent:         3,
			InterceptEnabled:      false,
			MinInterceptSizeKB:    0,
		},
	}

	migrated, err := m.loadState()
	if err != nil {
		cancel()
		return nil, err
	}
	if migrated {
		if err := m.persistState(); err != nil {
			cancel()
			return nil, fmt.Errorf("failed to migrate state file: %w", err)
		}
	}

	m.wg.Add(1)
	go m.speedLoop()

	return m, nil
}

// Subscribe registers a listener channel for real-time engine events.
func (m *Manager) Subscribe() (uint64, <-chan Event) {
	m.subMu.Lock()
	defer m.subMu.Unlock()
	m.nextSubID++
	id := m.nextSubID
	ch := make(chan Event, 64)
	m.subscribers[id] = ch
	return id, ch
}

// Unsubscribe removes a registered listener channel.
func (m *Manager) Unsubscribe(id uint64) {
	m.subMu.Lock()
	defer m.subMu.Unlock()
	if ch, ok := m.subscribers[id]; ok {
		delete(m.subscribers, id)
		close(ch)
	}
}

func (m *Manager) broadcast(ev Event) {
	m.subMu.Lock()
	defer m.subMu.Unlock()
	for _, ch := range m.subscribers {
		if ev.Type == "state" && len(ch) >= cap(ch)-2 {
			continue // Reserve space for an await_refresh and its open_refresh_page command.
		}
		select {
		case ch <- ev:
		default:
			// Drop stale state updates if a slow subscriber falls behind,
			// but keep important control events if space can be freed.
			if ev.Type != "state" {
				select {
				case <-ch:
				default:
				}
				select {
				case ch <- ev:
				default:
				}
			}
		}
	}
}

func (m *Manager) notifyUpdate() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.broadcast(Event{
		Type: "state",
		Data: m.snapshotLocked(),
	})
}

func (m *Manager) loadState() (bool, error) {
	data, err := os.ReadFile(m.statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("failed to read state file: %w", err)
	}
	if err := os.Chmod(m.statePath, 0600); err != nil {
		return false, fmt.Errorf("failed to secure state file: %w", err)
	}

	var ps persistedState
	ps.Settings.AutoReduceConnections = true
	if err := json.Unmarshal(data, &ps); err != nil {
		// The source was secured above. Never overwrite an earlier backup,
		// even if two corrupt states are discovered in the same second.
		backup := fmt.Sprintf("%s.corrupt.%d", m.statePath, time.Now().Unix())
		backupErr := renameExclusive(m.statePath, backup)
		if errors.Is(backupErr, os.ErrExist) {
			backup = fmt.Sprintf("%s.corrupt.%d", m.statePath, time.Now().UnixNano())
			backupErr = renameExclusive(m.statePath, backup)
		}
		if backupErr != nil {
			log.Printf("failed to back up corrupt Velox state to %q: %v", backup, backupErr)
			// A subsequent save would destroy the only copy.
			return false, fmt.Errorf("failed to preserve corrupt state: %w", backupErr)
		}
		return false, nil
	}

	migrated := false
	if ps.Settings.DownloadDir != "" {
		dir, err := absolutePath(ps.Settings.DownloadDir)
		if err != nil {
			return false, err
		}
		m.settings.DownloadDir = dir
		migrated = dir != ps.Settings.DownloadDir
	}
	if ps.Settings.DefaultConnections >= 1 && ps.Settings.DefaultConnections <= 16 {
		m.settings.DefaultConnections = ps.Settings.DefaultConnections
	}
	if ps.Settings.MaxConcurrent >= 1 && ps.Settings.MaxConcurrent <= 10 {
		m.settings.MaxConcurrent = ps.Settings.MaxConcurrent
	}
	m.settings.AutoReduceConnections = ps.Settings.AutoReduceConnections
	m.settings.InterceptEnabled = ps.Settings.InterceptEnabled
	if ps.Settings.MinInterceptSizeKB >= 0 {
		m.settings.MinInterceptSizeKB = ps.Settings.MinInterceptSizeKB
	}

	for _, t := range ps.Downloads {
		if t == nil || t.ID == "" {
			continue
		}
		if _, exists := m.tasks[t.ID]; exists {
			migrated = true
			continue
		}
		for _, path := range []*string{&t.SaveDir, &t.TempPath, &t.TargetPath} {
			abs, err := absolutePath(*path)
			if err != nil {
				return false, err
			}
			if abs != *path {
				*path = abs
				migrated = true
			}
		}
		if cleaned, changed := sanitizePublicHeaders(t.Headers); changed {
			t.Headers = cleaned
			migrated = true
		}
		if t.OriginalFilename == "" {
			t.OriginalFilename = inferredOriginalFilename(t.Filename, t.URL)
			migrated = migrated || t.OriginalFilename != ""
		}
		origin, ok := normalizedOrigin(t.ExpectedURL)
		if !ok {
			origin, _ = normalizedOrigin(t.URL)
		}
		if t.ExpectedURL != origin {
			t.ExpectedURL = origin
			migrated = true
		}
		t.secretHeaders = nil
		if t.Connections <= 0 {
			t.Connections = m.settings.DefaultConnections
		}
		t.Connections = min(t.Connections, 16)
		if t.EffectiveConnections == 0 {
			t.EffectiveConnections = t.Connections
		}
		t.EffectiveConnections = max(1, min(t.EffectiveConnections, t.Connections))
		t.ActiveConnections = 0
		if t.Status == StatusDownloading || t.Status == StatusProbing || t.Status == StatusQueued || t.Status == StatusRetrying {
			if t.Status == StatusRetrying {
				t.Error = ""
			}
			t.Status = StatusPaused
		}
		t.NextRetryAt = nil
		if t.MaxRetries <= 0 {
			t.MaxRetries = defaultMaxRetries
		}
		t.Speed = 0
		t.ETA = 0
		if t.SpeedLimitKBPS < 0 {
			t.SpeedLimitKBPS = 0
		}
		t.limiter = newRateLimiter(t.SpeedLimitKBPS)
		if len(t.Segments) > 0 {
			segs := make([]*Segment, 0, len(t.Segments))
			for _, seg := range t.Segments {
				if seg == nil {
					migrated = true
					continue
				}
				if seg.Status == SegmentDownloading {
					seg.Status = SegmentPaused
				}
				segs = append(segs, seg)
			}
			t.Segments = segs
		}
		m.tasks[t.ID] = t
		m.order = append(m.order, t.ID)
	}

	return migrated, nil
}

func (m *Manager) saveState() {
	if err := m.persistState(); err != nil {
		log.Printf("failed to save Velox state: %v", err)
	}
}

func (m *Manager) persistState() error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()

	// Store downloads in chronological insertion order so order is preserved across restarts.
	// Capture the snapshot inside saveMu so slower callers can never overwrite newer state.
	m.mu.Lock()
	ordered := make([]*DownloadTask, 0, len(m.order))
	for _, id := range m.order {
		if t, ok := m.tasks[id]; ok {
			ordered = append(ordered, t.Clone())
		}
	}
	settings := m.settings
	statePath := m.statePath
	m.mu.Unlock()

	ps := persistedState{
		Settings:  settings,
		Downloads: ordered,
	}
	data, err := json.MarshalIndent(ps, "", "  ")
	if err != nil {
		return err
	}

	dir := filepath.Dir(statePath)
	tmpFile, err := os.CreateTemp(dir, filepath.Base(statePath)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	if err := tmpFile.Chmod(0600); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	return renameWithRetry(tmpPath, statePath)
}

func (m *Manager) speedLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	ticks := 0
	for {
		select {
		case <-m.rootCtx.Done():
			return
		case now := <-ticker.C:
			m.mu.Lock()
			var activeTasks []*DownloadTask
			for _, id := range m.order {
				if t, ok := m.tasks[id]; ok {
					activeTasks = append(activeTasks, t)
				}
			}
			m.mu.Unlock()

			anyActive := false
			for _, t := range activeTasks {
				t.mu.Lock()
				if t.Status == StatusDownloading {
					anyActive = true
					dt := now.Sub(t.lastSpeedAt).Seconds()
					if dt >= 0.2 {
						delta := t.Downloaded - t.lastBytes
						if delta < 0 {
							delta = 0
						}
						instant := float64(delta) / dt
						if t.Speed == 0 {
							t.Speed = int64(instant)
						} else {
							t.Speed = int64(0.6*float64(t.Speed) + 0.4*instant)
						}

						sessionElapsed := now.Sub(t.runStartAt).Seconds()
						sessionBytes := t.Downloaded - t.runStartBytes
						var sessionAvg float64
						if sessionElapsed >= 0.2 && sessionBytes > 0 {
							sessionAvg = float64(sessionBytes) / sessionElapsed
						}
						sampleRate := instant
						if sessionAvg > 0 && sessionElapsed < 10.0 {
							sampleRate = 0.5*instant + 0.5*sessionAvg
						}
						if t.etaSpeed <= 0 {
							t.etaSpeed = sampleRate
						} else {
							t.etaSpeed = 0.85*t.etaSpeed + 0.15*sampleRate
						}
						t.ETA = t.computeETALocked()
						t.lastSpeedAt = now
						t.lastBytes = t.Downloaded
					}
				} else if t.Status == StatusProbing {
					anyActive = true
				} else if t.Status == StatusRetrying {
					anyActive = true
					if t.NextRetryAt != nil {
						rem := time.Until(*t.NextRetryAt)
						t.Error = t.retryMessageLocked(rem)
					}
				}
				t.mu.Unlock()
			}

			if anyActive {
				m.notifyUpdate()
				ticks++
				if ticks%8 == 0 {
					m.saveState()
				}
			}
		}
	}
}

// Snapshot returns a thread-safe copy of the full manager state (newest downloads first).
func (m *Manager) Snapshot() StateSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshotLocked()
}

func (m *Manager) snapshotLocked() StateSnapshot {
	clones := make([]*DownloadTask, 0, len(m.order))
	var globalSpeed int64
	activeCount := 0
	for i := len(m.order) - 1; i >= 0; i-- {
		c := m.tasks[m.order[i]].Clone()
		clones = append(clones, c)
		if c.Status == StatusDownloading || c.Status == StatusProbing || c.Status == StatusRetrying {
			activeCount++
			globalSpeed += c.Speed
		}
	}

	return StateSnapshot{
		Downloads:    clones,
		AwaitRefresh: m.awaitRefresh,
		Settings:     m.settings,
		GlobalSpeed:  globalSpeed,
		ActiveCount:  activeCount,
	}
}

// GetSettings returns the current persistent settings.
func (m *Manager) GetSettings() Settings {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settings
}

// UpdateSettings updates settings and saves state.
func (m *Manager) UpdateSettings(s Settings) (Settings, error) {
	dir, err := absolutePath(strings.TrimSpace(s.DownloadDir))
	if err != nil {
		return Settings{}, err
	}
	m.mu.Lock()
	if dir != "" {
		m.settings.DownloadDir = dir
	}
	if s.DefaultConnections >= 1 && s.DefaultConnections <= 16 {
		m.settings.DefaultConnections = s.DefaultConnections
	}
	if s.MaxConcurrent >= 1 && s.MaxConcurrent <= 10 {
		m.settings.MaxConcurrent = s.MaxConcurrent
	}
	m.settings.AutoReduceConnections = s.AutoReduceConnections
	m.settings.InterceptEnabled = s.InterceptEnabled
	if s.MinInterceptSizeKB >= 0 {
		m.settings.MinInterceptSizeKB = s.MinInterceptSizeKB
	}
	updated := m.settings
	m.mu.Unlock()

	m.saveState()
	m.notifyUpdate()
	m.scheduleNext()
	return updated, nil
}

func generateTaskID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("dl-%d-%s", time.Now().UnixMilli(), hex.EncodeToString(b))
}

func validateHTTPURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", errors.New("enter a valid http:// or https:// URL with a host")
	}
	if port := u.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return "", errors.New("URL port is out of range")
		}
	}
	return raw, nil
}

// AddDownload queues a new download, or routes the request to RefreshURL
// when RefreshTaskID is explicitly specified.
func (m *Manager) AddDownload(req AddDownloadRequest) (*DownloadTask, bool, error) {
	return m.AddDownloadContext(m.rootCtx, req)
}

// AddDownloadContext passes the caller's cancellation to an explicitly targeted refresh.
func (m *Manager) AddDownloadContext(ctx context.Context, req AddDownloadRequest) (*DownloadTask, bool, error) {
	cleanURL, err := validateHTTPURL(req.URL)
	if err != nil {
		return nil, false, err
	}

	// Explicit refresh target
	if refreshID := strings.TrimSpace(req.RefreshTaskID); refreshID != "" {
		t, err := m.RefreshURLContext(ctx, refreshID, RefreshURLRequest{
			URL:     cleanURL,
			PageURL: req.PageURL,
			Headers: req.Headers,
		})
		return t, true, err
	}

	saveDir, err := absolutePath(strings.TrimSpace(req.SaveDir))
	if err != nil {
		return nil, false, err
	}
	m.mu.Lock()
	if saveDir == "" {
		saveDir = m.settings.DownloadDir
	}
	conns := req.Connections
	if conns <= 0 {
		conns = m.settings.DefaultConnections
	}
	if conns > 16 {
		conns = 16
	}

	filename := SanitizeFilename(req.Filename)
	original := filename
	if original == "" {
		original = inferredOriginalFilename("", cleanURL)
	}
	origin, _ := normalizedOrigin(cleanURL)
	now := time.Now()
	publicHeaders, secretHeaders := applyHeaderUpdates(nil, nil, req.Headers)

	speedLimit := req.SpeedLimitKBPS
	if speedLimit < 0 {
		speedLimit = 0
	}

	task := &DownloadTask{
		ID:                   generateTaskID(),
		URL:                  cleanURL,
		ExpectedURL:          origin,
		PageURL:              strings.TrimSpace(req.PageURL),
		Filename:             filename,
		OriginalFilename:     original,
		SaveDir:              saveDir,
		Connections:          conns,
		EffectiveConnections: conns,
		SpeedLimitKBPS:       speedLimit,
		MaxRetries:           defaultMaxRetries,
		Status:               StatusQueued,
		Headers:              publicHeaders,
		secretHeaders:        secretHeaders,
		Category:             InferCategory(filename),
		CreatedAt:            now,
		UpdatedAt:            now,
		limiter:              newRateLimiter(speedLimit),
	}

	m.tasks[task.ID] = task
	m.order = append(m.order, task.ID)
	m.mu.Unlock()

	m.saveState()
	m.notifyUpdate()
	m.scheduleNext()

	return task.Clone(), false, nil
}

func (m *Manager) getTask(id string) (*DownloadTask, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[id]
	if !ok {
		return nil, ErrTaskNotFound
	}
	return t, nil
}

// Pause stops an active or queued download while preserving all segment progress on disk.
func (m *Manager) Pause(id string) error {
	task, err := m.getTask(id)
	if err != nil {
		return err
	}

	task.mu.Lock()
	task.actionVersion++
	task.pendingProbe = nil
	if task.Status == StatusQueued {
		task.Status = StatusPaused
		task.Speed = 0
		task.ETA = 0
		task.UpdatedAt = time.Now()
		task.mu.Unlock()
		m.saveState()
		m.notifyUpdate()
		return nil
	}
	if !task.running {
		task.mu.Unlock()
		return nil
	}
	task.stopReason = StatusPaused
	cancel := task.runCancel
	ch := task.doneCh
	task.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if ch != nil {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
		}
	}

	m.saveState()
	m.notifyUpdate()
	return nil
}

// Resume queues a paused, expired, or errored download to continue from saved segment offsets.
func (m *Manager) Resume(id string) error {
	return m.ResumeWithConnections(id, nil)
}

func (m *Manager) ResumeWithConnections(id string, connections *int) error {
	return m.queueDownload(id, connections, false)
}

// Cancel stops a download and marks it as canceled.
func (m *Manager) Cancel(id string) error {
	task, err := m.getTask(id)
	if err != nil {
		return err
	}

	task.mu.Lock()
	task.actionVersion++
	task.pendingProbe = nil
	if !task.running {
		if task.Status != StatusCompleted {
			task.Status = StatusCanceled
			task.Speed = 0
			task.ETA = 0
			task.UpdatedAt = time.Now()
		}
		task.mu.Unlock()
		m.saveState()
		m.notifyUpdate()
		return nil
	}
	task.stopReason = StatusCanceled
	cancel := task.runCancel
	ch := task.doneCh
	task.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if ch != nil {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
		}
	}

	m.saveState()
	m.notifyUpdate()
	return nil
}

// Retry restarts a failed, expired, or canceled download (preserving segments if resumable).
func (m *Manager) Retry(id string) error {
	return m.RetryWithConnections(id, nil)
}

func (m *Manager) RetryWithConnections(id string, connections *int) error {
	return m.queueDownload(id, connections, true)
}

func (t *DownloadTask) setConnectionsLocked(connections int) {
	t.Connections, t.EffectiveConnections = connections, connections
	if t.Status != StatusRetrying {
		t.RecoveryReason = ""
	} else if t.NextRetryAt != nil {
		t.Error = t.retryMessageLocked(time.Until(*t.NextRetryAt))
	}
	t.UpdatedAt = time.Now()
	if t.running {
		select {
		case t.connWakeCh <- struct{}{}:
		default:
		}
	}
}

var errInvalidConnections = errors.New("connections must be between 1 and 16")

// SetConnections changes admission for future requests without interrupting active transfers.
func (m *Manager) SetConnections(id string, connections int) (*DownloadTask, error) {
	if connections < 1 || connections > 16 {
		return nil, errInvalidConnections
	}
	task, err := m.getTask(id)
	if err != nil {
		return nil, err
	}
	task.mu.Lock()
	task.actionVersion++
	task.setConnectionsLocked(connections)
	task.mu.Unlock()
	m.saveState()
	m.notifyUpdate()
	return task.Clone(), nil
}

func (m *Manager) queueDownload(id string, connections *int, retry bool) error {
	if connections != nil && (*connections < 1 || *connections > 16) {
		return errInvalidConnections
	}
	task, err := m.getTask(id)
	if err != nil {
		return err
	}

	task.mu.Lock()
	if task.Status == StatusCompleted {
		task.mu.Unlock()
		return nil
	}
	if task.running {
		if task.Status == StatusRetrying && task.retryWakeCh != nil {
			task.actionVersion++
			task.RecoveryReason = ""
			if connections != nil {
				task.setConnectionsLocked(*connections)
			}
			close(task.retryWakeCh)
			task.retryWakeCh = nil
			task.NextRetryAt = nil
			task.Error = ""
			task.UpdatedAt = time.Now()
			task.mu.Unlock()
			m.saveState()
			m.notifyUpdate()
			return nil
		}
		task.mu.Unlock()
		return nil
	}
	task.actionVersion++
	task.RecoveryReason = ""
	if connections != nil {
		task.setConnectionsLocked(*connections)
	}
	if retry && (task.Status == StatusCanceled || !task.SupportsRange || task.TotalSize <= 0) {
		// Keep the part as a filename reservation while queued. The next
		// attempt resets the file and segment layout before using it.
		task.Segments = nil
		task.Downloaded = 0
	}
	task.Status = StatusQueued
	task.Error = ""
	task.LastError = ""
	task.RetryCount = 0
	task.NextRetryAt = nil
	task.StatusCode = 0
	task.Speed = 0
	task.ETA = 0
	task.UpdatedAt = time.Now()
	task.mu.Unlock()

	m.saveState()
	m.notifyUpdate()
	m.scheduleNext()
	return nil
}

// Delete removes a download from the manager and deletes its .dlmpart file (and target file if deleteFile is true).
func (m *Manager) Delete(id string, deleteFile bool) error {
	m.mu.Lock()
	task, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return ErrTaskNotFound
	}
	delete(m.tasks, id)
	for i, oid := range m.order {
		if oid == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	if m.awaitRefresh.Active && m.awaitRefresh.TaskID == id {
		m.awaitRefresh = AwaitRefreshState{Active: false}
		m.broadcast(Event{Type: "await_refresh", Data: m.awaitRefresh})
	}
	m.mu.Unlock()

	task.mu.Lock()
	running := task.running
	cancel := task.runCancel
	ch := task.doneCh
	if running {
		task.stopReason = StatusCanceled
	}
	task.mu.Unlock()

	if running && cancel != nil {
		cancel()
		if ch != nil {
			select {
			case <-ch:
			case <-time.After(5 * time.Second):
			}
		}
	}

	// The worker may have allocated paths or finalized just before stopping.
	// An unfinished task never owns the target, and a completed task no
	// longer owns the old part name.
	task.mu.Lock()
	completed := task.Status == StatusCompleted
	tempPath, targetPath := task.TempPath, task.TargetPath
	task.mu.Unlock()
	if !completed && tempPath != "" {
		removeBestEffort(tempPath)
	}
	if completed && deleteFile && targetPath != "" {
		removeBestEffort(targetPath)
	}

	m.saveState()
	m.notifyUpdate()
	m.scheduleNext()
	return nil
}

func normalizedOrigin(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port != "" && !(scheme == "http" && port == "80") && !(scheme == "https" && port == "443") {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return (&url.URL{Scheme: scheme, Host: host}).String(), true
}

func isSameOrigin(rawA, rawB string) bool {
	origA, okA := normalizedOrigin(rawA)
	origB, okB := normalizedOrigin(rawB)
	return okA && okB && origA == origB
}

// Older state files only contain the chosen local name. Recover a collision suffix
// only when the download URL independently identifies the original filename.
func inferredOriginalFilename(local, rawURL string) string {
	remote := filenameFromURL(rawURL)
	if remote == "" {
		return local
	}
	ext := filepath.Ext(remote)
	if local == "" && ext != "" {
		return remote
	}
	number, ok := strings.CutPrefix(local, strings.TrimSuffix(remote, ext)+" (")
	if ok {
		number, ok = strings.CutSuffix(number, ")"+ext)
		if n, err := strconv.Atoi(number); ok && err == nil && n > 0 && number == strconv.Itoa(n) {
			return remote
		}
	}
	return local
}

// RefreshURL swaps an expired/paused task's URL and headers while keeping all existing .dlmpart progress,
// clears AwaitRefresh if active for this task, and resumes downloading remaining segments.
func (m *Manager) RefreshURL(id string, req RefreshURLRequest) (*DownloadTask, error) {
	return m.RefreshURLContext(m.rootCtx, id, req)
}

// RefreshURLContext validates the replacement while the original task and browser capture remain usable.
func (m *Manager) RefreshURLContext(ctx context.Context, id string, req RefreshURLRequest) (*DownloadTask, error) {
	cleanURL, err := validateHTTPURL(req.URL)
	if err != nil {
		return nil, err
	}

	pageURL := strings.TrimSpace(req.PageURL)
	if pageURL != "" {
		if _, err := validateHTTPURL(pageURL); err != nil {
			return nil, fmt.Errorf("source page: %w", err)
		}
	}

	m.mu.Lock()
	task := m.tasks[id]
	await := m.awaitRefresh
	m.mu.Unlock()
	if task == nil {
		return nil, ErrTaskNotFound
	}
	task.mu.Lock()
	if task.Status == StatusCompleted {
		task.mu.Unlock()
		return nil, errors.New("cannot refresh URL of an already completed download")
	}
	version := task.actionVersion
	// A nonzero offset also detects servers that only honor a range starting at zero.
	// Sample a saved byte so the probe stays within the file even when its size is unknown.
	var probeOffset int64
	for _, seg := range task.Segments {
		if seg.CurrentByte > seg.StartByte && seg.CurrentByte > 1 {
			probeOffset = seg.CurrentByte - 1
			break
		}
	}
	filename := task.OriginalFilename
	if filename == "" {
		filename = task.Filename
	}
	public, _ := sanitizePublicHeaders(task.Headers)
	var secret map[string]string
	sameOrigin := isSameOrigin(task.URL, cleanURL)
	if sameOrigin {
		secret = maps.Clone(task.secretHeaders)
	}
	task.mu.Unlock()
	public, secret = applyHeaderUpdates(public, secret, req.Headers)

	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	stop := context.AfterFunc(m.rootCtx, cancel)
	defer stop()
	probe, err := probeURL(ctx, cleanURL, effectiveHeaders(public, secret), filename, true, probeOffset)
	if err != nil {
		return nil, fmt.Errorf("replacement URL check failed: %w", err)
	}

	// Recheck progress and the capture session under the commit locks. A running worker
	// must release its file before the replacement can use the same segment offsets.
	commit := func() (<-chan struct{}, error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.tasks[id] != task {
			return nil, ErrTaskNotFound
		}
		if (await.TaskID == id || m.awaitRefresh.TaskID == id) && m.awaitRefresh != await {
			return nil, errors.New("auto re-capture changed while checking the replacement URL")
		}
		task.mu.Lock()
		defer task.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := m.rootCtx.Err(); err != nil {
			return nil, err
		}
		if task.actionVersion != version || task.Status == StatusCompleted {
			return nil, errors.New("download changed while checking the replacement URL")
		}
		if err := probe.validateResume(task.TotalSize, task.Downloaded, task.ETag); err != nil {
			return nil, err
		}
		if task.running {
			task.stopReason = StatusPaused
			task.runCancel()
			return task.doneCh, nil
		}
		task.actionVersion++
		if !sameOrigin || task.EffectiveConnections <= 0 {
			task.EffectiveConnections = task.Connections
			task.RecoveryReason = ""
		}
		task.URL = cleanURL
		task.ExpectedURL, _ = normalizedOrigin(probe.FinalURL)
		if pageURL != "" {
			task.PageURL = pageURL
		}
		task.Headers, task.secretHeaders = public, secret
		task.pendingProbe = probe
		if task.TotalSize <= 0 && probe.TotalSize >= 0 {
			task.TotalSize = probe.TotalSize
			if len(task.Segments) == 1 && task.Segments[0].EndByte < 0 {
				task.Segments[0].EndByte = probe.TotalSize - 1
			}
		}
		task.SupportsRange = probe.SupportsRange
		task.StatusCode = probe.StatusCode
		task.Status = StatusQueued
		task.Error = ""
		task.LastError = ""
		task.RetryCount = 0
		task.NextRetryAt = nil
		task.Speed = 0
		task.ETA = 0
		task.UpdatedAt = time.Now()
		if await.Active && await.TaskID == id {
			m.awaitRefresh = AwaitRefreshState{}
			m.broadcast(Event{Type: "await_refresh", Data: m.awaitRefresh})
		}
		return nil, nil
	}

	for {
		done, err := commit()
		if err != nil {
			return nil, err
		}
		if done == nil {
			break
		}
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	m.saveState()
	m.notifyUpdate()
	m.scheduleNext()

	return task.Clone(), nil
}

// SetSpeedLimit updates the per-download bandwidth ceiling (in KB/s; 0 = unlimited) live.
func (m *Manager) SetSpeedLimit(id string, kbps int64) (*DownloadTask, error) {
	if kbps < 0 {
		kbps = 0
	}
	task, err := m.getTask(id)
	if err != nil {
		return nil, err
	}

	task.mu.Lock()
	task.SpeedLimitKBPS = kbps
	if task.limiter == nil {
		task.limiter = newRateLimiter(kbps)
	} else {
		task.limiter.SetLimitKBPS(kbps)
	}
	if task.Status == StatusDownloading {
		if kbps > 0 && task.etaSpeed > float64(kbps)*1024 {
			task.etaSpeed = float64(kbps) * 1024
		}
		task.ETA = task.computeETALocked()
	}
	task.UpdatedAt = time.Now()
	task.mu.Unlock()

	m.saveState()
	m.notifyUpdate()
	return task.Clone(), nil
}

// SetAwaitRefresh activates or cancels Auto Re-Capture mode for a task.
// When active and openPage is true, broadcasts an "open_refresh_page" event to the browser extension.
func (m *Manager) SetAwaitRefresh(id string, active bool, openPage bool) (AwaitRefreshState, error) {
	return m.SetAwaitRefreshPage(id, active, openPage, "")
}

// SetAwaitRefreshPage optionally updates the source page as part of arming capture.
func (m *Manager) SetAwaitRefreshPage(id string, active, openPage bool, pageURL string) (AwaitRefreshState, error) {
	m.mu.Lock()
	if !active {
		if id == "" || m.awaitRefresh.TaskID == id {
			m.awaitRefresh = AwaitRefreshState{Active: false}
		}
		stateCopy := m.awaitRefresh
		m.broadcast(Event{Type: "await_refresh", Data: stateCopy})
		m.mu.Unlock()
		m.notifyUpdate()
		return stateCopy, nil
	}

	task, ok := m.tasks[id]
	if !ok {
		m.mu.Unlock()
		return AwaitRefreshState{}, ErrTaskNotFound
	}
	task.mu.Lock()
	if task.Status == StatusCompleted {
		task.mu.Unlock()
		m.mu.Unlock()
		return AwaitRefreshState{}, errors.New("cannot refresh an already completed download")
	}
	pageURL = strings.TrimSpace(pageURL)
	validatePage := openPage || pageURL != ""
	pageChanged := pageURL != "" && pageURL != task.PageURL
	if pageURL == "" {
		pageURL = task.PageURL
	}
	if validatePage {
		if _, err := validateHTTPURL(pageURL); err != nil {
			task.mu.Unlock()
			m.mu.Unlock()
			return AwaitRefreshState{}, fmt.Errorf("source page: %w", err)
		}
	}
	if pageChanged {
		task.PageURL = pageURL
		task.UpdatedAt = time.Now()
	}

	original := task.OriginalFilename
	if original == "" {
		original = inferredOriginalFilename(task.Filename, task.URL)
	}
	origin := task.ExpectedURL
	if origin == "" {
		origin, _ = normalizedOrigin(task.URL)
	}
	m.awaitRefresh = AwaitRefreshState{
		Active:           true,
		TaskID:           task.ID,
		Filename:         task.Filename,
		OriginalFilename: original,
		ExpectedURL:      origin,
		PageURL:          pageURL,
		TotalSize:        task.TotalSize,
		StartedAt:        time.Now(),
	}
	stateCopy := m.awaitRefresh
	task.mu.Unlock()

	m.broadcast(Event{Type: "await_refresh", Data: stateCopy})
	if openPage {
		m.broadcast(Event{Type: "open_refresh_page", Data: stateCopy})
	}
	m.mu.Unlock()
	if pageChanged {
		m.saveState()
	}
	m.notifyUpdate()
	return stateCopy, nil
}

func (m *Manager) onTaskFinished(task *DownloadTask) {
	m.saveState()
	m.notifyUpdate()
	m.scheduleNext()
}

func (m *Manager) scheduleNext() {
	m.mu.Lock()
	if m.rootCtx.Err() != nil {
		m.mu.Unlock()
		return
	}

	maxConc := m.settings.MaxConcurrent
	if maxConc < 1 {
		maxConc = 1
	}

	active := 0
	var queued []*DownloadTask
	for _, id := range m.order {
		t, ok := m.tasks[id]
		if !ok {
			continue
		}
		t.mu.Lock()
		if t.running || t.Status == StatusProbing || t.Status == StatusDownloading {
			active++
		} else if t.Status == StatusQueued {
			queued = append(queued, t)
		}
		t.mu.Unlock()
	}

	type startSpec struct {
		task   *DownloadTask
		ctx    context.Context
		cancel context.CancelFunc
		doneCh chan struct{}
	}
	var toStart []startSpec
	for _, t := range queued {
		if active >= maxConc {
			break
		}
		t.mu.Lock()
		if !t.running && t.Status == StatusQueued {
			ctx, cancel := context.WithCancel(m.rootCtx)
			doneCh := make(chan struct{})
			t.running = true
			t.connWakeCh = make(chan struct{}, 1)
			t.doneCh = doneCh
			t.runCancel = cancel
			t.stopReason = ""
			t.Status = StatusProbing
			active++
			m.wg.Add(1)
			toStart = append(toStart, startSpec{
				task:   t,
				ctx:    ctx,
				cancel: cancel,
				doneCh: doneCh,
			})
		}
		t.mu.Unlock()
	}
	m.mu.Unlock()

	for _, s := range toStart {
		go func(spec startSpec) {
			defer m.wg.Done()
			m.runTask(spec.task, spec.ctx, spec.cancel, spec.doneCh)
		}(s)
	}
}

// Shutdown gracefully stops all active tasks and persists state to disk.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	m.rootCancel()
	m.mu.Unlock()

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}

	m.saveState()
}
