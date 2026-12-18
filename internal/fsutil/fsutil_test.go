package fsutil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestCanonicalPath(t *testing.T) {
	t.Run("rejects empty and whitespace", func(t *testing.T) {
		for _, in := range []string{"", "   ", "\t\n"} {
			if _, err := CanonicalPath(in); err == nil {
				t.Fatalf("CanonicalPath(%q) expected error, got nil", in)
			}
		}
	})

	t.Run("resolves deleted leaf under symlinked dir", func(t *testing.T) {
		base := t.TempDir()
		realDir := filepath.Join(base, "real")
		if err := os.MkdirAll(realDir, 0o755); err != nil {
			t.Fatalf("mkdir real: %v", err)
		}
		linkDir := filepath.Join(base, "link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlink creation unavailable: %v", err)
			}
			t.Fatalf("symlink: %v", err)
		}

		realResolved, err := CanonicalPath(realDir)
		if err != nil {
			t.Fatalf("CanonicalPath(realDir): %v", err)
		}

		wt := filepath.Join(linkDir, "wt", "nested")
		want := filepath.Join(realResolved, "wt", "nested")
		got, err := CanonicalPath(wt)
		if err != nil {
			t.Fatalf("CanonicalPath(missing under symlink): %v", err)
		}
		if got != want {
			t.Fatalf("CanonicalPath(%q) = %q, want %q", wt, got, want)
		}

		// Also verify a directory that existed and was later deleted matches its earlier canonical form.
		ephemeral := filepath.Join(linkDir, "ephemeral")
		if err := os.Mkdir(ephemeral, 0o755); err != nil {
			t.Fatalf("mkdir ephemeral: %v", err)
		}
		before, err := CanonicalPath(ephemeral)
		if err != nil {
			t.Fatalf("CanonicalPath(before delete): %v", err)
		}
		if err := os.Remove(ephemeral); err != nil {
			t.Fatalf("remove ephemeral: %v", err)
		}
		after, err := CanonicalPath(ephemeral)
		if err != nil {
			t.Fatalf("CanonicalPath(after delete): %v", err)
		}
		if after != before {
			t.Fatalf("CanonicalPath after delete = %q, want %q", after, before)
		}
	})

	t.Run("returns error on symlink loop", func(t *testing.T) {
		base := t.TempDir()
		loopA := filepath.Join(base, "a")
		loopB := filepath.Join(base, "b")
		if err := os.Symlink(loopB, loopA); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlink creation unavailable: %v", err)
			}
			t.Fatalf("symlink a->b: %v", err)
		}
		if err := os.Symlink(loopA, loopB); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlink creation unavailable: %v", err)
			}
			t.Fatalf("symlink b->a: %v", err)
		}
		if _, err := CanonicalPath(loopA); err == nil {
			t.Fatalf("CanonicalPath(loopA) expected error, got nil")
		}
		if _, err := CanonicalPath(filepath.Join(loopA, "missing-leaf")); err == nil {
			t.Fatalf("CanonicalPath(loopA/missing-leaf) expected error, got nil")
		}
	})
}

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "sub", "data.json")

	if err := WriteFileAtomic(target, []byte("first\n"), 0o600); err != nil {
		t.Fatalf("WriteFileAtomic create: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(got) != "first\n" {
		t.Fatalf("got %q, want %q", string(got), "first\n")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		if err != nil {
			t.Fatalf("stat target: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("perm = %o, want 0600", perm)
		}
	}

	if err := WriteFileAtomic(target, []byte("second\n"), 0o640); err != nil {
		t.Fatalf("WriteFileAtomic overwrite: %v", err)
	}
	got, err = os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target after overwrite: %v", err)
	}
	if string(got) != "second\n" {
		t.Fatalf("got %q, want %q", string(got), "second\n")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		if err != nil {
			t.Fatalf("stat target after overwrite: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o640 {
			t.Fatalf("perm after overwrite = %o, want 0640", perm)
		}
	}

	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("unexpected leftover temp files: %v", entries)
	}
}

func TestSafeChromeDir(t *testing.T) {
	stateDir := t.TempDir()
	got, ok := SafeChromeDir(stateDir, "app-feat-1")
	if !ok {
		t.Fatalf("SafeChromeDir valid slug returned false")
	}
	want := filepath.Join(stateDir, "chrome", "app-feat-1")
	if got != want {
		t.Fatalf("SafeChromeDir = %q, want %q", got, want)
	}

	invalid := []struct {
		stateDir string
		slug     string
	}{
		{"", "ok"},
		{"   ", "ok"},
		{stateDir, ""},
		{stateDir, "."},
		{stateDir, ".."},
		{stateDir, "../escape"},
		{stateDir, "a..b"},
		{stateDir, "a/b"},
		{stateDir, `a\b`},
		{stateDir, "a\x00b"},
		{stateDir, " leading"},
	}
	for _, tc := range invalid {
		if got, ok := SafeChromeDir(tc.stateDir, tc.slug); ok {
			t.Fatalf("SafeChromeDir(%q, %q) = (%q, true), want false", tc.stateDir, tc.slug, got)
		}
	}
}

func TestRemoveSafeChromeDir(t *testing.T) {
	stateDir := t.TempDir()
	chromeBase := filepath.Join(stateDir, "chrome")
	if err := os.MkdirAll(chromeBase, 0o700); err != nil {
		t.Fatalf("mkdir chromeBase: %v", err)
	}

	// Removes real directory.
	realDir := filepath.Join(chromeBase, "app-real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatalf("mkdir realDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "profile"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	removed, err := RemoveSafeChromeDir(stateDir, "app-real")
	if err != nil || !removed {
		t.Fatalf("RemoveSafeChromeDir(real) = (%v, %v), want (true, nil)", removed, err)
	}
	if _, err := os.Lstat(realDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected realDir to be removed, lstat err = %v", err)
	}

	// Ignores missing directory.
	removed, err = RemoveSafeChromeDir(stateDir, "does-not-exist")
	if err != nil || removed {
		t.Fatalf("RemoveSafeChromeDir(missing) = (%v, %v), want (false, nil)", removed, err)
	}

	// Refuses traversal slug.
	removed, err = RemoveSafeChromeDir(stateDir, "../escape")
	if err != nil || removed {
		t.Fatalf("RemoveSafeChromeDir(traversal) = (%v, %v), want (false, nil)", removed, err)
	}

	// Refuses regular file.
	regFile := filepath.Join(chromeBase, "not-a-dir")
	if err := os.WriteFile(regFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write regFile: %v", err)
	}
	removed, err = RemoveSafeChromeDir(stateDir, "not-a-dir")
	if err != nil || removed {
		t.Fatalf("RemoveSafeChromeDir(file) = (%v, %v), want (false, nil)", removed, err)
	}
	if _, err := os.Lstat(regFile); err != nil {
		t.Fatalf("regFile should remain intact: %v", err)
	}

	// Refuses symlink and keeps target intact.
	outside := filepath.Join(t.TempDir(), "keep-me")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	linkPath := filepath.Join(chromeBase, "sym-lane")
	if err := os.Symlink(outside, linkPath); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable: %v", err)
		}
		t.Fatalf("symlink: %v", err)
	}
	removed, err = RemoveSafeChromeDir(stateDir, "sym-lane")
	if err != nil || removed {
		t.Fatalf("RemoveSafeChromeDir(symlink) = (%v, %v), want (false, nil)", removed, err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("symlink target should remain intact: %v", err)
	}
	if _, err := os.Lstat(linkPath); err != nil {
		t.Fatalf("symlink entry should remain intact: %v", err)
	}
}

func TestTempLockPath(t *testing.T) {
	a := TempLockPath("treelane", "key-a")
	b := TempLockPath("treelane", "key-b")
	a2 := TempLockPath("treelane", "key-a")
	if a != a2 {
		t.Fatalf("TempLockPath not deterministic: %q != %q", a, a2)
	}
	if a == b {
		t.Fatalf("TempLockPath collided for distinct keys: %q", a)
	}
	if !strings.HasPrefix(filepath.Base(a), "treelane-") || !strings.HasSuffix(a, ".lock") {
		t.Fatalf("unexpected TempLockPath format: %q", a)
	}
	wantDir := filepath.Clean(os.TempDir())
	if runtime.GOOS != "windows" {
		wantDir = filepath.Join(os.TempDir(), fmt.Sprintf("treelane-locks-%d", os.Getuid()))
	}
	if filepath.Dir(a) != wantDir {
		t.Fatalf("TempLockPath dir = %q, want %q", filepath.Dir(a), wantDir)
	}
}

func TestAcquireFileLockUnixSecurity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix-only test")
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	linkLock := filepath.Join(dir, "planted.lock")
	if err := os.Symlink(target, linkLock); err != nil {
		t.Fatalf("symlink lock: %v", err)
	}
	if _, err := AcquireFileLock(context.Background(), linkLock, 0); err == nil {
		t.Fatalf("AcquireFileLock followed symlink lockfile")
	}

	// Ensure TempLockPath directory is created with 0700 and owned by current uid.
	uniqueKey := fmt.Sprintf("fsutil-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	tempLock := TempLockPath("treelane-test", uniqueKey)
	t.Cleanup(func() { _ = os.Remove(tempLock) })
	unlock, err := AcquireFileLock(context.Background(), tempLock, time.Second)
	if err != nil {
		t.Fatalf("AcquireFileLock(TempLockPath): %v", err)
	}
	if err := unlock(); err != nil {
		t.Fatalf("unlock(TempLockPath): %v", err)
	}
	info, err := os.Lstat(filepath.Dir(tempLock))
	if err != nil {
		t.Fatalf("lstat tempLockDir: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		t.Fatalf("tempLockDir is not a real directory: mode=%v", info.Mode())
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("tempLockDir perm = %o, want 0700", perm)
	}
}

func TestAcquireFileLockContracts(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "nested", "test.lock")

	unlock, err := AcquireFileLock(context.Background(), lockPath, time.Second)
	if err != nil {
		t.Fatalf("initial AcquireFileLock failed: %v", err)
	}
	defer func() {
		if unlock != nil {
			_ = unlock()
		}
	}()

	t.Run("non-blocking timeout <= 0", func(t *testing.T) {
		start := time.Now()
		if _, err := AcquireFileLock(context.Background(), lockPath, 0); err == nil {
			t.Fatalf("expected immediate error with timeout=0")
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Fatalf("timeout=0 blocked too long: %v", elapsed)
		}
		if _, err := AcquireFileLock(context.Background(), lockPath, -time.Second); err == nil {
			t.Fatalf("expected immediate error with negative timeout")
		}
	})

	t.Run("timeout expires", func(t *testing.T) {
		start := time.Now()
		if _, err := AcquireFileLock(context.Background(), lockPath, 60*time.Millisecond); err == nil {
			t.Fatalf("expected timeout error")
		}
		if elapsed := time.Since(start); elapsed < 45*time.Millisecond {
			t.Fatalf("timed out too fast: %v", elapsed)
		}
	})

	t.Run("context cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()
		start := time.Now()
		_, err := AcquireFileLock(ctx, lockPath, 5*time.Second)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got err %v, want context.Canceled", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("cancel took too long: %v", elapsed)
		}
	})

	if err := unlock(); err != nil {
		t.Fatalf("unlock failed: %v", err)
	}
	unlock = nil

	if err := WithFileLock(context.Background(), lockPath, 200*time.Millisecond, func() error {
		return nil
	}); err != nil {
		t.Fatalf("WithFileLock after unlock failed: %v", err)
	}
}
