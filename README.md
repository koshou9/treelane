# treelane

One lane per worktree. Zero collisions.

`treelane` is a zero-dependency Go CLI that assigns each Git worktree its own isolated port range, `.localhost` URL, database name, and Chrome debug port—then safely merges those variables into `.env.local` without disturbing your secrets.

- **Pure Go standard library** — no external dependencies, no CGO.
- **Collision-free allocation** — reserves non-overlapping port ranges (`4100–5999`, default width `10`), skips ports currently bound on `127.0.0.1`, and coordinates concurrent runs with cross-process file locking.
- **RFC 6761 `.localhost` hostnames & local reverse proxy** — generates `http://<branch>.<repo>.localhost` (never `.local`) and serves a built-in HTTP/SSE/WebSocket reverse proxy with live registry reload.
- **Non-destructive `.env` merging** — updates only the managed marker block, preserving comments, blank lines, line endings, file permissions (`0600` for new files), and secrets outside the block via atomic temp-file replacement.
- **Worktree isolation & diagnostics** — clones/copies/symlinks `node_modules` and `.venv`, atomically copies SQLite DBs (`-wal`/`-shm`), rewrites `TREELANE_DATABASE_URL`, runs `doctor` cleanup, and installs lifecycle hooks for Claude Code, Cursor, and Worktrunk.

## Install from source

Requires Go (matching `go.mod`).

```sh
git clone https://github.com/treelane/treelane.git
cd treelane
make build
# binary written to bin/treelane
```

Or install directly into your Go bin directory:

```sh
go install ./cmd/treelane
```

## Commands

| Command | Description |
| --- | --- |
| `treelane sync` | Detect stack, allocate or refresh the lane, isolate deps/SQLite for linked worktrees, and merge managed vars into `.env.local`. |
| `treelane ls` | List active lanes sorted by port range and worktree path. |
| `treelane release` | Remove a worktree's lane from the registry (optionally stripping its managed env block or dropping its DB). |
| `treelane proxy` | Run the local HTTP reverse proxy routing `http://<branch>.<repo>.localhost` to each active lane's assigned port. |
| `treelane lock` | Run a command under a named cross-process advisory lock. |
| `treelane doctor` | Scan (and optionally `--fix`) stale lanes, dead/orphan recorded PIDs, and stale `.git/index.lock` files. |
| `treelane hook` | Render or `--install` worktree lifecycle hooks for `claude`, `cursor`, `worktrunk`, or `generic`. |
| `treelane claude-hook` | Claude Code `WorktreeCreate` / `WorktreeRemove` command hook entrypoint. |
| `treelane version` | Print the CLI version (`treelane v0.1.0-dev`). |

### Usage examples

```sh
# Allocate a lane, isolate deps/SQLite, and update .env.local in the current worktree
treelane sync

# Customize path, branch, dependency mode, DB provisioning, or output format
treelane sync --path ../feat-auth --branch feat/auth --deps auto --create-db
treelane sync --no-env --no-sqlite --json
treelane sync --quiet

# List registered lanes (human table or JSON array)
treelane ls
treelane ls --json

# Release a lane, remove the managed env block, and optionally drop its DB
treelane release --path ../feat-auth --remove-env --drop-db

# Start the local .localhost reverse proxy (default 127.0.0.1:4080)
treelane proxy
treelane proxy --addr 127.0.0.1:4080 --quiet

# Visit a synced lane in your browser (http://feat-auth.my-app.localhost:4080) or test with curl
curl -H "Host: feat-auth.my-app.localhost" http://127.0.0.1:4080/
curl http://127.0.0.1:4080/_treelane/routes

# Serialize a shared operation across concurrent worktrees
treelane lock staging-deploy --timeout 30s -- ./scripts/deploy.sh

# Scan and fix stale lanes, dead/orphan PIDs, and stale .git/index.lock files
treelane doctor
treelane doctor --fix --stale-age 5m --kill-orphans

# Print or install lifecycle hooks
treelane hook claude --install --path .
treelane hook cursor --install --path .
treelane hook worktrunk --install --path .
treelane hook generic
```

Common flags:

- `--registry <path>` — override registry file location (otherwise `TREELANE_REGISTRY`, `$XDG_STATE_HOME/treelane/registry.json`, or `~/.local/state/treelane/registry.json`).
- `sync`: `--path`, `--branch`, `--env-file`, `--port-width`, `--deps (auto|clone|symlink|copy|skip)`, `--no-sqlite`, `--create-db`, `--no-env`, `--json`, `--quiet`, `--registry`.
- `ls`: `--json`, `--registry`.
- `release`: `--path`, `--env-file`, `--remove-env`, `--drop-db`, `--registry`.
- `proxy`: `--addr` (default `127.0.0.1:4080`), `--registry`, `--quiet`.
- `lock`: `<resource> [--timeout 30s] [--registry <path>] -- <cmd> [args...]`.
- `doctor`: `--fix`, `--kill-orphans`, `--stale-age`, `--path`, `--json`, `--registry`.
- `hook`: `<claude|cursor|worktrunk|generic> [--install] [--path <dir>]`.
- `claude-hook`: `<create|remove> [--env-file .env.local] [--deps auto] [--no-sqlite] [--registry <path>]`.

### Managed environment variables

`treelane sync` writes these keys inside the `# >>> treelane managed ... >>>` / `# <<< treelane managed <<<` block:

- `PORT`
- `TREELANE_PORT_END`
- `TREELANE_URL`
- `TREELANE_DB_NAME`
- `TREELANE_CHROME_PORT`
- `TREELANE_CHROME_USER_DATA_DIR`
- `TREELANE_BRANCH`
- `TREELANE_STACK`
- `COMPOSE_PROJECT_NAME` (only when a Compose file is detected)
- `TREELANE_DATABASE_URL` (only when a `postgres://`, `postgresql://`, or `mysql://` `DATABASE_URL` is found outside the managed block)

## Development

```sh
make build
make test
make test-race
make vet
make fmt
```

## Cross-platform release

Verify cross-compilation across all targets (`darwin/arm64`, `darwin/amd64`, `linux/amd64`, `linux/arm64`, `windows/amd64`) and Windows `go vet`:

```sh
make cross-check
```

Build compressed release archives and `dist/checksums.txt`:

```sh
VERSION=v0.1.0 make release
```

## License

MIT — see [LICENSE](LICENSE).
