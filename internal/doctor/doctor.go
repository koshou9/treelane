// Package doctor scans treelane state and git directories for stale lanes,
// dead or orphaned recorded PIDs, and stale .git/index.lock files.
package doctor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/treelane/treelane/internal/registry"
)

const defaultLockStaleAge = 5 * time.Minute

// Options configures a doctor scan and optional repairs.
type Options struct {
	Store        *registry.Store
	RepoRoot     string
	LockStaleAge time.Duration
	Fix          bool
	KillOrphans  bool
	ProbePID     func(pid int) bool
}

// Finding represents a single issue detected during Scan.
type Finding struct {
	Kind     string `json:"kind"`
	Severity string `json:"severity"`
	Target   string `json:"target"`
	Message  string `json:"message"`
	Fixed    bool   `json:"fixed"`
}

// Report summarizes all findings and how many were repaired.
type Report struct {
	Findings []Finding `json:"findings"`
	Fixed    int       `json:"fixed"`
}

// Scan inspects registered lanes and git lockfiles. With Fix enabled, it
// releases stale lanes (and cleans their safe chrome dir), prunes dead PIDs on
// live lanes, removes stale index.lock files, and—only when KillOrphans is also
// true—sends SIGTERM to explicitly recorded orphaned PIDs (never by port).
func Scan(opts Options) (Report, error) {
	report := Report{Findings: []Finding{}}

	staleAge := opts.LockStaleAge
	if staleAge <= 0 {
		staleAge = defaultLockStaleAge
	}

	probe := opts.ProbePID
	doProbe := probe != nil || probeSupported
	if probe == nil {
		probe = defaultProbePID
	}

	var candidateDirs []string
	if root := strings.TrimSpace(opts.RepoRoot); root != "" {
		candidateDirs = append(candidateDirs, root)
	}

	if opts.Store != nil {
		lanes, err := opts.Store.List()
		if err != nil {
			return report, err
		}

		stateDir := opts.Store.StateDir()
		for _, lane := range lanes {
			if strings.TrimSpace(lane.RepoRoot) != "" {
				candidateDirs = append(candidateDirs, lane.RepoRoot)
			}

			_, statErr := os.Stat(lane.WorktreePath)
			if errors.Is(statErr, os.ErrNotExist) {
				if doProbe {
					for _, pid := range lane.PIDs {
						if pid <= 0 || !probe(pid) {
							continue
						}
						f := Finding{
							Kind:     "orphan_pid",
							Severity: "warn",
							Target:   fmt.Sprintf("%s (pid %d)", lane.WorktreePath, pid),
							Message:  fmt.Sprintf("recorded pid %d is still running for deleted worktree", pid),
						}
						if opts.Fix && opts.KillOrphans {
							if err := terminatePID(pid); err != nil {
								f.Message = fmt.Sprintf("failed to terminate orphan pid %d: %v", pid, err)
							} else {
								f.Fixed = true
								f.Message = fmt.Sprintf("sent SIGTERM to orphan pid %d", pid)
								report.Fixed++
							}
						}
						report.Findings = append(report.Findings, f)
					}
				}

				f := Finding{
					Kind:     "stale_lane",
					Severity: "warn",
					Target:   lane.WorktreePath,
					Message:  "registered worktree no longer exists",
				}
				if opts.Fix {
					removed, err := opts.Store.Release(lane.WorktreePath)
					if err != nil {
						return report, err
					}
					if removed {
						f.Fixed = true
						f.Message = "released stale lane"
						if chromeDir, ok := safeChromeDir(stateDir, lane.Slug); ok {
							if info, lerr := os.Lstat(chromeDir); lerr == nil && info.Mode()&os.ModeSymlink == 0 {
								if rerr := os.RemoveAll(chromeDir); rerr == nil {
									f.Message = "released stale lane and removed chrome dir"
								} else {
									f.Message = fmt.Sprintf("released stale lane (chrome cleanup failed: %v)", rerr)
								}
							}
						}
						report.Fixed++
					}
				}
				report.Findings = append(report.Findings, f)
				continue
			}
			if statErr != nil {
				report.Findings = append(report.Findings, Finding{
					Kind:     "stale_lane",
					Severity: "error",
					Target:   lane.WorktreePath,
					Message:  fmt.Sprintf("stat worktree failed: %v", statErr),
				})
				continue
			}

			candidateDirs = append(candidateDirs, lane.WorktreePath)
			if !doProbe || len(lane.PIDs) == 0 {
				continue
			}

			alive := make([]int, 0, len(lane.PIDs))
			var deadFindings []int
			for _, pid := range lane.PIDs {
				if pid > 0 && probe(pid) {
					alive = append(alive, pid)
					continue
				}
				idx := len(report.Findings)
				report.Findings = append(report.Findings, Finding{
					Kind:     "dead_pid",
					Severity: "info",
					Target:   fmt.Sprintf("%s (pid %d)", lane.WorktreePath, pid),
					Message:  fmt.Sprintf("recorded pid %d is no longer running", pid),
				})
				deadFindings = append(deadFindings, idx)
			}

			if opts.Fix && len(deadFindings) > 0 {
				if err := opts.Store.UpdatePIDs(lane.WorktreePath, alive); err != nil {
					return report, err
				}
				for _, idx := range deadFindings {
					report.Findings[idx].Fixed = true
					report.Findings[idx].Message += " (pruned)"
					report.Fixed++
				}
			}
		}
	}

	now := time.Now()
	seenLocks := make(map[string]bool)
	for _, dir := range candidateDirs {
		gitDir := resolveGitDir(dir)
		if gitDir == "" {
			continue
		}
		lockPath := filepath.Join(gitDir, "index.lock")
		key := canonicalKey(lockPath)
		if seenLocks[key] {
			continue
		}
		seenLocks[key] = true

		info, err := os.Stat(lockPath)
		if err != nil || info.IsDir() {
			continue
		}
		age := now.Sub(info.ModTime())
		if age <= staleAge {
			continue
		}

		f := Finding{
			Kind:     "stale_git_lock",
			Severity: "warn",
			Target:   lockPath,
			Message:  fmt.Sprintf("git index.lock is %s old (threshold %s)", age.Round(time.Second), staleAge),
		}
		if opts.Fix {
			if err := os.Remove(lockPath); err != nil {
				f.Message = fmt.Sprintf("failed to remove stale git index.lock: %v", err)
			} else {
				f.Fixed = true
				f.Message = fmt.Sprintf("removed stale git index.lock (%s old)", age.Round(time.Second))
				report.Fixed++
			}
		}
		report.Findings = append(report.Findings, f)
	}

	return report, nil
}

func safeChromeDir(stateDir, slug string) (string, bool) {
	if slug == "" || slug == "." || slug == ".." || strings.ContainsAny(slug, `/\`) {
		return "", false
	}
	base := filepath.Clean(filepath.Join(stateDir, "chrome"))
	target := filepath.Clean(filepath.Join(base, slug))
	rel, err := filepath.Rel(base, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return target, true
}

func resolveGitDir(dir string) string {
	dotGit := filepath.Join(dir, ".git")
	info, err := os.Stat(dotGit)
	if err != nil {
		return ""
	}
	if info.IsDir() {
		return filepath.Clean(dotGit)
	}
	data, err := os.ReadFile(dotGit)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "gitdir:") {
			target := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
			if target == "" {
				return ""
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(dir, target)
			}
			return filepath.Clean(target)
		}
	}
	return ""
}

func canonicalKey(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}
