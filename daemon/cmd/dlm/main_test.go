package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"dlm/internal/nativehost"
)

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func waitHealthy(t *testing.T, url, cfgDir string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		tokenBytes, err := os.ReadFile(filepath.Join(cfgDir, "api.token"))
		if err == nil {
			token := strings.TrimSpace(string(tokenBytes))
			if ok, _ := nativehost.CheckDaemonHealth(url, token, 200*time.Millisecond); ok {
				return token
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("daemon at %s did not become healthy within %s", url, timeout)
	return ""
}

func buildTestBinary(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "dlm-test.exe")
	cmd := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}
	return binPath
}

func TestPreventTwoDaemonsSharingConfigOnDifferentPorts(t *testing.T) {
	binPath := buildTestBinary(t)
	cfgDir := filepath.Join(t.TempDir(), "cfg")
	dlDir := filepath.Join(t.TempDir(), "dl")
	port1 := freeTCPPort(t)
	port2 := freeTCPPort(t)
	for port2 == port1 {
		port2 = freeTCPPort(t)
	}

	cmd1 := exec.Command(binPath, "--host", "127.0.0.1", "--port", strconv.Itoa(port1), "--config", cfgDir, "--dir", dlDir)
	var out1 bytes.Buffer
	cmd1.Stdout = &out1
	cmd1.Stderr = &out1
	if err := cmd1.Start(); err != nil {
		t.Fatalf("start daemon 1: %v", err)
	}
	t.Cleanup(func() {
		if cmd1.Process != nil {
			_ = cmd1.Process.Kill()
			_ = cmd1.Wait()
		}
	})

	url1 := fmt.Sprintf("http://127.0.0.1:%d", port1)
	token := waitHealthy(t, url1, cfgDir, 5*time.Second)
	if got := nativehost.ReadDaemonURL(cfgDir); got != url1 {
		t.Fatalf("ReadDaemonURL = %q, want %q", got, url1)
	}

	// Launching a second daemon on a different port with the same config dir must fail promptly.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	cmd2 := exec.CommandContext(ctx2, binPath, "--host", "127.0.0.1", "--port", strconv.Itoa(port2), "--config", cfgDir, "--dir", dlDir)
	out2, err2 := cmd2.CombinedOutput()
	if err2 == nil {
		t.Fatalf("expected second daemon on port %d to fail, output:\n%s", port2, out2)
	}
	if !strings.Contains(string(out2), url1) {
		t.Fatalf("expected second daemon error to mention active URL %s, got:\n%s", url1, out2)
	}

	// Second port must remain unbound, and first daemon must still be healthy.
	if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port2), 200*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatalf("port %d unexpectedly accepted a connection", port2)
	}
	if ok, detail := nativehost.CheckDaemonHealth(url1, token, 500*time.Millisecond); !ok {
		t.Fatalf("daemon 1 unhealthy after rejected second start: %s\nlogs:\n%s", detail, out1.String())
	}
}

func TestExistingInstanceOpenAndNativeHostStartupPreserved(t *testing.T) {
	cfgDir := filepath.Join(t.TempDir(), "cfg")
	dlDir := filepath.Join(t.TempDir(), "dl")
	port1 := freeTCPPort(t)
	port2 := freeTCPPort(t)
	for port2 == port1 {
		port2 = freeTCPPort(t)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	errCh := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		errCh <- runDaemon(ctx, daemonOptions{
			host:             "127.0.0.1",
			port:             port1,
			defaultDownload:  dlDir,
			configDir:        cfgDir,
			explicitEndpoint: true,
		}, nil)
	}()
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})

	url1 := fmt.Sprintf("http://127.0.0.1:%d", port1)
	token := waitHealthy(t, url1, cfgDir, 5*time.Second)

	// Existing-instance open on the same port must succeed and launch the authenticated dashboard URL.
	var openedURL string
	err := runDaemon(context.Background(), daemonOptions{
		host:             "127.0.0.1",
		port:             port1,
		defaultDownload:  dlDir,
		configDir:        cfgDir,
		openUI:           true,
		explicitEndpoint: true,
	}, func(u string) {
		openedURL = u
	})
	if err != nil {
		t.Fatalf("existing-instance open failed: %v", err)
	}
	wantDashboard := url1 + "/#token=" + token
	if openedURL != wantDashboard {
		t.Fatalf("openedURL = %q, want %q", openedURL, wantDashboard)
	}

	// Existing-instance open without explicit endpoint flags must also find and open active instance.
	openedURL = ""
	err = runDaemon(context.Background(), daemonOptions{
		host:             "127.0.0.1",
		port:             port2,
		defaultDownload:  dlDir,
		configDir:        cfgDir,
		openUI:           true,
		explicitEndpoint: false,
	}, func(u string) {
		openedURL = u
	})
	if err != nil {
		t.Fatalf("existing-instance open without explicit port failed: %v", err)
	}
	if openedURL != wantDashboard {
		t.Fatalf("openedURL = %q, want %q", openedURL, wantDashboard)
	}

	// Native host ensure_daemon on a different port with the same config dir must fail instead of starting a second daemon.
	binPath := buildTestBinary(t)
	reqBody, _ := json.Marshal(nativehost.Request{Action: "ensure_daemon", Host: "127.0.0.1", Port: port2})
	var in bytes.Buffer
	var lenBuf [4]byte
	binary.NativeEndian.PutUint32(lenBuf[:], uint32(len(reqBody)))
	in.Write(lenBuf[:])
	in.Write(reqBody)
	var out bytes.Buffer
	if err := nativehost.Serve(&in, &out, nativehost.Config{ConfigDir: cfgDir, BinaryPath: binPath}); err != nil {
		t.Fatalf("nativehost.Serve: %v", err)
	}
	rawResp, err := nativehost.ReadMessage(&out)
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	var resp nativehost.Response
	if err := json.Unmarshal(rawResp, &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.OK {
		t.Fatalf("expected native host ensure_daemon on different port to fail, got %+v", resp)
	}

	cancel()
	wg.Wait()
	if err := <-errCh; err != nil {
		t.Fatalf("runDaemon returned error on shutdown: %v", err)
	}
}

func TestDefaultDirs(t *testing.T) {
	cfgDir, dlDir := defaultDirs()
	if cfgDir == "" {
		t.Fatal("defaultDirs returned empty configDir")
	}
	if dlDir == "" {
		t.Fatal("defaultDirs returned empty downloadDir")
	}
	if filepath.Base(cfgDir) != "velox-dm" {
		t.Fatalf("expected configDir base %q, got %q", "velox-dm", filepath.Base(cfgDir))
	}
}

func TestNormalizePath(t *testing.T) {
	if got := normalizePath(""); got != "" {
		t.Fatalf("normalizePath(\"\") = %q, want empty string", got)
	}

	tmp := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd failed: %v", err)
	}
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("Chdir(%q) failed: %v", tmp, err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWD)
	})

	got := normalizePath(filepath.Join("sub", "..", "cfg"))
	want := filepath.Join(tmp, "cfg")
	if !filepath.IsAbs(got) {
		t.Fatalf("normalizePath returned non-absolute path: %q", got)
	}
	if got != want {
		t.Fatalf("normalizePath = %q, want %q", got, want)
	}
}

func TestSetupLogFile(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "nested", "logs", "daemon.log")

	cleanup1, err := setupLogFile(logPath)
	if err != nil {
		t.Fatalf("setupLogFile first call failed: %v", err)
	}
	log.Print("first-entry")
	cleanup1()

	cleanup2, err := setupLogFile(logPath)
	if err != nil {
		t.Fatalf("setupLogFile append call failed: %v", err)
	}
	log.Print("second-entry")
	cleanup2()

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile(%q) failed: %v", logPath, err)
	}
	text := string(data)
	if !strings.Contains(text, "first-entry") || !strings.Contains(text, "second-entry") {
		t.Fatalf("log file missing expected entries, got: %q", text)
	}
}
