<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/logo-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="assets/logo-light.svg">
  <img alt="codegraph-go logo" src="assets/logo-dark.svg" width="64" height="64">
</picture>

# codegraph-go

**本地代码语法与调用关系 MCP 服务，支持 24 种语言与 19 个 Web 框架，帮助 AI 编程工具快速查定义、追调用链与评估修改影响面。**

[![Release v0.9.19](https://img.shields.io/badge/Release-v0.9.19-6366f1?style=flat-square&labelColor=18181b)](https://github.com/dorokuma/codegraph-go/releases/tag/v0.9.19)
[![Go 1.25+](https://img.shields.io/badge/Go-1.25%2B-00ADD8?style=flat-square&labelColor=18181b&logo=go)](https://go.dev)
[![24 种语言](https://img.shields.io/badge/Languages-24-818cf8?style=flat-square&labelColor=18181b)](#支持的语言与框架)
[![19 个框架](https://img.shields.io/badge/Frameworks-19-34d399?style=flat-square&labelColor=18181b)](#支持的语言与框架)
[![License: MIT](https://img.shields.io/badge/License-MIT-22c55e?style=flat-square&labelColor=18181b)](LICENSE)

[核心特性](#核心特性) · [安装方式](#安装方式) · [配置说明](#配置说明) · [查询动作速查](#查询动作速查) · [支持的语言与框架](#支持的语言与框架) · [开发与检查](#开发与检查)

[English](README.md) · **简体中文**

</div>

`codegraph-go` 在项目本地维护 `.codegraph/codegraph.db` 索引库，自动提取代码符号、包导入、Web 路由和跨文件调用关系。所有功能统一浓缩在单个 `codegraph(action=...)` MCP 工具中，减少工具定义占用的上下文窗口。

## 核心特性

- **快速定位代码关系**：支持查函数定义、查上下游调用方、按层级评估修改波及面，也能根据改动文件反查受影响的关联测试文件。
- **覆盖 24 种语言与 19 个 Web 框架**：结合 Tree-sitter 语法树与单文件组件解析，自动将 HTTP 接口和前端路由关联到对应的处理函数。
- **同目录共享后台守护进程（Linux 与 macOS）**：打开同一目录的多个代理会话会自动复用同一个 Unix 套接字守护进程（最多支持 64 个并发会话），避免重复建索引和数据库锁冲突；Windows 自动以单进程直连模式运行。
- **文件改动实时增量更新**：后台自动监听源码变更，跳过内容未变的文件；无活跃连接满 5 分钟后自动退出，不常驻占用资源。
- **只读子代理写入保护**：全部 11 项代码查询功能对所有会话开放。Linux 下支持跨会话检查对端进程链，当 `DISPATCH_READONLY=1`、显式设为非 `worker` 角色，或在受管子代理终端下未获父进程授予 `worker` 角色时拒绝 `store_fact` 写入；macOS 与 Windows 仅检查服务进程自身的环境变量。

## 安装方式

### 下载预编译二进制

从 [GitHub Releases](https://github.com/dorokuma/codegraph-go/releases) 下载对应平台的二进制文件并校验 SHA-256 摘要：

```bash
curl -fsSLO https://github.com/dorokuma/codegraph-go/releases/download/v0.9.19/codegraph-go-v0.9.19-linux-amd64
curl -fsSLO https://github.com/dorokuma/codegraph-go/releases/download/v0.9.19/codegraph-go-v0.9.19-linux-amd64.sha256
sha256sum -c codegraph-go-v0.9.19-linux-amd64.sha256

mkdir -p ~/.local/bin
install -m 0755 codegraph-go-v0.9.19-linux-amd64 ~/.local/bin/codegraph-go
```

[`ripgrep`](https://github.com/BurntSushi/ripgrep)（`rg`）是 `search`、`files` 及文本调用链回退的必需运行时依赖，使用前需安装并确保 `rg` 在 `PATH` 中。

### 从源码编译

源码编译需要安装 **Go 1.25+** 与 **C/C++ 编译器**（Linux 安装 `gcc` 或 `clang`，macOS 安装 Xcode Command Line Tools，Windows 安装 MinGW-w64 `gcc`），编译时开启 `CGO_ENABLED=1`：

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

### 原生 Windows（amd64）

在[发布页](https://github.com/dorokuma/codegraph-go/releases)选一个同时提供以下两个资产的版本。在新目录中打开 PowerShell，输入该版本的 tag，下载并校验文件。

```powershell
$tag = Read-Host "Release tag (vX.Y.Z)"
$exe = "codegraph-go-windows-amd64.exe"
$base = "https://github.com/dorokuma/codegraph-go/releases/download/$tag"
Invoke-WebRequest "$base/$exe.sha256" -OutFile "$exe.sha256" -ErrorAction Stop
Invoke-WebRequest "$base/$exe" -OutFile $exe -ErrorAction Stop
$expected = ((Get-Content "$exe.sha256" -Raw).Trim() -split "\s+")[0]
if ((Get-FileHash $exe -Algorithm SHA256).Hash -ne $expected) { throw "SHA-256 mismatch" }
```

单独安装 ripgrep，并确认 MCP 客户端的 PATH 能运行 `rg --version`。将客户端的 stdio 命令设为已校验 `.exe` 的绝对路径。例如，启动参数可用 `-config C:/cg/config.yaml -workdir C:/src/app`，在该 YAML 中写入 `workdirs: ["C:/src/app"]`。Windows 直接运行 stdio 服务，每个项目索引只允许一个进程持有，查询期间也会持锁。切换客户端前先关闭持锁进程。

`Windows native` 工作流将两个文件保存在名为 `windows-amd64` 的 Actions 构建产物中，供审阅。维护者从包含该工作流的 tag 发布 GitHub Release 时，`release.published` 事件触发 Windows 和 Linux 检查。两者通过后，工作流复核校验和，将两个文件附加到该版本，下载路径见上方脚本。仅推送分支或 tag、开 PR、手动运行工作流都不会上传 Release 资产。

## 配置说明

### 标准 MCP 客户端（Claude Code / Cursor / Gemini CLI / Zed）

在客户端的 MCP 配置中注册 `codegraph-go`，用 `-workdir` 指向项目目录或上层多仓工作区目录：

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

如果使用 **PiG** 或 **Pi** 编程代理，PiG 可直接加载 [`pi-extensions`](https://github.com/dorokuma/pi-extensions) 中的原生模块 `go/codegraph-go`；Node 环境下的 Pi 可运行 [`integrations/pi/install.sh`](integrations/pi/install.sh) 安装客户端脚本（可通过 `PI_EXT_DEST` 自定义目标文件路径）。

### 命令行参数与环境变量

```text
codegraph-go init [root]                      初始化 <root>/.codegraph/codegraph.db 并退出
codegraph-go [-workdir <dir>] [-config <yml>] 启动 MCP stdio 服务（Linux/macOS 默认连接共享守护进程，Windows 为直连模式）
             [-no-sync] [-warm-daemon]        （-warm-daemon 适用于 Linux/macOS，预热后台守护进程后退出）
```

配置文件读取顺序：`-config <path>` > `$CODEGRAPH_CONFIG` > `./codegraph-config.yaml` > `~/.config/codegraph/config.yaml`。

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

`config.yaml` 中的 `workdirs` 同时作为允许索引的根目录白名单。未配置 YAML 时默认仅允许 `$HOME` 下的目录；若要索引 `$HOME` 以外的路径，需先将其加入 `workdirs`。

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `CODEGRAPH_CONFIG` | 未设置 | 未传 `-config` 时使用的 YAML 配置文件路径 |
| `CODEGRAPH_EXCLUDE_DIRS` | 未设置 | 逗号分隔的额外排除目录名、通配符或相对路径（追加在 YAML `exclude_dirs` 之后） |
| `CODEGRAPH_NO_DAEMON` | `0` | Linux 与 macOS 下设为 `1` 时跳过共享守护进程，以单进程直连模式运行（Windows 自动以直连模式运行） |
| `CODEGRAPH_DAEMON_IDLE_TIMEOUT_MS` | `300000` | 守护进程无活跃连接后的自动退出等待毫秒数（`0` 为不自动退出） |
| `CODEGRAPH_INDEX_WORKERS` | `min(8, NumCPU-1)` | 并发建立索引的工作协程数 |
| `CODEGRAPH_MCP_TOKEN` | 未设置 | 可选的本地代理与守护进程连接校验令牌 |
| `CODEGRAPH_LOG_LEVEL` | `info` | 日志输出级别（`debug`、`info`、`warn`、`error`） |
| `DISPATCH_ROLE` / `DISPATCH_READONLY` | 未设置 / `0` | 当 `DISPATCH_READONLY=1`、显式设为非 `worker` 角色，或受管子代理终端未获父进程授予 `worker` 角色时拒绝 `store_fact` 写入（Linux 检查对端进程链，macOS/Windows 仅检查服务进程自身环境变量） |

## 查询动作速查

所有查询都通过调用 `codegraph` 工具并指定 `action` 完成（可传 `projectPath` 定位子项目根目录，支持按目录过滤的动作可传 `path` 限定子目录范围）：

| `action` | 常用参数 | 用途 |
| --- | --- | --- |
| `explore` | `query`, `path`, `max`, `skipCode` | `query` 为空时返回项目结构概览；传入关键词时返回相关核心定义与调用脉络 |
| `search` | `pattern`（必填）, `regex`, `ignore_case`, `glob`, `path` | 默认按原文查找代码文本，`regex=true` 时按正则表达式搜索 |
| `files` | `pattern` / `glob`, `path`, `max` | 按通配符列出工作区文件（宽目录模式下仅列已索引源码文件） |
| `node` | `name`, `file`, `line`, `includeCode`, `offset`, `limit` | 查看指定符号的定义与上下游调用摘要，或按行号读取文件内容 |
| `callers` | `name`（必填）, `file`, `path`, `glob`, `max` | 查找直接调用 `name` 的上游函数和调用位置 |
| `callees` | `name`（必填）, `file`, `path`, `glob`, `max` | 查找 `name` 直接调用的下游函数与方法 |
| `impact` | `name`（必填）, `file`, `depth`（最大 `5`）, `path` | 逐层向上追踪多级调用方，评估修改某个函数的影响范围 |
| `affected` | `files`（必填）, `depth`（默认 `5`，最大 `10`）, `filter` | 根据已修改文件反查受影响的关联测试文件 |
| `communities` | `max`, `minSize`, `projectPath` | 在全项目调用图上按关联紧密程度对符号分组，帮助梳理模块边界 |
| `status` | `path`, `projectPath` | 查看已索引文件/符号/调用边统计、后台重索引队列状态，或检查指定路径是否已入库 |
| `store_fact` | `targetFile`（必填）, `content`（必填）, `targetSymbol`, `supersedes` | 保存绑定到文件或函数的跨会话工程备注（受写入权限保护） |
| `search_facts` | `query`, `targetFile`, `targetSymbol`, `status` | 按关键词、文件名或函数名检索已保存的工程备注 |

```json
{"action": "explore", "query": "authentication middleware"}
{"action": "impact", "name": "ResolveAll", "file": "resolver.go", "depth": 3}
{"action": "affected", "files": ["internal/server/tools.go"]}
```

## 支持的语言与框架

- **Tree-sitter 语法树解析（15 种语言）**：Go (`.go`)、TypeScript (`.ts`, `.tsx`)、JavaScript (`.js`, `.jsx`, `.mjs`, `.cjs`)、Python (`.py`)、Rust (`.rs`)、C (`.c`, `.h`)、C++ (`.cpp`, `.cc`, `.cxx`, `.hpp`, `.hxx`)、Java (`.java`)、Kotlin (`.kt`, `.kts`)、C# (`.cs`)、Scala (`.scala`)、Swift (`.swift`)、Ruby (`.rb`)、PHP (`.php`)、Lua (`.lua`)。
- **单文件组件与结构化解析（9 种语言）**：Vue (`.vue`)、Svelte (`.svelte`)、Astro (`.astro`)、Objective-C (`.m`, `.mm`)、Dart (`.dart`)、Luau (`.luau`)、R (`.r`, `.R`)、Liquid (`.liquid`)、Pascal (`.pas`, `.dpr`, `.dpk`, `.lpr`)。
- **Web 与路由框架识别（19 个框架）**：
  - **Go**：Gin、chi、gorilla/mux、GoFrame
  - **JS / TS**：Express、NestJS、React Router
  - **Python**：Flask、FastAPI、Django
  - **Rust**：Axum、Actix Web、Rocket
  - **其他语言**：Laravel（PHP）、Ruby on Rails（Ruby）、Spring（Java）、ASP.NET（C#）、Vapor（Swift）、Play Framework（Scala）
- **跨语言调用与工作区路径解析**：支持解析 Go `go.mod` 包路径、Rust Cargo 工作区、TypeScript `tsconfig.json` 路径别名，以及 Go CGO、Python C 扩展、React Native / Expo 原生模块与 Swift / Objective-C `@objc` 桥接。

## 开发与检查

通过根目录 [`Makefile`](Makefile) 运行完整的格式检查、静态分析、竞态测试与编译验证：

```bash
go install honnef.co/go/tools/cmd/staticcheck@2026.1
make check
```

版本变更记录见 [CHANGELOG.md](CHANGELOG.md)，开源许可条款见 [LICENSE](LICENSE)。
