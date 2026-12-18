package nativehost

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestValidateExtensionIDs(t *testing.T) {
	a, b := strings.Repeat("a", 32), strings.Repeat("p", 32)
	ids, err := ValidateExtensionIDs([]string{" , " + a + ", " + b + " ,", a, DefaultExtensionID})
	if err != nil || !slices.Equal(ids, []string{DefaultExtensionID, a, b}) {
		t.Fatalf("unexpected validated ids %q, err=%v", ids, err)
	}
	ids, err = ValidateExtensionIDs(nil)
	if err != nil || !slices.Equal(ids, []string{DefaultExtensionID}) {
		t.Fatalf("unexpected default ids %q, err=%v", ids, err)
	}
	for _, invalid := range []string{"abc", strings.Repeat("q", 32), strings.Repeat("A", 32), a + "a"} {
		if _, err := ValidateExtensionIDs([]string{a + ", " + invalid + " , " + b}); err == nil || !strings.Contains(err.Error(), invalid) {
			t.Errorf("expected error naming %q, got %v", invalid, err)
		}
	}
}

func TestInstallStatusRejectInvalidExtensionID(t *testing.T) {
	dir := t.TempDir()
	opts := InstallOptions{
		HomeDir: dir, ConfigDir: dir, BinaryPath: filepath.Join(dir, "missing"),
		ExtraExtensionIDs: []string{DefaultExtensionID + ", typo"},
	}
	for name, fn := range map[string]func(InstallOptions) InstallResult{"Install": Install, "Status": Status} {
		if got := fn(opts); got.OK || got.HostName != HostName || !strings.Contains(got.Error, "typo") || len(got.Browsers) != 0 {
			t.Errorf("%s did not reject invalid ID before registration: %+v", name, got)
		}
	}
}

func TestStatusRequiresWorkingRegistration(t *testing.T) {
	browsers := []BrowserStatus{{Browser: "chrome", Installed: true}, {Browser: "brave"}}
	if !statusResult(browsers, false).OK || statusResult(browsers, true).OK {
		t.Fatal("manifest alone should satisfy only Unix registration")
	}
	browsers[0].Registered = true
	if !statusResult(browsers, true).OK {
		t.Fatal("one valid registration should suffice")
	}
	browsers[1].Error = "stale registration"
	if statusResult(browsers, true).OK || statusResult(browsers, false).OK {
		t.Fatal("working registration hid a broken one")
	}
}

func TestUnixRegistrationStatusAndReplacement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("HomeDir only isolates Unix manifests")
	}
	home := t.TempDir()
	bin := filepath.Join(home, "dlm")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	opts := InstallOptions{HomeDir: home, BinaryPath: bin}
	if got := Install(opts); !got.OK {
		t.Fatalf("install: %+v", got)
	}
	opts.ExtraExtensionIDs = []string{strings.Repeat("b", 32)}
	if got := Status(opts); got.OK || !strings.Contains(got.Error, "extension not registered") {
		t.Fatalf("missing extension: %+v", got)
	}

	// Replacing the manifest must leave an unrelated fixed-name staging file alone.
	tmp := filepath.Join(home, ".config", "google-chrome", "NativeMessagingHosts", HostName+".json.tmp")
	if err := os.WriteFile(tmp, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := Install(opts); !got.OK {
		t.Fatalf("reinstall: %+v", got)
	}
	if data, err := os.ReadFile(tmp); err != nil || string(data) != "keep" {
		t.Fatalf("staging file changed: %q, %v", data, err)
	}
	if got := Status(opts); !got.OK {
		t.Fatalf("replacement registration: %+v", got)
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	if got := Status(opts); got.OK || got.Error == "" {
		t.Fatalf("deleted binary: %+v", got)
	}
	if got := Uninstall(opts); !got.OK {
		t.Fatalf("uninstall: %+v", got)
	}
	if got := Status(opts); got.OK || got.Error == "" {
		t.Fatalf("status after uninstall: %+v", got)
	}
}

func TestLoadOrCreateAPITokenRecovery(t *testing.T) {
	for _, bad := range []string{"", "abcd", strings.Repeat("z", 64)} {
		dir := t.TempDir()
		path := filepath.Join(dir, tokenFile)
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readAPIToken(dir); !errors.Is(err, errInvalidToken) {
			t.Fatalf("expected invalid token error, got %v", err)
		}
		token, err := LoadOrCreateAPIToken(dir)
		if err != nil {
			t.Fatal(err)
		}
		if decoded, err := hex.DecodeString(token); err != nil || len(decoded) != 32 {
			t.Fatal("did not generate a valid replacement token")
		}
		if again, err := LoadOrCreateAPIToken(dir); err != nil || again != token {
			t.Fatalf("replacement token did not persist: %v", err)
		}
	}
}

func TestLoadOrCreateAPITokenPreservesIOError(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, tokenFile), 0700); err != nil {
		t.Fatal(err)
	}
	var pathErr *os.PathError
	if _, err := LoadOrCreateAPIToken(dir); !errors.As(err, &pathErr) || pathErr.Op == "rename" {
		t.Fatalf("expected original read error, got %v", err)
	}
}

func TestAcquireFileLockTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "held.lock")
	first, err := AcquireFileLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Unlock()

	const timeout = 60 * time.Millisecond
	start := time.Now()
	second, err := AcquireFileLockTimeout(path, timeout)
	if second != nil {
		second.Unlock()
		t.Fatal("acquired a held lock")
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) || !strings.Contains(err.Error(), path) {
		t.Fatalf("expected timeout naming lock, got %v", err)
	}
	if elapsed := time.Since(start); elapsed < timeout || elapsed > 2*time.Second {
		t.Fatalf("unexpected lock wait: %s", elapsed)
	}
	first.Unlock()
	second, err = AcquireFileLockTimeout(path, timeout)
	if err != nil {
		t.Fatalf("reacquire after release: %v", err)
	}
	second.Unlock()
}

func TestQuoteWindowsArg(t *testing.T) {
	for arg, want := range map[string]string{
		"":                  `""`,
		`C:\My App\dlm.exe`: `"C:\My App\dlm.exe"`,
		`a"b`:               `"a\"b"`,
		`a\"b`:              `"a\\\"b"`,
		`C:\Data\`:          `"C:\Data\\"`,
		`\\server\share\`:   `"\\server\share\\"`,
	} {
		if got := quoteWindowsArg(arg); got != want {
			t.Errorf("quoteWindowsArg(%q) = %q, want %q", arg, got, want)
		}
	}
}

func TestEncodePowerShellCommand(t *testing.T) {
	// Includes a UTF-16 surrogate pair, an embedded quote and a non-ASCII BMP character.
	if got := encodePowerShellCommand(`A"é🚀`); got != "QQAiAOkAPdiA3g==" {
		t.Fatalf("unexpected UTF-16LE base64: %q", got)
	}
}

func TestWin32ProcessScript(t *testing.T) {
	args := []string{"--config", `C:\O'Brien\`, "unused", "unused"}
	script := win32ProcessScript(`C:\My App\dlm.exe`, args[:2], `C:\My App\daemon.log`)
	if !strings.Contains(script, `([wmiclass]'Win32_Process').Create('"C:\My App\dlm.exe" "--config" "C:\O''Brien\\" "--log-file" "C:\My App\daemon.log"', $null, $s)`) {
		t.Fatalf("incorrect WMI command: %s", script)
	}
	for _, want := range []string{
		`$ErrorActionPreference = 'Stop'; $ProgressPreference = 'SilentlyContinue';`,
		`$s = ([wmiclass]'Win32_ProcessStartup').CreateInstance(); $s.ShowWindow = [uint16]0;`,
		`[Console]::Error.WriteLine("Win32_Process.Create returned $($r.ReturnValue)"); exit [int]$r.ReturnValue`,
		`Write-Output $r.ProcessId`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("missing %q in WMI script: %s", want, script)
		}
	}
	if args[2] != "unused" || args[3] != "unused" {
		t.Fatal("script construction overwrote caller's arguments")
	}
	if strings.Contains(win32ProcessScript("dlm.exe", nil, ""), "--log-file") {
		t.Fatal("unexpected log flag without a log path")
	}
}
