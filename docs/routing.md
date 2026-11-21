# 路由与重试

状态：设计提案，已有模拟实现与基准。`internal/router` 实现三种策略、平局规则、健康过滤与 `ExcludeUpstreams`；`BenchmarkRouteDecision` 与 10000 次采样 p99 测试已存在。本机测得 p99 在几十微秒量级（远低于 10ms），但这只覆盖纯内存决策，且阈值/系数尚未按生产流量调优。

## 已知事实

- 转录要求 cheapest、priority、latency-aware，以及健康检查、熔断和恢复。
- 转录写了实时比价。本仓库第一期不实现抓取，避免把未接通的定价接口说成实时价格。
- 「路由决策 < 10ms」不含鉴权、平台调用和上游网络。
- 转录中的「失败或超时就自动重试其他上游」在请求已经送出后并不安全。本文件把这句话收紧为分阶段规则。

## 价格

`price_source` 在 Phase 1 和 Phase 2 固定为 `configured`。不请求上游 `/api/pricing`。Phase 3 的同步结果也必须写成带版本、`as_of` 和 TTL 的快照之后才能参与选路。

归一组件：`input`、`output`、`cache_read`、`cache_write`。请求可能产生某个组件，而候选没有该组件的价格时，这个候选不可比，离开候选集。币种不同同样离开。没有汇率换算。

快照缺失或过期，按无价处理：`no_price_policy=reject`，不使用过期价格。候选因此变空时，返回 `price_unavailable`，不转发。

一次请求绑定一个 `config_version` 和价格快照版本。重试仍用这同一份快照，避免同一请求前半段和后半段用两套价格。

## 长上下文档位与高峰时段

`models[]` 可选 `tiers` 和 `peak_windows`，把单一配置价扩展为「输入长度档位 × 高峰倍率」。它们属于公开模型的定价策略，作用到每个提供该模型的上游 flat 配置价上：

- `tiers`：`max_input_tokens` 必须严格升序；选择第一个覆盖 prompt token 数的档位，最后一档可省略或写 `0` 表示无上限。档位里的 `*_minor_per_million` 是该档的绝对价格，覆盖同一模型各上游的 flat 基数；`tiers` 为空时完全沿用原来的 flat 价格。倒序、重复边界、无界档不在最后、负数价格都会在配置期拒绝。
- `peak_windows`：`weekdays` 用 ISO 编号（周一=1，周日=7），`start`/`end` 是严格 `HH:MM` 的本地时间，区间为 `[start, end)`；`timezone` 是 IANA 时区；`multiplier_bps` 乘到所有价格分量（`15000` = 1.5x）。窗口允许重叠：运行时按声明顺序取第一个匹配窗口，先声明者优先；格式、时区、星期或倍率非法仍在配置期拒绝。
- 选择时点：预留上界用「估算 prompt tokens + 请求开始时间」；结算用「实际 PromptTokens + 原始请求开始时间」。请求跨过高峰边界时由开始时间决定，结算完成时间不参与。流式与非流式走同一规则。
- cheapest / latency-aware 的价格比较也按请求开始时间取档位和高峰倍率，避免长上下文或高峰时段继续用短文本/非高峰价比较。

## 策略

cheapest：在可比较、未熔断的候选里，上游配置成本最低。成本按本次请求会用到的组件，用输出上限估算比较值；这是选路用的比较值，不是结算值。结算仍以实际 usage 为准。

同价时的顺序：健康分更高，然后 `priority` 数值更小，然后 `upstream_id` 字典序。权重不参加 cheapest，避免把「最便宜」变成加权随机。

priority：`priority` 数值小者优先。同一优先级内按权重随机。权重只作用在这一层。

latency-aware：先去掉熔断中的候选，再按配置里的显式系数打分。分数必须同时给出延迟项和价格项的系数。缺系数时，将来的实现应拒绝启用该策略，而不是退回 cheapest。延迟使用快照中的 EWMA，不用当次请求现去探测。

cheapest 可能选到慢上游。latency-aware 可能选到更贵的上游。配置要显式选择一个策略，默认 `cheapest`。

## 10ms 目标与测法

目标只覆盖：快照已经在内存中，对候选数组执行策略函数的时间。不含 JSON 解析、鉴权、预留、TLS 和上游 RTT。

实现分支已有这个测试：

```text
go test -bench=BenchmarkRouteDecision -benchmem -run='^$' ./internal/router
```

`internal/router/bench_test.go` 用 20 个上游 × 5 个模型对同一纯函数采样 10000 次并记录 p99，通过标准是 p99 < 10ms。本机（Apple M2）实测 p99 约 24–36 微秒，满足预算；该数字不含 JSON 解析、鉴权、预留、TLS 与上游 RTT，且系数/阈值仍是未调优提案。

候选集应在配置加载时整理好，请求路径上不做价格解析或磁盘读取。

## 熔断

每个上游有 closed、open、half-open。

- 被动：滚动窗口内的失败次数或失败率达到配置阈值则 open。阈值未调优，不声称已有合适默认值。
- 主动：周期探活。探活不使用用户请求。若某上游只有会收费的接口可探，探活本身产生成本，必须单独预算；在确认收费规则前，默认不开启会转发对话的探活。
- open 时用户请求不进入该上游。冷却结束后进入 half-open。
- half-open 只允许一个探活。连续成功 N 次回到 closed。N 与冷却时间都是配置。

单上游 open 时，其他上游仍可服务。全部不可用则这一次请求失败，进程仍可接受其他模型的请求。这是目标，尚未实现。

## 重试阶段

`max_attempts` 含第一次。提议默认 2。总 deadline 默认小于网关超时。退避是指数退避加 full jitter，并且不能把 deadline 往后推。剩余时间不够下一次退避时停止。

| 阶段 | 默认 | 能否换上游 |
| --- | --- | --- |
| 连接被拒、TLS 失败、发送前超时 | `pre_connect_failed` | 预算内可以 |
| 已写请求体后的超时、重置 | `execution_unknown` | 不可以 |
| 已收到首字节后的断开 | `response_started` | 不可以 |
| 参数类 4xx | 终止 | 不可以换一家碰运气 |
| 上游 401 / 403 | 该上游配置失败 | 不可以把下游 Key 再送到别处 |
| 429 | 已到达上游，默认不可换 | 仅当该上游契约写明未执行且未收费，并在配置里显式允许 |
| 5xx | 已到达上游，默认不可换 | 同上。收到 HTTP 状态说明请求已经离开连接前阶段 |

连接被拒绝、DNS 或 TLS 失败、以及尚未写出请求字节就超时，没有 HTTP 状态码，才归入连接前。请求体只写出一部分时记为 `execution_unknown`，不换上游。

`switch_after_send` 保持 false。没有上游幂等保证时，不提供打开它的示例。

并发隔离：全局限流、每上游在途数、每 `subject_ref` 在途数。一个用户的重试不能占满所有上游连接。

## 流式

请求体 `stream=true` 时按 SSE 转发：Content-Type `text/event-stream`，只转发以 `data: ` 开头的行（含 `data: [DONE]`），每次写出后 flush；空 chunk（无 choices 且无 usage）不转发。若客户端没写 `stream_options.include_usage`，默认注入 `true`（`stream.enforce_include_usage` 可关闭），以便结算拿到权威 usage。

首字节之前失败仍走非流式错误映射（未送出可 release，已送出但无字节可 reconcile）；首字节之后不重试、不改写错误信封：结束流并用流中 usage 结算，缺失 usage 时用「输入估算 + 已转发内容长度 / 4」兜底。客户端取消会停止转发，但仍对已交付内容结算，避免预留悬挂。`stream.idle_timeout` 控制上游两行 SSE 之间的最长空闲时间。

## 待核实

优先模型列表、探活是否收费、各上游对 429 / 5xx 是否保证未执行、流式是否要提前到 Phase 1 之后立即做。见 [open-questions.md](open-questions.md)。

## 相关文档

- [架构](architecture.md)
- [计费状态机](billing-state-machine.md)
- [安全](security.md)
- [阶段](phases.md)
- [示例配置](../configs/aggregator.example.yaml)
