<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/logo-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="assets/logo-light.svg">
  <img alt="codegraph-go logo" src="assets/logo-dark.svg" width="64" height="64">
</picture>

# codegraph-go

**基于 Go、Tree-sitter 与纯 Go SQLite 的本地代码语法与调用图谱 MCP Server，支持 24 种语言与 19 个 Web 框架路由解析、多会话共享守护进程与角色级写权限隔离。**

[![Release v0.9.18](https://img.shields.io/badge/Release-v0.9.18-6366f1?style=flat-square&labelColor=18181b)](https://github.com/dorokuma/codegraph-go/releases/tag/v0.9.18)
[![Go 1.25+](https://img.shields.io/badge/Go-1.25%2B-00ADD8?style=flat-square&labelColor=18181b&logo=go)](https://go.dev)
[![24 种语言](https://img.shields.io/badge/Languages-24-818cf8?style=flat-square&labelColor=18181b)](#支持的语言与框架)
[![19 个框架](https://img.shields.io/badge/Frameworks-19-34d399?style=flat-square&labelColor=18181b)](#支持的语言与框架)
[![MCP 单工具契约](https://img.shields.io/badge/MCP-Single%20Tool-f59e0b?style=flat-square&labelColor=18181b)](#单一-mcp-工具契约)
[![License: MIT](https://img.shields.io/badge/License-MIT-22c55e?style=flat-square&labelColor=18181b)](LICENSE)

[架构与核心机制](#架构与核心机制) · [安装与编译](#安装与编译) · [客户端接入](#mcp-客户端接入与配置) · [工具契约](#单一-mcp-工具契约) · [支持的语言与框架](#支持的语言与框架) · [开发与验证](#开发与验证)

[English](README.md) · **简体中文**

</div>

## 架构与核心机制

`codegraph-go`（当前版本 `v0.9.18`）在工作区本地维护 `<workdir>/.codegraph/codegraph.db` 持久化符号、导入、路由与调用图谱数据库，并通过单一 MCP 工具 `codegraph(action=...)` 对外提供代码检索、调用链追踪、变更影响面分析与跨会话事实存储能力。

```mermaid
flowchart LR
    Client["MCP 客户端 (stdio JSON-RPC)"] --> Proxy["codegraph-go 代理进程 (NDJSON 握手)"]
    Proxy --> Daemon["工作区共享守护进程 (最高 64 并发会话)"]
    Watcher["fsnotify 监听器 (2s 防抖 + SHA-256 校验)"] --> Indexer["Tree-sitter AST + SFC / 正则提取流水线"]
    Indexer --> Resolver["流式跨文件引用解析与路由合成器"]
    Daemon --> Auth["连接级写鉴权守卫 (SO_PEERCRED + DISPATCH_ROLE)"]
    Auth --> DB[".codegraph/codegraph.db (modernc.org/sqlite WAL + FTS5)"]
    Resolver --> DB
```

### 核心工程特性

- **单一 CGO 边界与纯 Go SQLite 存储**：全仓仅 [`github.com/smacker/go-tree-sitter`](https://github.com/smacker/go-tree-sitter) 一处依赖 CGO（编译时需开启 `CGO_ENABLED=1`）；底层数据库采用纯 Go 实现的 [`modernc.org/sqlite`](https://pkg.go.dev/modernc.org/sqlite)，启用 WAL 并发读写与 FTS5 全文检索（`nodes_fts`），并在 Linux 下通过 `/proc/self/fd` 绑定目录 inode，防止运行期目录换手越界。
- **单一 MCP 工具契约**：仅注册 `codegraph` 一个 MCP 工具，通过 `action` 参数路由全部 12 项子能力，并在守护进程内跨连接复用单例 JSON Schema 缓存，降低工具列表对上下文窗口的占用；入站中间件自动解包最多 3 层字符串化的 `params.arguments`，兼容不同 LLM 宿主调用格式。
- **按工作区共享的后台守护进程**：默认模式下，客户端启动轻量化 stdio 代理，通过 Unix Domain Socket（Windows 下为本地回环 TCP）自动拉起或复用同一工作区的后台守护进程，单库最高承载 64 个并发 MCP 会话，消除多代理并行时的 SQLite 写锁冲突；亦可设置 `CODEGRAPH_NO_DAEMON=1` 切换为进程内直连模式。
- **防抖增量索引与流式引用解析**：基于 `fsnotify` 监听源码变更，按 2 秒窗口合并事件并在单次读取中校验文件 SHA-256 摘要，内容未变时直接跳过重解析。跨文件调用、Web 路由与 FFI 桥接采用 keyset 分页流式解析；连续 20 轮无法解析的外部或标准库符号自动标记为 `abandoned` 退出重试池。守护进程默认空闲 300 秒自动退出（`CODEGRAPH_DAEMON_IDLE_TIMEOUT_MS`），后台索引进行期间自动推迟空闲停机。
- **Fail-Closed 只读角色写保护（`DISPATCH_ROLE` / `DISPATCH_READONLY`）**：全部 11 项读取与图分析操作对所有会话开放，`store_fact` 写入操作则在共享守护进程与 `CODEGRAPH_NO_DAEMON=1` 直连模式下统一执行 fail-closed 鉴权。Linux 环境下，守护进程通过内核 `SO_PEERCRED` 获取客户端真实 PID，向上回溯最多 32 跳 `/proc/<pid>` 祖先进程链（存在 `herdr-core` `hc` 套接字时同步核验终端父子拓扑）：凡检测到 `DISPATCH_READONLY` 为真、存在 `PI_ROLE`、`DISPATCH_ROLE` 为非 `worker` 角色（如 `scout`、`planner`、`researcher`、`verifier`、`reviewer`、`oracle`），或子代理（`PI_SUBAGENT=1`）缺少可信 `worker` 身份证明，一律拒绝写入；macOS 与 Windows 环境同样基于进程自身的 `DISPATCH_READONLY`、`DISPATCH_ROLE`、`PI_ROLE` 与 `PI_SUBAGENT` 环境变量执行只读拦截。

## 安装与编译

### 下载预编译二进制（GitHub Releases）

可从 [GitHub Releases](https://github.com/dorokuma/codegraph-go/releases/tag/v0.9.18) 下载对应版本的预编译二进制并校验 SHA-256 摘要：

```bash
curl -fsSLO https://github.com/dorokuma/codegraph-go/releases/download/v0.9.18/codegraph-go-v0.9.18-linux-amd64
curl -fsSLO https://github.com/dorokuma/codegraph-go/releases/download/v0.9.18/codegraph-go-v0.9.18-linux-amd64.sha256
sha256sum -c codegraph-go-v0.9.18-linux-amd64.sha256

mkdir -p ~/.local/bin
install -m 0755 codegraph-go-v0.9.18-linux-amd64 ~/.local/bin/codegraph-go
```

建议在 `PATH` 中安装 [`ripgrep`](https://github.com/BurntSushi/ripgrep)（`rg`），供 `action="search"` 执行高速文本与正则检索（未安装 `rg` 时自动回退至内置 Go 扫描器）。

### 从源码编译（Linux / macOS / Windows）

源码编译需安装 **Go 1.25+** 以及 **C/C++ 工具链**（Linux 下安装 `gcc` 或 `clang`，macOS 下安装 Xcode Command Line Tools，Windows 下安装 MSYS2 MinGW-w64 `gcc`），编译时保持 `CGO_ENABLED=1`。

```bash
# Linux 与 macOS
git clone https://github.com/dorokuma/codegraph-go.git
cd codegraph-go
mkdir -p ~/.local/bin
CGO_ENABLED=1 go build -o ~/.local/bin/codegraph-go ./cmd/codegraph-go
```

```powershell
# Windows (PowerShell，需将 MinGW-w64 gcc 加入 PATH)
git clone https://github.com/dorokuma/codegraph-go.git
Set-Location codegraph-go
$env:CGO_ENABLED = "1"
go build -o codegraph-go.exe .\cmd\codegraph-go
```

在干净的 `main` 分支工作副本上，Linux 宿主机也可直接执行 `./deploy.sh` 完成编译、`~/.local/bin/codegraph-go` 原子替换（`0555` 只读权限，root + ext 文件系统下自动附加 `chattr +i` 不可变锁）、`-warm-daemon` 守护进程预热以及 `integrations/pi/install.sh` 扩展同步。

## MCP 客户端接入与配置

### 标准 MCP 客户端（Claude Code / Cursor / Gemini CLI / Zed）

在客户端的 MCP 配置文件中将 `codegraph-go` 注册为 stdio 服务，并通过 `-workdir` 指定目标项目或上层多仓工作区目录：

```json
{
  "mcpServers": {
    "codegraph": {
      "command": "codegraph-go",
      "args": ["-workdir", "/path/to/your/project"]
    }
  }
}
```

### PiG 与 Pi 编程代理接入

- **PiG（原生 Go 扩展）**：推荐使用 [`pi-extensions`](https://github.com/dorokuma/pi-extensions) 仓库中的原生模块 `go/codegraph-go`，由 PiG 直接从 `~/.pig/agent/extensions/codegraph-go` 加载，无需 Node.js 运行时。
- **Pi（TypeScript 扩展）**：执行 [`integrations/pi/install.sh`](integrations/pi/install.sh)，将 [`integrations/pi/codegraph-go.ts`](integrations/pi/codegraph-go.ts) 幂等同步至 `~/.pig/agent/extensions/codegraph-go.ts`（可通过 `PI_EXT_DEST=/custom/path/codegraph-go.ts` 覆盖目标文件路径）。若默认目录下已存在含 `go.mod` 的原生 Go 扩展目录，`install.sh` 会自动跳过 `.ts` 写入并清理残留 `.ts` 文件，保障无 Node 宿主机正常启动。

### 命令行参数与 YAML 配置

```text
codegraph-go init [root]                      初始化 <root>/.codegraph/codegraph.db 表结构并立即退出
codegraph-go [-workdir <dir>] [-config <yml>] 启动 MCP stdio 服务（默认经代理连接共享守护进程）
             [-no-sync] [-warm-daemon]
```

配置文件查找优先级：`-config <path>` > `$CODEGRAPH_CONFIG` > `./codegraph-config.yaml` > `~/.config/codegraph/config.yaml`。

```yaml
# ~/.config/codegraph/config.yaml
workdirs:
  - ~/projects
exclude_dirs:
  - vendor
  - "*.generated"
  - ./tmp
index_workers: 4
nice: 10
max_procs: 4
cpu_quota_percent: 150
```

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `CODEGRAPH_CONFIG` | 未设置 | 未传 `-config` 时指定的 YAML 配置文件路径 |
| `CODEGRAPH_NO_DAEMON` | `0` | 设为 `1` 时禁用共享守护进程，当前进程直接独占打开 `.codegraph/codegraph.db` |
| `CODEGRAPH_DAEMON_IDLE_TIMEOUT_MS` | `300000` | 守护进程无活跃会话后的空闲退出毫秒数（设为 `0` 禁用空闲退出） |
| `CODEGRAPH_MCP_TOKEN` | 未设置 | 可选的本地套接字握手令牌，代理与守护进程采用常量时间摘要比对 |
| `CODEGRAPH_EXCLUDE_DIRS` | 未设置 | 逗号分隔的额外排除目录名、glob 或相对路径，统一作用于索引、监听与 `rg` |
| `CODEGRAPH_INDEX_WORKERS` | `min(8, NumCPU-1)` | 并发提取与解析工作协程数 |
| `CODEGRAPH_NICE` | `0` | 进程调度 nice 值，范围 `[0, 19]` |
| `CODEGRAPH_MAX_PROCS` | `0` | `GOMAXPROCS` 上限，范围 `[0, 64]`（`0` 保持运行时默认） |
| `CODEGRAPH_CPU_QUOTA_PERCENT` | `0` | Linux root systemd 环境下经 `systemd-run --scope` 施加的 `CPUQuota=<N>%` |
| `CODEGRAPH_LOG_LEVEL` | `info` | 日志级别（`debug`、`info`、`warn`、`error`） |
| `DISPATCH_ROLE` | 未设置 | 多代理角色标识；非 `worker` 角色会话将被拒绝执行 `store_fact` |
| `DISPATCH_READONLY` | `0` | 设为真值（`1`、`true`、`yes`、`on`）时强制只读并拒绝 `store_fact` |

## 单一 MCP 工具契约

所有请求统一调用工具 `codegraph` 并传入必填字段 `action`。各操作均支持 `projectPath`（目标项目内任意绝对路径，自动就近匹配上层 `.codegraph/` 索引根）以及 `path`（子目录过滤，或宽泛工作区模式下的子项目名）。

| `action` | 核心参数 | 功能说明 |
| --- | --- | --- |
| `explore` | `query`, `path`, `max`, `skipCode`（默认 `true`） | `query` 为空时返回项目结构概览；传入符号或关键词时按上下文预算返回核心定义与调用脉络 |
| `search` | `pattern`（必填）, `regex`（默认 `false`）, `ignore_case`, `no_ignore`, `glob`, `path`, `max`（默认 `70`） | 默认按字面量精确检索文本，`regex=true` 时启用 ripgrep 正则表达式检索 |
| `files` | `pattern` / `glob`, `path`, `max`（默认 `100`） | 按 `doublestar` glob 与排除规则列出工作区已索引文件 |
| `node` | `name`, `file`, `line`, `includeCode`（默认 `false`）, `symbolsOnly`, `offset`, `limit`（上限 `2000`） | 传入 `name` 查看符号定义及上下游调用摘要；仅传 `file` 时按行号区间读取文件正文或文件内符号表 |
| `callers` | `name`（必填）, `file`, `path`, `glob`, `max`（默认 `40`） | 查询指定符号的直接上游调用方、调用位置与解析来源（`provenance`） |
| `callees` | `name`（必填）, `file`, `path`, `glob`, `max`（默认 `40`） | 查询指定符号直接调用的下游函数或方法列表 |
| `impact` | `name`（必填）, `file`, `depth`（默认 `2`，上限 `5`）, `path`, `glob`, `max`（默认 `40`） | 按 BFS 层级批量回溯多跳上游依赖，评估修改目标符号的波及范围 |
| `affected` | `files`（必填）, `depth`（默认 `5`）, `filter` | 根据一组已修改源码文件，反向推导受影响符号集合与关联测试文件 |
| `communities` | `max`（默认 `20`）, `minSize`（默认 `3`）, `path` | 对全局调用与依赖边执行单遍社区聚类，识别高内聚模块边界 |
| `status` | `path`, `projectPath` | 查看索引文件数、节点数、边数、待解析引用数、目录监听盲区计数及单文件新旧状态 |
| `store_fact` | `targetFile`（必填）, `content`（必填）, `targetSymbol`, `targetLine`, `author`, `supersedes` | 写入绑定到文件或符号的跨会话工程事实记录，支持 `supersedes` 演化链（受写鉴权保护） |
| `search_facts` | `query`, `targetFile`, `targetSymbol`, `status`（默认 `active`，可选 `all`）, `max`（默认 `20`） | 按关键词、目标文件、符号名或有效状态检索已存储的工程事实 |

### 调用示例

```json
{"action": "explore", "query": "VerifyClientWriteAuth store_fact"}
```

```json
{"action": "impact", "name": "ResolveAll", "file": "resolver.go", "depth": 3}
```

```json
{"action": "node", "name": "NewMCPServerWithAuth", "file": "internal/server/tools.go", "includeCode": true}
```

```json
{"action": "affected", "files": ["internal/daemon/writeauth_linux.go", "internal/daemon/writeauth_selfenv.go"]}
```

## 支持的语言与框架

### 24 种编程语言提取支持

| 提取引擎 | 数量 | 语言与文件扩展名 |
| --- | --- | --- |
| **Tree-sitter AST 语法树**（`internal/extraction/treesitter.go`） | 15 | **Go** (`.go`)、**TypeScript** (`.ts`, `.tsx`)、**JavaScript** (`.js`, `.jsx`, `.mjs`, `.cjs`)、**Python** (`.py`)、**Rust** (`.rs`)、**C** (`.c`, `.h`)、**C++** (`.cpp`, `.cc`, `.cxx`, `.hpp`, `.hxx`)、**Java** (`.java`)、**Kotlin** (`.kt`, `.kts`)、**C#** (`.cs`)、**Scala** (`.scala`)、**Swift** (`.swift`)、**Ruby** (`.rb`)、**PHP** (`.php`)、**Lua** (`.lua`) |
| **SFC 单文件组件与结构化提取器**（`internal/extraction/sfc.go`, `extractor_core.go`） | 9 | **Vue** (`.vue`)、**Svelte** (`.svelte`)、**Astro** (`.astro`)、**Objective-C** (`.m`, `.mm`)、**Dart** (`.dart`)、**Luau** (`.luau`)、**R** (`.r`, `.R`)、**Liquid** (`.liquid`)、**Pascal** (`.pas`, `.dpr`, `.dpk`, `.lpr`) |

单文件 Tree-sitter 解析设有 30 秒看门狗超时（`tsParseTimeout`）；若遇极端生成代码导致解析超时，调度器会安全丢弃阻塞的解析器实例，回退至结构化提取并保留该文件先前的有效索引节点（`ErrKeepOldIndex`），避免清空既有图谱。

### 19 个 Web 与路由框架检测

`internal/extraction/frameworks.go` 自动识别以下 19 个框架的 HTTP 端点或前端路由声明，并将其关联至对应的处理函数或组件节点：

- **Go（4）**：Gin、chi、gorilla/mux、GoFrame（识别 `g.Meta` 请求结构体标签并在合成阶段关联控制器方法）
- **JavaScript / TypeScript（3）**：Express（含中间件链）、NestJS（`@Controller` 前缀与方法装饰器）、React Router（JSX `<Route>` 与 `createBrowserRouter` / `createHashRouter` / `createMemoryRouter` / `createRoutesFromElements` 数据路由）
- **Python（3）**：Flask、FastAPI、Django（`path` 与 `re_path`）
- **Rust（3）**：Axum、Actix Web、Rocket
- **PHP（1）**：Laravel（`Route::get` / `post` 等与 `Route::resource`）
- **Ruby（1）**：Ruby on Rails（`get` / `post` 等 `to:` 映射与 `resources`）
- **Java（1）**：Spring（`@GetMapping`、`@PostMapping`、`@PutMapping`、`@DeleteMapping`、`@PatchMapping`、`@RequestMapping`）
- **C#（1）**：ASP.NET（`[HttpGet]`、`[HttpPost]`、`[HttpPut]`、`[HttpDelete]`、`[HttpPatch]`、`[Route]`）
- **Swift（1）**：Vapor（`app.get` / `router.post` `use:`）
- **Scala（1）**：Play Framework（`conf/routes`）

### 跨语言桥接与工作区符号解析

- **跨语言 FFI 桥接**（`internal/extraction/bridge.go`）：自动串联 Go CGO（`import "C"`、`C.<fn>`、`//export`）、Python C 扩展、Node.js 原生扩展与 Swift / Objective-C 互调边。
- **工程级导入与回调合成**（`internal/resolution/`）：原生解析 Go `go.mod` 包路径、Rust Cargo Workspace 成员 crate、TypeScript / JavaScript `tsconfig.json` 路径别名、C 函数指针结构体表及事件回调注册。

## 开发与验证

### 目录结构

- [`cmd/codegraph-go/`](cmd/codegraph-go)：CLI 唯一入口（`init`、`-warm-daemon`、代理/守护进程/直连分发），不承载业务逻辑。
- [`internal/cgdir/`](internal/cgdir)：`.codegraph` 目录初始化、符号链接防护与 `(dev, ino)` 目录身份校验。
- [`internal/config/`](internal/config)：命令行标志、环境变量与 YAML 解析，独立隔离 `workdirs` 授权白名单解码。
- [`internal/daemon/`](internal/daemon)：守护进程生命周期、文件锁/pidfd 管理、NDJSON 握手协议、stdio 代理与 `DISPATCH_ROLE` 写权限校验。
- [`internal/db/`](internal/db)：`modernc.org/sqlite` 连接管理、Schema 迁移、FTS5 触发器与按层批量图查询。
- [`internal/extraction/`](internal/extraction)：池化 Tree-sitter AST 提取器、SFC 解析器、Web 框架路由检测、FFI 桥接与 `exclude_dirs` / `ripgrep` glob 转换。
- [`internal/resolution/`](internal/resolution)：流式跨文件引用消解、多语言工作区模块解析与路由/回调边合成。
- [`internal/safelog/`](internal/safelog)：带敏感信息脱敏与退出限长刷新的非阻塞日志写入器。
- [`internal/server/`](internal/server)：单一 `codegraph` MCP 工具 Schema、参数解包中间件、多项目路径解析与静态架构契约守卫测试。
- [`internal/sync/`](internal/sync)：`fsnotify` 防抖监听、失败重试上限、监听盲区统计与 Git 辅助增量检测。
- [`internal/tools/`](internal/tools)：`explore`、`node`、`callers`、`callees`、`impact`、`affected`、`communities` 与 `status` 的图算法实现。
- [`integrations/pi/`](integrations/pi)：Pi TypeScript 客户端扩展与 MD5 幂等同步脚本。

### 质量门禁

[`Makefile`](Makefile) 提供统一的 `make check` 验证入口，与 [`.github/workflows/ci.yml`](.github/workflows/ci.yml) 保持一致：

```bash
go install honnef.co/go/tools/cmd/staticcheck@2026.1
make check
```

`make check` 依次执行 `gofmt` 格式检查、`CGO_ENABLED=1 go vet ./...`、`CGO_ENABLED=1 go test -race ./...`（含单一工具契约、纯 Go SQLite 依赖与分层边界静态架构测试）、`CGO_ENABLED=1 go build -o /dev/null ./cmd/codegraph-go` 以及 `staticcheck ./...`。

版本演进记录详见 [CHANGELOG.md](CHANGELOG.md)，开源许可条款详见 [LICENSE](LICENSE)。
