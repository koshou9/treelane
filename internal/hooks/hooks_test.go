package hooks

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSupportedHostsAndRender(t *testing.T) {
	want := []string{"claude", "cursor", "worktrunk", "generic"}
	if got := SupportedHosts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("SupportedHosts() = %v, want %v", got, want)
	}
	for _, h := range want {
		out, err := Render(h)
		if err != nil {
			t.Fatalf("Render(%q) unexpected error: %v", h, err)
		}
		if strings.TrimSpace(out) == "" {
			t.Fatalf("Render(%q) returned empty string", h)
		}
	}
	if _, err := Render("unknown-host"); err == nil {
		t.Fatal("Render(unknown-host) expected error, got nil")
	}
}

func TestInstallClaudePreserveAndIdempotent(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	initial := `{
  "permissions": {"allow": ["Bash(ls)"]},
  "hooks": {
    "PreToolUse": [{"hooks": [{"type": "command", "command": "echo keep"}]}],
    "WorktreeCreate": [{"hooks": [{"type": "command", "command": "echo custom-create"}]}]
  }
}
`
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := Install(dir, "claude")
	if err != nil {
		t.Fatalf("Install claude: %v", err)
	}
	if res.Action != "updated" || res.File != cfgPath {
		t.Fatalf("unexpected result: %+v", res)
	}
	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 0600", info.Mode().Perm())
	}

	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{"permissions", "Bash(ls)", "PreToolUse", "echo keep", "echo custom-create", claudeCreateCmd, claudeRemoveCmd} {
		if !strings.Contains(string(data), needle) {
			t.Errorf("merged settings missing %q:\n%s", needle, data)
		}
	}

	res2, err := Install(dir, "claude")
	if err != nil {
		t.Fatalf("second Install claude: %v", err)
	}
	if res2.Action != "unchanged" {
		t.Fatalf("second Install action = %q, want unchanged", res2.Action)
	}
}

func TestInstallCursorPreserveAndIdempotent(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, ".cursor", "worktrees.json")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`{"other": 1, "setup-worktree": ["npm ci"]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Install(dir, "cursor")
	if err != nil {
		t.Fatalf("Install cursor: %v", err)
	}
	if res.Action != "updated" {
		t.Fatalf("action = %q, want updated", res.Action)
	}

	var doc map[string]any
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["other"] != float64(1) {
		t.Fatalf("lost existing key 'other': %v", doc)
	}
	want := []any{"npm ci", syncQuietCmd}
	if !reflect.DeepEqual(doc["setup-worktree"], want) {
		t.Fatalf("setup-worktree = %#v, want %#v", doc["setup-worktree"], want)
	}

	res2, err := Install(dir, "cursor")
	if err != nil {
		t.Fatalf("second Install cursor: %v", err)
	}
	if res2.Action != "unchanged" {
		t.Fatalf("second Install action = %q, want unchanged", res2.Action)
	}
}

func TestInstallWorktrunk(t *testing.T) {
	t.Run("create and idempotent", func(t *testing.T) {
		dir := t.TempDir()
		res, err := Install(dir, "worktrunk")
		if err != nil {
			t.Fatalf("Install worktrunk: %v", err)
		}
		if res.Action != "created" {
			t.Fatalf("action = %q, want created", res.Action)
		}
		res2, err := Install(dir, "worktrunk")
		if err != nil {
			t.Fatalf("second Install worktrunk: %v", err)
		}
		if res2.Action != "unchanged" {
			t.Fatalf("second action = %q, want unchanged", res2.Action)
		}
	})

	t.Run("insert into existing hooks section", func(t *testing.T) {
		dir := t.TempDir()
		cfg := filepath.Join(dir, ".config", "wt.toml")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg, []byte("[hooks]\npost-switch = \"echo hi\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Install(dir, "worktrunk")
		if err != nil {
			t.Fatalf("Install worktrunk: %v", err)
		}
		if res.Action != "updated" {
			t.Fatalf("action = %q, want updated", res.Action)
		}
		got, err := os.ReadFile(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(got), `pre-start = "treelane sync --quiet"`) || !strings.Contains(string(got), `post-switch = "echo hi"`) {
			t.Fatalf("unexpected wt.toml:\n%s", got)
		}
	})

	t.Run("refuses to overwrite existing pre-start", func(t *testing.T) {
		dir := t.TempDir()
		cfg := filepath.Join(dir, ".config", "wt.toml")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
			t.Fatal(err)
		}
		orig := "[hooks]\npre-start = \"npm run dev\"\n"
		if err := os.WriteFile(cfg, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Install(dir, "worktrunk"); err == nil {
			t.Fatal("expected conflict error, got nil")
		}
		got, err := os.ReadFile(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Fatalf("conflicting file was modified:\ngot:  %q\nwant: %q", got, orig)
		}
	})

	t.Run("refuses dotted hooks.pre-start conflict", func(t *testing.T) {
		dir := t.TempDir()
		cfg := filepath.Join(dir, ".config", "wt.toml")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
			t.Fatal(err)
		}
		orig := "hooks.pre-start = \"echo custom\"\n"
		if err := os.WriteFile(cfg, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Install(dir, "worktrunk"); err == nil {
			t.Fatal("expected conflict error for dotted key, got nil")
		}
	})
}

func TestInstallGenericAndMalformedJSON(t *testing.T) {
	res, err := Install("", "generic")
	if err != nil {
		t.Fatalf("Install generic: %v", err)
	}
	if res.Action != "printed" || !strings.Contains(res.Content, syncQuietCmd) {
		t.Fatalf("unexpected generic result: %+v", res)
	}

	for _, tc := range []struct {
		host string
		rel  string
	}{
		{host: "claude", rel: filepath.Join(".claude", "settings.json")},
		{host: "cursor", rel: filepath.Join(".cursor", "worktrees.json")},
	} {
		dir := t.TempDir()
		cfg := filepath.Join(dir, tc.rel)
		if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
			t.Fatal(err)
		}
		orig := "{not valid json"
		if err := os.WriteFile(cfg, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Install(dir, tc.host); err == nil {
			t.Errorf("Install(%s) expected malformed JSON error", tc.host)
		}
		got, err := os.ReadFile(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != orig {
			t.Errorf("Install(%s) modified malformed file: %q", tc.host, got)
		}
	}
}

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-m", "initial")
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(resolved)
}

func TestClaudeCreateAndRemove(t *testing.T) {
	repo := initTestRepo(t)

	var stderr bytes.Buffer
	var gotPath, gotBranch string
	in := strings.NewReader(`{"name":"Feat Auth!","cwd":"` + repo + `"}`)
	wtPath, err := ClaudeCreate(in, &stderr, func(worktreePath, branch string) error {
		gotPath = worktreePath
		gotBranch = branch
		return nil
	})
	if err != nil {
		t.Fatalf("ClaudeCreate failed: %v\nstderr:\n%s", err, stderr.String())
	}

	wantPath := filepath.Join(repo, ".claude", "worktrees", "feat-auth")
	if wtPath != wantPath {
		t.Fatalf("wtPath = %q, want %q", wtPath, wantPath)
	}
	if !filepath.IsAbs(wtPath) || filepath.Clean(wtPath) != wtPath || strings.Contains(wtPath, "..") {
		t.Fatalf("unsafe canonical path: %q", wtPath)
	}
	if gotPath != wtPath || gotBranch != "worktree-feat-auth" {
		t.Fatalf("callback got (%q, %q), want (%q, worktree-feat-auth)", gotPath, gotBranch, wtPath)
	}

	// Re-calling ClaudeCreate reuses the existing registered worktree.
	wtPathAgain, err := ClaudeCreate(strings.NewReader(`{"name":"feat-auth","cwd":"`+repo+`"}`), &stderr, nil)
	if err != nil {
		t.Fatalf("ClaudeCreate reuse failed: %v", err)
	}
	if wtPathAgain != wtPath {
		t.Fatalf("reused path = %q, want %q", wtPathAgain, wtPath)
	}

	// Reject traversal names.
	for _, bad := range []string{"../escape", "a/b", "a\\b"} {
		if _, err := ClaudeCreate(strings.NewReader(`{"name":`+mustQuote(bad)+`,"cwd":`+mustQuote(repo)+`}`), &stderr, nil); err == nil {
			t.Errorf("ClaudeCreate(%q) expected error, got nil", bad)
		}
	}

	// Refuse removing main repo checkout and protected paths.
	removedCalled := false
	for _, badPath := range []string{repo, "/"} {
		err := ClaudeRemove(strings.NewReader(`{"worktree_path":`+mustQuote(badPath)+`}`), &stderr, func(string) error {
			removedCalled = true
			return nil
		})
		if err == nil {
			t.Errorf("ClaudeRemove(%q) expected refusal error, got nil", badPath)
		}
	}
	if removedCalled {
		t.Fatal("onRemove must not run for protected paths or main repo checkout")
	}

	// Remove created linked worktree cleanly.
	var removedPath string
	stderr.Reset()
	if err := ClaudeRemove(strings.NewReader(`{"worktree_path":`+mustQuote(wtPath)+`}`), &stderr, func(p string) error {
		removedPath = p
		return nil
	}); err != nil {
		t.Fatalf("ClaudeRemove failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if removedPath != wtPath {
		t.Fatalf("removedPath = %q, want %q", removedPath, wtPath)
	}
	if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists after remove: err=%v", err)
	}

	// Removing an already-deleted path still invokes onRemove cleanly.
	alreadyGoneCalled := false
	if err := ClaudeRemove(strings.NewReader(`{"worktree_path":`+mustQuote(wtPath)+`}`), &stderr, func(string) error {
		alreadyGoneCalled = true
		return nil
	}); err != nil {
		t.Fatalf("ClaudeRemove already-deleted failed: %v", err)
	}
	if !alreadyGoneCalled {
		t.Fatal("onRemove was not invoked for already-deleted worktree")
	}
}

func mustQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
