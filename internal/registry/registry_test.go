package registry

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDefaultPathPrecedence(t *testing.T) {
	t.Run("TREELANE_REGISTRY wins", func(t *testing.T) {
		want := filepath.Join(t.TempDir(), "custom.json")
		t.Setenv("TREELANE_REGISTRY", want)
		t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "xdg"))
		if got := DefaultPath(); got != filepath.Clean(want) {
			t.Fatalf("DefaultPath() = %q, want %q", got, filepath.Clean(want))
		}
	})

	t.Run("XDG_STATE_HOME used when TREELANE_REGISTRY unset", func(t *testing.T) {
		xdg := filepath.Join(t.TempDir(), "xdg")
		t.Setenv("TREELANE_REGISTRY", "")
		t.Setenv("XDG_STATE_HOME", xdg)
		want := filepath.Join(xdg, "treelane", "registry.json")
		if got := DefaultPath(); got != want {
			t.Fatalf("DefaultPath() = %q, want %q", got, want)
		}
	})

	t.Run("home fallback", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("TREELANE_REGISTRY", "")
		t.Setenv("XDG_STATE_HOME", "")
		t.Setenv("HOME", home)
		want := filepath.Join(home, ".local", "state", "treelane", "registry.json")
		if got := DefaultPath(); got != want {
			t.Fatalf("DefaultPath() = %q, want %q", got, want)
		}
	})
}

func TestSlugifyAndDBSlugify(t *testing.T) {
	dnsCases := []struct {
		name string
		in   string
		want string
	}{
		{"slashes", "feat/auth/login", "feat-auth-login"},
		{"uppercase and spaces", "  Fix  Bug_123  ", "fix-bug-123"},
		{"unicode mixed", "feat/用户登录-v2", "feat-v2"},
		{"unicode only", "用户登录", "lane"},
		{"empty", "", "lane"},
		{"punctuation only", "///---___", "lane"},
		{"very long", strings.Repeat("alpha-beta-", 10), "alpha-beta-alpha-beta-alpha-beta-alpha-b"},
		{"very long trims trailing sep", strings.Repeat("a", 39) + "-bbb", strings.Repeat("a", 39)},
	}
	for _, tc := range dnsCases {
		t.Run("dns/"+tc.name, func(t *testing.T) {
			got := Slugify(tc.in)
			if got != tc.want {
				t.Fatalf("Slugify(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if got == "" || len(got) > maxDNSSlugLen {
				t.Fatalf("Slugify(%q) length invalid: %q (%d)", tc.in, got, len(got))
			}
		})
	}

	dbCases := []struct {
		name string
		in   string
		want string
	}{
		{"slashes", "feat/auth/login", "feat_auth_login"},
		{"dashes", "my-repo-name", "my_repo_name"},
		{"unicode only", "数据库", "lane"},
		{"empty", "", "lane"},
		{"very long", strings.Repeat("repo-part-", 10), "repo_part_repo_part_repo_par"},
	}
	for _, tc := range dbCases {
		t.Run("db/"+tc.name, func(t *testing.T) {
			got := DBSlugify(tc.in)
			if got != tc.want {
				t.Fatalf("DBSlugify(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if got == "" || len(got) > maxDBSlugLen {
				t.Fatalf("DBSlugify(%q) length invalid: %q (%d)", tc.in, got, len(got))
			}
		})
	}
}

func TestAllocateConcurrent20(t *testing.T) {
	regPath := filepath.Join(t.TempDir(), "state", "registry.json")
	store := Open(regPath)
	repoRoot := t.TempDir()

	const workers = 20
	lanes := make([]Lane, workers)
	errs := make([]error, workers)
	dirs := make([]string, workers)
	for i := 0; i < workers; i++ {
		dirs[i] = t.TempDir()
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			lanes[idx], errs[idx] = store.Allocate(AllocateRequest{
				RepoRoot:     repoRoot,
				RepoName:     "my-app",
				WorktreePath: dirs[idx],
				Branch:       fmt.Sprintf("feat/task-%02d", idx),
				Stack:        "go",
			})
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d Allocate failed: %v", i, err)
		}
	}

	listed, err := store.List()
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(listed) != workers {
		t.Fatalf("List returned %d lanes, want %d", len(listed), workers)
	}

	for i, lane := range listed {
		if lane.PortEnd-lane.PortStart+1 != DefaultPortWidth {
			t.Fatalf("lane %d width = %d, want %d", i, lane.PortEnd-lane.PortStart+1, DefaultPortWidth)
		}
		if lane.ChromePort != lane.PortEnd {
			t.Fatalf("lane %d chrome port = %d, want %d", i, lane.ChromePort, lane.PortEnd)
		}
		if !strings.HasPrefix(lane.URL, "http://") || !strings.HasSuffix(lane.URL, ".localhost:4080") {
			t.Fatalf("lane %d URL %q must be http://*.localhost:4080", i, lane.URL)
		}
		if strings.Contains(lane.URL, ".local:") || strings.HasSuffix(lane.URL, ".local") {
			t.Fatalf("lane %d URL %q must never use .local", i, lane.URL)
		}
		if !strings.HasPrefix(lane.DBName, "my_app_feat_task_") {
			t.Fatalf("lane %d unexpected DBName %q", i, lane.DBName)
		}
		if i > 0 && listed[i-1].PortEnd >= lane.PortStart {
			t.Fatalf("overlapping ranges: [%d,%d] and [%d,%d]",
				listed[i-1].PortStart, listed[i-1].PortEnd, lane.PortStart, lane.PortEnd)
		}
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(regPath)
		if err != nil {
			t.Fatalf("stat registry: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("registry permissions = %o, want 0600", perm)
		}
	}
}

func TestAllocateIdempotentPreservesPorts(t *testing.T) {
	store := Open(filepath.Join(t.TempDir(), "registry.json"))
	wt := t.TempDir()

	first, err := store.Allocate(AllocateRequest{
		RepoRoot:     wt,
		RepoName:     "demo",
		WorktreePath: wt,
		Branch:       "feat/initial",
		Stack:        "node",
	})
	if err != nil {
		t.Fatalf("first Allocate failed: %v", err)
	}

	// Bind one port inside the lane's own range to ensure idempotent re-allocate
	// does not evict a lane whose own service is running.
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", first.PortStart))
	if err != nil {
		t.Fatalf("listen on own lane port: %v", err)
	}
	defer ln.Close()

	time.Sleep(5 * time.Millisecond)

	second, err := store.Allocate(AllocateRequest{
		RepoRoot:     wt,
		RepoName:     "demo",
		WorktreePath: wt,
		Branch:       "feat/renamed",
		Stack:        "go",
	})
	if err != nil {
		t.Fatalf("second Allocate failed: %v", err)
	}

	if second.PortStart != first.PortStart || second.PortEnd != first.PortEnd {
		t.Fatalf("port range changed: got [%d,%d], want [%d,%d]",
			second.PortStart, second.PortEnd, first.PortStart, first.PortEnd)
	}
	if second.Branch != "feat/renamed" || second.Slug != "feat-renamed" {
		t.Fatalf("branch/slug not updated: %+v", second)
	}
	if second.Stack != "go" {
		t.Fatalf("stack = %q, want %q", second.Stack, "go")
	}
	if second.URL != "http://feat-renamed.demo.localhost:4080" {
		t.Fatalf("url = %q, want http://feat-renamed.demo.localhost:4080", second.URL)
	}
	if second.DBName != "demo_feat_renamed" {
		t.Fatalf("db_name = %q, want demo_feat_renamed", second.DBName)
	}
	if !second.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("CreatedAt changed: %v -> %v", first.CreatedAt, second.CreatedAt)
	}
	if second.UpdatedAt.Before(first.UpdatedAt) {
		t.Fatalf("UpdatedAt went backwards: %v -> %v", first.UpdatedAt, second.UpdatedAt)
	}
}

func findFreeTestWindow(t *testing.T, width int) int {
	t.Helper()
	for base := 45000; base+width-1 <= 60000; base += width {
		ok := true
		for p := base; p < base+width; p++ {
			ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
			if err != nil {
				ok = false
				break
			}
			_ = ln.Close()
		}
		if ok {
			return base
		}
	}
	t.Fatalf("could not find contiguous free port window of width %d", width)
	return 0
}

func TestAllocateSkipsOccupiedTCPPort(t *testing.T) {
	basePort := findFreeTestWindow(t, 30)

	// Occupy a port inside slot 0 so the entire slot must be skipped.
	busyPort := basePort + 2
	blocker, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", busyPort))
	if err != nil {
		t.Fatalf("could not bind busy port %d: %v", busyPort, err)
	}
	defer blocker.Close()

	store := Open(filepath.Join(t.TempDir(), "registry.json"))
	store.portStart = basePort
	store.portEnd = basePort + 29

	lane, err := store.Allocate(AllocateRequest{
		WorktreePath: t.TempDir(),
		RepoName:     "svc",
		Branch:       "main",
		PortWidth:    10,
	})
	if err != nil {
		t.Fatalf("Allocate failed: %v", err)
	}
	if lane.PortStart <= busyPort && busyPort <= lane.PortEnd {
		t.Fatalf("allocated range [%d,%d] includes busy TCP port %d", lane.PortStart, lane.PortEnd, busyPort)
	}
}

func TestReleaseAndSlotReuse(t *testing.T) {
	store := Open(filepath.Join(t.TempDir(), "registry.json"))
	wtA := t.TempDir()
	wtB := t.TempDir()
	wtMissing := t.TempDir()

	laneA, err := store.Allocate(AllocateRequest{WorktreePath: wtA, RepoName: "app", Branch: "a"})
	if err != nil {
		t.Fatalf("allocate A: %v", err)
	}

	removed, err := store.Release(wtMissing)
	if err != nil {
		t.Fatalf("release missing: %v", err)
	}
	if removed {
		t.Fatalf("release missing returned true, want false")
	}

	removed, err = store.Release(wtA)
	if err != nil {
		t.Fatalf("release A: %v", err)
	}
	if !removed {
		t.Fatalf("release A returned false, want true")
	}

	if _, ok, err := store.Get(wtA); err != nil || ok {
		t.Fatalf("Get after Release = (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	laneB, err := store.Allocate(AllocateRequest{WorktreePath: wtB, RepoName: "app", Branch: "b"})
	if err != nil {
		t.Fatalf("allocate B: %v", err)
	}
	if laneB.PortStart != laneA.PortStart || laneB.PortEnd != laneA.PortEnd {
		t.Fatalf("expected reused range [%d,%d], got [%d,%d]",
			laneA.PortStart, laneA.PortEnd, laneB.PortStart, laneB.PortEnd)
	}
}

func TestListDeterministicOrder(t *testing.T) {
	regPath := filepath.Join(t.TempDir(), "registry.json")
	reg := Registry{
		Version: SchemaVersion,
		Lanes: map[string]Lane{
			"/z": {WorktreePath: "/z", PortStart: 4200, PortEnd: 4209},
			"/b": {WorktreePath: "/b", PortStart: 4100, PortEnd: 4109},
			"/a": {WorktreePath: "/a", PortStart: 4100, PortEnd: 4109},
		},
	}
	raw, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(regPath, raw, 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	lanes, err := Open(regPath).List()
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	want := []string{"/a", "/b", "/z"}
	if len(lanes) != len(want) {
		t.Fatalf("len(lanes) = %d, want %d", len(lanes), len(want))
	}
	for i, w := range want {
		if lanes[i].WorktreePath != w {
			t.Fatalf("lanes[%d].WorktreePath = %q, want %q", i, lanes[i].WorktreePath, w)
		}
	}
}

func TestWithNamedLockExclusionTimeoutAndRecovery(t *testing.T) {
	store := Open(filepath.Join(t.TempDir(), "registry.json"))

	t.Run("mutual exclusion", func(t *testing.T) {
		var active int32
		var maxActive int32
		var wg sync.WaitGroup
		const workers = 8
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := store.WithNamedLock("staging/deploy", 5*time.Second, func() error {
					cur := atomic.AddInt32(&active, 1)
					for {
						prev := atomic.LoadInt32(&maxActive)
						if cur <= prev || atomic.CompareAndSwapInt32(&maxActive, prev, cur) {
							break
						}
					}
					time.Sleep(15 * time.Millisecond)
					atomic.AddInt32(&active, -1)
					return nil
				})
				if err != nil {
					t.Errorf("WithNamedLock failed: %v", err)
				}
			}()
		}
		wg.Wait()
		if maxActive != 1 {
			t.Fatalf("max concurrent lock holders = %d, want 1", maxActive)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		held := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)

		go func() {
			done <- store.WithNamedLock("timeout-test", 2*time.Second, func() error {
				close(held)
				<-release
				return nil
			})
		}()

		<-held
		start := time.Now()
		err := store.WithNamedLock("timeout-test", 80*time.Millisecond, func() error {
			t.Fatal("callback must not run when lock acquisition times out")
			return nil
		})
		elapsed := time.Since(start)
		close(release)

		if err == nil {
			t.Fatalf("expected timeout error, got nil")
		}
		if elapsed < 60*time.Millisecond {
			t.Fatalf("timed out too quickly: %v", elapsed)
		}
		if holderErr := <-done; holderErr != nil {
			t.Fatalf("holder failed: %v", holderErr)
		}
	})

	t.Run("unlock on error and panic", func(t *testing.T) {
		sentinel := errors.New("boom")
		if err := store.WithNamedLock("recover-test", time.Second, func() error {
			return sentinel
		}); !errors.Is(err, sentinel) {
			t.Fatalf("got err %v, want %v", err, sentinel)
		}

		panicked := false
		func() {
			defer func() {
				if r := recover(); r != nil {
					panicked = true
				}
			}()
			_ = store.WithNamedLock("recover-test", time.Second, func() error {
				panic("kaboom")
			})
		}()
		if !panicked {
			t.Fatalf("expected panic to propagate")
		}

		ran := false
		if err := store.WithNamedLock("recover-test", 500*time.Millisecond, func() error {
			ran = true
			return nil
		}); err != nil || !ran {
			t.Fatalf("lock was not released after panic: ran=%v err=%v", ran, err)
		}
	})
}

func TestMalformedJSONPreservesFile(t *testing.T) {
	regPath := filepath.Join(t.TempDir(), "registry.json")
	const broken = "{not valid json\n"
	if err := os.WriteFile(regPath, []byte(broken), 0o600); err != nil {
		t.Fatalf("write broken json: %v", err)
	}

	store := Open(regPath)
	wt := t.TempDir()

	if _, err := store.Allocate(AllocateRequest{WorktreePath: wt, Branch: "main"}); err == nil {
		t.Fatalf("Allocate succeeded on malformed JSON")
	}
	if _, _, err := store.Get(wt); err == nil {
		t.Fatalf("Get succeeded on malformed JSON")
	}
	if _, err := store.List(); err == nil {
		t.Fatalf("List succeeded on malformed JSON")
	}
	if _, err := store.Release(wt); err == nil {
		t.Fatalf("Release succeeded on malformed JSON")
	}

	after, err := os.ReadFile(regPath)
	if err != nil {
		t.Fatalf("read file after failures: %v", err)
	}
	if string(after) != broken {
		t.Fatalf("malformed file was modified: got %q, want %q", string(after), broken)
	}
}

func TestAllocateChromePortOffsetAndPoolExhaustion(t *testing.T) {
	basePort := findFreeTestWindow(t, 10)
	store := Open(filepath.Join(t.TempDir(), "registry.json"))
	store.portStart = basePort
	store.portEnd = basePort + 9

	if _, err := store.Allocate(AllocateRequest{
		WorktreePath:     t.TempDir(),
		RepoName:         "app",
		Branch:           "bad-offset",
		ChromePortOffset: 10,
	}); err == nil {
		t.Fatalf("expected error for out-of-range ChromePortOffset")
	}

	lane, err := store.Allocate(AllocateRequest{
		WorktreePath:     t.TempDir(),
		RepoName:         "app",
		Branch:           "custom-offset",
		ChromePortOffset: 3,
	})
	if err != nil {
		t.Fatalf("Allocate failed: %v", err)
	}
	if lane.ChromePort != lane.PortStart+3 {
		t.Fatalf("ChromePort = %d, want %d", lane.ChromePort, lane.PortStart+3)
	}

	if _, err := store.Allocate(AllocateRequest{
		WorktreePath: t.TempDir(),
		RepoName:     "app",
		Branch:       "overflow",
	}); err == nil {
		t.Fatalf("expected pool exhaustion error")
	}
}

func TestStateDirAndUpdatePIDs(t *testing.T) {
	dir := t.TempDir()
	store := Open(filepath.Join(dir, "registry.json"))
	if got := store.StateDir(); got != dir {
		t.Fatalf("StateDir() = %q, want %q", got, dir)
	}

	wt := t.TempDir()
	if err := store.UpdatePIDs(wt, []int{101}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("UpdatePIDs on missing registry = %v, want os.ErrNotExist", err)
	}

	first, err := store.Allocate(AllocateRequest{
		WorktreePath: wt,
		RepoName:     "app",
		Branch:       "feat/pids",
	})
	if err != nil {
		t.Fatalf("Allocate failed: %v", err)
	}

	if err := store.UpdatePIDs(t.TempDir(), []int{101}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("UpdatePIDs on absent lane = %v, want os.ErrNotExist", err)
	}

	time.Sleep(5 * time.Millisecond)
	input := []int{101, 202}
	if err := store.UpdatePIDs(wt, input); err != nil {
		t.Fatalf("UpdatePIDs failed: %v", err)
	}
	input[0] = 999 // verify caller slice mutation does not leak

	got, ok, err := store.Get(wt)
	if err != nil || !ok {
		t.Fatalf("Get failed: ok=%v err=%v", ok, err)
	}
	if len(got.PIDs) != 2 || got.PIDs[0] != 101 || got.PIDs[1] != 202 {
		t.Fatalf("PIDs = %v, want [101 202]", got.PIDs)
	}
	if got.UpdatedAt.Before(first.UpdatedAt) {
		t.Fatalf("UpdatedAt went backwards: %v -> %v", first.UpdatedAt, got.UpdatedAt)
	}

	if err := store.UpdatePIDs(wt, nil); err != nil {
		t.Fatalf("UpdatePIDs(nil) failed: %v", err)
	}
	got, ok, err = store.Get(wt)
	if err != nil || !ok {
		t.Fatalf("Get after clear failed: ok=%v err=%v", ok, err)
	}
	if got.PIDs == nil || len(got.PIDs) != 0 {
		t.Fatalf("PIDs after clear = %#v, want empty non-nil slice", got.PIDs)
	}
}

func TestAllocateProxyPortEnvOverride(t *testing.T) {
	store := Open(filepath.Join(t.TempDir(), "registry.json"))
	wt := t.TempDir()

	t.Setenv("TREELANE_PROXY_PORT", "80")
	lane80, err := store.Allocate(AllocateRequest{WorktreePath: wt, RepoName: "app", Branch: "feat/p80"})
	if err != nil {
		t.Fatalf("Allocate with port 80 failed: %v", err)
	}
	if lane80.URL != "http://feat-p80.app.localhost" {
		t.Fatalf("URL with port 80 = %q, want http://feat-p80.app.localhost", lane80.URL)
	}

	t.Setenv("TREELANE_PROXY_PORT", "9090")
	lane9090, err := store.Allocate(AllocateRequest{WorktreePath: wt, RepoName: "app", Branch: "feat/p9090"})
	if err != nil {
		t.Fatalf("Allocate with port 9090 failed: %v", err)
	}
	if lane9090.URL != "http://feat-p9090.app.localhost:9090" {
		t.Fatalf("URL with port 9090 = %q, want http://feat-p9090.app.localhost:9090", lane9090.URL)
	}

	t.Setenv("TREELANE_PROXY_PORT", "not-a-port")
	if _, err := store.Allocate(AllocateRequest{WorktreePath: wt, RepoName: "app", Branch: "feat/bad"}); err == nil {
		t.Fatalf("expected error for invalid TREELANE_PROXY_PORT")
	}
}
