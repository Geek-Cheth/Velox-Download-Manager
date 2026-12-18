package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func makePayload(size int) ([]byte, [32]byte) {
	buf := make([]byte, size)
	for i := range buf {
		buf[i] = byte((i*31 + 7) % 251)
	}
	return buf, sha256.Sum256(buf)
}

func serveRangePayload(w http.ResponseWriter, r *http.Request, data []byte, filename string) {
	total := len(data)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Content-Type", "application/octet-stream")
	if filename != "" {
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	}

	rangeHdr := r.Header.Get("Range")
	if rangeHdr == "" {
		w.Header().Set("Content-Length", strconv.Itoa(total))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}

	if !strings.HasPrefix(rangeHdr, "bytes=") {
		http.Error(w, "invalid range", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	spec := strings.TrimPrefix(rangeHdr, "bytes=")
	parts := strings.SplitN(spec, "-", 2)
	start, err := strconv.Atoi(parts[0])
	if err != nil || start < 0 || start >= total {
		http.Error(w, "range out of bounds", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	end := total - 1
	if len(parts) == 2 && parts[1] != "" {
		parsedEnd, err := strconv.Atoi(parts[1])
		if err == nil && parsedEnd < total {
			end = parsedEnd
		}
	}
	if end < start {
		http.Error(w, "invalid range end", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	chunk := data[start : end+1]
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
	w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(chunk)
}

func waitForTask(t *testing.T, mgr *Manager, id string, timeout time.Duration, pred func(*DownloadTask) bool) *DownloadTask {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		snap := mgr.Snapshot()
		for _, d := range snap.Downloads {
			if d.ID == id && pred(d) {
				return d
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	snap := mgr.Snapshot()
	for _, d := range snap.Downloads {
		if d.ID == id {
			t.Fatalf("timed out waiting for task %s; current status=%s downloaded=%d total=%d err=%q",
				id, d.Status, d.Downloaded, d.TotalSize, d.Error)
		}
	}
	t.Fatalf("task %s not found", id)
	return nil
}

func TestMultiSegmentDownloadAndSHA256(t *testing.T) {
	data, expectedHash := makePayload(2 * 1024 * 1024) // 2 MB

	var rangeCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			rangeCalls.Add(1)
		}
		serveRangePayload(w, r, data, "sample-archive.bin")
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	tmp := t.TempDir()
	mgr, err := NewManager(filepath.Join(tmp, "cfg"), filepath.Join(tmp, "dl"))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown()

	task, refreshed, err := mgr.AddDownload(AddDownloadRequest{
		URL:         srv.URL + "/download",
		Connections: 8,
	})
	if err != nil || refreshed {
		t.Fatalf("AddDownload unexpected result: refreshed=%v err=%v", refreshed, err)
	}

	done := waitForTask(t, mgr, task.ID, 10*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusCompleted
	})

	if len(done.Segments) != 8 {
		t.Fatalf("expected 8 segments, got %d", len(done.Segments))
	}
	if rangeCalls.Load() < 8 {
		t.Fatalf("expected >= 8 range requests, got %d", rangeCalls.Load())
	}
	if done.Filename != "sample-archive.bin" {
		t.Fatalf("expected filename sample-archive.bin from Content-Disposition, got %q", done.Filename)
	}

	gotBytes, err := os.ReadFile(done.TargetPath)
	if err != nil {
		t.Fatalf("failed to read downloaded file: %v", err)
	}
	if sha256.Sum256(gotBytes) != expectedHash {
		t.Fatalf("SHA-256 mismatch on downloaded file")
	}
	if _, err := os.Stat(done.TempPath); !os.IsNotExist(err) {
		t.Fatalf("expected .dlmpart temp file to be removed/renamed")
	}
}

func TestPauseResumeAndRestartPersistence(t *testing.T) {
	data, expectedHash := makePayload(1024 * 1024) // 1 MB

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Throttle non-probe responses slightly so we can pause cleanly mid-flight.
		if r.Header.Get("Range") != "bytes=0-0" {
			time.Sleep(15 * time.Millisecond)
		}
		serveRangePayload(w, r, data, "resumable.bin")
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	dlDir := filepath.Join(tmp, "dl")

	mgr1, err := NewManager(cfgDir, dlDir)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	task, _, err := mgr1.AddDownload(AddDownloadRequest{
		URL:         srv.URL + "/file",
		Connections: 4,
	})
	if err != nil {
		t.Fatalf("AddDownload failed: %v", err)
	}

	// Wait until downloading starts, then pause immediately.
	waitForTask(t, mgr1, task.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusDownloading || d.Status == StatusCompleted
	})
	if err := mgr1.Pause(task.ID); err != nil {
		t.Fatalf("Pause failed: %v", err)
	}
	// Shut down first manager and reload a fresh Manager from state.json to verify restart persistence.
	mgr1.Shutdown()

	mgr2, err := NewManager(cfgDir, dlDir)
	if err != nil {
		t.Fatalf("reload NewManager failed: %v", err)
	}
	defer mgr2.Shutdown()

	snap := mgr2.Snapshot()
	if len(snap.Downloads) != 1 {
		t.Fatalf("expected 1 persisted download, got %d", len(snap.Downloads))
	}
	if snap.Downloads[0].Status != StatusPaused && snap.Downloads[0].Status != StatusCompleted {
		t.Fatalf("expected paused/completed after restart, got %s", snap.Downloads[0].Status)
	}

	if snap.Downloads[0].Status == StatusPaused {
		if err := mgr2.Resume(task.ID); err != nil {
			t.Fatalf("Resume failed: %v", err)
		}
	}

	done := waitForTask(t, mgr2, task.ID, 10*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusCompleted
	})
	gotBytes, err := os.ReadFile(done.TargetPath)
	if err != nil {
		t.Fatalf("failed reading target file: %v", err)
	}
	if sha256.Sum256(gotBytes) != expectedHash {
		t.Fatalf("SHA-256 mismatch after pause/resume across restart")
	}
}

func TestExpiredLinkDetectionAndManualRefreshURL(t *testing.T) {
	data, expectedHash := makePayload(1536 * 1024) // 1.5 MB

	var v1Expired atomic.Bool
	var v2Requests atomic.Int32
	var v2Mu sync.Mutex
	var v2Ranges []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.URL.Query().Get("token")
		if tok == "v1" {
			if v1Expired.Load() {
				http.Error(w, "signed url expired", http.StatusForbidden)
				return
			}
			// Serve slowly so we can expire v1 mid-download after some bytes are written.
			rangeHdr := r.Header.Get("Range")
			if rangeHdr != "bytes=0-0" {
				time.Sleep(40 * time.Millisecond)
				// Stream small piece then check expiry if not already expired.
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Type", "application/octet-stream")
				spec := strings.TrimPrefix(rangeHdr, "bytes=")
				parts := strings.SplitN(spec, "-", 2)
				start, _ := strconv.Atoi(parts[0])
				end, _ := strconv.Atoi(parts[1])
				mid := start + (end-start+1)/2
				if mid <= start {
					mid = end
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
				w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(data[start : mid+1])
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				time.Sleep(80 * time.Millisecond)
				// Truncate connection prematurely or finish if still valid:
				return
			}
			serveRangePayload(w, r, data, "video-pack.zip")
			return
		}

		if tok == "v2" {
			if r.Header.Get("Cookie") != "session=original" || r.Header.Get("X-Test") != "accepted" {
				http.Error(w, "missing merged headers", http.StatusUnauthorized)
				return
			}
			v2Requests.Add(1)
			v2Mu.Lock()
			v2Ranges = append(v2Ranges, r.Header.Get("Range"))
			v2Mu.Unlock()
			serveRangePayload(w, r, data, "video-pack.zip")
			return
		}

		switch tok {
		case "html", "html-range":
			w.Header().Set("Content-Type", "text/html")
			if tok == "html-range" {
				w.Header().Set("Content-Range", "bytes 0-0/300")
				w.WriteHeader(http.StatusPartialContent)
			}
			fmt.Fprint(w, "<html>Login</html>")
			return
		case "wrong-size":
			serveRangePayload(w, r, data[:1024], "video-pack.zip")
			return
		case "wrong-offset", "missing-range":
			if tok == "wrong-offset" {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", len(data)))
			}
			w.WriteHeader(http.StatusPartialContent)
			w.Write(data[:1])
			return
		case "no-range":
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.Write(data)
			return
		case "401", "403", "404", "410":
			code, _ := strconv.Atoi(tok)
			http.Error(w, "expired", code)
			return
		}
		http.NotFound(w, r)
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	tmp := t.TempDir()
	mgr, err := NewManager(filepath.Join(tmp, "cfg"), filepath.Join(tmp, "dl"))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown()

	dlDir := filepath.Join(tmp, "dl")
	if err := os.MkdirAll(dlDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dlDir, "video-pack.zip"), []byte("existing file"), 0644); err != nil {
		t.Fatal(err)
	}
	task, _, err := mgr.AddDownload(AddDownloadRequest{
		URL:         strings.Replace(srv.URL, "://", "://test:password@", 1) + "/file?token=v1",
		PageURL:     "https://example.com/files/video-pack",
		Connections: 4,
		Headers:     map[string]string{"Cookie": "session=original"},
	})
	if err != nil {
		t.Fatalf("AddDownload failed: %v", err)
	}

	// Wait until partial progress has landed, then expire token=v1.
	waitForTask(t, mgr, task.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Downloaded > 0
	})
	v1Expired.Store(true)

	// Pause and resume (or retry) against expired v1 to verify 403 -> link_expired transition.
	if err := mgr.Pause(task.ID); err != nil {
		t.Fatalf("Pause failed: %v", err)
	}
	if err := mgr.Resume(task.ID); err != nil {
		t.Fatalf("Resume failed: %v", err)
	}

	expired := waitForTask(t, mgr, task.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusLinkExpired
	})
	if expired.StatusCode != http.StatusForbidden {
		t.Fatalf("expected statusCode 403, got %d", expired.StatusCode)
	}
	if expired.Downloaded == 0 {
		t.Fatalf("expected partial bytes to be preserved when link expired")
	}

	armed, err := mgr.SetAwaitRefresh(task.ID, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if expired.OriginalFilename != "video-pack.zip" || expired.Filename != "video-pack (1).zip" ||
		armed.OriginalFilename != expired.OriginalFilename || armed.Filename != expired.Filename || armed.ExpectedURL != srv.URL {
		t.Fatalf("unexpected capture metadata: %+v", armed)
	}
	partial, err := os.ReadFile(expired.TempPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ token, reason string }{
		{"401", "401"}, {"403", "403"}, {"404", "404"}, {"410", "410"},
		{"html", "HTML"}, {"html-range", "HTML"}, {"wrong-size", "different file size"},
		{"no-range", "byte-range"}, {"wrong-offset", "Content-Range"}, {"missing-range", "Content-Range"},
	} {
		t.Run(tc.token, func(t *testing.T) {
			_, err := mgr.RefreshURL(task.ID, RefreshURLRequest{
				URL:     srv.URL + "/file?token=" + tc.token,
				PageURL: "https://example.com/rejected",
				Headers: map[string]string{"Cookie": "session=rejected", "X-Test": "rejected"},
			})
			if err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("expected rejection containing %q, got %v", tc.reason, err)
			}
			snap := mgr.Snapshot()
			if snap.AwaitRefresh != armed || !reflect.DeepEqual(snap.Downloads[0], expired) {
				t.Fatal("rejected URL changed the task or capture session")
			}
			if contents, err := os.ReadFile(expired.TempPath); err != nil || !bytes.Equal(contents, partial) {
				t.Fatalf("rejected URL changed the partial file (read error %v)", err)
			}
		})
	}

	// Refresh URL manually with token=v2 and verify completion + exact SHA-256.
	if _, err := mgr.RefreshURL(task.ID, RefreshURLRequest{
		URL:     srv.URL + "/file?token=v2",
		Headers: map[string]string{"X-Test": "accepted"},
	}); err != nil {
		t.Fatalf("RefreshURL failed: %v", err)
	}

	done := waitForTask(t, mgr, task.ID, 10*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusCompleted
	})

	if v2Requests.Load() == 0 {
		t.Fatalf("expected refreshed URL v2 to be requested")
	}
	if mgr.Snapshot().AwaitRefresh.Active {
		t.Fatal("successful refresh kept the capture session armed")
	}
	remaining := map[string]int{}
	for _, seg := range expired.Segments {
		if seg.CurrentByte <= seg.EndByte {
			remaining[fmt.Sprintf("bytes=%d-%d", seg.CurrentByte, seg.EndByte)]++
		}
	}
	v2Mu.Lock()
	var probeStart, probeEnd int64
	_, probeErr := fmt.Sscanf(v2Ranges[0], "bytes=%d-%d", &probeStart, &probeEnd)
	if probeErr != nil || probeStart <= 0 || probeEnd != probeStart {
		t.Errorf("refresh did not probe a single nonzero byte: %q", v2Ranges[0])
	}
	for _, got := range v2Ranges[1:] {
		remaining[got]--
	}
	v2Mu.Unlock()
	for r, count := range remaining {
		if count != 0 {
			t.Fatalf("unexpected requests for %s after refresh (difference %d)", r, count)
		}
	}

	gotBytes, err := os.ReadFile(done.TargetPath)
	if err != nil {
		t.Fatalf("failed to read completed file: %v", err)
	}
	if sha256.Sum256(gotBytes) != expectedHash {
		t.Fatalf("SHA-256 mismatch after RefreshURL")
	}
}

func TestSegmentChecksContentRangeBeforeWriting(t *testing.T) {
	for _, tc := range []struct {
		header string
		wantOK bool
	}{
		{"bytes 0-3/10", false}, {"bytes 4-7/11", false}, {"bytes */10", false}, {"invalid", false},
		{"bytes 4-7/10", true}, {"bytes 4-7/*", true}, {"", false},
	} {
		t.Run(tc.header, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "bytes=4-7" {
					t.Errorf("unexpected request range %q", r.Header.Get("Range"))
				}
				if tc.header != "" {
					w.Header().Set("Content-Range", tc.header)
				}
				w.WriteHeader(http.StatusPartialContent)
				fmt.Fprint(w, "abcd")
			}))
			defer func() {
				srv.CloseClientConnections()
				srv.Close()
			}()
			f, err := os.CreateTemp(t.TempDir(), "*.dlmpart")
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if _, err := f.WriteString("0123456789"); err != nil {
				t.Fatal(err)
			}
			var written int64
			var status SegmentStatus
			err = downloadSegment(context.Background(), srv.URL, nil, "", true, 10, "payload.bin", 4, 7, f, nil, time.Second,
				func(n int64) { written += n }, func(s SegmentStatus, _ string) { status = s })
			want := "0123456789"
			if tc.wantOK {
				want = "0123abcd89"
				if err != nil || written != 4 || status != SegmentCompleted {
					t.Fatalf("valid response failed: err=%v written=%d status=%s", err, written, status)
				}
			} else if err == nil || !strings.Contains(err.Error(), "Content-Range") || written != 0 || status != SegmentError {
				t.Fatalf("invalid range accepted: err=%v written=%d status=%s", err, written, status)
			}
			if contents, err := os.ReadFile(f.Name()); err != nil || string(contents) != want {
				t.Fatalf("partial file = %q, want %q (read error %v)", contents, want, err)
			}
		})
	}
}

func TestRefreshOfLegacyUnknownSizePartial(t *testing.T) {
	tmp := t.TempDir()
	target := filepath.Join(tmp, "archive (1).zip")
	data, hash := makePayload(200)
	const saved = 50
	if err := os.WriteFile(target+".dlmpart", data[:saved], 0644); err != nil {
		t.Fatal(err)
	}
	old := &DownloadTask{
		ID: "legacy", URL: "https://user:pass@files.example/archive.zip?token=old",
		Filename: "archive (1).zip", SaveDir: tmp, TargetPath: target, TempPath: target + ".dlmpart",
		Downloaded: saved, TotalSize: -1, SupportsRange: true, Status: StatusLinkExpired,
		Segments: []*Segment{{CurrentByte: saved, EndByte: -1, Status: SegmentPaused}},
	}
	state, err := json.Marshal(persistedState{Downloads: []*DownloadTask{old}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "state.json"), state, 0600); err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(tmp, tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()
	armed, err := mgr.SetAwaitRefresh(old.ID, true, false)
	if err != nil || armed.OriginalFilename != "archive.zip" || armed.ExpectedURL != "https://files.example" {
		t.Fatalf("legacy capture metadata: %+v, %v", armed, err)
	}
	replacement := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Range") {
		case "bytes=49-49":
			w.Header().Set("Content-Range", "bytes 49-49/*")
			w.WriteHeader(http.StatusPartialContent)
			w.Write(data[49:50])
		case "bytes=50-":
			serveRangePayload(w, r, data, "archive.zip")
		default:
			t.Errorf("unexpected range %q", r.Header.Get("Range"))
			http.Error(w, "wrong range", http.StatusBadRequest)
		}
	}))
	defer func() {
		replacement.CloseClientConnections()
		replacement.Close()
	}()
	if _, err := mgr.RefreshURL(old.ID, RefreshURLRequest{URL: replacement.URL}); err != nil {
		t.Fatal(err)
	}
	done := waitForTask(t, mgr, old.ID, 5*time.Second, func(d *DownloadTask) bool { return d.Status == StatusCompleted })
	if contents, err := os.ReadFile(done.TargetPath); err != nil || sha256.Sum256(contents) != hash || done.Downloaded != int64(len(data)) {
		t.Fatalf("unknown-length resume failed: size=%d downloaded=%d err=%v", len(contents), done.Downloaded, err)
	}
}

func TestSlowRefreshRespectsRequestAndCaptureCancellation(t *testing.T) {
	for _, action := range []string{"cancel request", "rearm capture", "cancel download"} {
		t.Run(action, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/old" {
					http.Error(w, "expired", http.StatusGone)
					return
				}
				close(started)
				select {
				case <-r.Context().Done():
				case <-release:
					serveRangePayload(w, r, []byte("content"), "file.bin")
				}
			}))
			defer func() {
				srv.CloseClientConnections()
				srv.Close()
			}()
			tmp := t.TempDir()
			mgr, err := NewManager(filepath.Join(tmp, "cfg"), tmp)
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Shutdown()
			task, _, err := mgr.AddDownload(AddDownloadRequest{URL: srv.URL + "/old"})
			if err != nil {
				t.Fatal(err)
			}
			waitForTask(t, mgr, task.ID, 3*time.Second, func(d *DownloadTask) bool { return d.Status == StatusLinkExpired })
			armed, err := mgr.SetAwaitRefresh(task.ID, true, false)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, err := mgr.RefreshURLContext(ctx, task.ID, RefreshURLRequest{URL: srv.URL + "/new"})
				result <- err
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("replacement probe did not start")
			}
			wantStatus := StatusLinkExpired
			switch action {
			case "cancel request":
				cancel()
			case "rearm capture":
				armed, err = mgr.SetAwaitRefreshPage(task.ID, true, false, "https://example.com/new-page")
				close(release)
			case "cancel download":
				wantStatus = StatusCanceled
				err = mgr.Cancel(task.ID)
				close(release)
			}
			if err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-result:
				if err == nil {
					t.Fatal("stale refresh was accepted")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("replacement probe did not stop")
			}
			snap := mgr.Snapshot()
			if snap.AwaitRefresh != armed || snap.Downloads[0].Status != wantStatus || snap.Downloads[0].URL != task.URL {
				t.Fatal("stale candidate overwrote newer state")
			}
		})
	}
}

func TestAutoRecaptureAwaitRefreshRouting(t *testing.T) {
	data, expectedHash := makePayload(768 * 1024) // 768 KB

	var seenCookie atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.URL.Query().Get("token")
		if tok == "expired" {
			http.Error(w, "gone", http.StatusGone)
			return
		}
		if tok == "fresh" {
			seenCookie.Store(r.Header.Get("Cookie"))
			serveRangePayload(w, r, data, "installer.iso")
			return
		}
		http.NotFound(w, r)
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	tmp := t.TempDir()
	mgr, err := NewManager(filepath.Join(tmp, "cfg"), filepath.Join(tmp, "dl"))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown()

	subID, evCh := mgr.Subscribe()
	defer mgr.Unsubscribe(subID)

	task, _, err := mgr.AddDownload(AddDownloadRequest{
		URL:         srv.URL + "/item?token=expired",
		PageURL:     "https://downloads.example.org/release",
		Filename:    "installer.iso",
		Connections: 4,
	})
	if err != nil {
		t.Fatalf("AddDownload failed: %v", err)
	}

	// Wait for initial probe error/status (since TotalSize==0 on first try, it errors;
	// either way Auto Re-Capture works on paused/error/link_expired tasks).
	waitForTask(t, mgr, task.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusError || d.Status == StatusLinkExpired
	})

	awaitState, err := mgr.SetAwaitRefresh(task.ID, true, true)
	if err != nil {
		t.Fatalf("SetAwaitRefresh failed: %v", err)
	}
	if !awaitState.Active || awaitState.PageURL != "https://downloads.example.org/release" {
		t.Fatalf("unexpected awaitRefresh state: %+v", awaitState)
	}

	// Verify open_refresh_page event was emitted for the extension.
	gotOpenEvent := false
	deadline := time.After(2 * time.Second)
	for !gotOpenEvent {
		select {
		case ev := <-evCh:
			if ev.Type == "open_refresh_page" {
				gotOpenEvent = true
			}
		case <-deadline:
			t.Fatalf("did not receive open_refresh_page event")
		}
	}

	// While awaitRefresh is armed, an AddDownload without RefreshTaskID (e.g. quick-add or unmatched click)
	// must create a separate task and keep awaitRefresh armed for the intended target.
	separateTask, wasSepRefresh, err := mgr.AddDownload(AddDownloadRequest{
		URL:     srv.URL + "/item?token=fresh",
		PageURL: "https://unrelated.example.org/other",
		Headers: map[string]string{
			"Cookie": "session=unrelated_cookie",
		},
	})
	if err != nil {
		t.Fatalf("separate AddDownload while awaitRefresh armed failed: %v", err)
	}
	if wasSepRefresh {
		t.Fatalf("expected AddDownload without RefreshTaskID not to auto-route to awaitRefresh")
	}
	if separateTask.ID == task.ID {
		t.Fatalf("expected separate task ID, got awaited task ID %s", task.ID)
	}
	waitForTask(t, mgr, separateTask.ID, 10*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusCompleted
	})
	snapArmed := mgr.Snapshot()
	if !snapArmed.AwaitRefresh.Active || snapArmed.AwaitRefresh.TaskID != task.ID {
		t.Fatalf("expected awaitRefresh to stay armed on %s after separate quick-add, got %+v", task.ID, snapArmed.AwaitRefresh)
	}

	// Simulate extension matching the intended target and calling AddDownload with explicit RefreshTaskID.
	updatedTask, wasRefresh, err := mgr.AddDownload(AddDownloadRequest{
		URL:           srv.URL + "/item?token=fresh",
		PageURL:       "https://downloads.example.org/release",
		RefreshTaskID: task.ID,
		Headers: map[string]string{
			"Cookie": "session=fresh_cookie_123",
		},
	})
	if err != nil {
		t.Fatalf("explicit-refresh AddDownload failed: %v", err)
	}
	if !wasRefresh {
		t.Fatalf("expected AddDownload with RefreshTaskID to route as a refresh")
	}
	if updatedTask.ID != task.ID {
		t.Fatalf("expected refreshed task ID %s, got %s", task.ID, updatedTask.ID)
	}

	snap := mgr.Snapshot()
	if len(snap.Downloads) != 2 {
		t.Fatalf("expected 2 tasks (separate quick-add + refreshed task); got %d tasks", len(snap.Downloads))
	}
	if snap.AwaitRefresh.Active {
		t.Fatalf("expected awaitRefresh to be cleared after explicit RefreshTaskID")
	}

	done := waitForTask(t, mgr, task.ID, 10*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusCompleted
	})

	if c, _ := seenCookie.Load().(string); c != "session=fresh_cookie_123" {
		t.Fatalf("expected fresh Cookie header to be forwarded, got %q", c)
	}

	gotBytes, err := os.ReadFile(done.TargetPath)
	if err != nil {
		t.Fatalf("failed reading completed file: %v", err)
	}
	if sha256.Sum256(gotBytes) != expectedHash {
		t.Fatalf("SHA-256 mismatch after auto re-capture")
	}
}

func TestSetSpeedLimitRecalculatesETA(t *testing.T) {
	// Keep the measured rate fixed so the test covers both sides of the
	// new ceiling without relying on when the first network sample arrives.
	for _, tc := range []struct {
		measuredKBPS, wantSeconds int64
	}{
		{8, 128}, // The lower ceiling doubles the estimated time.
		{2, 256}, // A slower source already determines the estimated time.
	} {
		task := &DownloadTask{
			ID: "sample", Status: StatusDownloading, SpeedLimitKBPS: 8,
			TotalSize: 513 * 1024, Downloaded: 1024, etaSpeed: float64(tc.measuredKBPS * 1024),
		}
		task.ETA = task.computeETALocked()
		mgr := &Manager{
			tasks: map[string]*DownloadTask{task.ID: task}, order: []string{task.ID},
			statePath: filepath.Join(t.TempDir(), "state.json"),
		}
		got, err := mgr.SetSpeedLimit(task.ID, 4)
		if err != nil {
			t.Fatal(err)
		}
		if got.ETA != tc.wantSeconds {
			t.Errorf("at %d KB/s and a 4 KB/s ceiling, ETA = %d seconds, want %d", tc.measuredKBPS, got.ETA, tc.wantSeconds)
		}
	}
}

func TestPerTaskSpeedLimiter(t *testing.T) {
	data, expectedHash := makePayload(192 * 1024) // 192 KB

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRangePayload(w, r, data, "throttled.bin")
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	tmp := t.TempDir()
	mgr, err := NewManager(filepath.Join(tmp, "cfg"), filepath.Join(tmp, "dl"))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown()

	start := time.Now()
	task, _, err := mgr.AddDownload(AddDownloadRequest{
		URL:            srv.URL + "/throttled",
		Connections:    4,
		SpeedLimitKBPS: 128,
	})
	if err != nil {
		t.Fatalf("AddDownload failed: %v", err)
	}
	if task.SpeedLimitKBPS != 128 {
		t.Fatalf("expected speedLimitKbps 128, got %d", task.SpeedLimitKBPS)
	}

	done := waitForTask(t, mgr, task.ID, 10*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusCompleted
	})
	elapsed := time.Since(start)
	if elapsed < 600*time.Millisecond {
		t.Fatalf("expected throttled 192KB@128KB/s download to take >=600ms, took %v", elapsed)
	}

	gotBytes, err := os.ReadFile(done.TargetPath)
	if err != nil {
		t.Fatalf("failed reading throttled file: %v", err)
	}
	if sha256.Sum256(gotBytes) != expectedHash {
		t.Fatalf("SHA-256 mismatch on throttled file")
	}

	// Test live SetSpeedLimit unthrottling (very slow 8 KB/s -> Unlimited 0).
	data2, expectedHash2 := makePayload(512 * 1024)
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRangePayload(w, r, data2, "live-limit.bin")
	}))
	defer func() {
		srv2.CloseClientConnections()
		srv2.Close()
	}()

	task2, _, err := mgr.AddDownload(AddDownloadRequest{
		URL:            srv2.URL + "/live",
		Connections:    4,
		SpeedLimitKBPS: 8,
	})
	if err != nil {
		t.Fatalf("AddDownload task2 failed: %v", err)
	}

	waitForTask(t, mgr, task2.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusDownloading && d.Downloaded > 0 && d.ETA > 0
	})

	throttled, err := mgr.SetSpeedLimit(task2.ID, 4)
	if err != nil {
		t.Fatalf("SetSpeedLimit(4) failed: %v", err)
	}
	// A slow initial sample can already put the measured rate below 4 KB/s.
	if throttled.SpeedLimitKBPS != 4 || throttled.ETA*4096 < throttled.TotalSize-throttled.Downloaded {
		t.Fatalf("live limit %d KB/s and ETA %ds are inconsistent with %d bytes remaining", throttled.SpeedLimitKBPS, throttled.ETA, throttled.TotalSize-throttled.Downloaded)
	}

	updated, err := mgr.SetSpeedLimit(task2.ID, 0)
	if err != nil {
		t.Fatalf("SetSpeedLimit failed: %v", err)
	}
	if updated.SpeedLimitKBPS != 0 {
		t.Fatalf("expected updated speedLimitKbps 0, got %d", updated.SpeedLimitKBPS)
	}

	done2 := waitForTask(t, mgr, task2.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusCompleted
	})
	gotBytes2, err := os.ReadFile(done2.TargetPath)
	if err != nil {
		t.Fatalf("failed reading live-limit file: %v", err)
	}
	if sha256.Sum256(gotBytes2) != expectedHash2 {
		t.Fatalf("SHA-256 mismatch on live-limit file")
	}
}

func TestAutoResumeAndAutomaticLinkExpiryDetection(t *testing.T) {
	// Part A: Transient unexpected EOF + transient HTTP 503 -> automatic interval resume -> SHA-256 completion.
	data, expectedHash := makePayload(384 * 1024)
	var stage atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeHdr := r.Header.Get("Range")
		if rangeHdr == "bytes=0-0" {
			curStage := stage.Load()
			if curStage == 1 && stage.CompareAndSwap(1, 2) {
				http.Error(w, "upstream busy", http.StatusServiceUnavailable)
				return
			}
			serveRangePayload(w, r, data, "auto-resume.bin")
			return
		}

		curStage := stage.Load()
		if curStage == 0 && stage.CompareAndSwap(0, 1) {
			spec := strings.TrimPrefix(rangeHdr, "bytes=")
			parts := strings.SplitN(spec, "-", 2)
			start, _ := strconv.ParseInt(parts[0], 10, 64)
			end := int64(len(data) - 1)
			if len(parts) == 2 && parts[1] != "" {
				if parsed, err := strconv.ParseInt(parts[1], 10, 64); err == nil {
					end = parsed
				}
			}
			half := start + (end-start+1)/2
			if half <= start {
				half = start + 1
			}
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
			w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data[start:half])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			return
		}

		if stage.Load() == 1 {
			// Hold concurrent sibling segments briefly until the failing segment cancels them.
			select {
			case <-r.Context().Done():
				return
			case <-time.After(300 * time.Millisecond):
			}
		}

		serveRangePayload(w, r, data, "auto-resume.bin")
	}))
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	tmp := t.TempDir()
	mgr, err := NewManager(filepath.Join(tmp, "cfg"), filepath.Join(tmp, "dl"))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown()
	mgr.retrySchedule = []time.Duration{60 * time.Millisecond, 90 * time.Millisecond}

	subID, evCh := mgr.Subscribe()
	defer mgr.Unsubscribe(subID)

	task1, _, err := mgr.AddDownload(AddDownloadRequest{
		URL:         srv.URL + "/auto",
		Connections: 2,
	})
	if err != nil {
		t.Fatalf("AddDownload task1 failed: %v", err)
	}

	var sawRetrying atomic.Bool
	doneEv := make(chan struct{})
	expiredEvCh := make(chan *DownloadTask, 4)
	go func() {
		defer close(doneEv)
		for ev := range evCh {
			switch ev.Type {
			case "state":
				if snap, ok := ev.Data.(StateSnapshot); ok {
					for _, d := range snap.Downloads {
						if d.ID == task1.ID && d.Status == StatusRetrying && d.RetryCount >= 1 {
							sawRetrying.Store(true)
						}
					}
				}
			case "link_expired":
				if expTask, ok := ev.Data.(*DownloadTask); ok {
					select {
					case expiredEvCh <- expTask:
					default:
					}
				}
			}
		}
	}()

	done1 := waitForTask(t, mgr, task1.ID, 10*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusCompleted
	})
	if !sawRetrying.Load() {
		t.Fatalf("expected task1 to transition through StatusRetrying before completing")
	}
	if done1.RetryCount != 0 {
		t.Fatalf("expected RetryCount reset to 0 on progress/completion, got %d", done1.RetryCount)
	}
	gotBytes, err := os.ReadFile(done1.TargetPath)
	if err != nil {
		t.Fatalf("failed reading completed auto-resumed file: %v", err)
	}
	if sha256.Sum256(gotBytes) != expectedHash {
		t.Fatalf("SHA-256 mismatch on auto-resumed file")
	}

	// Part B: Transient drop -> auto-resume encounters 403 Forbidden -> immediate link_expired event + .dlmpart preserved.
	data2, _ := makePayload(512 * 1024)
	var expStage atomic.Int32
	var forbiddenHits atomic.Int32

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if expStage.Load() >= 1 && r.Header.Get("Range") == "bytes=0-0" {
			forbiddenHits.Add(1)
			http.Error(w, "signed token expired", http.StatusForbidden)
			return
		}
		if r.Header.Get("Range") == "bytes=0-0" {
			serveRangePayload(w, r, data2, "expires-midway.iso")
			return
		}
		if expStage.CompareAndSwap(0, 1) {
			spec := strings.TrimPrefix(r.Header.Get("Range"), "bytes=")
			parts := strings.SplitN(spec, "-", 2)
			start, _ := strconv.ParseInt(parts[0], 10, 64)
			end := int64(len(data2) - 1)
			if len(parts) == 2 && parts[1] != "" {
				if parsed, err := strconv.ParseInt(parts[1], 10, 64); err == nil {
					end = parsed
				}
			}
			chunkEnd := start + 8192
			if chunkEnd > end {
				chunkEnd = start + (end-start+1)/2
			}
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data2)))
			w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data2[start:chunkEnd])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
		http.Error(w, "expired", http.StatusForbidden)
	}))
	defer func() {
		srv2.CloseClientConnections()
		srv2.Close()
	}()

	task2, _, err := mgr.AddDownload(AddDownloadRequest{
		URL:         srv2.URL + "/expire-during-retry",
		PageURL:     "https://example.com/release",
		Connections: 2,
	})
	if err != nil {
		t.Fatalf("AddDownload task2 failed: %v", err)
	}

	expiredTask := waitForTask(t, mgr, task2.ID, 10*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusLinkExpired
	})
	if expiredTask.StatusCode != http.StatusForbidden {
		t.Fatalf("expected statusCode 403 on expired task, got %d", expiredTask.StatusCode)
	}
	if expiredTask.Downloaded == 0 {
		t.Fatalf("expected partial downloaded bytes > 0 before expiry")
	}
	if _, statErr := os.Stat(expiredTask.TempPath); statErr != nil {
		t.Fatalf("expected .dlmpart file %s to be preserved, got %v", expiredTask.TempPath, statErr)
	}

	var broadcasted *DownloadTask
	select {
	case broadcasted = <-expiredEvCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected link_expired event to be broadcast")
	}
	if broadcasted == nil || broadcasted.ID != task2.ID || broadcasted.Status != StatusLinkExpired {
		t.Fatalf("unexpected link_expired event payload: %+v", broadcasted)
	}

	// Ensure retries stopped immediately once 403 was detected.
	hitsAfterExpire := forbiddenHits.Load()
	time.Sleep(250 * time.Millisecond)
	if forbiddenHits.Load() != hitsAfterExpire {
		t.Fatalf("expected no further retries after link expired, got hits %d -> %d", hitsAfterExpire, forbiddenHits.Load())
	}

	// Part C: User Pause stops StatusRetrying cleanly and cancels further retries.
	var pauseReqs atomic.Int32
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pauseReqs.Add(1)
		http.Error(w, "temporary outage", http.StatusServiceUnavailable)
	}))
	defer func() {
		srv3.CloseClientConnections()
		srv3.Close()
	}()

	mgr.retrySchedule = []time.Duration{400 * time.Millisecond}
	task3, _, err := mgr.AddDownload(AddDownloadRequest{
		URL: srv3.URL + "/always-503",
	})
	if err != nil {
		t.Fatalf("AddDownload task3 failed: %v", err)
	}

	waitForTask(t, mgr, task3.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusRetrying
	})
	if err := mgr.Pause(task3.ID); err != nil {
		t.Fatalf("Pause while retrying failed: %v", err)
	}
	pausedTask := waitForTask(t, mgr, task3.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusPaused
	})
	if pausedTask.Error != "" {
		t.Fatalf("expected empty Error after user Pause during retry wait, got %q", pausedTask.Error)
	}
	reqsAtPause := pauseReqs.Load()
	time.Sleep(550 * time.Millisecond)
	if pauseReqs.Load() != reqsAtPause {
		t.Fatalf("expected zero auto-retry requests after user Pause (%d -> %d)", reqsAtPause, pauseReqs.Load())
	}

	mgr.Unsubscribe(subID)
	<-doneEv
}
