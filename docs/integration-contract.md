# 平台对接契约

状态：**除“因果记忆（causal-memory）”一节标注为已验证端点外，整篇都是设计提案。** 现有 Kamer 平台的仓库、基址、路径、字段和错误码均未知。实现分支按本文提案形状实现了平台 HTTP 客户端与 `internal/mock/platform`，但**没有已经对接的真实 Kamer 平台接口**；模拟通过不等于生产可用。

未知项汇总在 [open-questions.md](open-questions.md)。状态机在 [billing-state-machine.md](billing-state-machine.md)。

## 已知事实

- 平台负责用户、API Key、充值和积分主账。
- 转录假设平台能校验 API Key 并返回用户 ID 与剩余积分，且扣减接口支持幂等。这是假设，不是已确认合同。
- 中转层不存储用户主数据。本地可以保存平台返回的 `subject_ref`，以及这一次请求的结算状态。

## 下游支持的端点（本实现）

| 端点 | 协议 | 请求体 | 流式 | 用量来源 |
| --- | --- | --- | --- | --- |
| `POST /v1/chat/completions` | OpenAI Chat | 可注入 `stream_options.include_usage` | `data:` SSE | `usage.prompt_tokens` / `completion_tokens` |
| `POST /v1/messages` | Anthropic Messages | 原样转发 | 原样转发全部 SSE 行 | `usage.input_tokens` / `output_tokens` / `cache_read_input_tokens` / `cache_creation_input_tokens`；流式取 `message_start` / `message_delta` |
| `POST /v1/responses` | OpenAI Responses | 原样转发 | 原样转发全部 SSE 行 | `usage.input_tokens` / `output_tokens` / `input_tokens_details.cached_tokens`；流式取 `response.completed` / `response.done` |
| `POST /v1/messages/count_tokens` | Anthropic Messages | 本地按字节估算，不请求上游 | — | 不产生计费 |

`/v1/messages` 接受 Anthropic 的 `x-api-key`，也接受 `Authorization: Bearer`；`anthropic-version` 与 `anthropic-beta` 原样转发到上游。错误体按协议返回：Messages 用 `{"type":"error","error":{...}}`，Responses 用 `{"error":{"code","message","type"}}`，Chat 保持原有形状。上游路径可由 `upstreams[].paths` 覆盖，默认 `/v1/chat/completions`、`/v1/messages`、`/v1/responses`、`/v1/messages/count_tokens`。

## 设计提案

### 我们希望平台提供的操作

基址示例：`https://platform.example.invalid`。路径是提议，放在示例配置里仅供评审，进程不会请求它们。

| 操作 | 提议路径 | 幂等键 |
| --- | --- | --- |
| 校验 Key | `POST /v1/relay/api-keys/introspect` | 无副作用，不使用结算键 |
| 预留 | `POST /v1/relay/reservations` | `reserve:{request_id}` |
| 结算 | `POST /v1/relay/reservations/{reservation_id}/settle` | `settle:{request_id}` |
| 释放 | `POST /v1/relay/reservations/{reservation_id}/release` | `release:{request_id}` |
| 按键查询 | `GET /v1/relay/operations/{idempotency_key}` | 查询本身 |

提议的鉴权结果字段：

- `subject_ref`：不透明字符串。中转层不解析它的内部结构。对控制台而言它是组织 id，账单与预算仍按组织结算。
- `user_id`：可选，签发该 Key 的控制台用户 id；用于把 ACP 会话状态绑定到 `(组织, 用户)`。旧 Key 没有该绑定，缺失或空字符串时中转层回退到仅按 `subject_ref` 的旧行为，不能因此拒绝 Key。
- `balance_minor`：预检用的整数余额快照，带 `as_of` 时间。快照过期即失效。
- `currency`：与配置币种比较。不一致则拒绝，不做隐式汇率。

提议的预留请求字段：`request_id`、`idempotency_key`、`subject_ref`、`amount_minor`、`currency`、`ttl_seconds`、`reason`。

提议的预留响应字段：`reservation_id`、`expires_at`、`amount_minor`。

提议的结算请求字段：`settlement_id`、`idempotency_key`、`amount_minor`、`currency`、`usage_status`，以及可选的 `tool_charges`、`compression` 和 `usage`。`amount_minor` 在用量已知时填写，并且**已经包含** `tool_charges` 与压缩摘要成本；明细字段平台不得再次相加。用量未知时不调用 settle 去记 0，而进入对账。

`tool_charges` 是 Roost 内置工具（search/fetch）成功调用的明细。失败、限流后仍失败或未执行的调用不出现。字段约定：

| 字段 | 含义 |
| --- | --- |
| `tool` | 工具名，例如 `search`、`fetch` |
| `unit` | `call`、`page`、`second`、`character` |
| `quantity` | 本次结算包含的计量数量 |
| `unit_price_micro` | 每单位价格，单位 micro-credit（1 minor = 1000 micro，1 credit = 1,000,000 micro） |
| `amount_minor` | 本条下游金额（minor）。`amount_minor` 总和已包含在结算金额里 |
| `provider_cost_micro` | relay 的上游成本（micro-credit），只用于毛利报表 |
| `status` | 只有 `succeeded` 可计费 |

示例（token 费用 2400 minor + 一次 search 7 minor = 2407）：

```json
{
  "settlement_id": "stl-...",
  "idempotency_key": "settle:req-...",
  "amount_minor": 2407,
  "currency": "CREDIT",
  "usage_status": "known",
  "tool_charges": [
    {
      "tool": "search",
      "unit": "call",
      "quantity": 1,
      "unit_price_micro": 7000,
      "amount_minor": 7,
      "provider_cost_micro": 750,
      "status": "succeeded"
    }
  ]
}
```

幂等：`tool_charges` 与 `amount_minor` 属于同一个 `settle:{request_id}` 结算。平台按键重放时返回第一次结果；中转层 outbox 重试发送完全相同的明细，不会二次计费。没有工具费用时该字段省略（与 Phase 1 的请求形状一致）。

`compression` 是可选的压缩节省分成对象。启用上下文压缩且本轮确实生效（`applied=true`）时出现；未压缩、shadow 模式或压缩失败 fail-open 时**整个字段省略**，与压缩功能上线前的 settle 形状完全兼容。`amount_minor` 不包含压缩摘要调用成本（`summary_cost_minor`，billing V2 契约 §6 的 total 只含 token 与工具），该成本在净增益与毛利中体现。字段约定：

| 字段 | 含义 |
| --- | --- |
| `applied` | 本轮是否真的压缩了上下文；只有 true 才会出现该对象 |
| `original_input_tokens` | 压缩前的原始 input token 估算（计费口径） |
| `compressed_input_tokens` | 最终上游实际收到的压缩后 input token |
| `saved_tokens` | billing V2 反事实口径：`max(before_b - compressed_input_tokens, 0)`，其中 `before_b = original_input_tokens + ceil(original_input_tokens × 2%)` |
| `user_share_tokens` | 按 `context_compression.savings_share_bps` 返还给用户的节省 token（默认 2500 = 25%） |
| `user_share_minor` | `user_share_tokens` 按有效 input 单价（rate card 的长上下文档位/峰谷价，否则平铺价）折算的 minor 金额 |
| `summary_cost_minor` | 压缩摘要调用成本（minor）。billing V2 起它是上游成本（计入净增益与毛利），**不再加进 `amount_minor`**；无摘要调用时为 0 |

示例（压缩生效：原始 1000、压缩后 400、用户分成 30%，input 单价 1 minor/token，摘要成本 7 minor）：

```json
{
  "compression": {
    "applied": true,
    "original_input_tokens": 1000,
    "compressed_input_tokens": 400,
    "saved_tokens": 600,
    "user_share_tokens": 180,
    "user_share_minor": 180,
    "summary_cost_minor": 7
  }
}
```

`context_compression.savings_share_bps` 是唯一 canonical 配置键（`billing_mode=original` 时生效），范围 `[0, 10000]`：`0` = 平台保留全部节省；`2500` = 默认（billing V2 首发），用户 25%；`10000` = 全部返还，客户端按压缩后的上游实际用量计费（此时不再叠加 2% 原始估算缓冲）。该对象同时写入 outbox 的 `compression` JSONB 列，崩溃/重试时原样重放，不会因重新计算而漂移。

> Billing V2 起：含 `model`/`price_version`/`started_at`/`basis` 或 v2 token `usage` 的请求按 v2 结算。v2 请求的 `usage` 是契约 token 形状 `{input,output,cache_read,cache_write}`（`input` 为压缩前 input，供平台用 `basis` 重算），旧统计对象改发 `usage_stats`（平台兼容旧 `usage` 承载统计对象）。`amount_minor` 同时发送仅用于比对；平台重算不一致返回 `409 amount_mismatch`，`price_version` 与 lease 不一致返回 `409 price_version_mismatch`，两者都不扣款。无压缩时 `compression` 可省略/为 null，响应中的 `compression.net_gain_minor` 即下文反事实净增益。

`usage` / `usage_stats` 是可选的按结算用量统计对象，供控制台构建按日用量看板。每次成功结算（压缩或未压缩）都会出现，token 数值使用结算金额实际采用的那一份用量；`upstream_cost_minor` 只在成本已知时出现，未知成本用省略表示，绝不写 0。该字段只用于用量展示/统计，平台不得据此二次扣费，也不改变 `amount_minor`。字段约定：

| 字段 | 含义 |
| --- | --- |
| `model` | 下游请求的公开模型名，去除首尾空白，最多 200 个字符 |
| `requests` | 本结算代表的下游请求数，必须 `>= 1`（一次 settle 为 1） |
| `input_tokens` | 结算采用的 input token 数，必须 `>= 0` |
| `output_tokens` | 结算采用的 output token 数，必须 `>= 0` |
| `cache_read_tokens` | 结算采用的缓存读取 token 数，必须 `>= 0` |
| `cache_write_tokens` | 结算采用的缓存写入 token 数，必须 `>= 0` |
| `upstream_cost_minor` | relay 的上游成本（minor），必须 `>= 0`；成本未知时省略 |

示例：

```json
{
  "usage": {
    "model": "deepseek-v4-pro",
    "requests": 1,
    "input_tokens": 33404,
    "output_tokens": 256,
    "cache_read_tokens": 8192,
    "cache_write_tokens": 0,
    "upstream_cost_minor": 1616
  }
}
```

未提供用量（或对象全为 0）时整个 `usage` 字段省略，与加入该字段前的 settle 请求形状完全兼容。该对象同时写入 outbox 的 `usage` JSONB 列（`migrations/0007_settlement_usage.sql`），崩溃/重试时原样重放。

同一幂等键的重放必须返回第一次的结果，包括当时的 `reservation_id` 和金额。键相同而金额不同，平台应返回冲突。中转层把冲突放进对账，不自动改金额再扣一次。

超时或连接中断：结果视为未知。先按键查询。查询仍未知则退避后重试查询。在查询有结果之前，不发出第二个 reserve，也不启动上游。

### 预检和预留的差别

introspect 里的余额只用于早拒绝。它不是原子预留。两个并发请求可以读到同一份足够的余额。

只有 reserve 成功，才允许进入选路和转发。settle 按实际应向下游收取的金额收口，未使用的预留由 settle 合同说明如何退回。release 只在「可以确定没有发生、也不会发生可计费执行」时调用。

### 超时、TTL 和迟到结算

提案要求平台支持：

- 预留 TTL。
- 中转层在 attempt 已经发送后可以续期，或平台提供 hold，避免 TTL 在结果未知时把预留清掉。
- 若预留仍被清掉，迟到的 settle 返回明确的 `reservation_expired`。中转层打开对账，不自动创建第二笔扣款。
- 实际应扣金额大于预留时，settle 拒绝超额部分并保持预留。差额进入对账，等待单独确认的补扣。补扣使用新键 `adjust:{request_id}:{seq}`。

这些行为都还待平台确认。

### 上界

预留金额按输入估算、输出上限和计价模式计算，规则在计费文档。若模型配置了长上下文档位或高峰时段，预留按「估算输入 + 请求开始时间」选择档位和倍率，结算按「实际 PromptTokens + 原始请求开始时间」重算；跨过高峰边界时以开始时间判定。没有 `max_tokens` 且配置要求必须有输出上限时，Gateway 在调用平台之前就拒绝。这样预留不会是无上限整数。

估算误差用 `reservation_headroom_bps` 留余量。余量是估算缓冲，不是毛利。启用按次计费的工具时，预留还会加上 `tools.limits.max_calls_per_request × 已启用工具的最高单价`（向上取整到 minor）；工具关闭、模型不在 allowlist 或处于免费模式时该项为 0。实际结算按成功调用计费，未使用的工具预留随 settle 释放。

### 只有查余额和扣减时

若平台最终只有「查询余额」和「扣减」：

- 扣减即使幂等，也只能保证同一把键不扣两次。
- 它不能保证两个不同 `request_id` 在余额只够一笔时只有一笔成功。
- 调用后异步扣减，更不能在转发前留住额度。
- 配置项 `allow_degraded_balance_deduct` 默认 false。为 false 时，缺少 reserve / settle / release 就不能进入会转发的实现。
- 将来若有人打开该开关，必须另有书面风险接受。文档和运行配置仍写明：此模式不能防止并发超花。禁止在指标或公告里把它写成强一致。

本设计不伪造一套本地扣减来弥补这个缺口。本地扣减会变成第二本余额账。

### 中转层自己的错误码

下面是 Gateway 将来返回给下游的代码，不是平台错误码。平台错误码待核实，适配器负责映射，未知映射按平台失败处理并 fail closed。

| 代码 | 提议 HTTP | 含义 |
| --- | --- | --- |
| `platform_unavailable` | 503 | 鉴权或预留不可用，未转发 |
| `unauthorized` | 401 | Key 无效 |
| `insufficient_balance` | 402 | 预检或预留拒绝 |
| `price_unavailable` | 503 | 没有可用价格快照 |
| `no_eligible_upstream` | 503 | 候选为空或全部熔断 |
| `upstream_unknown` | 504 | 已送出但结果未知，不再换上游 |
| `settlement_pending` | 已成功返回正文时不改写正文 | 结算仍在 outbox 或对账中 |

错误体形状提议为 OpenAI 风格：`error.message`、`error.type=relay_aggregator`、`error.code`。实现分支已经返回这个形状，并另外新增了 `invalid_request`、`request_too_large`、`rate_limited`、`request_in_progress`、`upstream_unavailable`、`upstream_error`、`internal_error` 等 relay 自身错误码，见 [实现说明](implementation.md) 的错误码表。

### 主体与管理员

`subject_ref` 原样存储。不建用户表。

管理上游和策略的身份复用现有平台管理员。本服务不签发管理员会话。骨架没有管理端口。见 [security.md](security.md)。

### 因果记忆（causal-memory，已验证端点）

状态：**端点与基本行为已联调验证**，实现见 `internal/memory`；默认关闭，不改变现网请求。

- **MCP 端点**：`https://causal-memory.com/memory/mcp`，Streamable HTTP JSON-RPC 2.0。`initialize` 返回 200 JSON（stateless，不需要 session id）；`tools/list`、`tools/call` 使用 `Authorization: Bearer <cm_ token>`。
- **工具**：
  - `search_memory {query, limit, max_tokens, detail_level}`：检索历史记忆。
  - `record_decision {decision, outcome, relation, task_tag, context?}`：写决策/结果摘要。
  - `remember {messages, date?}`：写对话文本；`messages` 是字符串（多轮用换行拼接），服务端自动抽取事实/因果边。
- **按 org 的 token 签发**：`POST https://www.roostbots.com/console-api/internal/v1/products/causal-memory/tokens`，以服务 `relay` 做 HMAC 签名：

  ```text
  X-Roost-Service: relay
  X-Roost-Timestamp: <unix seconds>
  X-Roost-Nonce: <random>
  X-Roost-Signature: hex(HMAC-SHA256(service_secret,
      "relay\n<timestamp>\n<nonce>\nPOST\n<request path>\nsha256(body)"))
  body: {"org_id":"..."}
  -> 201 {"token","token_hash","org_id","mcp_url"}
  ```

  签名里的 `<request path>` 是实际 HTTP 路径（包含 console 基址的 `/console-api` 前缀）。实现先按完整路径签名；若 401/403 且 console 基址带路径，再按去掉基址的相对路径重试一次（兼容前置代理剥离前缀的部署），两次使用同一 secret/body，失败不会产生 token。console 变更已部署；relay 配置只保存服务密钥的环境变量名（`memory.service_secret_env`，默认 `ROOST_SERVICE_SECRET`），token 不落日志/错误/配置。
- **计费**：causal-memory 网关对每次 JSON-RPC `tools/call` 按其既有产品规则收 1 credit（`initialize`/`list` 免费），计入 product `causal-memory`。relay **不得**再生成一笔重复的记忆费用或 `tool_charges`；主请求仍按正常 token 计费。
- **失败语义**：token 签发、MCP initialize、检索、注入、写入任一步失败都必须 fail-open，请求照常转发；写入是响应后的异步 fire-and-forget，不阻塞响应。
- **信任边界**：检索结果作为不可信参考数据注入到最后一条 user 消息（`<roost-memory>` 包裹并声明 untrusted），不修改 system/tools 缓存锚点。日志只记录计数/字符数/状态/耗时，不记录 token、prompt 或记忆正文。

## 上线门禁

同时满足才可以称为接到了真实平台：

1. 平台书面确认路径、字段、错误码和幂等行为，或沙箱契约测试对准了真实响应。
2. 同一 settle 键并发两次，只产生一次扣减效果。
3. 余额只够一笔时，两个并发预留只有一笔成功。
4. outbox 提交后杀进程，重启只结算一次。
5. TTL 到期与迟到 settle 的真实行为已记录。和本文提案不一致时，先改文档再开通。
6. 缺少预留接口时，退化开关保持关闭。
7. 密钥来自 KMS 或等价托管，不来自 Git。

## 待核实

鉴权与扣费的真实形态、最小货币单位、舍入、TTL、超额补扣、错误码。详见 [open-questions.md](open-questions.md) 与 [phases.md](phases.md)。

## 相关文档

- [计费状态机](billing-state-machine.md)
- [安全](security.md)
- [阶段](phases.md)
