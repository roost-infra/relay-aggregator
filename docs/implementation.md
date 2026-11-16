# 实现说明

状态：**Phase 1 / Phase 2 模拟实现完成。** 本文描述实现分支实际写下的代码、关键决策与验收方式，并明确哪些结论仍是模拟结论、不是生产结论。设计边界仍以 [PRD](PRD.md)、[架构](architecture.md)、[平台契约](integration-contract.md)、[计费状态机](billing-state-machine.md)、[路由](routing.md)、[安全](security.md)、[可观测](observability.md)、[阶段](phases.md) 为准。

实现分支基于设计分支 `cursor/design-skeleton-a68b`，设计文档内容未被改写；状态标签与验收状态在本文和 [phases.md](phases.md) 中更新。

## 范围与边界

已实现（模拟）：

- OpenAI 兼容 `POST /v1/chat/completions` 转发；`stream=true` 返回 `stream_not_supported`。
- 平台适配：Key introspect、余额预检、reserve / settle / release、按幂等键查询未知结果。真实平台路径、字段、错误码与幂等语义仍未知。
- 本地状态机、attempt 事实、结算、对账、outbox；outbox 与状态同一 Store 事务提交。
- 多上游目录、配置价格快照、cheapest / priority / latency-aware 选路、被动熔断、可选主动探活。
- 分阶段重试（仅连接前失败换上游）、总 deadline、退避抖动、三层并发限制。
- 安全：SSRF/DNS rebinding 防护、TLS 1.2+、证书校验、不跟随重定向、请求头白名单、请求体/响应体上限、日志字段白名单、指标标签限制。
- 结构化日志与进程内指标（Prometheus 文本格式）。
- Postgres 存储后端与 `migrations/0001_init.sql`。SQL 只有一份，通过根目录 `migrations/embed.go` 的 `embed.FS` 桥接给 `internal/storage/postgres`（Go embed 不能跨目录）。未在本机验证，默认跳过集成测试。
- 模拟平台、模拟上游与 `--simulate` 端到端演示。

未实现（保持设计范围之外）：

- 真实平台/上游调用、真实扣费、支付、用户/充值/积分主账。
- 流式响应（含 SSE、背压、流中 usage、取消传播）。
- embeddings、模型别名、价格自动同步、管理界面、用户侧用量查询。
- 生产可用性声明。真实平台接通前必须满足 [上线门禁](integration-contract.md)。

## 代码结构

```text
cmd/relay-aggregator/        组合根：真实配置模式 + --simulate 模拟模式
internal/config/             YAML 严格解析、校验、默认值、checksum、secret ref 校验
internal/observability/      字段白名单 JSON 日志、进程内指标 Registry
internal/id/                 UUIDv7 标识
internal/clock/              可注入时钟
internal/pricing/            整数金额算术（minor 单位、half away from zero、溢出拒绝）
internal/usage/              本地事实与 Store 接口 / 内存实现 / 状态机 / 成本汇总
internal/storage/postgres/   usage.Store 的 pgx 实现与迁移
internal/upstream/           目录与价格快照、健康/熔断、安全 HTTP 客户端、探活
internal/router/             纯内存选路（三种策略、平局规则、benchmark）
internal/billing/            平台 HTTP 客户端、预留/结算/释放、幂等查询、outbox、对账
internal/gateway/            HTTP 入口、请求管线、重试编排、健康检查器
internal/discovery/          上游模型自动发现（/v1/models、/api/pricing 元数据、可选 chat 验证）
internal/mock/platform/      契约级模拟平台
internal/mock/upstream/      OpenAI 兼容模拟上游
cmd/relay-discover/          发现工具 CLI
migrations/                  Postgres schema
```

依赖方向：`cmd → gateway → {upstream, router, billing, usage, observability, config}`；`router → upstream`；`billing → usage`；`usage`、`pricing`、`clock`、`id`、`config`、`observability` 不反向依赖。实现新增的 `id`、`clock`、`pricing`、`storage/postgres`、`mock/*` 都是显式补充，不改变原有包职责。

## 请求管线

1. 生成 `request_id`（UUIDv7），设置响应头 `X-Request-Id`；读取请求体（`max_body_bytes`）。
2. 解析 `model`、`stream`、`max_tokens` / `max_completion_tokens`、`messages`。
   - `stream=true` → 400 `stream_not_supported`，不调用平台、不调用上游。
   - 未知模型 → 400 `invalid_request`。
   - `require_max_tokens=true` 且缺少输出上限 → 400 `invalid_request`；输出上限 = min(请求值, `default_max_output_tokens`)。
3. 平台 introspect（`Authorization: Bearer`）。失败 fail closed：401 `unauthorized` 或 503 `platform_unavailable`；请求以 `auth_rejected` / `platform_unavailable` 状态落库。
4. 客户端幂等键（`Idempotency-Key` 头）：命中已存在请求时，进行中返回 409 `request_in_progress`；已结算/已释放/待对账返回 200 与结算元数据，不重放正文、不二次转发。
5. 余额预检：按「所有该币种候选中最高的下游收费 + `reservation_headroom_bps`」计算预留上界；余额不足直接 402 `insufficient_balance`（预检只是早拒绝，并发保护依赖平台 reserve）。
6. 预留：`reserve:{request_id}`；结果未知时先按键查询，查询无果则 503 `platform_unavailable`，不路由。
7. 纯内存路由：绑定同一配置版本与价格快照；无价/过期 → 503 `price_unavailable`；候选为空或全部熔断 → 503 `no_eligible_upstream`。路由失败时释放预留。
8. attempt 循环：
   - 只有 `pre_connect_failed` 允许在 `max_attempts` 与 deadline 内换上游（排除已失败上游，指数退避 + full jitter）。
   - `execution_unknown`、`response_started`（含 4xx/5xx/429）不换上游。
   - 每次 attempt 以 attempt 事实落库；连接前失败 `cost_status=not_applicable`，其余 `unknown`，禁止写 0。
9. 收口：
   - 成功且 usage 存在：billing 计算上游成本与下游收费，同一事务写 `settle_pending` + settlement + outbox；上游响应体原样返回。
   - 成功但 usage 缺失：写 `reconcile_pending` 与对账项，返回正文，不按 0 结算。
   - 已送出但结果未知/上游错误：`reconcile_pending`，分别返回 504 `upstream_unknown` / 502 `upstream_error`。
   - 全部 attempt 停在连接前：`release_pending` + outbox release，返回 502 `upstream_unavailable`。
10. outbox 工作器按幂等键重放 settle/release；平台确认才 ack；平台拒绝/冲突/过期转对账，不自动二次扣款。

请求状态机严格按 [billing-state-machine.md](billing-state-machine.md)：`received → auth_rejected | platform_unavailable | balance_rejected | reserve_pending`，`reserve_pending → reserve_unknown | reserve_rejected | reserved`，`reserved → release_pending | attempt_in_progress`，`attempt_in_progress → release_pending | reconcile_pending | settle_pending`，`settle_pending → settled | settle_unknown`，`settle_unknown → settled`，`reconcile_pending → settle_pending`，`release_pending → released | release_unknown`，`release_unknown → released`。Store 拒绝其它转移。

## 金额与计费

全部整数 minor 单位，无浮点；除不尽的除法 half away from zero；溢出返回错误、拒绝请求，不截断。

- 组件成本 = `round(tokens × minor_per_million / 1_000_000)`。
- 倍率：`charge = round(Σ组件成本 × multiplier_bps / 10000)`。
- 抽成：`charge = round(Σ组件成本 × (10000 + commission_bps) / 10000)`。
- 价差：下游组件价 = 上游组件价 + `spread_minor_per_million`，再按 token 计费。
- 预留 = 候选最高下游收费 × `(1 + reservation_headroom_bps)`。
- 毛利 = 下游收入 − 所有 attempt 的已知成本 − 其它已知成本；任一 attempt 成本未知时毛利状态为 `incomplete`、金额为空。

示例见 `internal/pricing/pricing_test.go` 与 `internal/usage` 测试，对应设计文档中虚构的 1000/500 token、1.20 倍率例子（上游成本 2000，下游收费 2400）。

## 路由

候选必须同时满足：目录中有该模型价格、币种等于平台返回的币种、价格快照未过期（`price_snapshot_ttl`）、熔断状态允许用户流量（closed 才可；open/half-open 不接用户流量）。

- cheapest：比较值 = 输入估算 + 输出上限的上游配置成本；最小者胜；平局依次健康分更高、priority 更小、upstream_id 字典序。权重不参与。
- priority：priority 最小的一组内按权重加权随机（权重和为 0 时等权）；RNG 可注入以便测试。
- latency-aware：`score = latency_bps × (ewma / min_ewma) + price_bps × (compare_cost / min_cost)`，小者胜；平局规则同 cheapest；缺任一系数时配置校验拒绝启用；无 EWMA 样本的候选使用 `latency_weights.default_latency`；延迟只来自快照，请求路径不探测。
- 10ms 只覆盖纯内存决策：`BenchmarkRouteDecision` 与 10000 次采样 p99 测试在 `internal/router`。本机（Apple M2）实测：cheapest 约 10µs/op、priority 约 14µs/op、latency-aware 约 18µs/op（各 20 上游 × 5 模型）；10000 次采样 p99 约 24–36µs，低于 10ms 预算。该数字不含鉴权、平台往返、JSON 解析和上游网络，系数与阈值仍未调优。

## 健康与重试

- 被动熔断：滚动窗口失败数/失败率触发 open；冷却后 half-open，只放行一个探活；连续成功 `half_open_successes` 次回 closed。
- 主动探活默认关闭（可能被上游收费）。开启后探活收到真实响应：`may_incur_cost=false` 时成本 `not_applicable`（不写 0），为 true 时成本 `unknown` 并写对账项。
- 429/5xx 已到达上游，默认不换；`switch_after_send` 校验为必须 false。
- 并发限制：全局 `max_in_flight`、每 subject `max_in_flight_per_subject`（gateway），每上游 `max_in_flight`（upstream client）。

## 安全

- 上游 base URL 只允许 https，拒绝 userinfo；解析出的每个 IP 都要通过拒绝表（私网、回环、链路本地、组播、保留、云元数据等，含 IPv4-mapped IPv6）；拨号时按已校验地址连接，TLS 仍按配置主机名校验；默认不跟随重定向；TLS 1.2+，无跳过校验选项。
- 发往上游的头部只有 `Content-Type`、`Accept`、本服务生成的 `X-Request-Id` 与该上游 `Authorization`；下游 `Authorization`、`Cookie`、转发链头不转发。
- 日志只输出 `Fields` 白名单字段，正文、密钥、原始 Authorization 无写入路径；指标标签不使用 `subject_ref`、`request_id`、`attempt_id`。
- 请求体与响应体都有上限；deadline 与上游超时取小。
- 配置只接受 `secret://` 引用；`secret://env/NAME` 本地开发解析，`secret://placeholder/...` 不解析。仓库无真实密钥。

## 新增错误码

[integration-contract.md](integration-contract.md) 提议的错误码之外，实现新增（仍为 relay 自身错误码，不是平台错误码）：

| 代码 | HTTP | 含义 |
| --- | --- | --- |
| `invalid_request` | 400 | 请求体、模型或参数不合法 |
| `request_too_large` | 413 | 请求体超过 `max_body_bytes` |
| `rate_limited` | 429 | 进程或 subject 在途超限 |
| `request_in_progress` | 409 | 同客户端幂等键的请求仍在进行 |
| `upstream_unavailable` | 502 | 所有 attempt 都停在连接前，已 release |
| `upstream_error` | 502 | 上游返回非 2xx，成本未知，已进对账 |
| `internal_error` | 500 | 本地状态/配置故障 |
| `not_found` | 404 | 未知路径 |

成功响应不重写正文；`settlement_pending` 不改变已成功返回的正文。

## 配置扩展

在保持示例形状的前提下，实现新增了以下字段（均已在 `configs/aggregator.example.yaml` 中给出示例）：

- `server.metrics_listen`：可选的独立指标监听地址；空字符串关闭。
- `storage.backend`：`memory`（仅模拟/测试）或 `postgres`；`postgres` 时 `postgres_dsn_secret_ref` 必填。
- `routing.circuit_breaker`：窗口、失败阈值、失败率、冷却、half-open 成功次数。
- `routing.latency_weights`：latency-aware 的显式系数与缺省延迟。
- `upstreams[].health_check`：主动探活配置（默认关闭）与 `may_incur_cost`。
- `models[].strategy`：按模型的策略覆盖；`models[].spread_minor_per_million` / `commission_bps` 用于价差/抽成模式。

配置解析严格：未知键、`switch_after_send=true`、`reject_stream=false`、`allow_degraded_balance_deduct=true`、非 https 上游、绕过 TLS 校验的键都会导致启动失败。

## 模拟模式

```bash
go run ./cmd/relay-aggregator --simulate --config configs/aggregator.example.yaml
```

模拟模式启动进程内模拟平台与模拟上游，把配置中的平台/上游 base URL 覆盖为回环测试服务，使用内存 Store、放行回环的测试 IP 策略和内存 secret。模拟平台接受 `sk-simulated-key`，模拟上游按脚本返回 OpenAI 兼容响应。该模式只能用于演示与验收，不能指向真实平台或真实上游。

`--simulate` 模式会打印明确警告，并且不会连接任何外部网络服务。

### 真实上游 + 模拟计费平台（`--mock-platform`）

在 Kamer 平台契约还没确认时，可以先用 `--mock-platform` 验证真实上游转发：进程内只启动模拟平台（单用户 `mock-user`，下游 key `sk-mock-downstream-key`），上游则使用配置文件里的真实站点，`--storage memory` 可覆盖存储后端。示例配置见 `configs/fyt.example.yaml`。

该模式的下游余额、预留和结算都是模拟的，**不产生真实用户账单**；真实扣费仍要等正式平台适配器。FYT 的接入边界见根 README。

## 上游模型自动发现（工具，非运行期同步）

`cmd/relay-discover` 面向「已经拿到候选站 base_url 和密钥」的场景，一次性离线探测并生成配置片段：

- `GET {base_url}/v1/models`：自动发现站点支持的模型（处理 base_url 带不带 `/v1` 两种情况，去重排序）。
- 可选 `GET {origin}/api/pricing`：只报告 NewAPI/OneAPI 风格的 `model_ratio`/`completion_ratio` 等原始元数据，**不**把 ratio 自动换算成计费价。
- 可选 `--test-chat`：发一条 `max_tokens` 很小的 chat completion，验证站点真实可用并记录延迟/token。
- `--prices` 运营方价格表 + `--out`：生成只包含「已定价模型」的 `upstreams`/`models` YAML 片段；未定价模型只在警告里出现，不会以 0 价格进入路由。

安全：探测使用与 upstream 客户端相同的 https/SSRF/DNS rebinding 防护，不跟随重定向，错误信息会截断并脱敏 `sk-`/`Bearer`；密钥只从环境变量读取。

边界：它不会自动发现「全网上未知的新站点」（需要种子列表），不会自动启用上游或自动付款，生成的配置需要人工合并并重启。运行期价格自动同步（带版本/TTL 的快照）仍是 Phase 3 待做项。

## 验收映射

| phases.md 验收项 | 实现/测试位置 |
| --- | --- |
| 无效 Key / 余额不足 / 平台超时都拒绝，上游 0 请求 | `internal/gateway` e2e |
| `stream=true` 被拒绝 | `internal/gateway` handler/e2e |
| reserve/settle/release 按幂等键重放 | `internal/billing` + `internal/mock/platform` |
| 两个 worker 并发 settle 只生效一次 | `internal/billing` 并发测试 |
| outbox 提交后“崩溃”，重启只结算一次 | `internal/billing` 崩溃恢复 + `internal/gateway` e2e |
| 送出后失败不再发第二个上游请求 | `internal/gateway` e2e |
| 用量缺失 → 待对账，金额为空 | `internal/billing` / `internal/usage` 测试 |
| cheapest 选低价、无价/过期不选、连接前失败换上游、open 不接流量、half-open 不接用户流量 | `internal/router` + `internal/gateway` e2e |
| 10ms 只覆盖内存决策 | `internal/router` benchmark 与 p99 测试（本机 p99 约 24–36µs） |
| SSRF、头部隔离、日志脱敏 | `internal/upstream`、`internal/observability`、gateway 测试 |
| 空入口可编译、vet、gofmt | CI 与本地命令 |

结论措辞保持：**模拟通过，不是生产可用。** 真实平台路径/字段/幂等语义、TTL 与迟到结算、最小单位与舍入、上游失败计费规则等仍是 [待确认](open-questions.md) 项。

## 已知限制与未验证项

- Postgres 后端代码与 migration 已写，但本机没有 Postgres/Docker 环境；集成测试由 `TEST_POSTGRES_DSN` gate，默认 skip。未验证即为未验证，不声称已在 Postgres 上跑通。
- 真实 Kamer 平台不存在，`internal/billing` 的平台 HTTP 客户端只对着提案契约与模拟平台验证。
- 上游探活是否收费未知，因此默认关闭；开启时按未知成本进对账。
- 流式、embeddings、价格同步、管理界面不在本实现内。
- 本地内存 Store 不跨进程持久化；真实部署必须使用 Postgres 后端。
- 客户端幂等键命中已结算请求时只返回结算元数据，不重放 completion 正文（设计提案的限制）。

## 相关文档

- [实现计划](implementation-plan.md)
- [阶段验收](phases.md)
- [平台契约](integration-contract.md)
- [计费状态机](billing-state-machine.md)
- [路由](routing.md)
- [安全](security.md)
- [可观测](observability.md)
- [待确认](open-questions.md)
