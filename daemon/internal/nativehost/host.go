package nativehost

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Config controls native-host Serve behaviour.
type Config struct {
	ConfigDir  string
	BinaryPath string
}

// IsNativeHostInvocation reports whether args indicate Chrome native messaging.
// Must be called BEFORE flag.Parse(). Scans args[1:].
func IsNativeHostInvocation(args []string) bool {
	if len(args) < 2 {
		return false
	}
	for _, a := range args[1:] {
		if a == "--native-host" || a == "-native-host" {
			return true
		}
		if strings.HasPrefix(a, "chrome-extension://") || strings.HasPrefix(a, "chrome-search://") {
			return true
		}
	}
	return false
}

// ExtractConfigFlag parses --config / -config from args[1:], ignoring Chrome's
// positional origin and --parent-window=... arguments.
func ExtractConfigFlag(args []string, defaultConfig string) string {
	return NativeConfig(args, defaultConfig).ConfigDir
}

// NativeConfig handles host options even when Chrome supplies positional arguments.
func NativeConfig(args []string, defaultConfig string) Config {
	cfg := Config{ConfigDir: defaultConfig}
	for i := 1; i < len(args); i++ {
		flag, value, inline := strings.Cut(args[i], "=")
		switch flag {
		case "--config", "-config", "--binary", "-binary":
			if !inline {
				if i+1 == len(args) {
					return cfg
				}
				i++
				value = args[i]
			}
			if flag == "--binary" || flag == "-binary" {
				cfg.BinaryPath = value
			} else {
				cfg.ConfigDir = value
			}
		}
	}
	return cfg
}

// ValidateLoopbackTarget normalises host/port to a loopback HTTP base URL.
func ValidateLoopbackTarget(host string, port int) (normHost string, normPort int, url string, err error) {
	host = strings.TrimSpace(host)
	if host == "" {
		host = DefaultHost
	}
	if port == 0 {
		port = DefaultPort
	}
	if strings.EqualFold(host, "localhost") {
		host = DefaultHost
	}
	// Strip brackets around IPv6 literals like [::1].
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if host != "127.0.0.1" && host != "::1" {
		return "", 0, "", fmt.Errorf("host must be loopback (127.0.0.1 or ::1), got %q", host)
	}
	if port < 1 || port > 65535 {
		return "", 0, "", fmt.Errorf("port out of range: %d", port)
	}
	url = "http://" + net.JoinHostPort(host, strconv.Itoa(port))
	return host, port, url, nil
}

// CheckDaemonHealth GETs /api/health and verifies ok==true and the expected name.
func CheckDaemonHealth(baseURL, token string, timeout time.Duration) (bool, string) {
	if token == "" {
		return false, "Velox API token unavailable"
	}
	client := &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequest(http.MethodGet, baseURL+"/api/health?probe=1", nil)
	if err != nil {
		return false, err.Error()
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return false, err.Error()
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Sprintf("status %d", resp.StatusCode)
	}
	var body struct {
		OK   bool   `json:"ok"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return false, err.Error()
	}
	if !body.OK || body.Name != "Velox Download Manager" {
		return false, "unexpected health payload"
	}
	return true, ""
}

func writeErr(w io.Writer, msg, logTail string) error {
	return WriteMessage(w, Response{
		OK:      false,
		Error:   msg,
		LogTail: logTail,
		Host:    HostName,
	})
}

func readLogTail(path string, max int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || max <= 0 {
		return ""
	}
	n := min(info.Size(), int64(max))
	data, _ := io.ReadAll(io.NewSectionReader(f, info.Size()-n, n))
	return string(data)
}

func resolveBinary(cfg Config) (string, error) {
	bin := cfg.BinaryPath
	if bin == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", err
		}
		bin = exe
	}
	abs, err := filepath.Abs(bin)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0111 == 0) {
		return "", fmt.Errorf("not an executable file: %s", resolved)
	}
	return resolved, nil
}

// Serve runs the Chrome native messaging host loop on stdin/stdout.
func Serve(stdin io.Reader, stdout io.Writer, cfg Config) error {
	if cfg.ConfigDir == "" {
		return fmt.Errorf("config dir is required")
	}
	if err := os.MkdirAll(cfg.ConfigDir, 0700); err != nil {
		return err
	}

	for {
		raw, err := ReadMessage(stdin)
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}

		var req Request
		if err := json.Unmarshal(raw, &req); err != nil {
			if werr := writeErr(stdout, "invalid JSON: "+err.Error(), ""); werr != nil {
				return werr
			}
			continue
		}

		action := strings.TrimSpace(strings.ToLower(req.Action))
		switch action {
		case "ping", "status":
			if err := handleStatus(stdout, cfg, req); err != nil {
				return err
			}
		case "ensure_daemon":
			if err := handleEnsureDaemon(stdout, cfg, req); err != nil {
				return err
			}
		default:
			if werr := writeErr(stdout, "unknown action: "+req.Action, ""); werr != nil {
				return werr
			}
		}
	}
}

func handleStatus(stdout io.Writer, cfg Config, req Request) error {
	_, _, url, err := ValidateLoopbackTarget(req.Host, req.Port)
	if err != nil {
		return writeErr(stdout, err.Error(), "")
	}
	token, _ := readAPIToken(cfg.ConfigDir)
	running, _ := CheckDaemonHealth(url, token, 400*time.Millisecond)
	if !running {
		token = ""
	}
	return WriteMessage(stdout, Response{
		OK:      true,
		Running: &running,
		URL:     url,
		Token:   token,
		Version: Version,
		Host:    HostName,
	})
}

func handleEnsureDaemon(stdout io.Writer, cfg Config, req Request) error {
	normHost, normPort, url, err := ValidateLoopbackTarget(req.Host, req.Port)
	if err != nil {
		return writeErr(stdout, err.Error(), "")
	}

	statusResponse := func(status, token string, pid int) error {
		return WriteMessage(stdout, Response{OK: true, Status: status, URL: url, Token: token, PID: pid, Version: Version, Host: HostName})
	}
	token, _ := readAPIToken(cfg.ConfigDir)
	if healthy, _ := CheckDaemonHealth(url, token, 400*time.Millisecond); healthy {
		return statusResponse("already_running", token, 0)
	}

	lockPath := filepath.Join(cfg.ConfigDir, "daemon-start.lock")
	lock, err := AcquireFileLockTimeout(lockPath, 18*time.Second)
	if err != nil {
		return writeErr(stdout, "failed to acquire start lock: "+err.Error(), "")
	}
	defer lock.Unlock()

	token, _ = readAPIToken(cfg.ConfigDir)
	if healthy, _ := CheckDaemonHealth(url, token, 400*time.Millisecond); healthy {
		return statusResponse("already_running", token, 0)
	}

	bin, err := resolveBinary(cfg)
	if err != nil {
		return writeErr(stdout, "failed to resolve binary: "+err.Error(), "")
	}

	daemonLogPath := filepath.Join(cfg.ConfigDir, "daemon.log")
	daemonLog, err := os.OpenFile(daemonLogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return writeErr(stdout, "failed to open daemon log: "+err.Error(), "")
	}

	portStr := strconv.Itoa(normPort)
	args := []string{
		"--host", normHost,
		"--port", portStr,
		"--config", cfg.ConfigDir,
	}
	// Include the WMI fallback in the startup budget (up to 15s of 20s), while
	// still guaranteeing a 5s health-check window after spawn succeeds.
	deadline := time.Now().Add(20 * time.Second)
	watchDone := make(chan struct{})
	defer close(watchDone)
	pid, earlyExitCh, err := spawnDetachedDaemon(bin, args, daemonLog, watchDone)
	_ = daemonLog.Close()
	if err != nil {
		return writeErr(stdout, "failed to start daemon: "+err.Error(), readLogTail(daemonLogPath, 512))
	}
	if minDeadline := time.Now().Add(5 * time.Second); deadline.Before(minDeadline) {
		deadline = minDeadline
	}

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		var exitErr error
		exited := false
		select {
		case exitErr = <-earlyExitCh:
			exited = true
		case <-ticker.C:
		}

		token, _ = readAPIToken(cfg.ConfigDir)
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return writeErr(stdout, "timed out waiting for daemon to become healthy", readLogTail(daemonLogPath, 512))
		}
		// Another daemon may have won the lifecycle lock while this one exited.
		if healthy, _ := CheckDaemonHealth(url, token, min(300*time.Millisecond, remaining)); healthy {
			if exited {
				return statusResponse("already_running", token, 0)
			}
			return statusResponse("started", token, pid)
		}
		if exited {
			msg := "daemon exited before becoming healthy"
			if exitErr != nil {
				msg += ": " + exitErr.Error()
			}
			return writeErr(stdout, msg, readLogTail(daemonLogPath, 512))
		}
	}
}
