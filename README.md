<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/logo-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="assets/logo-light.svg">
  <img alt="codegraph-go logo" src="assets/logo-dark.svg" width="64" height="64">
</picture>

# codegraph-go

**Local syntax and call-graph MCP server in Go, indexing 24 languages and 19 web frameworks into pure-Go SQLite with shared daemon concurrency and role-based write protection.**

[![Release v0.9.18](https://img.shields.io/badge/Release-v0.9.18-6366f1?style=flat-square&labelColor=18181b)](https://github.com/dorokuma/codegraph-go/releases/tag/v0.9.18)
[![Go 1.25+](https://img.shields.io/badge/Go-1.25%2B-00ADD8?style=flat-square&labelColor=18181b&logo=go)](https://go.dev)
[![24 Languages](https://img.shields.io/badge/Languages-24-818cf8?style=flat-square&labelColor=18181b)](#supported-languages-and-frameworks)
[![19 Frameworks](https://img.shields.io/badge/Frameworks-19-34d399?style=flat-square&labelColor=18181b)](#supported-languages-and-frameworks)
[![MCP Single Tool](https://img.shields.io/badge/MCP-Single%20Tool-f59e0b?style=flat-square&labelColor=18181b)](#single-tool-mcp-contract)
[![License: MIT](https://img.shields.io/badge/License-MIT-22c55e?style=flat-square&labelColor=18181b)](LICENSE)

[Architecture](#architecture) · [Installation](#installation) · [Configuration](#mcp-client-configuration) · [MCP Actions](#single-tool-mcp-contract) · [Languages & Frameworks](#supported-languages-and-frameworks) · [Development](#development-and-verification)

**English** · [简体中文](README.zh-CN.md)

</div>

## Architecture

`codegraph-go` (`v0.9.18`) builds and maintains a persistent symbol, import, route, and call-graph index inside `<workdir>/.codegraph/codegraph.db`, exposing the entire query and annotation surface through a single Model Context Protocol (MCP) tool named `codegraph`.

```mermaid
flowchart LR
    Client["MCP Host (stdio JSON-RPC)"] --> Proxy["codegraph-go Proxy (NDJSON handshake)"]
    Proxy --> Daemon["Shared Workspace Daemon (up to 64 sessions)"]
    Watcher["fsnotify Watcher (2s debounce + SHA-256 gate)"] --> Indexer["Tree-sitter AST + SFC / Regex Pipeline"]
    Indexer --> Resolver["Streamed Cross-File Resolver & Route Synthesizer"]
    Daemon --> Auth["Per-Connection Write Guard (SO_PEERCRED + DISPATCH_ROLE)"]
    Auth --> DB[".codegraph/codegraph.db (modernc.org/sqlite WAL + FTS5)"]
    Resolver --> DB
```

### Core Engineering Design

- **Minimal CGO Boundary & Pure-Go SQLite**: [`github.com/smacker/go-tree-sitter`](https://github.com/smacker/go-tree-sitter) is the sole CGO dependency (`CGO_ENABLED=1` required when compiling). All storage runs on pure-Go [`modernc.org/sqlite`](https://pkg.go.dev/modernc.org/sqlite) with WAL concurrency, FTS5 full-text indexing (`nodes_fts`), and `/proc/self/fd` inode-pinned DSNs on Linux so directory swaps fail closed.
- **Single-Tool MCP Contract**: Registers exactly one MCP tool, `codegraph(action=...)`, with 12 routed actions and a singleton pre-resolved JSON Schema shared across connections. This keeps tool-definition token overhead low while accepting up to three layers of stringified JSON `params.arguments` from diverse LLM hosts.
- **Shared Per-Workspace Daemon**: By default, each `codegraph-go` invocation acts as a lightweight stdio proxy that spawns or attaches to one background daemon per workspace root over a Unix domain socket (or TCP loopback on Windows), serving up to 64 concurrent MCP sessions without SQLite writer lock contention. Set `CODEGRAPH_NO_DAEMON=1` to run an isolated in-process server instead.
- **Debounced Incremental Indexing**: An `fsnotify` watcher coalesces file events over a 2-second window and checks a SHA-256 content hash before parsing, skipping untouched files in a single read pass. Cross-file calls, framework routes, and FFI bridges resolve in keyset-paginated batches; unresolvable external references retire as `abandoned` after 20 attempts so standard-library calls do not accumulate backlog. Idle daemons shut down after 300 seconds (`CODEGRAPH_DAEMON_IDLE_TIMEOUT_MS`) and automatically defer idle exit while background indexing is running.
- **Fail-Closed Role Write Protection (`DISPATCH_ROLE` / `DISPATCH_READONLY`)**: All 11 read and graph-analysis actions remain available to every session, whereas `store_fact` enforces per-connection (daemon) and per-process (`CODEGRAPH_NO_DAEMON=1`) write authorization. On Linux, the daemon reads the peer PID via kernel `SO_PEERCRED`, walks up to 32 `/proc/<pid>` ancestor hops (cross-checking `herdr-core` `hc` terminal records when present), and denies writes whenever `DISPATCH_READONLY` is truthy, `PI_ROLE` is set, `DISPATCH_ROLE` is set to any non-`worker` role (`scout`, `planner`, `researcher`, `verifier`, `reviewer`, `oracle`), or a subagent (`PI_SUBAGENT=1`) lacks verified `worker` provenance. On macOS and Windows, `codegraph-go` enforces the same `DISPATCH_READONLY`, `DISPATCH_ROLE`, `PI_ROLE`, and `PI_SUBAGENT` markers on the process environment.

## Installation

### Precompiled Binaries (GitHub Releases)

Download the latest release binary and verify its SHA-256 checksum from [GitHub Releases](https://github.com/dorokuma/codegraph-go/releases/tag/v0.9.18):

```bash
curl -fsSLO https://github.com/dorokuma/codegraph-go/releases/download/v0.9.18/codegraph-go-v0.9.18-linux-amd64
curl -fsSLO https://github.com/dorokuma/codegraph-go/releases/download/v0.9.18/codegraph-go-v0.9.18-linux-amd64.sha256
sha256sum -c codegraph-go-v0.9.18-linux-amd64.sha256

mkdir -p ~/.local/bin
install -m 0755 codegraph-go-v0.9.18-linux-amd64 ~/.local/bin/codegraph-go
```

Install [`ripgrep`](https://github.com/BurntSushi/ripgrep) (`rg`) in `PATH` so `action="search"` runs through `rg` (falling back to the built-in Go scanner when `rg` is absent).

### Build from Source (Linux, macOS, Windows)

Building from source requires **Go 1.25+** and a **C/C++ compiler** (`gcc` or `clang` on Linux, Xcode Command Line Tools on macOS, or MSYS2 MinGW-w64 `gcc` on Windows) for `go-tree-sitter` (`CGO_ENABLED=1`).

```bash
# Linux and macOS
git clone https://github.com/dorokuma/codegraph-go.git
cd codegraph-go
mkdir -p ~/.local/bin
CGO_ENABLED=1 go build -o ~/.local/bin/codegraph-go ./cmd/codegraph-go
```

```powershell
# Windows (PowerShell with MinGW-w64 gcc in PATH)
git clone https://github.com/dorokuma/codegraph-go.git
Set-Location codegraph-go
$env:CGO_ENABLED = "1"
go build -o codegraph-go.exe .\cmd\codegraph-go
```

For local Linux production updates from a clean `main` checkout, `./deploy.sh` compiles the binary, atomically swaps `~/.local/bin/codegraph-go` (`0555`, plus `chattr +i` when run as root on an ext filesystem), pre-warms configured daemons via `-warm-daemon`, and runs `integrations/pi/install.sh`.

## MCP Client Configuration

### Standard MCP Hosts (Claude Code, Cursor, Gemini CLI, Zed)

Register `codegraph-go` as a stdio MCP server pointing at your repository or multi-repo workspace root:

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

### PiG and Pi Coding Agents

- **PiG (Native Go)**: Use the native Go client extension (`go/codegraph-go`) from [`pi-extensions`](https://github.com/dorokuma/pi-extensions), loaded directly from `~/.pig/agent/extensions/codegraph-go`.
- **Pi (TypeScript)**: Run [`integrations/pi/install.sh`](integrations/pi/install.sh) to sync [`integrations/pi/codegraph-go.ts`](integrations/pi/codegraph-go.ts) to `~/.pig/agent/extensions/codegraph-go.ts` (override with `PI_EXT_DEST=/custom/path/codegraph-go.ts`). If a native Go `codegraph-go/go.mod` extension directory already exists at the default destination, `install.sh` skips TypeScript installation and cleans up stale `.ts` copies so zero-node PiG hosts stay healthy.

### CLI Subcommands, Flags, and Configuration

```text
codegraph-go init [root]                      Initialize <root>/.codegraph/codegraph.db and exit
codegraph-go [-workdir <dir>] [-config <yml>] Start MCP stdio server (shared daemon proxy by default)
             [-no-sync] [-warm-daemon]
```

Configuration file lookup order: `-config <path>` > `$CODEGRAPH_CONFIG` > `./codegraph-config.yaml` > `~/.config/codegraph/config.yaml`.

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

| Environment Variable | Default | Purpose |
| --- | --- | --- |
| `CODEGRAPH_CONFIG` | `(unset)` | Path to YAML configuration file when `-config` is omitted |
| `CODEGRAPH_NO_DAEMON` | `0` | Set `1` to bypass the shared daemon and open `.codegraph/codegraph.db` in-process |
| `CODEGRAPH_DAEMON_IDLE_TIMEOUT_MS` | `300000` | Daemon idle shutdown timeout in milliseconds (`0` disables idle exit) |
| `CODEGRAPH_MCP_TOKEN` | `(unset)` | Optional shared secret verified in constant time during proxy-to-daemon handshake |
| `CODEGRAPH_EXCLUDE_DIRS` | `(unset)` | Comma-separated directory names, globs, or relative paths appended to `exclude_dirs` |
| `CODEGRAPH_INDEX_WORKERS` | `min(8, NumCPU-1)` | Parallel file extraction worker count |
| `CODEGRAPH_NICE` | `0` | Process niceness clamped to `[0, 19]` |
| `CODEGRAPH_MAX_PROCS` | `0` | `GOMAXPROCS` cap clamped to `[0, 64]` (`0` leaves Go default) |
| `CODEGRAPH_CPU_QUOTA_PERCENT` | `0` | Hard `CPUQuota=<N>%` applied via `systemd-run --scope` on Linux root systemd hosts |
| `CODEGRAPH_LOG_LEVEL` | `info` | Structured stderr/daemon log level (`debug`, `info`, `warn`, `error`) |
| `DISPATCH_ROLE` | `(unset)` | Multi-agent role name; only `worker` (or unset non-subagent) permits `store_fact` |
| `DISPATCH_READONLY` | `0` | Truthy value (`1`, `true`, `yes`, `on`) forces read-only mode and denies `store_fact` |

## Single-Tool MCP Contract

Every capability is invoked through `codegraph` by setting the required `action` parameter. All actions accept `projectPath` (an absolute path inside a target repository, resolved to its nearest `.codegraph/` root) and `path` (a subdirectory scope or project selector under a broad home `workdir`).

| Action | Key Parameters | Behavior |
| --- | --- | --- |
| `explore` | `query`, `path`, `max`, `skipCode` (`true`) | Token-budgeted architecture overview (when `query` is empty) or ranked symbol and call-flow exploration |
| `search` | `pattern` (req), `regex` (`false`), `ignore_case`, `no_ignore`, `glob`, `path`, `max` (`70`) | Literal text search by default, or ripgrep regular expression search when `regex=true` |
| `files` | `pattern` / `glob`, `path`, `max` (`100`) | List indexed workspace files filtered by `doublestar` globs and active `exclude_dirs` rules |
| `node` | `name`, `file`, `line`, `includeCode` (`false`), `symbolsOnly`, `offset`, `limit` (`2000`) | Inspect a symbol definition with upstream/downstream call summaries (`name`), or read a file range / symbol map (`file` alone) |
| `callers` | `name` (req), `file`, `path`, `glob`, `max` (`40`) | List direct upstream callers of `name` with call-site file, line, and provenance |
| `callees` | `name` (req), `file`, `path`, `glob`, `max` (`40`) | List direct downstream functions or methods invoked by `name` |
| `impact` | `name` (req), `file`, `depth` (`2`, max `5`), `path`, `glob`, `max` (`40`) | Layered reverse-BFS blast-radius traversal showing transitive callers across hops |
| `affected` | `files` (req), `depth` (`5`), `filter` | Map modified source files to transitively impacted symbols and matching test files |
| `communities` | `max` (`20`), `minSize` (`3`), `path` | Detect densely connected symbol clusters across the workspace call and dependency graph |
| `status` | `path`, `projectPath` | Report index counts (files, nodes, edges, unresolved refs), watcher blind spots, and file staleness |
| `store_fact` | `targetFile` (req), `content` (req), `targetSymbol`, `targetLine`, `author`, `supersedes` | Persist cross-session engineering findings anchored to a file or symbol (requires write auth) |
| `search_facts` | `query`, `targetFile`, `targetSymbol`, `status` (`active` or `all`), `max` (`20`) | Query stored facts by content substring, file, symbol, or supersede status |

### Example Tool Payloads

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

## Supported Languages and Frameworks

### 24 Indexed Languages

| Extraction Engine | Count | Languages and Extensions |
| --- | --- | --- |
| **Tree-sitter AST** (`internal/extraction/treesitter.go`) | 15 | **Go** (`.go`), **TypeScript** (`.ts`, `.tsx`), **JavaScript** (`.js`, `.jsx`, `.mjs`, `.cjs`), **Python** (`.py`), **Rust** (`.rs`), **C** (`.c`, `.h`), **C++** (`.cpp`, `.cc`, `.cxx`, `.hpp`, `.hxx`), **Java** (`.java`), **Kotlin** (`.kt`, `.kts`), **C#** (`.cs`), **Scala** (`.scala`), **Swift** (`.swift`), **Ruby** (`.rb`), **PHP** (`.php`), **Lua** (`.lua`) |
| **SFC & Structural Extractors** (`internal/extraction/sfc.go`, `extractor_core.go`) | 9 | **Vue** (`.vue`), **Svelte** (`.svelte`), **Astro** (`.astro`), **Objective-C** (`.m`, `.mm`), **Dart** (`.dart`), **Luau** (`.luau`), **R** (`.r`, `.R`), **Liquid** (`.liquid`), **Pascal** (`.pas`, `.dpr`, `.dpk`, `.lpr`) |

If a Tree-sitter parse exceeds the 30-second per-file watchdog (`tsParseTimeout`), `codegraph-go` abandons the wedged parser instance, falls back to the structural regex extractor, and preserves any previously indexed nodes (`ErrKeepOldIndex`) rather than wiping valid graph state.

### 19 Web and Routing Frameworks

`internal/extraction/frameworks.go` extracts HTTP endpoints and UI routes as graph nodes linked directly to their handler symbols:

- **Go (4)**: Gin, chi, gorilla/mux, GoFrame (`g.Meta` request struct tags joined by the resolution synthesizer)
- **JavaScript / TypeScript (3)**: Express (including middleware chains), NestJS (`@Controller` and HTTP method decorators), React Router (JSX `<Route>` and `createBrowserRouter` / `createHashRouter` / `createMemoryRouter` / `createRoutesFromElements` data routers)
- **Python (3)**: Flask, FastAPI, Django (`path` and `re_path`)
- **Rust (3)**: Axum, Actix Web, Rocket
- **PHP (1)**: Laravel (`Route::get` / `post` / ... and `Route::resource`)
- **Ruby (1)**: Ruby on Rails (`get` / `post` / ... `to:` and `resources`)
- **Java (1)**: Spring (`@GetMapping`, `@PostMapping`, `@PutMapping`, `@DeleteMapping`, `@PatchMapping`, `@RequestMapping`)
- **C# (1)**: ASP.NET (`[HttpGet]`, `[HttpPost]`, `[HttpPut]`, `[HttpDelete]`, `[HttpPatch]`, `[Route]`)
- **Swift (1)**: Vapor (`app.get` / `router.post` `use:`)
- **Scala (1)**: Play Framework (`conf/routes`)

### Cross-Language Bridges and Workspace Resolution

- **FFI and Native Bridges** (`internal/extraction/bridge.go`): Links Go CGO calls (`import "C"`, `C.<fn>`, `//export`), Python C extensions, Node.js native modules, and Swift / Objective-C bridging headers.
- **Workspace-Aware Import Resolution** (`internal/resolution/`): Resolves Go `go.mod` packages, Rust Cargo workspace crates, TypeScript / JavaScript `tsconfig.json` path aliases, C function-pointer tables, and callback registrations.

## Development and Verification

### Repository Layout

- [`cmd/codegraph-go/`](cmd/codegraph-go): CLI entrypoint (`init`, `-warm-daemon`, proxy/daemon/direct dispatch); contains no business logic.
- [`internal/cgdir/`](internal/cgdir): `.codegraph` directory creation, symlink rejection, and `(dev, ino)` identity verification.
- [`internal/config/`](internal/config): Flag, environment, and YAML parsing with isolated `workdirs` allowlist decoding.
- [`internal/daemon/`](internal/daemon): Unix/TCP daemon lifecycle, lock/pidfd management, NDJSON handshake, stdio proxy, and `DISPATCH_ROLE` write authorization.
- [`internal/db/`](internal/db): `modernc.org/sqlite` schema migrations, WAL management, FTS5 triggers, and batched graph queries.
- [`internal/extraction/`](internal/extraction): Pooled Tree-sitter AST extractors, SFC parsers, framework route detectors, FFI bridges, and `exclude_dirs` / `ripgrep` glob translation.
- [`internal/resolution/`](internal/resolution): Streamed cross-file symbol resolution, module/workspace resolvers, and route/callback edge synthesis.
- [`internal/safelog/`](internal/safelog): Non-blocking log writer with secret redaction and bounded exit flushing.
- [`internal/server/`](internal/server): Single-tool MCP schema, request argument unwrapping, project path routing, and architecture guard tests.
- [`internal/sync/`](internal/sync): Debounced `fsnotify` watcher, retry caps, blind-spot accounting, and Git-assisted change detection.
- [`internal/tools/`](internal/tools): Graph algorithms for `explore`, `node`, `callers`, `callees`, `impact`, `affected`, `communities`, and `status`.
- [`integrations/pi/`](integrations/pi): Pi TypeScript extension and MD5-idempotent installer script.

### Verification Gate

[`Makefile`](Makefile) defines `make check` as the single verification gate enforced locally and in [`.github/workflows/ci.yml`](.github/workflows/ci.yml):

```bash
go install honnef.co/go/tools/cmd/staticcheck@2026.1
make check
```

`make check` verifies `gofmt` formatting cleanliness, `CGO_ENABLED=1 go vet ./...`, `CGO_ENABLED=1 go test -race ./...` (including static architecture contract guards), `CGO_ENABLED=1 go build -o /dev/null ./cmd/codegraph-go`, and `staticcheck ./...`.

See [CHANGELOG.md](CHANGELOG.md) for release history and [LICENSE](LICENSE) for MIT licensing terms.
