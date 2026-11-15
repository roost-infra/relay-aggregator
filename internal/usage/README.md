# usage

状态：未实现。本目录只有包注释。

## 职责

将来追加 request 和 attempt 事实：阶段、token 计数、金额状态。成本未知时金额为空，`cost_status=unknown`。连接前失败使用 `not_applicable`。不把未知写成 0。

下游收费和上游成本分属不同字段，毛利可以因此为负或不完整。定义见 [billing-state-machine.md](../../docs/billing-state-machine.md)。

## 不负责

调用平台、选择上游、计算是否允许换路。

## 依赖方向

允许依赖 config。不依赖 billing。Billing 在结算时读取本包的事实。

## 提议接口（未编写）

`AppendAttempt(fact)`。载荷不含 prompt 或响应正文。

## 相关文档

- [模块](../../docs/modules.md)
- [可观测](../../docs/observability.md)
