# go-impact

基于 Go AST 与类型系统的**符号级增量影响分析 CLI**，用于在大型 Go 仓库与 Monorepo 中精准圈定受本次 Git 变更影响的格式化文件、Lint 包、下游枚举 `exhaustive` 补查包以及单元测试包。

## 特性

- **符号级精确传播**：对比 Git 基准版本（默认 `HEAD`，含暂存、未暂存与未跟踪文件），按函数、方法、类型、接口、字段、常量与 `init` 副作用构建引用图，避免全量慢跑也避免粗粒度目录 diff 漏测调用方。
- **下游新增枚举漏判检查**：`--mode=lint-downstream` + `--mode=lint-report` 配合 `golangci-lint --enable-only=exhaustive`，自动拦截新增枚举值在下游 `switch`/`map` 里的遗漏。
- **原生支持 Monorepo 子目录与未首次提交仓库**：通过 `git diff --relative` 与 `git rev-parse --show-prefix` 自动处理模块位于仓库子目录（如 `backend/`）的场景，在全新未产生首个 commit 的仓库下同样正常工作。
- **结果缓存**：一次完整分析同时算出 `test` / `lint-downstream` / `changed-pkgs` / `lint-report` 所需结果，按输入指纹缓存；同一工作区状态下后续模式直接命中。
- **零重依赖**：仅依赖标准库与 `golang.org/x/tools`。

## 推荐接入方式

### 方式一：`Makefile` 按版本自动安装钩子（推荐，零污染 `go.mod`）

在业务仓 `Makefile` 中按 Go 版本与工具版本号缓存二进制至 `.cache/tools/`（首次运行或升级版本号/Go 工具链时自动编译安装，后续 0ms 直接调用，需 Go 1.26+）：

```makefile
GO_VERSION        := $(shell go env GOVERSION)
TOOLS_DIR         := $(CURDIR)/.cache/tools/$(GO_VERSION)
GO_IMPACT_VERSION := v0.2.0
GO_IMPACT_BIN     := $(TOOLS_DIR)/go-impact-$(GO_IMPACT_VERSION)

$(GO_IMPACT_BIN):
	@mkdir -p $(TOOLS_DIR)
	@tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	GOBIN="$$tmp" go install github.com/StrangeYear/go-impact@$(GO_IMPACT_VERSION) && \
	mv "$$tmp/go-impact" $@

test: $(GO_IMPACT_BIN)
	@pkgs="$$( "$(GO_IMPACT_BIN)" --root . --mode=test )"; \
	[ -n "$$pkgs" ] && go test -race -count=1 $$pkgs || echo "No changed Go packages to test."
```

### 方式二：直接安装或命令行调用

```bash
go install github.com/StrangeYear/go-impact@v0.2.0

go-impact --root . --mode=fmt
go-impact --root . --mode=test
go-impact --root . --mode=lint
go-impact --root . --mode=lint-downstream
```

## 支持的 `--mode`

| 模式 | 输出内容 |
| --- | --- |
| `test` | 受本次变更影响的测试包列表（自动跳过无 `*_test.go` 的包，可用 `--include-non-test` 包含） |
| `lint` | 直接改动的 Go 包列表（供 `golangci-lint run --new-from-rev=HEAD`） |
| `lint-downstream` | 受改动符号影响的下游包列表（供补查编译错误与新增枚举 `exhaustive`） |
| `lint-report` | 过滤 `--lint-json` 输出，仅保留由本次新增枚举引起的 `exhaustive` 问题 |
| `lint-conventions` | 受影响的目录列表 |
| `fmt` | 本次变动的 Go 源文件相对路径列表 |
| `changed-pkgs` | 直接改动的包路径列表 |

## 常用参数

| 参数 | 说明 |
| --- | --- |
| `--base` | 对比的 Git 基准版本，默认 `HEAD` |
| `--cache-dir` | 分析结果缓存目录，默认 `<用户缓存目录>/go-impact`（macOS 为 `~/Library/Caches/go-impact`） |
| `--no-cache` | 不读不写缓存，总是重新分析 |
| `--timing` | 向 stderr 输出各分析阶段耗时 |
| `--verbose` | 向 stderr 输出每个包被选中的原因（总是重新分析，不读缓存） |

缓存指纹覆盖 go-impact 二进制、Go 环境（`GOVERSION`/`GOOS`/`GOARCH`/`GOFLAGS`/`CGO_ENABLED` 等）、基准提交、仓库内全部 Go 源文件与 `go.mod`/`go.sum`/`go.work`/`.testignore` 内容以及改动文件内容，任一变化都会重新分析；超过 72 小时未使用的条目在写入时清理。

## 验证

```bash
make vet
make test
make build
```
