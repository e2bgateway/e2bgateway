# 审计事件与可插拔 Sink 设计草案

**Issue**: [#111](https://github.com/e2bgateway/e2bgateway/issues/111) — 审计日志增强
**Date**: 2026-12-01
**Priority**: P1
**Approach**: 标准事件、注册式扩展、各 sink 独立有界队列与后台批量写入
**Status**: 开发草案；未决范围见第 10 节
**Baseline**: origin/main `a3c6e43ff2594fd481c9b3376803324991c39cc5`

## 1. Problem Statement

当前 `internal/server/middleware/middleware.go` 的 AuditLog 在请求结束后直接记录日志，没有标准事件、独立输出端或投递队列。它位于 Auth、RateLimit 之后，无法观察提前拒绝的请求。仅按 HTTP 方法判断写操作，也无法区分 ConnectRPC 的读取与写入。

作者在 [2026-11-26 评论](https://github.com/e2bgateway/e2bgateway/issues/111#issuecomment-7181112455)明确要求：sink 各自拥有 enabled 开关、允许同时启用、支持插件扩展。评论示例包含 stdout、file、otlp，正文另要求 webhook；OTLP 是否替代 webhook 尚无明确说明。

## 2. Design Goals

- 标准化审计事件，通过租户、资源 ID、请求 ID 关联网关操作。
- 默认 stdout；sink 配置采用名称映射，每个 sink 独立启停，多 sink 广播同一事件。
- 请求路径不执行 sink I/O，也不等待队列容量；满队列采用 drop-oldest 并计数。
- sink 故障独立，写入超时、重试和关闭有界。
- 覆盖控制面变更操作和经过网关的数据面 exec、文件变更，默认不采样丢弃。
- 本次不提供数据库、历史查询 API、持久化任务队列、全局顺序或防篡改保证。直接连接后端而未经过网关的行为、后端自主销毁等事件不在采集范围。

## 3. Architecture

### 3.1 Interface changes

公共扩展契约放入 `pkg/audit`，避免外部实现因 Go internal 限制无法导入。队列、worker 和内置 sink 留在 `internal/audit`。

```go
type Sink interface {
    Write(ctx context.Context, events []Event) error
    Close(ctx context.Context) error
}
```

采用实例级 Registry 注册名称和工厂，工厂接收启动 context 与 sink 选项。Server 允许注入注册表，内置工厂在组装层显式注册；未知的已启用 sink、重复注册均报配置错误。首期支持编译期注册扩展，不实现动态共享库加载或外部插件进程。

配置层使用 `map[string]SinkConfig`，每项包含 Enabled 和插件选项；内置工厂校验自身选项，避免核心配置依赖全部插件。解析选项时兼容 Viper 小写键，工厂初始化失败时关闭此前已创建的 sink。

### 3.2 Adapter behavior

不扩展 SandboxAdapter。实际执行成功的 handler 或路由解析点补充 backend、resource_id、action 等元数据；创建请求的资源 ID 来自创建结果，不能只依赖 URL。不同路径别名映射到相同动作，避免事件名称随 API 前缀变化。

### 3.3 Data flow

```text
请求 → 审计记录器 → Recovery → CORS/Auth/RateLimit → handler 或 envd proxy
          ↑                                     │
          └──────── 请求级元数据补充 ────────────┘
          │
          └→ 脱敏、采样、不可变事件 → 广播
                                      ├→ stdout 队列 → worker → stdout
                                      ├→ file 队列   → worker → 文件
                                      └→ 远程队列   → worker → webhook / OTLP
```

在鉴权前建立请求级元数据容器，鉴权成功后显式补充身份，避免外层中间件无法读取下游派生 context 的问题。审计包装 Recovery，才能观察恢复后的 500；保持 Metrics 现有语义，并测试 ResponseWriter 的 Unwrap、Flush、Upgrade 和中断行为。

每个 sink 一个有界环形队列与 worker。入队仅做短临界区操作，不执行 I/O、不等待容量；满时原子移除最旧事件并加入新事件。广播前完成采样，保证多个 sink 看到同一采样决策。事件字段不暴露共享可变 map/slice，sink 不得修改输入。

达到 batchSize 或 flushInterval 后批量写入。重试由一个明确的层负责，避免 exporter 与 worker 重试倍增；当前批次也受 batchSize 和字节上限约束。每个 sink 的工作 context 独立于 HTTP 请求取消，超时后有限重试，耗尽后计数丢弃。重试保留 event_id，接收方可去重，不承诺全局有序。

Server.New 创建资源时注册失败清理。正常关闭先排空 HTTP 请求，再停止审计接收，使用独立的限时预算排空 sink 并 Close；HTTP 排空超时后迟到的事件应安全拒绝并计数，不得向已关闭 channel 写入。自定义 sink 必须遵守 context；无法强制终止忽略取消的插件，需在契约中说明。

## 4. API Surface

不新增 HTTP API。事件 schema 包含：schema_version、event_id、timestamp（UTC）、request_id、tenant、api_key_id（脱敏）、method、path、resource_type、resource_id、action、backend、status、latency_ms、source_ip、user_agent、outcome。

- api_key_id 仅使用认证身份中的标识并统一脱敏，不从原始 key 截取。
- request_id 使用 chi context 中的请求 ID，不仅从请求头读取。
- status 表示 HTTP 结果；outcome 区分成功、失败、传输中断。HTTP 200 不代表后台任务完成。
- 对无法解析的身份或资源保持空值，不推断伪造身份。
- webhook 建议请求体为 `{ "schema_version": "1", "events": [...] }`，2xx 成功；网络错误、429、可恢复 5xx 有限重试，其他 4xx 不重试。限制响应读取大小，不自动跟随重定向。
- OTLP 使用 Logs 信号映射事件字段，不能用现有 trace exporter 代替日志导出。

## 5. Configuration

以下为配置与默认参数。本次交付 stdout、file、webhook；按 2026-12-02 范围确认，OTLP 不纳入本次修改，可通过插件契约后续扩展。

```yaml
audit:
  enabled: true
  sampleRate: 1.0
  queueSize: 4096             # 每个已启用 sink 的待处理容量
  batchSize: 100
  flushInterval: 1s
  writeTimeout: 5s
  shutdownTimeout: 5s
  sinks:
    stdout:
      enabled: true
    file:
      enabled: false
      path: /var/log/e2bgateway/audit.jsonl
      maxSizeMB: 100
      maxBackups: 5
    webhook:
      enabled: false
      url: https://audit.example.com/events
      maxRetries: 3
    otlp:
      enabled: false
      endpoint: http://collector:4317
```

显式关闭所有 sink 时视为无输出并启动告警，不偷偷启用 stdout。新 audit 配置存在时优先于旧 observability.logging.auditLog；新配置缺省时由旧字段映射全局开关并默认 stdout。配置解析须保留“未设置”和“显式 false/0”的区别，尤其 sampleRate=0 不得被默认值覆盖。最终默认行为以现有配置加载与测试为基线，不因新增示例擅自改变。

校验采样范围、正容量、batchSize 不大于 queueSize、时间预算、file 路径与轮转参数、远程 URL 和插件选项。无效配置在启动时失败；远程服务暂时不可达不作为启动探测失败条件。支持 E2BGW_ 环境变量，明确验证嵌套配置覆盖。修改配置后重启生效。

## 6. Security Considerations

事件使用白名单字段，不读取或记录凭证、env 值、请求/响应 body、代码、文件内容与执行输出。URL 排除查询参数；path、user_agent 等字段限长并使用 JSON 编码，文件路径按审计策略脱敏。不得为提取字段缓冲 ConnectRPC 或上传流。

webhook 和 OTLP 地址只允许管理员配置。校验协议并默认验证 TLS；凭证不出现在错误日志和指标中。JSONL 文件限制权限，每个实例写独立文件，使用成熟的轮转组件而非多进程共享轮转。防篡改和不可变留存由专用外部存储承担。

## 7. Observability

接入 `internal/metrics`，沿用配置的指标前缀。建议提供 audit_events_total、audit_dropped_total{sink,reason}、audit_sink_errors_total{sink}、audit_queue_depth{sink} 和 audit_write_duration_seconds{sink}。区分 queue_full、retry_exhausted、shutdown_timeout、closed 等原因；采样跳过单独计数，不伪装为投递失败。

标签仅使用有限的 sink 名称、动作与原因，不使用租户、资源 ID、URL 等高基数字段。故障日志限频并走普通诊断日志，避免递归审计。各 sink 独立核算成功与丢失。

## 8. Testing Strategy

- 契约与并发：插件注册、配置优先级、采样边界、并发 drop-oldest、批量定时刷新、事件不可变性、幂等关闭、初始化失败清理。
- 故障隔离：阻塞/失败远程 sink 时请求和 stdout/file 仍前进；有限重试、去重 ID、关闭超时有明确断言。
- 输出：stdout JSON、文件轮转与满盘错误、httptest webhook 的状态码/超时/批次；若交付 OTLP，则本地 collector stub 验证 Logs 请求。
- 集成：mock 后端创建/执行/写文件/销毁关联；鉴权与限流拒绝、恢复后的 panic、流中断、数据面方法分类及敏感信息过滤。
- E2E：现有 e2e harness 验证生命周期事件与 webhook 故障不影响业务；所有 Go 测试使用 -race。

## 9. Migration / Rollout

先兼容旧开关，再提供新配置示例与 `docs/guides/audit.md`。部署文档说明文件挂载、每副本队列内存上限、配置重启和远程接收端去重方式。sampleRate=1 且无队列溢出/sink 故障时，外部输出可关联一次网关生命周期操作；进程崩溃和 drop-oldest 允许丢失，不声称绝对完整。

## 10. Open Questions

1. **OTLP 与 webhook 的交付关系**：作者示例新增 OTLP 但未撤销正文 webhook。建议保留正文三种交付要求，OTLP 是否本次追加由 issue 作者在 sink 实现前明确。
2. **数据面粒度**：建议每次 exec/文件变更一条摘要，流结束时记录结果，不记录正文或分片；由 issue 作者在数据面接入前确认。长任务开始事件与后端完成事件另行定义。
3. **插件形态**：建议公共 Go 接口和编译期工厂注册；若要求动态加载，应作为扩展范围重新评估。
4. **防篡改与查询**：建议本次仅标准化输出与关联字段；若验收要求内置查询或不可丢失、防篡改，需先扩展设计。上述问题记录为范围决策，不阻塞公共契约、队列和 stdout 开发。
