package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func recoveryManager(t *testing.T) *Manager {
	t.Helper()
	m := newTestManager(t)
	m.restrictionSchedule = nil
	m.ambiguous403Cooldown = 0
	m.retrySchedule = []time.Duration{time.Millisecond}
	return m
}

func recoveryServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv.URL
}

func startRecovery(t *testing.T, m *Manager, req AddDownloadRequest) string {
	t.Helper()
	task, _, err := m.AddDownload(req)
	if err != nil {
		t.Fatal(err)
	}
	return task.ID
}

// Wait for the actual worker teardown, including the drain of canceled jobs.
func stoppedTask(t *testing.T, m *Manager, id string, want DownloadStatus) *DownloadTask {
	t.Helper()
	task, err := m.getTask(id)
	if err != nil {
		t.Fatal(err)
	}
	task.mu.Lock()
	done := task.doneCh
	task.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("worker did not exit: %+v", task.Clone())
		}
	}
	d := task.Clone()
	if d.Status != want || d.ActiveConnections != 0 || d.NextRetryAt != nil {
		t.Fatalf("expected %s and no pending work, got %+v", want, d)
	}
	return d
}

func recoveryEvent(t *testing.T, events <-chan Event, match func(*DownloadTask) bool) *DownloadTask {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	var last *DownloadTask
	for {
		select {
		case ev := <-events:
			if ev.Type == "link_expired" {
				t.Fatalf("unexpected link_expired event: %+v", ev.Data)
			}
			if snap, ok := ev.Data.(StateSnapshot); ok && len(snap.Downloads) > 0 {
				last = snap.Downloads[0]
				if match(last) {
					return last
				}
				if last.Status == StatusError {
					t.Fatalf("unexpected error: %s", last.Error)
				}
			}
		case <-timer.C:
			t.Fatalf("missing recovery event, last state: %+v", last)
		}
	}
}

func checkRecoveryFile(t *testing.T, task *DownloadTask, data []byte) {
	t.Helper()
	got, err := os.ReadFile(task.TargetPath)
	if err != nil {
		t.Fatal(err)
	}
	if task.Downloaded != int64(len(data)) || sha256.Sum256(got) != sha256.Sum256(data) || !bytes.Equal(got, data) {
		t.Fatalf("corrupt download: saved=%d size=%d hash=%x", task.Downloaded, len(got), sha256.Sum256(got))
	}
}

const recoverySize = 8 * minSegmentSplitSize

// Recreate eight checkpoints at 89% overall completion. Two are complete,
// and the remaining six have different amounts of missing data.
func savedRecoveryTask(t *testing.T, m *Manager, url string, data []byte) *DownloadTask {
	t.Helper()
	dir := m.GetSettings().DownloadDir
	path := filepath.Join(dir, "partial.zip")
	task := &DownloadTask{
		ID: "saved", URL: url, Filename: "partial.zip", SaveDir: dir,
		TargetPath: path, TempPath: path + ".dlmpart", TotalSize: int64(len(data)),
		Connections: 8, EffectiveConnections: 8, SupportsRange: true, Status: StatusLinkExpired,
		Segments: buildSegments(int64(len(data)), true, 8),
	}
	part := make([]byte, len(data))
	for i, missing := range []int64{0, 6000, 10000, 12000, 0, 8000, 9000, 13000} {
		s := task.Segments[i]
		s.CurrentByte = s.EndByte + 1 - missing
		s.Status = SegmentPaused
		if missing == 0 {
			s.Status = SegmentCompleted
		}
		copy(part[s.StartByte:s.CurrentByte], data[s.StartByte:s.CurrentByte])
		task.Downloaded += s.CurrentByte - s.StartByte
	}
	if err := os.WriteFile(task.TempPath, part, 0600); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.tasks[task.ID] = task
	m.order = append(m.order, task.ID)
	m.mu.Unlock()
	return task.Clone()
}

func requestedBytes(t *testing.T, r *http.Request) (int64, int64) {
	t.Helper()
	var start, end int64
	if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
		t.Errorf("bad range %q", r.Header.Get("Range"))
	}
	return start, end
}

func TestRecoveryConnectionCaps(t *testing.T) {
	t.Parallel()
	data, _ := makePayload(recoverySize)
	for _, tc := range []struct {
		name         string
		initial, cap int
		saved, plain bool
		speed        int64
		limits       []int
	}{
		{"two", 8, 2, false, false, 0, []int{8, 4, 2}},
		{"pixeldrain-five", 8, 5, true, false, 0, []int{8, 4}},
		{"pixeldrain-two", 8, 2, true, false, 0, []int{8, 4, 2}},
		{"ambiguous", 2, 1, false, true, 0, []int{2, 1}},
		{"limited", 8, 5, false, false, 500, []int{8, 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var active, probes, refusals atomic.Int32
			var accepted sync.Map
			want := make(map[int64]int64)
			release := make(chan struct{})
			// Keep all admitted workers open until the coordinator acknowledges
			// every reduction. Rejected workers can finish in any order.
			url := recoveryServer(t, func(w http.ResponseWriter, r *http.Request) {
				start, end := requestedBytes(t, r)
				if start == end {
					if start != 0 {
						probes.Add(1)
						if !tc.plain || active.Load() != 0 {
							t.Errorf("unexpected probe at %d with %d active", start, active.Load())
						}
					}
					serveRangePayload(w, r, data, "")
					return
				}
				if e, ok := want[start]; !ok || e != end {
					t.Errorf("requested saved or misaligned bytes %d-%d", start, end)
				}
				if int(active.Add(1)) > tc.cap {
					active.Add(-1)
					refusals.Add(1)
					if tc.plain {
						http.Error(w, "Forbidden", 403)
					} else {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(403)
						fmt.Fprint(w, `{"success":false,"value":"max_concurrent_downloads","message":"Too many simultaneous downloads"}`)
					}
					return
				}
				defer active.Add(-1)
				if _, dup := accepted.LoadOrStore(start, end); dup {
					t.Errorf("repeated healthy range %d-%d", start, end)
				}
				select {
				case <-release:
					serveRangePayload(w, r, data, "")
				case <-r.Context().Done():
					t.Errorf("healthy request canceled at %d", start)
				}
			})
			m := recoveryManager(t)
			if tc.speed > 0 {
				m.bodyReadTimeout = 100 * time.Millisecond
			}
			_, events := m.Subscribe()
			layout := buildSegments(recoverySize, true, tc.initial)
			var id string
			if tc.saved {
				saved := savedRecoveryTask(t, m, url, data)
				layout, id = saved.Segments, saved.ID
			}
			for _, s := range layout {
				if s.CurrentByte <= s.EndByte {
					want[s.CurrentByte] = s.EndByte
				}
			}
			started := time.Now()
			if tc.saved {
				if err := m.Retry(id); err != nil {
					t.Fatal(err)
				}
			} else {
				id = startRecovery(t, m, AddDownloadRequest{URL: url, Connections: tc.initial, SpeedLimitKBPS: tc.speed})
			}
			for _, limit := range tc.limits {
				recoveryEvent(t, events, func(d *DownloadTask) bool { return d.EffectiveConnections == limit })
			}
			close(release)
			recoveryEvent(t, events, func(d *DownloadTask) bool { return d.Status == StatusCompleted })
			done := stoppedTask(t, m, id, StatusCompleted)
			if done.Connections != tc.initial || done.EffectiveConnections != tc.limits[len(tc.limits)-1] || len(done.Segments) != tc.initial || refusals.Load() == 0 {
				t.Fatalf("unexpected recovery: %+v", done)
			}
			if tc.plain && probes.Load() != 1 {
				t.Fatalf("got %d nonzero probes", probes.Load())
			}
			if tc.speed > 0 && time.Since(started) < 900*time.Millisecond {
				t.Fatal("combined transfers exceeded 500 KB/s")
			}
			for start := range want {
				if _, ok := accepted.Load(start); !ok {
					t.Errorf("missing range at %d", start)
				}
			}
			checkRecoveryFile(t, done, data)
		})
	}
}

func TestRecoveryExpiredLink(t *testing.T) {
	data, _ := makePayload(recoverySize)
	for _, tc := range []struct {
		name              string
		status            int
		acceptProbe       bool
		transfers, checks int32
	}{
		{"unauthorized", 401, false, 1, 0},
		{"not-found", 404, false, 1, 0},
		{"gone", 410, false, 1, 0},
		{"login", 200, false, 1, 0},
		{"nonzero-denied", 403, false, 1, 1},
		{"only-probes-allowed", 403, true, 3, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var transfers, checks atomic.Int32
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(previous)
			url := recoveryServer(t, func(w http.ResponseWriter, r *http.Request) {
				start, end := requestedBytes(t, r)
				if start == end {
					if start != 0 {
						checks.Add(1)
					}
					if start == 0 || tc.acceptProbe {
						serveRangePayload(w, r, data, "")
						return
					}
				} else {
					transfers.Add(1)
				}
				if tc.status == 200 {
					w.Header().Set("Content-Type", "text/html; charset=UTF-8")
					fmt.Fprint(w, "<html>Sign in</html>")
					return
				}
				http.Error(w, "secret server response", tc.status)
			})
			m := recoveryManager(t)
			saved := savedRecoveryTask(t, m, url, data)
			before, err := os.ReadFile(saved.TempPath)
			if err != nil {
				t.Fatal(err)
			}
			_, events := m.Subscribe()
			one := 1
			if err := m.ResumeWithConnections(saved.ID, &one); err != nil {
				t.Fatal(err)
			}
			done := stoppedTask(t, m, saved.ID, StatusLinkExpired)
			log.SetOutput(previous)
			if !strings.Contains(logs.String(), "decision=link_expired") || strings.Contains(logs.String()+done.Error, "secret") {
				t.Fatalf("missing or unsafe expiry diagnostics: %s", logs.String())
			}
			if tc.name == "nonzero-denied" && !strings.Contains(logs.String(), "segment=-1 range=65535-65535 status=403") {
				t.Fatalf("missing failed verification probe: %s", logs.String())
			}
			if done.StatusCode != tc.status || transfers.Load() != tc.transfers || checks.Load() != tc.checks || done.Connections != 1 || done.EffectiveConnections != 1 {
				t.Fatalf("status=%d transfers=%d checks=%d connections=%d/%d", done.StatusCode, transfers.Load(), checks.Load(), done.EffectiveConnections, done.Connections)
			}
			if tc.acceptProbe && !strings.Contains(done.Error, "rejected file transfers") {
				t.Fatalf("unclear error: %q", done.Error)
			}
			after, err := os.ReadFile(saved.TempPath)
			if err != nil || !bytes.Equal(before, after) || done.Downloaded != saved.Downloaded {
				t.Fatalf("partial file changed: %v", err)
			}
			timer := time.NewTimer(3 * time.Second)
			defer timer.Stop()
			for {
				select {
				case ev := <-events:
					if ev.Type == "link_expired" && ev.Data.(*DownloadTask).ID == saved.ID {
						return
					}
				case <-timer.C:
					t.Fatal("missing link_expired")
				}
			}
		})
	}
}

func TestRecoveryRateLimit(t *testing.T) {
	t.Parallel()
	data, _ := makePayload(4096)
	for _, tc := range []struct {
		name, header    string
		always, disable bool
		want            DownloadStatus
		requests        int32
	}{
		{"seconds", "1", false, false, StatusCompleted, 2},
		{"date", "date", false, false, StatusCompleted, 2},
		{"missing", "", false, false, StatusCompleted, 2},
		{"malformed", "about a minute", false, true, StatusCompleted, 2},
		{"excessive", "121", false, false, StatusError, 1},
		{"over-year", "31536001", false, false, StatusError, 1},
		{"overflow", "18446744073709551616", false, false, StatusError, 1},
		{"exhausted", "", true, false, StatusError, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const fallback = 25 * time.Millisecond
			var requests atomic.Int32
			var earliest atomic.Int64
			url := recoveryServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") == "bytes=0-0" {
					serveRangePayload(w, r, data, "")
					return
				}
				now := time.Now()
				if requests.Add(1) > 1 && now.UnixNano() < earliest.Load() {
					t.Error("retried before cooldown expired")
				}
				if requests.Load() == 1 || tc.always {
					deadline := now.Add(fallback)
					header := tc.header
					switch header {
					case "1":
						deadline = now.Add(time.Second)
					case "date":
						deadline = now.UTC().Truncate(time.Second).Add(2 * time.Second)
						header = deadline.Format(http.TimeFormat)
					}
					earliest.Store(deadline.UnixNano())
					if header != "" {
						w.Header().Set("Retry-After", header)
					}
					http.Error(w, "slow down", 429)
					return
				}
				serveRangePayload(w, r, data, "")
			})
			m := recoveryManager(t)
			m.restrictionSchedule = []time.Duration{fallback}
			m.maxRestrictionRounds = 2
			if tc.disable {
				settings := m.GetSettings()
				settings.AutoReduceConnections = false
				if _, err := m.UpdateSettings(settings); err != nil {
					t.Fatal(err)
				}
			}
			sub, events := m.Subscribe()
			id := startRecovery(t, m, AddDownloadRequest{URL: url, Connections: 8})
			done := stoppedTask(t, m, id, tc.want)
			m.Unsubscribe(sub)
			for ev := range events {
				if ev.Type == "link_expired" {
					t.Fatal("rate limit misclassified as expired")
				}
			}
			limit := 4
			if tc.disable {
				limit = 8
			} else if tc.always {
				limit = 1
			}
			if done.EffectiveConnections != limit || requests.Load() != tc.requests {
				t.Fatalf("limit=%d requests=%d", done.EffectiveConnections, requests.Load())
			}
			if tc.want == StatusCompleted {
				checkRecoveryFile(t, done, data)
			} else if done.StatusCode != 429 || !strings.Contains(done.Error, "Try again later") {
				t.Fatalf("unexpected error: %+v", done)
			}
		})
	}
}

func TestRecoveryDiagnosticRedaction(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	data, _ := makePayload(2048)
	url := recoveryServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-0" {
			serveRangePayload(w, r, data, "")
			return
		}
		if r.Header.Get("Cookie") != "id=secretCookie" || r.Header.Get("Authorization") != "Bearer secretAuth" || r.URL.Query().Get("token") != "secretQuery" {
			t.Error("missing test credentials")
		}
		w.Header().Set("Content-Type", "application/json; charset=secretType")
		w.Header().Set("X-RateLimit-Limit", "5")
		w.Header().Set("RateLimit-Remaining", "0")
		w.Header().Set("Set-Cookie", "secretReply")
		w.WriteHeader(403)
		fmt.Fprint(w, `{"value":"max_concurrent_downloads","error":"secretError","message":"hostile response https://example.org/secretBody"}`)
	})
	m := recoveryManager(t)
	m.maxRestrictionRounds = 0
	id := startRecovery(t, m, AddDownloadRequest{URL: url + "/secretPath?token=secretQuery", Headers: map[string]string{
		"Authorization": "Bearer secretAuth", "Cookie": "id=secretCookie", "Referer": "https://example.org/secretRef",
	}})
	done := stoppedTask(t, m, id, StatusError)
	log.SetOutput(previous)
	for _, bad := range []string{"secret", "http://", "https://", "hostile response", "token=", "Bearer", "Cookie"} {
		if strings.Contains(logs.String()+done.Error+done.LastError, bad) {
			t.Errorf("diagnostic output contained %q", bad)
		}
	}
	for _, field := range []string{"segment=0 ", "range=0-2047 ", "status=403 ", "active=1 ", "limit=8 ", "next_limit=4 ", "attempt=1 ", `content_type="application/json"`, "rate_limit=5 ", "remaining=0 ", `server_code="max_concurrent_downloads"`, "reason=connection_limit ", "decision=stop"} {
		if !strings.Contains(logs.String(), field) {
			t.Errorf("missing %q in %s", field, logs.String())
		}
	}
}

func TestRecoveryRestart(t *testing.T) {
	data, _ := makePayload(recoverySize)
	url := recoveryServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-0" {
			serveRangePayload(w, r, data, "")
			return
		}
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(429)
	})
	m := recoveryManager(t)
	saved := savedRecoveryTask(t, m, url, data)
	_, events := m.Subscribe()
	if err := m.Retry(saved.ID); err != nil {
		t.Fatal(err)
	}
	recoveryEvent(t, events, func(d *DownloadTask) bool { return d.Status == StatusRetrying })
	settings := m.GetSettings()
	settings.AutoReduceConnections = false
	if _, err := m.UpdateSettings(settings); err != nil {
		t.Fatal(err)
	}
	m.Shutdown()
	before := stoppedTask(t, m, saved.ID, StatusPaused)
	reloaded, err := NewManager(filepath.Dir(m.statePath), saved.SaveDir)
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.Shutdown()
	got := reloaded.Snapshot().Downloads[0]
	if got.Connections != 8 || got.EffectiveConnections != 4 || got.Downloaded != saved.Downloaded || len(got.Segments) != 8 || !reflect.DeepEqual(got.Segments, before.Segments) || reloaded.GetSettings().AutoReduceConnections {
		t.Fatalf("lost saved state: %+v", got)
	}
	for i, s := range got.Segments {
		if s.CurrentByte != saved.Segments[i].CurrentByte {
			t.Errorf("lost checkpoint %d", i)
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"settings":{"defaultConnections":4},"downloads":[{"id":"legacy","connections":8}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	legacy, err := NewManager(dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Shutdown()
	if !legacy.GetSettings().AutoReduceConnections || legacy.Snapshot().Downloads[0].EffectiveConnections != 8 {
		t.Fatal("missing legacy defaults")
	}
}

func TestRecoveryLifecycle(t *testing.T) {
	data, _ := makePayload(recoverySize)
	for _, phase := range []string{"cooldown", "active"} {
		for _, action := range []string{"pause", "cancel", "delete", "refresh", "cross-origin", "set"} {
			t.Run(phase+"/"+action, func(t *testing.T) {
				t.Parallel()
				var oldCalls atomic.Int32
				workerExited := make(chan struct{})
				newFile := func(w http.ResponseWriter, r *http.Request) { serveRangePayload(w, r, data, "") }
				url := recoveryServer(t, func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/new" || r.Header.Get("Range") == "bytes=0-0" {
						newFile(w, r)
						return
					}
					if oldCalls.Add(1) == 1 && phase == "active" {
						<-r.Context().Done()
						close(workerExited)
						return
					}
					w.Header().Set("Retry-After", "60")
					w.WriteHeader(429)
				})
				replacement := url + "/new"
				if action == "cross-origin" {
					replacement = recoveryServer(t, newFile) + "/new"
				}
				m := recoveryManager(t)
				saved := savedRecoveryTask(t, m, url, data)
				_, events := m.Subscribe()
				two := 2
				if err := m.RetryWithConnections(saved.ID, &two); err != nil {
					t.Fatal(err)
				}
				blocked := recoveryEvent(t, events, func(d *DownloadTask) bool {
					if phase == "active" {
						return d.EffectiveConnections == 1 && d.ActiveConnections == 1
					}
					return d.Status == StatusRetrying
				})
				if blocked.Connections != 2 || blocked.EffectiveConnections != 1 {
					t.Fatalf("wrong limits: %+v", blocked)
				}
				var err error
				want := StatusPaused
				switch action {
				case "pause":
					err = m.Pause(saved.ID)
				case "cancel":
					err = m.Cancel(saved.ID)
					want = StatusCanceled
				case "delete":
					err = m.Delete(saved.ID, false)
				case "refresh", "cross-origin":
					var d *DownloadTask
					d, err = m.RefreshURL(saved.ID, RefreshURLRequest{URL: replacement})
					want = StatusCompleted
					limit := 1
					if action == "cross-origin" {
						limit = 2
					}
					if err == nil && (d.EffectiveConnections != limit || d.Connections != 2) {
						t.Fatalf("refresh changed limits: %+v", d)
					}
				case "set":
					var d *DownloadTask
					d, err = m.SetConnections(saved.ID, 3)
					if err == nil && (d.Connections != 3 || d.EffectiveConnections != 3 || d.Status != blocked.Status || !reflect.DeepEqual(d.NextRetryAt, blocked.NextRetryAt)) {
						t.Fatalf("connection change lost cooldown or progress: %+v", d)
					}
					if err == nil && phase == "cooldown" && !strings.Contains(d.Error, "3 connections") {
						t.Fatalf("stale cooldown message: %q", d.Error)
					}
					if err == nil {
						err = m.Pause(saved.ID)
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				if phase == "active" {
					select {
					case <-workerExited:
					case <-time.After(2 * time.Second):
						t.Fatal("orphaned server request")
					}
				}
				if action == "delete" {
					if _, err := m.getTask(saved.ID); !errors.Is(err, ErrTaskNotFound) {
						t.Fatal("deleted task still present")
					}
					if _, err := os.Stat(saved.TempPath); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("part file survived delete")
					}
				} else {
					d := stoppedTask(t, m, saved.ID, want)
					if want == StatusCompleted {
						checkRecoveryFile(t, d, data)
					} else if d.Downloaded != saved.Downloaded {
						t.Fatal("lost progress")
					}
				}
				m.Shutdown()
				if oldCalls.Load() != 2 {
					t.Fatalf("expected only the initial two workers, got %d requests", oldCalls.Load())
				}
			})
		}
	}
}

// Trigger cancellation as the coordinator checks a received result. The
// deferred drain must never wait for the same result a second time.
type cancelOnResult struct {
	context.Context
	cancel context.CancelFunc
	sent   atomic.Bool
}

func (c *cancelOnResult) Err() error {
	if c.sent.Load() {
		c.cancel()
	}
	return c.Context.Err()
}

func TestRecoveryCancelOnResult(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &cancelOnResult{Context: ctx, cancel: cancel}
	task := &DownloadTask{Connections: 1, Segments: buildSegments(1024, true, 1)}
	done := make(chan error, 1)
	go func() {
		done <- new(Manager).runSegments(c, task, []int{0}, &recoveryState{}, func(context.Context, *Segment, segmentJob) error {
			c.sent.Store(true)
			return nil
		}, nil)
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || task.ActiveConnections != 0 {
			t.Fatalf("cancellation: %v, active=%d", err, task.ActiveConnections)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("coordinator deadlocked draining a consumed result")
	}
}
