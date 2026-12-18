//go:build windows

package nativehost

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	createNoWindow         = 0x08000000
	createNewProcessGroup  = 0x00000200
	createBreakawayFromJob = 0x01000000
)

func spawnViaWin32Process(bin string, args []string, logPath string, done <-chan struct{}) (int, <-chan error, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	script := win32ProcessScript(bin, args, logPath)
	ps := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-EncodedCommand", encodePowerShellCommand(script))
	ps.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	ps.WaitDelay = 250 * time.Millisecond
	out, err := ps.Output()
	if ctx.Err() != nil {
		return 0, nil, fmt.Errorf("win32 process launch timed out: %w", ctx.Err())
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			out = exitErr.Stderr
		}
		return 0, nil, fmt.Errorf("win32 process launch failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	pid, parseErr := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 32)
	if parseErr != nil || pid == 0 {
		return 0, nil, fmt.Errorf("win32 process launch returned unexpected PID %q", strings.TrimSpace(string(out)))
	}
	return int(pid), watchProcessExit(uint32(pid), done), nil
}

// WMI owns the child, so we have a PID but no exec.Cmd to wait on.
func watchProcessExit(pid uint32, done <-chan struct{}) <-chan error {
	ch := make(chan error, 1)
	handle, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, pid)
	if err != nil {
		const errorInvalidParameter = syscall.Errno(87)
		if errors.Is(err, errorInvalidParameter) || errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
			ch <- fmt.Errorf("daemon process %d already exited: %w", pid, err)
			return ch
		}
		// Access restrictions don't imply exit. Keep probing daemon health.
		log.Printf("cannot monitor daemon process %d: %v", pid, err)
		return nil
	}
	go func() {
		defer syscall.CloseHandle(handle)
		for {
			event, err := syscall.WaitForSingleObject(handle, 200)
			if err != nil {
				log.Printf("waiting for daemon process %d: %v", pid, err)
				return
			}
			if event == syscall.WAIT_OBJECT_0 {
				ch <- nil
				return
			}
			select {
			case <-done:
				return
			default:
			}
		}
	}()
	return ch
}

func spawnDetachedDaemon(bin string, args []string, logFile *os.File, done <-chan struct{}) (pid int, earlyExitCh <-chan error, err error) {
	cmd := exec.Command(bin, args...)
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: uint32(createNoWindow | createNewProcessGroup | createBreakawayFromJob),
	}
	if err := cmd.Start(); err != nil {
		if errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
			// Breakaway from Chrome's Job Object was denied; spawn via WMI Win32_Process.Create
			// so WmiPrvSE launches the daemon outside the browser job tree.
			var logPath string
			if logFile != nil {
				logPath = logFile.Name()
			}
			wmiPID, wmiCh, wmiErr := spawnViaWin32Process(bin, args, logPath, done)
			if wmiErr != nil {
				return 0, nil, fmt.Errorf("job breakaway denied (%v) and WMI fallback failed: %w", err, wmiErr)
			}
			return wmiPID, wmiCh, nil
		}
		return 0, nil, err
	}
	ch := make(chan error, 1)
	go func() {
		ch <- cmd.Wait()
	}()
	return cmd.Process.Pid, ch, nil
}
