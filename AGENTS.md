# AGENTS.md — go-cnb

CNB (cnb.cool) OpenAPI 的 Go SDK。纯标准库，零依赖。Go 1.22+。

## 结构

- `*_gen.go` — **生成文件，勿手改**。由 `python3 internal/gen/generate.py` 从 `internal/gen/swagger.json`（官方 https://api.cnb.cool/swagger.json 快照）生成：
  - `client_gen.go`: Client 结构体 + 全部 Service + initServices
  - `<service>_gen.go`: 259 个 API 方法（31 个服务）
  - `options_gen.go`: 查询参数 Options / 内联请求体
  - `models_*_gen.go`: 318 个数据模型；`enums_gen.go`: 14 个枚举
- 手写文件：`cnb.go`（NewClient/NewRequest/Do）、`errors.go`（ErrorResponse + 哨兵错误）、`retry.go`（重试策略/Retry-After）、`hooks.go`（可观测钩子）、`ratelimit.go`（令牌桶）、`etag.go`（ETag 条件缓存）、`params.go`（addQuery）、`pagination.go`（ListOptions/EachPage）、`util.go`（Ptr/escapePath）及测试

## 约定

- 模块路径 `github.com/zy84338719/go-cnb.cool`（GitHub: https://github.com/zy84338719/go-cnb.cool ），包名 `cnb`，导入需别名
- 请求体/查询参数字段：指针 + omitempty；响应模型：值字段（请求可达的 dto 例外，为指针风格）
- Issue/PR 的 `number` 是 **string**（API 如此定义）
- 无 schema 的下载接口返回 `*Response`，body 已缓冲: `resp.Body` 读一次, `resp.BodyBytes()` 多次取；SSE 流式响应例外（`resp.Streaming()`，不缓冲）
- 错误用标准库语义：`errors.As` 取 `*ErrorResponse`，`errors.Is` 判 `ErrNotFound` 等哨兵；错误文案按 rune 截断
- 重试遵循幂等边界：429/502/503/504 全方法；500/408/网络错误仅幂等方法；`Retry-After` 支持秒与 HTTP-date
- ETag 条件缓存仅处理 GET 200+ETag，缓存条目不可变（指针替换而非原地改），304 重放为 200 形响应
- 新增 Client 配置字段必须同步改 `internal/gen/generate.py` 的 Client 模板并重跑生成器（否则 CI generator-check 红）
- 不引入 oekit 依赖：`github.com/oekit/pkg` 最新版要求 Go 1.26，会破坏本项目的 Go 1.22+/零依赖承诺；只借鉴其 `httpjson`/`concurrency/retry` 的调用纪律（重试分类、Retry-After、UTF-8 安全截断、限容读体）
- 更新 API 覆盖：重新下载 swagger.json → 放入 internal/gen/ → 跑生成器 → `go build ./... && go test ./...`

## 命令

```bash
go build ./... && go vet ./... && go test ./...
python3 internal/gen/generate.py   # 重新生成
go run ./examples/basic            # 需要 CNB_TOKEN 环境变量
```

## CI

`.github/workflows/ci.yml`：push/PR 触发
- **lint**：golangci-lint (默认集: errcheck/govet/staticcheck/ineffassign/unused)
- **test**：Go 1.22.x / stable 矩阵跑 gofmt 检查 + build + vet + test
- **generator-check**：重跑生成器并 `git diff --exit-code` 校验 `*_gen.go` 与 spec 同步

本地改完跑：`golangci-lint run ./... && go test -race ./...`
改生成器或 spec 后必须重新生成并一并提交，否则 generator-check 会红。
