# router

状态：未实现。本目录只有包注释。

## 职责

将来在已经装入内存的快照上执行 cheapest、priority 或 latency-aware，应用平局规则，并跳过熔断中的上游。决策必须是纯函数，便于单独测量时间。

## 不负责

拨号、读写请求体、扣费、执行探活、抓取 `/api/pricing`。

## 依赖方向

允许依赖 upstream 的只读快照类型和 config。不依赖 billing、gateway。

## 提议接口（未编写）

`Decide(snapshot, request) (upstreamID, reason)`。10ms 目标只覆盖这个函数，测法见 [routing.md](../../docs/routing.md)。当前没有基准。

## 相关文档

- [模块](../../docs/modules.md)
- [路由](../../docs/routing.md)
