package hooks

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/koshou9/treelane/internal/fsutil"
)

const (
	claudeCreateCmd = "treelane claude-hook create"
	claudeRemoveCmd = "treelane claude-hook remove"
	syncQuietCmd    = "treelane sync --quiet"
	genericRecipe   = "treelane sync --quiet <path>\n"
)

var (
	validSlugRe           = regexp.MustCompile(`^[a-z0-9][a-z0-9-_]*$`)
	nonSlugCharRe         = regexp.MustCompile(`[^a-z0-9-_]+`)
	multiDashRe           = regexp.MustCompile(`-{2,}`)
	treelaneSyncSegmentRe = regexp.MustCompile(`^\s*treelane\s+sync(\s|$)`)
)

// InstallResult describes the outcome of rendering or installing a host hook.
type InstallResult struct {
	Host    string
	File    string
	Action  string // "created", "updated", "unchanged", "printed"
	Content string
}

// SupportedHosts returns the list of supported host hook targets.
func SupportedHosts() []string {
	return []string{"claude", "cursor", "worktrunk", "generic"}
}

func normalizeHost(host string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(host))
	switch h {
	case "claude", "cursor", "worktrunk", "generic":
		return h, nil
	default:
		return "", fmt.Errorf("unsupported hook host %q (supported: %s)", host, strings.Join(SupportedHosts(), ", "))
	}
}

// Render returns a copy-pasteable configuration recipe for the given host.
func Render(host string) (string, error) {
	h, err := normalizeHost(host)
	if err != nil {
		return "", err
	}
	switch h {
	case "claude":
		return renderClaudeRecipe(), nil
	case "cursor":
		return "{\n  \"setup-worktree\": [\n    \"treelane sync --quiet\"\n  ]\n}\n", nil
	case "worktrunk":
		return "[hooks]\npre-start = \"treelane sync --quiet\"\n", nil
	default:
		return genericRecipe, nil
	}
}

func renderClaudeRecipe() string {
	doc := map[string]any{
		"hooks": map[string]any{
			"WorktreeCreate": []any{claudeMatcherGroup(claudeCreateCmd)},
			"WorktreeRemove": []any{claudeMatcherGroup(claudeRemoveCmd)},
		},
	}
	b, _ := marshalJSONIndentNoEscape(doc)
	return string(b)
}

func claudeMatcherGroup(command string) map[string]any {
	return map[string]any{
		"hooks": []any{
			map[string]any{
				"type":    "command",
				"command": command,
			},
		},
	}
}

// Install idempotently merges the treelane hook into the host's repo config.
func Install(repoRoot, host string) (InstallResult, error) {
	h, err := normalizeHost(host)
	if err != nil {
		return InstallResult{}, err
	}
	if h == "generic" {
		return InstallResult{
			Host:    h,
			Action:  "printed",
			Content: genericRecipe,
		}, nil
	}

	if strings.TrimSpace(repoRoot) == "" {
		repoRoot = "."
	}
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return InstallResult{}, fmt.Errorf("resolve repo root: %w", err)
	}

	switch h {
	case "claude":
		return installClaude(absRoot)
	case "cursor":
		return installCursor(absRoot)
	}
	return installWorktrunk(absRoot)
}

func installClaude(repoRoot string) (InstallResult, error) {
	target := filepath.Join(repoRoot, ".claude", "settings.json")
	existing, mode, exists, err := readConfigFile(target)
	if err != nil {
		return InstallResult{}, err
	}

	root, err := decodeJSONObject(existing, exists, target)
	if err != nil {
		return InstallResult{}, err
	}

	hooksObj, err := ensureObjectField(root, "hooks", target)
	if err != nil {
		return InstallResult{}, err
	}

	changed := false
	for _, ev := range []struct {
		name string
		cmd  string
	}{
		{name: "WorktreeCreate", cmd: claudeCreateCmd},
		{name: "WorktreeRemove", cmd: claudeRemoveCmd},
	} {
		list, err := ensureSliceField(hooksObj, ev.name, target)
		if err != nil {
			return InstallResult{}, err
		}
		if !hasClaudeCommandHook(list, ev.cmd) {
			hooksObj[ev.name] = append(list, claudeMatcherGroup(ev.cmd))
			changed = true
		}
	}

	if exists && !changed {
		return InstallResult{Host: "claude", File: target, Action: "unchanged", Content: string(existing)}, nil
	}

	out, err := marshalJSONIndentNoEscape(root)
	if err != nil {
		return InstallResult{}, fmt.Errorf("encode %s: %w", target, err)
	}
	if err := fsutil.WriteFileAtomic(target, out, mode); err != nil {
		return InstallResult{}, err
	}
	return InstallResult{Host: "claude", File: target, Action: actionFor(exists), Content: string(out)}, nil
}

func hasClaudeCommandHook(entries []any, command string) bool {
	for _, entry := range entries {
		group, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		rawHooks, ok := group["hooks"]
		if !ok {
			continue
		}
		nested, ok := rawHooks.([]any)
		if !ok {
			continue
		}
		for _, item := range nested {
			h, ok := item.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := h["type"].(string)
			cmd, _ := h["command"].(string)
			if typ == "command" && cmd == command {
				return true
			}
		}
	}
	return false
}

func installCursor(repoRoot string) (InstallResult, error) {
	target := filepath.Join(repoRoot, ".cursor", "worktrees.json")
	existing, mode, exists, err := readConfigFile(target)
	if err != nil {
		return InstallResult{}, err
	}

	root, err := decodeJSONObject(existing, exists, target)
	if err != nil {
		return InstallResult{}, err
	}

	list, err := ensureSliceField(root, "setup-worktree", target)
	if err != nil {
		return InstallResult{}, err
	}
	found := false
	for _, item := range list {
		s, ok := item.(string)
		if !ok {
			return InstallResult{}, fmt.Errorf("%s: setup-worktree must contain only strings", target)
		}
		if s == syncQuietCmd {
			found = true
			break
		}
	}

	if exists && found {
		return InstallResult{Host: "cursor", File: target, Action: "unchanged", Content: string(existing)}, nil
	}
	root["setup-worktree"] = append(list, syncQuietCmd)

	out, err := marshalJSONIndentNoEscape(root)
	if err != nil {
		return InstallResult{}, fmt.Errorf("encode %s: %w", target, err)
	}
	if err := fsutil.WriteFileAtomic(target, out, mode); err != nil {
		return InstallResult{}, err
	}
	return InstallResult{Host: "cursor", File: target, Action: actionFor(exists), Content: string(out)}, nil
}

func installWorktrunk(repoRoot string) (InstallResult, error) {
	target := filepath.Join(repoRoot, ".config", "wt.toml")
	existing, mode, exists, err := readConfigFile(target)
	if err != nil {
		return InstallResult{}, err
	}

	if !exists {
		content := "[hooks]\npre-start = \"" + syncQuietCmd + "\"\n"
		if err := fsutil.WriteFileAtomic(target, []byte(content), mode); err != nil {
			return InstallResult{}, err
		}
		return InstallResult{Host: "worktrunk", File: target, Action: "created", Content: content}, nil
	}

	updated, changed, err := mergeWorktrunkTOML(string(existing), target)
	if err != nil {
		return InstallResult{}, err
	}
	if !changed {
		return InstallResult{Host: "worktrunk", File: target, Action: "unchanged", Content: string(existing)}, nil
	}
	if err := fsutil.WriteFileAtomic(target, []byte(updated), mode); err != nil {
		return InstallResult{}, err
	}
	return InstallResult{Host: "worktrunk", File: target, Action: "updated", Content: updated}, nil
}

func mergeWorktrunkTOML(content, target string) (string, bool, error) {
	eol := "\n"
	if strings.Contains(content, "\r\n") {
		eol = "\r\n"
	}

	lines := strings.Split(content, "\n")
	// Preserve whether the original content ended with a newline.
	hasTrailingNL := strings.HasSuffix(content, "\n")
	if hasTrailingNL {
		lines = lines[:len(lines)-1]
	}
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], "\r")
	}

	var section []string
	hooksHeaderIdx := -1
	hasTopLevelHooksDotted := false
	lastTopLevelHooksIdx := -1
	var multilineQuote byte
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if multilineQuote != 0 {
			multilineQuote = updateMultilineState(line, multilineQuote)
			continue
		}
		trimmed := strings.TrimSpace(stripTOMLComment(line))
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			name := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			if strings.HasPrefix(name, "[") && strings.HasSuffix(name, "]") {
				name = strings.TrimSpace(name[1 : len(name)-1])
			}
			segs := splitTOMLKey(name)
			section = segs
			if len(segs) == 1 && segs[0] == "pre-start" {
				return "", false, fmt.Errorf("%s already defines [%s]; refusing to overwrite", target, name)
			}
			if len(segs) >= 2 && segs[0] == "hooks" && segs[1] == "pre-start" {
				return "", false, fmt.Errorf("%s already defines [%s]; refusing to overwrite", target, name)
			}
			if len(segs) == 1 && segs[0] == "hooks" && hooksHeaderIdx == -1 && !(strings.HasPrefix(trimmed, "[[") && strings.HasSuffix(trimmed, "]]")) {
				hooksHeaderIdx = i
			}
			continue
		}

		eqIdx := findTOMLEquals(trimmed)
		if eqIdx >= 0 {
			keySegs := splitTOMLKey(trimmed[:eqIdx])
			val := strings.TrimSpace(trimmed[eqIdx+1:])
			fullVal := val
			endIdx := i
			rawEqIdx := findTOMLEquals(line)
			if rawEqIdx >= 0 {
				if mv, me, ok := collectTOMLMultilineValue(lines, i, line[rawEqIdx+1:]); ok {
					fullVal = mv
					endIdx = me
				}
			}
			if len(section) == 0 {
				if len(keySegs) == 1 && keySegs[0] == "hooks" {
					return "", false, fmt.Errorf("%s already defines top-level hooks (%s); refusing to overwrite", target, fullVal)
				}
				if len(keySegs) >= 1 && keySegs[0] == "pre-start" {
					return "", false, fmt.Errorf("%s already defines top-level pre-start (%s); refusing to overwrite", target, fullVal)
				}
				if len(keySegs) >= 2 && keySegs[0] == "hooks" && keySegs[1] == "pre-start" {
					if len(keySegs) == 2 && hasTreelaneSyncCommand(fullVal) {
						return content, false, nil
					}
					return "", false, fmt.Errorf("%s already defines hooks.pre-start (%s); refusing to overwrite", target, fullVal)
				}
				if len(keySegs) >= 2 && keySegs[0] == "hooks" {
					hasTopLevelHooksDotted = true
					lastTopLevelHooksIdx = endIdx
				}
			} else if len(section) == 1 && section[0] == "hooks" && len(keySegs) >= 1 && keySegs[0] == "pre-start" {
				if len(keySegs) == 1 && hasTreelaneSyncCommand(fullVal) {
					return content, false, nil
				}
				return "", false, fmt.Errorf("%s already defines pre-start (%s); refusing to overwrite", target, fullVal)
			}
			if endIdx > i {
				i = endIdx
				continue
			}
		}

		multilineQuote = updateMultilineState(line, multilineQuote)
	}

	entry := `pre-start = "` + syncQuietCmd + `"`
	if hooksHeaderIdx >= 0 {
		outLines := make([]string, 0, len(lines)+1)
		outLines = append(outLines, lines[:hooksHeaderIdx+1]...)
		outLines = append(outLines, entry)
		outLines = append(outLines, lines[hooksHeaderIdx+1:]...)
		return strings.Join(outLines, eol) + eol, true, nil
	}
	if hasTopLevelHooksDotted && lastTopLevelHooksIdx >= 0 {
		dottedEntry := `hooks.pre-start = "` + syncQuietCmd + `"`
		outLines := make([]string, 0, len(lines)+1)
		outLines = append(outLines, lines[:lastTopLevelHooksIdx+1]...)
		outLines = append(outLines, dottedEntry)
		outLines = append(outLines, lines[lastTopLevelHooksIdx+1:]...)
		return strings.Join(outLines, eol) + eol, true, nil
	}

	var b strings.Builder
	b.WriteString(content)
	if len(content) > 0 && !hasTrailingNL {
		b.WriteString(eol)
	}
	if len(strings.TrimSpace(content)) > 0 && !strings.HasSuffix(b.String(), eol+eol) {
		b.WriteString(eol)
	}
	b.WriteString("[hooks]")
	b.WriteString(eol)
	b.WriteString(entry)
	b.WriteString(eol)
	return b.String(), true, nil
}

// updateMultilineState tracks entry/exit of TOML """ and ”' multiline strings
// across a single line, ignoring comments and single-line quoted strings.
func updateMultilineState(line string, active byte) byte {
	for i := 0; i < len(line); i++ {
		c := line[i]
		if active != 0 {
			if active == '"' && c == '\\' {
				i++
				continue
			}
			if c == active && i+2 < len(line) && line[i+1] == active && line[i+2] == active {
				active = 0
				i += 2
			}
			continue
		}
		if c == '#' {
			break
		}
		if c == '"' || c == '\'' {
			if i+2 < len(line) && line[i+1] == c && line[i+2] == c {
				active = c
				i += 2
				continue
			}
			quote := c
			i++
			for i < len(line) {
				if quote == '"' && line[i] == '\\' {
					i += 2
					continue
				}
				if line[i] == quote {
					break
				}
				i++
			}
		}
	}
	return active
}

// collectTOMLMultilineValue accumulates a TOML """ or ”' multiline string literal
// starting at rawAfterEq on lines[startIdx]. It returns ok=false when the value
// does not start with a triple-quoted delimiter.
func collectTOMLMultilineValue(lines []string, startIdx int, rawAfterEq string) (string, int, bool) {
	s := strings.TrimLeft(rawAfterEq, " \t")
	if !strings.HasPrefix(s, `"""`) && !strings.HasPrefix(s, `'''`) {
		return "", startIdx, false
	}
	delim := s[0]
	findClose := func(part string) int {
		for i := 0; i < len(part); i++ {
			if delim == '"' && part[i] == '\\' {
				i++
				continue
			}
			if part[i] == delim && i+2 < len(part) && part[i+1] == delim && part[i+2] == delim {
				return i + 3
			}
		}
		return -1
	}

	if closePos := findClose(s[3:]); closePos >= 0 {
		return s[:3+closePos], startIdx, true
	}

	var b strings.Builder
	b.WriteString(s)
	for j := startIdx + 1; j < len(lines); j++ {
		b.WriteByte('\n')
		if closePos := findClose(lines[j]); closePos >= 0 {
			b.WriteString(lines[j][:closePos])
			return b.String(), j, true
		}
		b.WriteString(lines[j])
	}
	return b.String(), len(lines) - 1, true
}

func scanTOMLOutsideQuotes(line string, stop byte) int {
	var quote byte
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if quote == '"' && c == '\\' && !escaped {
				escaped = true
				continue
			}
			if c == quote && !escaped {
				quote = 0
			}
			escaped = false
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == stop {
			return i
		}
	}
	return -1
}

func findTOMLEquals(line string) int {
	return scanTOMLOutsideQuotes(line, '=')
}

func splitTOMLKey(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var segs []string
	var cur strings.Builder
	var quote byte
	escaped := false
	flush := func() {
		s := strings.TrimSpace(cur.String())
		cur.Reset()
		if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
			s = s[1 : len(s)-1]
		}
		if s != "" {
			segs = append(segs, s)
		}
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if quote != 0 {
			if quote == '"' && c == '\\' && !escaped {
				escaped = true
				cur.WriteByte(c)
				continue
			}
			if c == quote && !escaped {
				quote = 0
			}
			escaped = false
			cur.WriteByte(c)
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			cur.WriteByte(c)
			continue
		}
		if c == '.' {
			flush()
			continue
		}
		cur.WriteByte(c)
	}
	flush()
	return segs
}

func hasTreelaneSyncCommand(val string) bool {
	s := strings.TrimSpace(val)
	switch {
	case len(s) >= 6 && strings.HasPrefix(s, `"""`) && strings.HasSuffix(s, `"""`):
		s = s[3 : len(s)-3]
	case len(s) >= 6 && strings.HasPrefix(s, `'''`) && strings.HasSuffix(s, `'''`):
		s = s[3 : len(s)-3]
	case len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"':
		s = s[1 : len(s)-1]
	case len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'':
		s = s[1 : len(s)-1]
	}
	for _, seg := range splitShellCommandSegments(s) {
		if treelaneSyncSegmentRe.MatchString(seg) {
			return true
		}
	}
	return false
}

func splitShellCommandSegments(cmd string) []string {
	var segs []string
	var cur strings.Builder
	var quote byte
	escaped := false
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if quote != 0 {
			if quote == '"' && c == '\\' && !escaped {
				escaped = true
				cur.WriteByte(c)
				continue
			}
			if c == quote && !escaped {
				quote = 0
			}
			escaped = false
			cur.WriteByte(c)
			continue
		}
		if c == '\\' {
			escaped = true
			cur.WriteByte(c)
			continue
		}
		if escaped {
			escaped = false
			cur.WriteByte(c)
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			cur.WriteByte(c)
			continue
		}
		if (c == '&' || c == '|') && i+1 < len(cmd) && cmd[i+1] == c {
			segs = append(segs, cur.String())
			cur.Reset()
			i++
			continue
		}
		if c == ';' || c == '|' || c == '\n' {
			segs = append(segs, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(c)
	}
	segs = append(segs, cur.String())
	return segs
}

// stripTOMLComment removes trailing # comments outside single/double quotes.
func stripTOMLComment(line string) string {
	if idx := scanTOMLOutsideQuotes(line, '#'); idx >= 0 {
		return line[:idx]
	}
	return line
}

type claudeCreateInput struct {
	Name string `json:"name"`
	CWD  string `json:"cwd"`
}

type claudeRemoveInput struct {
	WorktreePath string `json:"worktree_path"`
}

// ClaudeCreate handles Claude Code's WorktreeCreate hook payload.
// It writes all git diagnostics exclusively to stderr and returns the canonical
// symlink-free absolute path of the worktree for stdout printing by the caller.
func ClaudeCreate(stdin io.Reader, stderr io.Writer, onCreated func(worktreePath, branch string) error) (string, error) {
	if stderr == nil {
		stderr = io.Discard
	}
	var in claudeCreateInput
	if err := decodeOptionalJSON(stdin, &in); err != nil {
		return "", fmt.Errorf("parse WorktreeCreate input: %w", err)
	}

	cwd := strings.TrimSpace(in.CWD)
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve working directory: %w", err)
		}
	}

	canonicalRoot, err := resolveMainWorktreeRoot(cwd)
	if err != nil {
		return "", err
	}

	slug, err := sanitizeWorktreeSlug(in.Name)
	if err != nil {
		return "", err
	}

	target := filepath.Join(canonicalRoot, ".claude", "worktrees", slug)
	branch := "worktree-" + slug
	var canonicalPath string
	lockPath := fsutil.TempLockPath("treelane-claude-wt", canonicalRoot)
	err = fsutil.WithFileLock(context.Background(), lockPath, 30*time.Second, func() error {
		createdWorktree := false
		createdBranch := false
		rollback := func() {
			if createdWorktree {
				_ = runGit(canonicalRoot, stderr, "worktree", "remove", "--force", target)
			}
			if createdBranch {
				_ = runGit(canonicalRoot, stderr, "branch", "-D", branch)
			}
		}

		// Refuse symlinked ancestors under canonicalRoot before touching the filesystem.
		for _, anc := range []string{
			filepath.Join(canonicalRoot, ".claude"),
			filepath.Join(canonicalRoot, ".claude", "worktrees"),
		} {
			if info, lerr := os.Lstat(anc); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("worktree path component %q is a symlink below repo root", anc)
			}
		}

		if _, statErr := os.Lstat(target); statErr == nil {
			if !isRegisteredWorktree(canonicalRoot, target) {
				return fmt.Errorf("worktree target %s already exists and is not a registered git worktree", target)
			}
			if curBranch, bErr := gitStdout(target, "rev-parse", "--abbrev-ref", "HEAD"); bErr == nil && curBranch != "" && curBranch != "HEAD" {
				branch = curBranch
			}
		} else if errors.Is(statErr, os.ErrNotExist) {
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return fmt.Errorf("create worktrees directory: %w", err)
			}
			if branchExists(canonicalRoot, branch) {
				if err := runGit(canonicalRoot, stderr, "worktree", "add", target, branch); err != nil {
					return fmt.Errorf("git worktree add %s: %w", target, err)
				}
				createdWorktree = true
			} else {
				if err := runGit(canonicalRoot, stderr, "worktree", "add", "-b", branch, target, "HEAD"); err != nil {
					return fmt.Errorf("git worktree add -b %s %s: %w", branch, target, err)
				}
				createdWorktree = true
				createdBranch = true
			}
		} else {
			return fmt.Errorf("stat worktree target %s: %w", target, statErr)
		}

		var vErr error
		canonicalPath, vErr = verifyCanonicalChild(canonicalRoot, target)
		if vErr != nil {
			rollback()
			return vErr
		}

		if onCreated != nil {
			if err := onCreated(canonicalPath, branch); err != nil {
				fmt.Fprintf(stderr, "treelane: WorktreeCreate setup failed: %v\n", err)
				rollback()
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return canonicalPath, nil
}

// ClaudeRemove handles Claude Code's WorktreeRemove hook payload.
// It refuses dangerous paths (root, home) and main repository checkouts.
func ClaudeRemove(stdin io.Reader, stderr io.Writer, onRemove func(worktreePath string) error) error {
	if stderr == nil {
		stderr = io.Discard
	}
	var in claudeRemoveInput
	if err := decodeOptionalJSON(stdin, &in); err != nil {
		return fmt.Errorf("parse WorktreeRemove input: %w", err)
	}

	raw := strings.TrimSpace(in.WorktreePath)
	if raw == "" {
		return errors.New("WorktreeRemove input missing worktree_path")
	}
	if !filepath.IsAbs(raw) {
		return fmt.Errorf("worktree_path must be absolute: %q", raw)
	}
	clean := filepath.Clean(raw)
	if isDangerousPath(clean) {
		return fmt.Errorf("refusing to remove protected path %q", clean)
	}

	dirInfo, statErr := os.Lstat(clean)
	exists := statErr == nil
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("stat worktree %s: %w", clean, statErr)
	}

	target := clean
	if exists {
		if !dirInfo.IsDir() {
			return fmt.Errorf("worktree_path is not a directory: %q", clean)
		}
		if resolved, err := fsutil.CanonicalPath(clean); err == nil {
			target = resolved
			if isDangerousPath(target) {
				return fmt.Errorf("refusing to remove protected path %q", target)
			}
		}

		// Linked git worktrees store a regular .git file pointing at gitdir;
		// main checkouts have a .git directory and must never be removed.
		gitMeta, err := os.Lstat(filepath.Join(target, ".git"))
		if err != nil {
			return fmt.Errorf("refusing to remove %q: missing .git metadata", target)
		}
		if gitMeta.IsDir() || !gitMeta.Mode().IsRegular() {
			return fmt.Errorf("refusing to remove %q: not a linked git worktree", target)
		}

		mainRepoRoot, err := resolveMainWorktreeRoot(target)
		if err != nil {
			return err
		}
		allowedRoot := filepath.Join(mainRepoRoot, ".claude", "worktrees")
		if !isStrictChild(allowedRoot, target) {
			return fmt.Errorf("refusing to remove %q: outside %q", target, allowedRoot)
		}

		if err := runGit(mainRepoRoot, stderr, "worktree", "remove", "--force", target); err != nil {
			return fmt.Errorf("git worktree remove %s: %w", target, err)
		}
	}

	if onRemove != nil {
		if err := onRemove(target); err != nil {
			return err
		}
	}
	return nil
}

func resolveMainWorktreeRoot(dir string) (string, error) {
	isBare, err := gitStdout(dir, "rev-parse", "--is-bare-repository")
	if err != nil {
		return "", fmt.Errorf("check bare repository for %s: %w", dir, err)
	}
	if isBare == "true" {
		return "", fmt.Errorf("refusing to operate on bare repository at %s", dir)
	}

	commonDir, err := gitStdout(dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("resolve git common dir from %s: %w", dir, err)
	}
	canonicalCommon, err := fsutil.CanonicalPath(commonDir)
	if err != nil {
		return "", fmt.Errorf("canonicalize git common dir %s: %w", commonDir, err)
	}

	if out, err := gitStdout(dir, "worktree", "list", "--porcelain"); err == nil {
		lines := strings.Split(out, "\n")
		for i, line := range lines {
			if !strings.HasPrefix(line, "worktree ") {
				continue
			}
			for j := i + 1; j < len(lines) && strings.TrimSpace(lines[j]) != ""; j++ {
				if strings.TrimSpace(lines[j]) == "bare" {
					return "", fmt.Errorf("refusing to operate on bare repository at %s", dir)
				}
			}
			mainWT, cErr := fsutil.CanonicalPath(strings.TrimPrefix(line, "worktree "))
			if cErr == nil && !pathsEqual(mainWT, canonicalCommon) {
				return mainWT, nil
			}
			break
		}
	}

	// For `git init --separate-git-dir`, git reports the gitdir itself as the
	// first `worktree` entry rather than the working tree. When called from the
	// main checkout (git-dir == git-common-dir), --show-toplevel is the main root.
	if gitDir, err := gitStdout(dir, "rev-parse", "--path-format=absolute", "--git-dir"); err == nil {
		if canonicalGitDir, err := fsutil.CanonicalPath(gitDir); err == nil && pathsEqual(canonicalGitDir, canonicalCommon) {
			if top, err := gitStdout(dir, "rev-parse", "--show-toplevel"); err == nil && top != "" {
				return fsutil.CanonicalPath(top)
			}
		}
	}

	if filepath.Base(canonicalCommon) == ".git" {
		return fsutil.CanonicalPath(filepath.Dir(canonicalCommon))
	}

	// When called from a linked worktree under <main>/.claude/worktrees/<slug> of
	// a --separate-git-dir repo (where git stores no back-pointer to <main>),
	// verify <main> owns canonicalCommon as its primary git dir.
	if canonicalDir, err := fsutil.CanonicalPath(dir); err == nil {
		wtParent := filepath.Dir(canonicalDir)
		if filepath.Base(wtParent) == "worktrees" && filepath.Base(filepath.Dir(wtParent)) == ".claude" {
			candidate := filepath.Dir(filepath.Dir(wtParent))
			if meta, err := os.Lstat(filepath.Join(candidate, ".git")); err == nil && meta.Mode().IsRegular() {
				if candBare, err := gitStdout(candidate, "rev-parse", "--is-bare-repository"); err == nil && candBare == "false" {
					if candDir, err := gitStdout(candidate, "rev-parse", "--path-format=absolute", "--git-dir"); err == nil {
						if candCommon, err := gitStdout(candidate, "rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil {
							cDir, err1 := fsutil.CanonicalPath(candDir)
							cCommon, err2 := fsutil.CanonicalPath(candCommon)
							if err1 == nil && err2 == nil && pathsEqual(cDir, canonicalCommon) && pathsEqual(cCommon, canonicalCommon) {
								return fsutil.CanonicalPath(candidate)
							}
						}
					}
				}
			}
		}
	}

	return "", fmt.Errorf("cannot determine main worktree root from git common dir %s", canonicalCommon)
}

func sanitizeWorktreeSlug(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		var b [4]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", fmt.Errorf("generate random worktree slug: %w", err)
		}
		return "wt-" + hex.EncodeToString(b[:]), nil
	}
	if strings.Contains(trimmed, "..") || strings.ContainsAny(trimmed, "/\\\x00") {
		return "", fmt.Errorf("invalid worktree name %q: must be a single path segment without '/' or '..'", raw)
	}
	normalized := strings.ToLower(trimmed)
	s := nonSlugCharRe.ReplaceAllString(normalized, "-")
	s = multiDashRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_")
	if len(s) > 63 {
		s = strings.TrimRight(s[:63], "-_")
	}
	if s == "" {
		s = "wt"
	}
	if s != normalized {
		if len(s) > 56 {
			s = strings.TrimRight(s[:56], "-_")
			if s == "" {
				s = "wt"
			}
		}
		sum := sha256.Sum256([]byte(trimmed))
		s = s + "-" + hex.EncodeToString(sum[:3])
	}
	if !validSlugRe.MatchString(s) {
		return "", fmt.Errorf("invalid worktree name %q: cannot produce a safe slug", raw)
	}
	return s, nil
}

func verifyCanonicalChild(canonicalRoot, target string) (string, error) {
	cleanRoot := filepath.Clean(canonicalRoot)
	cleanTarget := filepath.Clean(target)
	if !filepath.IsAbs(cleanTarget) {
		return "", fmt.Errorf("worktree path is not absolute: %q", cleanTarget)
	}
	rel, ok := relStrictChild(cleanRoot, cleanTarget)
	if !ok {
		return "", fmt.Errorf("worktree path %q escapes repo root %q", cleanTarget, cleanRoot)
	}
	cur := cleanRoot
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("worktree path %q contains invalid segment %q", cleanTarget, seg)
		}
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if err != nil {
			return "", fmt.Errorf("stat worktree path component %q: %w", cur, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("worktree path component %q is a symlink below repo root", cur)
		}
	}
	canonicalPath, err := filepath.EvalSymlinks(cleanTarget)
	if err != nil {
		return "", fmt.Errorf("canonicalize worktree path %s: %w", cleanTarget, err)
	}
	canonicalPath = filepath.Clean(canonicalPath)
	if !pathsEqual(canonicalPath, cleanTarget) {
		return "", fmt.Errorf("worktree path %q resolved unexpectedly to %q", cleanTarget, canonicalPath)
	}
	return canonicalPath, nil
}

func caseFoldPath(p string) string {
	clean := filepath.Clean(p)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(clean)
	}
	return clean
}

func pathsEqual(a, b string) bool {
	return caseFoldPath(a) == caseFoldPath(b)
}

func relStrictChild(parent, child string) (string, bool) {
	rel, err := filepath.Rel(caseFoldPath(parent), caseFoldPath(child))
	if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

func isStrictChild(parent, child string) bool {
	_, ok := relStrictChild(parent, child)
	return ok
}

func isDangerousPath(clean string) bool {
	if clean == "" || filepath.Dir(clean) == clean {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cleanHome := filepath.Clean(home)
		if pathsEqual(clean, cleanHome) {
			return true
		}
		if resolvedHome, err := fsutil.CanonicalPath(cleanHome); err == nil && pathsEqual(clean, resolvedHome) {
			return true
		}
	}
	return false
}

func isRegisteredWorktree(canonicalRoot, target string) bool {
	gitMeta, err := os.Lstat(filepath.Join(target, ".git"))
	if err != nil || !gitMeta.Mode().IsRegular() {
		return false
	}
	resolvedTarget, err := fsutil.CanonicalPath(target)
	if err != nil {
		return false
	}

	out, err := gitStdout(canonicalRoot, "worktree", "list", "--porcelain")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "worktree ") {
			continue
		}
		p := strings.TrimPrefix(line, "worktree ")
		if resolved, err := fsutil.CanonicalPath(p); err == nil && pathsEqual(resolved, resolvedTarget) {
			return true
		}
		if pathsEqual(p, resolvedTarget) {
			return true
		}
	}
	return false
}

func branchExists(repoRoot, branch string) bool {
	cmd := exec.Command("git", "-C", repoRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return cmd.Run() == nil
}

func gitStdout(dir string, args ...string) (string, error) {
	fullArgs := append([]string{"-C", dir}, args...)
	cmd := exec.Command("git", fullArgs...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

func runGit(dir string, stderr io.Writer, args ...string) error {
	fullArgs := append([]string{"-C", dir}, args...)
	cmd := exec.Command("git", fullArgs...)
	cmd.Stdout = stderr
	cmd.Stderr = stderr
	return cmd.Run()
}

func decodeOptionalJSON(r io.Reader, dst any) error {
	if r == nil {
		return nil
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	return json.Unmarshal(data, dst)
}

func readConfigFile(path string) ([]byte, os.FileMode, bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0o644, false, nil
		}
		return nil, 0, false, fmt.Errorf("stat %s: %w", path, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, false, fmt.Errorf("read %s: %w", path, err)
	}
	return data, info.Mode().Perm(), true, nil
}

func decodeJSONObject(data []byte, exists bool, path string) (map[string]any, error) {
	if !exists || len(bytes.TrimSpace(data)) == 0 {
		return map[string]any{}, nil
	}
	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if root == nil {
		return nil, fmt.Errorf("parse %s: root must be a JSON object", path)
	}
	return root, nil
}

func ensureObjectField(parent map[string]any, key, path string) (map[string]any, error) {
	raw, ok := parent[key]
	if !ok || raw == nil {
		m := map[string]any{}
		parent[key] = m
		return m, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: %q must be a JSON object", path, key)
	}
	return m, nil
}

func ensureSliceField(parent map[string]any, key, path string) ([]any, error) {
	raw, ok := parent[key]
	if !ok || raw == nil {
		return []any{}, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s: %q must be a JSON array", path, key)
	}
	return list, nil
}

func marshalJSONIndentNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func actionFor(exists bool) string {
	if exists {
		return "updated"
	}
	return "created"
}
