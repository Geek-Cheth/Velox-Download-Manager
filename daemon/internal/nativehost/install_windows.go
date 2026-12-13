//go:build windows

package nativehost

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

type winBrowserReg struct {
	Name    string
	RegPath string // under HKCU\Software\
}

func windowsBrowsers() []winBrowserReg {
	return []winBrowserReg{
		{Name: "google-chrome", RegPath: `Software\Google\Chrome\NativeMessagingHosts\` + HostName},
		{Name: "chromium", RegPath: `Software\Chromium\NativeMessagingHosts\` + HostName},
		{Name: "brave", RegPath: `Software\BraveSoftware\Brave-Browser\NativeMessagingHosts\` + HostName},
		{Name: "brave-origin", RegPath: `Software\BraveSoftware\Brave-Origin\NativeMessagingHosts\` + HostName},
		{Name: "brave-beta", RegPath: `Software\BraveSoftware\Brave-Browser-Beta\NativeMessagingHosts\` + HostName},
		{Name: "brave-nightly", RegPath: `Software\BraveSoftware\Brave-Browser-Nightly\NativeMessagingHosts\` + HostName},
		{Name: "microsoft-edge", RegPath: `Software\Microsoft\Edge\NativeMessagingHosts\` + HostName},
		{Name: "vivaldi", RegPath: `Software\Vivaldi\NativeMessagingHosts\` + HostName},
	}
}

func manifestPath(opts InstallOptions) (string, error) {
	dir := opts.ConfigDir
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(base, "velox-dm")
	}
	return filepath.Abs(filepath.Join(dir, HostName+".json"))
}

func runReg(args ...string) error {
	cmd := exec.Command("reg.exe", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("reg %v: %w (%s)", args, err, string(out))
	}
	return nil
}

// Install writes the native messaging host manifest and registers it in HKCU.
func Install(opts InstallOptions) InstallResult {
	bin, err := resolveBinary(Config{BinaryPath: opts.BinaryPath})
	if err != nil {
		return InstallResult{OK: false, HostName: HostName, Error: err.Error()}
	}
	dest, err := manifestPath(opts)
	if err != nil {
		return InstallResult{OK: false, HostName: HostName, Error: err.Error()}
	}
	ids := ParseExtensionIDs(opts.ExtraExtensionIDs)
	manifest := BuildManifest(bin, ids)
	payload, err := marshalManifest(manifest)
	if err != nil {
		return InstallResult{OK: false, HostName: HostName, Error: err.Error()}
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return InstallResult{HostName: HostName, Error: err.Error()}
	}
	if err := os.WriteFile(dest, payload, 0644); err != nil {
		return InstallResult{OK: false, HostName: HostName, Error: err.Error()}
	}

	var browsers []BrowserStatus
	ok := true
	for _, b := range windowsBrowsers() {
		st := BrowserStatus{Browser: b.Name, Manifest: dest, Installed: true}
		key := `HKCU\` + b.RegPath
		if err := runReg("add", key, "/ve", "/t", "REG_SZ", "/d", dest, "/f"); err != nil {
			st.Registered = false
			st.Error = err.Error()
			ok = false
		} else {
			st.Registered = true
		}
		browsers = append(browsers, st)
	}
	return InstallResult{OK: ok, HostName: HostName, Browsers: browsers}
}

// Uninstall removes registry entries and the shared manifest file.
func Uninstall(opts InstallOptions) InstallResult {
	dest, err := manifestPath(opts)
	if err != nil {
		return InstallResult{OK: false, HostName: HostName, Error: err.Error()}
	}

	var browsers []BrowserStatus
	ok := true
	for _, b := range windowsBrowsers() {
		st := BrowserStatus{Browser: b.Name, Manifest: dest}
		key := `HKCU\` + b.RegPath
		if err := runReg("delete", key, "/f"); err != nil {
			// Key may not exist; treat as uninstalled unless we can prove otherwise.
			st.Error = err.Error()
			// Still mark as success path for missing keys — reg delete fails if absent.
			st.Registered = false
		} else {
			st.Registered = false
		}
		browsers = append(browsers, st)
	}
	if err := os.Remove(dest); err != nil && !os.IsNotExist(err) {
		ok = false
		return InstallResult{OK: false, HostName: HostName, Browsers: browsers, Error: err.Error()}
	}
	return InstallResult{OK: ok, HostName: HostName, Browsers: browsers}
}

// Status reports registry registration and manifest presence.
func Status(opts InstallOptions) InstallResult {
	dest, err := manifestPath(opts)
	if err != nil {
		return InstallResult{OK: false, HostName: HostName, Error: err.Error()}
	}
	installed, problem := manifestStatus(dest, opts)

	var browsers []BrowserStatus
	for _, b := range windowsBrowsers() {
		st := BrowserStatus{Browser: b.Name, Manifest: dest, Installed: installed, Error: problem}
		key := `HKCU\` + b.RegPath
		cmd := exec.Command("reg.exe", "query", key)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		if err := cmd.Run(); err == nil {
			st.Registered = true
		}
		browsers = append(browsers, st)
	}
	return InstallResult{OK: true, HostName: HostName, Browsers: browsers}
}
