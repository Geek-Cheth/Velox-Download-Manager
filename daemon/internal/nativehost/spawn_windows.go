//go:build windows

package nativehost

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

const (
	createNoWindow         = 0x08000000
	detachedProcess        = 0x00000008
	createNewProcessGroup  = 0x00000200
	createBreakawayFromJob = 0x01000000
)

func isAccessDenied(err error) bool {
	var errno syscall.Errno
	if errors.As(err, &errno) && errno == 5 {
		return true
	}
	return false
}

func quoteWindowsArg(s string) string {
	if s == "" {
		return `""`
	}
	var b strings.Builder
	b.WriteByte('"')
	backslashes := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' {
			backslashes++
			continue
		}
		if c == '"' {
			for j := 0; j < backslashes*2+1; j++ {
				b.WriteByte('\\')
			}
			b.WriteByte('"')
			backslashes = 0
			continue
		}
		for j := 0; j < backslashes; j++ {
			b.WriteByte('\\')
		}
		backslashes = 0
		b.WriteByte(c)
	}
	for j := 0; j < backslashes*2; j++ {
		b.WriteByte('\\')
	}
	b.WriteByte('"')
	return b.String()
}

func psSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func spawnViaWin32Process(bin string, args []string) (int, <-chan error, error) {
	parts := make([]string, 0, 1+len(args))
	parts = append(parts, quoteWindowsArg(bin))
	for _, a := range args {
		parts = append(parts, quoteWindowsArg(a))
	}
	cmdLine := strings.Join(parts, " ")
	// Windows PowerShell needs a typed Win32_ProcessStartup instance for
	// the embedded argument. A client-only CIM object can yield 0x80041005.
	psScript := fmt.Sprintf(
		"$ErrorActionPreference = 'Stop'; "+
			"$s = ([wmiclass]'Win32_ProcessStartup').CreateInstance(); $s.ShowWindow = [uint16]0; "+
			"$r = ([wmiclass]'Win32_Process').Create(%s, $null, $s); "+
			"if ($r.ReturnValue -ne 0) { exit [int]$r.ReturnValue }; "+
			"Write-Output $r.ProcessId",
		psSingleQuote(cmdLine),
	)
	ps := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-Command", psScript)
	ps.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := ps.CombinedOutput()
	if err != nil {
		return 0, nil, fmt.Errorf("win32 process launch failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	pid, parseErr := strconv.Atoi(strings.TrimSpace(string(out)))
	if parseErr != nil || pid <= 0 {
		return 0, nil, fmt.Errorf("win32 process launch returned unexpected PID %q", strings.TrimSpace(string(out)))
	}
	return pid, make(chan error, 1), nil
}

func spawnDetachedDaemon(bin string, args []string, logFile *os.File) (pid int, earlyExitCh <-chan error, err error) {
	cmd := exec.Command(bin, args...)
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: uint32(createNoWindow | detachedProcess | createNewProcessGroup | createBreakawayFromJob),
	}
	if err := cmd.Start(); err != nil {
		if isAccessDenied(err) {
			// Breakaway from Chrome's Job Object was denied; spawn via WMI Win32_Process.Create
			// so WmiPrvSE launches the daemon outside the browser job tree.
			cimPID, cimCh, cimErr := spawnViaWin32Process(bin, args)
			if cimErr != nil {
				return 0, nil, fmt.Errorf("job breakaway denied (%v) and WMI fallback failed: %w", err, cimErr)
			}
			return cimPID, cimCh, nil
		}
		return 0, nil, err
	}
	ch := make(chan error, 1)
	go func() {
		ch <- cmd.Wait()
	}()
	return cmd.Process.Pid, ch, nil
}
