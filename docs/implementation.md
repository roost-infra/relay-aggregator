# 实现说明

状态：**Phase 1 / Phase 2 模拟实现完成。** 本文描述实现分支实际写下的代码、关键决策与验收方式，并明确哪些结论仍是模拟结论、不是生产结论。设计边界仍以 [PRD](PRD.md)、[架构](architecture.md)、[平台契约](integration-contract.md)、[计费状态机](billing-state-machine.md)、[路由](routing.md)、[安全](security.md)、[可观测](observability.md)、[阶段](phases.md) 为准。

实现分支基于设计分支 `cursor/design-skeleton-a68b`，设计文档内容未被改写；状态标签与验收状态在本文和 [phases.md](phases.md) 中更新。

## 范围与边界

已实现（模拟）：

- OpenAI 兼容 `POST /v1/chat/completions` 转发，支持非流式 JSON 与 `stream=true` 的 SSE 转发。
- 流式：注入 `stream_options.include_usage`、逐行转发 `data:` 行并 flush、解析流中 usage、空闲超时、客户端取消后按已交付内容结算；usage 缺失时用 token 估算兜底。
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
- 流式背压与跨行缓冲的进一步调优；当前实现只转发 `data:` 行并在每次写出后 flush，不做应用层积压控制。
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
internal/memory/            causal-memory MCP 客户端、console token 签发、per-org token 缓存
internal/mock/platform/      契约级模拟平台
internal/mock/upstream/      OpenAI 兼容模拟上游
cmd/relay-discover/          发现工具 CLI
migrations/                  Postgres schema
```

依赖方向：`cmd → gateway → {upstream, router, billing, usage, observability, config}`；`router → upstream`；`billing → usage`；`usage`、`pricing`、`clock`、`id`、`config`、`observability` 不反向依赖。实现新增的 `id`、`clock`、`pricing`、`storage/postgres`、`mock/*` 都是显式补充，不改变原有包职责。

## 请求管线

1. 生成 `request_id`（UUIDv7），设置响应头 `X-Request-Id`；读取请求体（`max_body_bytes`）。
2. 解析 `model`、`stream`、`max_tokens` / `max_completion_tokens`、`messages`。
   - `stream=true` 时按 SSE 转发；若客户端未设置 `stream_options.include_usage`，且 `stream.enforce_include_usage=true`，注入 `include_usage: true`，其余字段原样保留。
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
   - 成功且 usage 存在：billing 计算上游成本与下游收费，同一事务写 `settle_pending` + settlement + outbox；非流式响应体原样返回，流式已逐行转发。
   - 成功但 usage 缺失（非流式）：写 `reconcile_pending` 与对账项，返回正文，不按 0 结算。
   - 流式结束（含 `[DONE]`、缺失 `[DONE]`、客户端取消）：有 usage 用 usage；没有则用「请求消息的输入估算 + 已转发内容长度 / 4」兜底并照常 `Settle`。平台契约暂未提供 `usage_status`，因此该近似只记录在日志与 attempt 事实中。
   - 已送出但结果未知/上游错误：`reconcile_pending`，分别返回 504 `upstream_unknown` / 502 `upstream_error`。流式一旦向客户端写出字节，不再改写为 JSON 错误信封。
   - 全部 attempt 停在连接前：`release_pending` + outbox release，返回 502 `upstream_unavailable`。
10. outbox 工作器按幂等键重放 settle/release；平台确认才 ack；平台拒绝/冲突/过期转对账，不自动二次扣款。

在步骤 4/5 之间（鉴权与 org 解析之后、压缩与预留之前），若 `memory.enabled=true`：用最后一条 user 文本调用 `search_memory`，成功则把结果前置到最后一条 user 消息（system/tools 不变）；检索失败不改变请求。响应成功后再异步写记忆（见下节）。

请求状态机严格按 [billing-state-machine.md](billing-state-machine.md)：`received → auth_rejected | platform_unavailable | balance_rejected | reserve_pending`，`reserve_pending → reserve_unknown | reserve_rejected | reserved`，`reserved → release_pending | attempt_in_progress`，`attempt_in_progress → release_pending | reconcile_pending | settle_pending`，`settle_pending → settled | settle_unknown`，`settle_unknown → settled`，`reconcile_pending → settle_pending`，`release_pending → released | release_unknown`，`release_unknown → released`。Store 拒绝其它转移。

## 金额与计费

全部整数 minor 单位，无浮点；除不尽的除法 half away from zero；溢出返回错误、拒绝请求，不截断。

- 组件成本 = `round(tokens × minor_per_million / 1_000_000)`。
- 倍率：`charge = round(Σ组件成本 × multiplier_bps / 10000)`。
- 抽成：`charge = round(Σ组件成本 × (10000 + commission_bps) / 10000)`。
- 价差：下游组件价 = 上游组件价 + `spread_minor_per_million`，再按 token 计费。
- 长上下文档位/高峰：先按 prompt token 选第一个 `max_input_tokens` 覆盖的 tier，再用请求开始时间在窗口时区里取第一个匹配的 `peak_window`，倍率作用于全部组件。预留用「估算输入 + 请求开始时间」，结算用「实际 PromptTokens + 原始请求开始时间」，跨过高峰边界由开始时间决定。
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
- `stream.enforce_include_usage`：缺省 `true`；缺省注入 `stream_options.include_usage`，客户端显式值不覆盖。
- `stream.idle_timeout`：缺省 `60s`；上游两行 SSE 之间的最长空闲时间。
- `upstreams[].health_check`：主动探活配置（默认关闭）与 `may_incur_cost`。
- `models[].strategy`：按模型的策略覆盖；`models[].spread_minor_per_million` / `commission_bps` 用于价差/抽成模式。

配置解析严格：未知键、`switch_after_send=true`、`allow_degraded_balance_deduct=true`、非 https 上游、绕过 TLS 校验的键都会导致启动失败。

## 上下文压缩与主动前置压缩（preflight）

`context_compression` 段的 reactive 路径（nudge → 模型调用 compress）已实现并保持默认行为。
新增的 `context_compression.preflight` 是从 billion-context `preflightCompress` 移植的
**主动前置压缩**：payload 超过窗口软目标时，relay 在转发主请求之前自己折叠多个可行区间，
一轮只发一次非流式摘要请求，循环到回到目标以内或本轮收益不足。

- **触发**：`payload = ContextTokens + system/tools 开销`；`target = window * target_pct`
  （默认 75%）、`wall = window * wall_pct`（默认 95%）。只在 `payload > target` 时运行，
  每轮重新评估；`payload <= target` / 本轮节省 `< min_gain_tokens` / `max_rounds` 用尽即停止。
- **选区间**：只取 `core.ViableRanges`（≥200 token）、ref 可解析且未被 `DeadRefs` 墓碑化的
  区间；hard-protected / 最近保护区 / 已覆盖区间由内核的 `buildCompressibleRanges` 排除。
  排序为 cache-safe 优先、token 降序（largest-first）；超过硬墙时放松最近保护区
  （`PreserveRecentMessages/Tokens=0` 重跑一次纯函数 `ProcessTurn`）。
- **一轮一次摘要调用**：engine 生成 `PreflightPlan.RequestBody`（同一会话、每条消息带
  `[ref=mNNNNN]`、末尾显式区间清单、`stream=false`、无 tools、关闭 thinking、有界输出预算）；
  gateway 用主请求同一上游/模型/auth headers 发出，解析 `{"summaries":[...]}` 后调用
  `engine.ApplyPreflight`。整批用一次 `core.ApplyCompression` 原子提交，整批被拒时逐区间
  best-effort。失败一律 fail-open：保留当前 body（通常原样）继续转发。
- **缓存保护**：fold 从区间起点改写字节，因此会失效该点之后的 cached 前缀。cache-safe
  区间（起点在最后一个 cache breakpoint 之后）无条件参与；会改写已缓存前缀的区间只有在
  `savedTokens >= (w-r)*T` 时才进入软带轮次，否则整轮跳过（`cache_cost_exceeds_saving`）。
  超过硬墙时缓存让位于可用性。重渲染保留稳定 system anchor、`foldCacheMarks` 扩展后的
  `cache_control` 计划与 doctrine/tools 面，不注入 nudge/directive。
- **计费/用量**：摘要调用是真实上游成本。gateway 把每次调用作为独立 attempt 落库，并在
  settle 时把已知成本并入 `UpstreamCostMinor`；成本未知则置 nil（`margin_incomplete`），
  不隐藏成本。不产生任何工具计费。
- **外部摘要 provider（可选）**：`preflight.summary_provider.enabled=true` 时摘要调用改发
  独立 `base_url`/`model`/`api_key_env`（默认官方 DeepSeek `deepseek-flash`，OpenAI 或
  Anthropic 线格式），主请求仍走正常上游。摘要响应只被解析、永不返回客户端；密钥只以
  环境变量名配置、调用时解析，不进入日志/错误/attempt 行。外部 body 显式关闭
  DeepSeek thinking，保证一次调用只产出 JSON 摘要；`fallback_to_main=true` 时 engine 额外
  预渲染主协议/客户端 model 的 fallback body。外部响应 usage 按
  `price.*`（major currency / 1M tokens；默认 DeepSeek off-peak）换算为 minor 后作为独立
  已知成本并入 `UpstreamCostMinor`，未知则为 nil。`fallback_to_main=false`（默认）时外部
  失败即 fail-open 原样转发；true 时用主上游对同一轮再试一次。
- **默认关闭**：`preflight.enabled` 与 `summary_provider.enabled` 均默认 false；不配置时
  行为与现网完全一致。

验收映射：`internal/context/engine/preflight_test.go`（触发、largest-first、batch/rounds、
protected/recent、cache-cost 跳过与硬墙穿越、原子提交、前缀稳定、解析、配置校验）、
`internal/context/engine/preflight_summary_provider_test.go`（外部 provider 的 body
重新渲染、跨协议翻译、模型覆盖、配置校验）、
`internal/gateway/preflight_e2e_test.go`（Chat/Anthropic 非流式折叠、流式先 preflight 再主流、
under-target 零摘要调用、fail-open、多轮、attempt/cost 记账、默认关闭）、
`internal/gateway/preflight_summary_provider_e2e_test.go`（双 mock server：外部摘要替代主上游、
openai/anthropic 路由与 auth、跨协议、流式/非流式、fallback、fail-open、成本记账、无密钥泄漏）、
`internal/summary/summary_test.go`（URL/env 校验、auth/base/model 路由、usage/价格换算、
失败成本未知、redirect、无密钥泄漏）、
`internal/config/preflight_test.go`、`internal/config/summary_provider_test.go`（缺省值、
部分段、非法值拒绝）。

### 外部摘要 provider 的 live 验证（可选，会向 DeepSeek 产生一次真实调用）

```bash
# 只验证 provider 的 base_url/model/auth/usage/cost 通路，不启动 relay：
DEEPSEEK_API_KEY=... go test -tags=live ./internal/summary -run TestLiveSummaryProvider -count=1 -v

# 本地跑 relay（先把 configs/aggregator.example.yaml 的
# context_compression.preflight.enabled 与
# context_compression.preflight.summary_provider.enabled 都改为 true；
# 再用一个长会话请求触发 payload > target）：
DEEPSEEK_API_KEY=... go run ./cmd/relay-aggregator --config configs/aggregator.example.yaml
```

`live` 测试默认不参与 `go test ./...`；没有 `DEEPSEEK_API_KEY` 时会 skip。两次调用都只连
官方 DeepSeek API，不触碰生产 relay 或生产数据。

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
- `--price-book <url|file>`（billing V2）：直接读取控制台内部价格书（JSON/YAML，含 retail 与 CNY cost；HTTP 可用 `--price-book-token` 或 `ROOST_PRICE_BOOK_TOKEN` 认证）。组件对象形状（`{retail_minor_per_million, cost_minor_per_million, cost_currency}`）与公开投影的数字形状都接受。生成规则：`*_minor_per_million` = retail、`cost_*_minor_per_million` = cost（仅输出配置过的组件，缺省 = retail）、`currency: CREDIT`、`pricing_mode: retail` 且**不生成** `downstream_multiplier_bps`；价格书的 tiers/peak 写入 `models[]` 的 `tiers`/`peak_windows`。片段注释带 price book version/hash/settings_version，并直接输出顶层 `billing.price_version`（合并进现有 `billing` 段），reserve 时原样发送以锁定 lease 版本。

安全：探测使用与 upstream 客户端相同的 https/SSRF/DNS rebinding 防护，不跟随重定向，错误信息会截断并脱敏 `sk-`/`Bearer`；密钥只从环境变量读取。

边界：它不会自动发现「全网上未知的新站点」（需要种子列表），不会自动启用上游或自动付款，生成的配置需要人工合并并重启。运行期价格自动同步（带版本/TTL 的快照）仍是 Phase 3 待做项。

## Roost 工具按次计费（Phase 2）

实现位置：

- `internal/tools/billing.go`：`Price`、`Charge`、micro→minor 舍入、预留上界计算。金额单位是 micro-credit（1 minor = 1000 micro；1 credit = 1,000,000 micro）。
- `internal/tools/registry.go`：registry 在 `Pricing` 非 nil 时进入可计费模式，只广告启用且单价 > 0 的工具；没有价格、`enabled: false`、单价为 0 的工具不注入、不执行，`Warnings()` 返回内容无关的启动告警。`Pricing` 为 nil 时保持 Phase 1 免费行为，照常执行但不产生账单。
- `internal/gateway/tool_loop.go`：每个成功且 `Billable=true` 的 provider 结果只追加一条 `tools.Charge`（provider 内部重试仍只返回一个 Result），并汇总到 `loopResult.ToolCharges`；失败/重试不追加。
- `internal/gateway/pipeline.go`：预留金额 = token 预留 + `max_calls_per_request × 已广告工具最高单价`（向上取整）。工具关闭、模型不在 allowlist、免费模式都不加。结算 plan 带上 `ToolCharges`，金额由 billing 统一计算。
- `internal/billing`：`SettlePlan.ToolCharges` 与 token 费用相加后只产生一笔 `settle:{request_id}`；明细写入 settlement/outbox，经 `platform_http` 随 settle JSON 发送 `tool_charges`，重试使用同一幂等键和同一明细。
- `migrations/0005_tool_charges.sql`：settlement 与 outbox 的 JSONB 明细列，默认 `[]`，旧行不受影响。

计费/安全规则：成功调用才计费；`amount_minor` 已包含工具费用；`provider_cost_micro` 只用于毛利报表，不进入 token 上游成本；工具参数与结果内容不落新日志字段；没有价格时宁可不执行也不免费执行（显式 `pricing: {}` 才回到 Phase 1 免费模式）。

## 压缩节省分成与控制台结算对象（Phase 3）

- **唯一配置键**：`context_compression.savings_share_bps`（basis points，默认 `2500`，范围 `[0,10000]`）。`billing_mode=original` 时，客户端按原始 input 估算 +2% 缓冲计费，节省按契约反事实口径 `before_b − after` 计算，再按该比例把节省的 input tokens 返还给用户；`0` = 平台保留全部，`10000` = 全部返还，客户端只付压缩后的上游实际用量（此时 2% 原始估算缓冲不再叠加）。
- **传播**：`internal/config` → `cmd/relay-aggregator` 的 `engineConfigFrom` → `engine.ContextCompressionConfig.SavingsShareBPS`。引擎用指针区分「未配置 = 默认 3000」与显式 `0`；`Settle`/`settleInfo` 都读取同一个解析值，不再使用硬编码常量。
- **自动结算对象**：`internal/billing` 在写入 outbox 前，用与 charge 完全相同的有效 input 单价（rate card 长上下文档位/峰谷价，否则 flat price）计算 `user_share_minor`，并从 `SettlePlan.CompressionChargeMinor` 取 `summary_cost_minor`。`SettleRequest`/`platform_http` 的可选 `compression` 对象包含 `applied`、`original_input_tokens`、`compressed_input_tokens`、`saved_tokens`、`user_share_tokens`、`user_share_minor`、`summary_cost_minor`；无压缩时整体省略，保持旧 wire shape。
- **outbox 重试**：`migrations/0006_compression_accounting.sql` 给 outbox 增加可空 `compression` JSONB 列；行内保存最终对象，重试原样重放，不会因为重新计算而漂移。内存 store 深拷贝同一指针字段。
- **网关**：`loop.Compression` 是单一来源；非流式与流式（settle plan，不写 header）都把同一对象挂到 `billing.SettlePlan`。响应头 `X-Roost-Compression-*` 从该对象的字段读取，不再单独重算。压缩未生效、shadow、fail-open 均不出现该对象。
- 验收映射：`internal/config/context_compression_test.go`（默认/override/显式 0/范围校验）、`cmd/relay-aggregator/context_test.go`（config→engine 传播）、`internal/context/engine/savings_share_test.go`（默认/覆盖/100% floor/0%）、`internal/billing/outbox_test.go` 与 `platform_http_test.go`（outbox 持久化、有效档位价、wire JSON、无压缩省略）、`internal/gateway/compression_e2e_test.go`（三种协议 + 流式/非流式 settle 对象与平台 body）。

## 结算用量统计与控制台按日看板（Phase 4）

- **契约**：settle 请求新增可选 `usage` 对象（`model`、`requests`、`input_tokens`、`output_tokens`、`cache_read_tokens`、`cache_write_tokens`、`upstream_cost_minor`）。`requests >= 1`，其余数值 `>= 0`；`model` 去除首尾空白且不超过 200 字符；未知上游成本省略而不是写 0；未提供或全 0 时整个字段省略。
- **金额一致性**：网关在压缩结算字段合并之后，用 `plan.Usage`（billing 实际收费的用量，压缩时是分成后的 charge 用量）构造对象；流式使用 `tokenUsage`，与非流式口径一致。`upstream_cost_minor` 取 `plan.UpstreamCostMinor`（已知才出现）。
- **持久化与重放**：`SettleRequest`/`platform_http` 发送 `usage`；`internal/billing` 在 settle 事务中把规范化后的对象写入 outbox；`migrations/0007_settlement_usage.sql` 给 outbox 增加可空 `usage` JSONB 列，重试原样重放。
- **兼容**：`tool_charges`、`compression` 与既有金额字段不变；`usage` 只是新增可选字段。校验失败返回 `ErrInvalidPlan`，不写 settlement/outbox，请求状态不变。
- 验收映射：`internal/billing/usage_stats_test.go`（类型 JSON、settle 持久化、模型 trim、全 0/缺失省略、校验、重试重放、压缩/工具字段共存）、`internal/billing/platform_http_test.go`（wire JSON、省略、适配层校验）、`internal/gateway/usage_stats_e2e_test.go`（非流式与流式 model/tokens/upstream cost）、`internal/storage/postgres/usage_stats_test.go`（JSONB 编解码与迁移列）。


## 因果记忆适配器（causal-memory）

`internal/memory` 是可选、默认关闭的 causal-memory 适配器，配置在顶层 `memory:`。端点与 token 签发已在 [平台契约](integration-contract.md) 记录为验证事实。

- **MCP 客户端**（`internal/memory/mcp.go`）：Streamable HTTP JSON-RPC 2.0；进程内 `initialize` 一次（mutex 保证并发只初始化一次），随后 `tools/call`。支持 JSON 与 SSE 两种响应 framing；`Accept: application/json, text/event-stream`；每次调用有 timeout。401 会失效缓存 token 并只重签重试一次。
- **token 签发**（`internal/memory/mint.go`）：`POST {console_url}/internal/v1/products/causal-memory/tokens`，body `{"org_id":...}`。HMAC-SHA256 签名 canonical request 为 `service\nTS\nnonce\nPOST\npath\nsha256(body)`，默认路径包含 console 基址前缀；401/403 时按去掉基址的相对路径重试一次以兼容代理剥离。响应只解析 `token`，不记录、不回显；错误只带稳定 code/HTTP status，不带 body 或 token。
- **token 缓存**（`internal/memory/token.go`）：per-org、mutex、TTL（默认 1h）、有界（默认 1024，按最早过期淘汰）、并发同 org 合并为一次 mint；401 只在被拒 token 仍是当前值时才删除。
- **检索注入**（`internal/gateway/memory.go`）：鉴权/org 解析后、压缩/预留守之前调用 `search_memory`，query 来自最后一条 user 文本（≤2000 字符）。结果加不可信声明并包在 `<roost-memory>...</roost-memory>`（`inject.header`/`inject.format` 可配），**前置到最后一条 user 消息**；system、tools 和更早的历史逐字节保持，因此不破坏缓存锚点。Chat/Anthropic/Responses 三种入参形状分别处理，注入后仍是合法 JSON。检索失败、解析失败、无可注入位置均 fail-open 返回原始 body。
- **异步写入**：仅成功响应（非流式）或成功完成的流式响应触发；失败/流中断不写。`record_decision` 用最后 user 文本 + assistant 文本生成短摘要；`remember` 用最近 ≤20 条、≤4000 字符的 user/assistant 消息拼成一段对话文本（工具入参 `messages` 是单个字符串，由服务端 LLM 抽取事实/因果边）。写入在独立 goroutine 中带 timeout，永不阻塞响应；流式 assistant 文本由 `sseWriter` 的有界 capture 提取，不改变转发的 SSE 字节。
- **计费**：relay **不**为记忆调用生成 `tool_charges`，也不额外收记忆费；causal-memory 网关对每次 `tools/call` 按其既有规则计 1 credit（`initialize` 免费），主请求仍只按正常 token 结算。这样不会产生重复记忆费用。
- **日志**：只新增 `memory_retrieved_count`、`memory_injected_tokens`、`memory_injected_chars`、`memory_write_status`、`memory_duration_ms` 白名单字段；token、prompt、记忆正文、MCP/console 响应体都没有写入路径。
- **模型决策模式**（`memory.mode=model_decided`）：关闭上述自动检索与自动写回。`internal/memory/provider.go` 把 MCP 客户端包装成 `memory_search`/`memory_write`/`memory_skip` 三个免费工具，经现有 tool loop 执行；`memory_write` 仅在模型调用时写 `record_decision`（`kind=decision`）或 `remember`（`kind=remember`）。注册表通过 `tools.Options.FreeTools` 在 priced 模式也广告这些工具，`ChargeFor` 返回 false、不产生 `tool_charges`。`memory.require_session`（model_decided 缺省 true）要求请求带显式 session header（默认 `X-Roost-Session`）才注入记忆工具；无 session 时工具被过滤且不执行任何自动记忆操作，绝不按内容指纹推断会话。
- **默认关闭**：`memory.enabled=false` 时 client 为 nil，Gateway 走原始字节路径，不发起任何记忆网络调用。

验收映射：`internal/memory/memory_test.go`（HMAC 签名/path/body、token 缓存命中/过期/401/有界/并发、initialize 一次、tools/call、SSE、错误不含 token/内容）、`internal/config/memory_test.go`（默认值、显式值、URL/env/TTL/timeout/format 校验）、`internal/gateway/memory_e2e_test.go`（Chat/Anthropic/Responses 注入位置、system/instructions 不变、fail-open、write disabled/failed/success、流式写入、日志无内容/密钥）。

## 验收映射

| phases.md 验收项 | 实现/测试位置 |
| --- | --- |
| 无效 Key / 余额不足 / 平台超时都拒绝，上游 0 请求 | `internal/gateway` e2e |
| `stream=true` 的 SSE 转发、usage 解析、缺失 `[DONE]`、客户端取消结算 | `internal/upstream` + `internal/gateway` e2e |
| reserve/settle/release 按幂等键重放 | `internal/billing` + `internal/mock/platform` |
| 两个 worker 并发 settle 只生效一次 | `internal/billing` 并发测试 |
| outbox 提交后“崩溃”，重启只结算一次 | `internal/billing` 崩溃恢复 + `internal/gateway` e2e |
| 送出后失败不再发第二个上游请求 | `internal/gateway` e2e |
| 用量缺失 → 待对账，金额为空 | `internal/billing` / `internal/usage` 测试 |
| cheapest 选低价、无价/过期不选、连接前失败换上游、open 不接流量、half-open 不接用户流量 | `internal/router` + `internal/gateway` e2e |
| 10ms 只覆盖内存决策 | `internal/router` benchmark 与 p99 测试（本机 p99 约 24–36µs） |
| SSRF、头部隔离、日志脱敏 | `internal/upstream`、`internal/observability`、gateway 测试 |
| 工具成功调用结算一次、失败不计费、重试/流式只计一次 | `internal/tools`、`internal/billing`、`internal/gateway` 的 Phase 2 工具计费测试 |
| 工具预留上限、无价格不执行、模型不在 allowlist 不预留 | `internal/gateway/tool_loop_e2e_test.go`、`internal/tools/billing_test.go` |
| 空入口可编译、vet、gofmt | CI 与本地命令 |
| preflight 主动压缩：超目标一轮折多区间、under-target 零摘要调用、fail-open、缓存标记稳定、摘要调用成本记账 | `internal/context/engine/preflight_test.go`、`internal/gateway/preflight_e2e_test.go`、`internal/config/preflight_test.go` |
| 外部摘要 provider：独立 base/model/key、openai/anthropic 路由、跨协议、fallback、成本并入、无密钥泄漏 | `internal/summary/summary_test.go`、`internal/context/engine/preflight_summary_provider_test.go`、`internal/gateway/preflight_summary_provider_e2e_test.go`、`internal/config/summary_provider_test.go` |
| 因果记忆：initialize 一次、token 缓存/401、三种协议注入、fail-open、异步写、无 token/内容日志 | `internal/memory/memory_test.go`、`internal/config/memory_test.go`、`internal/gateway/memory_e2e_test.go` |

结论措辞保持：**模拟通过，不是生产可用。** 真实平台路径/字段/幂等语义、TTL 与迟到结算、最小单位与舍入、上游失败计费规则等仍是 [待确认](open-questions.md) 项。

## 已知限制与未验证项

- Postgres 后端代码与 migration 已写，但本机没有 Postgres/Docker 环境；集成测试由 `TEST_POSTGRES_DSN` gate，默认 skip。未验证即为未验证，不声称已在 Postgres 上跑通。
- 真实 Kamer 平台不存在，`internal/billing` 的平台 HTTP 客户端只对着提案契约与模拟平台验证。
- 上游探活是否收费未知，因此默认关闭；开启时按未知成本进对账。
- 流式背压与更强的流中成本核算尚未完成；流式 usage 缺失时按启发式估算结算。embeddings、价格同步、管理界面不在本实现内。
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
