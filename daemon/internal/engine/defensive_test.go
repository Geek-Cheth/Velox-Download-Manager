package engine

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Windows reports only a read-only attribute through FileMode. Its access
// controls come from the profile directory ACL, not Unix mode bits.
func checkPrivateMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != want {
		t.Fatalf("expected %s mode %04o, got %04o", path, want, fi.Mode().Perm())
	}
}

func TestContentRangeKnownZeroVsUnknown(t *testing.T) {
	cases := []struct {
		header    string
		wantTotal int64
		wantUnsat bool
		wantValid bool
	}{
		{"bytes 0-0/12345", 12345, false, true},
		{"bytes 0-0/*", -1, false, true},
		{"bytes */0", 0, true, true},
		{"bytes */4096", 4096, true, true},
		{"bytes */*", -1, true, true},
		{"bytes 0-0/0", -1, false, false},
		{"bytes 5-2/10", -1, false, false},
		{"items 0-0/10", -1, false, false},
		{"", -1, false, false},
	}

	for _, tc := range cases {
		cr, valid := parseContentRange(tc.header)
		unsat := valid && cr.start < 0
		if cr.total != tc.wantTotal || unsat != tc.wantUnsat || valid != tc.wantValid {
			t.Fatalf("parseContentRange(%q) = (%d, %v, %v), want (%d, %v, %v)",
				tc.header, cr.total, unsat, valid, tc.wantTotal, tc.wantUnsat, tc.wantValid)
		}
	}

	// Case A: 206 Partial Content with Content-Range: bytes 0-0/* (unknown total)
	// must NOT short-circuit to a 0-byte completed file.
	payload, expectedHash := makePayload(64 * 1024)
	srvUnknown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="stream-unknown.bin"`)
		if r.Header.Get("Range") == "bytes=0-0" {
			w.Header().Set("Content-Range", "bytes 0-0/*")
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[:1])
			return
		}
		w.Header().Set("Content-Range", "bytes 0-65535/*")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload)
	}))
	defer srvUnknown.Close()

	// Case B: 416 with Content-Range: bytes */0 and chunked 200 fallback (ContentLength == -1) -> known 0 bytes.
	srvZeroChunked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", "bytes */0")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Disposition", `attachment; filename="empty-chunked.txt"`)
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	}))
	defer srvZeroChunked.Close()

	// Case C: 416 with Content-Range: bytes */0 on both ranged and unranged requests -> known 0 bytes.
	srvZero416 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes */0")
		w.Header().Set("Content-Disposition", `attachment; filename="empty-416.txt"`)
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
	}))
	defer srvZero416.Close()

	tmp := t.TempDir()
	mgr, err := NewManager(filepath.Join(tmp, "cfg"), filepath.Join(tmp, "dl"))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown()

	tUnknown, _, err := mgr.AddDownload(AddDownloadRequest{URL: srvUnknown.URL + "/stream"})
	if err != nil {
		t.Fatalf("AddDownload unknown failed: %v", err)
	}
	doneUnknown := waitForTask(t, mgr, tUnknown.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusCompleted
	})
	if doneUnknown.TotalSize != int64(len(payload)) {
		t.Fatalf("expected final TotalSize %d for unknown-range stream, got %d", len(payload), doneUnknown.TotalSize)
	}
	gotBytes, err := os.ReadFile(doneUnknown.TargetPath)
	if err != nil {
		t.Fatalf("read unknown target failed: %v", err)
	}
	if sha256.Sum256(gotBytes) != expectedHash {
		t.Fatalf("SHA-256 mismatch on bytes 0-0/* stream")
	}

	for _, tc := range []struct {
		url      string
		filename string
	}{
		{srvZeroChunked.URL + "/empty1", "empty-chunked.txt"},
		{srvZero416.URL + "/empty2", "empty-416.txt"},
	} {
		tz, _, err := mgr.AddDownload(AddDownloadRequest{URL: tc.url})
		if err != nil {
			t.Fatalf("AddDownload zero failed: %v", err)
		}
		doneZero := waitForTask(t, mgr, tz.ID, 5*time.Second, func(d *DownloadTask) bool {
			return d.Status == StatusCompleted
		})
		if doneZero.TotalSize != 0 {
			t.Fatalf("expected TotalSize 0, got %d", doneZero.TotalSize)
		}
		fi, err := os.Stat(doneZero.TargetPath)
		if err != nil || fi.Size() != 0 {
			t.Fatalf("expected 0-byte file at %s, stat=%v err=%v", doneZero.TargetPath, fi, err)
		}
	}

	// Case D: Resume mismatch check must reject known-zero */0 when existing task is >0 bytes,
	// while still allowing unknown bytes 0-0/* on refresh.
	partData, partHash := makePayload(256 * 1024)
	var mode atomic.Int32 // 0=partial drop, 1=zero, 2=unknown-total full
	srvMismatch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			rangeHdr := r.Header.Get("Range")
			if rangeHdr == "bytes=0-0" {
				serveRangePayload(w, r, partData, "mismatch.bin")
				return
			}
			spec := strings.TrimPrefix(rangeHdr, "bytes=")
			parts := strings.SplitN(spec, "-", 2)
			start, _ := strconv.Atoi(parts[0])
			end, _ := strconv.Atoi(parts[1])
			partialEnd := start + 4096
			if partialEnd > end+1 {
				partialEnd = end + 1
			}
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(partData)))
			w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(partData[start:partialEnd])
		case 1:
			w.Header().Set("Content-Range", "bytes */0")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		case 2:
			var start, end int
			_, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end)
			if err == nil && start == end {
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/*", start, end))
				w.Header().Set("Content-Length", "1")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(partData[start : start+1])
				return
			}
			serveRangePayload(w, r, partData, "mismatch.bin")
		}
	}))
	defer srvMismatch.Close()

	mgr.retrySchedule = []time.Duration{50 * time.Millisecond}
	tm, _, err := mgr.AddDownload(AddDownloadRequest{
		URL:         srvMismatch.URL + "/file",
		Connections: 2,
	})
	if err != nil {
		t.Fatalf("AddDownload mismatch test failed: %v", err)
	}
	waitForTask(t, mgr, tm.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Downloaded > 0
	})
	if err := mgr.Pause(tm.ID); err != nil {
		t.Fatalf("Pause failed: %v", err)
	}

	mode.Store(1) // known zero
	if err := mgr.Resume(tm.ID); err != nil {
		t.Fatalf("Resume failed: %v", err)
	}
	errTask := waitForTask(t, mgr, tm.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusError
	})
	if !strings.Contains(errTask.Error, "different file size") {
		t.Fatalf("expected different file size error when refreshing >0 task to */0, got %q", errTask.Error)
	}

	mode.Store(2) // unknown total (bytes 0-0/*) should resume cleanly
	if _, err := mgr.RefreshURL(tm.ID, RefreshURLRequest{URL: srvMismatch.URL + "/file?v=2"}); err != nil {
		t.Fatalf("RefreshURL failed: %v", err)
	}
	doneMismatch := waitForTask(t, mgr, tm.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusCompleted
	})
	gotMismatch, err := os.ReadFile(doneMismatch.TargetPath)
	if err != nil {
		t.Fatalf("read target failed: %v", err)
	}
	if sha256.Sum256(gotMismatch) != partHash {
		t.Fatalf("SHA-256 mismatch after resuming with bytes 0-0/*")
	}
}

func TestCredentialHeadersNotPersistedOrLeakedAndLegacyMigration(t *testing.T) {
	payload, expectedHash := makePayload(128 * 1024)

	var seenMu sync.Mutex
	seenByPath := make(map[string]http.Header)
	gateFirst := make(chan struct{})
	var firstStarted atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMu.Lock()
		seenByPath[r.URL.Path] = r.Header.Clone()
		seenMu.Unlock()

		if r.URL.Path == "/first" && r.Header.Get("Range") != "bytes=0-0" {
			if firstStarted.CompareAndSwap(false, true) {
				<-gateFirst
			}
		}
		if r.URL.Path == "/expired" {
			http.Error(w, "expired", http.StatusForbidden)
			return
		}
		serveRangePayload(w, r, payload, strings.TrimPrefix(r.URL.Path, "/")+".bin")
	}))
	defer srv.Close()

	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	dlDir := filepath.Join(tmp, "dl")

	// 1. Legacy migration: pre-create 0755 dir and 0644 state.json containing credential headers.
	if err := os.MkdirAll(cfgDir, 0755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}
	_ = os.Chmod(cfgDir, 0755)

	legacyJSON := `{
  "settings": {
    "downloadDir": "` + filepath.ToSlash(dlDir) + `",
    "defaultConnections": 4,
    "maxConcurrent": 1,
    "interceptEnabled": true,
    "minInterceptSizeKb": 0
  },
  "downloads": [
    {
      "id": "legacy-1",
      "url": "` + srv.URL + `/legacy",
      "filename": "legacy.bin",
      "saveDir": "` + filepath.ToSlash(dlDir) + `",
      "status": "paused",
      "headers": {
        "Cookie": "legacy_secret=xyz",
        "Authorization": "Bearer legacy_tok",
        "Proxy-Authorization": "Basic bGVnYWN5",
        "Referer": "https://origin.example/page"
      },
      "category": "other",
      "segments": []
    }
  ]
}`
	statePath := filepath.Join(cfgDir, "state.json")
	if err := os.WriteFile(statePath, []byte(legacyJSON), 0644); err != nil {
		t.Fatalf("write legacy state failed: %v", err)
	}
	_ = os.Chmod(statePath, 0644)

	mgr, err := NewManager(cfgDir, dlDir)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	// Verify directory and state.json permissions were tightened to private modes.
	checkPrivateMode(t, cfgDir, 0700)
	checkPrivateMode(t, statePath, 0600)

	// Verify legacy credentials were scrubbed from state.json on disk and from Snapshot.
	migratedDisk, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read migrated state.json failed: %v", err)
	}
	for _, forbidden := range []string{"legacy_secret", "legacy_tok", "bGVnYWN5", `"Cookie"`, `"Authorization"`, `"Proxy-Authorization"`} {
		if strings.Contains(string(migratedDisk), forbidden) {
			t.Fatalf("legacy state.json still contains credential %q:\n%s", forbidden, string(migratedDisk))
		}
	}
	if !strings.Contains(string(migratedDisk), "https://origin.example/page") {
		t.Fatalf("expected non-credential Referer to be preserved after migration")
	}
	snap := mgr.Snapshot()
	if len(snap.Downloads) != 1 || snap.Downloads[0].Headers["Referer"] != "https://origin.example/page" {
		t.Fatalf("unexpected migrated snapshot headers: %+v", snap.Downloads)
	}
	if _, ok := snap.Downloads[0].Headers["Cookie"]; ok {
		t.Fatalf("expected Cookie to be absent from migrated snapshot")
	}

	subID, evCh := mgr.Subscribe()
	defer mgr.Unsubscribe(subID)

	// Collect broadcast events to verify no subscriber event leaks credential headers.
	var leakMu sync.Mutex
	var leakedPayload string
	evDone := make(chan struct{})
	go func() {
		defer close(evDone)
		for ev := range evCh {
			raw, _ := json.Marshal(ev)
			s := string(raw)
			if strings.Contains(s, "top_secret_cookie") ||
				strings.Contains(s, "secret_bearer") ||
				strings.Contains(s, "proxy_secret") ||
				strings.Contains(s, "token_xyz") {
				leakMu.Lock()
				leakedPayload = s
				leakMu.Unlock()
			}
		}
	}()

	// 2. Add task 1 (occupies MaxConcurrent=1 slot) and task 2 (queued behind task 1) with credential headers.
	t1, _, err := mgr.AddDownload(AddDownloadRequest{
		URL:         srv.URL + "/first",
		Connections: 2,
		Headers: map[string]string{
			"cookie":              "session=top_secret_cookie",
			"Authorization":       "Bearer secret_bearer",
			"Proxy-Authorization": "Basic proxy_secret",
			"X-Auth-Token":        "token_xyz",
			"Referer":             "https://app.example/dl1",
			"User-Agent":          "CustomUA/1.0",
		},
	})
	if err != nil {
		t.Fatalf("AddDownload t1 failed: %v", err)
	}
	if _, has := t1.Headers["Cookie"]; has {
		t.Fatalf("AddDownload returned leaked Cookie header: %+v", t1.Headers)
	}
	if t1.Headers["Referer"] != "https://app.example/dl1" {
		t.Fatalf("expected non-credential Referer on returned task, got %+v", t1.Headers)
	}

	// Wait until t1 starts downloading (holding the single slot).
	waitForTask(t, mgr, t1.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusDownloading
	})

	t2, _, err := mgr.AddDownload(AddDownloadRequest{
		URL:         srv.URL + "/queued",
		Connections: 2,
		Headers: map[string]string{
			"Cookie":        "session=top_secret_cookie",
			"Authorization": "Bearer secret_bearer",
			"Referer":       "https://app.example/dl2",
		},
	})
	if err != nil {
		t.Fatalf("AddDownload t2 failed: %v", err)
	}

	// Verify state.json on disk never persists credential headers even while tasks are active/queued.
	diskNow, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state.json failed: %v", err)
	}
	for _, secret := range []string{"top_secret_cookie", "secret_bearer", "proxy_secret", "token_xyz"} {
		if strings.Contains(string(diskNow), secret) {
			t.Fatalf("state.json leaked secret %q:\n%s", secret, string(diskNow))
		}
	}

	// Release t1 so both t1 and queued t2 complete.
	close(gateFirst)
	done1 := waitForTask(t, mgr, t1.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusCompleted
	})
	done2 := waitForTask(t, mgr, t2.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusCompleted
	})

	// Verify HTTP server actually received the in-memory credential headers for both active and queued tasks.
	seenMu.Lock()
	h1 := seenByPath["/first"]
	h2 := seenByPath["/queued"]
	seenMu.Unlock()
	if h1.Get("Cookie") != "session=top_secret_cookie" ||
		h1.Get("Authorization") != "Bearer secret_bearer" ||
		h1.Get("Proxy-Authorization") != "Basic proxy_secret" ||
		h1.Get("X-Auth-Token") != "token_xyz" ||
		h1.Get("User-Agent") != "CustomUA/1.0" {
		t.Fatalf("missing expected headers on active request: %+v", h1)
	}
	if h2.Get("Cookie") != "session=top_secret_cookie" || h2.Get("Authorization") != "Bearer secret_bearer" {
		t.Fatalf("queued task lost in-memory credential headers before starting: %+v", h2)
	}

	for _, p := range []string{done1.TargetPath, done2.TargetPath} {
		b, err := os.ReadFile(p)
		if err != nil || sha256.Sum256(b) != expectedHash {
			t.Fatalf("SHA-256 mismatch on %s (err=%v)", p, err)
		}
	}

	// Also verify link_expired event does not leak credential headers.
	t3, _, err := mgr.AddDownload(AddDownloadRequest{
		URL: srv.URL + "/expired",
		Headers: map[string]string{
			"Cookie":        "session=top_secret_cookie",
			"Authorization": "Bearer secret_bearer",
		},
	})
	if err != nil {
		t.Fatalf("AddDownload t3 failed: %v", err)
	}
	waitForTask(t, mgr, t3.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusLinkExpired
	})

	mgr.Unsubscribe(subID)
	<-evDone
	leakMu.Lock()
	if leakedPayload != "" {
		t.Fatalf("subscriber event leaked credential header: %s", leakedPayload)
	}
	leakMu.Unlock()
	mgr.Shutdown()

	// 3. Corrupt legacy state.json (0644) -> .corrupt backup must also have 0600 permissions.
	corruptDir := filepath.Join(tmp, "corrupt-cfg")
	if err := os.MkdirAll(corruptDir, 0755); err != nil {
		t.Fatalf("mkdir corruptDir failed: %v", err)
	}
	corruptPath := filepath.Join(corruptDir, "state.json")
	if err := os.WriteFile(corruptPath, []byte("{broken json"), 0644); err != nil {
		t.Fatalf("write corrupt state failed: %v", err)
	}
	_ = os.Chmod(corruptPath, 0644)
	mgrCorrupt, err := NewManager(corruptDir, dlDir)
	if err != nil {
		t.Fatalf("NewManager on corrupt state failed: %v", err)
	}
	mgrCorrupt.Shutdown()
	backups, err := filepath.Glob(corruptPath + ".corrupt.*")
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected one timestamped corrupt backup, got %v (err=%v)", backups, err)
	}
	checkPrivateMode(t, backups[0], 0600)
}

func TestCrossOriginRefreshClearsCredentials(t *testing.T) {
	payload, expectedHash := makePayload(128 * 1024)

	var seenB atomic.Value
	var seenC atomic.Value
	var cStage atomic.Int32

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "expired on A", http.StatusForbidden)
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenB.Store(r.Header.Clone())
		http.Error(w, "expired on B", http.StatusForbidden)
	}))
	defer srvB.Close()

	srvC := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenC.Store(r.Header.Clone())
		if cStage.Load() == 0 && r.Header.Get("Range") != "bytes=0-0" {
			http.Error(w, "expired on C v1", http.StatusForbidden)
			return
		}
		serveRangePayload(w, r, payload, "cross-origin.bin")
	}))
	defer srvC.Close()

	tmp := t.TempDir()
	mgr, err := NewManager(filepath.Join(tmp, "cfg"), filepath.Join(tmp, "dl"))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown()

	task, _, err := mgr.AddDownload(AddDownloadRequest{
		URL: srvA.URL + "/file",
		Headers: map[string]string{
			"Cookie":              "a_cookie=secretA",
			"Authorization":       "Bearer tokenA",
			"Proxy-Authorization": "Basic proxyA",
			"Referer":             "https://site-a.example/page",
		},
	})
	if err != nil {
		t.Fatalf("AddDownload failed: %v", err)
	}
	waitForTask(t, mgr, task.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusLinkExpired
	})

	// Cross-origin refresh A -> B with no new headers: old Cookie/Authorization must be cleared.
	if _, err := mgr.RefreshURL(task.ID, RefreshURLRequest{
		URL: srvB.URL + "/file",
	}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected rejection of B's expired link, got %v", err)
	}
	if got := mgr.Snapshot().Downloads[0]; got.URL != task.URL || got.Status != StatusLinkExpired {
		t.Fatalf("failed cross-origin refresh changed the original task: %+v", got)
	}
	hdrB, _ := seenB.Load().(http.Header)
	if hdrB.Get("Cookie") != "" || hdrB.Get("Authorization") != "" || hdrB.Get("Proxy-Authorization") != "" {
		t.Fatalf("cross-origin refresh A->B leaked old credentials: %+v", hdrB)
	}
	if hdrB.Get("Referer") != "https://site-a.example/page" {
		t.Fatalf("expected non-credential Referer to remain unless overridden, got %q", hdrB.Get("Referer"))
	}

	// C accepts the probe with the new cookie, then expires on the segment request.
	if _, err := mgr.RefreshURL(task.ID, RefreshURLRequest{
		URL: srvC.URL + "/file?v=1",
		Headers: map[string]string{
			"Cookie": "c_cookie=freshC",
		},
	}); err != nil {
		t.Fatalf("RefreshURL A->C failed: %v", err)
	}
	waitForTask(t, mgr, task.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusLinkExpired
	})
	hdrC1, _ := seenC.Load().(http.Header)
	if hdrC1.Get("Cookie") != "c_cookie=freshC" {
		t.Fatalf("expected new Cookie on C, got %q", hdrC1.Get("Cookie"))
	}
	if hdrC1.Get("Authorization") != "" {
		t.Fatalf("expected no Authorization on C, got %q", hdrC1.Get("Authorization"))
	}

	// Same-origin refresh C v1 -> C v2 without headers: must preserve C's Cookie and complete.
	cStage.Store(1)
	if _, err := mgr.RefreshURL(task.ID, RefreshURLRequest{
		URL: srvC.URL + "/file?v=2",
	}); err != nil {
		t.Fatalf("RefreshURL C->C failed: %v", err)
	}
	done := waitForTask(t, mgr, task.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusCompleted
	})
	hdrC2, _ := seenC.Load().(http.Header)
	if hdrC2.Get("Cookie") != "c_cookie=freshC" {
		t.Fatalf("same-origin refresh should preserve Cookie, got %q", hdrC2.Get("Cookie"))
	}
	gotBytes, err := os.ReadFile(done.TargetPath)
	if err != nil || sha256.Sum256(gotBytes) != expectedHash {
		t.Fatalf("SHA-256 mismatch after cross/same-origin refresh (err=%v)", err)
	}
}

func TestSerializedAtomicStateWritesAndLifecycleRaces(t *testing.T) {
	// 1. Concurrent saveState / AddDownload / Delete stress test: no stale resurrection, no leftover tmp files, valid JSON.
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "cfg")
	dlDir := filepath.Join(tmp, "dl")

	// Server holds requests briefly so tasks stay queued/probing while mutated/deleted.
	srvHold := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(150 * time.Millisecond):
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srvHold.Close()

	mgr, err := NewManager(cfgDir, dlDir)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}

	var wg sync.WaitGroup
	const workers = 6
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for i := 0; i < 8; i++ {
				task, _, err := mgr.AddDownload(AddDownloadRequest{
					URL: srvHold.URL + "/item-" + strconv.Itoa(idx) + "-" + strconv.Itoa(i),
				})
				if err != nil {
					continue
				}
				mgr.saveState()
				_ = mgr.Pause(task.ID)
				_ = mgr.Resume(task.ID)
				_ = mgr.Delete(task.ID, true)
			}
		}(w)
	}
	wg.Wait()
	mgr.Shutdown()

	entries, err := os.ReadDir(cfgDir)
	if err != nil {
		t.Fatalf("ReadDir failed: %v", err)
	}
	for _, ent := range entries {
		if strings.Contains(ent.Name(), ".tmp") {
			t.Fatalf("found leftover temp state file %q", ent.Name())
		}
	}

	raw, err := os.ReadFile(filepath.Join(cfgDir, "state.json"))
	if err != nil {
		t.Fatalf("read state.json failed: %v", err)
	}
	var ps persistedState
	if err := json.Unmarshal(raw, &ps); err != nil {
		t.Fatalf("state.json is invalid JSON after concurrent saves: %v\n%s", err, string(raw))
	}
	if len(ps.Downloads) != 0 {
		t.Fatalf("expected 0 downloads after all deleted (no stale generation overwrite), got %d", len(ps.Downloads))
	}

	// 2. Retry/resume where probe #1 supports range (>64KB, multi-segment) and probe #2 at Downloaded==0 drops range support.
	payload, expectedHash := makePayload(256 * 1024)
	var attempt atomic.Int32
	var sawSeg503 atomic.Bool
	srvFallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-0" {
			if sawSeg503.Load() {
				attempt.Store(1)
			}
			if attempt.Load() == 0 {
				serveRangePayload(w, r, payload, "fallback.bin")
				return
			}
		}
		if attempt.Load() == 0 {
			// Fail all segment GETs of attempt #1 immediately before sending any bytes.
			sawSeg503.Store(true)
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
			return
		}
		// Second attempt: server no longer supports Range (returns 200 OK without Accept-Ranges).
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", `attachment; filename="fallback.bin"`)
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srvFallback.Close()

	mgr2, err := NewManager(filepath.Join(tmp, "cfg2"), dlDir)
	if err != nil {
		t.Fatalf("NewManager2 failed: %v", err)
	}
	defer mgr2.Shutdown()
	mgr2.retrySchedule = []time.Duration{40 * time.Millisecond}

	tFallback, _, err := mgr2.AddDownload(AddDownloadRequest{
		URL:         srvFallback.URL + "/fallback",
		Connections: 4,
	})
	if err != nil {
		t.Fatalf("AddDownload fallback failed: %v", err)
	}

	doneFallback := waitForTask(t, mgr2, tFallback.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusCompleted
	})
	if len(doneFallback.Segments) != 1 {
		t.Fatalf("expected non-range fallback to rebuild to 1 segment, got %d", len(doneFallback.Segments))
	}
	gotFallback, err := os.ReadFile(doneFallback.TargetPath)
	if err != nil || sha256.Sum256(gotFallback) != expectedHash {
		t.Fatalf("SHA-256 mismatch on range->non-range retry fallback (err=%v)", err)
	}

	// 3. Unknown-size (-1) stream with SupportsRange=true that fails partway and retries must truncate stale .dlmpart bytes.
	var unkStage atomic.Int32
	srvTrunc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-0" {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Range", "bytes 0-0/*")
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[:1])
			return
		}
		if unkStage.CompareAndSwap(0, 1) {
			// Write larger chunk than final stream? No, write 16KB then close without Content-Range/EOF?
			// Actually write 16KB with Content-Length: 32768 so Go client sees unexpected EOF!
			w.Header().Set("Content-Length", "32768")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload[:16384])
			return
		}
		// On retry, serve a shorter valid stream (4096 bytes) so stale bytes past 4096 would show up if not truncated.
		w.Header().Set("Content-Length", "4096")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload[:4096])
	}))
	defer srvTrunc.Close()

	tTrunc, _, err := mgr2.AddDownload(AddDownloadRequest{
		URL:         srvTrunc.URL + "/trunc",
		Connections: 2,
	})
	if err != nil {
		t.Fatalf("AddDownload trunc failed: %v", err)
	}
	doneTrunc := waitForTask(t, mgr2, tTrunc.ID, 5*time.Second, func(d *DownloadTask) bool {
		return d.Status == StatusCompleted
	})
	gotTrunc, err := os.ReadFile(doneTrunc.TargetPath)
	if err != nil {
		t.Fatalf("read trunc target failed: %v", err)
	}
	if len(gotTrunc) != 4096 || sha256.Sum256(gotTrunc) != sha256.Sum256(payload[:4096]) {
		t.Fatalf("expected truncated 4096-byte file without stale bytes, got len=%d", len(gotTrunc))
	}
}
