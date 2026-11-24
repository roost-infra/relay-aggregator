# billing

状态：**已实现，但只对着模拟平台契约验证过。** 现有平台没有真实接口，本包的路径、字段、错误码全部来自 [integration-contract.md](../../docs/integration-contract.md) 的提案。「模拟通过」不等于「生产可用」。

本包是现有积分平台的适配层：鉴权结果映射、reserve、settle、release、按键查询未知操作，以及与请求状态同事务的 outbox。本地不保存余额主账，余额以平台响应为准。

## 文件

| 文件 | 内容 |
| --- | --- |
| `types.go` | 共享契约（Lead 维护）：`PlatformError`、`PlatformClient`、`Service`、`Plan` 等。本包只填了 `IsKind` 的实现，签名未改 |
| `keys.go` | 幂等键：`reserve:{request_id}`、`settle:{request_id}`、`release:{request_id}`、`adjust:{request_id}:{seq}` |
| `platform_http.go` | stdlib `net/http` 平台客户端：五个调用、超时、严格解析、`*PlatformError` 映射 |
| `service.go` | `NewService` 与 `Authorize/Reserve/Settle/Release/Reconcile/PendingCounts` |
| `outbox.go` | `ProcessOutbox` 工作器：成功 ack、业务拒绝转对账、网络错误指数退避 |
| `*_test.go` | 内存 Store + fake `PlatformClient`；金额、未知用量、幂等、并发、崩溃恢复、HTTP 映射 |

依赖方向：`billing` 导入 `usage`、`pricing`、`config`、`clock`、`id`、`observability`；不导入 `router`/`gateway`/`mock`，`usage` 也不反向依赖本包。

## 构造函数（cmd 接线用）

```go
func NewPlatformClient(cfg config.PlatformConfig, opts ...PlatformClientOption) (*HTTPPlatformClient, error)
func WithPlatformLogger(observability.Logger) PlatformClientOption
func WithPlatformMetrics(observability.Metrics) PlatformClientOption
func WithPlatformHTTPClient(*http.Client) PlatformClientOption

type ServiceDeps struct {
    Store    usage.Store          // 必填
    Platform PlatformClient       // 必填
    Clock    clock.Clock          // 可空，默认 clock.Real
    Logger   observability.Logger // 可空，默认丢弃
    Metrics  observability.Metrics// 可空，默认丢弃
    ReservationTTL time.Duration  // 建议 cfg.Billing.ReservationTTL，<=0 用 15m
    OutboxRetryBase time.Duration // 建议 routing.backoff_initial，<=0 用 1s
    OutboxRetryMax  time.Duration // 建议 routing.backoff_max，<=0 用 60s
}
func NewService(deps ServiceDeps) (Service, error)
```

`NewService` 不做 I/O、不启动 goroutine：outbox 工作循环由调用方（cmd/gateway）负责。没有待处理行时 `ProcessOutbox` 返回 `(0, ErrOutboxDrained)`，调用方可据此区分「空闲」和「处理了 0 行」。Release 发现已有送出过的 attempt 时返回 `ErrAttemptAlreadySent`。

## 平台 wire 契约（提案）

- `introspect`：`POST {base}{paths.introspect}`，体 `{"api_key":...}`；`200 {"subject_ref","balance_minor","currency","as_of"}`。
- `reserve`：`POST {base}{paths.reserve}`，体 `{"request_id","idempotency_key","subject_ref","amount_minor","currency","ttl_seconds","reason"}`；`200 {"reservation_id","expires_at","amount_minor"}`。同一幂等键返回首次结果；键相同金额/币种不同应由平台返回 409。
- `settle`：`POST {base}{paths.settle}`（替换 `{reservation_id}`），体 `{"settlement_id","idempotency_key","amount_minor","currency","usage_status"}`；`200 {"status":"settled","amount_minor"}`。
- `release`：`POST {base}{paths.release}`（替换 `{reservation_id}`），体 `{"request_id","idempotency_key"}`；`200 {"status":"released"}`。
- `operation`：`GET {base}{paths.operation}`（替换 `{idempotency_key}`）；`200 {"found":true,...}`，`404 → found=false`（查询成功，不报错）。

错误映射：`401/403 → unauthorized`，`402/400/422 → rejected`，`409 → conflict`，`410` 或 code 含 `expired → expired`，`408/504`、超时、连接中断 `→ unknown_result`（可重试），`429/5xx → unavailable`（可重试）。2xx 但 body 解析失败按 `unknown_result` 处理，绝不猜成成功。`settle`/`release` 的 2xx 空 body 视为正向确认；`status` 为 pending/unknown 时按未知结果重试。

base URL 只允许 https（simulate 用的回环主机允许 http）；不跟随重定向。

## 服务行为

状态转移的职责按 Lead 约定划分：

- **Authorize**：只调用 introspect，不写本地状态。失败返回 typed error（`IsKind` 判定）。
- **Reserve**：gateway 先把请求置 `reserve_pending`。成功时本包把请求置 `reserved` 并写 `reservation_id`/`reserved_amount_minor`/`reserved_at`/`reservation_expires_at`（若 gateway 漏了前置状态，成功路径会先补 `reserve_pending` 以免丢失平台 hold）。**失败时不写状态**，由 gateway 按错误类型转 `reserve_rejected`/`reserve_unknown`。未知结果先按键查询；查询到 reservation 则沿用，查不到返回 `ErrReservationUnknown` 包装错误，绝不继续路由。
- **Settle(usageKnown=true)**：用 `internal/pricing` 算上游成本（`plan.UpstreamCostMinor` 非 nil 时以它为准）与下游收费，同一 `Store.Commit` 原子写 `settle_pending` + Settlement 行 + settle outbox 行。**不直接调用平台。**
- **Settle(usageKnown=false)**：写 `reconcile_pending` + `ReconcileUnknownCost` 对账项，金额列保持 nil，不写 0。
- **Release**：仅允许起点 `reserved`（预留后未路由）或 `attempt_in_progress` 且所有 attempt 都是 `pre_connect_failed`；存在 `execution_unknown`/`response_started`/`completed` 的 attempt 时返回 `ErrAttemptAlreadySent`。原子写 `release_pending` + release outbox，并记下游收入为已知 0（`error_code=not_sent`）。
- **Reconcile**：追加对账项；`CanTransition` 允许时把请求置 `reconcile_pending`。已确认金额不原地改。
- **PendingCounts**：直接读 `usage.Store.Counts`，同时上报 backlog 指标。

金额全部是 `int64` minor，规则见 [billing-state-machine.md](../../docs/billing-state-machine.md) 与 `internal/pricing`。未知金额永远不写 0。

## Billing V2（settle v2 / 版本锁 / 成本口径）

- **价格版本**：reserve 可选发送 `billing.price_version`（配置键 `billing.price_version`；`relay-discover --price-book` 会把 book 的 version 直接写入生成片段的 `billing.price_version`）；平台在 lease 上记录并回传 `price_version`/`settings_version`，本包写入 `usage.Request`，settle 时原样回传。版本不一致由平台返回 409 `price_version_mismatch`，本包不重试。
- **有效金额**：客户端按 **retail** 价（`upstreams[].models[].*_minor_per_million`）计费；`upstream_cost_minor` 按 **cost** 价（`cost_*_minor_per_million`，缺省 = retail）计算。`SettlePlan.CostPrice`/`CostRateCard` 缺省时 cost 回落 retail，旧配置毛利口径不变。
- **settle v2 payload**（附加，不替换旧字段）：`model`、`upstream_id`、`started_at`、`price_version`、契约 token `usage {input,output,cache_read,cache_write}`、`basis {mode,before_input_tokens,after_input_tokens,summary_cost_minor,cache_loss_minor}`，同时保留 `amount_minor` 供过渡期比对（平台重算不一致返回 409 `amount_mismatch`）。旧统计对象改名 `usage_stats` 继续发送；没有 v2 事实时保持旧 wire shape。
- **409 mismatch 处理**：`amount_mismatch` / `price_version_mismatch` 都终止该 outbox 行（不重发、不重复转发），落对应 reconciliation kind，并以 code 作为指标标签。
- **reserve 过期重预留**：本地 lease 过期后按 `reserve:<request_id>:g<N>` 的新 generation 幂等键重新预留（旧 lease 的唯一键不再冲突），并记录新 generation 与版本。

## Outbox 语义

`ProcessOutbox(ctx, limit)` 每行：

1. settle 成功（settled/succeeded 等）→ `settle_pending`/`settle_unknown` → `settled` + `ack`；release 成功 → `released` + `ack`。
2. 平台 rejected/conflict/expired → 追加对账项（amount_conflict / reservation_expired 等），请求置 `settle_unknown`/`release_unknown`，outbox 置 `terminal_failed`，**不自动改金额、不建第二笔扣款**。
3. 网络、5xx、未知结果、unauthorized → `FailOutbox(terminal=false)`，按 `base * 2^attempts` 退避并设 `NextAttemptAt`，不 ack（unauthorized 视为适配层配置问题，重试安全，不当作业务拒绝）。
4. 平台确认后才 ack。ack 与状态转移在同一 `Store.Commit` 中。

并发与崩溃：同一 outbox 键可能被两个 worker 同时处理，正确性依赖平台按幂等键去重 + 本地结算行唯一约束；重复 ack 是幂等的。提交后、ack 前崩溃，重启读取 pending 用同一键重放，平台返回同一效果。

## 测试

```bash
gofmt -l internal/billing
go vet ./internal/billing/...
go test -race ./internal/billing/...
```

覆盖：pricing 示例金额（成本 2000 / 收费 2400）、未知用量不写金额、幂等键格式、reserve 超时→按键查询恢复、outbox 成功/业务拒绝/网络退避三路径、两个 goroutine 并发只结算一次、同 Store 重建 Service 的崩溃恢复、非法状态转移、平台 HTTP 映射（401/402/409/410/5xx/超时/连接中断/畸形 2xx/404 查询/路径转义）。

测试只用 `internal/usage.NewMemoryStore` 与测试内 fake `PlatformClient`，不依赖 `internal/mock`（那是 Lead 的 e2e 用）。

## 仍为提案 / 未验证

- 真实平台的路径、字段、错误码、幂等行为、TTL 与超额补扣都未确认；本包只对齐了文档提案与 Lead 的模拟平台形状。
- Settlement 行在提交时写 `ChargePending`；平台 ack 后只更新请求的 `charge_status=settled`。`usage.Store` 没有「更新 settlement」的方法，本包不改 settlement 行，避免 Postgres 后端唯一约束冲突。权威状态看请求行。
- `unauthorized` 失败按可重试处理，会持续退避；上生产前应确认平台鉴权失败是否应转人工对账。
- `adjust:{request_id}:{seq}` 只作为数据合同存在，本包不自动发起调整。
- 没有 outbox 工作循环、调度器、限流或指标告警接线；这些属于 cmd/gateway。
- 模拟通过不代表真实平台可用。上线门禁见 [integration-contract.md](../../docs/integration-contract.md)。

## 相关文档

- [平台契约](../../docs/integration-contract.md)
- [计费状态机](../../docs/billing-state-machine.md)
- [可观测](../../docs/observability.md)
- [模块](../../docs/modules.md)
