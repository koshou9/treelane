// Package registry manages local worktree lane allocations, port ranges,
// RFC 6761 .localhost URLs, database names, and cross-process advisory locks.
package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/koshou9/treelane/internal/fsutil"
)

const (
	// SchemaVersion is the on-disk registry JSON schema version.
	SchemaVersion = 1
	// DefaultPortStart is the first TCP port in the default allocation pool.
	DefaultPortStart = 4100
	// DefaultPortEnd is the last TCP port in the default allocation pool (inclusive).
	DefaultPortEnd = 5999
	// DefaultPortWidth is the default number of contiguous ports reserved per lane.
	DefaultPortWidth = 10
	// DefaultProxyPort is the default reverse-proxy port embedded in generated lane URLs.
	// Override with TREELANE_PROXY_PORT (port 80 omits the explicit port suffix).
	DefaultProxyPort = 4080

	defaultLockTimeout = 30 * time.Second
	maxDNSSlugLen      = 40
	maxDBSlugLen       = 28
	maxDNSLabelLen     = 63
	maxDBNameLen       = 63
	emptySlugFallback  = "lane"
	snapshotMaxRetries = 3
	snapshotRetryDelay = 10 * time.Millisecond
)

var (
	ipv6ProbeOnce sync.Once
	ipv6Loopback  bool
)

// Lane describes the allocated resources for a single git worktree.
type Lane struct {
	ID           string    `json:"id"`
	RepoRoot     string    `json:"repo_root"`
	RepoName     string    `json:"repo_name"`
	WorktreePath string    `json:"worktree_path"`
	Branch       string    `json:"branch"`
	Slug         string    `json:"slug"`
	PortStart    int       `json:"port_start"`
	PortEnd      int       `json:"port_end"`
	URL          string    `json:"url"`
	DBName       string    `json:"db_name"`
	ChromePort   int       `json:"chrome_port"`
	Stack        string    `json:"stack"`
	PIDs         []int     `json:"pids"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// Registry is the persisted mapping of canonical worktree paths to lanes.
type Registry struct {
	Version int             `json:"version"`
	Lanes   map[string]Lane `json:"lanes"`
}

// AllocateRequest specifies inputs for creating or updating a lane allocation.
type AllocateRequest struct {
	RepoRoot     string
	RepoName     string
	WorktreePath string
	Branch       string
	Stack        string
	// PortWidth sets the contiguous port block size; values <= 0 default to
	// DefaultPortWidth (10). When re-allocating an existing lane with PortWidth <= 0,
	// the existing lane's width is preserved.
	PortWidth int
	// ChromePortOffset sets ChromePort as PortStart + ChromePortOffset.
	// Values <= 0 default to the last port in the allocated range (PortEnd).
	// Positive values must be strictly less than the lane's port width.
	ChromePortOffset int
}

// Store provides concurrency-safe access to a treelane registry file and
// associated sibling named lockfiles.
type Store struct {
	path        string
	portStart   int
	portEnd     int
	lockTimeout time.Duration
}

// DefaultPath returns the registry JSON path following TREELANE_REGISTRY,
// then XDG_STATE_HOME/treelane/registry.json, else ~/.local/state/treelane/registry.json.
func DefaultPath() string {
	if env := strings.TrimSpace(os.Getenv("TREELANE_REGISTRY")); env != "" {
		return filepath.Clean(env)
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" {
		return filepath.Join(xdg, "treelane", "registry.json")
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".local", "state", "treelane", "registry.json")
	}
	return filepath.Join(os.TempDir(), "treelane", "registry.json")
}

// Open returns a Store backed by path. An empty path selects DefaultPath().
func Open(path string) *Store {
	p := strings.TrimSpace(path)
	if p == "" {
		p = DefaultPath()
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return &Store{
		path:        filepath.Clean(p),
		portStart:   DefaultPortStart,
		portEnd:     DefaultPortEnd,
		lockTimeout: defaultLockTimeout,
	}
}

// Path returns the resolved filesystem path of the registry JSON file.
func (s *Store) Path() string {
	return s.path
}

// StateDir returns the directory containing the registry file and sibling state.
func (s *Store) StateDir() string {
	return filepath.Dir(s.path)
}

// UpdatePIDs replaces the recorded PID list and UpdatedAt for an existing lane.
// It returns os.ErrNotExist if no lane is registered for worktreePath.
func (s *Store) UpdatePIDs(worktreePath string, pids []int) error {
	wtPath, err := fsutil.CanonicalPath(worktreePath)
	if err != nil {
		return err
	}
	ok, err := s.exists()
	if err != nil {
		return err
	}
	if !ok {
		return os.ErrNotExist
	}

	return fsutil.WithFileLock(context.Background(), s.lockPath(), s.lockTimeout, func() error {
		reg, err := s.loadLocked()
		if err != nil {
			return err
		}
		lane, ok := reg.Lanes[wtPath]
		if !ok {
			return os.ErrNotExist
		}
		clean := slices.Clone(pids)
		if clean == nil {
			clean = []int{}
		}
		lane.PIDs = clean
		lane.UpdatedAt = time.Now().UTC()
		reg.Lanes[wtPath] = lane
		return s.saveAtomicLocked(reg)
	})
}

// PrunePIDs removes only PIDs present in deadPIDs from the lane's recorded PID
// list under the registry lock, preserving any concurrently added live PIDs.
// It saves atomically only when at least one PID is removed and reports whether
// any PID was removed.
func (s *Store) PrunePIDs(worktreePath string, deadPIDs []int) (bool, error) {
	wtPath, err := fsutil.CanonicalPath(worktreePath)
	if err != nil {
		return false, err
	}
	if len(deadPIDs) == 0 {
		return false, nil
	}
	ok, err := s.exists()
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}

	dead := make(map[int]struct{}, len(deadPIDs))
	for _, pid := range deadPIDs {
		dead[pid] = struct{}{}
	}

	removed := false
	err = fsutil.WithFileLock(context.Background(), s.lockPath(), s.lockTimeout, func() error {
		reg, err := s.loadLocked()
		if err != nil {
			return err
		}
		lane, ok := reg.Lanes[wtPath]
		if !ok {
			return nil
		}
		kept := make([]int, 0, len(lane.PIDs))
		for _, pid := range lane.PIDs {
			if _, drop := dead[pid]; drop {
				removed = true
				continue
			}
			kept = append(kept, pid)
		}
		if !removed {
			return nil
		}
		lane.PIDs = kept
		lane.UpdatedAt = time.Now().UTC()
		reg.Lanes[wtPath] = lane
		return s.saveAtomicLocked(reg)
	})
	if err != nil {
		return false, err
	}
	return removed, nil
}

// Slugify converts input into a lowercase ASCII DNS-safe slug separated by '-'.
// The result is cleanly truncated and falls back to "lane" when empty.
func Slugify(input string) string {
	return slugifyWithSep(input, '-', maxDNSSlugLen)
}

// DBSlugify converts input into a lowercase ASCII database-safe slug separated by '_'.
// The result is cleanly truncated so "<repo>_<branch>" stays well under 63 bytes,
// and falls back to "lane" when empty.
func DBSlugify(input string) string {
	return slugifyWithSep(input, '_', maxDBSlugLen)
}

func slugifyWithSep(input string, sep rune, maxLen int) string {
	lower := strings.ToLower(input)
	var b strings.Builder
	b.Grow(len(lower))

	pendingSep := false
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if pendingSep && b.Len() > 0 {
				b.WriteRune(sep)
			}
			b.WriteRune(r)
			pendingSep = false
		} else if b.Len() > 0 {
			pendingSep = true
		}
	}

	out := b.String()
	if maxLen > 0 && len(out) > maxLen {
		out = out[:maxLen]
	}
	out = strings.Trim(out, string(sep))
	if out == "" {
		return emptySlugFallback
	}
	return out
}

// Allocate creates or idempotently updates the lane entry for req.WorktreePath.
// Existing lanes preserve their port range when it remains non-overlapping with
// other registered lanes and the requested width is unchanged (or <= 0).
// New allocations skip both registered overlaps and TCP ports already bound on 127.0.0.1
// (and [::1] when IPv6 loopback is supported).
func (s *Store) Allocate(req AllocateRequest) (Lane, error) {
	wtPath, err := fsutil.CanonicalPath(req.WorktreePath)
	if err != nil {
		return Lane{}, err
	}

	repoRoot := wtPath
	if strings.TrimSpace(req.RepoRoot) != "" {
		repoRoot, err = fsutil.CanonicalPath(req.RepoRoot)
		if err != nil {
			return Lane{}, err
		}
	}

	repoName := strings.TrimSpace(req.RepoName)
	if repoName == "" {
		repoName = filepath.Base(repoRoot)
		if repoName == "" || repoName == "." || repoName == string(filepath.Separator) {
			repoName = filepath.Base(wtPath)
		}
	}

	proxyPort, err := resolveProxyPort()
	if err != nil {
		return Lane{}, err
	}

	branch := strings.TrimSpace(req.Branch)
	branchSlug := Slugify(branch)
	repoSlug := Slugify(repoName)
	baseURL := formatLaneURL(branchSlug, repoSlug, proxyPort)
	baseDBName := fmt.Sprintf("%s_%s", DBSlugify(repoName), DBSlugify(branch))

	var allocated Lane
	err = fsutil.WithFileLock(context.Background(), s.lockPath(), s.lockTimeout, func() error {
		reg, err := s.loadLocked()
		if err != nil {
			return err
		}

		existing, exists := reg.Lanes[wtPath]

		hostCollides := func(candidateURL string) bool {
			host := urlHostname(candidateURL)
			for key, other := range reg.Lanes {
				if key == wtPath || other.WorktreePath == wtPath {
					continue
				}
				if strings.EqualFold(urlHostname(other.URL), host) {
					return true
				}
			}
			return false
		}
		dbNameCollides := func(candidateDB string) bool {
			for key, other := range reg.Lanes {
				if key == wtPath || other.WorktreePath == wtPath {
					continue
				}
				if other.DBName == candidateDB {
					return true
				}
			}
			return false
		}

		suffix := shortWorktreeHash(wtPath)
		hashedSlug := appendHashSuffix(branchSlug, suffix, '-', maxDNSLabelLen)
		hashedURL := formatLaneURL(hashedSlug, repoSlug, proxyPort)

		laneSlug := branchSlug
		laneURL := baseURL
		if exists && existing.Slug == hashedSlug && !hostCollides(hashedURL) {
			laneSlug = hashedSlug
			laneURL = hashedURL
		} else if hostCollides(laneURL) {
			laneSlug = hashedSlug
			laneURL = hashedURL
			for i := 1; hostCollides(laneURL); i++ {
				nextSuffix := shortWorktreeHash(wtPath + strconv.Itoa(i))
				laneSlug = appendHashSuffix(branchSlug, nextSuffix, '-', maxDNSLabelLen)
				laneURL = formatLaneURL(laneSlug, repoSlug, proxyPort)
			}
		}

		hashedDBName := appendHashSuffix(baseDBName, suffix, '_', maxDBNameLen)
		laneDBName := baseDBName
		if exists && existing.DBName == hashedDBName && !dbNameCollides(hashedDBName) {
			laneDBName = hashedDBName
		} else if dbNameCollides(laneDBName) {
			laneDBName = hashedDBName
			for i := 1; dbNameCollides(laneDBName); i++ {
				nextSuffix := shortWorktreeHash(wtPath + strconv.Itoa(i))
				laneDBName = appendHashSuffix(baseDBName, nextSuffix, '_', maxDBNameLen)
			}
		}

		now := time.Now().UTC()

		width := req.PortWidth
		if width <= 0 {
			if exists && existing.PortEnd >= existing.PortStart {
				width = existing.PortEnd - existing.PortStart + 1
			} else {
				width = DefaultPortWidth
			}
		}

		maxWidth := s.portEnd - s.portStart + 1
		if width > maxWidth {
			return fmt.Errorf("registry: requested port width %d exceeds pool [%d, %d]", width, s.portStart, s.portEnd)
		}

		chromeOffset, err := resolveChromeOffset(req.ChromePortOffset, width)
		if err != nil {
			return err
		}

		portStart := 0
		portEnd := 0
		keepExistingRange := false
		if exists && existing.PortStart > 0 && existing.PortEnd >= existing.PortStart {
			existingWidth := existing.PortEnd - existing.PortStart + 1
			if existingWidth == width && !overlapsAny(existing.PortStart, existing.PortEnd, reg.Lanes, wtPath) {
				portStart = existing.PortStart
				portEnd = existing.PortEnd
				keepExistingRange = true
			}
		}

		if !keepExistingRange {
			portStart, portEnd, err = s.findFreeRange(width, reg.Lanes, wtPath)
			if err != nil {
				return err
			}
		}

		createdAt := now
		pids := []int{}
		laneID := makeLaneID(repoSlug, branchSlug, wtPath)
		if exists {
			if !existing.CreatedAt.IsZero() {
				createdAt = existing.CreatedAt
			}
			if existing.PIDs != nil {
				pids = slices.Clone(existing.PIDs)
			}
			if existing.ID != "" {
				laneID = existing.ID
			}
		}

		lane := Lane{
			ID:           laneID,
			RepoRoot:     repoRoot,
			RepoName:     repoName,
			WorktreePath: wtPath,
			Branch:       branch,
			Slug:         laneSlug,
			PortStart:    portStart,
			PortEnd:      portEnd,
			URL:          laneURL,
			DBName:       laneDBName,
			ChromePort:   portStart + chromeOffset,
			Stack:        req.Stack,
			PIDs:         pids,
			CreatedAt:    createdAt,
			UpdatedAt:    now,
		}

		reg.Lanes[wtPath] = lane
		if err := s.saveAtomicLocked(reg); err != nil {
			return err
		}
		allocated = cloneLane(lane)
		return nil
	})
	if err != nil {
		return Lane{}, err
	}
	return allocated, nil
}

// ReleaseIf conditionally removes the lane registered for worktreePath under the
// registry lock. If the lane does not exist, it returns (Lane{}, false, nil).
// If shouldRelease returns false, it keeps the lane and returns (lane, false, nil).
// Otherwise it deletes the entry atomically and returns (lane, true, nil).
func (s *Store) ReleaseIf(worktreePath string, shouldRelease func(Lane) bool) (Lane, bool, error) {
	wtPath, err := fsutil.CanonicalPath(worktreePath)
	if err != nil {
		return Lane{}, false, err
	}
	ok, err := s.exists()
	if err != nil {
		return Lane{}, false, err
	}
	if !ok {
		return Lane{}, false, nil
	}

	var target Lane
	removed := false
	err = fsutil.WithFileLock(context.Background(), s.lockPath(), s.lockTimeout, func() error {
		reg, err := s.loadLocked()
		if err != nil {
			return err
		}
		lane, ok := reg.Lanes[wtPath]
		if !ok {
			return nil
		}
		target = cloneLane(lane)
		if shouldRelease != nil && !shouldRelease(cloneLane(lane)) {
			return nil
		}
		delete(reg.Lanes, wtPath)
		if err := s.saveAtomicLocked(reg); err != nil {
			return err
		}
		removed = true
		return nil
	})
	if err != nil {
		return Lane{}, false, err
	}
	return target, removed, nil
}

// Release removes the lane registered for worktreePath atomically.
// It returns (true, nil) if removed, or (false, nil) if not present.
func (s *Store) Release(worktreePath string) (bool, error) {
	_, removed, err := s.ReleaseIf(worktreePath, nil)
	return removed, err
}

// Get retrieves the lane entry for worktreePath.
func (s *Store) Get(worktreePath string) (Lane, bool, error) {
	wtPath, err := fsutil.CanonicalPath(worktreePath)
	if err != nil {
		return Lane{}, false, err
	}
	ok, err := s.exists()
	if err != nil {
		return Lane{}, false, err
	}
	if !ok {
		return Lane{}, false, nil
	}

	var found Lane
	var foundOK bool
	err = fsutil.WithFileLock(context.Background(), s.lockPath(), s.lockTimeout, func() error {
		reg, err := s.loadLocked()
		if err != nil {
			return err
		}
		lane, exists := reg.Lanes[wtPath]
		if !exists {
			return nil
		}
		found = cloneLane(lane)
		foundOK = true
		return nil
	})
	if err != nil {
		return Lane{}, false, err
	}
	return found, foundOK, nil
}

// List returns all registered lanes sorted deterministically by PortStart,
// then WorktreePath. Empty registries return an empty non-nil slice.
func (s *Store) List() ([]Lane, error) {
	ok, err := s.exists()
	if err != nil {
		return nil, err
	}
	if !ok {
		return []Lane{}, nil
	}

	var lanes []Lane
	err = fsutil.WithFileLock(context.Background(), s.lockPath(), s.lockTimeout, func() error {
		reg, err := s.loadLocked()
		if err != nil {
			return err
		}
		lanes = sortedLanes(reg.Lanes)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return lanes, nil
}

// ReadSnapshot reads and parses the registry directly without acquiring the
// cross-process write lock, returning sorted cloned lanes. Missing registries
// return an empty non-nil slice. Transient read/JSON errors during concurrent
// atomic renames are retried briefly.
func (s *Store) ReadSnapshot() ([]Lane, error) {
	var lastErr error
	for attempt := 0; attempt < snapshotMaxRetries; attempt++ {
		if attempt > 0 {
			time.Sleep(snapshotRetryDelay)
		}
		data, err := os.ReadFile(s.path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return []Lane{}, nil
			}
			lastErr = fmt.Errorf("registry: read %s: %w", s.path, err)
			continue
		}
		reg, err := parseRegistry(data, s.path)
		if err != nil {
			if errors.Is(err, errUnsupportedVersion) {
				return nil, err
			}
			lastErr = err
			continue
		}
		return sortedLanes(reg.Lanes), nil
	}
	return nil, lastErr
}

// WithNamedLockContext acquires a cross-process advisory file lock under
// <registryDir>/locks/<slug>-<sha256[:8]>.lock honoring ctx and timeout,
// executes fn while holding the lock, and always releases the lock on return
// or panic. A timeout <= 0 performs a single non-blocking attempt.
func (s *Store) WithNamedLockContext(ctx context.Context, name string, timeout time.Duration, fn func() error) error {
	sum := sha256.Sum256([]byte(name))
	lockName := fmt.Sprintf("%s-%s.lock", Slugify(name), hex.EncodeToString(sum[:4]))
	lockPath := filepath.Join(filepath.Dir(s.path), "locks", lockName)
	return fsutil.WithFileLock(ctx, lockPath, timeout, fn)
}

// WithNamedLock acquires a named lock using context.Background().
func (s *Store) WithNamedLock(name string, timeout time.Duration, fn func() error) error {
	return s.WithNamedLockContext(context.Background(), name, timeout, fn)
}

func (s *Store) lockPath() string {
	return s.path + ".lock"
}

func (s *Store) exists() (bool, error) {
	_, err := os.Stat(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("registry: stat %s: %w", s.path, err)
	}
	return true, nil
}

var errUnsupportedVersion = errors.New("unsupported schema version")

func (s *Store) loadLocked() (Registry, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Registry{
				Version: SchemaVersion,
				Lanes:   make(map[string]Lane),
			}, nil
		}
		return Registry{}, fmt.Errorf("registry: read %s: %w", s.path, err)
	}
	return parseRegistry(data, s.path)
}

func parseRegistry(data []byte, path string) (Registry, error) {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return Registry{}, fmt.Errorf("registry: parse %s: expected JSON object, got null", path)
	}

	var reg Registry
	if err := json.Unmarshal(data, &reg); err != nil {
		return Registry{}, fmt.Errorf("registry: parse %s: %w", path, err)
	}
	if reg.Version != 0 && reg.Version != SchemaVersion {
		return Registry{}, fmt.Errorf("registry: %w %d in %s (expected %d)", errUnsupportedVersion, reg.Version, path, SchemaVersion)
	}
	reg.Version = SchemaVersion
	if reg.Lanes == nil {
		reg.Lanes = make(map[string]Lane)
	}
	return reg, nil
}

func sortedLanes(lanesMap map[string]Lane) []Lane {
	lanes := make([]Lane, 0, len(lanesMap))
	for _, lane := range lanesMap {
		lanes = append(lanes, cloneLane(lane))
	}
	sort.Slice(lanes, func(i, j int) bool {
		if lanes[i].PortStart != lanes[j].PortStart {
			return lanes[i].PortStart < lanes[j].PortStart
		}
		return lanes[i].WorktreePath < lanes[j].WorktreePath
	})
	return lanes
}

func (s *Store) saveAtomicLocked(reg Registry) error {
	reg.Version = SchemaVersion
	if reg.Lanes == nil {
		reg.Lanes = make(map[string]Lane)
	}

	payload, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		return fmt.Errorf("registry: marshal: %w", err)
	}
	payload = append(payload, '\n')

	if err := fsutil.WriteFileAtomic(s.path, payload, 0o600); err != nil {
		return fmt.Errorf("registry: %w", err)
	}
	return nil
}

func (s *Store) findFreeRange(width int, lanes map[string]Lane, excludeKey string) (int, int, error) {
	for start := s.portStart; start+width-1 <= s.portEnd; start += width {
		end := start + width - 1
		if overlapsAny(start, end, lanes, excludeKey) {
			continue
		}
		if !rangePortsAvailable(start, end) {
			continue
		}
		return start, end, nil
	}
	return 0, 0, fmt.Errorf("registry: no free port range of width %d in [%d, %d]", width, s.portStart, s.portEnd)
}

func overlapsAny(start, end int, lanes map[string]Lane, excludeKey string) bool {
	for key, lane := range lanes {
		if key == excludeKey {
			continue
		}
		if lane.PortStart <= 0 || lane.PortEnd < lane.PortStart {
			continue
		}
		if start <= lane.PortEnd && lane.PortStart <= end {
			return true
		}
	}
	return false
}

func hasIPv6Loopback() bool {
	ipv6ProbeOnce.Do(func() {
		ln, err := net.Listen("tcp6", "[::1]:0")
		if err == nil {
			ipv6Loopback = true
			_ = ln.Close()
		}
	})
	return ipv6Loopback
}

func rangePortsAvailable(start, end int) bool {
	checkIPv6 := hasIPv6Loopback()
	for port := start; port <= end; port++ {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return false
		}
		_ = ln.Close()
		if checkIPv6 {
			ln6, err := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", port))
			if err != nil {
				if isAddrInUse(err) {
					return false
				}
				continue
			}
			_ = ln6.Close()
		}
	}
	return true
}

func resolveProxyPort() (int, error) {
	raw := strings.TrimSpace(os.Getenv("TREELANE_PROXY_PORT"))
	if raw == "" {
		return DefaultProxyPort, nil
	}
	p, err := strconv.Atoi(raw)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("registry: invalid TREELANE_PROXY_PORT %q (expected 1-65535)", raw)
	}
	return p, nil
}

func urlHostname(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if u, err := url.Parse(trimmed); err == nil && u.Hostname() != "" {
		return strings.ToLower(u.Hostname())
	}
	return strings.ToLower(trimmed)
}

func formatLaneURL(branchSlug, repoSlug string, proxyPort int) string {
	host := fmt.Sprintf("%s.%s.localhost", branchSlug, repoSlug)
	if proxyPort == 80 {
		return "http://" + host
	}
	return fmt.Sprintf("http://%s:%d", host, proxyPort)
}

func resolveChromeOffset(offset, width int) (int, error) {
	if offset <= 0 {
		return width - 1, nil
	}
	if offset >= width {
		return 0, fmt.Errorf("registry: chrome port offset %d out of range for port width %d", offset, width)
	}
	return offset, nil
}

func shortWorktreeHash(wtPath string) string {
	sum := sha256.Sum256([]byte(wtPath))
	return hex.EncodeToString(sum[:3])
}

func appendHashSuffix(base, suffix string, sep rune, maxLen int) string {
	maxBase := maxLen - 1 - len(suffix)
	if len(base) > maxBase {
		base = strings.TrimRight(base[:maxBase], string(sep))
	}
	if base == "" {
		return suffix
	}
	return base + string(sep) + suffix
}

func makeLaneID(repoSlug, branchSlug, wtPath string) string {
	sum := sha256.Sum256([]byte(wtPath))
	return fmt.Sprintf("%s-%s-%s", repoSlug, branchSlug, hex.EncodeToString(sum[:4]))
}

func cloneLane(in Lane) Lane {
	out := in
	out.PIDs = slices.Clone(in.PIDs)
	return out
}
