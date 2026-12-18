package doctor

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/koshou9/treelane/internal/fsutil"
	"github.com/koshou9/treelane/internal/registry"
)

func TestScanMissingRegistryReturnsEmptyNonNilFindings(t *testing.T) {
	store := registry.Open(filepath.Join(t.TempDir(), "missing", "registry.json"))
	report, err := Scan(Options{Store: store, RepoRoot: filepath.Join(t.TempDir(), "nope")})
	if err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	if report.Findings == nil || len(report.Findings) != 0 {
		t.Fatalf("Findings = %#v, want empty non-nil slice", report.Findings)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if string(raw) != `{"findings":[],"fixed":0}` {
		t.Fatalf("json = %s, want {\"findings\":[],\"fixed\":0}", raw)
	}
}

func TestScanStaleLaneFixAndChromeSafety(t *testing.T) {
	stateDir := t.TempDir()
	store := registry.Open(filepath.Join(stateDir, "registry.json"))

	wt := t.TempDir()
	lane, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     t.TempDir(),
		RepoName:     "app",
		WorktreePath: wt,
		Branch:       "feat/gone",
	})
	if err != nil {
		t.Fatalf("Allocate failed: %v", err)
	}

	chromeDir := filepath.Join(stateDir, "chrome", lane.Slug)
	if err := os.MkdirAll(chromeDir, 0o700); err != nil {
		t.Fatalf("mkdir chromeDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(chromeDir, "Preferences"), []byte("{}"), 0o600); err != nil {
		t.Fatalf("write chrome file: %v", err)
	}
	if err := os.RemoveAll(wt); err != nil {
		t.Fatalf("remove worktree: %v", err)
	}

	// Dry scan flags stale lane without deleting anything.
	report, err := Scan(Options{Store: store})
	if err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	if len(report.Findings) != 1 || report.Findings[0].Kind != "stale_lane" || report.Findings[0].Fixed {
		t.Fatalf("unexpected findings: %+v", report.Findings)
	}
	if _, err := os.Stat(chromeDir); err != nil {
		t.Fatalf("chrome dir removed during dry scan: %v", err)
	}

	// Fix scan releases lane and removes safe chrome dir.
	report, err = Scan(Options{Store: store, Fix: true})
	if err != nil {
		t.Fatalf("Scan(Fix) failed: %v", err)
	}
	if report.Fixed != 1 || len(report.Findings) != 1 || !report.Findings[0].Fixed {
		t.Fatalf("unexpected fix report: %+v", report)
	}
	if _, ok, err := store.Get(wt); err != nil || ok {
		t.Fatalf("lane still registered: ok=%v err=%v", ok, err)
	}
	if _, err := os.Stat(chromeDir); !os.IsNotExist(err) {
		t.Fatalf("chrome dir still exists: err=%v", err)
	}

	// Path-traversal check for fsutil.SafeChromeDir.
	for _, bad := range []string{"", ".", "..", "../escape", "a/b", `a\b`} {
		if _, ok := fsutil.SafeChromeDir(stateDir, bad); ok {
			t.Fatalf("SafeChromeDir accepted unsafe slug %q", bad)
		}
	}

	// Symlink escape check: symlink inside chrome/ pointing outside must not delete target.
	outside := t.TempDir()
	keepFile := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(keepFile, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write keepFile: %v", err)
	}
	wtSym := t.TempDir()
	symLane, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     t.TempDir(),
		RepoName:     "app",
		WorktreePath: wtSym,
		Branch:       "feat/sym",
	})
	if err != nil {
		t.Fatalf("Allocate symLane: %v", err)
	}
	symPath := filepath.Join(stateDir, "chrome", symLane.Slug)
	if err := os.Symlink(outside, symPath); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := os.RemoveAll(wtSym); err != nil {
		t.Fatalf("remove wtSym: %v", err)
	}
	if _, err := Scan(Options{Store: store, Fix: true}); err != nil {
		t.Fatalf("Scan(Fix) symlink lane failed: %v", err)
	}
	if data, err := os.ReadFile(keepFile); err != nil || string(data) != "secret" {
		t.Fatalf("symlink escape deleted outside file: data=%q err=%v", data, err)
	}
}

func TestScanDeadPIDsPrunedOnLiveLane(t *testing.T) {
	store := registry.Open(filepath.Join(t.TempDir(), "registry.json"))
	wt := t.TempDir()
	if _, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     wt,
		RepoName:     "app",
		WorktreePath: wt,
		Branch:       "main",
	}); err != nil {
		t.Fatalf("Allocate failed: %v", err)
	}
	if err := store.UpdatePIDs(wt, []int{111, 222, 333}); err != nil {
		t.Fatalf("UpdatePIDs failed: %v", err)
	}

	probe := func(pid int) bool { return pid == 222 }
	report, err := Scan(Options{Store: store, Fix: true, ProbePID: probe})
	if err != nil {
		t.Fatalf("Scan(Fix) failed: %v", err)
	}
	if report.Fixed != 2 || len(report.Findings) != 2 {
		t.Fatalf("report = %+v, want 2 fixed dead_pid findings", report)
	}
	for _, f := range report.Findings {
		if f.Kind != "dead_pid" || !f.Fixed {
			t.Fatalf("unexpected finding: %+v", f)
		}
	}

	lane, ok, err := store.Get(wt)
	if err != nil || !ok {
		t.Fatalf("Get failed: ok=%v err=%v", ok, err)
	}
	if len(lane.PIDs) != 1 || lane.PIDs[0] != 222 {
		t.Fatalf("remaining PIDs = %v, want [222]", lane.PIDs)
	}
}

func TestScanOrphanPIDOnDeletedLane(t *testing.T) {
	store := registry.Open(filepath.Join(t.TempDir(), "registry.json"))
	wt := t.TempDir()
	if _, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     t.TempDir(),
		RepoName:     "app",
		WorktreePath: wt,
		Branch:       "feat/orphan",
	}); err != nil {
		t.Fatalf("Allocate failed: %v", err)
	}
	// Fake non-existent PID so mocked ProbePID never threatens a real process.
	const fakePID = 999999
	if err := store.UpdatePIDs(wt, []int{fakePID}); err != nil {
		t.Fatalf("UpdatePIDs failed: %v", err)
	}
	if err := os.RemoveAll(wt); err != nil {
		t.Fatalf("remove wt: %v", err)
	}

	probe := func(pid int) bool { return pid == fakePID }
	report, err := Scan(Options{Store: store, ProbePID: probe})
	if err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	var sawOrphan, sawStale bool
	for _, f := range report.Findings {
		if f.Kind == "orphan_pid" && !f.Fixed {
			sawOrphan = true
		}
		if f.Kind == "stale_lane" && !f.Fixed {
			sawStale = true
		}
	}
	if !sawOrphan || !sawStale {
		t.Fatalf("expected orphan_pid and stale_lane findings, got %+v", report.Findings)
	}
}

func TestScanGitIndexLocksAndLinkedWorktree(t *testing.T) {
	repoRoot := t.TempDir()
	repoGit := filepath.Join(repoRoot, ".git")
	if err := os.MkdirAll(repoGit, 0o700); err != nil {
		t.Fatalf("mkdir repo .git: %v", err)
	}

	// Main repo has a stale index.lock (10 min old).
	staleMain := filepath.Join(repoGit, "index.lock")
	if err := os.WriteFile(staleMain, nil, 0o600); err != nil {
		t.Fatalf("write staleMain: %v", err)
	}
	oldTime := time.Now().Add(-10 * time.Minute)
	if err := os.Chtimes(staleMain, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes staleMain: %v", err)
	}

	// Linked worktree with fresh index.lock (must NOT be flagged or removed).
	wtFresh := t.TempDir()
	freshGitDir := filepath.Join(repoGit, "worktrees", "fresh")
	if err := os.MkdirAll(freshGitDir, 0o700); err != nil {
		t.Fatalf("mkdir freshGitDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtFresh, ".git"), []byte("gitdir: "+freshGitDir+"\n"), 0o600); err != nil {
		t.Fatalf("write wtFresh .git: %v", err)
	}
	freshLock := filepath.Join(freshGitDir, "index.lock")
	if err := os.WriteFile(freshLock, nil, 0o600); err != nil {
		t.Fatalf("write freshLock: %v", err)
	}

	// Linked worktree with relative gitdir and stale index.lock.
	wtStale := t.TempDir()
	relGitDir := filepath.Join(wtStale, "rel-git")
	if err := os.MkdirAll(relGitDir, 0o700); err != nil {
		t.Fatalf("mkdir relGitDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtStale, ".git"), []byte("gitdir: rel-git\n"), 0o600); err != nil {
		t.Fatalf("write wtStale .git: %v", err)
	}
	staleWT := filepath.Join(relGitDir, "index.lock")
	if err := os.WriteFile(staleWT, nil, 0o600); err != nil {
		t.Fatalf("write staleWT: %v", err)
	}
	if err := os.Chtimes(staleWT, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes staleWT: %v", err)
	}

	store := registry.Open(filepath.Join(t.TempDir(), "registry.json"))
	for _, entry := range []struct{ wt, br string }{{wtFresh, "fresh"}, {wtStale, "stale"}} {
		if _, err := store.Allocate(registry.AllocateRequest{
			RepoRoot:     repoRoot,
			RepoName:     "app",
			WorktreePath: entry.wt,
			Branch:       entry.br,
		}); err != nil {
			t.Fatalf("Allocate %s: %v", entry.br, err)
		}
	}

	report, err := Scan(Options{Store: store, RepoRoot: repoRoot, LockStaleAge: 5 * time.Minute})
	if err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	if len(report.Findings) != 2 {
		t.Fatalf("expected 2 stale_git_lock findings (deduped main + stale linked), got %+v", report.Findings)
	}

	report, err = Scan(Options{Store: store, RepoRoot: repoRoot, Fix: true, LockStaleAge: 5 * time.Minute})
	if err != nil {
		t.Fatalf("Scan(Fix) failed: %v", err)
	}
	if report.Fixed != 2 {
		t.Fatalf("Fixed = %d, want 2", report.Fixed)
	}
	if _, err := os.Stat(staleMain); !os.IsNotExist(err) {
		t.Fatalf("staleMain still exists: %v", err)
	}
	if _, err := os.Stat(staleWT); !os.IsNotExist(err) {
		t.Fatalf("staleWT still exists: %v", err)
	}
	if _, err := os.Stat(freshLock); err != nil {
		t.Fatalf("freshLock was erroneously removed: %v", err)
	}
}

func TestScanOrphanPIDFixAndRetainSemantics(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix signal semantics")
	}

	t.Run("KillOrphans false retains lane and chrome dir", func(t *testing.T) {
		stateDir := t.TempDir()
		store := registry.Open(filepath.Join(stateDir, "registry.json"))
		wt := t.TempDir()
		lane, err := store.Allocate(registry.AllocateRequest{
			RepoRoot:     t.TempDir(),
			RepoName:     "app",
			WorktreePath: wt,
			Branch:       "feat/keep-orphan",
		})
		if err != nil {
			t.Fatal(err)
		}
		chromeDir := filepath.Join(stateDir, "chrome", lane.Slug)
		if err := os.MkdirAll(chromeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		const fakePID = 999999
		if err := store.UpdatePIDs(wt, []int{fakePID}); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(wt); err != nil {
			t.Fatal(err)
		}

		rep, err := Scan(Options{
			Store:       store,
			Fix:         true,
			KillOrphans: false,
			ProbePID:    func(pid int) bool { return pid == fakePID },
		})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Fixed != 0 || rep.Failed != 0 {
			t.Fatalf("unexpected report counts: %+v", rep)
		}
		if _, ok, err := store.Get(wt); err != nil || !ok {
			t.Fatalf("lane was released despite live orphan: ok=%v err=%v", ok, err)
		}
		if _, err := os.Stat(chromeDir); err != nil {
			t.Fatalf("chrome dir removed despite live orphan: %v", err)
		}
	})

	t.Run("failed terminatePID increments Failed and retains lane and chrome dir", func(t *testing.T) {
		stateDir := t.TempDir()
		store := registry.Open(filepath.Join(stateDir, "registry.json"))
		wt := t.TempDir()
		lane, err := store.Allocate(registry.AllocateRequest{
			RepoRoot:     t.TempDir(),
			RepoName:     "app",
			WorktreePath: wt,
			Branch:       "feat/protected-pid",
		})
		if err != nil {
			t.Fatal(err)
		}
		chromeDir := filepath.Join(stateDir, "chrome", lane.Slug)
		if err := os.MkdirAll(chromeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := store.UpdatePIDs(wt, []int{1}); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(wt); err != nil {
			t.Fatal(err)
		}

		rep, err := Scan(Options{
			Store:       store,
			Fix:         true,
			KillOrphans: true,
			ProbePID:    func(pid int) bool { return pid == 1 },
		})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Failed != 1 || rep.Fixed != 0 {
			t.Fatalf("unexpected report counts: %+v", rep)
		}
		if _, ok, err := store.Get(wt); err != nil || !ok {
			t.Fatalf("lane was released after failed terminatePID: ok=%v err=%v", ok, err)
		}
		if _, err := os.Stat(chromeDir); err != nil {
			t.Fatalf("chrome dir removed after failed terminatePID: %v", err)
		}
	})

	t.Run("Fix and KillOrphans terminates real child and releases lane", func(t *testing.T) {
		cmd := exec.Command("sleep", "60")
		if err := cmd.Start(); err != nil {
			t.Fatalf("start sleep: %v", err)
		}
		// Reap the child asynchronously so SIGTERM transitions it out of zombie
		// state and kill(pid, 0) observes ESRCH within the grace window.
		reaped := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(reaped)
		}()
		t.Cleanup(func() {
			select {
			case <-reaped:
			default:
				_ = cmd.Process.Kill()
				<-reaped
			}
		})

		stateDir := t.TempDir()
		store := registry.Open(filepath.Join(stateDir, "registry.json"))
		wt := t.TempDir()
		lane, err := store.Allocate(registry.AllocateRequest{
			RepoRoot:     t.TempDir(),
			RepoName:     "app",
			WorktreePath: wt,
			Branch:       "feat/kill-orphan",
		})
		if err != nil {
			t.Fatal(err)
		}
		chromeDir := filepath.Join(stateDir, "chrome", lane.Slug)
		if err := os.MkdirAll(chromeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := store.UpdatePIDs(wt, []int{cmd.Process.Pid}); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(wt); err != nil {
			t.Fatal(err)
		}

		rep, err := Scan(Options{Store: store, Fix: true, KillOrphans: true})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Failed != 0 || rep.Fixed != 2 {
			t.Fatalf("unexpected report: %+v", rep)
		}
		if _, ok, err := store.Get(wt); err != nil || ok {
			t.Fatalf("lane should be released after orphan killed: ok=%v err=%v", ok, err)
		}
		if _, err := os.Stat(chromeDir); !os.IsNotExist(err) {
			t.Fatalf("chrome dir should be removed after orphan killed: err=%v", err)
		}
	})

	t.Run("PID 1 self ppid guard", func(t *testing.T) {
		if !ProbeSupported() {
			t.Fatal("expected ProbeSupported() true on unix")
		}
		if defaultProbePID(0) {
			t.Error("defaultProbePID(0) = true, want false")
		}
		for _, pid := range []int{os.Getpid(), os.Getppid()} {
			if !defaultProbePID(pid) {
				t.Errorf("defaultProbePID(%d) = false, want true for live PID", pid)
			}
		}
		for _, pid := range []int{0, 1, os.Getpid(), os.Getppid()} {
			if err := terminatePID(pid); err == nil {
				t.Errorf("terminatePID(%d) expected refusal error, got nil", pid)
			}
		}

		// doctor --fix retains lanes with live protected PIDs without mocking ProbePID.
		stateDir := t.TempDir()
		store := registry.Open(filepath.Join(stateDir, "registry.json"))
		wt := t.TempDir()
		lane, err := store.Allocate(registry.AllocateRequest{
			RepoRoot:     t.TempDir(),
			RepoName:     "app",
			WorktreePath: wt,
			Branch:       "feat/live-self",
		})
		if err != nil {
			t.Fatal(err)
		}
		chromeDir := filepath.Join(stateDir, "chrome", lane.Slug)
		if err := os.MkdirAll(chromeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := store.UpdatePIDs(wt, []int{os.Getpid()}); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(wt); err != nil {
			t.Fatal(err)
		}
		rep, err := Scan(Options{Store: store, Fix: true, KillOrphans: true})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Failed != 1 || rep.Fixed != 0 {
			t.Fatalf("unexpected report counts: %+v", rep)
		}
		if _, ok, err := store.Get(wt); err != nil || !ok {
			t.Fatalf("lane was released despite live protected PID: ok=%v err=%v", ok, err)
		}
		if _, err := os.Stat(chromeDir); err != nil {
			t.Fatalf("chrome dir removed despite live protected PID: %v", err)
		}
	})

	t.Run("grace poll retains lane when process ignores SIGTERM", func(t *testing.T) {
		origTimeout := orphanGraceTimeout
		orphanGraceTimeout = 60 * time.Millisecond
		t.Cleanup(func() { orphanGraceTimeout = origTimeout })

		cmd := exec.Command("sh", "-c", `trap "" TERM; read _`)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatalf("start stubborn process: %v", err)
		}
		t.Cleanup(func() {
			_ = stdin.Close()
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})

		stateDir := t.TempDir()
		store := registry.Open(filepath.Join(stateDir, "registry.json"))
		wt := t.TempDir()
		lane, err := store.Allocate(registry.AllocateRequest{
			RepoRoot:     t.TempDir(),
			RepoName:     "app",
			WorktreePath: wt,
			Branch:       "feat/ignore-term",
		})
		if err != nil {
			t.Fatal(err)
		}
		chromeDir := filepath.Join(stateDir, "chrome", lane.Slug)
		if err := os.MkdirAll(chromeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := store.UpdatePIDs(wt, []int{cmd.Process.Pid}); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(wt); err != nil {
			t.Fatal(err)
		}

		rep, err := Scan(Options{Store: store, Fix: true, KillOrphans: true})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Failed != 1 || rep.Fixed != 0 {
			t.Fatalf("expected Failed=1 Fixed=0 when process ignores SIGTERM, got %+v", rep)
		}
		if _, ok, err := store.Get(wt); err != nil || !ok {
			t.Fatalf("lane was released while process remained alive: ok=%v err=%v", ok, err)
		}
		if _, err := os.Stat(chromeDir); err != nil {
			t.Fatalf("chrome dir removed while process remained alive: %v", err)
		}
	})
}

func TestScanPrunePIDsPreservesConcurrentlyAddedPID(t *testing.T) {
	store := registry.Open(filepath.Join(t.TempDir(), "registry.json"))
	wt := t.TempDir()
	if _, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     wt,
		RepoName:     "app",
		WorktreePath: wt,
		Branch:       "main",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdatePIDs(wt, []int{111, 222}); err != nil {
		t.Fatal(err)
	}

	added := false
	probe := func(pid int) bool {
		if !added {
			added = true
			if err := store.UpdatePIDs(wt, []int{111, 222, 444}); err != nil {
				t.Errorf("concurrent UpdatePIDs failed: %v", err)
			}
		}
		return pid != 111
	}
	rep, err := Scan(Options{Store: store, Fix: true, ProbePID: probe})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Fixed != 1 {
		t.Fatalf("Fixed = %d, want 1: %+v", rep.Fixed, rep)
	}
	lane, ok, err := store.Get(wt)
	if err != nil || !ok {
		t.Fatalf("Get failed: ok=%v err=%v", ok, err)
	}
	want := []int{222, 444}
	if !reflect.DeepEqual(lane.PIDs, want) {
		t.Fatalf("remaining PIDs = %v, want %v", lane.PIDs, want)
	}
}

func TestScanIndexLockConcurrentChangeAndDisappearNotFailed(t *testing.T) {
	setupRepoWithStaleLock := func(t *testing.T) (string, string) {
		t.Helper()
		repoRoot := t.TempDir()
		repoGit := filepath.Join(repoRoot, ".git")
		if err := os.MkdirAll(repoGit, 0o700); err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(repoGit, "index.lock")
		if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		oldTime := time.Now().Add(-10 * time.Minute)
		if err := os.Chtimes(lockPath, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		return repoRoot, lockPath
	}

	t.Run("disappears before re-stat", func(t *testing.T) {
		repoRoot, lockPath := setupRepoWithStaleLock(t)
		origHook := beforeRemoveStaleLock
		beforeRemoveStaleLock = func(p string) {
			if p == lockPath {
				_ = os.Remove(p)
			}
		}
		t.Cleanup(func() { beforeRemoveStaleLock = origHook })

		rep, err := Scan(Options{RepoRoot: repoRoot, Fix: true, LockStaleAge: 5 * time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Failed != 0 || rep.Fixed != 0 {
			t.Fatalf("expected Failed=0 Fixed=0 for disappeared index.lock, got %+v", rep)
		}
	})

	t.Run("changes before re-stat", func(t *testing.T) {
		repoRoot, lockPath := setupRepoWithStaleLock(t)
		origHook := beforeRemoveStaleLock
		beforeRemoveStaleLock = func(p string) {
			if p == lockPath {
				_ = os.WriteFile(p, []byte("new-lock"), 0o600)
			}
		}
		t.Cleanup(func() { beforeRemoveStaleLock = origHook })

		rep, err := Scan(Options{RepoRoot: repoRoot, Fix: true, LockStaleAge: 5 * time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Failed != 0 || rep.Fixed != 0 {
			t.Fatalf("expected Failed=0 Fixed=0 for changed index.lock, got %+v", rep)
		}
		if _, err := os.Stat(lockPath); err != nil {
			t.Fatalf("new lock file was erroneously removed: %v", err)
		}
	})
}
