package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/treelane/treelane/internal/doctor"
	"github.com/treelane/treelane/internal/envmerge"
	"github.com/treelane/treelane/internal/hooks"
	"github.com/treelane/treelane/internal/isolate"
	"github.com/treelane/treelane/internal/proxy"
	"github.com/treelane/treelane/internal/registry"
)

var version = "v0.1.0-dev"

type syncOptions struct {
	dir       string
	branch    string
	envFile   string
	portWidth int
	noEnv     bool
	depsMode  string
	noSQLite  bool
	createDB  bool
	regPath   string
}

type syncOutput struct {
	Lane    registry.Lane          `json:"lane"`
	Stack   envmerge.StackInfo     `json:"stack"`
	EnvFile string                 `json:"env_file"`
	Deps    []isolate.DepEntry     `json:"deps,omitempty"`
	SQLite  []isolate.SQLiteResult `json:"sqlite,omitempty"`
}

func main() {
	os.Exit(runWithStdin(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// run executes the CLI with os.Stdin and returns the process exit code.
func run(args []string, stdout, stderr io.Writer) int {
	return runWithStdin(args, os.Stdin, stdout, stderr)
}

func runWithStdin(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "sync":
		return runSync(args[1:], stdout, stderr)
	case "ls":
		return runList(args[1:], stdout, stderr)
	case "release":
		return runRelease(args[1:], stdout, stderr)
	case "proxy":
		return runProxy(args[1:], stdout, stderr)
	case "lock":
		return runLock(args[1:], stdin, stdout, stderr)
	case "doctor":
		return runDoctor(args[1:], stdout, stderr)
	case "hook":
		return runHook(args[1:], stdout, stderr)
	case "claude-hook":
		return runClaudeHook(args[1:], stdin, stdout, stderr)
	case "version":
		fmt.Fprintf(stdout, "treelane %s\n", version)
		return 0
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "treelane: unknown command %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "treelane - one lane per worktree, zero collisions")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  treelane <command> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  sync         Allocate or refresh a lane, isolate deps/SQLite, and merge env vars")
	fmt.Fprintln(w, "  ls           List active registered lanes")
	fmt.Fprintln(w, "  release      Release a worktree lane (optionally removing env block / dropping DB)")
	fmt.Fprintln(w, "  proxy        Start local HTTP reverse proxy routing *.localhost to active lanes")
	fmt.Fprintln(w, "  lock         Run a command while holding a named cross-process lock")
	fmt.Fprintln(w, "  doctor       Inspect and optionally fix stale lanes, dead/orphan PIDs, and git locks")
	fmt.Fprintln(w, "  hook         Render or install worktree lifecycle hooks (claude, cursor, worktrunk, generic)")
	fmt.Fprintln(w, "  claude-hook  Claude Code WorktreeCreate / WorktreeRemove command hook entrypoint")
	fmt.Fprintln(w, "  version      Print version information")
	fmt.Fprintln(w, "  help         Show this help message")
}

func runSync(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dir := fs.String("path", ".", "worktree directory path")
	branchFlag := fs.String("branch", "", "override branch name (auto-detected from git if omitted)")
	envFile := fs.String("env-file", ".env.local", "env file path (relative to --path unless absolute)")
	portWidth := fs.Int("port-width", registry.DefaultPortWidth, "number of ports to reserve per lane")
	noEnv := fs.Bool("no-env", false, "skip writing managed block to env file")
	depsMode := fs.String("deps", "auto", "dependency sync mode: auto|clone|symlink|copy|skip")
	noSQLite := fs.Bool("no-sqlite", false, "skip copying SQLite DB files from main repo")
	createDB := fs.Bool("create-db", false, "provision lane database from base DATABASE_URL")
	jsonOut := fs.Bool("json", false, "print JSON result to stdout")
	quiet := fs.Bool("quiet", false, "suppress stdout on success")
	regPath := fs.String("registry", "", "override registry file path")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "treelane sync: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}
	if *portWidth <= 0 {
		fmt.Fprintf(stderr, "treelane sync: --port-width must be positive (got %d)\n", *portWidth)
		return 2
	}

	out, err := syncLane(syncOptions{
		dir:       *dir,
		branch:    *branchFlag,
		envFile:   *envFile,
		portWidth: *portWidth,
		noEnv:     *noEnv,
		depsMode:  *depsMode,
		noSQLite:  *noSQLite,
		createDB:  *createDB,
		regPath:   *regPath,
	}, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "treelane sync: %v\n", err)
		return 1
	}

	if *jsonOut {
		if err := writeJSON(stdout, out); err != nil {
			fmt.Fprintf(stderr, "treelane sync: encode json: %v\n", err)
			return 1
		}
		return 0
	}
	if *quiet {
		return 0
	}

	stackLabel := out.Stack.Primary
	if len(out.Stack.Frameworks) > 0 {
		stackLabel = fmt.Sprintf("%s (%s)", out.Stack.Primary, strings.Join(out.Stack.Frameworks, ", "))
	}
	envLabel := out.EnvFile
	if envLabel == "" {
		envLabel = "(skipped)"
	}
	fmt.Fprintf(stdout, "url:     %s\n", out.Lane.URL)
	fmt.Fprintf(stdout, "ports:   %d-%d\n", out.Lane.PortStart, out.Lane.PortEnd)
	fmt.Fprintf(stdout, "db:      %s\n", out.Lane.DBName)
	fmt.Fprintf(stdout, "chrome:  %d\n", out.Lane.ChromePort)
	fmt.Fprintf(stdout, "stack:   %s\n", stackLabel)
	fmt.Fprintf(stdout, "env:     %s\n", envLabel)
	return 0
}

// syncLane runs allocation, isolation, env merging, and optional DB provisioning,
// routing all diagnostic messages to stderr only.
func syncLane(opts syncOptions, stderr io.Writer) (syncOutput, error) {
	worktreePath, err := canonicalPath(opts.dir)
	if err != nil {
		return syncOutput{}, fmt.Errorf("invalid path %q: %w", opts.dir, err)
	}
	info, err := os.Stat(worktreePath)
	if err != nil {
		return syncOutput{}, fmt.Errorf("cannot access %q: %w", worktreePath, err)
	}
	if !info.IsDir() {
		return syncOutput{}, fmt.Errorf("%q is not a directory", worktreePath)
	}

	repoRoot, repoName, detectedBranch := detectGitMeta(worktreePath)
	branch := strings.TrimSpace(opts.branch)
	if branch == "" {
		branch = detectedBranch
	}

	stackInfo := envmerge.Detect(worktreePath)
	if stackInfo.Primary == "" {
		stackInfo.Primary = "unknown"
	}

	frameworks := stackInfo.Frameworks
	sqliteFiles := stackInfo.SQLiteFiles
	hasSQLite := stackInfo.HasSQLite
	if repoRoot != worktreePath {
		// Untracked deps/SQLite files live in the main repo before isolation runs.
		mainStack := envmerge.Detect(repoRoot)
		frameworks = mergeUniqueStrings(frameworks, mainStack.Frameworks)
		sqliteFiles = mergeUniqueStrings(sqliteFiles, mainStack.SQLiteFiles)
		hasSQLite = hasSQLite || mainStack.HasSQLite
	}

	store := registry.Open(opts.regPath)
	lane, err := store.Allocate(registry.AllocateRequest{
		RepoRoot:     repoRoot,
		RepoName:     repoName,
		WorktreePath: worktreePath,
		Branch:       branch,
		Stack:        stackInfo.Primary,
		PortWidth:    opts.portWidth,
	})
	if err != nil {
		return syncOutput{}, fmt.Errorf("allocate lane: %w", err)
	}

	out := syncOutput{
		Lane:  lane,
		Stack: stackInfo,
	}

	if repoRoot != worktreePath {
		depsRes, err := isolate.SyncDeps(repoRoot, worktreePath, opts.depsMode, frameworks)
		if err != nil {
			return syncOutput{}, fmt.Errorf("sync deps: %w", err)
		}
		out.Deps = depsRes.Entries
		for _, e := range depsRes.Entries {
			if e.Skipped {
				fmt.Fprintf(stderr, "deps: %s skipped (%s)\n", e.Name, e.Reason)
			} else {
				fmt.Fprintf(stderr, "deps: %s synced via %s\n", e.Name, e.Method)
			}
		}
	}

	if repoRoot != worktreePath && !opts.noSQLite && hasSQLite {
		sqliteRes, err := isolate.IsolateSQLite(repoRoot, worktreePath, sqliteFiles)
		if err != nil {
			return syncOutput{}, fmt.Errorf("isolate sqlite: %w", err)
		}
		out.SQLite = sqliteRes
		for _, s := range sqliteRes {
			if s.Copied {
				fmt.Fprintf(stderr, "sqlite: copied %s\n", s.Dest)
			} else if s.Reason != "" {
				fmt.Fprintf(stderr, "sqlite: %s skipped (%s)\n", s.Source, s.Reason)
			}
		}
	}

	baseDBURL := findBaseDBURL(worktreePath, repoRoot, opts.envFile)

	if !opts.noEnv {
		mergedEnvPath := resolveEnvFile(worktreePath, opts.envFile)
		chromeDir := filepath.Join(store.StateDir(), "chrome", lane.Slug)
		vars := []envmerge.KV{
			{Key: "PORT", Value: strconv.Itoa(lane.PortStart)},
			{Key: "TREELANE_PORT_END", Value: strconv.Itoa(lane.PortEnd)},
			{Key: "TREELANE_URL", Value: lane.URL},
			{Key: "TREELANE_DB_NAME", Value: lane.DBName},
			{Key: "TREELANE_CHROME_PORT", Value: strconv.Itoa(lane.ChromePort)},
			{Key: "TREELANE_CHROME_USER_DATA_DIR", Value: chromeDir},
			{Key: "TREELANE_BRANCH", Value: lane.Branch},
			{Key: "TREELANE_STACK", Value: lane.Stack},
		}
		if stackInfo.HasCompose {
			vars = append(vars, envmerge.KV{Key: "COMPOSE_PROJECT_NAME", Value: lane.Slug})
		}
		if rewritten, ok := isolate.RewriteDatabaseURL(baseDBURL, lane.DBName); ok {
			vars = append(vars, envmerge.KV{Key: "TREELANE_DATABASE_URL", Value: rewritten})
		}
		if err := envmerge.MergeVars(mergedEnvPath, vars); err != nil {
			return syncOutput{}, fmt.Errorf("merge env file %q: %w", mergedEnvPath, err)
		}
		out.EnvFile = mergedEnvPath
	}

	if opts.createDB {
		if baseDBURL == "" {
			return syncOutput{}, errors.New("--create-db requires DATABASE_URL outside the treelane block")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := isolate.ProvisionDB(ctx, baseDBURL, lane.DBName); err != nil {
			return syncOutput{}, fmt.Errorf("create db: %w", err)
		}
	}

	return out, nil
}

func runList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ls", flag.ContinueOnError)
	fs.SetOutput(stderr)

	jsonOut := fs.Bool("json", false, "print JSON array to stdout")
	regPath := fs.String("registry", "", "override registry file path")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "treelane ls: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}

	store := registry.Open(*regPath)
	lanes, err := store.List()
	if err != nil {
		fmt.Fprintf(stderr, "treelane ls: %v\n", err)
		return 1
	}

	if *jsonOut {
		if lanes == nil {
			lanes = []registry.Lane{}
		}
		if err := writeJSON(stdout, lanes); err != nil {
			fmt.Fprintf(stderr, "treelane ls: encode json: %v\n", err)
			return 1
		}
		return 0
	}

	if len(lanes) == 0 {
		fmt.Fprintln(stdout, "No active lanes registered.")
		return 0
	}

	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "BRANCH\tPORTS\tURL\tDB\tSTACK\tPATH")
	for _, lane := range lanes {
		stack := lane.Stack
		if stack == "" {
			stack = "-"
		}
		fmt.Fprintf(tw, "%s\t%d-%d\t%s\t%s\t%s\t%s\n",
			lane.Branch,
			lane.PortStart,
			lane.PortEnd,
			lane.URL,
			lane.DBName,
			stack,
			lane.WorktreePath,
		)
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintf(stderr, "treelane ls: write output: %v\n", err)
		return 1
	}
	return 0
}

func runRelease(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("release", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dir := fs.String("path", ".", "worktree directory path")
	envFile := fs.String("env-file", ".env.local", "env file path (relative to --path unless absolute)")
	removeEnv := fs.Bool("remove-env", false, "remove treelane managed block from env file")
	dropDB := fs.Bool("drop-db", false, "drop the lane database using base DATABASE_URL")
	regPath := fs.String("registry", "", "override registry file path")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "treelane release: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}

	worktreePath, err := canonicalPath(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "treelane release: invalid path %q: %v\n", *dir, err)
		return 1
	}

	store := registry.Open(*regPath)
	if *dropDB {
		lane, found, err := store.Get(worktreePath)
		if err != nil {
			fmt.Fprintf(stderr, "treelane release: %v\n", err)
			return 1
		}
		if !found {
			fmt.Fprintf(stderr, "treelane release: --drop-db requested, but no lane registered for %s\n", worktreePath)
			return 1
		}
		baseDBURL := findBaseDBURL(worktreePath, lane.RepoRoot, *envFile)
		if baseDBURL == "" {
			fmt.Fprintln(stderr, "treelane release: --drop-db requires DATABASE_URL outside the treelane block")
			return 1
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := isolate.DropDB(ctx, baseDBURL, lane.DBName); err != nil {
			fmt.Fprintf(stderr, "treelane release: drop db: %v\n", err)
			return 1
		}
	}

	removed, err := store.Release(worktreePath)
	if err != nil {
		fmt.Fprintf(stderr, "treelane release: %v\n", err)
		return 1
	}

	var envPath string
	var envRemoved bool
	if *removeEnv {
		envPath = resolveEnvFile(worktreePath, *envFile)
		envRemoved, err = envmerge.RemoveBlock(envPath)
		if err != nil {
			fmt.Fprintf(stderr, "treelane release: remove env block from %q: %v\n", envPath, err)
			return 1
		}
	}

	switch {
	case removed && envRemoved:
		fmt.Fprintf(stdout, "Released lane for %s (removed managed block from %s).\n", worktreePath, envPath)
	case removed && *removeEnv:
		fmt.Fprintf(stdout, "Released lane for %s (no managed block in %s).\n", worktreePath, envPath)
	case removed:
		fmt.Fprintf(stdout, "Released lane for %s.\n", worktreePath)
	case envRemoved:
		fmt.Fprintf(stdout, "No lane registered for %s (removed managed block from %s).\n", worktreePath, envPath)
	default:
		fmt.Fprintf(stdout, "No lane registered for %s.\n", worktreePath)
	}
	return 0
}

func runProxy(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runProxyWithContext(ctx, args, stdout, stderr)
}

func runProxyWithContext(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("proxy", flag.ContinueOnError)
	fs.SetOutput(stderr)

	addr := fs.String("addr", proxy.DefaultAddr, "listen address for the local reverse proxy")
	regPath := fs.String("registry", "", "override registry file path")
	quiet := fs.Bool("quiet", false, "suppress startup output on stdout")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "treelane proxy: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}
	listenAddr := strings.TrimSpace(*addr)
	if listenAddr == "" {
		fmt.Fprintln(stderr, "treelane proxy: --addr must not be empty")
		return 2
	}

	srv := proxy.New(proxy.Options{
		Store:     registry.Open(*regPath),
		Addr:      listenAddr,
		LogWriter: stderr,
	})

	onReady := func(boundAddr string) {
		if *quiet {
			return
		}
		fmt.Fprintf(stdout, "listening: %s\n", boundAddr)
		fmt.Fprintf(stdout, "index:     http://%s\n", boundAddr)
		if routes, err := srv.Routes(); err == nil {
			fmt.Fprintf(stdout, "routes:    %d\n", len(routes))
		} else {
			fmt.Fprintf(stderr, "treelane proxy: load routes: %v\n", err)
		}
	}

	if err := srv.ListenAndServe(ctx, onReady); err != nil {
		if errors.Is(err, os.ErrPermission) || os.IsPermission(err) {
			fmt.Fprintf(stderr, "treelane proxy: %v (hint: try --addr %s or run with elevated privileges)\n", err, proxy.DefaultAddr)
		} else {
			fmt.Fprintf(stderr, "treelane proxy: %v\n", err)
		}
		return 1
	}
	return 0
}

func runDoctor(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fix := fs.Bool("fix", false, "apply safe fixes for detected issues")
	killOrphans := fs.Bool("kill-orphans", false, "with --fix, terminate orphaned recorded PIDs")
	staleAge := fs.Duration("stale-age", 5*time.Minute, "minimum age to flag .git/index.lock as stale")
	dir := fs.String("path", "", "optional repository path to check for stale git locks")
	jsonOut := fs.Bool("json", false, "print JSON report to stdout")
	regPath := fs.String("registry", "", "override registry file path")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "treelane doctor: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}
	if *staleAge <= 0 {
		fmt.Fprintf(stderr, "treelane doctor: --stale-age must be positive (got %s)\n", *staleAge)
		return 2
	}

	var repoRoot string
	if strings.TrimSpace(*dir) != "" {
		resolved, err := canonicalPath(*dir)
		if err != nil {
			fmt.Fprintf(stderr, "treelane doctor: invalid path %q: %v\n", *dir, err)
			return 1
		}
		repoRoot = resolved
	}

	report, err := doctor.Scan(doctor.Options{
		Store:        registry.Open(*regPath),
		RepoRoot:     repoRoot,
		LockStaleAge: *staleAge,
		Fix:          *fix,
		KillOrphans:  *killOrphans,
	})
	if err != nil {
		fmt.Fprintf(stderr, "treelane doctor: %v\n", err)
		return 1
	}

	if *jsonOut {
		if report.Findings == nil {
			report.Findings = []doctor.Finding{}
		}
		if err := writeJSON(stdout, report); err != nil {
			fmt.Fprintf(stderr, "treelane doctor: encode json: %v\n", err)
			return 1
		}
		return 0
	}

	if len(report.Findings) == 0 {
		fmt.Fprintln(stdout, "No issues found.")
		return 0
	}

	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SEVERITY\tKIND\tFIXED\tTARGET\tMESSAGE")
	for _, f := range report.Findings {
		fixedLabel := "no"
		if f.Fixed {
			fixedLabel = "yes"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", f.Severity, f.Kind, fixedLabel, f.Target, f.Message)
	}
	if err := tw.Flush(); err != nil {
		fmt.Fprintf(stderr, "treelane doctor: write output: %v\n", err)
		return 1
	}
	if *fix {
		fmt.Fprintf(stdout, "\nFixed %d issue(s).\n", report.Fixed)
	}
	return 0
}

func runHook(args []string, stdout, stderr io.Writer) int {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			fmt.Fprintf(stdout, "Usage: treelane hook <%s> [--install] [--path <dir>]\n", strings.Join(hooks.SupportedHosts(), "|"))
			return 0
		}
	}

	host, install, dir, err := parseHookArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "treelane hook: %v\n", err)
		fmt.Fprintf(stderr, "Usage: treelane hook <%s> [--install] [--path <dir>]\n", strings.Join(hooks.SupportedHosts(), "|"))
		return 2
	}

	if !install {
		recipe, err := hooks.Render(host)
		if err != nil {
			fmt.Fprintf(stderr, "treelane hook: %v\n", err)
			return 2
		}
		if recipe != "" && !strings.HasSuffix(recipe, "\n") {
			recipe += "\n"
		}
		fmt.Fprint(stdout, recipe)
		return 0
	}

	targetPath, err := canonicalPath(dir)
	if err != nil {
		fmt.Fprintf(stderr, "treelane hook: invalid path %q: %v\n", dir, err)
		return 1
	}
	repoRoot, _, _ := detectGitMeta(targetPath)
	res, err := hooks.Install(repoRoot, host)
	if err != nil {
		fmt.Fprintf(stderr, "treelane hook: %v\n", err)
		return 1
	}
	if res.Action == "printed" {
		content := res.Content
		if content != "" && !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		fmt.Fprint(stdout, content)
		return 0
	}
	fmt.Fprintf(stdout, "%s: %s (%s)\n", res.Host, res.Action, res.File)
	return 0
}

// parseHookArgs accepts flags both before and after <host>.
func parseHookArgs(args []string) (host string, install bool, dir string, err error) {
	dir = "."
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--install" || a == "-install":
			install = true
		case a == "--path" || a == "-path":
			if i+1 >= len(args) {
				return "", false, "", fmt.Errorf("flag %s requires a directory value", a)
			}
			i++
			dir = args[i]
		case strings.HasPrefix(a, "--path=") || strings.HasPrefix(a, "-path="):
			dir = a[strings.IndexByte(a, '=')+1:]
		case strings.HasPrefix(a, "-"):
			return "", false, "", fmt.Errorf("unknown flag %q", a)
		default:
			if host != "" {
				return "", false, "", fmt.Errorf("unexpected extra argument %q", a)
			}
			host = a
		}
	}
	if strings.TrimSpace(host) == "" {
		return "", false, "", errors.New("missing host name")
	}
	return host, install, dir, nil
}

func runClaudeHook(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "Usage: treelane claude-hook <create|remove> [--env-file .env.local] [--deps auto] [--no-sqlite] [--registry <path>]")
		return 2
	}
	if args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(stdout, "Usage: treelane claude-hook <create|remove> [--env-file .env.local] [--deps auto] [--no-sqlite] [--registry <path>]")
		return 0
	}

	sub := args[0]
	fs := flag.NewFlagSet("claude-hook "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)

	envFile := fs.String("env-file", ".env.local", "env file path (relative to worktree unless absolute)")
	depsMode := fs.String("deps", "auto", "dependency sync mode: auto|clone|symlink|copy|skip")
	noSQLite := fs.Bool("no-sqlite", false, "skip copying SQLite DB files from main repo")
	regPath := fs.String("registry", "", "override registry file path")

	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "treelane claude-hook %s: unexpected arguments: %s\n", sub, strings.Join(fs.Args(), " "))
		return 2
	}

	switch sub {
	case "create":
		wtPath, err := hooks.ClaudeCreate(stdin, stderr, func(worktreePath, branch string) error {
			_, syncErr := syncLane(syncOptions{
				dir:       worktreePath,
				branch:    branch,
				envFile:   *envFile,
				portWidth: registry.DefaultPortWidth,
				depsMode:  *depsMode,
				noSQLite:  *noSQLite,
				regPath:   *regPath,
			}, stderr)
			return syncErr
		})
		if err != nil {
			fmt.Fprintf(stderr, "treelane claude-hook create: %v\n", err)
			return 1
		}
		// Claude Code WorktreeCreate requires strictly the canonical path on stdout.
		fmt.Fprintln(stdout, wtPath)
		return 0

	case "remove":
		err := hooks.ClaudeRemove(stdin, stderr, func(worktreePath string) error {
			canon, err := canonicalPath(worktreePath)
			if err != nil {
				return err
			}
			_, err = registry.Open(*regPath).Release(canon)
			return err
		})
		if err != nil {
			fmt.Fprintf(stderr, "treelane claude-hook remove: %v\n", err)
			return 1
		}
		return 0

	default:
		fmt.Fprintf(stderr, "treelane claude-hook: unknown subcommand %q (expected create or remove)\n", sub)
		return 2
	}
}

func runLock(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	// Handle help before enforcing the '--' separator.
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-h" || a == "--help" {
			printLockUsage(stdout)
			return 0
		}
	}

	sepIdx := -1
	for i, a := range args {
		if a == "--" {
			sepIdx = i
			break
		}
	}
	if sepIdx < 0 {
		fmt.Fprintln(stderr, "treelane lock: missing '--' separator before command")
		printLockUsage(stderr)
		return 2
	}

	beforeDash := args[:sepIdx]
	cmdArgs := args[sepIdx+1:]

	resource, timeout, regPath, err := parseLockArgs(beforeDash)
	if err != nil {
		fmt.Fprintf(stderr, "treelane lock: %v\n", err)
		printLockUsage(stderr)
		return 2
	}
	if len(cmdArgs) == 0 {
		fmt.Fprintln(stderr, "treelane lock: missing command after '--'")
		printLockUsage(stderr)
		return 2
	}

	store := registry.Open(regPath)
	var childExitCode int
	var childErr error

	lockErr := store.WithNamedLock(resource, timeout, func() error {
		child := exec.Command(cmdArgs[0], cmdArgs[1:]...)
		child.Stdin = stdin
		child.Stdout = stdout
		child.Stderr = stderr
		if err := child.Run(); err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				code := exitErr.ExitCode()
				if code < 0 {
					code = 1
				}
				childExitCode = code
				return nil
			}
			childErr = err
			return nil
		}
		return nil
	})

	if lockErr != nil {
		fmt.Fprintf(stderr, "treelane lock: %v\n", lockErr)
		return 1
	}
	if childErr != nil {
		fmt.Fprintf(stderr, "treelane lock: failed to run %q: %v\n", cmdArgs[0], childErr)
		return 127
	}
	return childExitCode
}

func printLockUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: treelane lock <resource> [--timeout 30s] [--registry <path>] -- <cmd> [args...]")
}

// parseLockArgs accepts flags both before and after <resource> prior to '--'.
func parseLockArgs(args []string) (resource string, timeout time.Duration, regPath string, err error) {
	timeout = 30 * time.Second
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--timeout" || a == "-timeout":
			if i+1 >= len(args) {
				return "", 0, "", fmt.Errorf("flag %s requires a duration value", a)
			}
			i++
			d, parseErr := time.ParseDuration(args[i])
			if parseErr != nil {
				return "", 0, "", fmt.Errorf("invalid --timeout %q: %w", args[i], parseErr)
			}
			timeout = d
		case strings.HasPrefix(a, "--timeout=") || strings.HasPrefix(a, "-timeout="):
			val := a[strings.IndexByte(a, '=')+1:]
			d, parseErr := time.ParseDuration(val)
			if parseErr != nil {
				return "", 0, "", fmt.Errorf("invalid --timeout %q: %w", val, parseErr)
			}
			timeout = d
		case a == "--registry" || a == "-registry":
			if i+1 >= len(args) {
				return "", 0, "", fmt.Errorf("flag %s requires a path value", a)
			}
			i++
			regPath = args[i]
		case strings.HasPrefix(a, "--registry=") || strings.HasPrefix(a, "-registry="):
			regPath = a[strings.IndexByte(a, '=')+1:]
		case strings.HasPrefix(a, "-"):
			return "", 0, "", fmt.Errorf("unknown flag %q", a)
		default:
			if resource != "" {
				return "", 0, "", fmt.Errorf("unexpected extra argument %q", a)
			}
			resource = a
		}
	}

	if strings.TrimSpace(resource) == "" {
		return "", 0, "", errors.New("missing resource name")
	}
	if timeout <= 0 {
		return "", 0, "", fmt.Errorf("--timeout must be positive (got %s)", timeout)
	}
	return resource, timeout, regPath, nil
}

func findBaseDBURL(worktreePath, repoRoot, envFile string) string {
	url := isolate.FindBaseDatabaseURL(resolveEnvFile(worktreePath, envFile))
	if url != "" || repoRoot == "" || repoRoot == worktreePath || filepath.IsAbs(envFile) {
		return url
	}
	return isolate.FindBaseDatabaseURL(resolveEnvFile(repoRoot, envFile))
}

func mergeUniqueStrings(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, s := range a {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	for _, s := range b {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

func canonicalPath(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	return filepath.Clean(abs), nil
}

func resolveEnvFile(worktreePath, envFile string) string {
	if envFile == "" {
		envFile = ".env.local"
	}
	if filepath.IsAbs(envFile) {
		return filepath.Clean(envFile)
	}
	return filepath.Join(worktreePath, envFile)
}

func detectGitMeta(worktreePath string) (repoRoot, repoName, branch string) {
	repoRoot = worktreePath
	branch = "main"

	toplevel, errTop := gitRevParse(worktreePath, "--show-toplevel")
	if errTop == nil && toplevel != "" {
		if resolved, err := canonicalPath(toplevel); err == nil {
			repoRoot = resolved
		} else {
			repoRoot = toplevel
		}
	}

	commonDir, errCommon := gitRevParse(worktreePath, "--git-common-dir")
	if errCommon == nil && commonDir != "" {
		if !filepath.IsAbs(commonDir) {
			commonDir = filepath.Join(worktreePath, commonDir)
		}
		if resolved, err := canonicalPath(commonDir); err == nil {
			commonDir = resolved
		} else {
			commonDir = filepath.Clean(commonDir)
		}
		if filepath.Base(commonDir) == ".git" {
			repoRoot = filepath.Dir(commonDir)
		} else {
			repoRoot = commonDir
		}
	}

	repoName = filepath.Base(repoRoot)
	repoName = strings.TrimSuffix(repoName, ".git")
	if repoName == "" || repoName == "." || repoName == string(filepath.Separator) {
		repoName = registry.Slugify(filepath.Base(worktreePath))
	}

	if b, err := gitRevParse(worktreePath, "--abbrev-ref", "HEAD"); err == nil && b != "" {
		if b == "HEAD" {
			if sha, err := gitRevParse(worktreePath, "--short", "HEAD"); err == nil && sha != "" {
				branch = "detached-" + sha
			}
		} else {
			branch = b
		}
	}

	return repoRoot, repoName, branch
}

func gitRevParse(dir string, revArgs ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	cmdArgs := append([]string{"-C", dir, "rev-parse"}, revArgs...)
	cmd := exec.CommandContext(ctx, "git", cmdArgs...)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
