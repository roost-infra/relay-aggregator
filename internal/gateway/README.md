# gateway

状态：已实现（模拟）。`POST /v1/chat/completions` 请求管线、健康检查器与错误映射。

## 职责

接收下游 HTTP，生成 `request_id`，限制体积与并发，拒绝 `stream=true`，调用鉴权和预留，请求 Router 给出候选，按 [路由阶段](../../docs/routing.md) 决定能否换上游，把 attempt 事实交给 Usage，把 settle/release 交给 Billing 的 outbox，再组装响应。平台不可用时 fail closed，不转发。

错误响应是 OpenAI 风格 `error.message`、`error.type=relay_aggregator`、`error.code`；响应头带本服务生成的 `X-Request-Id`。另有 `/healthz`、`/readyz`（进程存活/就绪，不是上游健康）。健康检查器 `HealthChecker` 负责可选主动探活。

## 不负责

选路公式、价格快照、平台字段映射、用户主数据、余额总和。

## 依赖方向

允许依赖 router、billing、usage、upstream、observability、config。禁止被这些包反向依赖。见 [modules.md](../../docs/modules.md)。

## 相关文档

- [架构](../../docs/architecture.md)
- [安全](../../docs/security.md)
- [平台契约](../../docs/integration-contract.md)
- [实现说明](../../docs/implementation.md)
