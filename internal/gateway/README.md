# gateway

状态：未实现。本目录只有包注释。

## 职责

将来接收下游 HTTP，生成 `request_id`，限制体积，拒绝 `stream=true`，调用鉴权和预留，请求 Router 给出候选，按 [路由阶段](../../docs/routing.md) 决定能否换上游，把事实交给 Usage，把 settle 或 release 交给 Billing 的 outbox，再组装响应。

平台不可用时在这里 fail closed，不转发。

## 不负责

选路公式、价格快照、平台字段映射、用户主数据、余额总和。

## 依赖方向

允许依赖 router、billing、usage、upstream、observability、config。

禁止被这些包反向依赖。见 [modules.md](../../docs/modules.md)。

## 提议接口（未编写）

`Handle(ctx, request) (response, error)`：完成一次准入后的编排。源码中不存在该函数。

## 相关文档

- [架构](../../docs/architecture.md)
- [安全](../../docs/security.md)
- [平台契约](../../docs/integration-contract.md)
