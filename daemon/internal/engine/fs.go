package engine

import (
	"errors"
	"log"
	"os"
	"time"
)

func retryFileOp(attempts int, baseDelay time.Duration, fn func() error, shouldRetry func(error) bool) error {
	for attempt := 1; ; attempt++ {
		err := fn()
		if err == nil || attempt >= attempts || !shouldRetry(err) {
			return err
		}
		time.Sleep(time.Duration(attempt) * baseDelay)
	}
}

// Allow up to 500 ms for an indexer or virus scanner to release the file.
func retryFSLock(fn func() error) error {
	return retryFileOp(5, 50*time.Millisecond, fn, isTransientFSLockError)
}

func openWithRetry(path string, flags int, perm os.FileMode) (*os.File, error) {
	var file *os.File
	err := retryFSLock(func() error {
		var err error
		file, err = os.OpenFile(path, flags, perm)
		return err
	})
	return file, err
}

func renameWithRetry(from, to string) error {
	return retryFSLock(func() error { return os.Rename(from, to) })
}

func removeWithRetry(path string) error {
	return retryFSLock(func() error { return os.Remove(path) })
}

func removeBestEffort(path string) {
	if err := removeWithRetry(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("warning: failed to remove %q: %v", path, err)
	}
}

// Reserve the destination exclusively, then replace only that empty file.
// Recheck its identity on every retry, including failed-move cleanup.
func renameExclusive(tempPath, targetPath string) error {
	reservation, err := openWithRetry(targetPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	info, statErr := reservation.Stat()
	closeErr := reservation.Close()
	if statErr != nil {
		return statErr
	}
	checkReservation := func() error {
		current, err := os.Lstat(targetPath)
		if err != nil {
			return err
		}
		if current.Size() != 0 || !os.SameFile(info, current) {
			return os.ErrExist
		}
		return nil
	}
	err = closeErr
	if err == nil {
		err = retryFSLock(func() error {
			if err := checkReservation(); err != nil {
				return err
			}
			return os.Rename(tempPath, targetPath)
		})
	}
	if err != nil {
		cleanupErr := retryFSLock(func() error {
			if err := checkReservation(); err != nil {
				return err
			}
			return os.Remove(targetPath)
		})
		if cleanupErr != nil && !errors.Is(cleanupErr, os.ErrExist) && !errors.Is(cleanupErr, os.ErrNotExist) {
			log.Printf("warning: failed to remove reservation %q: %v", targetPath, cleanupErr)
		}
	}
	return err
}
