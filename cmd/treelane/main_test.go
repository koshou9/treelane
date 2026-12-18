package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/koshou9/treelane/internal/doctor"
	"github.com/koshou9/treelane/internal/fsutil"
	"github.com/koshou9/treelane/internal/proxy"
	"github.com/koshou9/treelane/internal/registry"
)

func TestSyncListReleaseRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	wt := filepath.Join(tmp, "my-app")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	regPath := filepath.Join(tmp, "state", "registry.json")

	// Pre-populate .env.local with secrets, comments, and a blank line.
	originalEnv := "STRIPE_SECRET_KEY=sk_test_roundtrip\n# keep this comment\n\nAPP_NAME=demo\n"
	envPath := filepath.Join(wt, ".env.local")
	if err := os.WriteFile(envPath, []byte(originalEnv), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "package.json"), []byte(`{"devDependencies":{"vite":"^6.0.0"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Empty list first.
	var stdout, stderr bytes.Buffer
	if code := run([]string{"ls", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("empty ls exit=%d stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "No active lanes registered." {
		t.Fatalf("unexpected empty ls output: %q", stdout.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"ls", "--json", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("empty ls --json exit=%d stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "[]" {
		t.Fatalf("expected [] for empty ls --json, got %q", stdout.String())
	}

	// Sync lane.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"sync", "--path", wt, "--branch", "feat/payments", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("sync exit=%d stderr=%q", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr on sync, got %q", stderr.String())
	}
	summary := stdout.String()
	for _, want := range []string{"url:", "ports:", "db:", "chrome:", "stack:", "env:", ".localhost", "node", "vite"} {
		if !strings.Contains(summary, want) {
			t.Errorf("sync summary missing %q:\n%s", want, summary)
		}
	}

	// Verify merged .env.local preserves user secrets and includes treelane vars.
	gotEnvBytes, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	gotEnv := string(gotEnvBytes)
	for _, want := range []string{
		"STRIPE_SECRET_KEY=sk_test_roundtrip",
		"# keep this comment",
		"APP_NAME=demo",
		"PORT=",
		"TREELANE_PORT_END=",
		"TREELANE_URL=",
		"TREELANE_DB_NAME=",
		"TREELANE_CHROME_PORT=",
		"TREELANE_BRANCH=feat/payments",
		"TREELANE_STACK=node",
		".localhost",
	} {
		if !strings.Contains(gotEnv, want) {
			t.Errorf(".env.local missing %q:\n%s", want, gotEnv)
		}
	}
	if strings.Contains(gotEnv, ".local\n") || strings.HasSuffix(gotEnv, ".local") {
		t.Errorf("found forbidden .local suffix in .env.local:\n%s", gotEnv)
	}

	// List human output.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"ls", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("ls exit=%d stderr=%q", code, stderr.String())
	}
	lsOut := stdout.String()
	for _, want := range []string{"BRANCH", "PORTS", "URL", "DB", "STACK", "PATH", "feat/payments", ".localhost", "node"} {
		if !strings.Contains(lsOut, want) {
			t.Errorf("ls output missing %q:\n%s", want, lsOut)
		}
	}

	// List JSON output.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"ls", "--json", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("ls --json exit=%d stderr=%q", code, stderr.String())
	}
	var lanes []registry.Lane
	if err := json.Unmarshal(stdout.Bytes(), &lanes); err != nil {
		t.Fatalf("invalid ls json: %v\n%s", err, stdout.String())
	}
	if len(lanes) != 1 {
		t.Fatalf("expected 1 lane, got %d", len(lanes))
	}
	if !strings.HasSuffix(lanes[0].URL, ".localhost:4080") {
		t.Fatalf("expected .localhost:4080 URL, got %q", lanes[0].URL)
	}

	// Release with --remove-env restores original bytes exactly.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"release", "--path", wt, "--remove-env", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("release exit=%d stderr=%q", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr on release, got %q", stderr.String())
	}
	afterRelease, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterRelease) != originalEnv {
		t.Fatalf("release --remove-env changed user env:\ngot:  %q\nwant: %q", string(afterRelease), originalEnv)
	}

	// Confirm lane removed.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"ls", "--json", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("post-release ls exit=%d stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "[]" {
		t.Fatalf("expected [] after release, got %q", stdout.String())
	}

	// Non-trailing-newline input preserves all user lines/secrets across sync + release --remove-env.
	noNL := "STRIPE_SECRET_KEY=sk_test_nonl\nAPP_NAME=demo"
	noNLEnv := filepath.Join(wt, ".env.nonl")
	if err := os.WriteFile(noNLEnv, []byte(noNL), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"sync", "--path", wt, "--branch", "feat/payments", "--env-file", ".env.nonl", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("sync .env.nonl exit=%d stderr=%q", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"release", "--path", wt, "--env-file", ".env.nonl", "--remove-env", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("release .env.nonl exit=%d stderr=%q", code, stderr.String())
	}
	afterNoNL, err := os.ReadFile(noNLEnv)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterNoNL) != noNL+"\n" {
		t.Fatalf("non-newline env content changed unexpectedly:\ngot:  %q\nwant: %q", string(afterNoNL), noNL+"\n")
	}
}

func TestSyncJSONQuietAndNoEnv(t *testing.T) {
	tmp := t.TempDir()
	wt := filepath.Join(tmp, "proj")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	regPath := filepath.Join(tmp, "registry.json")

	// --no-env --json
	var stdout, stderr bytes.Buffer
	if code := run([]string{"sync", "--path", wt, "--branch", "main", "--no-env", "--json", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("sync --no-env --json exit=%d stderr=%q", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr, got %q", stderr.String())
	}
	var out syncOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, stdout.String())
	}
	if out.EnvFile != "" {
		t.Fatalf("expected empty env_file with --no-env, got %q", out.EnvFile)
	}
	if out.Lane.PortStart <= 0 || out.Lane.PortEnd < out.Lane.PortStart {
		t.Fatalf("invalid port range: %+v", out.Lane)
	}
	if _, err := os.Stat(filepath.Join(wt, ".env.local")); !os.IsNotExist(err) {
		t.Fatalf("expected .env.local not to be created with --no-env")
	}

	// --quiet with absolute --env-file
	absEnv := filepath.Join(tmp, "custom.env")
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"sync", "--path", wt, "--branch", "main", "--env-file", absEnv, "--quiet", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("sync --quiet exit=%d stderr=%q", code, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("expected empty stdout with --quiet, got %q", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr with --quiet, got %q", stderr.String())
	}
	data, err := os.ReadFile(absEnv)
	if err != nil {
		t.Fatalf("expected custom env file created: %v", err)
	}
	if !strings.Contains(string(data), "PORT=") {
		t.Fatalf("expected PORT in custom env file:\n%s", string(data))
	}
}

func TestSyncGitWorktreeAutoDetect(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	tmp := t.TempDir()
	mainRepo := filepath.Join(tmp, "awesome-repo")
	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	runGit(mainRepo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(mainRepo, "go.mod"), []byte("module example.com/test\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(mainRepo, "add", ".")
	runGit(mainRepo, "commit", "-m", "init")

	linkedWT := filepath.Join(tmp, "wt-feature")
	runGit(mainRepo, "worktree", "add", "-b", "feat/git-detect", linkedWT)

	regPath := filepath.Join(tmp, "reg.json")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"sync", "--path", linkedWT, "--json", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("sync linked worktree exit=%d stderr=%q", code, stderr.String())
	}

	var out syncOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, stdout.String())
	}
	if out.Lane.Branch != "feat/git-detect" {
		t.Errorf("branch = %q, want feat/git-detect", out.Lane.Branch)
	}
	if out.Lane.RepoName != "awesome-repo" {
		t.Errorf("repo_name = %q, want awesome-repo", out.Lane.RepoName)
	}
	if out.Stack.Primary != "go" {
		t.Errorf("stack = %q, want go", out.Stack.Primary)
	}
}

func TestSyncConcurrent20(t *testing.T) {
	const count = 20
	tmp := t.TempDir()
	regPath := filepath.Join(tmp, "registry.json")

	dirs := make([]string, count)
	for i := 0; i < count; i++ {
		dir := filepath.Join(tmp, fmt.Sprintf("wt-%02d", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		secret := fmt.Sprintf("STRIPE_SECRET_KEY=sk_test_%02d\n", i)
		if err := os.WriteFile(filepath.Join(dir, ".env.local"), []byte(secret), 0o600); err != nil {
			t.Fatal(err)
		}
		dirs[i] = dir
	}

	results := make([]syncOutput, count)
	errs := make([]string, count)

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			var stdout, stderr bytes.Buffer
			code := run([]string{
				"sync",
				"--path", dirs[idx],
				"--branch", fmt.Sprintf("feat/%02d", idx),
				"--registry", regPath,
				"--json",
			}, &stdout, &stderr)
			if code != 0 {
				errs[idx] = fmt.Sprintf("exit=%d stderr=%q", code, stderr.String())
				return
			}
			if stderr.Len() != 0 {
				errs[idx] = fmt.Sprintf("unexpected stderr=%q", stderr.String())
				return
			}
			var out syncOutput
			if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
				errs[idx] = fmt.Sprintf("json error: %v (%q)", err, stdout.String())
				return
			}
			results[idx] = out
		}(i)
	}
	close(start)
	wg.Wait()

	for i, e := range errs {
		if e != "" {
			t.Fatalf("worker %d failed: %s", i, e)
		}
	}

	type portRange struct {
		start int
		end   int
	}
	ranges := make([]portRange, 0, count)
	for i, r := range results {
		if !strings.HasSuffix(r.Lane.URL, ".localhost:4080") {
			t.Errorf("lane %d URL = %q, want .localhost:4080 suffix", i, r.Lane.URL)
		}
		ranges = append(ranges, portRange{start: r.Lane.PortStart, end: r.Lane.PortEnd})
		data, err := os.ReadFile(filepath.Join(dirs[i], ".env.local"))
		if err != nil {
			t.Fatalf("read env %d: %v", i, err)
		}
		wantSecret := fmt.Sprintf("STRIPE_SECRET_KEY=sk_test_%02d", i)
		if !strings.Contains(string(data), wantSecret) {
			t.Errorf("lane %d lost secret %q", i, wantSecret)
		}
	}

	sort.Slice(ranges, func(i, j int) bool {
		return ranges[i].start < ranges[j].start
	})
	for i := 1; i < len(ranges); i++ {
		if ranges[i].start <= ranges[i-1].end {
			t.Fatalf("overlapping port ranges: %+v and %+v", ranges[i-1], ranges[i])
		}
	}

	var stdout, stderr bytes.Buffer
	if code := run([]string{"ls", "--json", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("ls --json exit=%d stderr=%q", code, stderr.String())
	}
	var lanes []registry.Lane
	if err := json.Unmarshal(stdout.Bytes(), &lanes); err != nil {
		t.Fatalf("invalid ls json: %v", err)
	}
	if len(lanes) != count {
		t.Fatalf("expected %d persisted lanes, got %d", count, len(lanes))
	}
}

func TestLockMutualExclusionTimeoutAndExitCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test requires POSIX sh")
	}

	tmp := t.TempDir()
	regPath := filepath.Join(tmp, "registry.json")
	logFile := filepath.Join(tmp, "events.log")

	// Mutual exclusion: two overlapping invocations must serialize completely.
	script := `echo "enter:$1" >> "$2"; sleep 0.15; echo "exit:$1" >> "$2"`
	codes := make([]int, 2)
	var stderrs [2]bytes.Buffer
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			var stdout bytes.Buffer
			id := fmt.Sprintf("%d", idx)
			codes[idx] = run([]string{
				"lock", "staging-deploy",
				"--timeout", "5s",
				"--registry", regPath,
				"--", "sh", "-c", script, "sh", id, logFile,
			}, &stdout, &stderrs[idx])
		}(i)
	}
	close(start)
	wg.Wait()

	for i := 0; i < 2; i++ {
		if codes[i] != 0 {
			t.Fatalf("lock worker %d exit=%d stderr=%q", i, codes[i], stderrs[i].String())
		}
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 event lines, got %v", lines)
	}
	firstID := strings.TrimPrefix(lines[0], "enter:")
	if lines[0] != "enter:"+firstID || lines[1] != "exit:"+firstID {
		t.Fatalf("overlapping lock execution detected: %v", lines)
	}
	secondID := strings.TrimPrefix(lines[2], "enter:")
	if lines[2] != "enter:"+secondID || lines[3] != "exit:"+secondID || firstID == secondID {
		t.Fatalf("unexpected second lock execution: %v", lines)
	}

	// Timeout: hold lock longer than contender's timeout.
	holderDone := make(chan int, 1)
	holderStarted := filepath.Join(tmp, "holder-started")
	go func() {
		var out, errBuf bytes.Buffer
		holderDone <- run([]string{
			"lock", "deploy",
			"--timeout", "3s",
			"--registry", regPath,
			"--", "sh", "-c", `touch "$1"; sleep 0.5`, "sh", holderStarted,
		}, &out, &errBuf)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(holderStarted); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("lock holder never started")
		}
		time.Sleep(10 * time.Millisecond)
	}

	var out, errBuf bytes.Buffer
	timeoutCode := run([]string{
		"lock", "deploy",
		"--timeout", "120ms",
		"--registry", regPath,
		"--", "echo", "should_fail",
	}, &out, &errBuf)
	if timeoutCode == 0 {
		t.Fatalf("expected non-zero exit on lock timeout, stdout=%q", out.String())
	}
	if out.Len() != 0 {
		t.Fatalf("timed-out command should not have run, got stdout=%q", out.String())
	}
	if errBuf.Len() == 0 {
		t.Fatalf("expected error message on stderr for lock timeout")
	}
	if hc := <-holderDone; hc != 0 {
		t.Fatalf("lock holder exited with %d", hc)
	}

	// Exit code propagation + flags before resource.
	out.Reset()
	errBuf.Reset()
	exitCode := run([]string{
		"lock", "--timeout", "2s", "--registry", regPath, "deploy",
		"--", "sh", "-c", "exit 42",
	}, &out, &errBuf)
	if exitCode != 42 {
		t.Fatalf("expected child exit code 42, got %d (stderr=%q)", exitCode, errBuf.String())
	}
	if errBuf.Len() != 0 {
		t.Fatalf("expected empty stderr from treelane on child exit code, got %q", errBuf.String())
	}
}

func TestVersionHelpAndErrors(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"version"}, &stdout, &stderr); code != 0 {
		t.Fatalf("version exit=%d stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "treelane v0.1.0" {
		t.Fatalf("unexpected version: %q", stdout.String())
	}

	for _, flag := range []string{"help", "-h", "--help"} {
		stdout.Reset()
		stderr.Reset()
		if code := run([]string{flag}, &stdout, &stderr); code != 0 {
			t.Fatalf("%s exit=%d stderr=%q", flag, code, stderr.String())
		}
		helpText := stdout.String()
		for _, want := range []string{"sync", "ls", "release", "lock", "doctor", "hook", "claude-hook", "version", "proxy"} {
			if !strings.Contains(helpText, want) {
				t.Errorf("%s output missing %q", flag, want)
			}
		}
	}

	badCases := [][]string{
		{},
		{"nonexistent"},
		{"sync", "--port-width", "0"},
		{"lock", "deploy"},
		{"lock", "deploy", "--"},
		{"lock", "--", "echo", "hi"},
		{"lock", "deploy", "--timeout", "0s", "--", "echo", "hi"},
		{"doctor", "--stale-age", "0s"},
		{"hook"},
		{"claude-hook"},
		{"claude-hook", "bogus"},
	}
	for _, tc := range badCases {
		stdout.Reset()
		stderr.Reset()
		if code := run(tc, &stdout, &stderr); code == 0 {
			t.Errorf("expected non-zero exit for args %v", tc)
		}
		if stderr.Len() == 0 {
			t.Errorf("expected stderr message for args %v", tc)
		}
	}
}

func initTestGitRepo(t *testing.T, dir string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, dir, "add", ".")
	runTestGit(t, dir, "commit", "-m", "init")
}

func runTestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func TestSyncLinkedWorktreeIsolation(t *testing.T) {
	tmp := t.TempDir()
	mainRepo := filepath.Join(tmp, "iso-app")
	initTestGitRepo(t, mainRepo)

	if err := os.WriteFile(filepath.Join(mainRepo, "package.json"), []byte(`{"devDependencies":{"vite":"^6.0.0"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, "compose.yaml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, mainRepo, "add", "package.json", "compose.yaml")
	runTestGit(t, mainRepo, "commit", "-m", "add stack files")

	// Untracked local assets: node_modules, SQLite DB, and base .env.local.
	if err := os.MkdirAll(filepath.Join(mainRepo, "node_modules", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, "node_modules", "pkg", "index.js"), []byte("module.exports = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(mainRepo, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	mainDB := filepath.Join(mainRepo, "data", "app.db")
	if err := os.WriteFile(mainDB, []byte("main-db-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	mainEnv := "STRIPE_SECRET_KEY=sk_main\nDATABASE_URL=postgres://u:p@127.0.0.1:5432/app?sslmode=disable\n"
	if err := os.WriteFile(filepath.Join(mainRepo, ".env.local"), []byte(mainEnv), 0o600); err != nil {
		t.Fatal(err)
	}

	wt := filepath.Join(tmp, "wt-iso")
	runTestGit(t, mainRepo, "worktree", "add", "-b", "feat/iso", wt)

	regPath := filepath.Join(tmp, "state", "registry.json")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"sync", "--path", wt, "--deps", "auto", "--json", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("sync exit=%d stderr=%q", code, stderr.String())
	}

	var out syncOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, stdout.String())
	}
	if len(out.Deps) == 0 {
		t.Fatalf("expected node_modules in deps result, got empty")
	}
	if _, err := os.Stat(filepath.Join(wt, "node_modules", "pkg", "index.js")); err != nil {
		t.Fatalf("expected node_modules synced in worktree: %v", err)
	}

	wtDB := filepath.Join(wt, "data", "app.db")
	if err := os.WriteFile(wtDB, []byte("wt-db-mutated"), 0o644); err != nil {
		t.Fatalf("expected SQLite DB copied to worktree: %v", err)
	}
	mainDBAfter, err := os.ReadFile(mainDB)
	if err != nil {
		t.Fatal(err)
	}
	if string(mainDBAfter) != "main-db-v1" {
		t.Fatalf("mutating worktree DB altered main DB: %q", string(mainDBAfter))
	}

	wtEnvBytes, err := os.ReadFile(filepath.Join(wt, ".env.local"))
	if err != nil {
		t.Fatal(err)
	}
	wtEnv := string(wtEnvBytes)
	wantDBURL := fmt.Sprintf("TREELANE_DATABASE_URL=postgres://u:p@127.0.0.1:5432/%s?sslmode=disable", out.Lane.DBName)
	for _, want := range []string{
		"TREELANE_CHROME_USER_DATA_DIR=",
		"COMPOSE_PROJECT_NAME=" + out.Lane.Slug,
		wantDBURL,
	} {
		if !strings.Contains(wtEnv, want) {
			t.Errorf("worktree .env.local missing %q:\n%s", want, wtEnv)
		}
	}
	mainEnvAfter, err := os.ReadFile(filepath.Join(mainRepo, ".env.local"))
	if err != nil {
		t.Fatal(err)
	}
	if string(mainEnvAfter) != mainEnv {
		t.Fatalf("main repo .env.local was modified:\ngot:  %q\nwant: %q", string(mainEnvAfter), mainEnv)
	}
}

func TestDoctorScanAndFix(t *testing.T) {
	tmp := t.TempDir()
	regPath := filepath.Join(tmp, "state", "registry.json")
	staleWT := filepath.Join(tmp, "gone-wt")
	if err := os.MkdirAll(staleWT, 0o755); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := run([]string{"sync", "--path", staleWT, "--branch", "feat/gone", "--no-env", "--json", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("sync exit=%d stderr=%q", code, stderr.String())
	}
	var out syncOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	chromeDir := filepath.Join(filepath.Dir(regPath), "chrome", out.Lane.Slug)
	if err := os.MkdirAll(chromeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(staleWT); err != nil {
		t.Fatal(err)
	}

	staleRepo := filepath.Join(tmp, "stale-repo")
	if err := os.MkdirAll(filepath.Join(staleRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	staleLock := filepath.Join(staleRepo, ".git", "index.lock")
	if err := os.WriteFile(staleLock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	staleLockCanon, err := fsutil.CanonicalPath(staleLock)
	if err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-15 * time.Minute)
	if err := os.Chtimes(staleLock, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	freshRepo := filepath.Join(tmp, "fresh-repo")
	if err := os.MkdirAll(filepath.Join(freshRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	freshLock := filepath.Join(freshRepo, ".git", "index.lock")
	if err := os.WriteFile(freshLock, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"doctor", "--path", staleRepo, "--stale-age", "5m", "--json", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("doctor exit=%d stderr=%q", code, stderr.String())
	}
	var scanRep doctor.Report
	if err := json.Unmarshal(stdout.Bytes(), &scanRep); err != nil {
		t.Fatalf("invalid doctor json: %v\n%s", err, stdout.String())
	}
	var sawStaleLane, sawStaleLock bool
	for _, f := range scanRep.Findings {
		if f.Kind == "stale_lane" {
			sawStaleLane = true
		}
		if f.Kind == "stale_git_lock" && f.Target == staleLockCanon {
			sawStaleLock = true
		}
	}
	if !sawStaleLane || !sawStaleLock {
		t.Fatalf("expected stale_lane and stale_git_lock, got %+v", scanRep.Findings)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"doctor", "--fix", "--path", staleRepo, "--stale-age", "5m", "--json", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("doctor --fix exit=%d stderr=%q", code, stderr.String())
	}
	if _, err := os.Stat(staleLock); !os.IsNotExist(err) {
		t.Fatalf("expected stale index.lock removed")
	}
	if _, err := os.Stat(chromeDir); !os.IsNotExist(err) {
		t.Fatalf("expected chrome dir removed")
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"doctor", "--fix", "--path", freshRepo, "--stale-age", "5m", "--json", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("doctor fresh repo exit=%d stderr=%q", code, stderr.String())
	}
	if _, err := os.Stat(freshLock); err != nil {
		t.Fatalf("expected fresh index.lock preserved, got err=%v", err)
	}
}

func TestHookRenderAndInstall(t *testing.T) {
	for _, host := range []string{"claude", "cursor", "worktrunk", "generic"} {
		var stdout, stderr bytes.Buffer
		if code := run([]string{"hook", host}, &stdout, &stderr); code != 0 {
			t.Fatalf("hook %s exit=%d stderr=%q", host, code, stderr.String())
		}
		if strings.TrimSpace(stdout.String()) == "" {
			t.Fatalf("hook %s returned empty recipe", host)
		}
	}

	repo := t.TempDir()
	claudeDir := filepath.Join(repo, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(claudeDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{"permissions":{"allow":["Read"]}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := run([]string{"hook", "claude", "--install", "--path", repo}, &stdout, &stderr); code != 0 {
		t.Fatalf("hook claude --install exit=%d stderr=%q", code, stderr.String())
	}
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"permissions"`) || !strings.Contains(string(data), "WorktreeCreate") {
		t.Fatalf("unexpected claude settings:\n%s", string(data))
	}
	stdout.Reset()
	if code := run([]string{"hook", "claude", "--install", "--path", repo}, &stdout, &stderr); code != 0 {
		t.Fatalf("hook claude --install (2nd) exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "unchanged") {
		t.Fatalf("expected unchanged on 2nd install, got %q", stdout.String())
	}

	stdout.Reset()
	if code := run([]string{"hook", "cursor", "--install", "--path", repo}, &stdout, &stderr); code != 0 {
		t.Fatalf("hook cursor --install exit=%d stderr=%q", code, stderr.String())
	}
	stdout.Reset()
	if code := run([]string{"hook", "cursor", "--install", "--path", repo}, &stdout, &stderr); code != 0 {
		t.Fatalf("hook cursor --install (2nd) exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "unchanged") {
		t.Fatalf("expected unchanged on 2nd cursor install, got %q", stdout.String())
	}
}

func TestClaudeHookCreateAndRemove(t *testing.T) {
	tmp := t.TempDir()
	mainRepo := filepath.Join(tmp, "claude-repo")
	initTestGitRepo(t, mainRepo)
	regPath := filepath.Join(tmp, "state", "registry.json")

	createIn := strings.NewReader(fmt.Sprintf(`{"name":"hook-a","cwd":%q}`, mainRepo))
	var stdout, stderr bytes.Buffer
	if code := runWithStdin([]string{"claude-hook", "create", "--registry", regPath}, createIn, &stdout, &stderr); code != 0 {
		t.Fatalf("claude-hook create exit=%d stderr=%q", code, stderr.String())
	}
	lines := strings.Split(strings.TrimSuffix(stdout.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected strictly 1 stdout line, got %d: %q", len(lines), stdout.String())
	}
	wtPath := lines[0]
	if !filepath.IsAbs(wtPath) || filepath.Clean(wtPath) != wtPath || strings.Contains(wtPath, "/../") || strings.Contains(wtPath, "/./") {
		t.Fatalf("expected clean absolute canonical path, got %q", wtPath)
	}
	if _, err := os.Stat(filepath.Join(wtPath, ".env.local")); err != nil {
		t.Fatalf("expected synced .env.local in created worktree: %v", err)
	}

	removeIn := strings.NewReader(fmt.Sprintf(`{"worktree_path":%q}`, wtPath))
	stdout.Reset()
	stderr.Reset()
	if code := runWithStdin([]string{"claude-hook", "remove", "--registry", regPath}, removeIn, &stdout, &stderr); code != 0 {
		t.Fatalf("claude-hook remove exit=%d stderr=%q", code, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"ls", "--json", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("ls --json exit=%d stderr=%q", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "[]" {
		t.Fatalf("expected [] after claude-hook remove, got %q", stdout.String())
	}
	if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
		t.Fatalf("expected removed worktree dir, got err=%v", err)
	}
}

func TestProxyHelpAndErrors(t *testing.T) {
	for _, flagArg := range []string{"-h", "--help"} {
		var stdout, stderr bytes.Buffer
		if code := run([]string{"proxy", flagArg}, &stdout, &stderr); code != 0 {
			t.Fatalf("proxy %s exit=%d stderr=%q", flagArg, code, stderr.String())
		}
		helpOut := stdout.String() + stderr.String()
		for _, want := range []string{"-addr", "-registry", "-quiet"} {
			if !strings.Contains(helpOut, want) {
				t.Errorf("proxy %s output missing %q:\n%s", flagArg, want, helpOut)
			}
		}
	}

	badCases := [][]string{
		{"proxy", "extra-arg"},
		{"proxy", "--addr", ""},
		{"proxy", "--addr", "   "},
		{"proxy", "--unknown-flag"},
	}
	for _, tc := range badCases {
		var stdout, stderr bytes.Buffer
		if code := run(tc, &stdout, &stderr); code != 2 {
			t.Errorf("expected exit 2 for %v, got %d (stderr=%q)", tc, code, stderr.String())
		}
		if stderr.Len() == 0 {
			t.Errorf("expected stderr output for %v", tc)
		}
	}
}

func TestProxyEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	wt := filepath.Join(tmp, "proxy-app")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	regPath := filepath.Join(tmp, "state", "registry.json")

	var syncOut, syncErr bytes.Buffer
	if code := run([]string{"sync", "--path", wt, "--branch", "feat/proxy-e2e", "--no-env", "--json", "--registry", regPath}, &syncOut, &syncErr); code != 0 {
		t.Fatalf("sync exit=%d stderr=%q", code, syncErr.String())
	}
	var synced syncOutput
	if err := json.Unmarshal(syncOut.Bytes(), &synced); err != nil {
		t.Fatalf("invalid sync json: %v\n%s", err, syncOut.String())
	}
	parsedLaneURL, err := url.Parse(synced.Lane.URL)
	if err != nil {
		t.Fatalf("invalid lane URL %q: %v", synced.Lane.URL, err)
	}
	if !strings.HasSuffix(synced.Lane.URL, ".localhost:4080") {
		t.Fatalf("expected .localhost:4080 lane URL, got %q", synced.Lane.URL)
	}
	laneHost := parsedLaneURL.Hostname()
	if !strings.HasSuffix(laneHost, ".localhost") {
		t.Fatalf("expected .localhost host, got %q", laneHost)
	}

	if synced.Lane.PortStart < 4100 {
		t.Fatalf("expected pool port >= 4100, got %d", synced.Lane.PortStart)
	}

	// Bind an ephemeral port to avoid colliding with parallel test packages using pool port 4100.
	backendLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen backend on ephemeral port: %v", err)
	}
	backendPort := backendLn.Addr().(*net.TCPAddr).Port
	regRaw, err := os.ReadFile(regPath)
	if err != nil {
		t.Fatalf("read registry: %v", err)
	}
	var regMap map[string]any
	if err := json.Unmarshal(regRaw, &regMap); err != nil {
		t.Fatalf("parse registry: %v", err)
	}
	lanesMap := regMap["lanes"].(map[string]any)
	for _, entry := range lanesMap {
		lane := entry.(map[string]any)
		lane["port_start"] = backendPort
		lane["port_end"] = backendPort + 9
	}
	updatedReg, err := json.Marshal(regMap)
	if err != nil {
		t.Fatalf("marshal updated registry: %v", err)
	}
	if err := os.WriteFile(regPath, updatedReg, 0o600); err != nil {
		t.Fatalf("write updated registry: %v", err)
	}
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Backend", "treelane-test")
		fmt.Fprintf(w, "ok host=%s xfh=%s path=%s", r.Host, r.Header.Get("X-Forwarded-Host"), r.URL.Path)
	}))
	backend.Listener = backendLn
	backend.Start()
	defer backend.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	exitCh := make(chan int, 1)
	go func() {
		code := runProxyWithContext(ctx, []string{"--addr", "127.0.0.1:0", "--registry", regPath}, pw, &stderr)
		_ = pw.Close()
		exitCh <- code
	}()

	linesCh := make(chan string, 8)
	go func() {
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			linesCh <- sc.Text()
		}
		close(linesCh)
	}()

	var boundAddr string
	var startupLines []string
	deadline := time.After(5 * time.Second)
	for len(startupLines) < 3 {
		select {
		case line, ok := <-linesCh:
			if !ok {
				code := <-exitCh
				t.Fatalf("proxy exited prematurely (code=%d) stderr=%q lines=%v", code, stderr.String(), startupLines)
			}
			startupLines = append(startupLines, line)
			if strings.HasPrefix(line, "listening:") {
				boundAddr = strings.TrimSpace(strings.TrimPrefix(line, "listening:"))
			}
		case <-deadline:
			cancel()
			t.Fatalf("timed out waiting for proxy startup; got lines=%v", startupLines)
		}
	}
	if boundAddr == "" {
		cancel()
		t.Fatalf("missing listening address in startup output: %v", startupLines)
	}
	startupText := strings.Join(startupLines, "\n")
	if !strings.Contains(startupText, "http://"+boundAddr) || !strings.Contains(startupText, "routes:") {
		cancel()
		t.Fatalf("unexpected proxy startup output:\n%s", startupText)
	}

	client := &http.Client{Timeout: 5 * time.Second}

	// 1. Proxy request by Host: <branch>.<repo>.localhost
	req, err := http.NewRequest(http.MethodGet, "http://"+boundAddr+"/hello", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = laneHost
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("proxy request failed: %v", err)
	}
	bodyBytes, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxy status = %d, want 200 (body=%q)", resp.StatusCode, string(bodyBytes))
	}
	if resp.Header.Get("X-Backend") != "treelane-test" {
		t.Fatalf("missing X-Backend header, got %q", resp.Header.Get("X-Backend"))
	}
	body := string(bodyBytes)
	for _, want := range []string{"ok host=" + laneHost, "xfh=" + laneHost, "path=/hello"} {
		if !strings.Contains(body, want) {
			t.Errorf("proxied body missing %q: %q", want, body)
		}
	}

	// 2. Inspect /_treelane/routes on bare loopback host.
	routesResp, err := client.Get("http://" + boundAddr + "/_treelane/routes")
	if err != nil {
		t.Fatalf("routes request failed: %v", err)
	}
	routesBody, err := io.ReadAll(routesResp.Body)
	routesResp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if routesResp.StatusCode != http.StatusOK {
		t.Fatalf("routes status = %d, want 200 (body=%q)", routesResp.StatusCode, string(routesBody))
	}
	var routes []proxy.Route
	if err := json.Unmarshal(routesBody, &routes); err != nil {
		t.Fatalf("invalid routes json: %v\n%s", err, string(routesBody))
	}
	if len(routes) != 1 {
		t.Fatalf("expected 1 route, got %d (%+v)", len(routes), routes)
	}
	if routes[0].Host != laneHost || routes[0].Port != backendPort || routes[0].Branch != "feat/proxy-e2e" {
		t.Fatalf("unexpected route: %+v", routes[0])
	}

	// 3. Release lane and confirm live reload removes route (404).
	var relOut, relErr bytes.Buffer
	if code := run([]string{"release", "--path", wt, "--registry", regPath}, &relOut, &relErr); code != 0 {
		t.Fatalf("release exit=%d stderr=%q", code, relErr.String())
	}
	reqAfter, err := http.NewRequest(http.MethodGet, "http://"+boundAddr+"/hello", nil)
	if err != nil {
		t.Fatal(err)
	}
	reqAfter.Host = laneHost
	respAfter, err := client.Do(reqAfter)
	if err != nil {
		t.Fatalf("post-release proxy request failed: %v", err)
	}
	respAfter.Body.Close()
	if respAfter.StatusCode != http.StatusNotFound {
		t.Fatalf("post-release status = %d, want 404", respAfter.StatusCode)
	}

	// 4. Cancel context and verify clean shutdown (exit 0).
	cancel()
	select {
	case code := <-exitCh:
		if code != 0 {
			t.Fatalf("proxy shutdown exit=%d, want 0 (stderr=%q)", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for proxy shutdown")
	}
	for range linesCh {
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr on clean proxy run, got %q", stderr.String())
	}
}

func TestLockSignalHoldAndExitCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX signal test skipped on windows")
	}

	tmp := t.TempDir()
	bin := filepath.Join(tmp, "treelane")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build treelane: %v\n%s", err, string(out))
	}

	regPath := filepath.Join(tmp, "registry.json")
	readyFile := filepath.Join(tmp, "ready")
	logFile := filepath.Join(tmp, "events.log")

	// Child catches TERM, waits before exiting, and records both events.
	script := `trap 'echo got-term >> "$2"; sleep 0.3; echo exiting >> "$2"; exit 0' TERM; touch "$1"; i=0; while [ "$i" -lt 100 ]; do sleep 0.05; i=$((i+1)); done`
	cmd := exec.Command(bin, "lock", "deploy", "--timeout", "5s", "--registry", regPath, "--", "sh", "-c", script, "sh", readyFile, logFile)
	var cmdOut, cmdErr bytes.Buffer
	cmd.Stdout = &cmdOut
	cmd.Stderr = &cmdErr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start lock holder: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatalf("child never became ready (stderr=%q)", cmdErr.String())
		}
		time.Sleep(15 * time.Millisecond)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	// Give the signal a brief moment to propagate to child while child sleeps 300ms.
	time.Sleep(50 * time.Millisecond)

	// Contender MUST fail to acquire lock while child is still draining.
	var contOut, contErr bytes.Buffer
	contCode := run([]string{"lock", "deploy", "--timeout", "50ms", "--registry", regPath, "--", "echo", "stolen"}, &contOut, &contErr)
	if contCode == 0 {
		t.Fatalf("contender acquired lock while child was still running after SIGTERM")
	}
	if contOut.Len() != 0 {
		t.Fatalf("contender ran command prematurely: %q", contOut.String())
	}

	if err := cmd.Wait(); err != nil {
		t.Fatalf("lock holder exited with error: %v (stderr=%q)", err, cmdErr.String())
	}
	logBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read events log: %v", err)
	}
	logText := string(logBytes)
	if !strings.Contains(logText, "got-term") || !strings.Contains(logText, "exiting") {
		t.Fatalf("expected child to receive SIGTERM and finish gracefully, got log=%q", logText)
	}

	// Lock should be released once child exited.
	contOut.Reset()
	contErr.Reset()
	if code := run([]string{"lock", "deploy", "--timeout", "1s", "--registry", regPath, "--", "echo", "ok"}, &contOut, &contErr); code != 0 {
		t.Fatalf("post-exit lock acquire failed: exit=%d stderr=%q", code, contErr.String())
	}

	// Signal-killed child propagates 128 + signal (SIGKILL=9 -> 137).
	var sigOut, sigErr bytes.Buffer
	sigCode := run([]string{"lock", "sigkill-test", "--timeout", "2s", "--registry", regPath, "--", "sh", "-c", "kill -9 $$"}, &sigOut, &sigErr)
	if sigCode != 128+int(syscall.SIGKILL) {
		t.Fatalf("expected exit code %d for SIGKILL child, got %d (stderr=%q)", 128+int(syscall.SIGKILL), sigCode, sigErr.String())
	}
}

func TestSyncMonorepoSubdirDoesNotIsolate(t *testing.T) {
	tmp := t.TempDir()
	mainRepo := filepath.Join(tmp, "mono")
	initTestGitRepo(t, mainRepo)

	sub := filepath.Join(mainRepo, "apps", "web")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "package.json"), []byte(`{"name":"web"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(mainRepo, "node_modules", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, "node_modules", "pkg", "index.js"), []byte("module.exports=1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(mainRepo, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainRepo, "data", "app.db"), []byte("sqlite"), 0o644); err != nil {
		t.Fatal(err)
	}

	regPath := filepath.Join(tmp, "state", "registry.json")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"sync", "--path", sub, "--deps", "auto", "--no-env", "--json", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("sync subdir exit=%d stderr=%q", code, stderr.String())
	}
	var out syncOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, stdout.String())
	}
	if len(out.Deps) != 0 {
		t.Fatalf("expected no deps synced for monorepo subdir, got %+v", out.Deps)
	}
	if len(out.SQLite) != 0 {
		t.Fatalf("expected no sqlite copied for monorepo subdir, got %+v", out.SQLite)
	}
	if _, err := os.Stat(filepath.Join(sub, "node_modules")); !os.IsNotExist(err) {
		t.Fatalf("expected node_modules not cloned into monorepo subdir")
	}
	if _, err := os.Stat(filepath.Join(sub, "data", "app.db")); !os.IsNotExist(err) {
		t.Fatalf("expected sqlite not copied into monorepo subdir")
	}
}

func TestSyncInvalidDepsDoesNotMutateRegistry(t *testing.T) {
	tmp := t.TempDir()
	wt := filepath.Join(tmp, "wt")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	regPath := filepath.Join(tmp, "state", "registry.json")

	var stdout, stderr bytes.Buffer
	if code := run([]string{"sync", "--path", wt, "--deps", "invalid", "--registry", regPath}, &stdout, &stderr); code != 2 {
		t.Fatalf("sync --deps invalid exit=%d, want 2 (stderr=%q)", code, stderr.String())
	}
	if _, err := os.Stat(regPath); !os.IsNotExist(err) {
		t.Fatalf("expected registry not created on invalid --deps, err=%v", err)
	}

	stdout.Reset()
	stderr.Reset()
	createIn := strings.NewReader(fmt.Sprintf(`{"name":"hook-bad","cwd":%q}`, wt))
	if code := runWithStdin([]string{"claude-hook", "create", "--deps", "invalid", "--registry", regPath}, createIn, &stdout, &stderr); code != 2 {
		t.Fatalf("claude-hook create --deps invalid exit=%d, want 2 (stderr=%q)", code, stderr.String())
	}
	if _, err := os.Stat(regPath); !os.IsNotExist(err) {
		t.Fatalf("expected registry not created on claude-hook invalid --deps, err=%v", err)
	}
}

func TestDoctorFlagsAndFailureExit(t *testing.T) {
	tmp := t.TempDir()
	regPath := filepath.Join(tmp, "state", "registry.json")

	// --kill-orphans without --fix -> exit 2
	var stdout, stderr bytes.Buffer
	if code := run([]string{"doctor", "--kill-orphans", "--registry", regPath}, &stdout, &stderr); code != 2 {
		t.Fatalf("doctor --kill-orphans exit=%d, want 2 (stderr=%q)", code, stderr.String())
	}

	// --path pointing to nonexistent dir -> exit 1
	stdout.Reset()
	stderr.Reset()
	missing := filepath.Join(tmp, "does-not-exist")
	if code := run([]string{"doctor", "--path", missing, "--registry", regPath}, &stdout, &stderr); code != 1 {
		t.Fatalf("doctor --path nonexistent exit=%d, want 1 (stderr=%q)", code, stderr.String())
	}

	// --path pointing to a regular file -> exit 1
	regularFile := filepath.Join(tmp, "not-a-dir.txt")
	if err := os.WriteFile(regularFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"doctor", "--path", regularFile, "--registry", regPath}, &stdout, &stderr); code != 1 {
		t.Fatalf("doctor --path regular file exit=%d, want 1 (stderr=%q)", code, stderr.String())
	}

	if !doctor.ProbeSupported() || runtime.GOOS == "windows" {
		return
	}

	// Verify failure via a non-removable chrome directory (read-only parent).
	staleWT := filepath.Join(tmp, "deleted-wt")
	if err := os.MkdirAll(staleWT, 0o755); err != nil {
		t.Fatal(err)
	}
	store := registry.Open(regPath)
	if _, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     staleWT,
		RepoName:     "docfail",
		WorktreePath: staleWT,
		Branch:       "feat/fail",
	}); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		t.Skip("chmod 0o500 cannot block root")
	}
	lane, found, err := store.Get(staleWT)
	if err != nil || !found {
		t.Fatalf("expected lane registered: found=%v err=%v", found, err)
	}
	chromeBase := filepath.Join(store.StateDir(), "chrome")
	chromeDir := filepath.Join(chromeBase, lane.Slug)
	innerFile := filepath.Join(chromeDir, "locked")
	if err := os.MkdirAll(chromeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(innerFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(chromeDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(chromeDir, 0o700)
	})
	if err := os.RemoveAll(staleWT); err != nil {
		t.Fatal(err)
	}

	stdout.Reset()
	stderr.Reset()
	code := run([]string{"doctor", "--fix", "--json", "--registry", regPath}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("doctor --fix with failed chrome cleanup exit=%d, want 1 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	var rep doctor.Report
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("invalid doctor json: %v\n%s", err, stdout.String())
	}
	if rep.Failed == 0 {
		t.Fatalf("expected Failed > 0 in doctor report, got %+v", rep)
	}
}

func TestReleaseCleansSafeChromeDir(t *testing.T) {
	tmp := t.TempDir()
	regPath := filepath.Join(tmp, "state", "registry.json")
	store := registry.Open(regPath)

	// 1. Safe directory with no live PIDs is removed on release.
	wt1 := filepath.Join(tmp, "wt-clean")
	if err := os.MkdirAll(wt1, 0o755); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"sync", "--path", wt1, "--branch", "feat/clean", "--no-env", "--json", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("sync wt1 exit=%d stderr=%q", code, stderr.String())
	}
	var out1 syncOutput
	if err := json.Unmarshal(stdout.Bytes(), &out1); err != nil {
		t.Fatal(err)
	}
	chromeDir1 := filepath.Join(store.StateDir(), "chrome", out1.Lane.Slug)
	if err := os.MkdirAll(chromeDir1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chromeDir1, "cookie"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"release", "--path", wt1, "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("release wt1 exit=%d stderr=%q", code, stderr.String())
	}
	if _, err := os.Stat(chromeDir1); !os.IsNotExist(err) {
		t.Fatalf("expected chromeDir1 removed on release, err=%v", err)
	}

	// 2. Lane with a live PID keeps its chrome dir.
	wt2 := filepath.Join(tmp, "wt-live")
	if err := os.MkdirAll(wt2, 0o755); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"sync", "--path", wt2, "--branch", "feat/live", "--no-env", "--json", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("sync wt2 exit=%d stderr=%q", code, stderr.String())
	}
	var out2 syncOutput
	if err := json.Unmarshal(stdout.Bytes(), &out2); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdatePIDs(wt2, []int{os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	chromeDir2 := filepath.Join(store.StateDir(), "chrome", out2.Lane.Slug)
	if err := os.MkdirAll(chromeDir2, 0o755); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"release", "--path", wt2, "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("release wt2 exit=%d stderr=%q", code, stderr.String())
	}
	if _, err := os.Stat(chromeDir2); err != nil {
		t.Fatalf("expected chromeDir2 preserved while PID live, err=%v", err)
	}

	// 3. Symlinked chrome dir is NOT followed or removed.
	if runtime.GOOS != "windows" {
		wt3 := filepath.Join(tmp, "wt-sym")
		if err := os.MkdirAll(wt3, 0o755); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(tmp, "outside-target")
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatal(err)
		}
		stdout.Reset()
		stderr.Reset()
		if code := run([]string{"sync", "--path", wt3, "--branch", "feat/sym", "--no-env", "--json", "--registry", regPath}, &stdout, &stderr); code != 0 {
			t.Fatalf("sync wt3 exit=%d stderr=%q", code, stderr.String())
		}
		var out3 syncOutput
		if err := json.Unmarshal(stdout.Bytes(), &out3); err != nil {
			t.Fatal(err)
		}
		chromeDir3 := filepath.Join(store.StateDir(), "chrome", out3.Lane.Slug)
		if err := os.MkdirAll(filepath.Dir(chromeDir3), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, chromeDir3); err != nil {
			t.Fatal(err)
		}
		stdout.Reset()
		stderr.Reset()
		if code := run([]string{"release", "--path", wt3, "--registry", regPath}, &stdout, &stderr); code != 0 {
			t.Fatalf("release wt3 exit=%d stderr=%q", code, stderr.String())
		}
		if _, err := os.Lstat(chromeDir3); err != nil {
			t.Fatalf("expected symlink untouched, err=%v", err)
		}
		if _, err := os.Stat(outside); err != nil {
			t.Fatalf("expected symlink target untouched, err=%v", err)
		}
	}
}

func TestHookInstallRejectsInvalidPathAndBareRepo(t *testing.T) {
	tmp := t.TempDir()
	missing := filepath.Join(tmp, "missing-dir")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"hook", "claude", "--install", "--path", missing}, &stdout, &stderr); code != 1 {
		t.Fatalf("hook --install missing path exit=%d, want 1 (stderr=%q)", code, stderr.String())
	}

	regularFile := filepath.Join(tmp, "file.txt")
	if err := os.WriteFile(regularFile, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"hook", "claude", "--install", "--path", regularFile}, &stdout, &stderr); code != 1 {
		t.Fatalf("hook --install file path exit=%d, want 1 (stderr=%q)", code, stderr.String())
	}

	if _, err := exec.LookPath("git"); err == nil {
		bareRepo := filepath.Join(tmp, "bare.git")
		runTestGit(t, tmp, "init", "--bare", bareRepo)
		stdout.Reset()
		stderr.Reset()
		if code := run([]string{"hook", "claude", "--install", "--path", bareRepo}, &stdout, &stderr); code != 1 {
			t.Fatalf("hook --install bare repo exit=%d, want 1 (stderr=%q)", code, stderr.String())
		}
	}
}

func TestParseHookAndLockArgsRejectEmptyValues(t *testing.T) {
	for _, tc := range [][]string{
		{"claude", "--install", "--path="},
		{"claude", "--install", "-path="},
		{"claude", "--install", "--path", ""},
		{"claude", "--install", "--path", "   "},
	} {
		if _, _, _, err := parseHookArgs(tc); err == nil {
			t.Errorf("expected parseHookArgs(%v) to fail", tc)
		}
	}
	for _, tc := range [][]string{
		{"deploy", "--registry="},
		{"deploy", "-registry="},
		{"deploy", "--registry", ""},
		{"deploy", "--registry", "   "},
		{"deploy", "--timeout="},
		{"deploy", "--timeout", ""},
	} {
		if _, _, _, err := parseLockArgs(tc); err == nil {
			t.Errorf("expected parseLockArgs(%v) to fail", tc)
		}
	}
}

func TestLockCanceledContextSkipsChild(t *testing.T) {
	tmp := t.TempDir()
	regPath := filepath.Join(tmp, "registry.json")
	marker := filepath.Join(tmp, "ran")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var stdout, stderr bytes.Buffer
	code := runLockContext(ctx, []string{"canceled", "--timeout", "1s", "--registry", regPath, "--", "sh", "-c", "touch " + marker}, nil, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("expected non-zero exit when context already canceled, got 0")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("expected child not executed when context canceled, err=%v", err)
	}
}

func TestLockForwardsSIGTERMToProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group signal test skipped on windows")
	}

	tmp := t.TempDir()
	bin := filepath.Join(tmp, "treelane")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build treelane: %v\n%s", err, string(out))
	}

	regPath := filepath.Join(tmp, "registry.json")
	grandchildFile := filepath.Join(tmp, "grandchild.pid")
	script := `sleep 30 & gpid=$!; echo "$gpid" > "$1"; wait "$gpid"`
	cmd := exec.Command(bin, "lock", "pgroup", "--timeout", "5s", "--registry", regPath, "--", "sh", "-c", script, "sh", grandchildFile)
	var cmdOut, cmdErr bytes.Buffer
	cmd.Stdout = &cmdOut
	cmd.Stderr = &cmdErr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start lock holder: %v", err)
	}

	var gpid int
	deadline := time.Now().Add(3 * time.Second)
	for {
		if data, err := os.ReadFile(grandchildFile); err == nil {
			s := strings.TrimSpace(string(data))
			if s != "" {
				if _, scanErr := fmt.Sscanf(s, "%d", &gpid); scanErr == nil && gpid > 0 {
					break
				}
			}
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatalf("grandchild pid file never appeared (stderr=%q)", cmdErr.String())
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Cleanup(func() {
		if gpid > 0 {
			if p, err := os.FindProcess(gpid); err == nil {
				_ = p.Kill()
			}
		}
	})

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	_ = cmd.Wait()

	killDeadline := time.Now().Add(2 * time.Second)
	for {
		if !laneHasLivePIDs([]int{gpid}) {
			return
		}
		if time.Now().After(killDeadline) {
			t.Fatalf("expected grandchild pid %d terminated by process-group SIGTERM", gpid)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestSyncSeparateGitDirRepoRoot(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	tmp := t.TempDir()
	gitDir := filepath.Join(tmp, "gitdata")
	workDir := filepath.Join(tmp, "my-separate-repo")
	runTestGit(t, tmp, "init", "--separate-git-dir", gitDir, "-b", "main", workDir)
	if err := os.WriteFile(filepath.Join(workDir, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, workDir, "add", ".")
	runTestGit(t, workDir, "commit", "-m", "init")

	regPath := filepath.Join(tmp, "reg.json")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"sync", "--path", workDir, "--no-env", "--json", "--registry", regPath}, &stdout, &stderr); code != 0 {
		t.Fatalf("sync separate-git-dir exit=%d stderr=%q", code, stderr.String())
	}

	var out syncOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, stdout.String())
	}
	wantRoot, err := fsutil.CanonicalPath(workDir)
	if err != nil {
		t.Fatal(err)
	}
	if out.Lane.RepoRoot != wantRoot {
		t.Errorf("repo_root = %q, want %q (gitDir=%q)", out.Lane.RepoRoot, wantRoot, gitDir)
	}
	if out.Lane.RepoName != "my-separate-repo" {
		t.Errorf("repo_name = %q, want my-separate-repo", out.Lane.RepoName)
	}
	if out.Lane.Branch != "main" {
		t.Errorf("branch = %q, want main", out.Lane.Branch)
	}
}
