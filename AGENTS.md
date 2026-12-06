# AGENTS.md
档位：L2
- 唯一检查：`make check`（`gofmt` / `go vet` / `go test -race` / `go build` / `staticcheck`）
- 架构与依赖：`cmd/` 仅放入口，逻辑在 `internal/`；SQLite 仅用 `modernc.org/sqlite`
- 单工具契约：仅暴露 `codegraph(action=...)`，勿破坏兼容
- 变更记录：功能改动记入 `CHANGELOG.md` `[Unreleased]`
