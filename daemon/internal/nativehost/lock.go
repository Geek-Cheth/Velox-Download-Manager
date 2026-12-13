package nativehost

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

const (
	daemonLockFile = "daemon.lock"
	daemonURLFile  = "daemon.url"
)

// ErrFileLocked is returned by TryAcquireFileLock when another process holds the lock.
var ErrFileLocked = errors.New("file lock is held by another process")

// FileLock holds an open lock file descriptor until Unlock is called or the process exits.
type FileLock struct {
	mu sync.Mutex
	f  *os.File
}

// AcquireFileLock opens or creates path and blocks until an exclusive lock is acquired.
func AcquireFileLock(path string) (*FileLock, error) {
	return openAndLockFile(path, true)
}

// TryAcquireFileLock opens or creates path and attempts a non-blocking exclusive lock.
// If another handle already holds the lock, it returns ErrFileLocked.
func TryAcquireFileLock(path string) (*FileLock, error) {
	return openAndLockFile(path, false)
}

// DaemonLockPath returns the lifecycle lock path for a daemon config directory.
func DaemonLockPath(configDir string) string {
	return filepath.Join(configDir, daemonLockFile)
}

// WriteDaemonURL records the active daemon's base URL inside its config directory.
func WriteDaemonURL(configDir, baseURL string) error {
	if err := os.MkdirAll(configDir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(configDir, ".daemon-url-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(strings.TrimSpace(baseURL) + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(configDir, daemonURLFile)); err != nil {
		return fmt.Errorf("save daemon URL: %w", err)
	}
	return nil
}

// ReadDaemonURL returns the recorded daemon URL for configDir, or "" if unavailable.
func ReadDaemonURL(configDir string) string {
	data, err := os.ReadFile(filepath.Join(configDir, daemonURLFile))
	if err != nil {
		return ""
	}
	// Only send the API key to an endpoint that the daemon itself can bind.
	raw := strings.TrimSpace(string(data))
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		return ""
	}
	_, _, canonical, err := ValidateLoopbackTarget(u.Hostname(), port)
	if err != nil || raw != canonical {
		return ""
	}
	return canonical
}

// RemoveDaemonURL deletes the recorded daemon URL file for configDir.
func RemoveDaemonURL(configDir string) {
	_ = os.Remove(filepath.Join(configDir, daemonURLFile))
}
