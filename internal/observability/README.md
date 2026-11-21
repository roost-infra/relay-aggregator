# observability

状态：**已实现。** 字段白名单 JSON 日志与进程内 Prometheus 文本指标。没有日志后端、追踪导出器、持久化或仪表盘。

## 职责

提供日志与指标写入接口，并强制执行基数和脱敏约束：调用方无法追加任意属性，指标标签不使用 `subject_ref`、`request_id`、`attempt_id`、模型原始字符串或错误正文。

## 已实现范围

| 文件 | 内容 |
| --- | --- |
| `observability.go` | 契约：`Level`、`Fields`、`Logger`、`Metrics`、`Options`、`Registry` 接口。 |
| `logger.go` | `NewLogger`、`NewNopLogger`，一行一条 JSON 对象。 |
| `registry.go` | `NewRegistry`、`NewNopMetrics`，`Handler()` 输出 Prometheus 文本格式。 |

### JSON 日志

- 每条记录写一行 JSON（末尾 `\n`），字段为固定信封 `ts`、`level`、`msg` 加 `Fields` 内的白名单字段。接口不接受 map/list 形式的任意属性，因此 prompt、响应正文、下游 Key、上游 Key、原始 `Authorization` 没有写入路径。
- `Fields` 零值省略：空字符串与 0 数字不输出。`AmountMinor` 是 `*int64`：`nil`（成本未知）不输出 `cost_minor`，**绝不写成 0**；非 nil 的 0（已知零成本，例如所有尝试都停在连接前）会输出 `cost_minor: 0`。其它字段的输出键：`request_id`、`attempt_id`、`subject_ref`、`model`、`upstream_id`、`strategy`、`status`、`phase`、`result`、`error_code`、`currency`、`config_version`、`cost_status`、`http_status`、`latency_ms`、`input_tokens`、`output_tokens`、`cache_read_tokens`、`cache_write_tokens`。
- 级别：`debug`、`info`、`warn`、`error`；`Options.MinLevel` 之下的记录直接丢弃（默认 0，即 debug 全开）。
- `Options.Writer` 为 nil 时写 `io.Discard`，`Options.Now` 为 nil 时用 `time.Now`（UTC、RFC 3339 纳秒）。内部互斥锁保证多 goroutine 共用同一个 writer 时记录不交错。
- `NewNopLogger()` 丢弃所有记录。

示例（字段值仅示意）：

```json
{"level":"info","msg":"settled","request_id":"...","upstream_id":"upstream-a","strategy":"cheapest","status":"settled","cost_status":"known","cost_minor":2400,"ts":"2026-11-16T04:00:00.123456789Z"}
```

### 指标

指标名、标签与 `docs/observability.md` 一致，手写 exposition，不引入 Prometheus 客户端：

| 指标 | 类型 | 标签 |
| --- | --- | --- |
| `relay_route_decisions_total` | counter | `strategy`、`result` |
| `relay_upstream_requests_total` | counter | `upstream_id`、`status_class` |
| `relay_upstream_latency_seconds` | histogram | `upstream_id` |
| `relay_billing_outbox_pending` | gauge | 无 |
| `relay_reconciliation_pending` | gauge | 无 |
| `relay_platform_calls_total` | counter | `op`、`result` |

- 直方图桶固定为 `0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10` 秒，另有 `+Inf`；输出 `_bucket`（累计值）、`_sum`、`_count`。负值、`NaN`、`Inf` 延迟被丢弃，避免产生非法 exposition。
- 标签值做小集合限制：`strategy` 只保留 `cheapest|priority|latency-aware`；`status_class` 只保留 `ok|2xx|3xx|4xx|5xx|timeout|pre_connect|error|redirect|probe_ok|probe_error`；选路 `result`、`upstream_id`、平台调用 `op`/`result` 只保留长度 ≤ 64、字符集为 `[A-Za-z0-9._-]` 的值（它们只来自 router/gateway/billing 的代码常量，是有限枚举）。其余值统一归入 `other`，因此用户填写的模型名、错误正文、URL、`request_id` 等不会成为标签；`upstream_id` 来自配置，数量有限。
- `Handler()` 返回 `text/plain; version=0.0.4; charset=utf-8` 的 exposition；只接受 `GET`/`HEAD`，其它方法返回 405。空的 registry 也会输出各指标的 `# HELP`/`# TYPE`，两个 gauge 从 0 开始。
- 并发安全：读写用 `sync.RWMutex` 保护；同一进程内可被多个 goroutine 并发更新和抓取。
- `NewNopMetrics()` 丢弃所有观测。

### 组合根用法

```go
logger := observability.NewLogger(observability.Options{
    Writer:   os.Stdout,
    MinLevel: observability.LevelInfo,
})
metrics := observability.NewRegistry()
http.Handle("/metrics", metrics.Handler()) // 仅绑定回环监听器
```

`server.metrics_listen` 为空表示不启动指标端点；非空时由组合根在回环地址上单独监听（配置校验会拒绝非回环地址）。

## 不负责

- 选路、扣费、决定 fail closed；本包只接收已分类好的字段与结果。
- 日志轮转、保留期、集中采集、追踪导出（trace 载体是组合根生成的 `X-Request-Id`，本包不导出 span）。
- 指标持久化、Prometheus 服务发现、仪表盘与告警规则。指标端点的鉴权/网络隔离由部署与组合根负责。
- `subject_ref` 是否需要在日志里再哈希仍是待核实项（见 `docs/open-questions.md`）。

## 依赖方向

只依赖标准库，不依赖其他内部包，避免观测反向引用业务实现。

## 测试

```bash
gofmt -l internal/observability
go vet ./internal/observability/...
go test -race ./internal/observability/...
```

覆盖：字段白名单（canary 不能成为 JSON key）、零值省略、`nil AmountMinor` 不输出、已知零成本输出 0、级别过滤、日志并发不交错、指标 exposition 名称/标签/桶/`+Inf`/gauge 文本格式、未知标签值归 `other`、禁止标签不出现、Handler 方法与并发计数安全（`-race`）。

## 相关文档

- [可观测性设计](../../docs/observability.md)
- [安全](../../docs/security.md)
- [模块](../../docs/modules.md)
