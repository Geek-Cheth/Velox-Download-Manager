package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestStrongFileVersionOnResume(t *testing.T) {
	if strongETag(`W/"v1"`) != "" || strongETag(`"one", "two"`) != "" {
		t.Fatal("weak or multiple tags must not be used for range validation")
	}
	probe := probeResult{TotalSize: 100, SupportsRange: true, ETag: strongETag(`"v2"`)}
	if err := probe.validateResume(100, 20, `"v1"`); err == nil {
		t.Fatal("same-sized replacement with a different file version was accepted")
	}
	if err := probe.validateResume(100, 20, `"v2"`); err != nil {
		t.Fatal(err)
	}
	if err := probe.validateResume(100, 0, `"v1"`); err != nil {
		t.Fatal("no progress to preserve:", err)
	}
}

func TestVersionChangeBetweenProbeAndFirstSegment(t *testing.T) {
	for _, code := range []int{http.StatusOK, http.StatusPartialContent} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") == "bytes=0-0" {
					w.Header().Set("ETag", `"v1"`)
					w.Header().Set("Content-Range", "bytes 0-0/4")
					w.WriteHeader(http.StatusPartialContent)
					w.Write([]byte("a"))
					return
				}
				if r.Header.Get("If-Range") != `"v1"` {
					t.Error("missing probe version on range request")
				}
				w.Header().Set("ETag", `"v2"`)
				if code == http.StatusPartialContent {
					w.Header().Set("Content-Range", "bytes 0-3/4")
				}
				w.WriteHeader(code)
				w.Write([]byte("bbbb"))
			}))
			defer srv.Close()
			m := newTestManager(t)
			task := &DownloadTask{URL: srv.URL, SaveDir: m.GetSettings().DownloadDir, Filename: "version.bin"}
			outcome := m.runSingleAttempt(task, context.Background())
			if outcome.kind != attemptError || !isNonRetryableAttemptError(outcome.err) || task.Downloaded != 0 || task.Clone().ETag != `"v1"` {
				t.Fatalf("expected no new bytes on version change; outcome=%+v, bytes=%d", outcome, task.Downloaded)
			}
		})
	}
}
