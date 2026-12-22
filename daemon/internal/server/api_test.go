package server

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"dlm/internal/engine"
)

func TestServerAPIAndEmbeddedUI(t *testing.T) {
	const token = "test-session-token"
	const browserOrigin = "chrome-extension://jjdlcohoegcambfgdihjfgjkhlfejokk"
	tmp := t.TempDir()
	mgr, err := engine.NewManager(filepath.Join(tmp, "cfg"), filepath.Join(tmp, "dl"))
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown()

	srv, err := NewServer(mgr, token)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	defer srv.Close()

	apiSrv := httptest.NewServer(srv.Handler())
	defer apiSrv.Close()

	// 1. Embedded Web UI serves HTML on /
	uiResp, err := http.Get(apiSrv.URL + "/")
	if err != nil {
		t.Fatalf("GET / failed: %v", err)
	}
	uiBody, _ := io.ReadAll(uiResp.Body)
	uiResp.Body.Close()
	if uiResp.StatusCode != http.StatusOK || !strings.Contains(string(uiBody), "Velox Download Manager") {
		t.Fatalf("expected Web UI HTML, got status=%d", uiResp.StatusCode)
	}

	// 2. Authentication and origin policies apply to REST and WebSocket.
	for _, tc := range []struct {
		name, method, path, host, origin, authorization string
		status                                          int
	}{
		{"unauthenticated health", "GET", "/api/health", "", "", "", 401},
		{"unauthenticated probe", "GET", "/api/health?probe=1", "", "", "", 401},
		{"unauthenticated mutation", "POST", "/api/downloads", "", "", "", 401},
		{"unauthenticated socket", "GET", "/api/ws", "", apiSrv.URL, "", 401},
		{"bad socket origin", "GET", "/api/ws", "", "https://example.org", token, 403},
		{"opaque socket origin", "GET", "/api/ws", "", "null", token, 403},
		{"foreign socket port", "GET", "/api/ws", "", apiSrv.URL + "0", token, 403},
		{"foreign preflight", "OPTIONS", "/api/downloads", "", "https://example.org", "", 403},
		{"extension preflight", "OPTIONS", "/api/downloads", "", "chrome-extension://jjdlcohoegcambfgdihjfgjkhlfejokk", "", 204},
		{"extension still needs auth", "GET", "/api/downloads", "", "chrome-extension://jjdlcohoegcambfgdihjfgjkhlfejokk", "", 401},
		{"same-origin dashboard", "GET", "/api/downloads", "", apiSrv.URL, token, 200},
		{"untrusted host", "GET", "/api/settings", "example.org", "", token, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(tc.method, apiSrv.URL+tc.path, nil)
			if tc.host != "" {
				req.Host = tc.host
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.authorization != "" {
				req.Header.Set("Authorization", "Bearer "+tc.authorization)
			}
			if tc.method == http.MethodOptions {
				req.Header.Set("Access-Control-Request-Method", "PUT")
				req.Header.Set("Access-Control-Request-Private-Network", "true")
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("expected %d, got %d", tc.status, resp.StatusCode)
			}
			wantOrigin := ""
			if strings.HasPrefix(tc.origin, "chrome-extension://") {
				wantOrigin = tc.origin
			}
			if got := resp.Header.Get("Access-Control-Allow-Origin"); got != wantOrigin {
				t.Fatalf("expected CORS allow-origin %q, got %q", wantOrigin, got)
			}
			wantPrivate := ""
			if tc.method == http.MethodOptions && wantOrigin != "" {
				wantPrivate = "true"
			}
			if got := resp.Header.Get("Access-Control-Allow-Private-Network"); got != wantPrivate {
				t.Fatalf("expected CORS allow-private-network %q, got %q", wantPrivate, got)
			}
		})
	}
	preflight, _ := http.NewRequest(http.MethodOptions, apiSrv.URL+"/api/downloads", nil)
	preflight.Header.Set("Origin", browserOrigin)
	preflight.Header.Set("Access-Control-Request-Method", "PUT")
	ordinary, err := http.DefaultClient.Do(preflight)
	if err != nil {
		t.Fatal(err)
	}
	ordinary.Body.Close()
	if ordinary.StatusCode != http.StatusNoContent || ordinary.Header.Get("Access-Control-Allow-Private-Network") != "" {
		t.Fatal("ordinary extension preflight should omit the private-network header")
	}
	doAPI := func(method, path string, body []byte) (*http.Response, error) {
		req, err := http.NewRequest(method, apiSrv.URL+path, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		return http.DefaultClient.Do(req)
	}

	// 3. Health check
	healthResp, err := doAPI(http.MethodGet, "/api/health", nil)
	if err != nil {
		t.Fatalf("GET /api/health failed: %v", err)
	}
	var health map[string]interface{}
	_ = json.NewDecoder(healthResp.Body).Decode(&health)
	healthResp.Body.Close()
	if healthResp.StatusCode != http.StatusOK || health["ok"] != true {
		t.Fatalf("unexpected health response: %+v", health)
	}

	// 4. End-to-end download + await-refresh + refresh-url via HTTP API
	payload := bytes.Repeat([]byte("VELOX-TEST-DATA-"), 16384) // 256 KB
	expected := sha256.Sum256(payload)

	fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("v") == "1" {
			http.Error(w, "expired", http.StatusForbidden)
			return
		}
		if r.URL.Query().Get("v") == "login" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<html>Sign in</html>")
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Disposition", `attachment; filename="api-test.bin"`)
		rangeHdr := r.Header.Get("Range")
		if rangeHdr == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		spec := strings.TrimPrefix(rangeHdr, "bytes=")
		parts := strings.SplitN(spec, "-", 2)
		start, _ := strconv.Atoi(parts[0])
		end, _ := strconv.Atoi(parts[1])
		chunk := payload[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(chunk)
	}))
	defer fileSrv.Close()

	addBody, _ := json.Marshal(map[string]interface{}{
		"url":         fileSrv.URL + "/dl?v=1",
		"filename":    "api-test.bin",
		"pageUrl":     "https://example.org/get",
		"connections": 4,
	})
	addResp, err := doAPI(http.MethodPost, "/api/downloads", addBody)
	if err != nil {
		t.Fatalf("POST /api/downloads failed: %v", err)
	}
	var addOut struct {
		Task engine.DownloadTask `json:"task"`
	}
	_ = json.NewDecoder(addResp.Body).Decode(&addOut)
	addResp.Body.Close()

	// Wait briefly for probe error on v=1
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		snap := mgr.Snapshot()
		if len(snap.Downloads) > 0 && (snap.Downloads[0].Status == engine.StatusError || snap.Downloads[0].Status == engine.StatusLinkExpired) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Neither the dashboard nor the extension's popup can open a recovery tab.
	dashboard := openTestSocket(t, apiSrv.URL, apiSrv.URL, token)
	popup := openTestSocket(t, apiSrv.URL, browserOrigin, token)
	awaitBody, _ := json.Marshal(map[string]interface{}{
		"active":   true,
		"openPage": true,
		"pageUrl":  "https://example.org/get-updated",
	})
	awaitResp, err := doAPI(http.MethodPost, "/api/downloads/"+addOut.Task.ID+"/await-refresh", awaitBody)
	if err != nil {
		t.Fatalf("POST await-refresh failed: %v", err)
	}
	var awaitOut struct {
		State engine.AwaitRefreshState `json:"awaitRefresh"`
	}
	if err := json.NewDecoder(awaitResp.Body).Decode(&awaitOut); err != nil {
		t.Fatal(err)
	}
	awaitResp.Body.Close()
	if awaitResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from await-refresh, got %d", awaitResp.StatusCode)
	}
	if !awaitOut.State.Active || awaitOut.State.ExpectedURL != fileSrv.URL || awaitOut.State.OriginalFilename != "api-test.bin" {
		t.Fatalf("invalid capture metadata: %+v", awaitOut.State)
	}
	readOpen := func(r *bufio.Reader) {
		t.Helper()
		for {
			_, payload, err := readWSFrame(r)
			if err != nil {
				t.Fatalf("missing open_refresh_page: %v", err)
			}
			var event struct {
				Type string
				Data engine.AwaitRefreshState
			}
			if err := json.Unmarshal(payload, &event); err != nil {
				t.Fatal(err)
			}
			if event.Type == "open_refresh_page" {
				if event.Data != awaitOut.State {
					t.Fatalf("unexpected page-open event: %+v", event.Data)
				}
				return
			}
		}
	}
	readOpen(dashboard)
	readOpen(popup)
	// The worker must still get the request after the popup has received it.
	readOpen(openTestSocket(t, apiSrv.URL+"?client=background", browserOrigin, token))

	for _, tc := range []struct {
		method, path, reason string
		body                 map[string]any
	}{
		{"POST", "/api/downloads/" + addOut.Task.ID + "/await-refresh", "source page",
			map[string]any{"active": true, "openPage": true, "pageUrl": "file:///tmp/wrong"}},
		{"PUT", "/api/downloads/" + addOut.Task.ID + "/refresh-url", "403",
			map[string]any{"url": fileSrv.URL + "/dl?v=1"}},
		{"POST", "/api/downloads", "HTML",
			map[string]any{"url": fileSrv.URL + "/dl?v=login", "refreshTaskId": addOut.Task.ID}},
	} {
		body, _ := json.Marshal(tc.body)
		resp, err := doAPI(tc.method, tc.path, body)
		if err != nil {
			t.Fatal(err)
		}
		var rejected struct{ Error string }
		err = json.NewDecoder(resp.Body).Decode(&rejected)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusBadRequest || !strings.Contains(rejected.Error, tc.reason) {
			t.Fatalf("%s %s: expected rejection containing %q, got %d %q (decode error %v)", tc.method, tc.path, tc.reason, resp.StatusCode, rejected.Error, err)
		}
		state := mgr.Snapshot()
		if !state.AwaitRefresh.StartedAt.Equal(awaitOut.State.StartedAt) || !state.AwaitRefresh.Active ||
			state.Downloads[0].URL != addOut.Task.URL || state.Downloads[0].PageURL != awaitOut.State.PageURL {
			t.Fatal("rejected request changed the active capture or download")
		}
	}

	// Refresh URL via PUT /api/downloads/{id}/refresh-url
	refBody, _ := json.Marshal(map[string]interface{}{
		"url": fileSrv.URL + "/dl?v=2",
	})
	refResp, err := doAPI(http.MethodPut, "/api/downloads/"+addOut.Task.ID+"/refresh-url", refBody)
	if err != nil {
		t.Fatalf("PUT refresh-url failed: %v", err)
	}
	refResp.Body.Close()
	if refResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from refresh-url, got %d", refResp.StatusCode)
	}

	// Set speed limit via PUT /api/downloads/{id}/speed-limit
	spdBody, _ := json.Marshal(map[string]interface{}{
		"speedLimitKbps": 1024,
	})
	spdResp, err := doAPI(http.MethodPut, "/api/downloads/"+addOut.Task.ID+"/speed-limit", spdBody)
	if err != nil {
		t.Fatalf("PUT speed-limit failed: %v", err)
	}
	var spdOut struct {
		OK   bool                `json:"ok"`
		Task engine.DownloadTask `json:"task"`
	}
	_ = json.NewDecoder(spdResp.Body).Decode(&spdOut)
	spdResp.Body.Close()
	if spdResp.StatusCode != http.StatusOK || !spdOut.OK || spdOut.Task.SpeedLimitKBPS != 1024 {
		t.Fatalf("unexpected speed-limit response: status=%d ok=%v", spdResp.StatusCode, spdOut.OK)
	}

	// Wait for completion
	var finalTask *engine.DownloadTask
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap := mgr.Snapshot()
		if len(snap.Downloads) > 0 && snap.Downloads[0].Status == engine.StatusCompleted {
			finalTask = snap.Downloads[0]
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if finalTask == nil {
		t.Fatalf("download did not complete via API")
	}

	gotBytes, err := os.ReadFile(finalTask.TargetPath)
	if err != nil {
		t.Fatalf("failed to read downloaded file: %v", err)
	}
	if sha256.Sum256(gotBytes) != expected {
		t.Fatalf("SHA-256 mismatch via API download")
	}

}

// openTestSocket verifies the authenticated upgrade and consumes the initial snapshot.
func openTestSocket(t *testing.T, baseURL, origin, token string) *bufio.Reader {
	t.Helper()
	u, _ := url.Parse(baseURL)
	conn, err := net.DialTimeout("tcp", u.Host, 2*time.Second)
	if err != nil {
		t.Fatalf("WS TCP dial failed: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}

	u.Path = "/api/ws"
	wsReq := "GET " + u.RequestURI() + " HTTP/1.1\r\n" +
		"Host: " + u.Host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Origin: " + origin + "\r\n" +
		"Sec-WebSocket-Protocol: velox, auth." + token + "\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := conn.Write([]byte(wsReq)); err != nil {
		t.Fatalf("WS write failed: %v", err)
	}

	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101 Switching Protocols") {
		t.Fatalf("expected 101 Switching Protocols, got %q (err=%v)", statusLine, err)
	}
	negotiated := false
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("reading WS headers failed: %v", err)
		}
		if line == "\r\n" {
			break
		}
		negotiated = negotiated || line == "Sec-WebSocket-Protocol: velox\r\n"
		if strings.Contains(line, token) {
			t.Fatal("upgrade echoed the token")
		}
	}
	if !negotiated {
		t.Fatal("upgrade did not negotiate the velox protocol")
	}

	op, framePayload, err := readWSFrame(br)
	if err != nil {
		t.Fatalf("failed reading initial WS frame: %v", err)
	}
	if op != 0x1 || !strings.Contains(string(framePayload), `"type":"state"`) {
		t.Fatalf("expected initial state text frame, got op=%d payload=%s", op, string(framePayload))
	}
	return br
}

func TestPartialSettingsPreserveBrowserPreferences(t *testing.T) {
	dir := t.TempDir()
	mgr, err := engine.NewManager(filepath.Join(dir, "config"), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown()
	s := &Server{manager: mgr}
	if mgr.GetSettings().InterceptEnabled {
		t.Fatal("a fresh install must wait for opt-in")
	}
	for _, body := range []string{`{"interceptEnabled":true,"minInterceptSizeKb":75}`, `{"maxConcurrent":5}`, `{"interceptEnabled":false,"minInterceptSizeKb":0}`} {
		w := httptest.NewRecorder()
		s.handleUpdateSettings(w, httptest.NewRequest("PUT", "/api/settings", strings.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatal(w.Body.String())
		}
		got := mgr.GetSettings()
		switch body {
		case `{"maxConcurrent":5}`:
			if !got.InterceptEnabled || got.MinInterceptSizeKB != 75 {
				t.Fatalf("partial update lost preferences: %+v", got)
			}
		case `{"interceptEnabled":false,"minInterceptSizeKb":0}`:
			if got.InterceptEnabled || got.MinInterceptSizeKB != 0 || got.MaxConcurrent != 5 {
				t.Fatalf("explicit zero values not honored: %+v", got)
			}
		}
	}
}

func TestHealthProbeDoesNotNeedManagerSnapshot(t *testing.T) {
	w := httptest.NewRecorder()
	(&Server{}).handleHealth(w, httptest.NewRequest("GET", "/api/health?probe=1", nil))
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["ok"] != true || body["name"] != "Velox Download Manager" {
		t.Fatalf("bad probe response: %s", w.Body)
	}
}

type countedState int

func (s *countedState) MarshalJSON() ([]byte, error) {
	(*s)++
	return []byte(`{}`), nil
}

func TestWSCoalescesBeforeEncoding(t *testing.T) {
	var calls countedState
	state := engine.Event{Type: "state", Data: &calls}
	hub := &WSHub{manager: &engine.Manager{}}
	hub.dispatch(state)
	if calls != 0 {
		t.Fatal("encoded a snapshot without any clients")
	}
	client := &wsClient{send: make(chan *wsMessage, 3)}
	hub.clients = map[*wsClient]struct{}{client: {}}
	events := make(chan engine.Event, 5)
	for _, ev := range []engine.Event{state, state, {Type: "await_refresh", Data: engine.AwaitRefreshState{}}, state, state} {
		events <- ev
	}
	close(events)
	hub.run(0, events)
	if calls != 2 || len(client.send) != 3 || !(<-client.send).state || (<-client.send).state || !(<-client.send).state {
		t.Fatalf("expected two snapshot encodes separated by a control frame, got %d encodes", calls)
	}
}

func TestWSPageOpenSurvivesProgressBacklog(t *testing.T) {
	conn, peer := net.Pipe()
	defer peer.Close()
	client := &wsClient{conn: conn, send: make(chan *wsMessage, 3)}
	defer client.closeConn()
	burst := func(prefix string) {
		for i := 0; i < 100; i++ {
			client.enqueue(wsMessage{state: true, payload: []byte(prefix + strconv.Itoa(i))})
		}
	}
	burst("before")
	client.enqueue(wsMessage{payload: []byte("open_refresh_page")})
	burst("after")
	for _, want := range []string{"before99", "open_refresh_page", "after99"} {
		select {
		case msg, ok := <-client.send:
			if !ok || string(msg.payload) != want {
				t.Fatalf("missing or out-of-order WebSocket frame, want %q", want)
			}
		default:
			t.Fatalf("missing WebSocket frame %q", want)
		}
	}
}

func TestRecoveryAPI(t *testing.T) {
	// Hold probes open so a valid action cannot race a completed download.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer origin.Close()
	dir := t.TempDir()
	m, err := engine.NewManager(filepath.Join(dir, "cfg"), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown()
	const token = "test-token"
	s, err := NewServer(m, token)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	call := func(method, path, body string, status int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, "http://127.0.0.1:6888"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s %s: status=%d body=%s", method, path, body, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	for _, tc := range []struct {
		body string
		want bool
	}{
		{"", true},
		{`{"autoReduceConnections":false}`, false},
		{`{"defaultConnections":8}`, false},
		{`{"autoReduceConnections":true}`, true},
		{`{"interceptEnabled":false}`, true},
	} {
		check := func(b []byte) {
			t.Helper()
			var response struct {
				Auto *bool `json:"autoReduceConnections"`
			}
			if err := json.Unmarshal(b, &response); err != nil || response.Auto == nil || *response.Auto != tc.want {
				t.Fatalf("settings after %s: %s", tc.body, b)
			}
		}
		if tc.body != "" {
			check(call("PUT", "/api/settings", tc.body, 200))
		}
		check(call("GET", "/api/settings", "", 200))
	}
	task, _, err := m.AddDownload(engine.AddDownloadRequest{URL: origin.URL, Connections: 8})
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/downloads/" + task.ID
	if err := m.Pause(task.ID); err != nil {
		t.Fatal(err)
	}
	before := call("GET", "/api/downloads", "", 200)
	for _, n := range []int{0, 17} {
		for _, action := range []string{"retry", "resume"} {
			call("POST", base+"/action", fmt.Sprintf(`{"action":%q,"connections":%d}`, action, n), 400)
		}
		call("PUT", base+"/connections", fmt.Sprintf(`{"connections":%d}`, n), 400)
	}
	call("PUT", base+"/connections", `{}`, 400)
	call("PUT", "/api/downloads/missing/connections", `{"connections":2}`, 404)
	if after := call("GET", "/api/downloads", "", 200); !bytes.Equal(before, after) {
		t.Fatalf("invalid request mutated task: %s", after)
	}
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"PUT", "/connections", `{"connections":16}`, 16},
		{"POST", "/action", `{"action":"retry","connections":2}`, 2},
		{"POST", "/action", `{"action":"resume","connections":1}`, 1},
	} {
		b := call(tc.method, base+tc.path, tc.body, 200)
		got := m.Snapshot().Downloads[0]
		if got.Connections != tc.want || got.EffectiveConnections != tc.want {
			t.Fatalf("%s: %+v", tc.body, got)
		}
		if tc.method == "PUT" {
			var response struct {
				Task *engine.DownloadTask `json:"task"`
			}
			if err := json.Unmarshal(b, &response); err != nil || response.Task == nil || response.Task.EffectiveConnections != tc.want || got.Status != engine.StatusPaused {
				t.Fatalf("invalid connections response: %s", b)
			}
		} else if got.Status != engine.StatusProbing {
			t.Fatalf("action did not restart task: %+v", got)
		}
		if err := m.Pause(task.ID); err != nil {
			t.Fatal(err)
		}
	}
}
