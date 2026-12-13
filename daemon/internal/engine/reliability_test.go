package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newTestManager(t *testing.T) *Manager {
	t.Helper()
	dir := t.TempDir()
	m, err := NewManager(filepath.Join(dir, "cfg"), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	return m
}

func TestProbeRequiresUnambiguousContentRange(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers []string
	}{
		{"missing", nil},
		{"conflicting", []string{"bytes 0-0/8", "bytes 4-4/8"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for _, header := range tc.headers {
					w.Header().Add("Content-Range", header)
				}
				w.WriteHeader(http.StatusPartialContent)
				w.Write([]byte("a"))
			}))
			defer srv.Close()
			_, err := probeURL(context.Background(), srv.URL, nil, "", false, 0)
			if !isNonRetryableAttemptError(err) || !strings.Contains(err.Error(), "Content-Range") {
				t.Fatalf("expected a permanent Content-Range error, got %v", err)
			}
		})
	}
}

func TestTwoSegmentDownloadChecksSecondRange(t *testing.T) {
	const half = 64 * 1024
	data := append(bytes.Repeat([]byte("A"), half), bytes.Repeat([]byte("B"), half)...)
	for _, test := range []string{"missing", "wrong offset", "valid"} {
		t.Run(test, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") == "bytes=65536-131071" && test != "valid" {
					if test == "wrong offset" {
						w.Header().Set("Content-Range", "bytes 0-65535/131072")
					}
					w.Header().Set("Content-Length", "65536")
					w.WriteHeader(http.StatusPartialContent)
					w.Write(data[:half])
					return
				}
				serveRangePayload(w, r, data, "halves.bin")
			}))
			t.Cleanup(srv.Close)
			m := newTestManager(t)
			task, _, err := m.AddDownload(AddDownloadRequest{URL: srv.URL, Connections: 2})
			if err != nil {
				t.Fatal(err)
			}
			done := waitForTask(t, m, task.ID, 3*time.Second, func(d *DownloadTask) bool {
				return d.Status == StatusCompleted || d.Status == StatusError || d.Status == StatusRetrying
			})
			if len(done.Segments) != 2 {
				t.Fatalf("expected two segments, got %d", len(done.Segments))
			}
			if test == "valid" {
				got, err := os.ReadFile(done.TargetPath)
				if done.Status != StatusCompleted || err != nil || !bytes.Equal(got, data) {
					t.Fatalf("valid download mismatch: status=%s bytes=%d err=%v", done.Status, len(got), err)
				}
				return
			}
			if done.Status != StatusError || !strings.Contains(done.Error, "Content-Range") || done.Segments[1].CurrentByte != half {
				t.Fatalf("unverified second range: status=%s offset=%d err=%q", done.Status, done.Segments[1].CurrentByte, done.Error)
			}
			if _, err := os.Stat(done.TargetPath); !os.IsNotExist(err) {
				t.Fatalf("expected no published file, got %v", err)
			}
			part, err := os.ReadFile(done.TempPath)
			if err != nil || len(part) != len(data) || !bytes.Equal(part[half:], make([]byte, half)) {
				t.Fatalf("second half of partial file was not left untouched: %v", err)
			}
		})
	}
}

func TestStalledResponseBodyRetries(t *testing.T) {
	data := []byte("abcdefgh")
	for _, ranged := range []bool{false, true} {
		t.Run(fmt.Sprintf("ranged=%t", ranged), func(t *testing.T) {
			var attempts atomic.Int32
			canceled := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requested := r.Header.Get("Range")
				if requested == "bytes=0-0" {
					if ranged {
						serveRangePayload(w, r, data, "stall.bin")
					} else {
						w.Write(data)
					}
					return
				}
				if attempts.Add(1) == 1 {
					w.Header().Set("Content-Length", "8")
					if ranged {
						w.Header().Set("Content-Range", "bytes 0-7/8")
						w.WriteHeader(http.StatusPartialContent)
						w.Write(data[:4])
					}
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					close(canceled)
					return
				}
				if ranged && requested != "bytes=4-7" || !ranged && requested != "" {
					t.Errorf("unexpected retry range %q", requested)
				}
				serveRangePayload(w, r, data, "stall.bin")
			}))
			t.Cleanup(srv.Close)
			m := newTestManager(t)
			m.bodyReadTimeout = 150 * time.Millisecond
			m.retrySchedule = []time.Duration{time.Millisecond}
			task, _, err := m.AddDownload(AddDownloadRequest{URL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			done := waitForTask(t, m, task.ID, 3*time.Second, func(d *DownloadTask) bool {
				return d.Status == StatusCompleted
			})
			select {
			case <-canceled:
			case <-time.After(time.Second):
				t.Fatal("stalled request was not canceled")
			}
			if got, err := os.ReadFile(done.TargetPath); err != nil || !bytes.Equal(got, data) || attempts.Load() != 2 {
				t.Fatalf("attempts=%d file=%q err=%v", attempts.Load(), got, err)
			}
		})
	}
}

func TestBodyReadTimeoutExcludesRateLimitWait(t *testing.T) {
	firstWritten := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "2")
		w.Write([]byte("a"))
		w.(http.Flusher).Flush()
		select {
		case <-firstWritten:
			w.Write([]byte("b"))
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	f, err := os.CreateTemp(t.TempDir(), "*.dlmpart")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	limiter := newRateLimiter(1)
	// Simulate bandwidth already reserved by other segments.
	limiter.nextFree = time.Now().Add(500 * time.Millisecond)
	var written int64
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err = downloadSegment(ctx, srv.URL, nil, "", false, 2, "slow.bin", 0, 1, f, limiter, 150*time.Millisecond,
		func(n int64) {
			written += n
			if written == 1 {
				close(firstWritten)
			}
		}, func(SegmentStatus, string) {})
	if err != nil || written != 2 {
		t.Fatalf("rate-limited download failed: written=%d err=%v", written, err)
	}
}

func TestRestartedBytesDoNotResetRetryBudget(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(fmt.Sprintf("unknownSize=%t", unknown), func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") == "bytes=0-0" {
					if unknown {
						w.Header().Set("Content-Range", "bytes 0-0/*")
						w.WriteHeader(http.StatusPartialContent)
					} else {
						w.Header().Set("Content-Length", "100")
					}
					w.Write([]byte("x"))
					return
				}
				w.Header().Set("Content-Length", "100")
				n := attempts.Add(1)
				if n > defaultMaxRetries+1 {
					// Bound the test even if the engine retries forever.
					w.Write(make([]byte, 100))
					return
				}
				// Even a slightly longer prefix is discarded on each restart.
				w.Write(make([]byte, n))
			}))
			t.Cleanup(srv.Close)
			m := newTestManager(t)
			m.retrySchedule = []time.Duration{time.Millisecond}
			task, _, err := m.AddDownload(AddDownloadRequest{URL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			got := waitForTask(t, m, task.ID, 5*time.Second, func(d *DownloadTask) bool {
				return d.Status == StatusError || d.Status == StatusCompleted
			})
			if got.Status != StatusError || got.RetryCount != defaultMaxRetries || attempts.Load() != defaultMaxRetries+1 {
				t.Fatalf("status=%s retries=%d attempts=%d", got.Status, got.RetryCount, attempts.Load())
			}
		})
	}
}

func TestConcurrentSameNameDownloadsOwnSeparateFiles(t *testing.T) {
	const count = 3
	ready, release := make(chan struct{}, count), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-0" {
			ready <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		serveRangePayload(w, r, []byte(r.URL.Path), "shared.bin")
	}))
	t.Cleanup(srv.Close)
	m := newTestManager(t)
	tasks := make(map[string]string)
	for i := 0; i < count; i++ {
		path := fmt.Sprintf("/download-%d", i)
		task, _, err := m.AddDownload(AddDownloadRequest{URL: srv.URL + path})
		if err != nil {
			t.Fatal(err)
		}
		tasks[task.ID] = path
	}
	for range tasks {
		select {
		case <-ready:
		case <-time.After(3 * time.Second):
			t.Fatal("concurrent probes did not start")
		}
	}
	close(release)
	for id, want := range tasks {
		done := waitForTask(t, m, id, 3*time.Second, func(d *DownloadTask) bool { return d.Status == StatusCompleted })
		if got, err := os.ReadFile(done.TargetPath); err != nil || string(got) != want || done.OriginalFilename != "shared.bin" {
			t.Fatalf("target=%s got=%q want=%q err=%v", done.TargetPath, got, want, err)
		}
		if err := os.WriteFile(done.TempPath, []byte("new owner"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := m.Delete(id, false); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(done.TempPath); err != nil || string(got) != "new owner" {
			t.Fatalf("history cleanup removed another file: %q, %v", got, err)
		}
	}
}

func TestResumeProbeRetriesTransientHTML(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("<html>Temporarily offline</html>"))
	}))
	defer srv.Close()
	_, err := probeURL(context.Background(), srv.URL, nil, "file.bin", true, 0)
	var expired *errLinkExpired
	if err == nil || errors.As(err, &expired) || isNonRetryableAttemptError(err) {
		t.Fatalf("wanted a retryable 503, got %v", err)
	}
}

func TestExpiredTaskReadyForImmediateRetry(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
			w.WriteHeader(http.StatusGone)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	m := newTestManager(t)
	task, _, err := m.AddDownload(AddDownloadRequest{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	// A slow state write must not expose an expired task while Retry
	// would still silently ignore the request because it's running.
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	close(release)
	waitForTask(t, m, task.ID, 3*time.Second, func(d *DownloadTask) bool { return d.Status == StatusLinkExpired })
	live, err := m.getTask(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	live.mu.Lock()
	defer live.mu.Unlock()
	if live.running {
		t.Fatal("expired task still occupies its worker during state persistence")
	}
}

func TestUnexpectedFullDownloadResponseCannotCommit(t *testing.T) {
	for _, test := range []string{"larger", "chunked", "unrequested partial"} {
		t.Run(test, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "" {
					w.Header().Set("Content-Length", "4")
					w.Write([]byte("file"))
					return
				}
				if test == "unrequested partial" {
					w.Header().Set("Content-Range", "bytes 4-7/8")
					w.WriteHeader(http.StatusPartialContent)
					w.Write([]byte("tail"))
					return
				}
				if test == "chunked" {
					w.(http.Flusher).Flush()
				}
				w.Write([]byte("larger file"))
			}))
			defer srv.Close()
			m := newTestManager(t)
			task := &DownloadTask{URL: srv.URL, SaveDir: m.GetSettings().DownloadDir}
			out := m.runSingleAttempt(task, context.Background())
			if out.kind != attemptError || (test != "chunked" && task.Downloaded != 0) {
				t.Fatalf("unexpected response written: outcome=%+v bytes=%d", out, task.Downloaded)
			}
		})
	}
}

func TestResumeReconcilesPartWithSavedOffsets(t *testing.T) {
	data, _ := makePayload(2 * minSegmentSplitSize)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRangePayload(w, r, data, "resume.bin")
	}))
	defer srv.Close()
	for _, test := range []string{"truncated", "oversized", "missing segment", "stale count"} {
		t.Run(test, func(t *testing.T) {
			m := newTestManager(t)
			dir := m.GetSettings().DownloadDir
			target := filepath.Join(dir, "resume.bin")
			task := &DownloadTask{
				URL: srv.URL, SaveDir: dir, Filename: "resume.bin", TargetPath: target, TempPath: target + ".dlmpart",
				TotalSize: int64(len(data)), SupportsRange: true, Connections: 2, Downloaded: minSegmentSplitSize,
				Segments: buildSegments(int64(len(data)), true, 2),
			}
			task.Segments[0].Status = SegmentCompleted
			task.Segments[0].CurrentByte = minSegmentSplitSize
			part := make([]byte, len(data))
			copy(part, data[:minSegmentSplitSize])
			switch test {
			case "truncated":
				part = part[:100]
			case "oversized":
				part = append(part, 'x')
			case "missing segment":
				task.Segments = task.Segments[:1]
			case "stale count":
				task.Downloaded = 1
			}
			if err := os.WriteFile(task.TempPath, part, 0644); err != nil {
				t.Fatal(err)
			}
			outcome := m.runSingleAttempt(task, context.Background())
			got, err := os.ReadFile(target)
			if outcome.kind != attemptCompleted || err != nil || !bytes.Equal(got, data) || task.Downloaded != int64(len(data)) {
				t.Fatalf("outcome=%+v read=%v size=%d downloaded=%d correct=%t", outcome, err, len(got), task.Downloaded, bytes.Equal(got, data))
			}
		})
	}
}

func TestLateTargetSurvivesCompletionAndDeletion(t *testing.T) {
	m := newTestManager(t)
	target := filepath.Join(m.GetSettings().DownloadDir, "busy.bin")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=0-0" {
			if err := os.WriteFile(target, []byte("user file"), 0644); err != nil {
				t.Error(err)
			}
		}
		serveRangePayload(w, r, []byte("download"), "busy.bin")
	}))
	defer srv.Close()
	task, _, err := m.AddDownload(AddDownloadRequest{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	done := waitForTask(t, m, task.ID, 3*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusCompleted || d.Status == StatusError
	})
	if got, err := os.ReadFile(target); err != nil || string(got) != "user file" {
		t.Fatalf("overwrote existing target: %q, %v", got, err)
	}
	if done.Status == StatusError {
		if got, err := os.ReadFile(done.TempPath); err != nil || string(got) != "download" {
			t.Fatalf("missing recoverable partial: %q, %v", got, err)
		}
	}
	if err := m.Delete(task.ID, true); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "user file" {
		t.Fatalf("deleted unrelated target: %q, %v", got, err)
	}
}

func TestLimitAppliesBeforeSavingProgress(t *testing.T) {
	data, _ := makePayload(4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRangePayload(w, r, data, "slow.bin")
	}))
	defer srv.Close()
	m := newTestManager(t)
	start := time.Now()
	task, _, err := m.AddDownload(AddDownloadRequest{URL: srv.URL, SpeedLimitKBPS: 1})
	if err != nil {
		t.Fatal(err)
	}
	waitForTask(t, m, task.ID, 3*time.Second, func(d *DownloadTask) bool { return d.Downloaded > 0 })
	if err := m.Pause(task.ID); err != nil {
		t.Fatal(err)
	}
	paused := m.Snapshot().Downloads[0]
	if max := int64((time.Since(start).Seconds() + 0.2) * 1024); paused.Status != StatusPaused || paused.Downloaded > max {
		t.Fatalf("status=%s progress=%d allowed=%d", paused.Status, paused.Downloaded, max)
	}
	if _, err := m.SetSpeedLimit(task.ID, 0); err != nil {
		t.Fatal(err)
	}
	if err := m.Resume(task.ID); err != nil {
		t.Fatal(err)
	}
	done := waitForTask(t, m, task.ID, 3*time.Second, func(d *DownloadTask) bool { return d.Status == StatusCompleted })
	if got, err := os.ReadFile(done.TargetPath); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("resume lost bytes: size=%d err=%v", len(got), err)
	}
}
