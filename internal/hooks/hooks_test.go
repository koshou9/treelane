package hooks

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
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
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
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

	t.Run("no HTML escaping in claude and cursor JSON", func(t *testing.T) {
		dir := t.TempDir()
		claudeCfg := filepath.Join(dir, ".claude", "settings.json")
		if err := os.MkdirAll(filepath.Dir(claudeCfg), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(claudeCfg, []byte(`{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"a && b > c"}]}]}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Install(dir, "claude"); err != nil {
			t.Fatalf("Install claude: %v", err)
		}
		claudeData, err := os.ReadFile(claudeCfg)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(claudeData), "a && b > c") || strings.Contains(string(claudeData), `\u0026`) || strings.Contains(string(claudeData), `\u003e`) {
			t.Fatalf("unexpected HTML escaping in claude settings.json:\n%s", claudeData)
		}

		cursorCfg := filepath.Join(dir, ".cursor", "worktrees.json")
		if err := os.MkdirAll(filepath.Dir(cursorCfg), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cursorCfg, []byte(`{"setup-worktree":["npm ci && echo ok > log"]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Install(dir, "cursor"); err != nil {
			t.Fatalf("Install cursor: %v", err)
		}
		cursorData, err := os.ReadFile(cursorCfg)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(cursorData), "npm ci && echo ok > log") || strings.Contains(string(cursorData), `\u0026`) || strings.Contains(string(cursorData), `\u003e`) {
			t.Fatalf("unexpected HTML escaping in cursor worktrees.json:\n%s", cursorData)
		}
	})

	t.Run("refuses dotted hooks.pre-start conflict", func(t *testing.T) {
		for _, orig := range []string{
			"hooks.pre-start = \"echo custom\"\n",
			"hooks.pre-start.extra = \"treelane sync --quiet\"\n",
		} {
			dir := t.TempDir()
			cfg := filepath.Join(dir, ".config", "wt.toml")
			if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cfg, []byte(orig), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := Install(dir, "worktrunk"); err == nil {
				t.Fatalf("expected conflict error for %q, got nil", orig)
			}
		}
	})

	t.Run("skips multiline strings and preserves CRLF without trailing NL", func(t *testing.T) {
		dir := t.TempDir()
		cfg := filepath.Join(dir, ".config", "wt.toml")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
			t.Fatal(err)
		}
		orig := "desc = \"\"\"\r\n[hooks]\r\npre-start = \"ignored\"\r\n\"\"\"\r\nnote = '''\r\n[pre-start]\r\ncmd = \"also-ignored\"\r\n'''\r\n[hooks]\r\npost-switch = \"echo hi\""
		if err := os.WriteFile(cfg, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Install(dir, "worktrunk")
		if err != nil {
			t.Fatalf("Install worktrunk: %v", err)
		}
		if res.Action != "updated" {
			t.Fatalf("action = %q, want updated", res.Action)
		}
		gotBytes, err := os.ReadFile(cfg)
		if err != nil {
			t.Fatal(err)
		}
		got := string(gotBytes)
		if !strings.Contains(got, "[hooks]\r\npre-start = \"treelane sync --quiet\"\r\npost-switch = \"echo hi\"") {
			t.Fatalf("unexpected CRLF merge result: %q", got)
		}
		if strings.Contains(strings.ReplaceAll(got, "\r\n", ""), "\n") {
			t.Fatalf("found bare LF in CRLF file: %q", got)
		}
	})

	t.Run("dotted top-level hooks appends hooks.pre-start", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			orig string
			want string
		}{
			{
				name: "simple dotted",
				orig: "hooks.post-switch = \"echo hi\"\n",
				want: "hooks.post-switch = \"echo hi\"\nhooks.pre-start = \"treelane sync --quiet\"\n",
			},
			{
				name: "before another table",
				orig: "hooks.post-switch = \"echo hi\"\n\n[other]\nfoo = \"bar\"\n",
				want: "hooks.post-switch = \"echo hi\"\nhooks.pre-start = \"treelane sync --quiet\"\n\n[other]\nfoo = \"bar\"\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				cfg := filepath.Join(dir, ".config", "wt.toml")
				if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cfg, []byte(tc.orig), 0o644); err != nil {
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
				if string(got) != tc.want {
					t.Fatalf("got:\n%q\nwant:\n%q", got, tc.want)
				}
				if strings.Contains(string(got), "[hooks]") {
					t.Fatalf("should not insert [hooks] header for dotted hooks style:\n%s", got)
				}
				res2, err := Install(dir, "worktrunk")
				if err != nil || res2.Action != "unchanged" {
					t.Fatalf("second Install = %+v, err=%v; want unchanged", res2, err)
				}
			})
		}
	})

	t.Run("multiline pre-start literals", func(t *testing.T) {
		unchangedCases := []struct {
			name string
			orig string
		}{
			{
				name: "basic multiline with treelane sync",
				orig: "[hooks]\npre-start = \"\"\"\nnpm ci\ntreelane sync --quiet\n\"\"\"\n",
			},
			{
				name: "dotted literal multiline with treelane sync",
				orig: "hooks.pre-start = '''\nnpm ci\ntreelane sync --quiet\n'''\n",
			},
		}
		for _, tc := range unchangedCases {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				cfg := filepath.Join(dir, ".config", "wt.toml")
				if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cfg, []byte(tc.orig), 0o644); err != nil {
					t.Fatal(err)
				}
				res, err := Install(dir, "worktrunk")
				if err != nil || res.Action != "unchanged" {
					t.Fatalf("expected unchanged for %s, got res=%+v err=%v", tc.name, res, err)
				}
			})
		}

		conflictOrig := "[hooks]\npre-start = \"\"\"\nnpm ci\necho hi\n\"\"\"\n"
		dir := t.TempDir()
		cfg := filepath.Join(dir, ".config", "wt.toml")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg, []byte(conflictOrig), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Install(dir, "worktrunk"); err == nil {
			t.Fatal("expected conflict error for multiline pre-start without treelane sync")
		}
		got, _ := os.ReadFile(cfg)
		if string(got) != conflictOrig {
			t.Fatalf("conflicting multiline file was modified:\ngot:  %q\nwant: %q", got, conflictOrig)
		}
	})

	t.Run("detects conflicting TOML forms and echo false match", func(t *testing.T) {
		conflicts := []struct {
			name string
			toml string
		}{
			{"inline hooks table", `hooks = { pre-start = "npm ci" }` + "\n"},
			{"top-level pre-start", `pre-start = "npm ci"` + "\n"},
			{"pre-start table", "[pre-start]\ncmd = \"npm ci\"\n"},
			{"pre-start array table", "[[pre-start]]\ncmd = \"npm ci\"\n"},
			{"hooks.pre-start table", "[hooks.pre-start]\ncmd = \"npm ci\"\n"},
			{"quoted double key", "[hooks]\n\"pre-start\" = \"npm ci\"\n"},
			{"quoted single key", "[hooks]\n'pre-start' = \"npm ci\"\n"},
			{"echo substring is not command", "[hooks]\npre-start = \"echo treelane sync\"\n"},
		}
		for _, tc := range conflicts {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				cfg := filepath.Join(dir, ".config", "wt.toml")
				if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cfg, []byte(tc.toml), 0o644); err != nil {
					t.Fatal(err)
				}
				if _, err := Install(dir, "worktrunk"); err == nil {
					t.Fatalf("expected conflict error for %s, got nil", tc.name)
				}
				got, _ := os.ReadFile(cfg)
				if string(got) != tc.toml {
					t.Fatalf("conflicting file modified:\ngot:  %q\nwant: %q", got, tc.toml)
				}
			})
		}

		// Real command segment inside chained command is accepted as unchanged.
		dir := t.TempDir()
		cfg := filepath.Join(dir, ".config", "wt.toml")
		if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
			t.Fatal(err)
		}
		orig := "[hooks]\npre-start = \"npm ci && treelane sync --quiet\"\n"
		if err := os.WriteFile(cfg, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := Install(dir, "worktrunk")
		if err != nil || res.Action != "unchanged" {
			t.Fatalf("expected unchanged for chained treelane sync, got res=%+v err=%v", res, err)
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
	in := strings.NewReader(`{"name":"Feat Auth!","cwd":` + mustQuote(repo) + `}`)
	wtPath, err := ClaudeCreate(in, &stderr, func(worktreePath, branch string) error {
		gotPath = worktreePath
		gotBranch = branch
		return nil
	})
	if err != nil {
		t.Fatalf("ClaudeCreate failed: %v\nstderr:\n%s", err, stderr.String())
	}

	wantSum := sha256.Sum256([]byte("Feat Auth!"))
	wantSlug := "feat-auth-" + hex.EncodeToString(wantSum[:3])
	wantPath := filepath.Join(repo, ".claude", "worktrees", wantSlug)
	if wtPath != wantPath {
		t.Fatalf("wtPath = %q, want %q", wtPath, wantPath)
	}
	if !filepath.IsAbs(wtPath) || filepath.Clean(wtPath) != wtPath || strings.Contains(wtPath, "..") {
		t.Fatalf("unsafe canonical path: %q", wtPath)
	}
	if gotPath != wtPath || gotBranch != "worktree-"+wantSlug {
		t.Fatalf("callback got (%q, %q), want (%q, %q)", gotPath, gotBranch, wtPath, "worktree-"+wantSlug)
	}

	// Re-calling ClaudeCreate with the same raw name reuses the existing registered worktree.
	wtPathAgain, err := ClaudeCreate(strings.NewReader(`{"name":"Feat Auth!","cwd":`+mustQuote(repo)+`}`), &stderr, nil)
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
	rootPath := "/"
	if runtime.GOOS == "windows" {
		rootPath = filepath.VolumeName(t.TempDir()) + `\`
	}
	removedCalled := false
	for _, badPath := range []string{repo, rootPath} {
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

func TestSanitizeWorktreeSlugNoCollision(t *testing.T) {
	plain, err := sanitizeWorktreeSlug("feature-auth")
	if err != nil || plain != "feature-auth" {
		t.Fatalf("plain slug = %q err=%v, want feature-auth", plain, err)
	}
	pairs := [][2]string{
		{"feat a", "feat!a"},
		{"特性一", "特性二"},
		{strings.Repeat("a", 65) + "1", strings.Repeat("a", 65) + "2"},
	}
	for _, p := range pairs {
		s1, err := sanitizeWorktreeSlug(p[0])
		if err != nil {
			t.Fatalf("sanitizeWorktreeSlug(%q): %v", p[0], err)
		}
		s2, err := sanitizeWorktreeSlug(p[1])
		if err != nil {
			t.Fatalf("sanitizeWorktreeSlug(%q): %v", p[1], err)
		}
		if s1 == s2 {
			t.Fatalf("slug collision for %q and %q: both %q", p[0], p[1], s1)
		}
		if len(s1) > 63 || len(s2) > 63 {
			t.Fatalf("slug exceeded 63 chars: %q (%d), %q (%d)", s1, len(s1), s2, len(s2))
		}
	}
}

func TestClaudeCreateLinkedWorktreeRollbackAndSymlink(t *testing.T) {
	repo := initTestRepo(t)
	var stderr bytes.Buffer

	// Create first worktree from main repo.
	firstWT, err := ClaudeCreate(strings.NewReader(`{"name":"first","cwd":`+mustQuote(repo)+`}`), &stderr, nil)
	if err != nil {
		t.Fatalf("ClaudeCreate first: %v", err)
	}

	// Invoke ClaudeCreate from inside the linked worktree; must NOT nest.
	secondWT, err := ClaudeCreate(strings.NewReader(`{"name":"second","cwd":`+mustQuote(firstWT)+`}`), &stderr, nil)
	if err != nil {
		t.Fatalf("ClaudeCreate from linked worktree: %v", err)
	}
	wantSecond := filepath.Join(repo, ".claude", "worktrees", "second")
	if secondWT != wantSecond {
		t.Fatalf("secondWT = %q, want %q (must not nest)", secondWT, wantSecond)
	}

	// onCreated error rolls back newly created worktree and branch.
	_, err = ClaudeCreate(strings.NewReader(`{"name":"rollback-me","cwd":`+mustQuote(repo)+`}`), &stderr, func(string, string) error {
		return errors.New("boom")
	})
	if err == nil {
		t.Fatal("expected error from onCreated failure")
	}
	rollbackWT := filepath.Join(repo, ".claude", "worktrees", "rollback-me")
	if _, statErr := os.Stat(rollbackWT); !os.IsNotExist(statErr) {
		t.Fatalf("rollback worktree still exists: %v", statErr)
	}
	if branchExists(repo, "worktree-rollback-me") {
		t.Fatal("newly created branch worktree-rollback-me was not deleted on rollback")
	}

	// verifyCanonicalChild rejects a symlinked component pointing inside the repo.
	realDir := filepath.Join(repo, ".claude", "real-wt")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symTarget := filepath.Join(repo, ".claude", "worktrees", "sym-wt")
	if err := os.Symlink(realDir, symTarget); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := verifyCanonicalChild(repo, symTarget); err == nil {
		t.Fatalf("verifyCanonicalChild accepted symlink target %q", symTarget)
	}

	// ClaudeRemove refuses linked worktree outside .claude/worktrees/.
	extWT := filepath.Join(t.TempDir(), "external-wt")
	if err := runGit(repo, &stderr, "worktree", "add", "-b", "ext-branch", extWT, "HEAD"); err != nil {
		t.Fatalf("git worktree add external: %v", err)
	}
	onRemoveCalled := false
	if err := ClaudeRemove(strings.NewReader(`{"worktree_path":`+mustQuote(extWT)+`}`), &stderr, func(string) error {
		onRemoveCalled = true
		return nil
	}); err == nil {
		t.Fatal("ClaudeRemove accepted worktree outside .claude/worktrees")
	}
	if onRemoveCalled {
		t.Fatal("onRemove must not run when refusing external worktree")
	}
	if _, statErr := os.Stat(extWT); statErr != nil {
		t.Fatalf("external worktree should still exist: %v", statErr)
	}

	// ClaudeRemove does NOT invoke onRemove when git worktree remove fails.
	badWT := filepath.Join(repo, ".claude", "worktrees", "corrupt")
	if err := os.MkdirAll(badWT, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badWT, ".git"), []byte("gitdir: /nonexistent/gitdir\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	onRemoveCalled = false
	if err := ClaudeRemove(strings.NewReader(`{"worktree_path":`+mustQuote(badWT)+`}`), &stderr, func(string) error {
		onRemoveCalled = true
		return nil
	}); err == nil {
		t.Fatal("ClaudeRemove expected git failure on corrupt worktree")
	}
	if onRemoveCalled {
		t.Fatal("onRemove must not run when git worktree remove fails")
	}
}

func TestClaudeBareAndSeparateGitDir(t *testing.T) {
	t.Run("rejects bare repo", func(t *testing.T) {
		bareDir := filepath.Join(t.TempDir(), "repo.git")
		cmd := exec.Command("git", "init", "--bare", bareDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init --bare failed: %v\n%s", err, out)
		}
		var stderr bytes.Buffer
		if _, err := ClaudeCreate(strings.NewReader(`{"name":"feat","cwd":`+mustQuote(bareDir)+`}`), &stderr, nil); err == nil {
			t.Fatal("expected ClaudeCreate to reject bare repository")
		}
	})

	t.Run("supports separate-git-dir repo", func(t *testing.T) {
		base := t.TempDir()
		workDir := filepath.Join(base, "work")
		gitDir := filepath.Join(base, "external-gitdir")
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			t.Fatal(err)
		}
		run := func(args ...string) {
			t.Helper()
			c := exec.Command("git", args...)
			c.Dir = workDir
			c.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=Test",
				"GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=Test",
				"GIT_COMMITTER_EMAIL=test@example.com",
			)
			if out, err := c.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, out)
			}
		}
		run("init", "-b", "main", "--separate-git-dir", gitDir)
		if err := os.WriteFile(filepath.Join(workDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		run("add", "README.md")
		run("commit", "-m", "initial")

		resolvedWork, err := filepath.EvalSymlinks(workDir)
		if err != nil {
			t.Fatal(err)
		}
		resolvedWork = filepath.Clean(resolvedWork)

		var stderr bytes.Buffer
		wtPath, err := ClaudeCreate(strings.NewReader(`{"name":"sep-wt","cwd":`+mustQuote(resolvedWork)+`}`), &stderr, nil)
		if err != nil {
			t.Fatalf("ClaudeCreate separate-git-dir failed: %v\nstderr:\n%s", err, stderr.String())
		}
		wantWT := filepath.Join(resolvedWork, ".claude", "worktrees", "sep-wt")
		if !pathsEqual(wtPath, wantWT) {
			t.Fatalf("wtPath = %q, want %q", wtPath, wantWT)
		}

		// Also create from inside the linked worktree of the separate-git-dir repo.
		wtPath2, err := ClaudeCreate(strings.NewReader(`{"name":"sep-wt2","cwd":`+mustQuote(wtPath)+`}`), &stderr, nil)
		if err != nil {
			t.Fatalf("ClaudeCreate from linked worktree of separate-git-dir failed: %v", err)
		}
		wantWT2 := filepath.Join(resolvedWork, ".claude", "worktrees", "sep-wt2")
		if !pathsEqual(wtPath2, wantWT2) {
			t.Fatalf("wtPath2 = %q, want %q", wtPath2, wantWT2)
		}

		// Remove both cleanly.
		for _, p := range []string{wtPath, wtPath2} {
			if err := ClaudeRemove(strings.NewReader(`{"worktree_path":`+mustQuote(p)+`}`), &stderr, nil); err != nil {
				t.Fatalf("ClaudeRemove(%q) failed: %v\nstderr:\n%s", p, err, stderr.String())
			}
			if _, err := os.Stat(p); !os.IsNotExist(err) {
				t.Fatalf("worktree %q still exists after remove: %v", p, err)
			}
		}
	})
}

func mustQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
