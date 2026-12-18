package envmerge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestFormatBlock(t *testing.T) {
	vars := []KV{
		{Key: "PORT", Value: "4100"},
		{Key: "TREELANE_URL", Value: "http://feat.app.localhost"},
	}

	gotLF := FormatBlock(vars, "")
	wantLF := BeginMarker + "\nPORT=4100\nTREELANE_URL=http://feat.app.localhost\n" + EndMarker + "\n"
	if gotLF != wantLF {
		t.Fatalf("FormatBlock empty eol:\ngot:  %q\nwant: %q", gotLF, wantLF)
	}

	gotCRLF := FormatBlock(vars, "\r\n")
	wantCRLF := BeginMarker + "\r\nPORT=4100\r\nTREELANE_URL=http://feat.app.localhost\r\n" + EndMarker + "\r\n"
	if gotCRLF != wantCRLF {
		t.Fatalf("FormatBlock CRLF:\ngot:  %q\nwant: %q", gotCRLF, wantCRLF)
	}
}

func TestMergeVarsCreatesMissingFileWith0600(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "sub", ".env.local")
	vars := []KV{
		{Key: "PORT", Value: "4200"},
		{Key: "TREELANE_DB_NAME", Value: "app_feat"},
	}

	if err := MergeVars(path, vars); err != nil {
		t.Fatalf("MergeVars failed: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat failed: %v", err)
	}
	if runtime.GOOS != "windows" {
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("expected perm 0600, got %04o", got)
		}
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	want := FormatBlock(vars, "\n")
	if string(data) != want {
		t.Fatalf("content mismatch:\ngot:  %q\nwant: %q", string(data), want)
	}

	assertNoTempFiles(t, filepath.Dir(path))
}

func TestMergeVarsTenIterationsByteExactPreservation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env.local")

	prefix := strings.Join([]string{
		"# Primary application secrets — DO NOT COMMIT",
		"OPENAI_API_KEY=sk-live-secret-998877665544332211==",
		"",
		"# Database credentials with special characters",
		"DATABASE_URL=\"postgres://admin:p@ss=w0rd!@127.0.0.1:5432/prod?sslmode=require\"",
		"EMPTY_LINE_BELOW=",
		"",
		"  # Indented comment preserved exactly",
		"FEATURE_FLAG=true  # trailing comment",
		"",
	}, "\n") + "\n"

	suffix := strings.Join([]string{
		"",
		"# Post-block user override (no trailing newline at EOF)",
		"CUSTOM_TOKEN=\"abc+def/ghi=123\"",
	}, "\n")

	initial := prefix + FormatBlock([]KV{{Key: "PORT", Value: "4100"}}, "\n") + suffix
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatalf("seed write failed: %v", err)
	}

	for i := 0; i < 10; i++ {
		vars := []KV{
			{Key: "PORT", Value: fmt.Sprintf("%d", 4100+i*10)},
			{Key: "TREELANE_URL", Value: fmt.Sprintf("http://lane-%d.demo.localhost", i)},
			{Key: "TREELANE_ITER", Value: fmt.Sprintf("%d", i)},
		}
		if err := MergeVars(path, vars); err != nil {
			t.Fatalf("iteration %d MergeVars failed: %v", i, err)
		}

		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("iteration %d read failed: %v", i, err)
		}
		want := prefix + FormatBlock(vars, "\n") + suffix
		if !bytes.Equal(got, []byte(want)) {
			t.Fatalf("iteration %d byte mismatch:\ngot:  %q\nwant: %q", i, string(got), want)
		}

		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("iteration %d stat failed: %v", i, err)
		}
		if runtime.GOOS != "windows" {
			if gotPerm := info.Mode().Perm(); gotPerm != 0o600 {
				t.Fatalf("iteration %d expected perm 0600, got %04o", i, gotPerm)
			}
		}
	}

	assertNoTempFiles(t, dir)
}

func TestMergeVarsPreservesPermissions(t *testing.T) {
	dir := t.TempDir()
	for _, perm := range []os.FileMode{0o600, 0o640, 0o644} {
		path := filepath.Join(dir, fmt.Sprintf("env-%04o", perm))
		if err := os.WriteFile(path, []byte("SECRET=keep\n"), perm); err != nil {
			t.Fatalf("write %04o failed: %v", perm, err)
		}
		if err := os.Chmod(path, perm); err != nil {
			t.Fatalf("chmod %04o failed: %v", perm, err)
		}

		if err := MergeVars(path, []KV{{Key: "PORT", Value: "4100"}}); err != nil {
			t.Fatalf("MergeVars %04o failed: %v", perm, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %04o failed: %v", perm, err)
		}
		if runtime.GOOS != "windows" {
			if got := info.Mode().Perm(); got != perm {
				t.Fatalf("expected perm %04o preserved, got %04o", perm, got)
			}
		}
	}
}

func TestMergeVarsPreservesCRLF(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env.crlf")
	original := "# windows env\r\nSECRET=hello\r\n\r\nAPI_KEY=xyz\r\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatalf("write failed: %v", err)
	}

	vars := []KV{
		{Key: "PORT", Value: "4300"},
		{Key: "TREELANE_STACK", Value: "node"},
	}
	if err := MergeVars(path, vars); err != nil {
		t.Fatalf("MergeVars failed: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	want := original + "\r\n" + FormatBlock(vars, "\r\n")
	if string(got) != want {
		t.Fatalf("CRLF mismatch:\ngot:  %q\nwant: %q", string(got), want)
	}

	removed, err := RemoveBlock(path)
	if err != nil {
		t.Fatalf("RemoveBlock failed: %v", err)
	}
	if !removed {
		t.Fatalf("expected RemoveBlock to return true")
	}
	restored, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read restored failed: %v", err)
	}
	if string(restored) != original {
		t.Fatalf("CRLF RemoveBlock round-trip mismatch:\ngot:  %q\nwant: %q", string(restored), original)
	}
}

func TestMergeVarsMissingTrailingNewlineAndAppend(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env.local")
	original := "USER_SECRET=no_newline_here"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatalf("write failed: %v", err)
	}

	vars := []KV{{Key: "PORT", Value: "4400"}}
	if err := MergeVars(path, vars); err != nil {
		t.Fatalf("MergeVars failed: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	want := original + "\n\n" + FormatBlock(vars, "\n")
	if string(got) != want {
		t.Fatalf("append mismatch:\ngot:  %q\nwant: %q", string(got), want)
	}

	// Re-merge with new values preserves prefix verbatim.
	vars2 := []KV{{Key: "PORT", Value: "4410"}}
	if err := MergeVars(path, vars2); err != nil {
		t.Fatalf("second MergeVars failed: %v", err)
	}
	got2, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read 2 failed: %v", err)
	}
	want2 := original + "\n\n" + FormatBlock(vars2, "\n")
	if string(got2) != want2 {
		t.Fatalf("second merge mismatch:\ngot:  %q\nwant: %q", string(got2), want2)
	}
}

func TestMergeVarsPreservesMissingTrailingNewlineOutsideBlock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env.local")
	prefix := "FIRST=1\n\n"
	suffix := "\nLAST=no_eol"
	initial := prefix + FormatBlock([]KV{{Key: "PORT", Value: "4100"}}, "\n") + suffix
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatalf("write failed: %v", err)
	}

	vars := []KV{{Key: "PORT", Value: "4500"}}
	if err := MergeVars(path, vars); err != nil {
		t.Fatalf("MergeVars failed: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	want := prefix + FormatBlock(vars, "\n") + suffix
	if string(got) != want {
		t.Fatalf("mismatch:\ngot:  %q\nwant: %q", string(got), want)
	}
	if strings.HasSuffix(string(got), "\n") {
		t.Fatalf("expected missing trailing newline to be preserved, got %q", string(got))
	}
}

func TestCorruptedMarkersLeaveFileUntouched(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{
			name:    "only begin marker",
			content: "SECRET=keep\n" + BeginMarker + "\nPORT=4100\n",
		},
		{
			name:    "only end marker",
			content: "SECRET=keep\nPORT=4100\n" + EndMarker + "\n",
		},
		{
			name:    "reversed markers",
			content: "SECRET=keep\n" + EndMarker + "\nPORT=4100\n" + BeginMarker + "\n",
		},
		{
			name:    "duplicate blocks",
			content: FormatBlock([]KV{{Key: "PORT", Value: "4100"}}, "\n") + "\n" + FormatBlock([]KV{{Key: "PORT", Value: "4200"}}, "\n"),
		},
		{
			name:    "duplicate begin marker",
			content: BeginMarker + "\n" + BeginMarker + "\n" + EndMarker + "\n",
		},
		{
			name:    "duplicate end marker",
			content: BeginMarker + "\n" + EndMarker + "\n" + EndMarker + "\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, ".env.local")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write failed: %v", err)
			}

			if err := MergeVars(path, []KV{{Key: "PORT", Value: "4999"}}); err == nil {
				t.Fatalf("expected MergeVars error for %s, got nil", tc.name)
			}
			afterMerge, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read after MergeVars failed: %v", err)
			}
			if string(afterMerge) != tc.content {
				t.Fatalf("MergeVars modified corrupted file:\ngot:  %q\nwant: %q", string(afterMerge), tc.content)
			}

			removed, err := RemoveBlock(path)
			if err == nil || removed {
				t.Fatalf("expected RemoveBlock (false, err) for %s, got (%v, %v)", tc.name, removed, err)
			}
			afterRemove, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read after RemoveBlock failed: %v", err)
			}
			if string(afterRemove) != tc.content {
				t.Fatalf("RemoveBlock modified corrupted file:\ngot:  %q\nwant: %q", string(afterRemove), tc.content)
			}

			assertNoTempFiles(t, dir)
		})
	}
}

func TestMergeVarsRejectsInvalidKV(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env.local")
	orig := "SAFE=1\n"
	if err := os.WriteFile(path, []byte(orig), 0o600); err != nil {
		t.Fatalf("write failed: %v", err)
	}

	bad := [][]KV{
		{{Key: "", Value: "1"}},
		{{Key: "BAD=KEY", Value: "1"}},
		{{Key: "BAD\nKEY", Value: "1"}},
		{{Key: "GOOD", Value: "line1\nline2"}},
		{{Key: "GOOD", Value: "line1\rline2"}},
	}
	for i, vars := range bad {
		if err := MergeVars(path, vars); err == nil {
			t.Fatalf("case %d: expected error for %+v", i, vars)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if string(got) != orig {
		t.Fatalf("file changed after invalid KV: got %q", string(got))
	}
}

func TestRemoveBlockRoundTrip(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		removed, err := RemoveBlock(filepath.Join(t.TempDir(), ".env.local"))
		if err != nil || removed {
			t.Fatalf("expected (false, nil), got (%v, %v)", removed, err)
		}
	})

	t.Run("file without block", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".env.local")
		orig := "SECRET=123\n"
		if err := os.WriteFile(path, []byte(orig), 0o600); err != nil {
			t.Fatalf("write failed: %v", err)
		}
		removed, err := RemoveBlock(path)
		if err != nil || removed {
			t.Fatalf("expected (false, nil), got (%v, %v)", removed, err)
		}
		got, _ := os.ReadFile(path)
		if string(got) != orig {
			t.Fatalf("file changed: got %q want %q", string(got), orig)
		}
	})

	t.Run("restores original bytes with secrets comments and blanks", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".env.local")
		orig := "# Header comment\nAPI_KEY=sk-test-123\n\n# Another comment\nDB_PASS='a=b&c=d'\n"
		if err := os.WriteFile(path, []byte(orig), 0o600); err != nil {
			t.Fatalf("write failed: %v", err)
		}
		if err := MergeVars(path, []KV{{Key: "PORT", Value: "4100"}, {Key: "TREELANE_URL", Value: "http://main.app.localhost"}}); err != nil {
			t.Fatalf("MergeVars failed: %v", err)
		}
		removed, err := RemoveBlock(path)
		if err != nil || !removed {
			t.Fatalf("expected (true, nil), got (%v, %v)", removed, err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
		if string(got) != orig {
			t.Fatalf("round-trip mismatch:\ngot:  %q\nwant: %q", string(got), orig)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat failed: %v", err)
		}
		if runtime.GOOS != "windows" {
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("expected 0600 preserved, got %04o", info.Mode().Perm())
			}
		}
	})

	t.Run("managed-only file becomes empty", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".env.local")
		if err := MergeVars(path, []KV{{Key: "PORT", Value: "4100"}}); err != nil {
			t.Fatalf("MergeVars failed: %v", err)
		}
		removed, err := RemoveBlock(path)
		if err != nil || !removed {
			t.Fatalf("expected (true, nil), got (%v, %v)", removed, err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected empty file, got %q", string(got))
		}
	})

	t.Run("block in middle removes single leading blank separator", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ".env.local")
		content := "TOP=1\n\n" + FormatBlock([]KV{{Key: "PORT", Value: "4100"}}, "\n") + "\nBOTTOM=no_eof"
		if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
			t.Fatalf("write failed: %v", err)
		}
		removed, err := RemoveBlock(path)
		if err != nil || !removed {
			t.Fatalf("expected (true, nil), got (%v, %v)", removed, err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
		want := "TOP=1\n\nBOTTOM=no_eof"
		if string(got) != want {
			t.Fatalf("middle removal mismatch:\ngot:  %q\nwant: %q", string(got), want)
		}
	})
}

func TestDetect(t *testing.T) {
	t.Run("node vite next vitest pnpm-workspace", func(t *testing.T) {
		dir := t.TempDir()
		writeFixture(t, dir, "package.json", `{
			"dependencies": {"next": "^15.0.0"},
			"devDependencies": {"vite": "^6.0.0", "vitest": "^2.0.0"}
		}`)
		writeFixture(t, dir, "pnpm-workspace.yaml", "packages:\n  - apps/*\n")

		info := Detect(dir)
		if info.Primary != "node" {
			t.Fatalf("expected primary node, got %q", info.Primary)
		}
		wantFW := []string{"next", "pnpm-workspace", "vite", "vitest"}
		if !reflect.DeepEqual(info.Frameworks, wantFW) {
			t.Fatalf("frameworks mismatch: got %v want %v", info.Frameworks, wantFW)
		}
		if info.HasCompose || info.HasSQLite {
			t.Fatalf("unexpected compose/sqlite: %+v", info)
		}

		// Verify snake_case JSON tags.
		raw, err := json.Marshal(info)
		if err != nil {
			t.Fatalf("marshal failed: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal failed: %v", err)
		}
		for _, k := range []string{"primary", "frameworks", "has_compose", "has_sqlite"} {
			if _, ok := m[k]; !ok {
				t.Fatalf("missing json key %q in %s", k, string(raw))
			}
		}
	})

	t.Run("python pyproject", func(t *testing.T) {
		dir := t.TempDir()
		writeFixture(t, dir, "pyproject.toml", "[project]\nname = \"demo\"\n")
		if got := Detect(dir).Primary; got != "python" {
			t.Fatalf("expected python, got %q", got)
		}
	})

	t.Run("python requirements", func(t *testing.T) {
		dir := t.TempDir()
		writeFixture(t, dir, "requirements.txt", "flask==3.0.0\n")
		if got := Detect(dir).Primary; got != "python" {
			t.Fatalf("expected python, got %q", got)
		}
	})

	t.Run("go", func(t *testing.T) {
		dir := t.TempDir()
		writeFixture(t, dir, "go.mod", "module example.com/demo\n\ngo 1.23\n")
		if got := Detect(dir).Primary; got != "go" {
			t.Fatalf("expected go, got %q", got)
		}
	})

	t.Run("rust", func(t *testing.T) {
		dir := t.TempDir()
		writeFixture(t, dir, "Cargo.toml", "[package]\nname = \"demo\"\n")
		if got := Detect(dir).Primary; got != "rust" {
			t.Fatalf("expected rust, got %q", got)
		}
	})

	t.Run("compose variants", func(t *testing.T) {
		for _, name := range []string{"docker-compose.yml", "docker-compose.yaml", "compose.yml", "compose.yaml"} {
			dir := t.TempDir()
			writeFixture(t, dir, name, "services: {}\n")
			info := Detect(dir)
			if info.Primary != "docker" {
				t.Fatalf("%s: expected docker, got %q", name, info.Primary)
			}
			if !info.HasCompose || info.ComposeFile != name {
				t.Fatalf("%s: unexpected compose info %+v", name, info)
			}
		}
	})

	t.Run("sqlite bounded scan", func(t *testing.T) {
		dir := t.TempDir()
		writeFixture(t, dir, "app.db", "")
		writeFixture(t, dir, "data/cache.sqlite", "")
		writeFixture(t, dir, "db/local.sqlite3", "")
		// Deeply nested file outside bounded scan must be ignored.
		writeFixture(t, dir, "data/nested/deep/ignored.db", "")
		writeFixture(t, dir, "node_modules/pkg/ignored.sqlite", "")

		info := Detect(dir)
		if !info.HasSQLite {
			t.Fatalf("expected HasSQLite=true")
		}
		want := []string{"app.db", "data/cache.sqlite", "db/local.sqlite3"}
		if !reflect.DeepEqual(info.SQLiteFiles, want) {
			t.Fatalf("sqlite files mismatch: got %v want %v", info.SQLiteFiles, want)
		}
	})

	t.Run("empty unknown dir", func(t *testing.T) {
		info := Detect(t.TempDir())
		if info.Primary != "unknown" {
			t.Fatalf("expected unknown, got %q", info.Primary)
		}
		if info.Frameworks == nil || len(info.Frameworks) != 0 {
			t.Fatalf("expected empty non-nil Frameworks, got %#v", info.Frameworks)
		}
		if info.HasCompose || info.HasSQLite {
			t.Fatalf("expected no compose/sqlite, got %+v", info)
		}
	})
}

func TestConcurrentMergeVarsAndRemoveBlock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env.local")
	prefix := "SECRET=keep-me\nAPI_KEY=\"abc+def\"\n"
	if err := os.WriteFile(path, []byte(prefix), 0o600); err != nil {
		t.Fatalf("seed write failed: %v", err)
	}

	const workers = 10
	const iters = 10
	var wg sync.WaitGroup
	errs := make(chan error, workers*iters)

	for w := 0; w < workers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				if (w+i)%3 == 0 {
					if _, err := RemoveBlock(path); err != nil {
						errs <- fmt.Errorf("worker %d iter %d RemoveBlock: %w", w, i, err)
						return
					}
					continue
				}
				vars := []KV{
					{Key: "PORT", Value: fmt.Sprintf("%d", 4100+w*10+i)},
					{Key: "TREELANE_WORKER", Value: fmt.Sprintf("%d", w)},
				}
				if err := MergeVars(path, vars); err != nil {
					errs <- fmt.Errorf("worker %d iter %d MergeVars: %w", w, i, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent op failed: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after concurrent ops failed: %v", err)
	}
	if !strings.HasPrefix(string(data), prefix) {
		t.Fatalf("prefix corrupted:\ngot:  %q\nwant prefix: %q", string(data), prefix)
	}
	// Verify markers are either absent or cleanly paired.
	if _, _, _, err := locateManagedBlock(data, scanLines(data)); err != nil {
		t.Fatalf("corrupted managed block after concurrent ops: %v\ncontent: %q", err, string(data))
	}

	if _, err := RemoveBlock(path); err != nil {
		t.Fatalf("final RemoveBlock failed: %v", err)
	}
	final, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("final read failed: %v", err)
	}
	if string(final) != prefix {
		t.Fatalf("final content mismatch:\ngot:  %q\nwant: %q", string(final), prefix)
	}
	assertNoTempFiles(t, dir)
}

func writeFixture(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".treelane-env-") || (strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".tmp")) {
			t.Fatalf("leftover temp file found: %s", name)
		}
	}
}
