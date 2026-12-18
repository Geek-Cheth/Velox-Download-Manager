package nativehost

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

// Stage private files beside their destination so replacement stays on one volume.
func writeFileAtomic(dest string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(dest), "."+filepath.Base(dest)+"-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}

	// Windows readers (including virus scanners) may briefly prevent replacement.
	const (
		accessDenied     = syscall.Errno(5)
		sharingViolation = syscall.Errno(32)
		lockViolation    = syscall.Errno(33)
	)
	for attempt := 0; ; attempt++ {
		err = os.Rename(tmp.Name(), dest)
		if err == nil || runtime.GOOS != "windows" || attempt == 5 ||
			!(errors.Is(err, accessDenied) || errors.Is(err, sharingViolation) || errors.Is(err, lockViolation)) {
			return err
		}
		time.Sleep(20 * time.Millisecond << attempt)
	}
}
