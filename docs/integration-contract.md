# 平台对接契约

状态：**整篇都是设计提案。** 现有平台的仓库、基址、路径、字段和错误码均未知。实现分支按本文提案形状实现了平台 HTTP 客户端与 `internal/mock/platform`，但**没有已经对接的真实接口**；模拟通过不等于生产可用。

未知项汇总在 [open-questions.md](open-questions.md)。状态机在 [billing-state-machine.md](billing-state-machine.md)。

## 已知事实

- 平台负责用户、API Key、充值和积分主账。
- 转录假设平台能校验 API Key 并返回用户 ID 与剩余积分，且扣减接口支持幂等。这是假设，不是已确认合同。
- 中转层不存储用户主数据。本地可以保存平台返回的 `subject_ref`，以及这一次请求的结算状态。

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

- `subject_ref`：不透明字符串。中转层不解析它的内部结构。
- `balance_minor`：预检用的整数余额快照，带 `as_of` 时间。快照过期即失效。
- `currency`：与配置币种比较。不一致则拒绝，不做隐式汇率。

提议的预留请求字段：`request_id`、`idempotency_key`、`subject_ref`、`amount_minor`、`currency`、`ttl_seconds`、`reason`。

提议的预留响应字段：`reservation_id`、`expires_at`、`amount_minor`。

提议的结算请求字段：`settlement_id`、`idempotency_key`、`amount_minor`、`currency`、`usage_status`。`amount_minor` 在用量已知时填写。用量未知时不调用 settle 去记 0，而进入对账。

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

预留金额按输入估算、输出上限和计价模式计算，规则在计费文档。没有 `max_tokens` 且配置要求必须有输出上限时，Gateway 在调用平台之前就拒绝。这样预留不会是无上限整数。

估算误差用 `reservation_headroom_bps` 留余量。余量是估算缓冲，不是毛利。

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
| `stream_not_supported` | 400 | 拒绝 `stream=true` |
| `price_unavailable` | 503 | 没有可用价格快照 |
| `no_eligible_upstream` | 503 | 候选为空或全部熔断 |
| `upstream_unknown` | 504 | 已送出但结果未知，不再换上游 |
| `settlement_pending` | 已成功返回正文时不改写正文 | 结算仍在 outbox 或对账中 |

错误体形状提议为 OpenAI 风格：`error.message`、`error.type=relay_aggregator`、`error.code`。实现分支已经返回这个形状，并另外新增了 `invalid_request`、`request_too_large`、`rate_limited`、`request_in_progress`、`upstream_unavailable`、`upstream_error`、`internal_error` 等 relay 自身错误码，见 [实现说明](implementation.md) 的错误码表。

### 主体与管理员

`subject_ref` 原样存储。不建用户表。

管理上游和策略的身份复用现有平台管理员。本服务不签发管理员会话。骨架没有管理端口。见 [security.md](security.md)。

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
