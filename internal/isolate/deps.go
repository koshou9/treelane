// Package isolate handles dependency sharing, SQLite copying, and database
// URL/provisioning helpers for isolated git worktree lanes.
package isolate

import (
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

// SyncDeps shares or clones dependency directories (node_modules, .venv) from
// mainRoot into worktreePath without overwriting existing destinations.
// mode must be one of "", "auto", "clone", "symlink", "copy", or "skip".
func SyncDeps(mainRoot, worktreePath, mode string, frameworks []string) (DepsResult, error) {
	res := DepsResult{Entries: []DepEntry{}}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "auto", "clone", "symlink", "copy", "skip":
	default:
		return res, fmt.Errorf("isolate: unknown deps mode %q (expected auto, clone, symlink, copy, or skip)", mode)
	}
	if mode == "skip" || canonicalPath(mainRoot) == canonicalPath(worktreePath) {
		return res, nil
	}

	realCopy := needsRealCopy(frameworks)
	for _, name := range depDirs {
		src := filepath.Join(mainRoot, name)
		st, err := os.Stat(src)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return res, fmt.Errorf("isolate: stat %s: %w", src, err)
		}
		if !st.IsDir() {
			continue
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
			return res, fmt.Errorf("isolate: lstat %s: %w", dst, err)
		}

		absSrc, err := filepath.Abs(src)
		if err != nil {
			absSrc = src
		}
		entry, err := syncOneDep(absSrc, dst, worktreePath, name, mode, realCopy)
		if err != nil {
			return res, err
		}
		res.Entries = append(res.Entries, entry)
	}
	return res, nil
}

func syncOneDep(src, dst, worktreePath, name, mode string, realCopy bool) (DepEntry, error) {
	switch mode {
	case "symlink":
		if err := os.Symlink(src, dst); err != nil {
			return DepEntry{}, fmt.Errorf("isolate: symlink %s -> %s: %w", dst, src, err)
		}
		return DepEntry{Name: name, Method: "symlink"}, nil
	case "clone":
		if err := cloneDir(src, dst, worktreePath, name); err != nil {
			return DepEntry{}, err
		}
		return DepEntry{Name: name, Method: "clone"}, nil
	case "copy":
		if runtime.GOOS == "windows" {
			// shortcut: Windows stdlib has no recursive CoW/cp helper; skip real copy cleanly.
			return DepEntry{Name: name, Skipped: true, Reason: "copy unsupported on windows"}, nil
		}
		if err := copyDir(src, dst, worktreePath, name); err != nil {
			return DepEntry{}, err
		}
		return DepEntry{Name: name, Method: "copy"}, nil
	default: // "auto"
		if err := cloneDir(src, dst, worktreePath, name); err == nil {
			return DepEntry{Name: name, Method: "clone"}, nil
		}
		if realCopy {
			if runtime.GOOS == "windows" {
				// shortcut: Windows stdlib lacks recursive cp; fall back to symlink or skip with reason.
				if err := os.Symlink(src, dst); err != nil {
					return DepEntry{Name: name, Skipped: true, Reason: fmt.Sprintf("clone and symlink unavailable on windows: %v", err)}, nil
				}
				return DepEntry{Name: name, Method: "symlink", Reason: "windows copy fallback"}, nil
			}
			if err := copyDir(src, dst, worktreePath, name); err != nil {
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

func cloneDir(src, dst, worktreePath, name string) error {
	switch runtime.GOOS {
	case "darwin":
		return runDirCopy("cp", []string{"-cR"}, src, dst, worktreePath, name)
	case "linux":
		return runDirCopy("cp", []string{"--reflink=always", "-r"}, src, dst, worktreePath, name)
	default:
		return fmt.Errorf("isolate: CoW clone unsupported on %s", runtime.GOOS)
	}
}

func copyDir(src, dst, worktreePath, name string) error {
	return runDirCopy("cp", []string{"-R"}, src, dst, worktreePath, name)
}

func runDirCopy(bin string, flags []string, src, dst, worktreePath, name string) error {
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
	if out, err := exec.Command(bin, args...).CombinedOutput(); err != nil {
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
// sibling -wal/-shm files) from mainRoot into worktreePath without overwriting
// existing destination files. Absolute or ..-escaping paths return an error.
func IsolateSQLite(mainRoot, worktreePath string, sqliteFiles []string) ([]SQLiteResult, error) {
	results := make([]SQLiteResult, 0, len(sqliteFiles))
	sameRoot := canonicalPath(mainRoot) == canonicalPath(worktreePath)

	for _, rel := range sqliteFiles {
		nativeRel := filepath.FromSlash(rel)
		if rel == "" || filepath.IsAbs(nativeRel) || !filepath.IsLocal(nativeRel) {
			return results, fmt.Errorf("isolate: unsafe sqlite path %q", rel)
		}
		cleaned := filepath.Clean(nativeRel)
		src := filepath.Join(mainRoot, cleaned)
		dst := filepath.Join(worktreePath, cleaned)

		if sameRoot {
			results = append(results, SQLiteResult{Source: src, Dest: dst, Reason: "same root"})
			continue
		}

		info, err := os.Stat(src)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				results = append(results, SQLiteResult{Source: src, Dest: dst, Reason: "source missing"})
				continue
			}
			return results, fmt.Errorf("isolate: stat %s: %w", src, err)
		}
		if info.IsDir() {
			results = append(results, SQLiteResult{Source: src, Dest: dst, Reason: "source is directory"})
			continue
		}

		if _, err := os.Lstat(dst); err == nil {
			results = append(results, SQLiteResult{Source: src, Dest: dst, Reason: "already exists"})
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return results, fmt.Errorf("isolate: lstat %s: %w", dst, err)
		}

		if err := copyFileAtomic(src, dst, info.Mode().Perm()); err != nil {
			return results, err
		}
		for _, suffix := range []string{"-wal", "-shm"} {
			sideSrc := src + suffix
			sideDst := dst + suffix
			sideInfo, err := os.Stat(sideSrc)
			if err != nil || sideInfo.IsDir() {
				continue
			}
			if _, err := os.Lstat(sideDst); err == nil {
				continue
			}
			if err := copyFileAtomic(sideSrc, sideDst, sideInfo.Mode().Perm()); err != nil {
				return results, err
			}
		}
		results = append(results, SQLiteResult{Source: src, Dest: dst, Copied: true})
	}
	return results, nil
}

func copyFileAtomic(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("isolate: open %s: %w", src, err)
	}
	defer in.Close()

	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("isolate: mkdir %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".treelane-sqlite-*")
	if err != nil {
		return fmt.Errorf("isolate: create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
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
	if err := os.Rename(tmpName, dst); err != nil {
		return fmt.Errorf("isolate: rename %s -> %s: %w", tmpName, dst, err)
	}
	cleanup = false
	return nil
}

func canonicalPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = p
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		return eval
	}
	return filepath.Clean(abs)
}
