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
| `routing.reject_stream` | `true` |
| `routing.no_price_policy` | `reject` |
| `storage.backend` | `memory`（模拟/测试用；生产必须显式写 `postgres`） |
| `routing.circuit_breaker.enabled` | `true` |
| `routing.circuit_breaker.failure_threshold` | `5` |
| `routing.circuit_breaker.failure_ratio_bps` | `5000` |
| `routing.circuit_breaker.window` | `30s` |
| `routing.circuit_breaker.min_requests` | `10` |
| `routing.circuit_breaker.cooldown` | `30s` |
| `routing.circuit_breaker.half_open_successes` | `2` |

### 校验（`Validate`）

校验失败会一次返回全部问题（以 `; ` 连接），每个问题带字段路径。

- 版本：`version` 必须等于 1。
- 服务器：`listen` 可解析为 `host:port`；`metrics_listen` 非空时同样可解析，且必须是回环地址（`127.0.0.1`、`::1`、`localhost`），拒绝绑定所有接口；`max_body_bytes`、`request_timeout`、`max_in_flight`、`max_in_flight_per_subject` 必须 > 0。
- 平台：`base_url` 必须是 https 绝对 URL、主机非空、不含 userinfo；`auth_timeout`/`billing_timeout` > 0；`fail_closed` 必须为 true；五个 `paths` 非空且以 `/` 开头。
- 计费：`minor_unit_scale` > 0；`rounding` 只能是 `half_away_from_zero`；`require_max_tokens` 为 true 时 `default_max_output_tokens` > 0（为 false 时不得为负）；`reservation_headroom_bps` 在 `[0, 10000]`；`reservation_ttl` > 0；`allow_degraded_balance_deduct` 必须为 false（true 直接拒绝）；`pricing_mode` 是 `multiplier|spread|commission`。
- 路由：`price_source` 只能是 `configured`；`default_strategy` 是 `cheapest|priority|latency-aware`；`decision_budget`、`overall_deadline`、`price_snapshot_ttl` > 0；`max_attempts` ≥ 1；`switch_after_send` 必须为 false；`reject_stream` 必须为 true；`no_price_policy` 只能是 `reject`；`backoff_initial`/`backoff_max` > 0 且 initial ≤ max。
- 熔断：启用时 `failure_threshold`、`min_requests`、`half_open_successes` > 0，`failure_ratio_bps` 在 `[0, 10000]`，`window`、`cooldown` > 0；明确禁用时不校验这些数值（允许全零）。
- 延迟系数：`latency_bps`、`price_bps`、`default_latency` 不得为负；只要 `default_strategy` 或任一 `models[].strategy` 选了 `latency-aware`，`latency_bps`、`price_bps`、`default_latency` 都必须 > 0。没有选择 latency-aware 时 `latency_weights` 可以整体为空。
- 存储：`backend` 是 `memory|postgres`；`postgres` 时 `postgres_dsn_secret_ref` 必填且为 `secret://<namespace>/<name>`；`memory` 时可为空（非空时同样要求 secret 形式）；`redis_url_secret_ref` 非空时必须为 secret 引用。本阶段没有 Redis 客户端。
- 上游：`id` 非空且唯一；`base_url` https、主机非空、无 userinfo；`secret_ref` 为 secret 引用；`timeout` > 0；`models` 非空；每个上游模型 `public_name` 非空且同一上游内不重复（同模型跨上游、不同币种允许，运行时按币种过滤）、`capabilities` 非空且只允许 `chat`/`embeddings`、`currency` 非空、四个价格字段非负；`health_check.enabled` 时 `path` 以 `/` 开头、`interval`/`timeout` > 0、`expect_status` 为 100–599。
- 模型目录：`public_name` 非空且唯一；`capabilities` 非空、只允许 `chat`/`embeddings`；`pricing_mode` 只能三选一，且参数齐全（`multiplier` 要求 `downstream_multiplier_bps` > 0；`spread` 要求至少一个 spread 分量非零；`commission` 要求 `commission_bps` ≥ 0）；`strategy` 为空表示继承 `routing.default_strategy`，非空时必须是三种策略之一。
- 目录对应：每个 `models` 条目必须至少被一个上游提供；并且所有提供该公开名的上游模型，其 `capabilities` 必须覆盖该下游模型的全部能力。Router 只按币种/价格/健康过滤，不按能力过滤，所以能力缺口在配置期拒绝，而不是留到运行时。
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
- `routing.latency_weights` 的系数值、`circuit_breaker` 阈值、`health_check` 参数都是未经调优的提案；主动探活默认关闭，因为可能被上游收费。
- `billing.minor_unit_scale` 的刻度待平台确认；金额规则见 `docs/billing-state-machine.md`。
- 本包不做 secret 解析；`secret://` 引用的解析器尚未实现。

## 依赖方向

不依赖其他内部包。需要配置视图的包依赖本包，而不是互相传递原始 map。

## 测试

```bash
gofmt -l internal/config
go vet ./internal/config/...
go test -race ./internal/config/...
```

覆盖：示例文件可加载、未知键拒绝、每条校验的失败用例、缺省值只填充缺失键、Checksum 稳定且变化敏感、未选 latency-aware 时 `latency_weights` 可为空。

## 相关文档

- [技术选型](../../docs/tech-choices.md)
- [安全](../../docs/security.md)
- [路由](../../docs/routing.md)
- [计费状态机](../../docs/billing-state-machine.md)
- [模块](../../docs/modules.md)
- [示例配置](../../configs/aggregator.example.yaml)
