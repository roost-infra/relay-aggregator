# upstream

状态：已实现（实现分支）。本包提供上游目录与价格快照、健康/熔断状态机，以及按 attempt 转发的安全 HTTP 客户端。

## 职责

- `Catalog`：把已校验配置转成不可变快照（公开模型名 → 价格/币种、上游优先级/权重/在途上限/超时）。快照带 `config_version`（`config.Checksum()`）与 `as_of`；请求路径上不读配置、不解析 JSON、不读磁盘。
- `HealthTracker`：每上游 closed / open / half-open 熔断状态；滚动窗口失败数或失败率触发 open，冷却后 half-open，同一时刻只放行一个探活，连续成功 `half_open_successes` 次回 closed；同时维护 EWMA 延迟与窗口成功率（bps）。
- `Client`：`Do` 转发一次 attempt，`Probe` 发一次健康探活。`Do` 负责记录被动健康（completed → `RecordSuccess`，其余阶段 → `RecordFailure`）；`Probe` 不记录健康，由调用方的探活调度器决定如何记录。

## 安全约束（对应 docs/security.md）

- 只允许 `https`；拒绝 userinfo、query、fragment、空主机；拒绝 `localhost`、`*.localhost` 与常见云元数据主机名；显式 IPv4-mapped IPv6 字面量直接拒绝。
- 每次拨号重新解析：`net.Resolver` 结果中的**每一个** IP 都要通过 `IPPolicy`，之后直接按通过检查的 IP 拨号（防 DNS rebinding）；TLS 仍按配置主机名校验。
- `NewStrictIPPolicy()` 拒绝未指定、回环、RFC1918 私网、CGNAT、链路本地（含 `169.254.169.254` 等元数据地址）、文档/基准测试网段、组播、保留地址、IPv6 ULA/链路本地/组播/NAT64/6to4/Teredo 等。IPv4-mapped 地址按内嵌 IPv4 判断（Go 的所有 IPv4 都是这种表示），因此 `::ffff:127.0.0.1`、`::ffff:169.254.169.254` 被拒绝。
- TLS 最低 1.2，正常校验证书；`WithTLSConfig` 只允许注入信任根等配置，`InsecureSkipVerify=true` 会被构造器拒绝。`WithTransport` 会绕过内置拨号守卫，仅供测试/受控环境。
- 不跟随重定向（`CheckRedirect` 返回 `ErrRedirectNotAllowed`），每个请求使用全新的头部映射：仅 `Content-Type`、`Accept`、本服务生成的 `X-Request-Id`、该上游 `Authorization`（`Bearer` + `SecretResolver` 解析结果）与固定 `User-Agent`；下游头（`Cookie`、转发链头、下游 `Authorization`）没有进入上游的路径。
- 超时取 `min(upstream.timeout, attempt deadline, ctx deadline)`；响应体读取上限为 `server.max_body_bytes`（缺省 16 MiB），超限返回 `ErrResponseTooLarge` 且不把截断正文交给调用方；响应头上限 64 KiB。
- 每上游并发上限读取 `upstream.max_in_flight`：超限时阻塞到 ctx/deadline，返回 `ErrMaxInFlight`（`pre_connect_failed` 阶段，且**不**记为上游健康失败，因为限流属于本服务）。

## 导出 API

```go
func NewCatalog(cfg *config.Config, opts ...CatalogOption) (Catalog, error)
func WithCatalogVersion(version string) CatalogOption
func WithCatalogAsOf(t time.Time) CatalogOption
func WithCatalogClock(clk clock.Clock) CatalogOption

func NewHealthTracker(cfg config.CircuitBreakerConfig, ids []string, clk clock.Clock) HealthTracker
func New(cfg config.CircuitBreakerConfig, ids []string, clk clock.Clock) HealthTracker // NewHealthTracker 的别名

func NewHTTPClient(cfg *config.Config, catalog Catalog, tracker HealthTracker,
    resolver SecretResolver, logger observability.Logger, metrics observability.Metrics,
    opts ...Option) (Client, error)
func WithIPPolicy(policy IPPolicy) Option
func WithTransport(rt http.RoundTripper) Option
func WithClock(clk clock.Clock) Option
func WithResolver(resolver IPResolver) Option
func WithTLSConfig(cfg *tls.Config) Option
func WithMaxBodyBytes(n int64) Option

func NewStrictIPPolicy() IPPolicy
```

新增哨兵错误：`ErrInsecureTLS`、`ErrRedirectNotAllowed`、`ErrResponseTooLarge`、`ErrMaxInFlight`；`StatusError{StatusCode}` 表示已收到 HTTP 非 2xx 响应。

`WithCatalogVersion` 只用于测试与进程内模拟（程序化构造、未走 `Parse`/`Checksum` 的配置）；生产路径使用配置校验和。

## AttemptResult 阶段

| 阶段 | 触发 | 能否换上游 |
| --- | --- | --- |
| `pre_connect_failed` | DNS/拨号/TLS/解析失败、未写出请求头、deadline 已过期、消息上限、secret 不可用 | 预算内可以 |
| `execution_unknown` | 请求头已写出后超时/重置（用 `httptrace.WroteHeaders/WroteRequest` 与 body 读取共同判断） | 不可以 |
| `response_started` | 收到响应（非 2xx、重定向被拒、首字节后断开、响应超限、读取错误） | 不可以 |
| `completed` | 2xx 且响应体完整读完 | — |

`UsagePresent` 区分「usage 缺失」与「usage 为 0」：仅当 2xx 响应 JSON 中确有 `usage` 对象时为 true；`prompt_tokens_details.cached_tokens` 映射为 cache read，cache write 无字段可读，保持 0，不伪造收费。

## 价格与成本（Billing V2）

`ModelPrice` 同时携带 retail（`Input`/`Output`/`CacheRead`/`CacheWrite`）与可选 CNY cost（`CostInput`…`CostCacheWrite`，`CostConfigured` 标记是否配置）。`PriceFor`/`RateCard` 返回 retail（含长上下文档位与峰谷）；`CostPrice`/`CostFor`/`CostRateCard` 返回 cost：未配置 cost 时**缺省等于 retail（含档位）**，配置了 cost 时只应用平铺 cost + 峰谷（价格书的 cost 列按 component，不分档）。路由与计费用 retail；`upstream_cost_minor` 与压缩净增益用 cost。

## 依赖方向

允许依赖 `internal/config`、`internal/clock`、`internal/observability`；不依赖 gateway、router、billing、usage。

## 测试

```bash
go test -race ./internal/upstream/...
```

覆盖：IP 拒绝/放行表、header 白名单（下游 canary 不泄漏）、重定向拒绝、TLS 版本与证书校验、拨号前全地址检查与 DNS rebinding、Do 阶段分类、usage 解析与缺失、body 上限、每上游在途限制、探活路径/状态匹配且不记录健康、熔断状态机与 EWMA、catalog 快照与配置校验和。

## 相关文档

- [安全](../../docs/security.md)
- [路由](../../docs/routing.md)
- [模块](../../docs/modules.md)
