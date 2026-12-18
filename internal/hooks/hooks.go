package hooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	claudeCreateCmd = "treelane claude-hook create"
	claudeRemoveCmd = "treelane claude-hook remove"
	syncQuietCmd    = "treelane sync --quiet"
	genericRecipe   = "treelane sync --quiet <path>\n"
)

var (
	validSlugRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-_]*$`)
	nonSlugCharRe = regexp.MustCompile(`[^a-z0-9-_]+`)
	multiDashRe   = regexp.MustCompile(`-{2,}`)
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
	b, _ := json.MarshalIndent(doc, "", "  ")
	return string(b) + "\n"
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
	case "worktrunk":
		return installWorktrunk(absRoot)
	default:
		return InstallResult{}, fmt.Errorf("unsupported hook host %q", host)
	}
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

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return InstallResult{}, fmt.Errorf("encode %s: %w", target, err)
	}
	out = append(out, '\n')
	if err := writeAtomic(target, out, mode); err != nil {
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
	if !found {
		root["setup-worktree"] = append(list, syncQuietCmd)
	}

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return InstallResult{}, fmt.Errorf("encode %s: %w", target, err)
	}
	out = append(out, '\n')
	if err := writeAtomic(target, out, mode); err != nil {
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
		if err := writeAtomic(target, []byte(content), mode); err != nil {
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
	if err := writeAtomic(target, []byte(updated), mode); err != nil {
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

	section := ""
	hooksHeaderIdx := -1
	for i, rawLine := range lines {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(stripTOMLComment(line))
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			name := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			// Distinguish [[array]] from [table].
			if strings.HasPrefix(name, "[") && strings.HasSuffix(name, "]") {
				section = "[[" + strings.TrimSpace(name[1:len(name)-1]) + "]]"
			} else {
				section = name
			}
			if section == "hooks" && hooksHeaderIdx == -1 {
				hooksHeaderIdx = i
			}
			continue
		}

		eqIdx := strings.IndexByte(trimmed, '=')
		if eqIdx < 0 {
			continue
		}
		key := strings.TrimSpace(trimmed[:eqIdx])
		val := strings.TrimSpace(trimmed[eqIdx+1:])
		if (section == "hooks" && key == "pre-start") || (section == "" && key == "hooks.pre-start") {
			if strings.Contains(val, "treelane sync") {
				return content, false, nil
			}
			return "", false, fmt.Errorf("%s already defines pre-start (%s); refusing to overwrite", target, val)
		}
	}

	entry := `pre-start = "` + syncQuietCmd + `"`
	var suffix string
	if eol == "\r\n" {
		suffix = "\r"
	}
	if hooksHeaderIdx >= 0 {
		outLines := make([]string, 0, len(lines)+1)
		outLines = append(outLines, lines[:hooksHeaderIdx+1]...)
		outLines = append(outLines, entry+suffix)
		outLines = append(outLines, lines[hooksHeaderIdx+1:]...)
		return strings.Join(outLines, "\n") + "\n", true, nil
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

// stripTOMLComment removes trailing # comments outside single/double quotes.
func stripTOMLComment(line string) string {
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
		if c == '#' {
			return line[:i]
		}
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

	repoRoot, err := gitStdout(cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("resolve git repo root from %s: %w", cwd, err)
	}
	canonicalRoot, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return "", fmt.Errorf("canonicalize repo root %s: %w", repoRoot, err)
	}
	canonicalRoot = filepath.Clean(canonicalRoot)

	slug, err := sanitizeWorktreeSlug(in.Name)
	if err != nil {
		return "", err
	}

	target := filepath.Join(canonicalRoot, ".claude", "worktrees", slug)
	branch := "worktree-" + slug

	if _, statErr := os.Lstat(target); statErr == nil {
		if !isRegisteredWorktree(canonicalRoot, target) {
			return "", fmt.Errorf("worktree target %s already exists and is not a registered git worktree", target)
		}
		if curBranch, bErr := gitStdout(target, "rev-parse", "--abbrev-ref", "HEAD"); bErr == nil && curBranch != "" && curBranch != "HEAD" {
			branch = curBranch
		}
	} else if errors.Is(statErr, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return "", fmt.Errorf("create worktrees directory: %w", err)
		}
		if branchExists(canonicalRoot, branch) {
			if err := runGit(canonicalRoot, stderr, "worktree", "add", target, branch); err != nil {
				return "", fmt.Errorf("git worktree add %s: %w", target, err)
			}
		} else {
			if err := runGit(canonicalRoot, stderr, "worktree", "add", "-b", branch, target, "HEAD"); err != nil {
				return "", fmt.Errorf("git worktree add -b %s %s: %w", branch, target, err)
			}
		}
	} else {
		return "", fmt.Errorf("stat worktree target %s: %w", target, statErr)
	}

	canonicalPath, err := verifyCanonicalChild(canonicalRoot, target)
	if err != nil {
		return "", err
	}

	if onCreated != nil {
		if err := onCreated(canonicalPath, branch); err != nil {
			fmt.Fprintf(stderr, "treelane: WorktreeCreate setup failed: %v\n", err)
			return "", err
		}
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
		resolved, err := filepath.EvalSymlinks(clean)
		if err == nil {
			target = filepath.Clean(resolved)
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
	}

	if onRemove != nil {
		if err := onRemove(target); err != nil {
			return err
		}
	}

	if !exists {
		return nil
	}

	commonDir, err := gitStdout(target, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return fmt.Errorf("resolve git common dir for %s: %w", target, err)
	}
	if err := runGit(commonDir, stderr, "worktree", "remove", "--force", target); err != nil {
		return fmt.Errorf("git worktree remove %s: %w", target, err)
	}
	return nil
}

func sanitizeWorktreeSlug(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fmt.Sprintf("wt-%d", time.Now().UnixNano()), nil
	}
	if strings.Contains(s, "..") || strings.ContainsAny(s, "/\\\x00") {
		return "", fmt.Errorf("invalid worktree name %q: must be a single path segment without '/' or '..'", raw)
	}
	s = strings.ToLower(s)
	s = nonSlugCharRe.ReplaceAllString(s, "-")
	s = multiDashRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_")
	if len(s) > 63 {
		s = strings.TrimRight(s[:63], "-_")
	}
	if s == "" || !validSlugRe.MatchString(s) {
		return "", fmt.Errorf("invalid worktree name %q: cannot produce a safe slug", raw)
	}
	return s, nil
}

func verifyCanonicalChild(canonicalRoot, target string) (string, error) {
	canonicalPath, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", fmt.Errorf("canonicalize worktree path %s: %w", target, err)
	}
	canonicalPath = filepath.Clean(canonicalPath)
	if !filepath.IsAbs(canonicalPath) {
		return "", fmt.Errorf("worktree path is not absolute: %q", canonicalPath)
	}
	rel, err := filepath.Rel(canonicalRoot, canonicalPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("worktree path %q escapes repo root %q", canonicalPath, canonicalRoot)
	}
	cur := canonicalRoot
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("worktree path %q contains invalid segment %q", canonicalPath, seg)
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
	return canonicalPath, nil
}

func isDangerousPath(clean string) bool {
	if clean == "" || filepath.Dir(clean) == clean {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cleanHome := filepath.Clean(home)
		if clean == cleanHome {
			return true
		}
		if resolvedHome, err := filepath.EvalSymlinks(cleanHome); err == nil && clean == filepath.Clean(resolvedHome) {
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
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return false
	}
	resolvedTarget = filepath.Clean(resolvedTarget)

	out, err := gitStdout(canonicalRoot, "worktree", "list", "--porcelain")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "worktree ") {
			continue
		}
		p := strings.TrimPrefix(line, "worktree ")
		if resolved, err := filepath.EvalSymlinks(p); err == nil && filepath.Clean(resolved) == resolvedTarget {
			return true
		}
		if filepath.Clean(p) == resolvedTarget {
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

func actionFor(exists bool) string {
	if exists {
		return "updated"
	}
	return "created"
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".treelane-hook-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Chmod(mode); err != nil {
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename temp file to %s: %w", path, err)
	}
	keep = true
	return nil
}
