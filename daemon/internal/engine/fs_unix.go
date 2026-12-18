//go:build !windows

package engine

import (
	"errors"
	"syscall"
)

func isTransientSharingError(error) bool { return false }
func isTransientFSLockError(error) bool  { return false }

func isDiskFullError(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}
