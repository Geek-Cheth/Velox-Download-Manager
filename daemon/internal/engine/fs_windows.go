//go:build windows

package engine

import (
	"errors"
	"syscall"
)

func isTransientSharingError(err error) bool {
	return errors.Is(err, syscall.Errno(32)) || // ERROR_SHARING_VIOLATION
		errors.Is(err, syscall.Errno(33)) // ERROR_LOCK_VIOLATION
}

// Scanners can briefly cause access denied. Only retry it locally, never
// through the download retry schedule.
func isTransientFSLockError(err error) bool {
	return isTransientSharingError(err) || errors.Is(err, syscall.ERROR_ACCESS_DENIED)
}

func isDiskFullError(err error) bool {
	return errors.Is(err, syscall.Errno(112)) || // ERROR_DISK_FULL
		errors.Is(err, syscall.Errno(39)) // ERROR_HANDLE_DISK_FULL
}
