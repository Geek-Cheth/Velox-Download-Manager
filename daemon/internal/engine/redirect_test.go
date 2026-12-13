package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDownloadRedirectChain(t *testing.T) {
	headers := map[string]string{
		"Cookie": "session=private", "Cookie2": "id=private",
		"Authorization": "Bearer private", "Proxy-Authorization": "Basic private",
		"X-Api-Key": "private", "X-Amz-Security-Token": "private",
		"X-Custom-Secret": "private", "Referer": "https://source.example/?token=private",
	}
	var probes, segments atomic.Int32
	checkDestination := func(r *http.Request) {
		for k := range headers {
			if r.Header.Get(k) != "" {
				t.Errorf("%s received %s", r.URL.Path, k)
			}
		}
		switch r.Header.Get("Range") {
		case "bytes=0-0":
			probes.Add(1)
		case "bytes=0-3":
			segments.Add(1)
			if r.Header.Get("If-Range") != `"file-v1"` {
				t.Error("lost segment validator")
			}
		default:
			t.Errorf("unexpected Range %q", r.Header.Get("Range"))
		}
	}

	// Two local servers share a hostname but have different ports. Return
	// to the original origin to catch headers restored from the first request.
	var origin, other *httptest.Server
	origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			for k, v := range headers {
				if r.Header.Get(k) != v {
					t.Errorf("initial request missing %s", k)
				}
			}
			http.Redirect(w, r, other.URL+"/hop", http.StatusFound)
			return
		}
		checkDestination(r)
		w.Header().Set("ETag", `"file-v1"`)
		serveRangePayload(w, r, []byte("data"), "file.bin")
	}))
	t.Cleanup(origin.Close)
	other = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkDestination(r)
		if r.URL.Path == "/hop" {
			http.Redirect(w, r, "/next", http.StatusTemporaryRedirect)
			return
		}
		http.Redirect(w, r, origin.URL+"/file", http.StatusFound)
	}))
	t.Cleanup(other.Close)

	m := newTestManager(t)
	task, _, err := m.AddDownload(AddDownloadRequest{URL: origin.URL + "/start?token=private", Headers: headers})
	if err != nil {
		t.Fatal(err)
	}
	waitForTask(t, m, task.ID, 3*time.Second, func(d *DownloadTask) bool { return d.Status == StatusCompleted })
	if probes.Load() != 3 || segments.Load() != 3 {
		t.Fatalf("got %d probe hops and %d segment hops", probes.Load(), segments.Load())
	}
}

func TestDownloadRedirectScope(t *testing.T) {
	request := func(raw string) *http.Request {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Cookie", "private")
		req.Header.Set("Authorization", "private")
		req.Header.Set("Referer", "https://source.example/")
		return req
	}
	start := request("https://files.example/a%2Fb?token=first")
	for _, tc := range []struct {
		target                 string
		sameOrigin, keepCookie bool
	}{
		{"https://FILES.example:443/a%2Fb?token=next", true, true},
		{"https://files.example/a/b", true, false},
		{"https://cdn.files.example/a%2Fb", false, false},
		{"http://files.example/a%2Fb", false, false},
		{"https://user:pass@files.example:8443/a%2Fb", false, false},
	} {
		req := request(tc.target)
		if err := sharedHTTPClient.CheckRedirect(req, []*http.Request{start}); err != nil {
			t.Fatal(err)
		}
		if (req.Header.Get("Cookie") != "") != tc.keepCookie ||
			(req.Header.Get("Authorization") != "") != tc.sameOrigin ||
			(req.Header.Get("Referer") != "") != tc.sameOrigin || req.URL.User != nil {
			t.Errorf("unexpected redirect credentials for %s", tc.target)
		}
	}
	back := request(start.URL.String())
	if err := sharedHTTPClient.CheckRedirect(back, []*http.Request{start, request("https://files.example/elsewhere")}); err != nil {
		t.Fatal(err)
	}
	if back.Header.Get("Cookie") != "" {
		t.Error("restored cookie after changing paths")
	}
}

func TestDownloadRedirectLimitAndImplicitReferer(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Referer") != "" {
			t.Error("generated a Referer from a signed URL")
		}
		http.Redirect(w, r, "/loop?token=private", http.StatusFound)
	}))
	defer srv.Close()
	_, err := probeURL(context.Background(), srv.URL+"/loop?token=private", nil, "", false, 0)
	if err == nil || err.Error() != "stopped after 10 redirects" || requests.Load() != 10 {
		t.Fatalf("after %d requests got %v", requests.Load(), err)
	}
}

func TestDownloadURLErrorsStayPrivate(t *testing.T) {
	_, err := probeURL(context.Background(), "https://privateUser:privatePass@host/%zz?token=private", nil, "", false, 0)
	if !isNonRetryableAttemptError(err) || strings.Contains(err.Error(), "private") {
		t.Fatalf("expected a sanitized non-retryable URL error, got %v", err)
	}
	for _, phase := range []string{"probe", "fallback", "segment"} {
		t.Run(phase, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") == "bytes=0-0" {
					switch phase {
					case "segment":
						serveRangePayload(w, r, []byte("data"), "file.bin")
						return
					case "fallback":
						w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
						return
					}
				}
				// The nested parse error also embeds the raw Location.
				w.Header().Set("Location", "http://privateUser:privatePass@host/%zz?token=privateTarget")
				w.WriteHeader(http.StatusFound)
			}))
			t.Cleanup(srv.Close)
			m := newTestManager(t)
			raw := strings.Replace(srv.URL, "://", "://privateUser:privatePass@", 1) + "/file?token=privateSource"
			task, _, err := m.AddDownload(AddDownloadRequest{URL: raw})
			if err != nil {
				t.Fatal(err)
			}
			retrying := waitForTask(t, m, task.ID, 3*time.Second, func(d *DownloadTask) bool { return d.Status == StatusRetrying })
			if err := m.persistState(); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(m.statePath)
			if err != nil {
				t.Fatal(err)
			}
			var saved persistedState
			if err := json.Unmarshal(data, &saved); err != nil {
				t.Fatal(err)
			}
			for _, d := range []*DownloadTask{retrying, saved.Downloads[0]} {
				messages := []string{d.Error, d.LastError}
				if phase == "segment" {
					messages = append(messages, d.Segments[0].Error)
				}
				for _, msg := range messages {
					if msg == "" || strings.Contains(msg, "private") || strings.Contains(msg, "token=") {
						t.Errorf("missing or unsafe error %q", msg)
					}
				}
			}
		})
	}
}
