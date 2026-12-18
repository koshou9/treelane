//go:build windows

package registry

import (
	"errors"
	"fmt"
	"os"
	"time"
)

// acquireFileLock provides a pure-stdlib, CGO-free exclusive lock on Windows
// using atomic lockfile creation (O_CREATE|O_EXCL) with retry and timeout.
// This keeps cross-compilation clean without external dependencies or syscalls.
// Note: if a process terminates abruptly without running deferred unlock
// handlers, the stale lockfile at lockPath must be removed manually.
func acquireFileLock(lockPath string, timeout time.Duration) (func() error, error) {
	deadline := time.Now().Add(timeout)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(f, "pid=%d\n", os.Getpid())
			_ = f.Close()
			return func() error {
				if rmErr := os.Remove(lockPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					return fmt.Errorf("registry: remove lockfile %s: %w", lockPath, rmErr)
				}
				return nil
			}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("registry: create lockfile %s: %w", lockPath, err)
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, fmt.Errorf("registry: timed out acquiring lock %s after %s", lockPath, timeout)
		}
		sleep := lockPollInterval
		if sleep > remaining {
			sleep = remaining
		}
		time.Sleep(sleep)
	}
}
