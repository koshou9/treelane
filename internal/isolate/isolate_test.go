package isolate

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/koshou9/treelane/internal/envmerge"
)

func TestSyncDeps(t *testing.T) {
	t.Run("invalid mode", func(t *testing.T) {
		_, err := SyncDeps(t.TempDir(), t.TempDir(), "bogus", nil)
		if err == nil {
			t.Fatal("expected error for unknown mode")
		}
	})

	t.Run("skip and same root", func(t *testing.T) {
		mainRoot := t.TempDir()
		wt := t.TempDir()
		mustWrite(t, filepath.Join(mainRoot, "node_modules", "pkg", "index.js"), "module.exports = 1\n")

		res, err := SyncDeps(mainRoot, wt, "skip", nil)
		if err != nil {
			t.Fatalf("skip failed: %v", err)
		}
		if len(res.Entries) != 0 {
			t.Fatalf("expected no entries on skip, got %+v", res.Entries)
		}
		if _, err := os.Lstat(filepath.Join(wt, "node_modules")); !os.IsNotExist(err) {
			t.Fatalf("expected node_modules absent on skip")
		}

		resSame, err := SyncDeps(mainRoot, mainRoot, "auto", nil)
		if err != nil {
			t.Fatalf("same root failed: %v", err)
		}
		if len(resSame.Entries) != 0 {
			t.Fatalf("expected no entries on same root, got %+v", resSame.Entries)
		}
	})

	t.Run("does not overwrite existing dst", func(t *testing.T) {
		mainRoot := t.TempDir()
		wt := t.TempDir()
		mustWrite(t, filepath.Join(mainRoot, "node_modules", "a.txt"), "main")
		mustWrite(t, filepath.Join(wt, "node_modules", "a.txt"), "worktree")

		res, err := SyncDeps(mainRoot, wt, "auto", []string{"vite"})
		if err != nil {
			t.Fatalf("SyncDeps failed: %v", err)
		}
		if len(res.Entries) != 1 || !res.Entries[0].Skipped || res.Entries[0].Reason != "already exists" {
			t.Fatalf("unexpected entries: %+v", res.Entries)
		}
		got, _ := os.ReadFile(filepath.Join(wt, "node_modules", "a.txt"))
		if string(got) != "worktree" {
			t.Fatalf("existing dst overwritten: got %q", string(got))
		}
	})

	t.Run("auto clones or copies cleanly", func(t *testing.T) {
		mainRoot := t.TempDir()
		wt := t.TempDir()
		mustWrite(t, filepath.Join(mainRoot, "node_modules", "pkg", "index.js"), "orig")
		mustWrite(t, filepath.Join(mainRoot, ".venv", "pyvenv.cfg"), "home = /usr/bin\n")

		res, err := SyncDeps(mainRoot, wt, "auto", []string{"vite"})
		if err != nil {
			t.Fatalf("SyncDeps auto failed: %v", err)
		}
		if len(res.Entries) != 2 {
			t.Fatalf("expected 2 entries, got %+v", res.Entries)
		}
		for _, e := range res.Entries {
			if e.Skipped || (e.Method != "clone" && e.Method != "copy" && e.Method != "symlink") {
				t.Fatalf("unexpected entry: %+v", e)
			}
		}
		got, err := os.ReadFile(filepath.Join(wt, "node_modules", "pkg", "index.js"))
		if err != nil || string(got) != "orig" {
			t.Fatalf("unexpected copied content: %q (%v)", string(got), err)
		}
		// Ensure mutating real clone/copy does not touch mainRoot.
		if res.Entries[0].Method == "clone" || res.Entries[0].Method == "copy" {
			mustWrite(t, filepath.Join(wt, "node_modules", "pkg", "index.js"), "mutated")
			orig, _ := os.ReadFile(filepath.Join(mainRoot, "node_modules", "pkg", "index.js"))
			if string(orig) != "orig" {
				t.Fatalf("mutation leaked to mainRoot: %q", string(orig))
			}
		}
		assertNoTmp(t, wt)
	})

	t.Run("symlink mode", func(t *testing.T) {
		mainRoot := t.TempDir()
		wt := t.TempDir()
		mustWrite(t, filepath.Join(mainRoot, "node_modules", "ok"), "yes")

		res, err := SyncDeps(mainRoot, wt, "symlink", nil)
		if err != nil {
			if isSymlinkPrivErr(err) {
				t.Skipf("symlink privilege unavailable on windows: %v", err)
			}
			t.Fatalf("SyncDeps symlink failed: %v", err)
		}
		if len(res.Entries) != 1 || res.Entries[0].Method != "symlink" {
			t.Fatalf("unexpected entries: %+v", res.Entries)
		}
		st, err := os.Lstat(filepath.Join(wt, "node_modules"))
		if err != nil || st.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected symlink, got mode=%v err=%v", st.Mode(), err)
		}
	})

	t.Run("copy mode", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("copy unsupported on windows")
		}
		mainRoot := t.TempDir()
		wt := t.TempDir()
		mustWrite(t, filepath.Join(mainRoot, "node_modules", "ok"), "copyme")

		res, err := SyncDeps(mainRoot, wt, "copy", nil)
		if err != nil {
			t.Fatalf("SyncDeps copy failed: %v", err)
		}
		if len(res.Entries) != 1 || res.Entries[0].Method != "copy" {
			t.Fatalf("unexpected entries: %+v", res.Entries)
		}
		st, err := os.Lstat(filepath.Join(wt, "node_modules"))
		if err != nil || st.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("expected real copy dir, got mode=%v err=%v", st.Mode(), err)
		}
		assertNoTmp(t, wt)
	})

	t.Run("symlinked source resolves real dir", func(t *testing.T) {
		realTarget := t.TempDir()
		realDeps := filepath.Join(realTarget, "real_nm")
		mustWrite(t, filepath.Join(realDeps, "pkg", "index.js"), "real-content")
		resolvedRealDeps, err := filepath.EvalSymlinks(realDeps)
		if err != nil {
			t.Fatalf("EvalSymlinks failed: %v", err)
		}

		mainRoot := t.TempDir()
		symlinkOrSkip(t, realDeps, filepath.Join(mainRoot, "node_modules"))

		// symlink mode points to resolved real dir
		wtSym := t.TempDir()
		resSym, err := SyncDeps(mainRoot, wtSym, "symlink", nil)
		if err != nil {
			t.Fatalf("SyncDeps symlink failed: %v", err)
		}
		if len(resSym.Entries) != 1 || resSym.Entries[0].Method != "symlink" {
			t.Fatalf("unexpected symlink entries: %+v", resSym.Entries)
		}
		linkTarget, err := os.Readlink(filepath.Join(wtSym, "node_modules"))
		if err != nil {
			t.Fatalf("readlink failed: %v", err)
		}
		if linkTarget != resolvedRealDeps {
			t.Fatalf("symlink target mismatch: got %q, want %q", linkTarget, resolvedRealDeps)
		}

		if runtime.GOOS == "windows" {
			return
		}
		// copy mode copies real directory contents instead of copying the symlink itself
		wtCopy := t.TempDir()
		resCopy, err := SyncDeps(mainRoot, wtCopy, "copy", nil)
		if err != nil {
			t.Fatalf("SyncDeps copy failed: %v", err)
		}
		if len(resCopy.Entries) != 1 || resCopy.Entries[0].Method != "copy" {
			t.Fatalf("unexpected copy entries: %+v", resCopy.Entries)
		}
		dstPath := filepath.Join(wtCopy, "node_modules")
		st, err := os.Lstat(dstPath)
		if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			t.Fatalf("expected real directory copy, got mode=%v err=%v", st.Mode(), err)
		}
		got, err := os.ReadFile(filepath.Join(dstPath, "pkg", "index.js"))
		if err != nil || string(got) != "real-content" {
			t.Fatalf("copied file mismatch: got %q (%v)", string(got), err)
		}
		mustWrite(t, filepath.Join(dstPath, "pkg", "index.js"), "mutated")
		orig, _ := os.ReadFile(filepath.Join(realDeps, "pkg", "index.js"))
		if string(orig) != "real-content" {
			t.Fatalf("mutation leaked to real target: %q", string(orig))
		}
		assertNoTmp(t, wtCopy)
	})

	t.Run("concurrent SyncDeps", func(t *testing.T) {
		mainRoot := t.TempDir()
		wt := t.TempDir()
		mustWrite(t, filepath.Join(mainRoot, "node_modules", "pkg", "index.js"), "ok")

		const workers = 8
		var wg sync.WaitGroup
		results := make([]DepsResult, workers)
		errs := make([]error, workers)
		for i := 0; i < workers; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i], errs[i] = SyncDepsContext(context.Background(), mainRoot, wt, "symlink", nil)
			}()
		}
		wg.Wait()

		created := 0
		skipped := 0
		for i := 0; i < workers; i++ {
			if errs[i] != nil {
				if isSymlinkPrivErr(errs[i]) {
					t.Skipf("symlink privilege unavailable on windows: %v", errs[i])
				}
				t.Fatalf("worker %d failed: %v", i, errs[i])
			}
			if len(results[i].Entries) != 1 {
				t.Fatalf("worker %d expected 1 entry, got %+v", i, results[i].Entries)
			}
			if results[i].Entries[0].Skipped {
				skipped++
			} else {
				created++
			}
		}
		if created != 1 || skipped != workers-1 {
			t.Fatalf("expected 1 created and %d skipped, got created=%d skipped=%d", workers-1, created, skipped)
		}
		assertNoTmp(t, wt)
	})
}

func TestValidateDepMode(t *testing.T) {
	for _, valid := range []string{"", " ", "auto", "AUTO", "clone", "symlink", "copy", "skip"} {
		if err := ValidateDepMode(valid); err != nil {
			t.Fatalf("ValidateDepMode(%q) unexpected error: %v", valid, err)
		}
	}
	for _, invalid := range []string{"hardlink", "bogus", "rm"} {
		if err := ValidateDepMode(invalid); err == nil {
			t.Fatalf("ValidateDepMode(%q) expected error", invalid)
		}
	}
}

func TestIsolateSQLite(t *testing.T) {
	mainRoot := t.TempDir()
	wt := t.TempDir()
	mustWrite(t, filepath.Join(mainRoot, "data", "app.db"), "db-bytes")
	mustWrite(t, filepath.Join(mainRoot, "data", "app.db-wal"), "wal-bytes")
	mustWrite(t, filepath.Join(mainRoot, "data", "app.db-shm"), "shm-bytes")
	mustWrite(t, filepath.Join(mainRoot, "existing.db"), "main-existing")
	mustWrite(t, filepath.Join(wt, "existing.db"), "wt-existing")

	res, err := IsolateSQLite(mainRoot, wt, []string{"data/app.db", "existing.db", "missing.db"})
	if err != nil {
		t.Fatalf("IsolateSQLite failed: %v", err)
	}
	if len(res) != 3 {
		t.Fatalf("expected 3 results, got %+v", res)
	}
	if !res[0].Copied || res[1].Copied || res[1].Reason != "already exists" || res[2].Copied || res[2].Reason != "source missing" {
		t.Fatalf("unexpected results: %+v", res)
	}

	for name, want := range map[string]string{
		"data/app.db":     "db-bytes",
		"data/app.db-wal": "wal-bytes",
		"existing.db":     "wt-existing",
	} {
		got, err := os.ReadFile(filepath.Join(wt, filepath.FromSlash(name)))
		if err != nil || string(got) != want {
			t.Fatalf("%s: got %q (%v), want %q", name, string(got), err, want)
		}
	}
	if _, err := os.Lstat(filepath.Join(wt, "data", "app.db-shm")); !os.IsNotExist(err) {
		t.Fatalf("expected data/app.db-shm not to be copied, got err=%v", err)
	}

	// Mutating worktree copy leaves mainRoot untouched.
	mustWrite(t, filepath.Join(wt, "data", "app.db"), "wt-mutated")
	orig, _ := os.ReadFile(filepath.Join(mainRoot, "data", "app.db"))
	if string(orig) != "db-bytes" {
		t.Fatalf("mainRoot DB mutated: %q", string(orig))
	}

	for _, bad := range []string{"../escape.db", "/abs/path.db", "sub/../../escape.db", ""} {
		if _, err := IsolateSQLite(mainRoot, wt, []string{bad}); err == nil {
			t.Fatalf("expected error for unsafe path %q", bad)
		}
	}
}

func TestIsolateSQLiteSafetyAndConcurrency(t *testing.T) {
	t.Run("rejects symlink escapes", func(t *testing.T) {
		outside := t.TempDir()
		secret := filepath.Join(outside, "secret.db")
		mustWrite(t, secret, "secret-data")

		// src itself symlinked outside mainRoot
		mainRoot := t.TempDir()
		wt := t.TempDir()
		symlinkOrSkip(t, secret, filepath.Join(mainRoot, "escape.db"))
		if _, err := IsolateSQLite(mainRoot, wt, []string{"escape.db"}); err == nil {
			t.Fatal("expected error for symlinked src escaping mainRoot")
		}

		// src parent dir symlinked outside mainRoot
		mainRoot2 := t.TempDir()
		symlinkOrSkip(t, outside, filepath.Join(mainRoot2, "data"))
		if _, err := IsolateSQLite(mainRoot2, wt, []string{"data/secret.db"}); err == nil {
			t.Fatal("expected error for symlinked src parent escaping mainRoot")
		}

		// dst parent dir symlinked outside worktreePath
		mainRoot3 := t.TempDir()
		wt3 := t.TempDir()
		mustWrite(t, filepath.Join(mainRoot3, "data", "app.db"), "ok")
		symlinkOrSkip(t, outside, filepath.Join(wt3, "data"))
		if _, err := IsolateSQLite(mainRoot3, wt3, []string{"data/app.db"}); err == nil {
			t.Fatal("expected error for symlinked dst parent escaping worktreePath")
		}
		if _, err := os.Lstat(filepath.Join(outside, "app.db")); !os.IsNotExist(err) {
			t.Fatal("db should not have been written outside worktree")
		}

		// dst itself symlinked outside worktreePath
		wt4 := t.TempDir()
		symlinkOrSkip(t, secret, filepath.Join(wt4, "app.db"))
		mustWrite(t, filepath.Join(mainRoot3, "app.db"), "ok")
		if _, err := IsolateSQLite(mainRoot3, wt4, []string{"app.db"}); err == nil {
			t.Fatal("expected error for symlinked dst escaping worktreePath")
		}
		if got, _ := os.ReadFile(secret); string(got) != "secret-data" {
			t.Fatalf("outside secret file modified: %q", string(got))
		}
	})

	t.Run("wal failure rolls back copied db", func(t *testing.T) {
		outside := t.TempDir()
		outsideWAL := filepath.Join(outside, "evil.db-wal")
		mustWrite(t, outsideWAL, "evil-wal")

		mainRoot := t.TempDir()
		wt := t.TempDir()
		mustWrite(t, filepath.Join(mainRoot, "data", "app.db"), "db-bytes")
		symlinkOrSkip(t, outsideWAL, filepath.Join(mainRoot, "data", "app.db-wal"))
		if _, err := IsolateSQLite(mainRoot, wt, []string{"data/app.db"}); err == nil {
			t.Fatal("expected error when -wal escapes mainRoot")
		}
		if _, err := os.Lstat(filepath.Join(wt, "data", "app.db")); !os.IsNotExist(err) {
			t.Fatal("expected newly copied dst db to be rolled back on -wal error")
		}

		if runtime.GOOS != "windows" && os.Geteuid() != 0 {
			mainRoot2 := t.TempDir()
			wt2 := t.TempDir()
			mustWrite(t, filepath.Join(mainRoot2, "data", "app.db"), "db-bytes")
			walPath := filepath.Join(mainRoot2, "data", "app.db-wal")
			mustWrite(t, walPath, "wal-bytes")
			if err := os.Chmod(walPath, 0o000); err != nil {
				t.Fatalf("chmod failed: %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(walPath, 0o600) })
			if _, err := IsolateSQLite(mainRoot2, wt2, []string{"data/app.db"}); err == nil {
				t.Fatal("expected error on unreadable -wal")
			}
			if _, err := os.Lstat(filepath.Join(wt2, "data", "app.db")); !os.IsNotExist(err) {
				t.Fatal("expected newly copied dst db to be rolled back on unreadable -wal")
			}
		}
	})

	t.Run("rejects stale pre-existing wal without db", func(t *testing.T) {
		mainRoot := t.TempDir()
		wt := t.TempDir()
		mustWrite(t, filepath.Join(mainRoot, "data", "app.db"), "fresh-db")
		mustWrite(t, filepath.Join(wt, "data", "app.db-wal"), "stale-wal")

		_, err := IsolateSQLite(mainRoot, wt, []string{"data/app.db"})
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "wal") {
			t.Fatalf("expected stale wal error, got %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(wt, "data", "app.db")); !os.IsNotExist(statErr) {
			t.Fatalf("expected destination db not to be created when stale wal exists, err=%v", statErr)
		}
		if got, _ := os.ReadFile(filepath.Join(wt, "data", "app.db-wal")); string(got) != "stale-wal" {
			t.Fatalf("stale wal unexpectedly modified: %q", string(got))
		}
	})

	t.Run("rejects non-regular file", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("mkfifo unavailable on windows")
		}
		mainRoot := t.TempDir()
		wt := t.TempDir()
		fifoPath := filepath.Join(mainRoot, "pipe.db")
		if out, err := exec.Command("mkfifo", fifoPath).CombinedOutput(); err != nil {
			t.Fatalf("mkfifo failed: %v: %s", err, strings.TrimSpace(string(out)))
		}
		if _, err := IsolateSQLite(mainRoot, wt, []string{"pipe.db"}); err == nil {
			t.Fatal("expected error for FIFO sqlite source")
		}

		// FIFO -wal is rejected and newly copied dst db is rolled back.
		mainRoot2 := t.TempDir()
		wt2 := t.TempDir()
		mustWrite(t, filepath.Join(mainRoot2, "app.db"), "db-bytes")
		walFIFO := filepath.Join(mainRoot2, "app.db-wal")
		if out, err := exec.Command("mkfifo", walFIFO).CombinedOutput(); err != nil {
			t.Fatalf("mkfifo wal failed: %v: %s", err, strings.TrimSpace(string(out)))
		}
		if _, err := IsolateSQLite(mainRoot2, wt2, []string{"app.db"}); err == nil {
			t.Fatal("expected error for FIFO sqlite -wal source")
		}
		if _, err := os.Lstat(filepath.Join(wt2, "app.db")); !os.IsNotExist(err) {
			t.Fatalf("expected copied dst db rolled back on FIFO -wal error, err=%v", err)
		}
	})

	t.Run("concurrent IsolateSQLiteContext", func(t *testing.T) {
		mainRoot := t.TempDir()
		wt := t.TempDir()
		mustWrite(t, filepath.Join(mainRoot, "data", "app.db"), "db-concurrent")
		mustWrite(t, filepath.Join(mainRoot, "data", "app.db-wal"), "wal-concurrent")

		const workers = 10
		var wg sync.WaitGroup
		results := make([][]SQLiteResult, workers)
		errs := make([]error, workers)
		for i := 0; i < workers; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i], errs[i] = IsolateSQLiteContext(context.Background(), mainRoot, wt, []string{"data/app.db"})
			}()
		}
		wg.Wait()

		copied := 0
		skipped := 0
		for i := 0; i < workers; i++ {
			if errs[i] != nil {
				t.Fatalf("worker %d failed: %v", i, errs[i])
			}
			if len(results[i]) != 1 {
				t.Fatalf("worker %d expected 1 result, got %+v", i, results[i])
			}
			if results[i][0].Copied {
				copied++
			} else if results[i][0].Reason == "already exists" {
				skipped++
			} else {
				t.Fatalf("worker %d unexpected result: %+v", i, results[i][0])
			}
		}
		if copied != 1 || skipped != workers-1 {
			t.Fatalf("expected 1 copied and %d already exists, got copied=%d skipped=%d", workers-1, copied, skipped)
		}
		got, err := os.ReadFile(filepath.Join(wt, "data", "app.db"))
		if err != nil || string(got) != "db-concurrent" {
			t.Fatalf("db mismatch: got %q (%v)", string(got), err)
		}
		gotWAL, err := os.ReadFile(filepath.Join(wt, "data", "app.db-wal"))
		if err != nil || string(gotWAL) != "wal-concurrent" {
			t.Fatalf("wal mismatch: got %q (%v)", string(gotWAL), err)
		}
		assertNoSQLiteTmp(t, filepath.Join(wt, "data"))
	})

	t.Run("canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := IsolateSQLiteContext(ctx, t.TempDir(), t.TempDir(), []string{"app.db"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func TestRewriteDatabaseURL(t *testing.T) {
	cases := []struct {
		raw  string
		db   string
		want string
		ok   bool
	}{
		{
			raw:  "postgres://user:p%40ss@127.0.0.1:5432/app?sslmode=disable&connect_timeout=5",
			db:   "app_feat_login",
			want: "postgres://user:p%40ss@127.0.0.1:5432/app_feat_login?sslmode=disable&connect_timeout=5",
			ok:   true,
		},
		{
			raw:  "postgresql://admin:secret@localhost:5433/main",
			db:   "repo_branch",
			want: "postgresql://admin:secret@localhost:5433/repo_branch",
			ok:   true,
		},
		{
			raw:  "mysql://root:pw@127.0.0.1:3306/prod?parseTime=true",
			db:   "prod_feat",
			want: "mysql://root:pw@127.0.0.1:3306/prod_feat?parseTime=true",
			ok:   true,
		},
		{raw: "sqlite://./data/app.db", db: "other", ok: false},
		{raw: "file:./dev.db", db: "other", ok: false},
		{raw: "postgres:///nohost", db: "other", ok: false},
		{raw: "postgres://u:p@localhost:5432/app", db: "", ok: false},
		{raw: "://bad-url", db: "other", ok: false},
	}

	for _, tc := range cases {
		got, ok := RewriteDatabaseURL(tc.raw, tc.db)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("RewriteDatabaseURL(%q, %q) = (%q, %v), want (%q, %v)", tc.raw, tc.db, got, ok, tc.want, tc.ok)
		}
	}
}

func TestFindBaseDatabaseURL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env.local")
	content := strings.Join([]string{
		"# user config",
		`DATABASE_URL="postgres://u:p@127.0.0.1:5432/base?sslmode=disable"`,
		envmerge.BeginMarker,
		"DATABASE_URL=postgres://wrong:wrong@127.0.0.1:5432/managed",
		envmerge.EndMarker,
		"OTHER=1",
	}, "\n") + "\n"
	mustWrite(t, path, content)

	if got := FindBaseDatabaseURL(path); got != "postgres://u:p@127.0.0.1:5432/base?sslmode=disable" {
		t.Fatalf("unexpected base URL: %q", got)
	}

	onlyManaged := filepath.Join(dir, ".env.managed")
	mustWrite(t, onlyManaged, envmerge.FormatBlock([]envmerge.KV{
		{Key: "DATABASE_URL", Value: "postgres://u:p@127.0.0.1:5432/inside"},
	}, "\n"))
	if got := FindBaseDatabaseURL(onlyManaged); got != "" {
		t.Fatalf("expected empty URL when only inside managed block, got %q", got)
	}

	if got := FindBaseDatabaseURL(filepath.Join(dir, "missing")); got != "" {
		t.Fatalf("expected empty URL for missing file, got %q", got)
	}

	cases := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "CRLF and export tab",
			content: "FOO=1\r\nexport\tDATABASE_URL='postgres://u:p@localhost:5432/crlf'\r\n",
			want:    "postgres://u:p@localhost:5432/crlf",
		},
		{
			name:    "double quoted with hash and escaped quote plus inline comment",
			content: "DATABASE_URL=\"postgres://u:p#1@localhost/db?k=\\\"v\\\"\" # comment\n",
			want:    "postgres://u:p#1@localhost/db?k=\"v\"",
		},
		{
			name:    "unquoted value with inline comment",
			content: "DATABASE_URL=postgres://u:p@localhost:5432/app   # trailing comment\n",
			want:    "postgres://u:p@localhost:5432/app",
		},
		{
			name:    "empty quoted override clears earlier value",
			content: "DATABASE_URL=postgres://u:p@localhost/first\nDATABASE_URL=\"\"\n",
			want:    "",
		},
		{
			name:    "empty single quoted override with comment clears earlier value",
			content: "DATABASE_URL=postgres://u:p@localhost/first\nDATABASE_URL='' # cleared\n",
			want:    "",
		},
		{
			name:    "empty unquoted override clears earlier value",
			content: "DATABASE_URL=postgres://u:p@localhost/first\nDATABASE_URL=\n",
			want:    "",
		},
		{
			name:    "unclosed begin marker returns empty",
			content: "DATABASE_URL=postgres://u:p@localhost/base\n" + envmerge.BeginMarker + "\nOTHER=1\n",
			want:    "",
		},
		{
			name:    "nested begin marker returns empty",
			content: envmerge.BeginMarker + "\n" + envmerge.BeginMarker + "\n" + envmerge.EndMarker + "\nDATABASE_URL=postgres://u:p@localhost/base\n",
			want:    "",
		},
		{
			name:    "orphan end marker returns empty",
			content: "DATABASE_URL=postgres://u:p@localhost/base\n" + envmerge.EndMarker + "\n",
			want:    "",
		},
		{
			name:    "out of order markers return empty",
			content: envmerge.EndMarker + "\nDATABASE_URL=postgres://u:p@localhost/base\n" + envmerge.BeginMarker + "\n",
			want:    "",
		},
		{
			name:    "duplicate managed blocks return empty",
			content: envmerge.FormatBlock([]envmerge.KV{{Key: "A", Value: "1"}}, "\n") + envmerge.FormatBlock([]envmerge.KV{{Key: "B", Value: "2"}}, "\n") + "DATABASE_URL=postgres://u:p@localhost/base\n",
			want:    "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), ".env.local")
			mustWrite(t, p, tc.content)
			if got := FindBaseDatabaseURL(p); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProvisionAndDropDBValidation(t *testing.T) {
	ctx := context.Background()
	for _, badName := range []string{"", "UPPER", "bad-name", "a;DROP TABLE x", strings.Repeat("a", 64)} {
		if err := ProvisionDB(ctx, "postgres://u:p@127.0.0.1:5432/app", badName); err == nil {
			t.Fatalf("ProvisionDB should reject %q", badName)
		}
		if err := DropDB(ctx, "mysql://u:p@127.0.0.1:3306/app", badName); err == nil {
			t.Fatalf("DropDB should reject %q", badName)
		}
	}

	secret := "ultra-secret-pw-9981"
	for _, badURL := range []string{
		"sqlite://dev.db",
		"http://example.com/db",
		"postgres://admin:" + secret + "@/nohost",
		"://admin:" + secret + "@bad-url",
	} {
		if err := ProvisionDB(ctx, badURL, "valid_db_1"); err == nil {
			t.Fatalf("ProvisionDB should reject URL %q", badURL)
		} else if strings.Contains(err.Error(), secret) {
			t.Fatalf("ProvisionDB leaked password in error: %v", err)
		}
		if err := DropDB(ctx, badURL, "valid_db_1"); err == nil {
			t.Fatalf("DropDB should reject URL %q", badURL)
		} else if strings.Contains(err.Error(), secret) {
			t.Fatalf("DropDB leaked password in error: %v", err)
		}
	}
}

func TestRunDBCommandWithFakeBinaries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sh fake binaries")
	}

	binDir := t.TempDir()
	capturePath := filepath.Join(t.TempDir(), "capture.json")
	versionLogPath := filepath.Join(t.TempDir(), "version.log")
	writeFakeBin := func(name string) {
		t.Helper()
		script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  printf 'called\n' >> "$VERSION_LOG_FILE"
  printf '%s\n' "${FAKE_VERSION:-mysql  Ver 8.0.36}"
  exit 0
fi
python3 - "$CAPTURE_FILE" "$0" "$@" <<'PY'
import json, os, sys
out_path = sys.argv[1]
data = {
    "bin": os.path.basename(sys.argv[2]),
    "args": sys.argv[3:],
    "env": {k: os.environ.get(k, "") for k in [
        "PGPASSWORD", "PGSSLMODE", "PGSSLROOTCERT", "PGSSLCERT", "PGSSLKEY", "PGCONNECT_TIMEOUT", "MYSQL_PWD"
    ]},
}
with open(out_path, "w") as f:
    json.dump(data, f)
PY
if [ -n "$FAKE_STDERR" ]; then
  printf '%s\n' "$FAKE_STDERR" >&2
fi
exit "${FAKE_EXIT:-0}"
`
		p := filepath.Join(binDir, name)
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", name, err)
		}
	}
	writeFakeBin("createdb")
	writeFakeBin("dropdb")
	writeFakeBin("mysql")

	type captured struct {
		Bin  string            `json:"bin"`
		Args []string          `json:"args"`
		Env  map[string]string `json:"env"`
	}
	readCap := func(t *testing.T) captured {
		t.Helper()
		raw, err := os.ReadFile(capturePath)
		if err != nil {
			t.Fatalf("read capture: %v", err)
		}
		var c captured
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatalf("unmarshal capture: %v", err)
		}
		return c
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CAPTURE_FILE", capturePath)
	t.Setenv("VERSION_LOG_FILE", versionLogPath)
	t.Setenv("PGSSLMODE", "stale-mode")
	t.Setenv("FAKE_EXIT", "0")
	t.Setenv("FAKE_STDERR", "")
	t.Setenv("FAKE_VERSION", "mysql  Ver 8.0.36")

	ctx := context.Background()
	pgURL := "postgres://pguser:pg%40secret@127.0.0.1:5433/app?sslmode=require&sslrootcert=/ca.pem&sslcert=/c.pem&sslkey=/k.pem&connect_timeout=7"
	if err := ProvisionDB(ctx, pgURL, "app_lane_1"); err != nil {
		t.Fatalf("ProvisionDB postgres failed: %v", err)
	}
	c := readCap(t)
	wantPGArgs := []string{"-w", "-h", "127.0.0.1", "-p", "5433", "-U", "pguser", "app_lane_1"}
	if c.Bin != "createdb" || !slices.Equal(c.Args, wantPGArgs) {
		t.Fatalf("createdb call mismatch: got %s %v, want %v", c.Bin, c.Args, wantPGArgs)
	}
	if strings.Contains(strings.Join(c.Args, " "), "pg@secret") {
		t.Fatalf("password leaked into argv: %v", c.Args)
	}
	if c.Env["PGPASSWORD"] != "pg@secret" || c.Env["PGSSLMODE"] != "require" ||
		c.Env["PGSSLROOTCERT"] != "/ca.pem" || c.Env["PGSSLCERT"] != "/c.pem" ||
		c.Env["PGSSLKEY"] != "/k.pem" || c.Env["PGCONNECT_TIMEOUT"] != "7" {
		t.Fatalf("unexpected postgres env: %+v", c.Env)
	}

	// Postgres "database \"<name>\" already exists" is idempotent success.
	t.Setenv("FAKE_EXIT", "1")
	t.Setenv("FAKE_STDERR", `createdb: error: database creation failed: ERROR:  database "app_lane_1" already exists`)
	if err := ProvisionDB(ctx, pgURL, "app_lane_1"); err != nil {
		t.Fatalf("expected idempotent success on exact database already exists, got: %v", err)
	}

	// Unrelated "already exists" errors still fail.
	for _, unrelated := range []string{
		`createdb: error: database creation failed: ERROR:  database "other_db" already exists`,
		`createdb: error: ERROR:  role "pguser" already exists`,
	} {
		t.Setenv("FAKE_STDERR", unrelated)
		if err := ProvisionDB(ctx, pgURL, "app_lane_1"); err == nil {
			t.Fatalf("expected failure for unrelated already exists message %q", unrelated)
		}
	}

	// Other Postgres failures still return error.
	t.Setenv("FAKE_STDERR", "connection refused")
	if err := ProvisionDB(ctx, pgURL, "app_lane_1"); err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("expected failure with stderr, got: %v", err)
	}

	t.Setenv("FAKE_EXIT", "0")
	t.Setenv("FAKE_STDERR", "")
	if err := DropDB(ctx, pgURL, "app_lane_1"); err != nil {
		t.Fatalf("DropDB postgres failed: %v", err)
	}
	c = readCap(t)
	wantDropArgs := []string{"--if-exists", "-w", "-h", "127.0.0.1", "-p", "5433", "-U", "pguser", "app_lane_1"}
	if c.Bin != "dropdb" || !slices.Equal(c.Args, wantDropArgs) {
		t.Fatalf("dropdb call mismatch: got %s %v, want %v", c.Bin, c.Args, wantDropArgs)
	}

	// MySQL with port uses --protocol=TCP and maps ssl-mode.
	mysqlURL := "mysql://myuser:mysecret@localhost:3307/app?ssl-mode=REQUIRED"
	if err := ProvisionDB(ctx, mysqlURL, "app_lane_1"); err != nil {
		t.Fatalf("ProvisionDB mysql failed: %v", err)
	}
	c = readCap(t)
	wantMyArgs := []string{"-h", "localhost", "--protocol=TCP", "-P", "3307", "--ssl-mode=REQUIRED", "-u", "myuser", "-e", "CREATE DATABASE IF NOT EXISTS `app_lane_1`;"}
	if c.Bin != "mysql" || !slices.Equal(c.Args, wantMyArgs) {
		t.Fatalf("mysql call mismatch: got %s %v, want %v", c.Bin, c.Args, wantMyArgs)
	}
	if strings.Contains(strings.Join(c.Args, " "), "mysecret") {
		t.Fatalf("mysql password leaked into argv: %v", c.Args)
	}
	if c.Env["MYSQL_PWD"] != "mysecret" {
		t.Fatalf("expected MYSQL_PWD=mysecret, got %+v", c.Env)
	}

	// MySQL without port omits --protocol=TCP and does not call --version when ssl-mode is absent.
	_ = os.Remove(versionLogPath)
	if err := DropDB(ctx, "mysql://myuser:mysecret@localhost/app", "app_lane_1"); err != nil {
		t.Fatalf("DropDB mysql failed: %v", err)
	}
	c = readCap(t)
	if slices.Contains(c.Args, "--protocol=TCP") {
		t.Fatalf("did not expect --protocol=TCP without port: %v", c.Args)
	}
	if _, err := os.Stat(versionLogPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no mysql --version call when ssl-mode is absent, err=%v", err)
	}

	// MariaDB ssl-mode flag mapping.
	t.Setenv("FAKE_VERSION", "mysql  Ver 15.1 Distrib 10.11.6-MariaDB, for debian-linux-gnu")
	mariaCases := []struct {
		sslMode  string
		wantArgs []string
	}{
		{sslMode: "disabled", wantArgs: []string{"-h", "localhost", "--skip-ssl", "-u", "myuser", "-e", "CREATE DATABASE IF NOT EXISTS `app_lane_1`;"}},
		{sslMode: "required", wantArgs: []string{"-h", "localhost", "--ssl", "-u", "myuser", "-e", "CREATE DATABASE IF NOT EXISTS `app_lane_1`;"}},
		{sslMode: "verify_ca", wantArgs: []string{"-h", "localhost", "--ssl", "--ssl-verify-server-cert", "-u", "myuser", "-e", "CREATE DATABASE IF NOT EXISTS `app_lane_1`;"}},
		{sslMode: "verify_identity", wantArgs: []string{"-h", "localhost", "--ssl", "--ssl-verify-server-cert", "-u", "myuser", "-e", "CREATE DATABASE IF NOT EXISTS `app_lane_1`;"}},
		{sslMode: "preferred", wantArgs: []string{"-h", "localhost", "-u", "myuser", "-e", "CREATE DATABASE IF NOT EXISTS `app_lane_1`;"}},
		{sslMode: "custom_mode", wantArgs: []string{"-h", "localhost", "--ssl-mode=custom_mode", "-u", "myuser", "-e", "CREATE DATABASE IF NOT EXISTS `app_lane_1`;"}},
	}
	for _, tc := range mariaCases {
		t.Run("mariadb ssl-mode="+tc.sslMode, func(t *testing.T) {
			_ = os.Remove(versionLogPath)
			u := "mysql://myuser:mysecret@localhost/app?ssl-mode=" + tc.sslMode
			if err := ProvisionDB(ctx, u, "app_lane_1"); err != nil {
				t.Fatalf("ProvisionDB mariadb %s failed: %v", tc.sslMode, err)
			}
			got := readCap(t)
			if !slices.Equal(got.Args, tc.wantArgs) {
				t.Fatalf("mariadb ssl-mode=%s args mismatch: got %v, want %v", tc.sslMode, got.Args, tc.wantArgs)
			}
			if _, err := os.Stat(versionLogPath); err != nil {
				t.Fatalf("expected mysql --version to be called for ssl-mode=%s: %v", tc.sslMode, err)
			}
		})
	}
}

func TestMergeEnvCaseSensitivity(t *testing.T) {
	base := []string{"PGSSLMODE=prefer", "PgPassword=old", "KEEP=1"}
	overrides := map[string]string{"pgsslmode": "require", "PGPASSWORD": "new"}

	gotCI := mergeEnvForOS(base, overrides, true)
	if slices.Contains(gotCI, "PGSSLMODE=prefer") || slices.Contains(gotCI, "PgPassword=old") {
		t.Fatalf("expected case-insensitive replacement, got %v", gotCI)
	}
	if !slices.Contains(gotCI, "KEEP=1") || !slices.Contains(gotCI, "pgsslmode=require") || !slices.Contains(gotCI, "PGPASSWORD=new") {
		t.Fatalf("missing expected entries in case-insensitive merge: %v", gotCI)
	}

	gotCS := mergeEnvForOS(base, overrides, false)
	if !slices.Contains(gotCS, "PGSSLMODE=prefer") || !slices.Contains(gotCS, "PgPassword=old") {
		t.Fatalf("expected case-sensitive merge to preserve differing case keys, got %v", gotCS)
	}
	if !slices.Contains(gotCS, "pgsslmode=require") || !slices.Contains(gotCS, "PGPASSWORD=new") {
		t.Fatalf("expected overrides appended in case-sensitive merge, got %v", gotCS)
	}
}

func isSymlinkPrivErr(err error) bool {
	if runtime.GOOS != "windows" || err == nil {
		return false
	}
	return errors.Is(err, os.ErrPermission) ||
		errors.Is(err, syscall.Errno(1314)) ||
		strings.Contains(strings.ToLower(err.Error()), "privilege")
}

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if isSymlinkPrivErr(err) {
			t.Skipf("symlink privilege unavailable on windows: %v", err)
		}
		t.Fatalf("symlink failed: %v", err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func assertNoTmp(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".treelane-tmp-") {
			t.Fatalf("leftover temp entry: %s", e.Name())
		}
	}
}

func assertNoSQLiteTmp(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".treelane-sqlite-") {
			t.Fatalf("leftover sqlite temp entry: %s", e.Name())
		}
	}
}
