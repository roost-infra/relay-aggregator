# usage

状态：已实现（模拟）。本地请求、attempt、结算、outbox 与对账事实，以及 `Store` 契约与内存实现。

## 职责

追加 request 和 attempt 事实：阶段、token 计数、金额状态。成本未知时金额为空，`cost_status=unknown`；连接前失败使用 `not_applicable`。不把未知写成 0。

下游收费和上游成本分属不同字段，毛利可以因此为负或不完整。定义见 [billing-state-machine.md](../../docs/billing-state-machine.md)。

`Store` 同时承载 `settle_pending` / `release_pending` 与 outbox 的**同事务**提交，状态转移由 `CanTransition` 校验。Postgres 实现见 `internal/storage/postgres`，两者契约相同。

## 不负责

调用平台、选择上游、计算是否允许换路。

## 依赖方向

允许依赖 config。不依赖 billing。Billing 在结算时读取本包的事实。

## 相关文档

- [模块](../../docs/modules.md)
- [可观测](../../docs/observability.md)
- [实现说明](../../docs/implementation.md)
