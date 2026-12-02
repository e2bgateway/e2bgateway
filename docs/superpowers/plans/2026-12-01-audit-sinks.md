# 审计事件与可插拔 Sink — 开发计划

**Spec**: [设计草案](../specs/2026-12-01-audit-sinks-design.md)
**Issue**: [#111](https://github.com/e2bgateway/e2bgateway/issues/111)
**Date**: 2026-12-01
**Branch**: `feat/111-audit-sinks`
**Base**: `origin/main` @ `a3c6e43ff2594fd481c9b3376803324991c39cc5`

## Overview

按作者要求提供名称映射配置、sink 独立 enabled、多输出并行投递与插件扩展。请求侧生成白名单审计事件，各 sink 通过进程内独立有界队列批量输出。先交付通用能力和 stdout，再接入文件、webhook 与数据面；OTLP 的交付范围在实现前根据作者意见确定。当前分支先落设计与计划，后续按以下阶段开发。

## Phase 1: Foundation

1. 新增 `pkg/audit`：Event、Sink、Factory/Registry 扩展契约与 schema 版本；确定插件选项解析和注册表注入方式。
2. 修改 `internal/config/config.go` 并增加 audit 配置解析/校验文件：名称映射、全局开关、独立 enabled、批次与容量、旧字段兼容。核对 Viper 默认值、IsSet 和 E2BGW_ 嵌套覆盖语义。
3. 新增 `internal/audit`：manager、并发安全环形队列、worker、统一超时与重试预算、关闭与失败清理。广播前采样，每个 sink 独立容量。
4. 实现 stdout sink，允许测试注入 writer。
5. 验证配置 false/0 不被默认值吞掉、并发 drop-oldest 正确、达到批次/时间条件输出、慢 sink 隔离、关闭无竞态。

## Phase 2: Sink Implementation

1. 实现 JSONL 文件 sink；评估现有依赖并采用成熟轮转组件，定义权限、轮转大小、备份数量、每实例路径和写入错误处理。
2. 实现 webhook：批次 envelope、超时、有限重试、429 Retry-After 上限、响应体上限、禁止自动重定向、认证信息脱敏。避免 HTTP client 与 worker 双重重试。
3. OTLP 如纳入本次，添加 Logs exporter，独立于现有 observability traces/metrics 的开关、端点及生命周期；验证 endpoint 的协议与 TLS 语义。
4. 使用临时目录、httptest 和本地 collector stub 验证实际输出、轮转、错误分类、重复事件 ID 和故障隔离。

## Phase 3: HTTP and Data Plane Integration

1. `internal/server/http.go`：Server 拥有审计 manager；初始化失败清理；HTTP drain 后限时排空；注入自定义 registry 支持插件和测试。
2. `internal/server/middleware/middleware.go`：将直接 logger.Info 改为事件收集，调整顺序以观察鉴权/限流拒绝和恢复后的 500。建立请求级共享元数据容器，鉴权后显式补充身份。
3. `internal/api/v1/`：维护控制面动作与资源映射；创建成功后补充真实 ID、实际 backend；root、v2、legacy 别名统一命名。
4. `internal/server/envd_proxy.go`：按 ConnectRPC 方法及文件路由识别写操作；只采摘要，不读取/缓冲流；补充 sandbox、backend、结果和中断状态。
5. 遵循现有 `internal/httpresponse.Abort` 与 ResponseWriter.Unwrap 契约；验证 HTTP 流、WebSocket 升级和失败时不追加 JSON、不重复审计。
6. 增加 mock 集成与 `test/e2e/` 验证：生命周期关联、拒绝请求、敏感字段过滤、远程 sink 不可用时业务成功。

## Phase 4: Metrics and Documentation

1. `internal/metrics` 增加队列深度、写入延迟、失败、采样和丢弃指标；限制标签基数；验证 disabled 模式无额外工作。
2. 更新 `configs/e2bgateway-example.yaml`、默认配置说明和 Helm 暴露的配置示例（按实际模板结构接入）。
3. 新增 `docs/guides/audit.md`：开关、多 sink、插件实现、文件留存、webhook 接收协议、重复/丢失语义、故障指标、配置迁移。
4. 更新 `AGENTS.md` 与相关 README。此次没有新增 HTTP API，OpenAPI 仅在发现实际接口描述变化时更新。

## Verification

阶段内运行受影响包测试并始终使用 `-race`；功能完成后执行完整单元测试、vet 和仓库 lint。E2E 使用实际 harness 要求启动 mock gateway/接收端，不把构建或跳过当作 E2E 通过。

```bash
go test -race ./pkg/audit/... ./internal/audit/... ./internal/config/...
go test -race ./internal/server/... ./internal/api/v1/... ./internal/auth/... ./internal/metrics/...
go test -race ./...
go vet ./...
make lint
make test-e2e
```

如当前 Windows 环境缺少 race 所需 C 工具链或 make/lint，明确记录阻塞与未执行检查，在可用 CI/Linux 环境补齐，不宣称已验证。

## Checklist

- [ ] OTLP/webhook 范围、数据面摘要粒度及插件形态达成一致
- [ ] 配置兼容和显式 false/0 有测试
- [ ] 注册契约、独立队列、批量输出与关闭完成
- [ ] stdout、文件与 webhook 完成；OTLP 按确认范围处理
- [ ] 全部控制面写路由与经过代理的数据面写操作有映射
- [ ] 不修改 SandboxAdapter 接口；各后端经公共路由验证
- [ ] 鉴权拒绝、限流、panic、流中断和创建结果资源 ID 可审计
- [ ] 敏感内容不进入事件，remote sink 故障不影响业务
- [ ] 指标覆盖丢失原因，重试和队列有界
- [ ] 受影响测试、全量 -race、vet、lint 通过
- [ ] E2E 生命周期及 webhook 故障验证通过
- [ ] 文档、配置示例与 AGENTS.md 更新

## Implementation status (2026-12-01)

Implemented the public Event/Sink/Registry contract, independent enabled sinks,
bounded per-sink queues, batch workers, stdout, lumberjack file rotation,
webhook transient retries, request metadata and proxy summaries, Prometheus
instruments, configuration migration, and the audit guide. OTLP is explicitly
outside this PR's scope, as confirmed during final review on 2026-12-02.

Validation: `go test ./...` passed for all packages.
`go vet ./...` passed. golangci-lint v2.15.0 with
`run --new-from-rev=HEAD ./...` reported zero issues. Formatting uses gofumpt
and the repository's gci sections. Added E2E tests run with the mock backend.

Race verification remains outstanding: this Windows environment has
CGO_ENABLED=0 and no GCC/Clang; attempts to obtain a Go container failed due to
registry network errors. Run `go test -race ./...` in CI or a suitable Linux
environment before merging. Kind backend E2E was not run.

Current boundaries: JSONL/webhook delivery is best effort; webhook does not
implement authentication headers or Retry-After scheduling. No built-in query
API, durable event queue, global ordering or tamper protection is provided.

## Final verification (2026-12-02)

- Full `go test ./...` and `go vet ./...` passed after the command-error and
  audit-outcome fixes.
- golangci-lint v2.15.0 `run --new-from-rev=HEAD ./...`: zero issues.
  The default module proxy timed out; retry with goproxy.cn succeeded.
- `python -u hack/audit-smoke.py --output-dir ./tmp/audit-tests` passed:
  matching event IDs across three sinks, lifecycle, auth rejection, redaction,
  webhook 503 isolation, queue overflow, disabled audit and zero sampling.
  Artifacts: `tmp/audit-tests/audit-smoke-muw7dk_7`.
- Real OpenSandbox create/command/write/delete passed with a 15-second startup
  delay. Command exit code and expected output were checked. The user also
  verified all four webhook events returned HTTP 200; the kill event ID
  `098cdbd3753f73d14cad825879e20d35` matched stdout, JSONL and webhook.
- The startup delay diagnoses the runtime readiness window; automatic execd
  readiness waiting is not implemented by this audit change.
- Race execution was attempted again and failed before tests started:
  `go: -race requires cgo`. No C compiler is available; CI/Linux race validation
  and Kind backend E2E remain outstanding.
- Diff review removed an unrelated HTTPS initialization condition change.
  Some files listed by git status have no textual diff (line-ending only).
  The user's local OpenSandbox configuration remains untracked.

### Race verification follow-up (2026-12-02)

The race blocker is resolved. MSYS2 GCC 16.2.0 is now available. Explicitly
setting CGO, CC and the compiler DLL search path allowed both the uncached
audit-core run and the full repository race run to pass without race reports:

```powershell
$env:CGO_ENABLED = '1'
$env:CC = 'C:\msys64\ucrt64\bin\gcc.exe'
$env:PATH = 'C:\msys64\ucrt64\bin;' + $env:PATH
go test -race ./pkg/audit/... ./internal/audit/... -count=1
go test -race ./...
```

The full run reused successful race-test cache entries where applicable.
Kind backend E2E remains unexecuted.
