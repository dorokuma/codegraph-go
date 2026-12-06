# AGENTS.md
档位：L2
- 唯一检查：`make check`（`gofmt` / `go vet` / `go test -race` / `go build` / `staticcheck`）
- 架构与依赖：`cmd/` 仅放入口，逻辑在 `internal/`；SQLite 仅用 `modernc.org/sqlite`
- CGO 例外：`smacker/go-tree-sitter` 为唯一 CGO 例外，禁将 `CGO_ENABLED=0` 当默认
- 单工具契约：仅暴露 `codegraph(action=...)`，勿破坏兼容
- 变更记录：功能改动记入 `CHANGELOG.md` `[Unreleased]`

## Release
- 版本与记录：SemVer（`vX.Y.Z`），同提交同步 `CHANGELOG.md` 与版本元数据，工作树须干净且门禁全绿（纯文档且无可分发产物时可免升版）。
- 发布顺序：推送目标分支 → `git tag -a vX.Y.Z -m "vX.Y.Z"` → 推 Tag → 非草稿 GitHub Release（附产物）→ 再发分发渠道。
- 不可变与验收：Tag 不可变且禁 force push；发布后以 `git ls-remote --tags origin refs/tags/vX.Y.Z` 与 `gh release view vX.Y.Z` 验收。
- 例外声明：仅文档且无可分发产物或停更仓库，须在规则或说明中显式写明不发新版本。
