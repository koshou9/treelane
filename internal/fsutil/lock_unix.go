//go:build !windows

package fsutil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func tempLockDir() string {
	return filepath.Join(os.TempDir(), fmt.Sprintf("treelane-locks-%d", os.Getuid()))
}

func verifyTempLockDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("stat lock directory %s: %w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("lock directory %s must not be a symlink", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("lock directory %s is not a directory", dir)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("lock directory %s: unable to verify owner", dir)
	}
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("lock directory %s owned by uid %d, want %d", dir, st.Uid, os.Getuid())
	}
	return nil
}

// AcquireFileLock obtains an exclusive advisory lock using flock(2) with a
// non-blocking retry loop honoring ctx and timeout. A timeout <= 0 attempts
// acquisition once and fails immediately if contended. The lockfile is never
// unlinked on unlock so concurrent callers always lock the same inode.
func AcquireFileLock(ctx context.Context, lockPath string, timeout time.Duration) (func() error, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir := filepath.Dir(lockPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create lock directory: %w", err)
	}
	if filepath.Clean(dir) == filepath.Clean(tempLockDir()) {
		if err := verifyTempLockDir(dir); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lockfile %s: %w", lockPath, err)
	}

	unlock, err := acquireFileLockLoop(ctx, lockPath, timeout, func() (func() error, bool, error) {
		for {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if err == nil {
				return func() error {
					unlockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
					closeErr := f.Close()
					return errors.Join(unlockErr, closeErr)
				}, false, nil
			}
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
				return nil, true, err
			}
			return nil, false, fmt.Errorf("lock %s: %w", lockPath, err)
		}
	})
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return unlock, nil
}

func renameAtomic(src, dst string) error {
	return os.Rename(src, dst)
}

func syncDir(dir string) {
	// Best-effort directory fsync for rename durability on POSIX filesystems.
	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}
}
