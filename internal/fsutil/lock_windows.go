//go:build windows

package fsutil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

const (
	lockfileFailImmediately = 0x00000001
	lockfileExclusiveLock   = 0x00000002

	errAccessDenied     = syscall.Errno(5)
	errSharingViolation = syscall.Errno(32)
	errLockViolation    = syscall.Errno(33)

	windowsRenameMaxRetries = 10
)

var (
	modKernel32      = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = modKernel32.NewProc("LockFileEx")
	procUnlockFileEx = modKernel32.NewProc("UnlockFileEx")
)

// AcquireFileLock obtains an exclusive advisory lock using Windows LockFileEx
// with LOCKFILE_EXCLUSIVE_LOCK|LOCKFILE_FAIL_IMMEDIATELY and a retry loop
// honoring ctx and timeout. The OS releases the lock automatically on process
// exit/crash, and the lockfile is never deleted on unlock so concurrent callers
// always lock the same file.
func AcquireFileLock(ctx context.Context, lockPath string, timeout time.Duration) (func() error, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, fmt.Errorf("create lock directory: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lockfile %s: %w", lockPath, err)
	}

	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}

	for {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			return nil, err
		}

		var ol syscall.Overlapped
		r1, _, callErr := procLockFileEx.Call(
			f.Fd(),
			uintptr(lockfileExclusiveLock|lockfileFailImmediately),
			0,
			1,
			0,
			uintptr(unsafe.Pointer(&ol)),
		)
		runtime.KeepAlive(f)
		if r1 != 0 {
			return func() error {
				var uol syscall.Overlapped
				ur1, _, ucallErr := procUnlockFileEx.Call(
					f.Fd(),
					0,
					1,
					0,
					uintptr(unsafe.Pointer(&uol)),
				)
				runtime.KeepAlive(f)
				var unlockErr error
				if ur1 == 0 {
					unlockErr = fmt.Errorf("unlock %s: %w", lockPath, ucallErr)
				}
				closeErr := f.Close()
				return errors.Join(unlockErr, closeErr)
			}, nil
		}
		if !errors.Is(callErr, errLockViolation) {
			_ = f.Close()
			return nil, fmt.Errorf("lock %s: %w", lockPath, callErr)
		}

		if timeout <= 0 {
			_ = f.Close()
			return nil, fmt.Errorf("lock %s is busy", lockPath)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			_ = f.Close()
			return nil, fmt.Errorf("timed out acquiring lock %s after %s", lockPath, timeout)
		}
		sleep := lockPollInterval
		if sleep > remaining {
			sleep = remaining
		}
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			_ = f.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func renameAtomic(src, dst string) error {
	var err error
	delay := 5 * time.Millisecond
	for attempt := 0; attempt < windowsRenameMaxRetries; attempt++ {
		err = os.Rename(src, dst)
		if err == nil {
			return nil
		}
		if !errors.Is(err, errAccessDenied) && !errors.Is(err, errSharingViolation) && !errors.Is(err, errLockViolation) {
			return err
		}
		time.Sleep(delay)
		if delay < 25*time.Millisecond {
			delay += 5 * time.Millisecond
		}
	}
	return err
}

func syncDir(string) {}
