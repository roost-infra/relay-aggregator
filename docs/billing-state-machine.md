# 计费状态机

状态：设计提案，已有模拟实现。实现分支按本文状态机写了 `internal/usage` 状态校验、`internal/billing`（预留/结算/释放/outbox/对账）与 `migrations/0001_init.sql`；平台仍是余额真相源，本地状态用于幂等、对账和崩溃恢复，总和不代表用户余额。Postgres 集成测试未在本机实跑，见 [实现说明](implementation.md)。

契约前提见 [integration-contract.md](integration-contract.md)。选路和重试见 [routing.md](routing.md)。

## 已知事实

- 转录要求转发前检查 Key 和积分，转发后按倍率扣积分，并记录用量与成本。
- 余额查询加事后扣减，在并发下不能防止超花。
- 跨网络的上游调用不能承诺 exactly once。幂等键保证的是结算效果不重复，前提是平台按键去重。

## 标识

| 标识 | 谁生成 | 边界 |
| --- | --- | --- |
| `request_id` | Gateway，提议 UUIDv7 | 一次下游请求。不拿去当上游的隐式幂等键 |
| `client_idempotency_key` | 客户端可选 | 与 `subject_ref` 一起唯一。缺省时，客户端自行重试会变成新的 `request_id` |
| `attempt_id` | Gateway | 一次上游尝试。禁止用作 settle 键 |
| `reservation_id` | 平台 | 一次预留的外部引用 |
| `settlement_id` | 本地 | 一笔下游结算记录，和 attempt 成本行分开 |
| idempotency key | 本地按操作拼接 | `reserve:{request_id}`、`settle:{request_id}`、`release:{request_id}`、`adjust:{request_id}:{seq}` |

客户端重试若带上同一 `client_idempotency_key`：

- 第一笔仍在进行：返回进行中，不 release，不再开一个上游调用。
- 第一笔已完成：不二次扣费，也不二次转发。本仓库不保存对话正文，因此不能把当时的 completion 原文重放给客户端。响应只带结算元数据。这是提案限制。
- 第一笔结果未知：不 release，不开始新的上游尝试。

## 金额

- 使用 `int64` 最小单位。提议 `minor_unit_scale = 1000000`，即 1 积分 = 1_000_000 minor。刻度待平台确认。
- 不用浮点。乘除若会溢出，拒绝请求，不截断。
- 舍入提议为 half away from zero：先按组件把 `token_count * minor_per_million / 1_000_000` 化成整数，半数远离零，再相加。倍率最后乘：`round(sum * bps / 10000)`，同一规则。
- 示例：1 token、单价 1_500_000 minor / 百万 token，精确值 1.5，舍入为 2 minor。1 token、单价 1_000_000，结果为 1 minor。
- 币种不一致的候选不参与比较，也不做隐式换汇。`CREDIT` 只是占位名。

0 和未知必须能区分：

| cost_status / charge_status | 金额列 |
| --- | --- |
| `known` | 填写整数，可以是 0，但要有原因 |
| `not_applicable` | 空。连接前失败，请求字节没有送出 |
| `unknown` | 空。可能已经执行或可能被上游收费 |
| `pending_reconciliation` | 空，直到对账补上 |

禁止把 `unknown` 写成 0。

## 下游收费、上游成本和毛利

三个数分开：

- 下游收入：按计价模式，对「向用户计费的那份用量」计算。通常是成功响应的 usage。
- 上游成本：所有 attempt 的已知成本之和。失败 attempt 只要可能被收费，就计入；未知则整笔毛利标为不完整。
- 其他成本：探活、手续费等，已知才计入。

毛利 = 下游收入 − 上游成本 − 其他已知成本。任一输入未知时，毛利状态为 `incomplete`，不展示成 0。

计价模式三选一，默认不叠加。配置 `stack: true` 不在本设计中启用。

| 模式 | 定义 |
| --- | --- |
| 倍率 multiplier | 下游组件价 = 上游配置价 × `bps / 10000` |
| 价差 spread | 下游组件价 = 上游配置价 + `spread_minor_per_million` |
| 抽成 commission | 下游收费 = 计费用的上游配置成本 × `(10000 + commission_bps) / 10000` |

抽成的计费基数提议采用成功响应的配置成本。毛利仍然减去全部 attempt 成本。失败 attempt 有成本时，抽成后的毛利可以是负数。

向用户收费的产品规则：所有尝试都停在连接前、没有字节送出时，下游收入为 0，原因 `not_sent`，然后 release。只要有尝试已经送出，即使用户没看到正文，也不把上游成本记为 0。用户这一侧收不收，在对账完成前保持 `pending_reconciliation`，不擅自按成功价扣，也不擅自记 0。

### 示例

以下数字全部是虚构示例，不是任何在售模型的价格。占位模型 `placeholder-chat`。刻度 10^6。输入价 1_000_000 minor / 百万 token，输出价 2_000_000 minor / 百万 token。倍率 12000 bps，即 1.20 倍。

成功 attempt：输入 1000 token，输出 500 token。

- 输入成本 = 1000 × 1_000_000 / 1_000_000 = 1000
- 输出成本 = 500 × 2_000_000 / 1_000_000 = 1000
- 该 attempt 上游配置成本 = 2000
- 下游收入 = 2000 × 12000 / 10000 = 2400

另有一次连接前失败：`cost_status=not_applicable`，不加入成本。

若还有一次已经送出的失败 attempt，后来对账确认上游收费 500 minor：上游成本 = 2500，毛利 = 2400 − 2500 = −100。在确认那 500 之前，成本为空，毛利为 `incomplete`。

价差示例：只在输出上加 100 minor / 百万 token，不与 1.20 倍率同时使用。抽成示例：`commission_bps=1000` 表示在计费基数上加 10%，同样不与倍率叠加。

## 请求状态

```mermaid
stateDiagram-v2
  [*] --> received
  received --> auth_rejected
  received --> platform_unavailable
  received --> balance_rejected
  received --> reserve_pending
  reserve_pending --> reserve_unknown
  reserve_pending --> reserve_rejected
  reserve_pending --> reserved
  reserve_unknown --> reserve_pending: 查询得到可重试
  reserve_unknown --> reserved: 查询发现预留已存在
  reserved --> release_pending: 没有任何尝试送出
  reserved --> attempt_in_progress
  attempt_in_progress --> release_pending: 全部停在连接前
  attempt_in_progress --> reconcile_pending: 已送出但用量或成本未知
  attempt_in_progress --> settle_pending: 计费用量已知
  settle_pending --> settled
  settle_pending --> settle_unknown
  settle_unknown --> settled: 按同一键查询确认
  reconcile_pending --> settle_pending: 用量已补齐
  release_pending --> released
  release_pending --> release_unknown
```

`balance_rejected` 来自预检或来自 reserve 被拒绝。预检拒绝没有 `reservation_id`。

`reserve_unknown` 期间不选路、不转发。

客户端断开、取消或重试，都不进入 `release_pending`，除非所有 attempt 都仍是 `not_applicable`。

## Attempt 状态

| 状态 | 含义 | 能否再选下一个上游 |
| --- | --- | --- |
| `pre_connect_failed` | 字节未送出 | 预算内可以 |
| `execution_unknown` | 已经开始发送，或发送后超时 | 不可以 |
| `response_started` | 已收到首字节，含流中断 | 不可以 |
| `completed` | 收到完整响应 | 不需要 |

## Outbox

状态要进入 `settle_pending`、`release_pending` 或需要查询未知操作时，在同一 Postgres 事务里写 outbox：

1. 更新请求状态。
2. 插入 outbox，键为该操作的 idempotency key，载荷只有标识和金额，没有 prompt。
3. 提交。

工作器发送之后才把 outbox 标为 acked。提交前崩溃：平台不会被调用。提交后、确认前崩溃：重启读到 pending，用同一键再调用。平台返回同一效果。

并发的两个工作器使用同一 settle 键。正确性依赖平台去重，本地再用结算行的唯一约束挡住第二笔 `settlement_id` 写入。这项要有并发测试，见 [phases.md](phases.md)。当前未编写。

## 人工修复

已确认金额不原地修改。补差插入对账调整，使用 `adjust:{request_id}:{seq}`。调整可以是补扣或冲回，都要有操作者和原因。没有管理界面之前，调整只作为数据合同存在，不提供入口。

## 崩溃与断开

```mermaid
sequenceDiagram
  participant G as Gateway
  participant DB as Postgres
  participant P as 平台
  G->>DB: 同一事务写入 settle_pending 与 outbox
  Note over G: 进程在发送前崩溃
  G->>DB: 重启读取未确认 outbox
  G->>P: settle，键仍是 settle:request_id
  P-->>G: 同一结算效果
  G->>DB: 标记 acked
```

```mermaid
sequenceDiagram
  participant C as 下游
  participant G as Gateway
  participant U as 上游
  participant B as Billing
  G->>U: 请求字节已送出
  C--xG: 客户端断开
  Note over G,B: 断开不调用 release
  U-->>G: 可能带回 usage，也可能一直未知
  G->>B: 用量齐全则 settle，否则待对账
```

## 预留下界与超额

提议：

- `require_max_tokens=true` 时，缺少输出上限直接拒绝。
- 输出上限 = min(请求的 `max_tokens`, 配置上限)。
- 输入用可解释的估算器，结果只用于预留上界。向用户收取的数以供应商 usage 为准；usage 缺失则不对这个估算值结算。
- 预留 = 上界 × 计价模式，再加 `reservation_headroom_bps`。
- 实际应扣大于预留：不把状态标成已结清。保持对账，等待平台对超额的确认行为。

## 待核实

最小单位、舍入是否与平台一致、TTL 与迟到 settle、超额补扣、失败 attempt 的上游计费规则、用户在「已送出但无正文」时是否付费。见 [open-questions.md](open-questions.md)。

## 相关文档

- [平台契约](integration-contract.md)
- [路由](routing.md)
- [可观测](observability.md)
- [阶段](phases.md)
