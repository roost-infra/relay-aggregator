# config

状态：**已实现。** YAML 严格解析、语义校验与配置摘要（`config_version` 的来源）。进程是否加载配置由 `cmd/relay-aggregator` 决定；`--simulate` 会加载 `configs/aggregator.example.yaml` 并覆盖主机为回环测试服务。

## 职责

解析 `configs/aggregator.example.yaml` 所固定的形状，拒绝未知键，校验计价模式、秘密引用、TTL、策略系数、熔断参数、存储后端与上游目录，并把通过校验的配置交给组合根。配置中只有 `secret://` 引用，没有密钥材料。

## 已实现范围

| 文件 | 内容 |
| --- | --- |
| `config.go` | 配置结构体、枚举常量、`SupportedVersion`、`SecretRefPrefix`、`Model`/`UpstreamByID` 查找。 |
| `load.go` | `LoadFile`、`Parse`、`Checksum`、缺省值填充、YAML 文档树遍历。 |
| `validate.go` | `Validate` 及全部语义校验。 |
| `ratecard.go` | `ModelConfig.RateCard`：把 `tiers` / `peak_windows` 解析为 `pricing.RateCard`，复用 pricing 的档位/时段校验。 |

### 解析（`Parse` / `LoadFile`）

- 使用 `gopkg.in/yaml.v3`，`yaml.Decoder.KnownFields(true)` 严格解析：任何未声明的键（包括拼错的跳过 TLS 校验或计费开关）都会让整份配置被拒绝。
- 只接受一个 YAML 文档；空文档、多文档、类型不匹配（例如把 `request_timeout` 写成整数）都会报错。
- 重复依赖 `time.Duration` 的字段必须是字符串形式（`60s`、`500ms`），与示例一致。
- 解析成功后自动调用 `Validate`；`LoadFile` 在错误里带上文件路径。

### 缺省值（只在键**缺失**时填充）

显式写出的零值不会被覆盖。例如 `routing.circuit_breaker.failure_threshold: 0` 仍然是错误，不会悄悄变成默认值 5。

| 字段 | 缺省值 |
| --- | --- |
| `platform.fail_closed` | `true` |
| `billing.rounding` | `half_away_from_zero` |
| `billing.require_max_tokens` | `true` |
| `routing.price_source` | `configured` |
| `routing.default_strategy` | `cheapest` |
| `stream.enforce_include_usage` | `true` |
| `stream.idle_timeout` | `60s` |
| `routing.no_price_policy` | `reject` |
| `storage.backend` | `memory`（模拟/测试用；生产必须显式写 `postgres`） |
| `routing.circuit_breaker.enabled` | `true` |
| `routing.circuit_breaker.failure_threshold` | `5` |
| `routing.circuit_breaker.failure_ratio_bps` | `5000` |
| `routing.circuit_breaker.window` | `30s` |
| `routing.circuit_breaker.min_requests` | `10` |
| `routing.circuit_breaker.cooldown` | `30s` |
| `routing.circuit_breaker.half_open_successes` | `2` |
| `context_compression.min_input_tokens` | `0`（不设固定输入下限，由触发梯度决定） |
| `context_compression.savings_share_bps` | `2500`（billing V2 首发：用户获得 25% 压缩节省；范围 `[0,10000]`，canonical 键；`0` = 平台全留，`10000` = 全部返还并按上游实际用量计费） |
| `context_compression.min_net_gain_minor` | `1000`（反事实净增益下限；低于该值不再压缩，对应控制台 `compression.min_net_gain_credits=1`） |
| `context_compression.max_context_limit_pct` | `0.75`（压力带 / preflight 目标） |
| `context_compression.emergency_threshold_pct` | `0.95`（硬墙） |
| `context_compression.min_context_limit_pct` | `0.45`（首次触发带；`fill_floor_pct` 为已废弃别名） |
| `context_compression.min_pressure_benefit_tokens` | `0`（推导 `max(5000, 1% * context_window)`） |
| `context_compression.growth_floor_tokens` | `50000` |
| `context_compression.growth_cap_tokens` | `50000` |
| `context_compression.growth_ratio` | `0.05` |
| `context_compression.min_growth_floor_tokens` | `20000` |
| `context_compression.growth_effective_floor` | `0.45`（有效增长下限 22500） |
| `context_compression.min_compress_range_chars` | `5000`（单位：字符） |
| `context_compression.preflight.enabled` | `false`（不配置即保持现网行为） |
| `context_compression.preflight.target_pct` | `0.75` |
| `context_compression.preflight.wall_pct` | `0.95` |
| `context_compression.preflight.batch_ranges` | `8` |
| `context_compression.preflight.min_gain_tokens` | `4096` |
| `context_compression.preflight.max_rounds` | `4` |
| `context_compression.preflight.timeout` | `60s` |
| `context_compression.preflight.latency_budget` | `3s`（preflight 整条前置压缩的墙钟预算；超时跳过并记录 `compression_skipped_latency`，`0` 关闭） |
| `context_compression.preflight.summary_provider.enabled` | `false`（不配置即继续用主上游） |
| `context_compression.preflight.summary_provider.protocol` | `openai` |
| `context_compression.preflight.summary_provider.base_url` | `https://api.deepseek.com` |
| `context_compression.preflight.summary_provider.model` | `deepseek-flash` |
| `context_compression.preflight.summary_provider.api_key_env` | `DEEPSEEK_API_KEY` |
| `context_compression.preflight.summary_provider.timeout` | `60s` |
| `context_compression.preflight.summary_provider.fallback_to_main` | `false` |
| `context_compression.preflight.summary_provider.price.currency` | `USD` |
| `context_compression.preflight.summary_provider.price.input_per_million` | `0.15` |
| `context_compression.preflight.summary_provider.price.output_per_million` | `0.6` |
| `context_compression.preflight.summary_provider.price.cache_read_per_million` | `0.003` |
| `acp.enabled` | `false`（关闭时不加载/保存 acp state，网关保持原路径） |
| `acp.shadow` | `true`（enabled 时只计算并记录 `acp_shadow`，转发原始 body、不改预留、不持久化 state） |
| `acp.store` | `memory`（`postgres` 使用 `0008_acp_sessions.sql`） |
| `acp.postgres_dsn_secret_ref` | 空（为空时复用 `storage.postgres_dsn_secret_ref`） |
| `acp.session_header` | `X-Roost-Session`（空值请求透传，不做内容指纹回退） |
| `acp.ttl` | `1h` |
| `acp.config_overrides.*` | 未设置（保持 `acp.DefaultConfig`；`model_context_limit` 缺省取 `models[].context_window`，再缺省 200000） |
| `memory.enabled` | `false`（不联系记忆服务，请求体逐字节保持原样） |
| `memory.mode` | `auto`（自动检索/写回；`model_decided` 关闭自动路径，改由模型调用 `memory_search`/`memory_write`/`memory_skip`） |
| `memory.require_session` | `model_decided` 时缺省 `true`（无显式 session header 不提供记忆工具）；`auto` 时缺省 `false` |
| `memory.mcp_url` | `https://causal-memory.com/memory/mcp` |
| `memory.console_url` | `https://www.roostbots.com/console-api` |
| `memory.service_name` | `relay` |
| `memory.service_secret_env` | `ROOST_SERVICE_SECRET`（只存变量名，不存密钥） |
| `memory.org_token_ttl` | `1h` |
| `memory.retrieve.enabled` | `true` |
| `memory.retrieve.limit` | `5` |
| `memory.retrieve.max_tokens` | `512` |
| `memory.retrieve.timeout` | `8s` |
| `memory.write.enabled` | `true` |
| `memory.write.timeout` | `5s` |
| `memory.write.mode` | `record_decision` |
| `memory.inject.header` | 固定的“不可信参考数据”声明 |
| `memory.inject.format` | `<roost-memory>\n%s\n</roost-memory>` |

### 校验（`Validate`）

校验失败会一次返回全部问题（以 `; ` 连接），每个问题带字段路径。

- 版本：`version` 必须等于 1。
- 服务器：`listen` 可解析为 `host:port`；`metrics_listen` 非空时同样可解析，且必须是回环地址（`127.0.0.1`、`::1`、`localhost`），拒绝绑定所有接口；`max_body_bytes`、`request_timeout`、`max_in_flight`、`max_in_flight_per_subject` 必须 > 0。
- 平台：`base_url` 必须是 https 绝对 URL、主机非空、不含 userinfo；`auth_timeout`/`billing_timeout` > 0；`fail_closed` 必须为 true；五个 `paths` 非空且以 `/` 开头。
- 计费：`minor_unit_scale` > 0；`rounding` 只能是 `half_away_from_zero`；`require_max_tokens` 为 true 时 `default_max_output_tokens` > 0（为 false 时不得为负）；`reservation_headroom_bps` 在 `[0, 10000]`；`reservation_ttl` > 0；`allow_degraded_balance_deduct` 必须为 false（true 直接拒绝）；`pricing_mode` 是 `multiplier|spread|commission|retail`（`retail` = billing V2：配置价即零售价，不生成/不使用 `downstream_multiplier_bps`）。`billing.price_version` 可选，reserve 时锁定 lease 价格版本（`relay-discover --price-book` 会把它作为生成片段的顶层 `billing.price_version` 输出，合并进现有 `billing` 段即可）。
- 路由：`price_source` 只能是 `configured`；`default_strategy` 是 `cheapest|priority|latency-aware`；`decision_budget`、`overall_deadline`、`price_snapshot_ttl` > 0；`max_attempts` ≥ 1；`switch_after_send` 必须为 false；`no_price_policy` 只能是 `reject`；`backoff_initial`/`backoff_max` > 0 且 initial ≤ max。
- 流式：`stream.enforce_include_usage` 是布尔值；`stream.idle_timeout` > 0。
- 熔断：启用时 `failure_threshold`、`min_requests`、`half_open_successes` > 0，`failure_ratio_bps` 在 `[0, 10000]`，`window`、`cooldown` > 0；明确禁用时不校验这些数值（允许全零）。
- 延迟系数：`latency_bps`、`price_bps`、`default_latency` 不得为负；只要 `default_strategy` 或任一 `models[].strategy` 选了 `latency-aware`，`latency_bps`、`price_bps`、`default_latency` 都必须 > 0。没有选择 latency-aware 时 `latency_weights` 可以整体为空。
- 存储：`backend` 是 `memory|postgres`；`postgres` 时 `postgres_dsn_secret_ref` 必填且为 `secret://<namespace>/<name>`；`memory` 时可为空（非空时同样要求 secret 形式）；`redis_url_secret_ref` 非空时必须为 secret 引用。本阶段没有 Redis 客户端。
- 上游：`id` 非空且唯一；`base_url` https、主机非空、无 userinfo；`secret_ref` 为 secret 引用；`timeout` > 0；可选 `paths.chat|messages|responses|count_tokens` 为空时使用默认 `/v1/chat/completions`、`/v1/messages`、`/v1/responses`、`/v1/messages/count_tokens`，非空时必须以 `/` 开头且不含查询、片段或空白；`models` 非空；每个上游模型 `public_name` 非空且同一上游内不重复（同模型跨上游、不同币种允许，运行时按币种过滤）、`capabilities` 非空且只允许 `chat`/`embeddings`、`currency` 非空、四个价格字段非负；`health_check.enabled` 时 `path` 以 `/` 开头、`interval`/`timeout` > 0、`expect_status` 为 100–599。
- 模型目录：`public_name` 非空且唯一；`capabilities` 非空、只允许 `chat`/`embeddings`；`pricing_mode` 四选一，且参数齐全（`multiplier` 要求 `downstream_multiplier_bps` > 0；`spread` 要求至少一个 spread 分量非零；`commission` 要求 `commission_bps` ≥ 0；`retail` 必须省略 `downstream_multiplier_bps`）；上游模型可选的 `cost_input_minor_per_million` / `cost_output_minor_per_million` / `cost_cache_read_minor_per_million` / `cost_cache_write_minor_per_million` 必须 ≥ 0，缺省 = 对应 retail；`strategy` 为空表示继承 `routing.default_strategy`，非空时必须是三种策略之一。
- 长上下文档位（`models[].tiers`，可选）：`max_input_tokens` 严格升序，`0` 只允许出现在最后一档表示无上限；四个 `*_minor_per_million` 非负。重叠、倒序、重复边界、无界档不在最后、负数价格都会拒绝。`tiers` 为空时沿用上游 flat 价格。
- 高峰时段（`models[].peak_windows`，可选）：`weekdays` 非空、ISO 编号 1–7 且不重复；`start`/`end` 是严格 `HH:MM`，`start < end ≤ 24:00`；`timezone` 非空且能被 `time.LoadLocation` 加载（`Asia/Shanghai` 等）；`multiplier_bps` > 0；窗口可以重叠：运行时按声明顺序取第一个匹配窗口，先声明者优先。倍率作用于全部价格分量。
- 目录对应：每个 `models` 条目必须至少被一个上游提供；并且所有提供该公开名的上游模型，其 `capabilities` 必须覆盖该下游模型的全部能力。Router 只按币种/价格/健康过滤，不按能力过滤，所以能力缺口在配置期拒绝，而不是留到运行时。
- 压缩节省分成（`context_compression.savings_share_bps`，canonical）：范围 `[0,10000]`（basis points），缺省 `2500`（用户 25%，billing V2）；显式 `0` 表示平台保留全部节省，不会被默认值覆盖。仅在 `billing_mode=original` 且压缩真正生效时参与计费；`10000` 为全部返还，客户端按压缩后的上游实际用量计费。同一值会通过 `cmd/relay-aggregator` 传入引擎的 `SavingsShareBPS`。
- 主动前置压缩（`context_compression.preflight`，可选）：`target_pct` 在 `(0,1]`，`wall_pct` 在 `(0,1]` 且 `>= target_pct`，`batch_ranges` 在 `[1,32]`，`min_gain_tokens >= 0`，`max_rounds` 在 `[1,16]`，`timeout` 在 `(0,10m]`。`enabled` 缺省 false，显式 false 不会被默认值覆盖。
- 外部摘要 provider（`context_compression.preflight.summary_provider`，可选）：`protocol` 只能是 `openai|anthropic`；`base_url` 必须是 https 绝对 URL，或 http + 回环主机（`localhost`、`127.0.0.1`、`::1` 等，供本地/测试 provider 使用），不带 userinfo/查询/片段；`model` 非空；`api_key_env` 必须是合法环境变量名（只存变量名，不存密钥）；`timeout` 在 `(0,10m]`；`price.currency` 非空且三个价格字段有限、非负。省略 `base_url` 时按 `protocol` 取默认值：`openai` → `https://api.deepseek.com`，`anthropic` → `https://api.deepseek.com/anthropic`。默认价格是 DeepSeek 官方 off-peak（`deepseek-flash`）价；peak 时段需运维覆盖。`enabled` 缺省 false，配置段缺失或显式 false 时摘要调用完全保持旧行为。
- Relay 侧 billion-context（`acp`，可选）：`store` 只能是 `memory|postgres`；`postgres` 时 `acp.postgres_dsn_secret_ref` 或 `storage.postgres_dsn_secret_ref` 至少一个非空，且非空引用必须是 `secret://<namespace>/<name>`；`session_header` 必须是非空 HTTP header token（≤256 字节）；`ttl` > 0。`config_overrides` 是 `acp.DefaultConfig` 的受限子集：`model_context_limit` > 0、`preserve_recent_messages`/`preserve_recent_tokens` ≥ 0、`promotion_threshold` ≥ 1、`tier2_trigger` ≥ 1、`tier3_trigger > tier2_trigger`（未写的档位取内核默认 1000/2000）。`enabled=false` 时仍校验形状，方便后续直接打开。
- 因果记忆（`memory`，可选）：`mode` 只能是 `auto|model_decided`；`require_session` 是布尔值（`model_decided` 缺省 true，`auto` 缺省 false）；`mcp_url`/`console_url` 必须是 https 绝对 URL，或 http + 回环主机（本地/测试），不带 userinfo/查询/片段；`service_name` 是单个 token 且 ≤ 64 字符；`service_secret_env` 必须是合法环境变量名（配置里没有密钥字段，`service_secret` 会作为未知键拒绝）；`org_token_ttl` 在 `[1m,24h]`；`retrieve.limit` 在 `[1,50]`、`max_tokens` 在 `[1,8192]`、`retrieve.timeout` 与 `write.timeout` 在 `(0,30s]`；`write.mode` 只能是 `record_decision|remember`；`inject.header` 非空且 ≤ 512 字符；`inject.format` 非空、≤ 2048 字符，且必须且只能包含一个 `%s`（只允许 `%%` 转义）。即使 `memory.enabled=false` 也校验形状。
- 配置里没有关闭 TLS 校验的字段；上游地址的私网/回环/元数据地址检查与 DNS rebinding 防护在 `internal/upstream` 的拨号阶段执行，本包只校验传输形状。

### 配置摘要（`Checksum`）

`Checksum()` 先调用 `Validate`，再对结构体做确定性 JSON 序列化并计算 SHA-256，返回 64 位十六进制字符串，作为请求与价格快照上的 `config_version`。语义相同的配置（例如省略 `require_max_tokens` 与显式写 `true`）摘要相同；任一字段变化则摘要变化。无效配置调用 `Checksum` 会返回错误。

## 用法

```go
cfg, err := config.LoadFile("configs/aggregator.yaml")
if err != nil {
    return err
}
version, err := cfg.Checksum()
```

## 仍为提案/未实现

- `platform.paths` 是平台契约提案（见 `docs/integration-contract.md`），未与真实平台确认。
- `storage.redis_url_secret_ref` 只是保留示例形状的提案；本阶段没有 Redis 客户端，Redis 也不会成为余额账本。
- `memory` 的 MCP/console 端点是已联调验证的外部接口；默认关闭，未纳入生产上线门禁。
- `routing.latency_weights` 的系数值、`circuit_breaker` 阈值、`health_check` 参数都是未经调优的提案；主动探活默认关闭，因为可能被上游收费。
- `billing.minor_unit_scale` 的刻度待平台确认；金额规则见 `docs/billing-state-machine.md`。
- 本包不做 secret 解析；`secret://` 引用的解析器尚未实现。

## 依赖方向

只依赖叶子包 `internal/pricing`（把 `tiers`/`peak_windows` 解析成费率卡并复用同一套校验），不依赖任何上层业务包。需要配置视图的包依赖本包，而不是互相传递原始 map。

## 测试

```bash
gofmt -l internal/config
go vet ./internal/config/...
go test -race ./internal/config/...
```

覆盖：示例文件可加载、未知键拒绝、每条校验的失败用例、缺省值只填充缺失键、Checksum 稳定且变化敏感、未选 latency-aware 时 `latency_weights` 可为空、`tiers`/`peak_windows` 的解析与边界校验、`configs/roost.yaml` 的实际档位/高峰配置可加载并按边界选价。

## 相关文档

- [技术选型](../../docs/tech-choices.md)
- [安全](../../docs/security.md)
- [路由](../../docs/routing.md)
- [计费状态机](../../docs/billing-state-machine.md)
- [模块](../../docs/modules.md)
- [示例配置](../../configs/aggregator.example.yaml)

## Roost 工具计费配置

`tools.pricing.<tool>` 是 Phase 2 的按次价格。`unit_price_micro` 是权威价格（micro-credit，1 minor = 1000 micro），`price_minor` 为旧配置兼容字段（`price_minor: 7` 等价于 `unit_price_micro: 7000`）；`provider_cost_micro` 是上游成本，只用于毛利报表，`cost_usd` 为旧兼容字段。`enabled` 缺省为 true。

- `tools.pricing` 整段省略时使用 search/fetch 的文档默认价：unit=call、unit_price_micro=7000、provider_cost_micro=750。
- 显式 `pricing: {}` 保留 Phase 1 的免费（不计费）行为。
- pricing 非空时是白名单：没有条目、`enabled: false`、价格 <= 0 的工具不注入、不执行，并在启动日志中告警。
- 成功调用才产生 `tool_charges`；失败/重试不产生。

## 因果记忆配置

`memory` 段是可选、默认关闭的 causal-memory 适配器配置。`enabled=false` 时 Gateway 完全不联系记忆服务，请求体逐字节保持原样；`enabled=true` 时只影响 relay 自己的 MCP 调用，不改变 system/tools 缓存锚点（注记只前置到最后一条 user 消息）。

- `service_secret_env` 只保存环境变量名（默认 `ROOST_SERVICE_SECRET`），运行时解析；它与平台计费的 `ROOST_RELAY_SERVICE_TOKEN` 是不同密钥。
- `retrieve` 控制 `search_memory` 的 `limit`/`max_tokens`/超时；`write` 控制响应后的异步写（`record_decision` 或 `remember`）及其超时。
- `inject.header`/`inject.format` 控制注入块的不可信声明与包裹格式；默认 `<roost-memory>...</roost-memory>`。
- `mode=auto`（缺省）保持上述自动检索与自动写回。`mode=model_decided` 关闭所有自动检索/写回，改为向模型提供免费的 `memory_search`/`memory_write`/`memory_skip` 工具；模型不调用任何工具时不会读或写记忆。
- `model_decided` 且 `require_session=true`（缺省）时，只有请求带显式 session header（`acp.session_header`，默认 `X-Roost-Session`）才注入记忆工具；无 session 即无记忆工具、无自动记忆，绝不按内容指纹推断会话。`require_session=false` 允许 org 级工具在没有 session 时也可用。
- relay 不会为记忆调用生成 `tool_charges`：MCP `tools/call` 由 causal-memory 网关按既有产品规则计费，relay 只按正常 token 费用结算主请求。
