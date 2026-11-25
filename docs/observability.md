# 可观测性

状态：信号设计，已有模拟实现。`internal/observability` 提供字段白名单 JSON 日志与进程内指标 Registry，`server.metrics_listen` 可选启动回环 `/metrics` 端点（默认关闭）。指标后端、告警规则与追踪导出仍未接入。

红线与元数据范围见 [security.md](security.md)。结算队列的状态见 [billing-state-machine.md](billing-state-machine.md)。

## 已知事实

转录要求日志包含 request_id、用户、模型、上游、用量、成本和状态，以及成功率、平均延迟、各上游占比。用户标识在实现里用 `subject_ref`，不复制用户资料。

## 设计提案

### 日志

结构化日志，一条请求至少能用 `request_id` 串起 attempt。级别用于区分拒绝、上游未知和对账，不用于记录正文。

字段允许：`request_id`、`attempt_id`、`subject_ref`、`model`（仅当命中已配置公开名）、`upstream_id`、`status`、`phase`、`latency_ms`、token 计数、金额 minor、`currency`、`error_code`、`config_version`。

字段禁止：prompt、响应正文、下游 Key、上游 Key、原始 `Authorization`。

成本未知时记录 `cost_status=unknown`，不写 `cost_minor=0`。

因果记忆适配器新增的白名单字段都是内容无关的：`memory_retrieved_count`、`memory_injected_tokens`、`memory_injected_chars`、`memory_write_status`（`ok`/`failed`）、`memory_duration_ms`。`model_decided` 模式的记忆工具调用额外记录 `memory_tool_kind`（`decision`/`remember`/空）与 `memory_tool_status`（`ok`/`error`），并复用 `tool`/`tool_calls`/`tool_failures` 字段；不会记录 query、decision、conversation 或记忆正文。检索文本、prompt、对话正文、per-org token、MCP/console 响应体都不在日志字段中。

### 指标

名称是提案，当前没有注册。

| 指标 | 标签 | 用途 |
| --- | --- | --- |
| `relay_route_decisions_total` | `strategy`、`result` | 选路结果占比 |
| `relay_upstream_requests_total` | `upstream_id`、`status_class` | 成功率与上游占比 |
| `relay_upstream_latency_seconds` | `upstream_id` | 延迟直方图，用来算平均值和尾部 |
| `relay_billing_outbox_pending` | 无 | 未确认结算积压 |
| `relay_reconciliation_pending` | 无 | 待对账条数 |
| `relay_platform_calls_total` | `op`、`result` | 鉴权与结算调用结果 |

`status_class` 只用小集合，例如 `ok`、`4xx`、`5xx`、`timeout`、`pre_connect`。不用原始 HTTP 文本。

`upstream_id` 和 `strategy` 来自配置，数量有限。模型名只有命中目录时才能作为标签；用户随意填写的模型字符串用 `model_known=false`，不把原始字符串放进标签。

禁止的标签：`subject_ref`、`request_id`、`attempt_id`、API Key、完整 URL、错误正文。

平均延迟从直方图计算。成功率从 `relay_upstream_requests_total` 计算。上游占比按同一计数的 `upstream_id` 计算。这些都是将来的查询，本仓库没有仪表盘。

### 追踪

追踪上下文可以带到上游，载体是本服务生成的 `X-Request-Id`。不把下游 Key 放进 trace。span 属性遵守和日志相同的禁止列表。

### 告警用意

下面是将来告警要看见的条件，不是已配置的规则：

- `relay_billing_outbox_pending` 持续大于 0，说明结算停住。
- `relay_reconciliation_pending` 增长，说明未知成本在堆积，毛利数字不完整。
- 平台调用的失败结果升高时，Gateway 应处于 fail closed，对应的转发计数不应上升。

可落地的 Prometheus 规则（outbox pending、console 5xx、`billing.usage_events`
新鲜度）和 `usage_events` textfile 导出脚本在
[`deploy/alerts/`](../deploy/alerts/README.md)。它们是待安装的运维定义，不由
CI 自动应用，也不修改生产。


## 待核实

指标后端、保留期，以及 `subject_ref` 出现在日志里是否还要再哈希。默认提案是日志保留明文 `subject_ref` 以便和平台对账，指标中不出现。见 [open-questions.md](open-questions.md)。

## 相关文档

- [安全](security.md)
- [模块](modules.md)
- [计费状态机](billing-state-machine.md)
