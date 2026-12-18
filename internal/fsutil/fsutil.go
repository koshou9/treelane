// Package fsutil provides small, dependency-free filesystem and locking helpers
// shared across treelane packages.
package fsutil

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const lockPollInterval = 15 * time.Millisecond

// CanonicalPath returns a cleaned absolute path with symlinks resolved.
// When the leaf path (or trailing segments) does not exist, it resolves the
// deepest existing ancestor and re-joins the missing suffix segments.
func CanonicalPath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("path must not be empty")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve absolute path %q: %w", p, err)
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("resolve symlinks %q: %w", abs, err)
	}

	cur := abs
	var suffix []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			slices.Reverse(suffix)
			parts := make([]string, 0, len(suffix)+1)
			parts = append(parts, resolved)
			parts = append(parts, suffix...)
			return filepath.Clean(filepath.Join(parts...)), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("resolve symlinks %q: %w", cur, err)
		}
	}
	return abs, nil
}

// WriteFileAtomic writes data to path via a temp file in the same directory,
// preserving perm, syncing before rename, retrying transient Windows sharing
// violations, and performing a best-effort parent directory fsync on Unix.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}

	pattern := fmt.Sprintf(".%s-*.tmp", filepath.Base(path))
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := renameAtomic(tmpName, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	committed = true
	syncDir(dir)
	return nil
}

// SafeChromeDir returns <stateDir>/chrome/<slug> when stateDir is non-empty
// and slug is a single safe path segment strictly inside <stateDir>/chrome.
func SafeChromeDir(stateDir, slug string) (string, bool) {
	if strings.TrimSpace(stateDir) == "" {
		return "", false
	}
	if slug == "" || strings.TrimSpace(slug) != slug {
		return "", false
	}
	if slug == "." || strings.Contains(slug, "..") || strings.ContainsAny(slug, `/\`+"\x00") {
		return "", false
	}

	base := filepath.Clean(filepath.Join(stateDir, "chrome"))
	target := filepath.Clean(filepath.Join(base, slug))
	rel, err := filepath.Rel(base, target)
	if err != nil || rel != slug || rel == "." || rel == ".." || filepath.IsAbs(rel) {
		return "", false
	}
	if strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.Dir(target) != base {
		return "", false
	}
	return target, true
}

// RemoveSafeChromeDir removes <stateDir>/chrome/<slug> only when slug passes
// SafeChromeDir and the target is an existing non-symlink directory.
func RemoveSafeChromeDir(stateDir, slug string) (bool, error) {
	dir, ok := SafeChromeDir(stateDir, slug)
	if !ok {
		return false, nil
	}
	info, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("stat chrome dir %s: %w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, nil
	}
	if err := os.RemoveAll(dir); err != nil {
		return false, fmt.Errorf("remove chrome dir %s: %w", dir, err)
	}
	return true, nil
}

// TempLockPath returns a deterministic lockfile path for prefix and key inside
// the platform temp lock directory (a per-UID 0700 directory on Unix, os.TempDir() on Windows).
func TempLockPath(prefix, key string) string {
	cleanPrefix := strings.TrimSpace(prefix)
	if cleanPrefix == "" {
		cleanPrefix = "treelane"
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(tempLockDir(), cleanPrefix+"-"+hex.EncodeToString(sum[:8])+".lock")
}

func acquireFileLockLoop(
	ctx context.Context,
	lockPath string,
	timeout time.Duration,
	tryAcquire func() (func() error, bool, error),
) (func() error, error) {
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		unlock, retry, err := tryAcquire()
		if err == nil {
			return unlock, nil
		}
		if !retry {
			return nil, err
		}
		if timeout <= 0 {
			return nil, fmt.Errorf("lock %s is busy", lockPath)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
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
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// WithFileLock acquires an exclusive advisory lock at lockPath, runs fn,
// and joins any unlock error with fn's returned error.
func WithFileLock(ctx context.Context, lockPath string, timeout time.Duration, fn func() error) (retErr error) {
	if fn == nil {
		return errors.New("lock callback must not be nil")
	}
	unlock, err := AcquireFileLock(ctx, lockPath, timeout)
	if err != nil {
		return err
	}
	defer func() {
		retErr = errors.Join(retErr, unlock())
	}()
	return fn()
}
