//go:build windows

package nativehost

import (
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// Exercise the Win32 APIs under an isolated, disposable subtree. Never touch
// the user's actual browser registrations.
func testRegistry(t *testing.T) registryKey {
	t.Helper()
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf(`Software\VeloxNativeHostTest-%x`, id)
	root, err := currentUser.create(path, syscall.KEY_READ|syscall.KEY_WRITE)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		root.close()
		name, err := syscall.UTF16PtrFromString(path)
		if err != nil {
			t.Fatal(err)
		}
		status, _, _ := advapi32.NewProc("RegDeleteTreeW").Call(uintptr(currentUser), uintptr(unsafe.Pointer(name)))
		if err := registryError(status); err != nil {
			t.Errorf("clean test registry: %v", err)
		}
	})
	return root
}

func TestWindowsRegistryLifecycle(t *testing.T) {
	root := testRegistry(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "test.exe")
	if err := os.WriteFile(bin, []byte("fake binary"), 0600); err != nil {
		t.Fatal(err)
	}
	opts := InstallOptions{ConfigDir: filepath.Join(dir, "café 🚀"), BinaryPath: bin}
	if st := root.status(opts); st.OK {
		t.Fatalf("empty registry: %+v", st)
	}
	if got := root.install(opts); !got.OK || len(got.Browsers) != 4 {
		t.Fatalf("core browser installation: %+v", got)
	}
	vivaldi, err := root.create(`Software\Vivaldi`, syscall.KEY_WRITE)
	if err != nil {
		t.Fatal(err)
	}
	vivaldi.close()
	if got := root.install(opts); !got.OK || len(got.Browsers) != 5 {
		t.Fatalf("optional browser registration: %+v", got)
	}
	st := root.status(opts)
	if !st.OK || len(st.Browsers) != 5 {
		t.Fatalf("installed status: %+v", st)
	}
	for _, b := range st.Browsers {
		if !b.Installed || !b.Registered {
			t.Fatalf("missing registration: %+v", b)
		}
	}

	const path = `Software\Vivaldi\NativeMessagingHosts\` + HostName
	if err := root.setDefault(path, `C:\old\velox.json`); err != nil {
		t.Fatal(err)
	}
	st = root.status(opts)
	if st.OK || !strings.Contains(st.Error, "registry points to") {
		t.Fatalf("stale registration: %+v", st)
	}
	for _, b := range st.Browsers {
		if b.Browser == "vivaldi" && b.Registered {
			t.Fatalf("stale registry value marked valid: %+v", b)
		}
	}
	if err := root.delete(path); err != nil {
		t.Fatal(err)
	}
	if st := root.status(opts); !st.OK {
		t.Fatalf("missing optional registration: %+v", st)
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	if st := root.status(opts); st.OK {
		t.Fatalf("deleted binary: %+v", st)
	}
	for range 2 {
		got := root.uninstall(opts)
		if !got.OK {
			t.Fatalf("uninstall: %+v", got)
		}
		for _, b := range got.Browsers {
			if b.Registered || b.Error != "" {
				t.Fatalf("unexpected uninstall status: %+v", b)
			}
		}
	}
	if st := root.status(opts); st.OK {
		t.Fatalf("status after uninstall: %+v", st)
	}
}

func TestWindowsUninstallReportsFailure(t *testing.T) {
	root := testRegistry(t)
	// RegDeleteKeyW cannot delete a key containing a child.
	child, err := root.create(`Software\Google\Chrome\NativeMessagingHosts\`+HostName+`\Child`, syscall.KEY_WRITE)
	if err != nil {
		t.Fatal(err)
	}
	child.close()
	got := root.uninstall(InstallOptions{ConfigDir: t.TempDir()})
	if got.OK || got.Browsers[0].Error == "" {
		t.Fatalf("failed key removal reported success: %+v", got)
	}
}

func TestWatchProcessExit(t *testing.T) {
	// Keep the child alive with an open stdin until the monitor is attached.
	cmd := exec.Command("cmd.exe", "/d", "/c", "set /p input=")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	watchDone := make(chan struct{})
	defer close(watchDone)
	ch := watchProcessExit(uint32(cmd.Process.Pid), watchDone)
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ch:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("process exit was not reported")
	}
	_ = cmd.Wait()
}

func TestWriteFileAtomicRetriesSharingViolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	// The open reader denies FILE_SHARE_DELETE until it closes.
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	time.AfterFunc(60*time.Millisecond, func() { closed <- reader.Close() })
	err = writeFileAtomic(path, []byte("new"))
	if closeErr := <-closed; closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "new" {
		t.Fatalf("replacement failed: %q, %v", data, err)
	}
}
