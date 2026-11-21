# router

状态：已实现（实现分支）。纯内存选路：cheapest、priority、latency-aware，含健康过滤、排除集、平局规则与 10ms 决策基准。

## 职责

- 在调用方提供的不可变 `Snapshot`（catalog + health + 价格 TTL + latency 系数 + now）上做纯函数决策；不拨号、不读请求体、不做价格解析、不探测延迟。
- 候选过滤：模型在目录中有价格、币种与请求一致、价格快照未过期（`snap.Now - Catalog.AsOf <= PriceSnapshotTTL`）、健康状态为 `closed`（`open`/`half-open` 都不接用户流量，缺失健康条目按不可用处理），并排除 `Request.ExcludeUpstreams` 中已失败的上游。
- 错误语义：没有可比较价格（无该模型价格、全部币种不符、快照过期或 TTL 缺失）→ `ErrPriceUnavailable`；有可比较价格但全部被熔断/排除 → `ErrNoEligibleUpstream`；策略未知 → `ErrUnknownStrategy`。
- 决策结果：`UpstreamID`、`Strategy`、`Reason`（`ReasonSelected`）、`CompareCostMinor`（被选上游的选路比较成本）、`CandidateCount`（通过全部过滤的候选数）。错误路径按契约返回零 `Decision`。

## 策略

- **cheapest**：`pricing.CompareCost(InputEstimateTokens, MaxOutputTokens, 上游价格)` 最小者胜；平局依次按健康分（`SuccessRateBPS`）更高、`priority` 更小、`upstream_id` 字典序。权重不参与。
- **priority**：取 `priority` 最小的一组，组内按 `weight` 加权随机；组内权重和为 0 视为等权。随机源可注入（`WithRNG`），默认使用并发安全的 `math/rand` 顶层函数。权重只在同一优先级内生效。
- **latency-aware**：要求 `latency_bps > 0` 且 `price_bps > 0`，否则返回 `ErrLatencyWeightsInvalid`（config 校验也应拒绝，路由再 fail closed 一次）。候选延迟取健康快照的 EWMA，缺失时用 `latency_weights.default_latency`；若两者都没有则同样返回 `ErrLatencyWeightsInvalid`。分数用整数算术（`pricing.MulDiv`，half away from zero）：
  `score = latency_bps * (ewma / min_ewma) + price_bps * (compare_cost / min_cost)`，小者胜；平局规则同 cheapest。分母为 0 时按 1 处理，保证分数有定义。

## 导出 API

```go
func NewDecider(opts ...DeciderOption) Decider
func WithRNG(rng RNG) DeciderOption

type RNG interface { Int63n(n int64) int64 }

var ErrLatencyWeightsInvalid = errors.New("router: latency-aware requires configurable latency and price weights")
```

`Request` 在契约基础上新增 `ExcludeUpstreams []string`（gateway 重试时写入已失败上游；只读，调用方不要在传入后修改）。

## 10ms 目标与 benchmark

目标只覆盖「快照已在内存中」的纯决策时间，不含鉴权、预留、TLS 和上游 RTT。

```bash
go test -bench=BenchmarkRouteDecision -benchmem ./internal/router
go test -run TestRouteDecisionP99Under10ms -v ./internal/router
```

基准夹具为 20 个上游 × 每个 5 个公开模型，三种策略分别测量；`TestRouteDecisionP99Under10ms` 对每种策略采样 10000 次并断言 p99 < 10ms（含 1000 次预热）。当前机器（Apple M2）实测：cheapest ≈ 4.5µs/op，priority ≈ 5.0µs/op，latency-aware ≈ 9.4µs/op；p99 在几十微秒量级。分配主要来自 `pricing` 的 big.Int 安全算术，可用余量充足。

## 依赖方向

允许依赖 `internal/config`、`internal/pricing` 与 `internal/upstream` 的只读快照类型；不依赖 billing、gateway、usage。

## 相关文档

- [路由](../../docs/routing.md)
- [模块](../../docs/modules.md)
- [安全](../../docs/security.md)
