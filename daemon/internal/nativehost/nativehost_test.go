package nativehost

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestReadWriteMessage(t *testing.T) {
	var buf bytes.Buffer
	payload := map[string]any{"action": "ping", "host": "127.0.0.1", "port": 6888}
	if err := WriteMessage(&buf, payload); err != nil {
		t.Fatalf("WriteMessage: %v", err)
	}
	raw, err := ReadMessage(&buf)
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got["action"] != "ping" {
		t.Fatalf("unexpected payload: %v", got)
	}
}

func TestReadMessageEOF(t *testing.T) {
	_, err := ReadMessage(bytes.NewReader(nil))
	if err != io.EOF {
		t.Fatalf("expected io.EOF, got %v", err)
	}
}

func TestReadMessageUnexpectedEOF(t *testing.T) {
	_, err := ReadMessage(bytes.NewReader([]byte{0x05, 0x00}))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected io.ErrUnexpectedEOF on truncated header, got %v", err)
	}
}

func TestReadMessageRejectsZeroAndTooLarge(t *testing.T) {
	var zero [4]byte
	binary.NativeEndian.PutUint32(zero[:], 0)
	if _, err := ReadMessage(bytes.NewReader(zero[:])); err == nil {
		t.Fatal("expected error for zero length")
	}

	var huge [4]byte
	binary.NativeEndian.PutUint32(huge[:], MaxMessageBytes+1)
	if _, err := ReadMessage(bytes.NewReader(huge[:])); err == nil {
		t.Fatal("expected error for oversized length")
	}
}

func TestIsNativeHostInvocation(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"dlm"}, false},
		{[]string{"dlm", "--host", "127.0.0.1"}, false},
		{[]string{"dlm", "--native-host"}, true},
		{[]string{"dlm", "-native-host"}, true},
		{[]string{"dlm", Origin}, true},
		{[]string{"dlm", "chrome-search://local-ntp/local-ntp.html"}, true},
		{[]string{"dlm", "--config", "/tmp", Origin}, true},
	}
	for _, tc := range cases {
		if got := IsNativeHostInvocation(tc.args); got != tc.want {
			t.Fatalf("IsNativeHostInvocation(%v)=%v want %v", tc.args, got, tc.want)
		}
	}
}

func TestExtractConfigFlag(t *testing.T) {
	def := "/default/cfg"
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"dlm"}, def},
		{[]string{"dlm", "--config", "/a/b"}, "/a/b"},
		{[]string{"dlm", "--config=/c/d"}, "/c/d"},
		{[]string{"dlm", "-config", "/e/f"}, "/e/f"},
		{[]string{"dlm", "-config=/g/h"}, "/g/h"},
		{[]string{"dlm", Origin, "--parent-window=123", "--config", "/x"}, "/x"},
		{[]string{"dlm", "--parent-window=123", Origin}, def},
	}
	for _, tc := range cases {
		if got := ExtractConfigFlag(tc.args, def); got != tc.want {
			t.Fatalf("ExtractConfigFlag(%v)=%q want %q", tc.args, got, tc.want)
		}
	}
}

func TestValidateLoopbackTarget(t *testing.T) {
	h, p, url, err := ValidateLoopbackTarget("", 0)
	if err != nil || h != "127.0.0.1" || p != 6888 || url != "http://127.0.0.1:6888" {
		t.Fatalf("defaults: %s %d %s %v", h, p, url, err)
	}
	h, p, url, err = ValidateLoopbackTarget("localhost", 9000)
	if err != nil || h != "127.0.0.1" || url != "http://127.0.0.1:9000" {
		t.Fatalf("localhost: %s %d %s %v", h, p, url, err)
	}
	h, p, url, err = ValidateLoopbackTarget("[::1]", 8080)
	if err != nil || h != "::1" || url != "http://[::1]:8080" {
		t.Fatalf("::1: %s %d %s %v", h, p, url, err)
	}
	if _, _, _, err := ValidateLoopbackTarget("8.8.8.8", 80); err == nil {
		t.Fatal("expected rejection of non-loopback")
	}
	if _, _, _, err := ValidateLoopbackTarget("127.0.0.1", 0); err != nil {
		// port 0 should default to 6888
		t.Fatalf("port 0 should default: %v", err)
	}
	if _, _, _, err := ValidateLoopbackTarget("127.0.0.1", 70000); err == nil {
		t.Fatal("expected port range error")
	}
}

func TestParseExtensionIDs(t *testing.T) {
	ids := ParseExtensionIDs([]string{"  " + DefaultExtensionID + "  ", "aaaaaaaabbbbbbbbccccccccdddddddd,eeeeeeeeffffffffgggggggghhhhhhhh", "BAD", "not-32-chars"})
	if ids[0] != DefaultExtensionID {
		t.Fatalf("first must be default: %v", ids)
	}
	if len(ids) != 3 {
		t.Fatalf("expected 3 unique valid ids, got %v", ids)
	}
	if ids[1] != "aaaaaaaabbbbbbbbccccccccdddddddd" || ids[2] != "eeeeeeeeffffffffgggggggghhhhhhhh" {
		t.Fatalf("unexpected ids: %v", ids)
	}
}

func TestNativeConfigBinary(t *testing.T) {
	for _, args := range [][]string{
		{"dlm", "--native-host", "--binary", "my daemon", "--config", "cfg"},
		{"dlm", "-native-host", "-binary=my daemon", "-config=cfg"},
	} {
		if got := NativeConfig(args, "default"); got != (Config{ConfigDir: "cfg", BinaryPath: "my daemon"}) {
			t.Fatalf("unexpected native config: %+v", got)
		}
	}
}

func TestReadLogTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.log")
	if err := os.WriteFile(path, []byte("abcdef"), 0600); err != nil {
		t.Fatal(err)
	}
	for size, want := range map[int]string{0: "", 3: "def", 10: "abcdef"} {
		if got := readLogTail(path, size); got != want {
			t.Fatalf("tail(%d) = %q, want %q", size, got, want)
		}
	}
}

func TestInstallStatusUninstall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("HomeDir only isolates Unix manifests, not the Windows registry")
	}
	home := t.TempDir()
	braveOriginParent := filepath.Join(home, ".config", "BraveSoftware", "Brave-Origin")
	if err := os.MkdirAll(braveOriginParent, 0755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, "fake-dlm")
	for _, path := range []string{home, bin} {
		if res := Install(InstallOptions{HomeDir: home, BinaryPath: path}); res.OK {
			t.Fatalf("registered invalid executable %q", path)
		}
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	opts := InstallOptions{
		BinaryPath:        bin,
		HomeDir:           home,
		ExtraExtensionIDs: []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
	}
	res := Install(opts)
	if !res.OK {
		t.Fatalf("Install failed: %+v", res)
	}
	chromeManifest := filepath.Join(home, ".config", "google-chrome", "NativeMessagingHosts", HostName+".json")
	if _, err := os.Stat(chromeManifest); err != nil {
		t.Fatalf("chrome manifest missing: %v", err)
	}
	braveManifest := filepath.Join(home, ".config", "BraveSoftware", "Brave-Browser", "NativeMessagingHosts", HostName+".json")
	if _, err := os.Stat(braveManifest); err != nil {
		t.Fatalf("brave manifest missing: %v", err)
	}
	braveOriginManifest := filepath.Join(braveOriginParent, "NativeMessagingHosts", HostName+".json")
	if _, err := os.Stat(braveOriginManifest); err != nil {
		t.Fatalf("brave-origin manifest missing: %v", err)
	}
	chromiumManifest := filepath.Join(home, ".config", "chromium", "NativeMessagingHosts", HostName+".json")
	if _, err := os.Stat(chromiumManifest); err != nil {
		t.Fatalf("chromium manifest missing: %v", err)
	}

	data, err := os.ReadFile(chromeManifest)
	if err != nil {
		t.Fatal(err)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	if m.Name != HostName || m.Type != "stdio" || m.Path != bin {
		t.Fatalf("bad manifest: %+v", m)
	}
	if len(m.AllowedOrigins) < 2 {
		t.Fatalf("expected default + extra origins: %v", m.AllowedOrigins)
	}

	st := Status(opts)
	if !st.OK {
		t.Fatalf("Status failed: %+v", st)
	}
	foundChrome := false
	foundBraveOrigin := false
	for _, b := range st.Browsers {
		if b.Browser == "google-chrome" && b.Installed {
			foundChrome = true
		}
		if b.Browser == "brave-origin" && b.Installed {
			foundBraveOrigin = true
		}
	}
	if !foundChrome || !foundBraveOrigin {
		t.Fatalf("expected chrome & brave-origin installed: %+v", st.Browsers)
	}

	unregistered := opts
	unregistered.ExtraExtensionIDs = []string{"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
	if installed, problem := manifestStatus(chromeManifest, unregistered); installed || problem == "" {
		t.Fatalf("missing extension was reported as registered: %v %q", installed, problem)
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	for _, b := range Status(opts).Browsers {
		if b.Installed || b.Error == "" {
			t.Fatalf("missing desktop app not detected: %+v", b)
		}
	}

	un := Uninstall(opts)
	if !un.OK {
		t.Fatalf("Uninstall failed: %+v", un)
	}
	if _, err := os.Stat(chromeManifest); !os.IsNotExist(err) {
		t.Fatalf("chrome manifest should be removed, err=%v", err)
	}
	if _, err := os.Stat(braveOriginManifest); !os.IsNotExist(err) {
		t.Fatalf("brave-origin manifest should be removed, err=%v", err)
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func framedRequest(t *testing.T, action string, host string, port int) []byte {
	t.Helper()
	body, err := json.Marshal(Request{Action: action, Host: host, Port: port})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	var lenBuf [4]byte
	binary.NativeEndian.PutUint32(lenBuf[:], uint32(len(body)))
	buf.Write(lenBuf[:])
	buf.Write(body)
	return buf.Bytes()
}

func readResponse(t *testing.T, r io.Reader) Response {
	t.Helper()
	raw, err := ReadMessage(r)
	if err != nil {
		t.Fatalf("ReadMessage response: %v", err)
	}
	var resp Response
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	return resp
}

func TestServeEnsureDaemonE2E(t *testing.T) {
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "dlm-test.exe")
	build := exec.Command("go", "build", "-o", binPath, "./cmd/dlm")
	build.Dir = filepath.Join("..", "..") // daemon/
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build dlm: %v\n%s", err, out)
	}

	port := freePort(t)
	cfgDir := filepath.Join(tmp, "cfg")
	if err := os.MkdirAll(cfgDir, 0755); err != nil {
		t.Fatal(err)
	}

	// --- started ---
	var stdin1 bytes.Buffer
	stdin1.Write(framedRequest(t, "ensure_daemon", "127.0.0.1", port))
	var stdout1 bytes.Buffer
	err := Serve(&stdin1, &stdout1, Config{ConfigDir: cfgDir, BinaryPath: binPath})
	if err != nil {
		t.Fatalf("Serve ensure_daemon: %v", err)
	}
	resp1 := readResponse(t, &stdout1)
	if !resp1.OK || resp1.Status != "started" || resp1.PID == 0 || len(resp1.Token) != 64 {
		t.Fatalf("expected started, got %+v", resp1)
	}
	pid := resp1.PID
	url := resp1.URL
	t.Cleanup(func() {
		proc, err := os.FindProcess(pid)
		if err == nil {
			_ = proc.Kill()
			_, _ = proc.Wait()
		}
	})

	// Daemon must survive native host exit / stdin close.
	time.Sleep(200 * time.Millisecond)
	if healthy, detail := CheckDaemonHealth(url, resp1.Token, time.Second); !healthy {
		t.Fatalf("daemon not healthy after host exit: %s", detail)
	}

	// --- already_running ---
	var stdin2 bytes.Buffer
	stdin2.Write(framedRequest(t, "ensure_daemon", "127.0.0.1", port))
	var stdout2 bytes.Buffer
	if err := Serve(&stdin2, &stdout2, Config{ConfigDir: cfgDir, BinaryPath: binPath}); err != nil {
		t.Fatalf("Serve already_running: %v", err)
	}
	resp2 := readResponse(t, &stdout2)
	if !resp2.OK || resp2.Status != "already_running" || resp2.Token != resp1.Token {
		t.Fatalf("expected already_running, got %+v", resp2)
	}

	// --- status / ping ---
	var stdin3 bytes.Buffer
	stdin3.Write(framedRequest(t, "status", "127.0.0.1", port))
	stdin3.Write(framedRequest(t, "ping", "127.0.0.1", port))
	var stdout3 bytes.Buffer
	if err := Serve(&stdin3, &stdout3, Config{ConfigDir: cfgDir, BinaryPath: binPath}); err != nil {
		t.Fatalf("Serve status/ping: %v", err)
	}
	st := readResponse(t, &stdout3)
	if !st.OK || st.Running == nil || !*st.Running || st.Token != resp1.Token {
		t.Fatalf("status expected running=true: %+v", st)
	}
	pg := readResponse(t, &stdout3)
	if !pg.OK || pg.Running == nil || !*pg.Running {
		t.Fatalf("ping expected running=true: %+v", pg)
	}

	// --- concurrent ensure_daemon ---
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	resps := make(chan Response, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var in bytes.Buffer
			in.Write(framedRequest(t, "ensure_daemon", "127.0.0.1", port))
			var out bytes.Buffer
			if err := Serve(&in, &out, Config{ConfigDir: cfgDir, BinaryPath: binPath}); err != nil {
				errs <- err
				return
			}
			resps <- readResponse(t, &out)
		}()
	}
	wg.Wait()
	close(errs)
	close(resps)
	for err := range errs {
		t.Fatalf("concurrent Serve: %v", err)
	}
	for r := range resps {
		if !r.OK || (r.Status != "already_running" && r.Status != "started") {
			t.Fatalf("concurrent response: %+v", r)
		}
	}

	// cleanup kill
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatalf("FindProcess: %v", err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	_, _ = proc.Wait()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if healthy, _ := CheckDaemonHealth(url, resp1.Token, 200*time.Millisecond); !healthy {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("daemon still healthy after kill on port %d", port)
}

func TestBuildManifest(t *testing.T) {
	m := BuildManifest("/usr/bin/dlm", ParseExtensionIDs(nil))
	if m.Name != HostName || m.Type != "stdio" {
		t.Fatalf("bad manifest: %+v", m)
	}
	if len(m.AllowedOrigins) != 1 || !strings.HasPrefix(m.AllowedOrigins[0], "chrome-extension://") {
		t.Fatalf("origins: %v", m.AllowedOrigins)
	}
}

func TestFileLockHelperProcess(t *testing.T) {
	lockPath := os.Getenv("VELOX_TEST_LOCK_PATH")
	if lockPath == "" {
		return
	}
	lock, err := TryAcquireFileLock(lockPath)
	if err != nil {
		if errors.Is(err, ErrFileLocked) {
			os.Exit(42)
		}
		t.Fatalf("TryAcquireFileLock failed: %v", err)
	}
	defer lock.Unlock()
	if os.Getenv("VELOX_TEST_HOLD_UNTIL_EOF") == "1" {
		_, _ = io.WriteString(os.Stdout, "locked\n")
		_, _ = io.ReadAll(os.Stdin)
	}
	os.Exit(0)
}

func TestTryAcquireFileLockAndDaemonURL(t *testing.T) {
	dir := t.TempDir()
	lockPath := DaemonLockPath(dir)

	lock1, err := TryAcquireFileLock(lockPath)
	if err != nil {
		t.Fatalf("initial TryAcquireFileLock: %v", err)
	}

	// Second non-blocking acquisition from a distinct descriptor must fail with ErrFileLocked.
	if _, err := TryAcquireFileLock(lockPath); !errors.Is(err, ErrFileLocked) {
		lock1.Unlock()
		t.Fatalf("expected ErrFileLocked in same process, got %v", err)
	}

	// Cross-process non-blocking acquisition must also fail with ErrFileLocked (exit 42).
	cmd := exec.Command(os.Args[0], "-test.run=^TestFileLockHelperProcess$")
	cmd.Env = append(os.Environ(), "VELOX_TEST_LOCK_PATH="+lockPath)
	if err := cmd.Run(); err == nil {
		lock1.Unlock()
		t.Fatal("expected child process to fail acquiring held lock")
	} else if exitErr, ok := err.(*exec.ExitError); !ok || exitErr.ExitCode() != 42 {
		lock1.Unlock()
		t.Fatalf("expected child exit code 42 (ErrFileLocked), got %v", err)
	}

	lock1.Unlock()

	// Double unlock is safe and lock can be re-acquired by another process.
	lock1.Unlock()
	holdCmd := exec.Command(os.Args[0], "-test.run=^TestFileLockHelperProcess$")
	holdCmd.Env = append(os.Environ(), "VELOX_TEST_LOCK_PATH="+lockPath, "VELOX_TEST_HOLD_UNTIL_EOF=1")
	stdin, err := holdCmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := holdCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holdCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = holdCmd.Wait()
	})

	readyCh := make(chan error, 1)
	go func() {
		buf := make([]byte, len("locked\n"))
		_, err := io.ReadFull(stdout, buf)
		readyCh <- err
	}()
	select {
	case err := <-readyCh:
		if err != nil {
			t.Fatalf("waiting for child lock signal: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for child to acquire lock")
	}

	if _, err := TryAcquireFileLock(lockPath); !errors.Is(err, ErrFileLocked) {
		t.Fatalf("expected ErrFileLocked while child holds lock, got %v", err)
	}

	_ = stdin.Close()
	if err := holdCmd.Wait(); err != nil {
		t.Fatalf("child hold process failed: %v", err)
	}

	lock2, err := TryAcquireFileLock(lockPath)
	if err != nil {
		t.Fatalf("re-acquire after child exit failed: %v", err)
	}
	lock2.Unlock()

	// Daemon URL metadata persistence helpers.
	if got := ReadDaemonURL(dir); got != "" {
		t.Fatalf("expected empty daemon URL initially, got %q", got)
	}
	if err := WriteDaemonURL(dir, "http://127.0.0.1:6888"); err != nil {
		t.Fatalf("WriteDaemonURL: %v", err)
	}
	if got := ReadDaemonURL(dir); got != "http://127.0.0.1:6888" {
		t.Fatalf("ReadDaemonURL = %q, want http://127.0.0.1:6888", got)
	}
	RemoveDaemonURL(dir)
	if got := ReadDaemonURL(dir); got != "" {
		t.Fatalf("expected empty daemon URL after removal, got %q", got)
	}
}

func TestDaemonURLRequiresCanonicalLoopback(t *testing.T) {
	dir := t.TempDir()
	for _, raw := range []string{"http://example.org:6888", "https://127.0.0.1:6888", "http://127.0.0.1:6888/other", "http://127.0.0.1:6888?x=y"} {
		if err := WriteDaemonURL(dir, raw); err != nil {
			t.Fatal(err)
		}
		if ReadDaemonURL(dir) != "" {
			t.Fatal("accepted an invalid daemon endpoint")
		}
	}
}
