package isolate

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/treelane/treelane/internal/envmerge"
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
		"data/app.db-shm": "shm-bytes",
		"existing.db":     "wt-existing",
	} {
		got, err := os.ReadFile(filepath.Join(wt, filepath.FromSlash(name)))
		if err != nil || string(got) != want {
			t.Fatalf("%s: got %q (%v), want %q", name, string(got), err, want)
		}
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

	for _, badURL := range []string{"sqlite://dev.db", "http://example.com/db", "postgres:///nohost"} {
		if err := ProvisionDB(ctx, badURL, "valid_db_1"); err == nil {
			t.Fatalf("ProvisionDB should reject URL %q", badURL)
		}
		if err := DropDB(ctx, badURL, "valid_db_1"); err == nil {
			t.Fatalf("DropDB should reject URL %q", badURL)
		}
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
