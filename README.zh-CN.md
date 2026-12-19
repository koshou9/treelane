<div align="center">
  <h1>treelane</h1>
  <p><strong>每个并行工作区一条独立车道，零撞车 —— 端口分配、本地域名转发、数据库隔离、AI 钩子与一键回收</strong></p>
  <p><a href="./README.md">English</a> | <strong>简体中文（当前）</strong></p>
  <p>
    <a href="./LICENSE"><img src="https://img.shields.io/badge/License-MIT-2563eb?style=flat" alt="License: MIT" /></a>
    <img src="https://img.shields.io/badge/Go-%3E%3D%201.27-16a34a?style=flat" alt="Go &gt;= 1.27" />
    <img src="https://img.shields.io/badge/Deps-0%20(stdlib)-0f766e?style=flat" alt="零外部依赖（纯标准库）" />
    <img src="https://img.shields.io/badge/Platform-macOS%20%7C%20Linux%20%7C%20Windows-1e293b?style=flat" alt="平台：macOS | Linux | Windows" />
  </p>
  <p><img src="./assets/poster.png" alt="treelane 主视觉海报" width="100%" /></p>
</div>

## 快速演示

<p align="center"><img src="./assets/demo.gif" alt="treelane 10 秒演示" width="100%" /></p>

可运行 [`./scripts/demo.sh`](./scripts/demo.sh) 在本地复现完整流程。

## 为什么需要 treelane？

- **Git worktree 只隔离了代码文件，没有隔离运行环境。** 多个并行分支或 AI 编程子代理依然会撞上 `:3000` 端口、共用 SQLite/Postgres 数据库、重复安装 `node_modules`、抢占 Chrome 调试端口，甚至留下陈旧的 `.git/index.lock`。
- **钩子优先的基础设施，而不是又一个编排界面。** 你继续用 Claude Code、Cursor、Worktrunk 或原生 `git worktree` —— `treelane` 只是一个零外部依赖的 Go 单文件工具，在后台确定性地分配并维护每条车道。
- **内置三条安全底线：**
  1. 绝不破坏 `.env.local` —— 仅以原子替换方式更新受管标记块，完整保留块外的密钥、注释、空行、换行符与文件权限（新建文件默认 `0600`）。
  2. 绝不按端口盲杀进程 —— `doctor --kill-orphans` 只会向“已删除工作区且明确记录在册”的 PID 发送优雅终止信号。
  3. 自动清理子代理遗留物 —— 识别已删除工作区、失效 PID、残留 Chrome 配置目录和过期 `.git/index.lock`，绝不误删新鲜锁文件。

### 定位与边界

`treelane` 刻意保持克制，只做后台隔离这一层基础设施——它是 [Worktrunk](https://github.com/max-sixty/worktrunk) 这类工作树管理工具的搭档，而不是另一个重型全栈管理器或桌面端（如 `git-treeline`）：

- **不取代你的工作流：** 继续用你熟悉的 Claude Code、Cursor、Worktrunk 或原生 `git worktree`，按需通过钩子接入。
- **不带臃肿界面：** 没有桌面端、Electron 或强制常驻的控制台界面，平时靠命令行和钩子静默运行（仅 `treelane proxy` 提供轻量的只读路由页）。
- **零依赖单文件：** 纯 Go 标准库构建，无 CGO，不需要预先安装 Node、Python 或 Docker 运行时。
- **跨 macOS / Linux / Windows：** 原生支持五大平台（`darwin_arm64`、`darwin_amd64`、`linux_amd64`、`linux_arm64`、`windows_amd64`）。
- **不破坏现有环境文件：** 只原子更新受管标记块内部，块外的密钥、注释、空行、换行符与权限原封不动。
- **不按端口盲杀进程：** `doctor --kill-orphans` 只会终止明确记录在册且所属工作区已删除的进程 PID。

## 安装

### 一行脚本安装（macOS / Linux）

自动下载对应平台的最新预编译包、校验 `checksums.txt`，并安装到 `/usr/local/bin`（无写权限时自动退回 `~/.local/bin`）：

```sh
curl -fsSL https://raw.githubusercontent.com/koshou9/treelane/main/install.sh | sh
```

可用环境变量 `TREELANE_VERSION=v0.1.1` 指定版本，`TREELANE_INSTALL_DIR=~/.local/bin` 指定安装目录。

### Homebrew（macOS / Linux）

```sh
brew install koshou9/tap/treelane
```

### 预编译二进制（GitHub Releases）

前往 [Releases](https://github.com/koshou9/treelane/releases/latest) 下载对应平台（`darwin_arm64`、`darwin_amd64`、`linux_amd64`、`linux_arm64`、`windows_amd64`）压缩包与 `checksums.txt`。

### Go 安装

```sh
go install github.com/koshou9/treelane/cmd/treelane@v0.1.1
```

### 从源码构建

需要 Go `>= 1.27`（与 [`go.mod`](./go.mod) 一致）。

```sh
git clone https://github.com/koshou9/treelane.git
cd treelane
make build
# 二进制输出至 bin/treelane
```

## 30 秒上手

```sh
# 1. 在任意工作区分配车道（自动隔离依赖与 SQLite，合并 .env.local）
treelane sync

# 2. 查看所有活动车道的端口范围、访问地址与数据库名
treelane ls

# 3. 启动本地 .localhost 反向代理（默认监听 127.0.0.1:4080）
treelane proxy
```

每条车道都会获得直连反向代理的 RFC 6761 统一访问地址：

```text
http://<branch>.<repo>.localhost:4080
```

- 让开发服务器监听 `$PORT`（例如 `PORT=4100`），浏览器直接打开 `TREELANE_URL`（例如 `http://feat-auth.my-app.localhost:4080`）。
- 访问 `http://127.0.0.1:4080/` 查看实时车道目录（按 `Accept` 返回 HTML、文本或 JSON），或访问 `http://127.0.0.1:4080/_treelane/routes` 获取 JSON 路由表。
- 可通过环境变量 `TREELANE_PROXY_PORT` 覆盖生成 URL 中的代理端口（设为 `80` 时省略 `:80`），并配合 `treelane proxy --addr 127.0.0.1:<port>` 使用。
- 默认端口池为 `4100–5999`（每条车道宽度 `10`），自动跳过已登记车道和 `127.0.0.1` 上已被占用的端口，并通过跨进程文件锁保证并发安全。

## 命令一览

| 命令 | 说明 |
| --- | --- |
| `treelane sync` | 识别技术栈、分配或刷新车道、为链接工作区隔离 `node_modules`/`.venv` 与 SQLite 数据库，并合并受管环境变量到 `.env.local`。 |
| `treelane ls` | 按端口范围与路径排序列出活动车道（`--json` 始终返回数组）。 |
| `treelane release` | 从注册表释放工作区车道，可选移除受管环境块或删除对应数据库。 |
| `treelane proxy` | 启动本地 HTTP 反向代理（支持 WebSocket/SSE 与自动重载），将 `*.localhost` 转发到对应车道。 |
| `treelane lock` | 在命名跨进程文件锁保护下执行命令。 |
| `treelane doctor` | 体检（并可选 `--fix`）已删除工作区、失效/孤儿 PID、残留 Chrome 目录及过期 `.git/index.lock`。 |
| `treelane hook` | 输出或 `--install` 适用于 `claude`、`cursor`、`worktrunk`、`generic` 的生命周期钩子。 |
| `treelane claude-hook` | Claude Code `WorktreeCreate` / `WorktreeRemove` 钩子入口（`stdout` 严格仅输出规范绝对路径）。 |
| `treelane version` | 输出版本号（`treelane v0.1.1`）。 |

### 常用示例与参数

```sh
# 指定分支、依赖隔离模式或自动建库
treelane sync --path ../feat-auth --branch feat/auth --deps auto --create-db
treelane sync --no-env --no-sqlite --json
treelane sync --quiet

# 查看当前活动车道
treelane ls
treelane ls --json

# 释放车道、还原 .env.local 并可选删除对应数据库
treelane release --path ../feat-auth --remove-env --drop-db

# 在多个并发工作区之间串行执行迁移或部署命令
treelane lock staging-deploy --timeout 30s -- ./scripts/deploy.sh

# 启动反向代理
treelane proxy --addr 127.0.0.1:4080

# 检查并修复遗留工作区、孤儿进程与过期 Git 锁
treelane doctor
treelane doctor --fix --stale-age 5m --kill-orphans
```

参数说明：

- `--registry <path>` — 覆盖注册表路径（默认按 `TREELANE_REGISTRY`、`XDG_STATE_HOME/treelane/registry.json`、`~/.local/state/treelane/registry.json` 优先级解析）。
- `sync`：`--path`、`--branch`、`--env-file`、`--port-width`、`--deps (auto|clone|symlink|copy|skip)`、`--no-sqlite`、`--create-db`、`--no-env`、`--json`、`--quiet`、`--registry`。
- `ls`：`--json`、`--registry`。
- `release`：`--path`、`--env-file`、`--remove-env`、`--drop-db`、`--registry`。
- `proxy`：`--addr`（默认 `127.0.0.1:4080`）、`--quiet`、`--registry`。
- `lock`：`<resource> [--timeout 30s] [--registry <path>] -- <cmd> [args...]`。
- `doctor`：`--fix`、`--kill-orphans`、`--stale-age`（默认 `5m`）、`--path`、`--json`、`--registry`。
- `hook`：`<claude|cursor|worktrunk|generic> [--install] [--path <dir>]`。
- `claude-hook`：`<create|remove> [--env-file .env.local] [--deps auto] [--no-sqlite] [--registry <path>]`。

## AI 工具钩子集成

默认仅打印配置片段；加上 `--install` 会以原子写入方式合并并保留原有配置：

```sh
treelane hook claude --install --path .      # 合并 .claude/settings.json（WorktreeCreate / WorktreeRemove）
treelane hook cursor --install --path .      # 合并 .cursor/worktrees.json（setup-worktree）
treelane hook worktrunk --install --path .   # 合并 .config/wt.toml（[hooks] pre-start；冲突时拒绝覆盖）
treelane hook generic                        # 打印通用脚本命令模板
```

`treelane claude-hook create` 会将所有 Git 与同步日志严格输出到 `stderr`，并在 `stdout` 仅输出无 `.` / `..` / 软链的规范绝对工作区路径，完全符合 Claude Code `WorktreeCreate` 钩子规范。

## 受管 `.env.local` 配置块

`treelane sync` 不会改动标记块之外的任何一个字节：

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

- `COMPOSE_PROJECT_NAME` 仅在检测到 Compose 文件时写入。
- `TREELANE_DATABASE_URL` 仅在标记块外存在 `postgres://`、`postgresql://` 或 `mysql://` 协议的 `DATABASE_URL` 时写入（若链接工作区没有自己的 `.env.local`，会自动继承主仓库中的基础配置）。
- 数据库操作（`--create-db`、`--drop-db`）会严格校验库名（`^[a-z0-9_]{1,63}$`），直接调用 `createdb`/`dropdb`/`mysql`（不经过 shell），密码仅通过 `PGPASSWORD`/`MYSQL_PWD` 环境变量传递。

## 开发与发布

```sh
make build           # 构建 bin/treelane
make test            # 运行单元测试与集成测试
make test-race       # 开启竞态检测运行测试
make vet             # 运行 go vet
make fmt             # 格式化 Go 代码
make cross-check     # 验证 5 个平台交叉编译与 Windows vet
VERSION=v0.1.1 make release   # 在 dist/ 生成全部发布归档与 checksums.txt
```

仓库内置 `.github/workflows/ci.yml` 与 `.github/workflows/release.yml`：推送至 `main` 或发起 PR 时自动执行格式检查、vet、竞态测试与跨平台构建；推送 `v*` 标签时自动生成发布包与校验和并创建 GitHub Release。

## 开源许可

MIT — 详见 [LICENSE](./LICENSE)。
