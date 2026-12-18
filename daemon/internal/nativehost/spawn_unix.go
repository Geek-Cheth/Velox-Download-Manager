//go:build !windows

package nativehost

import (
	"os"
	"os/exec"
	"syscall"
)

func spawnDetachedDaemon(bin string, args []string, logFile *os.File, _ <-chan struct{}) (pid int, earlyExitCh <-chan error, err error) {
	cmd := exec.Command(bin, args...)
	cmd.Stdin = nil
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}
	if err := cmd.Start(); err != nil {
		return 0, nil, err
	}
	ch := make(chan error, 1)
	go func() {
		ch <- cmd.Wait()
	}()
	return cmd.Process.Pid, ch, nil
}
