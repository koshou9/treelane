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

	"github.com/koshou9/treelane/internal/fsutil"
	"github.com/koshou9/treelane/internal/registry"
)

const (
	defaultLockStaleAge = 5 * time.Minute
	orphanPollInterval  = 25 * time.Millisecond
)

var (
	orphanGraceTimeout    = 600 * time.Millisecond
	beforeRemoveStaleLock func(lockPath string)
)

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

// Report summarizes all findings and how many were repaired or failed.
type Report struct {
	Findings []Finding `json:"findings"`
	Fixed    int       `json:"fixed"`
	Failed   int       `json:"failed,omitempty"`
}

// ProbeSupported reports whether the current platform supports native PID
// liveness probing and termination without a custom Options.ProbePID.
func ProbeSupported() bool {
	return probeSupported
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
				remainingOrphans := 0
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
								report.Failed++
								remainingOrphans++
							} else if waitForPIDExit(probe, pid, orphanGraceTimeout) {
								f.Fixed = true
								f.Message = fmt.Sprintf("sent SIGTERM to orphan pid %d", pid)
								report.Fixed++
							} else {
								f.Message = fmt.Sprintf("sent SIGTERM to orphan pid %d, but process remained alive after %s", pid, orphanGraceTimeout)
								report.Failed++
								remainingOrphans++
							}
						} else {
							remainingOrphans++
						}
						report.Findings = append(report.Findings, f)
					}
				} else if opts.Fix && opts.KillOrphans && !probeSupported && len(lane.PIDs) > 0 {
					remainingOrphans += len(lane.PIDs)
					report.Failed++
					report.Findings = append(report.Findings, Finding{
						Kind:     "orphan_pid",
						Severity: "error",
						Target:   lane.WorktreePath,
						Message:  "orphan PID probing/termination is not supported on this platform",
					})
				}

				f := Finding{
					Kind:     "stale_lane",
					Severity: "warn",
					Target:   lane.WorktreePath,
					Message:  "registered worktree no longer exists",
				}
				if opts.Fix {
					if remainingOrphans > 0 {
						f.Message = fmt.Sprintf("registered worktree no longer exists; keeping lane because %d orphan pid(s) remain running", remainingOrphans)
					} else {
						removedLane, removed, err := opts.Store.ReleaseIf(lane.WorktreePath, func(latest registry.Lane) bool {
							if _, lerr := os.Stat(latest.WorktreePath); !errors.Is(lerr, os.ErrNotExist) {
								return false
							}
							if doProbe {
								for _, pid := range latest.PIDs {
									if pid > 0 && probe(pid) {
										return false
									}
								}
							}
							return true
						})
						if err != nil {
							return report, err
						}
						if removed {
							f.Fixed = true
							f.Message = "released stale lane"
							if chromeRemoved, rerr := fsutil.RemoveSafeChromeDir(stateDir, removedLane.Slug); rerr != nil {
								f.Message = fmt.Sprintf("released stale lane (chrome cleanup failed: %v)", rerr)
								report.Failed++
							} else if chromeRemoved {
								f.Message = "released stale lane and removed chrome dir"
							}
							report.Fixed++
						} else {
							f.Message = "registered worktree no longer exists; skipped release because lane changed during scan"
						}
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

			var deadPIDs []int
			var deadFindings []int
			for _, pid := range lane.PIDs {
				if pid > 0 && probe(pid) {
					continue
				}
				deadPIDs = append(deadPIDs, pid)
				idx := len(report.Findings)
				report.Findings = append(report.Findings, Finding{
					Kind:     "dead_pid",
					Severity: "info",
					Target:   fmt.Sprintf("%s (pid %d)", lane.WorktreePath, pid),
					Message:  fmt.Sprintf("recorded pid %d is no longer running", pid),
				})
				deadFindings = append(deadFindings, idx)
			}

			if opts.Fix && len(deadPIDs) > 0 {
				removed, err := opts.Store.PrunePIDs(lane.WorktreePath, deadPIDs)
				if err != nil {
					return report, err
				}
				if removed {
					for _, idx := range deadFindings {
						report.Findings[idx].Fixed = true
						report.Findings[idx].Message += " (pruned)"
						report.Fixed++
					}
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

		info, err := os.Lstat(lockPath)
		if err != nil || !info.Mode().IsRegular() {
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
			if beforeRemoveStaleLock != nil {
				beforeRemoveStaleLock(lockPath)
			}
			cur, lerr := os.Lstat(lockPath)
			if lerr != nil {
				if errors.Is(lerr, os.ErrNotExist) {
					continue
				}
				f.Message = fmt.Sprintf("failed to re-stat stale git index.lock: %v", lerr)
				report.Failed++
			} else if !cur.Mode().IsRegular() || !cur.ModTime().Equal(info.ModTime()) || cur.Size() != info.Size() || time.Since(cur.ModTime()) <= staleAge {
				f.Message = "skipped git index.lock: file changed during scan"
			} else if err := os.Remove(lockPath); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					f.Message = "skipped git index.lock: file disappeared before removal"
				} else {
					f.Message = fmt.Sprintf("failed to remove stale git index.lock: %v", err)
					report.Failed++
				}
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

func waitForPIDExit(probe func(int) bool, pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if !probe(pid) {
			return true
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		wait := orphanPollInterval
		if wait > remaining {
			wait = remaining
		}
		time.Sleep(wait)
	}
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
	if canonical, err := fsutil.CanonicalPath(path); err == nil {
		return canonical
	}
	return filepath.Clean(path)
}
