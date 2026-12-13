package nativehost

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// InstallOptions configures native messaging host installation.
type InstallOptions struct {
	BinaryPath        string
	ConfigDir         string
	ExtraExtensionIDs []string
	HomeDir           string
}

// BrowserStatus describes install state for one browser profile path.
type BrowserStatus struct {
	Browser    string `json:"browser"`
	Manifest   string `json:"manifest"`
	Installed  bool   `json:"installed"`
	Registered bool   `json:"registered,omitempty"`
	Error      string `json:"error,omitempty"`
}

// InstallResult summarises an Install/Uninstall/Status call.
type InstallResult struct {
	OK       bool            `json:"ok"`
	HostName string          `json:"host"`
	Browsers []BrowserStatus `json:"browsers"`
	Error    string          `json:"error,omitempty"`
}

// Manifest is the Chrome Native Messaging Host manifest.
type Manifest struct {
	Name           string   `json:"name"`
	Description    string   `json:"description"`
	Path           string   `json:"path"`
	Type           string   `json:"type"`
	AllowedOrigins []string `json:"allowed_origins"`
}

var extensionIDRe = regexp.MustCompile(`^[a-p]{32}$`)

// ParseExtensionIDs always includes DefaultExtensionID, then extras (comma-separated
// values in ExtraExtensionIDs are expanded). Invalid IDs are skipped. Order is preserved; duplicates removed.
func ParseExtensionIDs(extras []string) []string {
	out := make([]string, 0, 1+len(extras))
	seen := make(map[string]struct{})
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if !extensionIDRe.MatchString(id) {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	add(DefaultExtensionID)
	for _, e := range extras {
		for _, part := range strings.Split(e, ",") {
			add(part)
		}
	}
	return out
}

// BuildManifest creates a Chrome native messaging host manifest.
func BuildManifest(binaryPath string, extensionIDs []string) Manifest {
	origins := make([]string, 0, len(extensionIDs))
	for _, id := range extensionIDs {
		origins = append(origins, fmt.Sprintf("chrome-extension://%s/", id))
	}
	return Manifest{
		Name:           HostName,
		Description:    "Velox Download Manager native messaging host",
		Path:           binaryPath,
		Type:           "stdio",
		AllowedOrigins: origins,
	}
}

func marshalManifest(m Manifest) ([]byte, error) {
	return json.MarshalIndent(m, "", "  ")
}

// A manifest left behind after moving the app does not constitute a working
// installation. Check the desktop executable and each requested browser ID.
func manifestStatus(path string, opts InstallOptions) (bool, string) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false, ""
	}
	if err != nil {
		return false, err.Error()
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return false, err.Error()
	}
	if m.Name != HostName || m.Type != "stdio" || !filepath.IsAbs(m.Path) {
		return false, "invalid Velox browser registration"
	}
	if _, err := resolveBinary(Config{BinaryPath: m.Path}); err != nil {
		return false, err.Error()
	}
	for _, id := range ParseExtensionIDs(opts.ExtraExtensionIDs) {
		if !slices.Contains(m.AllowedOrigins, "chrome-extension://"+id+"/") {
			return false, "extension not registered: " + id
		}
	}
	return true, ""
}
