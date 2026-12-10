<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/logo-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="assets/logo-light.svg">
  <img alt="codegraph-go logo" src="assets/logo-dark.svg" width="64" height="64">
</picture>

# codegraph-go

**Local syntax and call-graph MCP server that helps AI coding tools find definitions, trace call chains, and check edit impact across 24 languages.**

[![Release v0.9.18](https://img.shields.io/badge/Release-v0.9.18-6366f1?style=flat-square&labelColor=18181b)](https://github.com/dorokuma/codegraph-go/releases/tag/v0.9.18)
[![Go 1.25+](https://img.shields.io/badge/Go-1.25%2B-00ADD8?style=flat-square&labelColor=18181b&logo=go)](https://go.dev)
[![24 Languages](https://img.shields.io/badge/Languages-24-818cf8?style=flat-square&labelColor=18181b)](#supported-languages-and-frameworks)
[![19 Frameworks](https://img.shields.io/badge/Frameworks-19-34d399?style=flat-square&labelColor=18181b)](#supported-languages-and-frameworks)
[![License: MIT](https://img.shields.io/badge/License-MIT-22c55e?style=flat-square&labelColor=18181b)](LICENSE)

[Features](#features) · [Installation](#installation) · [Configuration](#configuration) · [Query Actions](#query-actions) · [Languages & Frameworks](#supported-languages-and-frameworks) · [Development](#development)

**English** · [简体中文](README.zh-CN.md)

</div>

`codegraph-go` indexes symbols, imports, web routes, and cross-file call relationships into a local `.codegraph/codegraph.db` SQLite file. It exposes all 12 search and graph queries through one MCP tool, `codegraph(action=...)`, keeping tool definitions small in the model context window.

## Features

- **Fast structural navigation**: Jump to symbol definitions, list direct callers and callees, inspect multi-hop edit impact, or map changed files to affected symbols and tests.
- **24 languages and 19 web frameworks**: Combines Tree-sitter AST parsing with single-file component extractors and HTTP/UI route detection, linking route paths directly to handler functions.
- **Shared workspace daemon**: Multiple agent sessions targeting the same directory automatically connect to one background daemon (up to 64 concurrent sessions), avoiding duplicate indexing and SQLite lock contention.
- **Live incremental updates**: Watches the workspace for file edits, skips unchanged files by content hash, and shuts down automatically after 5 minutes of idle time.
- **Read-only subagent protection**: Every session can run all 11 read and graph-analysis actions, while read-only or non-`worker` subagent sessions are automatically blocked from writing notes via `store_fact`.

## Installation

### Precompiled Binaries

Download the binary for your platform from [GitHub Releases](https://github.com/dorokuma/codegraph-go/releases) and verify its checksum:

```bash
curl -fsSLO https://github.com/dorokuma/codegraph-go/releases/download/v0.9.18/codegraph-go-v0.9.18-linux-amd64
curl -fsSLO https://github.com/dorokuma/codegraph-go/releases/download/v0.9.18/codegraph-go-v0.9.18-linux-amd64.sha256
sha256sum -c codegraph-go-v0.9.18-linux-amd64.sha256

mkdir -p ~/.local/bin
install -m 0755 codegraph-go-v0.9.18-linux-amd64 ~/.local/bin/codegraph-go
```

Install [`ripgrep`](https://github.com/BurntSushi/ripgrep) (`rg`) in `PATH` for fast text and regex searches (`action="search"` falls back to a built-in Go scanner when `rg` is absent).

### Build from Source

Building from source requires **Go 1.25+** and a **C/C++ compiler** (`gcc` or `clang` on Linux, Xcode Command Line Tools on macOS, or MinGW-w64 `gcc` on Windows) for Tree-sitter (`CGO_ENABLED=1`):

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

## Configuration

### Standard MCP Clients (Claude Code, Cursor, Gemini CLI, Zed)

Add `codegraph-go` as a stdio MCP server pointing to your repository or multi-repo parent directory:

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

For **PiG** and **Pi** agents, use the native Go extension (`go/codegraph-go`) from [`pi-extensions`](https://github.com/dorokuma/pi-extensions), or run [`integrations/pi/install.sh`](integrations/pi/install.sh) for TypeScript Pi setups.

### CLI Usage and Settings

```text
codegraph-go init [root]                      Create <root>/.codegraph/codegraph.db and exit
codegraph-go [-workdir <dir>] [-config <yml>] Start MCP stdio server (connects to shared daemon by default)
             [-no-sync] [-warm-daemon]
```

Config lookup order: `-config <path>` > `$CODEGRAPH_CONFIG` > `./codegraph-config.yaml` > `~/.config/codegraph/config.yaml`.

```yaml
# ~/.config/codegraph/config.yaml
workdirs:
  - ~/projects
exclude_dirs:
  - vendor
  - "*.generated"
index_workers: 4
nice: 10
```

| Environment Variable | Default | Description |
| --- | --- | --- |
| `CODEGRAPH_CONFIG` | `(unset)` | Path to YAML config file when `-config` is not passed |
| `CODEGRAPH_EXCLUDE_DIRS` | `(unset)` | Comma-separated directory names, globs, or relative paths to ignore |
| `CODEGRAPH_NO_DAEMON` | `0` | Set `1` to run an isolated in-process server without the shared daemon |
| `CODEGRAPH_DAEMON_IDLE_TIMEOUT_MS` | `300000` | Idle timeout in milliseconds before the background daemon exits (`0` disables) |
| `CODEGRAPH_INDEX_WORKERS` | `min(8, NumCPU-1)` | Parallel worker count for file indexing |
| `CODEGRAPH_MCP_TOKEN` | `(unset)` | Optional shared token required between local proxy and daemon |
| `CODEGRAPH_LOG_LEVEL` | `info` | Log verbosity (`debug`, `info`, `warn`, `error`) |
| `DISPATCH_ROLE` / `DISPATCH_READONLY` | `(unset)` / `0` | Blocks `store_fact` writes when `DISPATCH_READONLY=1` or role is not `worker` |

## Query Actions

Call the `codegraph` MCP tool with `action` plus action-specific parameters (`projectPath` selects a repository by absolute path; `path` narrows results to a subdirectory):

| Action | Key Parameters | Purpose |
| --- | --- | --- |
| `explore` | `query`, `path`, `max`, `skipCode` | Summarize project architecture (empty `query`) or trace symbols matching a query |
| `search` | `pattern` (req), `regex`, `ignore_case`, `glob`, `path` | Exact text search by default, or regular expression search when `regex=true` |
| `files` | `pattern` / `glob`, `path`, `max` | List indexed files matching glob filters and active ignore rules |
| `node` | `name`, `file`, `line`, `includeCode`, `offset`, `limit` | Inspect a symbol definition and its callers/callees, or read a line range from a file |
| `callers` | `name` (req), `file`, `path`, `glob`, `max` | Find functions and methods that directly call `name` |
| `callees` | `name` (req), `file`, `path`, `glob`, `max` | Find functions and methods directly called by `name` |
| `impact` | `name` (req), `file`, `depth` (max `5`), `path` | Trace upstream callers layer by layer to see what a change to `name` can break |
| `affected` | `files` (req), `depth`, `filter` | Map edited files to affected symbols and related test files |
| `communities` | `max`, `minSize`, `path` | Group closely connected symbols to highlight module boundaries |
| `status` | `path`, `projectPath` | Check indexed file/symbol counts, pending references, and file freshness |
| `store_fact` | `targetFile` (req), `content` (req), `targetSymbol`, `supersedes` | Save project notes attached to a file or symbol across sessions (write-protected) |
| `search_facts` | `query`, `targetFile`, `targetSymbol`, `status` | Search saved project notes by keyword, file, or symbol |

```json
{"action": "explore", "query": "authentication middleware"}
{"action": "impact", "name": "ResolveAll", "file": "resolver.go", "depth": 3}
{"action": "affected", "files": ["internal/server/tools.go"]}
```

## Supported Languages and Frameworks

- **Tree-sitter AST (15 languages)**: Go (`.go`), TypeScript (`.ts`, `.tsx`), JavaScript (`.js`, `.jsx`, `.mjs`, `.cjs`), Python (`.py`), Rust (`.rs`), C (`.c`, `.h`), C++ (`.cpp`, `.cc`, `.cxx`, `.hpp`, `.hxx`), Java (`.java`), Kotlin (`.kt`, `.kts`), C# (`.cs`), Scala (`.scala`), Swift (`.swift`), Ruby (`.rb`), PHP (`.php`), Lua (`.lua`).
- **Component & Structural Extractors (9 languages)**: Vue (`.vue`), Svelte (`.svelte`), Astro (`.astro`), Objective-C (`.m`, `.mm`), Dart (`.dart`), Luau (`.luau`), R (`.r`, `.R`), Liquid (`.liquid`), Pascal (`.pas`, `.dpr`, `.dpk`, `.lpr`).
- **Web & Routing Frameworks (19 frameworks)**:
  - **Go**: Gin, chi, gorilla/mux, GoFrame
  - **JS / TS**: Express, NestJS, React Router
  - **Python**: Flask, FastAPI, Django
  - **Rust**: Axum, Actix Web, Rocket
  - **Other**: Laravel (PHP), Ruby on Rails (Ruby), Spring (Java), ASP.NET (C#), Vapor (Swift), Play Framework (Scala)
- **Cross-Language & Workspace Imports**: Resolves Go modules (`go.mod`), Cargo workspaces, TypeScript `tsconfig.json` path aliases, Go CGO bridges, Python C extensions, Node native addons, and Swift / Objective-C bridging headers.

## Development

Run the full format, lint, race-test, and build suite via [`Makefile`](Makefile):

```bash
go install honnef.co/go/tools/cmd/staticcheck@2026.1
make check
```

See [CHANGELOG.md](CHANGELOG.md) for release notes and [LICENSE](LICENSE) for MIT license terms.
