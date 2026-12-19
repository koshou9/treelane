<div align="center">
  <h1>treelane</h1>
  <p><strong>One lane per worktree. Zero collisions — Ports, .localhost Proxy, SQLite/DB Isolation, AI Hooks &amp; Cleanup</strong></p>
  <p><strong>English (Current)</strong> | <a href="./README.zh-CN.md">简体中文</a></p>
  <p>
    <a href="./LICENSE"><img src="https://img.shields.io/badge/License-MIT-2563eb?style=flat" alt="License: MIT" /></a>
    <img src="https://img.shields.io/badge/Go-%3E%3D%201.27-16a34a?style=flat" alt="Go &gt;= 1.27" />
    <img src="https://img.shields.io/badge/Deps-0%20(stdlib)-0f766e?style=flat" alt="Zero Dependencies (stdlib)" />
    <img src="https://img.shields.io/badge/Platform-macOS%20%7C%20Linux%20%7C%20Windows-1e293b?style=flat" alt="Platform: macOS | Linux | Windows" />
  </p>
  <p><img src="./assets/poster.png" alt="treelane hero poster" width="100%" /></p>
</div>

## Quick Demo

<p align="center"><img src="./assets/demo.gif" alt="treelane 10-second demo" width="100%" /></p>

Reproduce this flow locally with [`./scripts/demo.sh`](./scripts/demo.sh).

## Why treelane?

- **Git worktrees isolate files — not runtime state.** Parallel branches and AI coding subagents still collide on `:3000`, shared SQLite/Postgres databases, `node_modules`, Chrome debug ports, and stale `.git/index.lock` files.
- **Hook-first infrastructure, not another orchestrator UI.** Keep using Claude Code, Cursor, Worktrunk, or plain `git worktree` — `treelane` plugs in as a single zero-dependency Go binary that allocates lanes deterministically in the background.
- **Three safety invariants built in:**
  1. Never clobbers `.env.local` — updates only the managed marker block atomically, preserving secrets, comments, blank lines, line endings, and file permissions (`0600` on create).
  2. Never blind-kills processes by port — `doctor --kill-orphans` only signals explicitly recorded PIDs belonging to deleted worktrees.
  3. Cleans up subagent orphans — detects deleted worktrees, dead PIDs, leftover Chrome profile dirs, and stale `.git/index.lock` files without touching fresh locks.

### Scope & Boundaries

`treelane` is intentionally minimal plumbing — it complements tools like [Worktrunk](https://github.com/max-sixty/worktrunk) instead of competing with full-featured managers or desktop apps (such as `git-treeline`):

- **Doesn't replace your workflow:** keep using Claude Code, Cursor, Worktrunk, or plain `git worktree` — plug `treelane` in only where you need runtime isolation.
- **No bloated UI:** no desktop app, Electron shell, or mandatory dashboard; everything runs headlessly via hooks and a small CLI (with an optional read-only route index served by `treelane proxy`).
- **Single zero-dependency binary:** pure Go stdlib, no CGO, no Node/Python/Docker runtime required.
- **Cross-platform:** runs natively on macOS, Linux, and Windows (`darwin_arm64`, `darwin_amd64`, `linux_amd64`, `linux_arm64`, `windows_amd64`).
- **Never breaks existing env files:** updates only the managed marker block atomically and leaves secrets, comments, blank lines, line endings, and file mode untouched outside it.
- **Never blind-kills processes by port:** `doctor --kill-orphans` only signals explicitly recorded PIDs belonging to deleted worktrees.

## Install

### One-line install (macOS / Linux)

Downloads the latest release archive for your OS/arch, verifies `checksums.txt`, and installs to `/usr/local/bin` (falling back to `~/.local/bin` if not writable):

```sh
curl -fsSL https://raw.githubusercontent.com/koshou9/treelane/main/install.sh | sh
```

Override version or destination with `TREELANE_VERSION=v0.1.1` and `TREELANE_INSTALL_DIR=~/.local/bin`.

### Homebrew (macOS / Linux)

```sh
brew install koshou9/tap/treelane
```

### Pre-built binary (GitHub Releases)

Download the archive for `darwin_arm64`, `darwin_amd64`, `linux_amd64`, `linux_arm64`, or `windows_amd64` (plus `checksums.txt`) from [Releases](https://github.com/koshou9/treelane/releases/latest).

### Go install

```sh
go install github.com/koshou9/treelane/cmd/treelane@v0.1.1
```

### Build from source

Requires Go `>= 1.27` (matching [`go.mod`](./go.mod)).

```sh
git clone https://github.com/koshou9/treelane.git
cd treelane
make build
# binary written to bin/treelane
```

## 30-Second Quickstart

```sh
# 1. Allocate a lane inside any worktree (isolates deps & SQLite, merges .env.local)
treelane sync

# 2. See all active lanes and their assigned ports, URLs, and DB names
treelane ls

# 3. Start the local .localhost reverse proxy on http://127.0.0.1:4080
treelane proxy
```

Each lane receives a unified RFC 6761 URL pointing straight at the proxy:

```text
http://<branch>.<repo>.localhost:4080
```

- Start your dev server on `$PORT` (for example `PORT=4100`), then open `TREELANE_URL` (for example `http://feat-auth.my-app.localhost:4080`).
- Visit `http://127.0.0.1:4080/` for the live lane directory (HTML, text, or JSON via `Accept`), or `http://127.0.0.1:4080/_treelane/routes` for the JSON route table.
- Override the proxy port with `TREELANE_PROXY_PORT` (setting `TREELANE_PROXY_PORT=80` omits `:80` from generated `TREELANE_URL` values) and `treelane proxy --addr 127.0.0.1:<port>`.
- Port ranges default to `4100–5999` (width `10`), skipping both registered lanes and ports currently bound on `127.0.0.1`, coordinated with cross-process file locks.

## Commands

| Command | Description |
| --- | --- |
| `treelane sync` | Detect stack, allocate or refresh a lane, isolate `node_modules`/`.venv` and SQLite DBs for linked worktrees, and merge managed vars into `.env.local`. |
| `treelane ls` | List active lanes sorted by port range and worktree path (`--json` always outputs an array). |
| `treelane release` | Remove a worktree's lane from the registry, optionally stripping the managed env block or dropping its DB. |
| `treelane proxy` | Run the local HTTP reverse proxy (WebSocket/SSE-friendly, live reload) routing `*.localhost` to active lanes. |
| `treelane lock` | Run a command while holding a named cross-process advisory lock. |
| `treelane doctor` | Scan (and optionally `--fix`) deleted worktrees, dead/orphan recorded PIDs, Chrome dirs, and stale `.git/index.lock` files. |
| `treelane hook` | Render or `--install` worktree lifecycle hooks for `claude`, `cursor`, `worktrunk`, or `generic`. |
| `treelane claude-hook` | Claude Code `WorktreeCreate` / `WorktreeRemove` command hook entrypoint (canonical path only on `stdout`). |
| `treelane version` | Print CLI version (`treelane v0.1.1`). |

### Common examples & flags

```sh
# Sync a linked worktree with explicit branch, dep mode, or DB provisioning
treelane sync --path ../feat-auth --branch feat/auth --deps auto --create-db
treelane sync --no-env --no-sqlite --json
treelane sync --quiet

# List active lanes
treelane ls
treelane ls --json

# Release a lane, restore .env.local, and optionally drop the lane database
treelane release --path ../feat-auth --remove-env --drop-db

# Serialize shared commands (migrations, staging deploys) across worktrees
treelane lock staging-deploy --timeout 30s -- ./scripts/deploy.sh

# Run the reverse proxy on the default or custom address
treelane proxy --addr 127.0.0.1:4080

# Inspect and clean up deleted worktrees, orphan PIDs, and stale git locks
treelane doctor
treelane doctor --fix --stale-age 5m --kill-orphans
```

Flag reference:

- `--registry <path>` — override registry path (otherwise `TREELANE_REGISTRY`, `$XDG_STATE_HOME/treelane/registry.json`, or `~/.local/state/treelane/registry.json`).
- `sync`: `--path`, `--branch`, `--env-file`, `--port-width`, `--deps (auto|clone|symlink|copy|skip)`, `--no-sqlite`, `--create-db`, `--no-env`, `--json`, `--quiet`, `--registry`.
- `ls`: `--json`, `--registry`.
- `release`: `--path`, `--env-file`, `--remove-env`, `--drop-db`, `--registry`.
- `proxy`: `--addr` (default `127.0.0.1:4080`), `--quiet`, `--registry`.
- `lock`: `<resource> [--timeout 30s] [--registry <path>] -- <cmd> [args...]`.
- `doctor`: `--fix`, `--kill-orphans`, `--stale-age` (default `5m`), `--path`, `--json`, `--registry`.
- `hook`: `<claude|cursor|worktrunk|generic> [--install] [--path <dir>]`.
- `claude-hook`: `<create|remove> [--env-file .env.local] [--deps auto] [--no-sqlite] [--registry <path>]`.

## Host Hook Integrations

Print a recipe without modifying files, or pass `--install` to merge atomically while preserving existing settings:

```sh
treelane hook claude --install --path .      # merges .claude/settings.json (WorktreeCreate / WorktreeRemove)
treelane hook cursor --install --path .      # merges .cursor/worktrees.json (setup-worktree)
treelane hook worktrunk --install --path .   # merges .config/wt.toml ([hooks] pre-start; refuses conflicts)
treelane hook generic                        # prints command template for custom scripts
```

`treelane claude-hook create` routes all git and sync diagnostics to `stderr` and prints strictly the canonical symlink-free absolute worktree path on `stdout`, matching Claude Code's `WorktreeCreate` hook contract.

## Managed `.env.local` Block

`treelane sync` leaves everything outside its markers byte-exact:

```env
STRIPE_SECRET_KEY=sk_test_your_existing_secret
DATABASE_URL=postgres://user:pass@127.0.0.1:5432/app?sslmode=disable

# >>> treelane managed (auto-generated, do not edit) >>>
PORT=4100
TREELANE_PORT_END=4109
TREELANE_URL=http://feat-auth.my-app.localhost:4080
TREELANE_DB_NAME=my_app_feat_auth
TREELANE_CHROME_PORT=4109
TREELANE_CHROME_USER_DATA_DIR=/home/you/.local/state/treelane/chrome/my-app-feat-auth
TREELANE_BRANCH=feat/auth
TREELANE_STACK=node
COMPOSE_PROJECT_NAME=my-app-feat-auth
TREELANE_DATABASE_URL=postgres://user:pass@127.0.0.1:5432/my_app_feat_auth?sslmode=disable
# <<< treelane managed <<<
```

- `COMPOSE_PROJECT_NAME` is written only when a Compose file is detected.
- `TREELANE_DATABASE_URL` is written only when a `postgres://`, `postgresql://`, or `mysql://` `DATABASE_URL` is present outside the managed block (linked worktrees inherit the main repo's base `.env.local` if they lack their own).
- Database commands (`--create-db`, `--drop-db`) validate identifiers (`^[a-z0-9_]{1,63}$`), invoke `createdb`/`dropdb`/`mysql` directly without a shell, and pass credentials via `PGPASSWORD`/`MYSQL_PWD` environment variables rather than CLI flags.

## Development & Release

```sh
make build           # build bin/treelane
make test            # run unit and integration tests
make test-race       # run tests with race detector
make vet             # run go vet
make fmt             # format Go files
make cross-check     # verify builds for all 5 OS/arch targets + Windows vet
VERSION=v0.1.1 make release   # build release archives + checksums.txt in dist/
```

GitHub Actions (`.github/workflows/ci.yml` and `.github/workflows/release.yml`) run formatting, vet, race tests, and cross-platform builds on `main`/PRs, and publish archives + `checksums.txt` via `gh release create` on `v*` tags.

## License

MIT — see [LICENSE](./LICENSE).
