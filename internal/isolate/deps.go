// Package isolate handles dependency sharing, SQLite copying, and database
// URL/provisioning helpers for isolated git worktree lanes.
package isolate

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/koshou9/treelane/internal/fsutil"
)

// DepEntry describes the action taken for a single dependency directory.
type DepEntry struct {
	Name    string `json:"name"`
	Method  string `json:"method"`
	Skipped bool   `json:"skipped,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// DepsResult summarizes SyncDeps actions for a worktree.
type DepsResult struct {
	Entries []DepEntry `json:"entries"`
}

// SQLiteResult describes the action taken for a single SQLite database file.
type SQLiteResult struct {
	Source string `json:"source"`
	Dest   string `json:"dest"`
	Copied bool   `json:"copied"`
	Reason string `json:"reason,omitempty"`
}

var depDirs = []string{"node_modules", ".venv"}

const isolateLockTimeout = 30 * time.Second

// ValidateDepMode reports whether mode is a supported dependency sync mode.
// An empty mode defaults to "auto".
func ValidateDepMode(mode string) error {
	switch normalizeDepMode(mode) {
	case "auto", "clone", "symlink", "copy", "skip":
		return nil
	default:
		return fmt.Errorf("isolate: unknown deps mode %q (expected auto, clone, symlink, copy, or skip)", normalizeDepMode(mode))
	}
}

func normalizeDepMode(mode string) string {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		return "auto"
	}
	return mode
}

// SyncDeps shares or clones dependency directories (node_modules, .venv) from
// mainRoot into worktreePath without overwriting existing destinations.
// mode must be one of "", "auto", "clone", "symlink", "copy", or "skip".
func SyncDeps(mainRoot, worktreePath, mode string, frameworks []string) (DepsResult, error) {
	return SyncDepsContext(context.Background(), mainRoot, worktreePath, mode, frameworks)
}

// SyncDepsContext is the context-aware variant of SyncDeps.
func SyncDepsContext(ctx context.Context, mainRoot, worktreePath, mode string, frameworks []string) (DepsResult, error) {
	res := DepsResult{Entries: []DepEntry{}}
	if err := ValidateDepMode(mode); err != nil {
		return res, err
	}
	mode = normalizeDepMode(mode)
	if mode == "skip" {
		return res, nil
	}
	canonicalMain, err := fsutil.CanonicalPath(mainRoot)
	if err != nil {
		return res, fmt.Errorf("isolate: canonicalize main root: %w", err)
	}
	canonicalWT, err := fsutil.CanonicalPath(worktreePath)
	if err != nil {
		return res, fmt.Errorf("isolate: canonicalize worktree path: %w", err)
	}
	if canonicalMain == canonicalWT {
		return res, nil
	}

	realCopy := needsRealCopy(frameworks)
	lockPath := fsutil.TempLockPath("treelane-isolate", canonicalWT)
	err = fsutil.WithFileLock(ctx, lockPath, isolateLockTimeout, func() error {
		for _, name := range depDirs {
			if err := ctx.Err(); err != nil {
				return err
			}
			src := filepath.Join(mainRoot, name)
			linfo, err := os.Lstat(src)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return fmt.Errorf("isolate: lstat %s: %w", src, err)
			}

			resolvedSrc := src
			if linfo.Mode()&os.ModeSymlink != 0 {
				eval, err := filepath.EvalSymlinks(src)
				if err != nil {
					if errors.Is(err, os.ErrNotExist) {
						continue
					}
					return fmt.Errorf("isolate: resolve symlink %s: %w", src, err)
				}
				resolvedSrc = eval
				st, err := os.Stat(resolvedSrc)
				if err != nil {
					if errors.Is(err, os.ErrNotExist) {
						continue
					}
					return fmt.Errorf("isolate: stat %s: %w", resolvedSrc, err)
				}
				if !st.IsDir() {
					continue
				}
			} else {
				if !linfo.IsDir() {
					continue
				}
				if eval, err := filepath.EvalSymlinks(src); err == nil {
					resolvedSrc = eval
				} else if abs, absErr := filepath.Abs(src); absErr == nil {
					resolvedSrc = abs
				}
			}

			dst := filepath.Join(worktreePath, name)
			if _, err := os.Lstat(dst); err == nil {
				res.Entries = append(res.Entries, DepEntry{
					Name:    name,
					Skipped: true,
					Reason:  "already exists",
				})
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("isolate: lstat %s: %w", dst, err)
			}

			entry, err := syncOneDep(ctx, resolvedSrc, dst, worktreePath, name, mode, realCopy)
			if err != nil {
				return err
			}
			res.Entries = append(res.Entries, entry)
		}
		return nil
	})
	return res, err
}

func syncOneDep(ctx context.Context, src, dst, worktreePath, name, mode string, realCopy bool) (DepEntry, error) {
	switch mode {
	case "symlink":
		if err := os.Symlink(src, dst); err != nil {
			return DepEntry{}, fmt.Errorf("isolate: symlink %s -> %s: %w", dst, src, err)
		}
		return DepEntry{Name: name, Method: "symlink"}, nil
	case "clone":
		if err := cloneDir(ctx, src, dst, worktreePath, name); err != nil {
			return DepEntry{}, err
		}
		return DepEntry{Name: name, Method: "clone"}, nil
	case "copy":
		if runtime.GOOS == "windows" {
			// shortcut: Windows stdlib has no recursive CoW/cp helper; skip real copy cleanly.
			return DepEntry{Name: name, Skipped: true, Reason: "copy unsupported on windows"}, nil
		}
		if err := copyDir(ctx, src, dst, worktreePath, name); err != nil {
			return DepEntry{}, err
		}
		return DepEntry{Name: name, Method: "copy"}, nil
	default: // "auto"
		if err := cloneDir(ctx, src, dst, worktreePath, name); err == nil {
			return DepEntry{Name: name, Method: "clone"}, nil
		} else if ctx.Err() != nil {
			return DepEntry{}, ctx.Err()
		}
		if realCopy {
			if runtime.GOOS == "windows" {
				// shortcut: Windows stdlib lacks recursive cp; fall back to symlink or skip with reason.
				if err := os.Symlink(src, dst); err != nil {
					return DepEntry{Name: name, Skipped: true, Reason: fmt.Sprintf("clone and symlink unavailable on windows: %v", err)}, nil
				}
				return DepEntry{Name: name, Method: "symlink", Reason: "windows copy fallback"}, nil
			}
			if err := copyDir(ctx, src, dst, worktreePath, name); err != nil {
				return DepEntry{}, err
			}
			return DepEntry{Name: name, Method: "copy"}, nil
		}
		if err := os.Symlink(src, dst); err != nil {
			return DepEntry{}, fmt.Errorf("isolate: symlink %s -> %s: %w", dst, src, err)
		}
		return DepEntry{Name: name, Method: "symlink"}, nil
	}
}

func cloneDir(ctx context.Context, src, dst, worktreePath, name string) error {
	switch runtime.GOOS {
	case "darwin":
		return runDirCopy(ctx, "cp", []string{"-cR"}, src, dst, worktreePath, name)
	case "linux":
		return runDirCopy(ctx, "cp", []string{"--reflink=always", "-r"}, src, dst, worktreePath, name)
	default:
		return fmt.Errorf("isolate: CoW clone unsupported on %s", runtime.GOOS)
	}
}

func copyDir(ctx context.Context, src, dst, worktreePath, name string) error {
	return runDirCopy(ctx, "cp", []string{"-R"}, src, dst, worktreePath, name)
}

func runDirCopy(ctx context.Context, bin string, flags []string, src, dst, worktreePath, name string) error {
	tmp, err := uniqueTempPath(worktreePath, name)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(tmp)
		}
	}()

	args := append(append([]string{}, flags...), src, tmp)
	if out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("isolate: %s %s: %w: %s", bin, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	if err := os.Rename(tmp, dst); err != nil {
		return fmt.Errorf("isolate: rename %s -> %s: %w", tmp, dst, err)
	}
	cleanup = false
	return nil
}

func uniqueTempPath(dir, name string) (string, error) {
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("isolate: random suffix: %w", err)
	}
	return filepath.Join(dir, fmt.Sprintf(".treelane-tmp-%s-%s", name, hex.EncodeToString(buf[:]))), nil
}

func needsRealCopy(frameworks []string) bool {
	for _, fw := range frameworks {
		switch strings.ToLower(fw) {
		case "vite", "vitest", "pnpm-workspace":
			return true
		}
	}
	return false
}

// IsolateSQLite atomically copies each relative SQLite database file (and any
// sibling -wal file) from mainRoot into worktreePath without overwriting
// existing destination files. -shm files are skipped because SQLite rebuilds
// them safely on open. Absolute, ..-escaping, or symlink-escaping paths fail.
func IsolateSQLite(mainRoot, worktreePath string, sqliteFiles []string) ([]SQLiteResult, error) {
	return IsolateSQLiteContext(context.Background(), mainRoot, worktreePath, sqliteFiles)
}

// IsolateSQLiteContext is the context-aware variant of IsolateSQLite.
func IsolateSQLiteContext(ctx context.Context, mainRoot, worktreePath string, sqliteFiles []string) ([]SQLiteResult, error) {
	results := make([]SQLiteResult, 0, len(sqliteFiles))
	canonicalMain, err := fsutil.CanonicalPath(mainRoot)
	if err != nil {
		return results, fmt.Errorf("isolate: canonicalize main root: %w", err)
	}
	canonicalWT, err := fsutil.CanonicalPath(worktreePath)
	if err != nil {
		return results, fmt.Errorf("isolate: canonicalize worktree path: %w", err)
	}
	sameRoot := canonicalMain == canonicalWT

	run := func() error {
		for _, rel := range sqliteFiles {
			if err := ctx.Err(); err != nil {
				return err
			}
			nativeRel := filepath.FromSlash(rel)
			if rel == "" || filepath.IsAbs(nativeRel) || !filepath.IsLocal(nativeRel) {
				return fmt.Errorf("isolate: unsafe sqlite path %q", rel)
			}
			cleaned := filepath.Clean(nativeRel)
			src := filepath.Join(mainRoot, cleaned)
			dst := filepath.Join(worktreePath, cleaned)

			if sameRoot {
				results = append(results, SQLiteResult{Source: src, Dest: dst, Reason: "same root"})
				continue
			}

			canonicalSrc, err := fsutil.CanonicalPath(src)
			if err != nil {
				return fmt.Errorf("isolate: canonicalize sqlite source %q: %w", rel, err)
			}
			if !isWithinDir(canonicalMain, canonicalSrc) {
				return fmt.Errorf("isolate: sqlite source %q escapes main root", rel)
			}

			canonicalDst, err := fsutil.CanonicalPath(dst)
			if err != nil {
				return fmt.Errorf("isolate: canonicalize sqlite destination %q: %w", rel, err)
			}
			if !isWithinDir(canonicalWT, canonicalDst) {
				return fmt.Errorf("isolate: sqlite destination %q escapes worktree", rel)
			}

			resolvedSrc, err := filepath.EvalSymlinks(src)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					results = append(results, SQLiteResult{Source: src, Dest: dst, Reason: "source missing"})
					continue
				}
				return fmt.Errorf("isolate: resolve %s: %w", src, err)
			}
			if !isWithinDir(canonicalMain, resolvedSrc) {
				return fmt.Errorf("isolate: sqlite source %q escapes main root", rel)
			}

			info, err := os.Stat(resolvedSrc)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					results = append(results, SQLiteResult{Source: src, Dest: dst, Reason: "source missing"})
					continue
				}
				return fmt.Errorf("isolate: stat %s: %w", resolvedSrc, err)
			}
			if info.IsDir() {
				results = append(results, SQLiteResult{Source: src, Dest: dst, Reason: "source is directory"})
				continue
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("isolate: sqlite source %q is not a regular file", rel)
			}

			if _, err := os.Lstat(dst); err == nil {
				results = append(results, SQLiteResult{Source: src, Dest: dst, Reason: "already exists"})
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("isolate: lstat %s: %w", dst, err)
			}

			if err := copyFileExclusive(resolvedSrc, dst, info.Mode().Perm()); err != nil {
				if errors.Is(err, os.ErrExist) {
					results = append(results, SQLiteResult{Source: src, Dest: dst, Reason: "already exists"})
					continue
				}
				return err
			}

			// Skip -shm (SQLite rebuilds it safely on open).
			// shortcut: copying live -wal without a checkpoint/backup API may miss concurrent writes or capture a torn snapshot.
			walSrc := src + "-wal"
			walDst := dst + "-wal"
			if err := copySQLiteWAL(canonicalMain, canonicalWT, rel+"-wal", walSrc, walDst); err != nil {
				_ = os.Remove(dst)
				return err
			}
			results = append(results, SQLiteResult{Source: src, Dest: dst, Copied: true})
		}
		return nil
	}

	if sameRoot {
		return results, run()
	}
	lockPath := fsutil.TempLockPath("treelane-isolate", canonicalWT)
	return results, fsutil.WithFileLock(ctx, lockPath, isolateLockTimeout, run)
}

func copySQLiteWAL(canonicalMain, canonicalWT, rel, sideSrc, sideDst string) error {
	canonicalSideSrc, err := fsutil.CanonicalPath(sideSrc)
	if err != nil {
		return fmt.Errorf("isolate: canonicalize sqlite wal source %q: %w", rel, err)
	}
	if !isWithinDir(canonicalMain, canonicalSideSrc) {
		return fmt.Errorf("isolate: sqlite wal source %q escapes main root", rel)
	}
	canonicalSideDst, err := fsutil.CanonicalPath(sideDst)
	if err != nil {
		return fmt.Errorf("isolate: canonicalize sqlite wal destination %q: %w", rel, err)
	}
	if !isWithinDir(canonicalWT, canonicalSideDst) {
		return fmt.Errorf("isolate: sqlite wal destination %q escapes worktree", rel)
	}

	resolvedSideSrc, err := filepath.EvalSymlinks(sideSrc)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("isolate: resolve %s: %w", sideSrc, err)
	}
	if !isWithinDir(canonicalMain, resolvedSideSrc) {
		return fmt.Errorf("isolate: sqlite wal source %q escapes main root", rel)
	}
	sideInfo, err := os.Stat(resolvedSideSrc)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("isolate: stat %s: %w", resolvedSideSrc, err)
	}
	if sideInfo.IsDir() {
		return nil
	}
	if !sideInfo.Mode().IsRegular() {
		return fmt.Errorf("isolate: sqlite wal source %q is not a regular file", rel)
	}

	if _, err := os.Lstat(sideDst); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("isolate: lstat %s: %w", sideDst, err)
	}

	if err := copyFileExclusive(resolvedSideSrc, sideDst, sideInfo.Mode().Perm()); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrExist) {
			return nil
		}
		return err
	}
	return nil
}

func copyFileExclusive(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("isolate: open %s: %w", src, err)
	}
	defer in.Close()

	st, err := in.Stat()
	if err != nil {
		return fmt.Errorf("isolate: stat %s: %w", src, err)
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("isolate: source %s is not a regular file", src)
	}

	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("isolate: mkdir %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".treelane-sqlite-*")
	if err != nil {
		return fmt.Errorf("isolate: create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()

	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("isolate: copy %s -> %s: %w", src, tmpName, err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("isolate: chmod %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("isolate: sync %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("isolate: close %s: %w", tmpName, err)
	}
	if err := os.Link(tmpName, dst); err != nil {
		if errors.Is(err, os.ErrExist) {
			return os.ErrExist
		}
		if errors.Is(err, errors.ErrUnsupported) {
			// Fallback when hardlinks are unsupported on the filesystem (serialized by per-worktree lock).
			if _, statErr := os.Lstat(dst); statErr == nil {
				return os.ErrExist
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return fmt.Errorf("isolate: lstat %s: %w", dst, statErr)
			}
			if renameErr := os.Rename(tmpName, dst); renameErr != nil {
				return fmt.Errorf("isolate: rename %s -> %s: %w", tmpName, dst, renameErr)
			}
			return nil
		}
		return fmt.Errorf("isolate: link %s -> %s: %w", tmpName, dst, err)
	}
	return nil
}

func isWithinDir(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
