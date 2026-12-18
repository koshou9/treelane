package fsutil

import (
	"context"
	"errors"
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
	if filepath.Dir(a) != filepath.Clean(os.TempDir()) {
		t.Fatalf("TempLockPath dir = %q, want %q", filepath.Dir(a), filepath.Clean(os.TempDir()))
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
