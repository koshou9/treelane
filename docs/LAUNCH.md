# treelane v0.1.1 Launch Kit

Cold-start launch drafts, first-48-hour triage playbook, and 30/90-day validation scorecard for `https://github.com/koshou9/treelane`.

## 1. Hacker News (Show HN)

**Title:** `Show HN: Treelane – Zero-dep Go CLI to isolate ports, DBs, and hooks per Git worktree`

**Body:**

```text
Git worktrees isolate files, not runtime state. Once you run two or three
parallel branches (or AI coding agents spawning subagent worktrees), they
immediately collide on :3000, shared SQLite/Postgres databases, node_modules,
Chrome debug ports, and stale .git/index.lock files.

I built treelane (https://github.com/koshou9/treelane) to act as hook-first
plumbing underneath tools like Claude Code, Cursor, Worktrunk, or plain
`git worktree` — no orchestrator UI, no daemon required for allocation, and
zero external Go dependencies (pure stdlib).

What it does:
- `treelane sync`: reserves a non-overlapping port block (4100–5999, width 10),
  skips ports bound on 127.0.0.1, coordinates concurrent runs with flock/lockfile,
  and assigns an RFC 6761 URL (`http://<branch>.<repo>.localhost:4080`).
- Safe `.env.local` merging: updates only a marked block via atomic temp-file
  rename, preserving comments, blank lines, CRLF/LF, file mode (0600 on create),
  and secrets outside the block. Refuses to touch files with corrupted markers.
- Worktree isolation: CoW-clones `node_modules`/`.venv` (`cp -cR` on macOS,
  `cp --reflink=always -r` on Linux, copying for Vite/Vitest/pnpm workspaces),
  atomically copies SQLite DBs (`-wal`/`-shm`), sets `COMPOSE_PROJECT_NAME`, and
  rewrites `TREELANE_DATABASE_URL` without touching your base `DATABASE_URL`.
- `treelane proxy`: zero-dep local HTTP reverse proxy on `127.0.0.1:4080`
  (WebSocket/SSE-friendly, live reload, `/_treelane/routes` JSON index).
- `treelane doctor`: cleans deleted worktrees, stale `.git/index.lock` files
  (never fresh locks), and leftover Chrome profile dirs. With `--kill-orphans`,
  it only signals explicitly recorded PIDs — never blind-killing by port.
- `treelane hook <claude|cursor|worktrunk|generic> --install`: merges existing
  configs idempotently; `claude-hook create` strictly emits only the canonical
  worktree path on stdout so it satisfies Claude Code's `WorktreeCreate` contract.

Install: `brew install koshou9/tap/treelane`
or `curl -fsSL https://raw.githubusercontent.com/koshou9/treelane/main/install.sh | sh`
or `go install github.com/koshou9/treelane/cmd/treelane@v0.1.1`
or grab a pre-built binary from Releases (MIT, macOS/Linux/Windows).

I'm most curious which stack edge cases break first in real repos (monorepos,
Docker Compose overrides, WSL2, or custom worktree hooks). Happy to answer
questions about the locking, env-merge, or proxy internals.
```

## 2. Reddit Drafts

Keep each post tailored to the community's focus and avoid hype or duplicate cross-post phrasing.

### `r/golang`

**Title:** `treelane: pure-stdlib Go CLI for collision-free Git worktree ports, .localhost proxy, and DB isolation`

```text
Sharing a small open-source CLI I wrote in pure Go stdlib (zero external deps,
zero CGO, no go.sum): https://github.com/koshou9/treelane

The problem: running parallel Git worktrees causes port collisions, shared DB
mutations, and orphaned background processes.

A few stdlib implementation details that might be useful if you build similar
local dev tools:
- Cross-process registry locking with build-tagged `syscall.Flock` on Unix and
  pure-stdlib `O_CREATE|O_EXCL` fallback on Windows (no `x/sys/windows`).
- Atomic file writes (same-dir temp file + Chmod + Sync + Close + Rename) for
  both registry JSON and `.env.local` marker-block merging that keeps bytes
  outside the block untouched.
- `httputil.ReverseProxy` with stat-based live reload, loopback dialing
  (`transport.Proxy = nil` so HTTP_PROXY never hijacks 127.0.0.1), no write
  timeout for SSE/WebSockets, and 508 loop detection.
- `os/exec` DB provisioning/drop without invoking a shell, validating DB names
  against `^[a-z0-9_]{1,63}$` and passing secrets via `PGPASSWORD`/`MYSQL_PWD`.

Repo + CI/release workflows are all MIT-licensed. Feedback on the locking or
Windows code paths is especially welcome.
```

### `r/commandline`

**Title:** `I built treelane — one isolated port range, .localhost URL, and DB per Git worktree (single Go binary)`

```text
If you juggle multiple Git worktrees, you probably end up manually editing
`PORT=` and `DATABASE_URL=` in `.env.local` or playing whack-a-mole with
`EADDRINUSE`.

treelane (https://github.com/koshou9/treelane) handles the plumbing in one
binary without taking over your workflow:
- `treelane sync` allocates a non-overlapping port block + `.localhost:4080` URL
  and merges only a managed marker block into `.env.local` (your secrets stay
  byte-exact).
- `treelane ls` shows all active lanes in an aligned table (or `--json`).
- `treelane proxy` serves all `http://<branch>.<repo>.localhost:4080` routes
  plus a live directory at `http://127.0.0.1:4080/`.
- `treelane lock deploy --timeout 30s -- ./deploy.sh` serializes shared tasks
  across worktrees.
- `treelane doctor --fix` removes stale lanes, leftover Chrome dirs, and old
  `.git/index.lock` files (never kills processes by port).

Pre-built binaries for macOS/Linux/Windows, MIT licensed. Would love to hear
what flags or output formats would fit your shell setup best.
```

### `r/ClaudeAI`

**Title:** `Hook to stop Claude Code worktrees from colliding on ports, SQLite DBs, and stale locks (treelane)`

```text
When running parallel Claude Code worktrees (especially subagents), they keep
stepping on the same dev-server port, SQLite DB, and `.git/index.lock`.

I built a small zero-dependency hook tool (`treelane`) that plugs directly into
Claude Code's `WorktreeCreate` / `WorktreeRemove` hooks without replacing your
setup:

  treelane hook claude --install --path .
  treelane proxy

What happens automatically on every new worktree:
- `claude-hook create` creates the canonical worktree (stdout prints strictly
  the path; all logs go to stderr per Claude Code's hook contract).
- Allocates a collision-free port range (`4100–5999`), `.localhost:4080` URL,
  DB name, and Chrome debug profile dir.
- CoW-clones `node_modules`/`.venv` and copies untracked SQLite DBs (`-wal`/`-shm`)
  so parallel edits don't mutate main's database.
- Since subagents don't always trigger `WorktreeRemove`, `treelane doctor --fix`
  cleans up deleted worktrees, stale `.git/index.lock` files, and orphaned
  recorded PIDs.

Repo: https://github.com/koshou9/treelane (MIT). If you've hit any edge cases
with `WorktreeCreate` path canonicalization or subagent cleanup, please open an
issue — that's the main thing I'm hardening next.
```

### `r/cursor`

**Title:** `Auto-isolate ports, node_modules, and SQLite DBs in Cursor parallel worktrees via .cursor/worktrees.json`

```text
Cursor's parallel worktrees are great until two agents both boot on `:3000` or
write to the same local SQLite DB.

I made a lightweight CLI called treelane (https://github.com/koshou9/treelane)
that drops straight into `.cursor/worktrees.json`:

  treelane hook cursor --install --path .

It idempotently adds `treelane sync --quiet` to `setup-worktree` without
clobbering your existing commands. Each worktree gets:
- Its own non-overlapping port block (`PORT`, `TREELANE_PORT_END`) and
  `http://<branch>.<repo>.localhost:4080` URL (served by `treelane proxy`).
- CoW-cloned `node_modules`/`.venv` (real copy fallback for Vite/Vitest/pnpm
  workspaces) and an isolated copy of local SQLite DBs.
- `COMPOSE_PROJECT_NAME` and `TREELANE_DATABASE_URL` rewritten inside a marked
  `.env.local` block — your existing secrets and comments stay untouched.

MIT licensed, single binary (macOS/Linux/Windows). Feedback from anyone running
3+ parallel Cursor worktrees on Vite, Next.js, or Compose repos is very welcome.
```

## 3. First 48-Hour Triage Playbook

- **Response cadence**: acknowledge every issue/comment within 4 hours during waking hours; reproduce bugs inside a clean temp repo before proposing a fix.
- **Label taxonomy**: `bug`, `platform:windows`, `platform:linux`, `hook:claude`, `hook:cursor`, `hook:worktrunk`, `isolation`, `proxy`, `docs`, `good-first-issue`, `out-of-scope`.
- **Priority filter**:
  - **P0 (fix same day, cut a patch release)**: data loss (`.env.local` corruption, overwriting existing DB/deps), unsafe deletion/kill, broken `claude-hook create` stdout contract, or Windows/Linux install failures.
  - **P1 (fix within 72h)**: stack detection gaps, Compose/monorepo edge cases, reverse-proxy header/WebSocket quirks, `TREELANE_PROXY_PORT` mismatch edge cases.
  - **P2 (defer / discuss)**: feature requests expanding scope into UI/TUI dashboards, agent orchestration, or external dependencies.
- **Non-negotiable guardrails during triage**: keep `go.mod` dependency-free, never add blind port-based process killing, and require regression tests for every bug fix.
- **Release hygiene**: run `gofmt -l .`, `go vet ./...`, `go test -race -count=1 ./...`, and `make cross-check` before tagging `v0.1.x`.

## 4. 30-Day & 90-Day Validation Scorecard

| Milestone | Success signal | Stop-loss / pivot trigger |
| --- | --- | --- |
| **Day 30** | **20+ external real-world issues or PRs** (excluding bot/spam traffic), plus verified users across at least 2 hosts (e.g., Claude Code + Cursor or Worktrunk). | < 5 external issues/PRs and minimal repeat engagement after HN + Reddit launch -> stop adding features; freeze as a minimal maintenance utility or interview 5 target users on why existing scripts suffice. |
| **Day 90** | **Organic third-party hook references** (blog posts, dotfiles, docs, or community templates referencing `treelane sync` / `treelane hook`), steady patch PRs, and repeat real-world usage across monorepos / DB setups. | Zero organic third-party references or repeated rejection in favor of native host features (Claude Code/Cursor absorbing port+DB isolation directly) -> keep repo archived/minimal-maintenance rather than chasing feature bloat. |
