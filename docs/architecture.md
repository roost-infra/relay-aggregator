# 架构

阅读时先看标签。**已知事实**是本次可以确认的约束。**设计提案**是交接用方案。**待核实**还不能写成已对接或已达标。

Phase 1 / Phase 2 的模拟实现已完成：进程会监听、转发、鉴权并按提案契约调用模拟平台，outbox 与状态机已落地。仍**没有接真实 Kamer 平台或真实上游**，图中的平台路径与上游调用只对着模拟服务验证；不声称生产可用。实现结构见 [实现说明](implementation.md)。

## 已知事实

- Kamer 已有用户平台、API Key、充值和积分计费。本仓库不重建这些能力。
- 本仓库只承担纯转发和智能路由这一层。
- 现有平台的仓库和 API 未知。下文出现的平台调用都是提案。
- 下游目标协议是 OpenAI 兼容 API。MVP 入口是 chat completions。embeddings 在后续。
- 上游是多个兼容中转站，例如 NewAPI、OneAPI 或其他兼容站。具体地址和密钥尚未接入。
- 默认分支初始提交是 `b41ed88fff60e97666c8882e8740356ed11043ec`，只有初始 README。

## 设计提案

### 组件

```mermaid
flowchart LR
  client["下游客户端"]
  gw["Gateway"]
  bill["Billing Adapter"]
  router["Router"]
  up["Upstream Manager"]
  usage["Usage"]
  obs["Observability"]
  platform["现有用户平台"]
  upstreams["上游中转站"]
  db["Postgres 本地状态"]
  redis["Redis 可选缓存"]

  client --> gw
  gw --> bill
  gw --> router
  gw --> usage
  gw --> obs
  bill --> platform
  bill --> db
  usage --> db
  router --> up
  up --> upstreams
  up --> redis
  up --> db
```

Gateway 接收请求、做准入、组装响应。Router 在内存快照上选上游并读取熔断状态。Upstream Manager 保管配置、健康和价格快照，将来才发起上游 HTTP。Billing Adapter 调用平台并写下本地结算状态。Usage 记录 attempt 事实。Observability 提供日志、指标和追踪，不参与决策。

Postgres 保存请求、attempt、outbox、结算状态和配置版本。它不保存用户主数据和余额。Redis 若启用，只放缓存和限流计数。

依赖方向和包列表见 [modules.md](modules.md)。技术取舍见 [tech-choices.md](tech-choices.md)。

### 预留与结算时序

平台路径是提案，见 [integration-contract.md](integration-contract.md)。下图假定平台提供 reserve / settle。

```mermaid
sequenceDiagram
  participant C as 下游
  participant G as Gateway
  participant B as Billing Adapter
  participant P as 现有平台
  participant R as Router
  participant U as 上游
  participant DB as Postgres

  C->>G: chat completions
  G->>P: 鉴权并做余额预检
  alt 平台不可用或响应不可识别
    G-->>C: 拒绝，fail closed
  else 预检判定余额明显不足
    G-->>C: 拒绝
  else 预检通过
    G->>B: 按 request_id 预留上界
    B->>P: reserve，幂等键 reserve:request_id
    P-->>B: reservation_id
    G->>R: 纯内存选路
    R->>U: 转发，Authorization 只用该上游密钥
    U-->>G: 响应、失败或未知
    G->>DB: 同一事务写结算状态和 outbox
    G-->>C: 成功正文或错误
    Note over G,P: 响应可以先返回。工作器之后用 settle:request_id 重放，直到平台确认或进入对账
  end
```

余额预检只决定早拒绝。预检通过不等于额度已被原子留住。outbox 提交成功之后，即使进程马上退出，重启仍用同一 settle 键重放。结算效果依赖平台遵守幂等键。网络上的上游执行做不到 exactly once。

金额、状态和崩溃路径见 [billing-state-machine.md](billing-state-machine.md)。

### 故障时序

```mermaid
sequenceDiagram
  participant G as Gateway
  participant U1 as 上游 A
  participant U2 as 上游 B
  participant B as Billing

  G->>U1: 连接尚未建立就失败
  Note over G: 阶段为连接前，预算内可以换上游
  G->>U2: 第二次尝试
  U2-->>G: 已经发出，随后超时或在首字节后断开
  Note over G: 发送后未知，以及首字节之后，都停止自动换上游
  G->>B: usage 或成本未知则待对账
  Note over B: 金额不写 0；客户端断开也不 release
```

阶段规则、429 / 5xx 和 `stream=true` 见 [routing.md](routing.md)。日志与指标见 [observability.md](observability.md)。URL 与头部约束见 [security.md](security.md)。

### 本地存什么

| 记录 | 用途 | 不用于 |
| --- | --- | --- |
| `subject_ref` | 平台返回的主体引用 | 用户资料、密码、余额 |
| request | 一次下游请求的状态 | 对话正文 |
| attempt | 一次上游尝试的阶段、用量和成本状态 | 代替平台扣费 |
| settlement | 下游收费状态 | 第二本余额账 |
| outbox | 与状态同事务的平台操作 | 存放 prompt |
| config version | 一次请求绑定的配置版本 | 未确认的实时抓价 |

## 待核实

- 平台是否真有预留接口，以及 TTL 到期后的行为。
- 上游失败请求是否收费，探活是否收费。
- 「不垫资采购额度」能否成立。上游可能仍要预付。
- 10ms 只是内存决策目标。本仓库未测量。

生产可用的判断条件在 [phases.md](phases.md)。未确认项汇总在 [open-questions.md](open-questions.md)。

## 相关文档

- [PRD](PRD.md)
- [模块](modules.md)
- [平台契约](integration-contract.md)
- [计费状态机](billing-state-machine.md)
- [路由](routing.md)
- [安全](security.md)
- [可观测](observability.md)
- [技术选型](tech-choices.md)
