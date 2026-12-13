//go:build !windows

package nativehost

import (
	"os"
	"path/filepath"
	"strings"
)

type browserTarget struct {
	Name        string
	ParentRel   string // relative to home
	AlwaysWrite bool
}

func unixBrowserTargets() []browserTarget {
	return []browserTarget{
		{Name: "google-chrome", ParentRel: ".config/google-chrome", AlwaysWrite: true},
		{Name: "brave", ParentRel: ".config/BraveSoftware/Brave-Browser", AlwaysWrite: true},
		{Name: "chromium", ParentRel: ".config/chromium", AlwaysWrite: true},
		{Name: "brave-origin", ParentRel: ".config/BraveSoftware/Brave-Origin", AlwaysWrite: false},
		{Name: "brave-beta", ParentRel: ".config/BraveSoftware/Brave-Browser-Beta", AlwaysWrite: false},
		{Name: "brave-nightly", ParentRel: ".config/BraveSoftware/Brave-Browser-Nightly", AlwaysWrite: false},
		{Name: "brave-origin-beta", ParentRel: ".config/BraveSoftware/Brave-Origin-Beta", AlwaysWrite: false},
		{Name: "brave-origin-nightly", ParentRel: ".config/BraveSoftware/Brave-Origin-Nightly", AlwaysWrite: false},
		{Name: "google-chrome-beta", ParentRel: ".config/google-chrome-beta", AlwaysWrite: false},
		{Name: "google-chrome-unstable", ParentRel: ".config/google-chrome-unstable", AlwaysWrite: false},
		{Name: "google-chrome-for-testing", ParentRel: ".config/google-chrome-for-testing", AlwaysWrite: false},
		{Name: "microsoft-edge", ParentRel: ".config/microsoft-edge", AlwaysWrite: false},
		{Name: "microsoft-edge-beta", ParentRel: ".config/microsoft-edge-beta", AlwaysWrite: false},
		{Name: "microsoft-edge-dev", ParentRel: ".config/microsoft-edge-dev", AlwaysWrite: false},
		{Name: "vivaldi", ParentRel: ".config/vivaldi", AlwaysWrite: false},
		{Name: "vivaldi-snapshot", ParentRel: ".config/vivaldi-snapshot", AlwaysWrite: false},
		{Name: "opera", ParentRel: ".config/opera", AlwaysWrite: false},
		{Name: "thorium", ParentRel: ".config/thorium", AlwaysWrite: false},
		{Name: "helium", ParentRel: ".config/helium", AlwaysWrite: false},
		{Name: "ungoogled-chromium", ParentRel: ".config/ungoogled-chromium", AlwaysWrite: false},
		{Name: "chromium-browser", ParentRel: ".config/chromium-browser", AlwaysWrite: false},
		{Name: "snap-chromium", ParentRel: "snap/chromium/common/chromium", AlwaysWrite: false},
		{Name: "flatpak-chrome", ParentRel: ".var/app/com.google.Chrome/config/google-chrome", AlwaysWrite: false},
		{Name: "flatpak-brave", ParentRel: ".var/app/com.brave.Browser/config/BraveSoftware/Brave-Browser", AlwaysWrite: false},
		{Name: "flatpak-chromium", ParentRel: ".var/app/org.chromium.Chromium/config/chromium", AlwaysWrite: false},
	}
}

func discoverUnixBrowserTargets(home string) []browserTarget {
	targets := unixBrowserTargets()
	seen := make(map[string]struct{}, len(targets))
	for _, t := range targets {
		seen[filepath.Clean(filepath.Join(home, t.ParentRel))] = struct{}{}
	}
	braveRoot := filepath.Join(home, ".config", "BraveSoftware")
	if entries, err := os.ReadDir(braveRoot); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			rel := filepath.Join(".config", "BraveSoftware", e.Name())
			full := filepath.Clean(filepath.Join(home, rel))
			if _, ok := seen[full]; ok {
				continue
			}
			seen[full] = struct{}{}
			targets = append(targets, browserTarget{
				Name:        strings.ToLower(e.Name()),
				ParentRel:   rel,
				AlwaysWrite: false,
			})
		}
	}
	return targets
}

func resolveHome(opts InstallOptions) (string, error) {
	if opts.HomeDir != "" {
		return opts.HomeDir, nil
	}
	return os.UserHomeDir()
}

func manifestFileName() string {
	return HostName + ".json"
}

// Install writes native messaging host manifests for supported browsers.
func Install(opts InstallOptions) InstallResult {
	home, err := resolveHome(opts)
	if err != nil {
		return InstallResult{OK: false, HostName: HostName, Error: err.Error()}
	}
	bin, err := resolveBinary(Config{BinaryPath: opts.BinaryPath})
	if err != nil {
		return InstallResult{OK: false, HostName: HostName, Error: err.Error()}
	}
	ids := ParseExtensionIDs(opts.ExtraExtensionIDs)
	manifest := BuildManifest(bin, ids)
	payload, err := marshalManifest(manifest)
	if err != nil {
		return InstallResult{OK: false, HostName: HostName, Error: err.Error()}
	}

	var browsers []BrowserStatus
	ok := true
	for _, t := range discoverUnixBrowserTargets(home) {
		parent := filepath.Join(home, t.ParentRel)
		nmhDir := filepath.Join(parent, "NativeMessagingHosts")
		dest := filepath.Join(nmhDir, manifestFileName())
		st := BrowserStatus{Browser: t.Name, Manifest: dest}

		if !t.AlwaysWrite {
			if fi, err := os.Stat(parent); err != nil || !fi.IsDir() {
				continue
			}
		}

		if err := os.MkdirAll(nmhDir, 0755); err != nil {
			st.Error = err.Error()
			ok = false
			browsers = append(browsers, st)
			continue
		}
		tmpPath := dest + ".tmp"
		if err := os.WriteFile(tmpPath, payload, 0644); err != nil {
			st.Error = err.Error()
			ok = false
			browsers = append(browsers, st)
			continue
		}
		if err := os.Rename(tmpPath, dest); err != nil {
			_ = os.Remove(tmpPath)
			st.Error = err.Error()
			ok = false
			browsers = append(browsers, st)
			continue
		}
		st.Installed = true
		browsers = append(browsers, st)
	}

	return InstallResult{OK: ok, HostName: HostName, Browsers: browsers}
}

// Uninstall removes native messaging host manifests for supported browsers.
func Uninstall(opts InstallOptions) InstallResult {
	home, err := resolveHome(opts)
	if err != nil {
		return InstallResult{OK: false, HostName: HostName, Error: err.Error()}
	}

	var browsers []BrowserStatus
	ok := true
	for _, t := range discoverUnixBrowserTargets(home) {
		parent := filepath.Join(home, t.ParentRel)
		dest := filepath.Join(parent, "NativeMessagingHosts", manifestFileName())
		st := BrowserStatus{Browser: t.Name, Manifest: dest}

		if _, err := os.Stat(dest); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			st.Error = err.Error()
			ok = false
			browsers = append(browsers, st)
			continue
		}
		if err := os.Remove(dest); err != nil {
			st.Error = err.Error()
			ok = false
			browsers = append(browsers, st)
			continue
		}
		st.Installed = false
		browsers = append(browsers, st)
	}

	return InstallResult{OK: ok, HostName: HostName, Browsers: browsers}
}

// Status reports which browser manifests are currently installed.
func Status(opts InstallOptions) InstallResult {
	home, err := resolveHome(opts)
	if err != nil {
		return InstallResult{OK: false, HostName: HostName, Error: err.Error()}
	}

	var browsers []BrowserStatus
	for _, t := range discoverUnixBrowserTargets(home) {
		parent := filepath.Join(home, t.ParentRel)
		dest := filepath.Join(parent, "NativeMessagingHosts", manifestFileName())
		st := BrowserStatus{Browser: t.Name, Manifest: dest}

		if !t.AlwaysWrite {
			if fi, err := os.Stat(parent); err != nil || !fi.IsDir() {
				continue
			}
		}

		st.Installed, st.Error = manifestStatus(dest, opts)
		browsers = append(browsers, st)
	}

	return InstallResult{OK: true, HostName: HostName, Browsers: browsers}
}
