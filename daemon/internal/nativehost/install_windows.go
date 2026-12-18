//go:build windows

package nativehost

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

type winBrowserReg struct {
	Name        string
	Parent      string
	AlwaysWrite bool
}

func windowsBrowsers() []winBrowserReg {
	return []winBrowserReg{
		{Name: "google-chrome", Parent: `Software\Google\Chrome`, AlwaysWrite: true},
		{Name: "chromium", Parent: `Software\Chromium`, AlwaysWrite: true},
		{Name: "brave", Parent: `Software\BraveSoftware\Brave-Browser`, AlwaysWrite: true},
		{Name: "microsoft-edge", Parent: `Software\Microsoft\Edge`, AlwaysWrite: true},
		{Name: "brave-origin", Parent: `Software\BraveSoftware\Brave-Origin`},
		{Name: "brave-beta", Parent: `Software\BraveSoftware\Brave-Browser-Beta`},
		{Name: "brave-nightly", Parent: `Software\BraveSoftware\Brave-Browser-Nightly`},
		{Name: "vivaldi", Parent: `Software\Vivaldi`},
	}
}

func (root registryKey) visitBrowsers(dest string, visit func(string, *BrowserStatus) error) InstallResult {
	result := InstallResult{OK: true, HostName: HostName}
	for _, b := range windowsBrowsers() {
		st := BrowserStatus{Browser: b.Name, Manifest: dest}
		var err error
		if !b.AlwaysWrite {
			var parent registryKey
			parent, err = root.open(b.Parent)
			if err == syscall.ERROR_FILE_NOT_FOUND {
				continue
			}
			if err == nil {
				parent.close()
			}
		}
		if err == nil {
			err = visit(b.Parent+`\NativeMessagingHosts\`+HostName, &st)
		}
		if err != nil {
			st.Error = err.Error()
			result.OK = false
		}
		result.Browsers = append(result.Browsers, st)
	}
	return result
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

// Install writes the native messaging host manifest and registers it in HKCU.
func Install(opts InstallOptions) InstallResult {
	return currentUser.install(opts)
}

func (root registryKey) install(opts InstallOptions) InstallResult {
	ids, err := ValidateExtensionIDs(opts.ExtraExtensionIDs)
	if err != nil {
		return InstallResult{OK: false, HostName: HostName, Error: err.Error()}
	}
	bin, err := resolveBinary(Config{BinaryPath: opts.BinaryPath})
	if err != nil {
		return InstallResult{OK: false, HostName: HostName, Error: err.Error()}
	}
	dest, err := manifestPath(opts)
	if err != nil {
		return InstallResult{OK: false, HostName: HostName, Error: err.Error()}
	}
	manifest := BuildManifest(bin, ids)
	payload, err := marshalManifest(manifest)
	if err != nil {
		return InstallResult{OK: false, HostName: HostName, Error: err.Error()}
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return InstallResult{HostName: HostName, Error: err.Error()}
	}
	if err := writeFileAtomic(dest, payload); err != nil {
		return InstallResult{OK: false, HostName: HostName, Error: err.Error()}
	}

	return root.visitBrowsers(dest, func(path string, st *BrowserStatus) error {
		st.Installed = true
		err := root.setDefault(path, dest)
		st.Registered = err == nil
		return err
	})
}

// Uninstall removes registry entries and the shared manifest file.
func Uninstall(opts InstallOptions) InstallResult {
	return currentUser.uninstall(opts)
}

func (root registryKey) uninstall(opts InstallOptions) InstallResult {
	dest, err := manifestPath(opts)
	if err != nil {
		return InstallResult{HostName: HostName, Error: err.Error()}
	}
	result := root.visitBrowsers(dest, func(path string, st *BrowserStatus) error {
		err := root.delete(path)
		if err == syscall.ERROR_FILE_NOT_FOUND {
			return nil
		}
		st.Registered = err != nil
		return err
	})
	if err := os.Remove(dest); err != nil && !os.IsNotExist(err) {
		result.OK = false
		result.Error = err.Error()
	}
	return result
}

// Status verifies the shared manifest and each browser's default registry value.
func Status(opts InstallOptions) InstallResult {
	return currentUser.status(opts)
}

func (root registryKey) status(opts InstallOptions) InstallResult {
	ids, err := ValidateExtensionIDs(opts.ExtraExtensionIDs)
	if err != nil {
		return InstallResult{OK: false, HostName: HostName, Error: err.Error()}
	}
	dest, err := manifestPath(opts)
	if err != nil {
		return InstallResult{HostName: HostName, Error: err.Error()}
	}
	installed, problem := manifestStatusForIDs(dest, ids)
	result := root.visitBrowsers(dest, func(path string, st *BrowserStatus) error {
		st.Installed, st.Error = installed, problem
		key, err := root.open(path)
		if err == syscall.ERROR_FILE_NOT_FOUND {
			return nil
		}
		if err != nil {
			return err
		}
		defer key.close()
		val, err := key.readDefault()
		if err != nil {
			return err
		}
		if !strings.EqualFold(filepath.Clean(val), filepath.Clean(dest)) {
			return fmt.Errorf("registry points to %s instead of %s", val, dest)
		}
		st.Registered = true
		return nil
	})
	return statusResult(result.Browsers, true)
}
