# 实现计划（实现分支）

状态：**实现分支方案，已执行完成。** 实现把 `docs/` 的设计落成了可运行的 Go 服务，并用模拟平台、模拟上游跑通了 [phases.md](phases.md) 的 Phase 1 与 Phase 2 验收矩阵。实际代码结构与决策记录见 [实现说明](implementation.md)。

本实现不接真实平台、不接真实上游、不读取真实密钥、不声称生产可用。设计文档中的已知事实、设计提案和待核实项之间的边界保持不变：真实接口接通前，结论最多是「模拟通过」。

## 范围

实现 MVP 3.1（[原始需求](requirements/original-v0.1.md)）：

- OpenAI 兼容入口 `POST /v1/chat/completions`，`stream=true` 直接拒绝。
- 多上游配置、价格快照、健康检查与熔断。
- cheapest / priority / latency-aware 三种策略，价格来源固定为配置。
- 平台适配：introspect、reserve、settle、release、按幂等键查询；outbox 同事务。
- 请求、attempt、结算、待对账的本地事实；日志、指标、追踪上下文。
- 分阶段重试：连接前失败可换上游；发送后、首字节后不换。
- SSRF、DNS rebinding、TLS、重定向、头部隔离、正文与密钥不落日志等安全约束。

不在本实现内：真实平台/上游、流式响应、embeddings、价格自动同步、管理界面、真实扣费、生产可用性声明、用户/充值/积分主账。

## 包结构

沿用 [modules.md](modules.md) 的依赖方向，并新增几个实现层包。新增包的依赖方向也向下，不反向依赖上层。

```text
cmd/relay-aggregator        组合根；--simulate 模式
internal/config             YAML 严格解析与校验；secret ref 只做格式校验
internal/observability      字段白名单 JSON 日志、进程内指标与 Prometheus 文本输出
internal/discovery          候选站模型发现与配置片段生成（离线工具，不进入转发路径）
internal/id                 UUIDv7 请求/attempt/结算标识
internal/clock              可注入时钟（TTL、熔断窗口、outbox 重试）
internal/pricing            整数金额算术（见下）
internal/usage              本地 request/attempt/settlement/outbox/对账事实 + Store 接口 + 内存实现
internal/storage/postgres   usage.Store 的 Postgres 实现 + migrations/
internal/upstream           上游目录与价格快照、健康/熔断、安全 HTTP 客户端
internal/router             纯内存选路（cheapest/priority/latency-aware）
internal/billing            平台适配、预留/结算/释放、outbox 工作器
internal/gateway            HTTP 入口与请求管线
internal/mock/platform      模拟平台（契约级 HTTP 服务）
internal/mock/upstream      模拟上游（OpenAI 兼容 HTTP 服务）
migrations/                 Postgres schema
```

`gateway` 是唯一导入所有业务包的地方；`cmd` 只做组合。`router` 不导入 `billing`，`upstream` 不导入 `billing`/`router`/`gateway`，`usage` 不导入 `billing`。

## 关键决策

### 金额

全部使用 `int64` minor 单位，禁用浮点。规则见 [billing-state-machine.md](billing-state-machine.md) 与 `internal/pricing`：

- 组件成本 = `round(tokens * minor_per_million / 1_000_000)`，round 为 half away from zero。
- 倍率/抽成：先按组件四舍五入求和，再对总和应用 bps。
- 价差：下游组件价 = 上游组件价 + `spread_minor_per_million`，再按 token 计费。
- 溢出返回 `pricing.ErrOverflow`，请求被拒绝，不截断。
- 预留上界 = 所有候选上游中「输入估算 + 输出上限」下最高的下游收费 × `(1 + reservation_headroom_bps)`；候选集合在预留时即可确定（与币种、模型有关），避免先路由后预留。路由在预留之后。

### 请求管线（gateway）

1. 读请求体（大小上限）、拒绝 `stream=true`、解析 `model`、`max_tokens`、消息内容用于输入估算。
2. 平台 introspect；失败 fail closed。余额明显不足早拒绝（预检只是早拒绝，不是原子预留）。
3. 计算预留上界；`require_max_tokens=true` 且无输出上限时在调用平台前拒绝。
4. reserve（幂等键 `reserve:{request_id}`）；结果未知时先按键查询，查询无果则不路由。
5. 纯内存路由（绑定同一 config/价格快照）。
6. attempt 循环：每次一个上游；阶段分类与重试规则见 [routing.md](routing.md)；`max_attempts` 含第一次；退避加抖动且不推后 deadline。
7. 成功且 usage 已知：billing 计算下游收费，同一 Store 事务写 `settle_pending` + settlement + outbox；把上游响应体原样返回。
8. 已送出但 usage/结果未知：`reconcile_pending`，不写金额，返回 `upstream_unknown`。
9. 全部 attempt 停在连接前：`release_pending` + outbox release；下游收费 0，原因 `not_sent`。

### 路由策略

- 候选过滤：模型存在价格、币种与平台返回一致、价格快照未过期（`price_snapshot_ttl`）、熔断状态允许用户流量（half-open 不接用户流量）。
- cheapest：配置成本最低；平局依次按健康分更高、`priority` 更小、`upstream_id` 字典序。权重不参与 cheapest。
- priority：`priority` 小者优先；同一优先级内按权重随机（注入 RNG）。
- latency-aware：在健康候选上按显式系数打分。分数 = `latency_bps * (ewma_latency / min_latency) + price_bps * (compare_cost / min_cost)`，小者胜；平局规则同上。`latency_bps`、`price_bps` 必须同时配置（`config` 校验拒绝启用缺系数的策略）；没有 EWMA 样本的候选使用 `latency_weights.default_latency`。延迟只来自快照，不在请求路径上探测。
- 决策时间预算只覆盖纯内存选路；`BenchmarkRouteDecision` 与 10000 次采样 p99 < 10ms 的测试写在 `internal/router`。

### 健康与熔断

- 每个上游 closed/open/half-open；被动统计滚动窗口失败数/失败率触发 open。
- 冷却后 half-open，只允许一个探活；连续成功 `half_open_successes` 次回 closed。
- 主动探活默认关闭（可能被上游收费）。若开启：探活收到真实响应时成本状态按 `health_check.may_incur_cost` 记为 `not_applicable` 或 `unknown`，后者进对账；禁止记 0。
- 429/5xx 默认不换上游；`switch_after_send` 必须为 false，配置校验拒绝 true。

### 计费状态机与 outbox

- 请求状态严格按 [billing-state-machine.md](billing-state-machine.md) 的有向图转移；Store 拒绝非法转移。
- `settle_pending`/`release_pending`/需要查询未知操作时，在同一事务写入请求状态、settlement（如有）和 outbox。
- outbox 工作器用同一幂等键重放；平台确认后才 ack。平台拒绝（超额、预留过期、冲突）转为对账项，不自动创建第二笔扣款。
- 两个工作器并发处理同一键：平台按幂等键去重，本地 settlement 唯一约束挡住第二笔。

### 安全

- 上游 URL 只允许 https，拒绝 userinfo、私网/回环/链路本地/保留地址、`localhost` 与云元数据主机名；每次拨号重新解析并检查全部地址（防 DNS rebinding）；TLS 1.2+ 且校验证书；默认不跟随重定向。
- 发往上游的请求头只允许 `Content-Type`、`Accept`、本服务生成的 `X-Request-Id` 与该上游 `Authorization`；下游 `Authorization`、`Cookie`、转发链头丢弃。
- 日志字段白名单，正文、密钥、原始 Authorization 无写入路径；指标标签不使用 `subject_ref`、`request_id`、`attempt_id`。
- 配置里没有关闭 TLS 校验的字段；解析器遇到未知键整份拒绝。

### Secret 与模拟

- 配置只出现 `secret://` 引用；`secret://env/NAME` 由本地开发解析器读取环境变量，`secret://placeholder/...` 不解析。仓库不含真实密钥。
- `--simulate` 模式（明确标注为模拟）：在进程内启动模拟平台与模拟上游，把配置里的 base URL 覆盖为回环测试服务，使用内存 Store、回环放行的测试 IP 策略。该模式只能用于演示和验收，不能指向真实平台。

## 验收与测试

`docs/phases.md` 的验收矩阵映射到以下测试（实现完成后写入 [phases.md](phases.md) 状态列）：

| 验收 | 测试 |
| --- | --- |
| 无效 Key / 余额不足 / 平台超时拒绝且上游 0 请求 | `internal/gateway` e2e |
| `stream=true` 拒绝 | gateway handler + e2e |
| reserve/settle/release 幂等重放 | billing + mock platform |
| 两工作器并发 settle 只生效一次 | billing + mock platform |
| outbox 提交后“崩溃”重启只结算一次 | gateway e2e（同一内存 Store 重建 runtime） |
| 送出后失败不再发第二个上游请求 | gateway e2e |
| 用量缺失 → 待对账、金额为空 | billing + gateway e2e |
| cheapest 选低价、无价/过期不选、连接前失败换上游、open 不接流量、half-open 不接用户流量 | router + gateway e2e |
| 10ms 只覆盖内存决策 | `BenchmarkRouteDecision` + p99 测试 |
| SSRF/头部隔离/日志脱敏 | upstream + observability 测试 |
| 空入口可编译、`go vet`、`gofmt` | CI |

模拟平台与模拟上游只实现 [integration-contract.md](integration-contract.md) 的提案形状，不代表真实平台行为。

## 协作与所有权

| 成员 | 负责目录 |
| --- | --- |
| Lead | `internal/usage`（内存实现）、`internal/gateway`、`internal/mock`、`cmd`、`migrations` 评审、README、docs、CI、Makefile、最终集成 |
| config 队友 | `internal/config`、`internal/observability`、`configs/aggregator.example.yaml` |
| routing 队友 | `internal/upstream`、`internal/router` |
| billing 队友 | `internal/billing` |
| storage 队友 | `internal/storage/postgres`、`migrations/` |

规则：

- 只写自己负责的目录；跨目录改动先通知 Lead。
- 共享契约文件（`internal/config/config.go` 的结构体、`internal/usage/types.go` 的接口、`internal/upstream/types.go`、`internal/router/types.go`、`internal/billing/types.go`、`internal/observability/observability.go` 的契约部分）可以加字段/方法，不要删改已有签名；需要改签名先通知 Lead。
- 不修改 `go.mod`/`go.sum`、`README.md`、`docs/`、`Makefile`、CI；依赖已加入，必要时通知 Lead。
- 不执行 `git commit`；Lead 统一提交。
- 每个包 `gofmt`、`go vet`、`go test ./内部包路径/...` 必须通过；不要跑全仓 `go test ./...`（其他包可能尚未完成）。
- 完成后用 `send_message` 给 Lead 报告：改了哪些文件、测试命令与结果、未完成项/风险。

## 本地命令（实现完成后）

```bash
go build ./...
go vet ./...
gofmt -l .
go test ./...
go test -race ./...
go test -bench=BenchmarkRouteDecision -benchmem ./internal/router
go run ./cmd/relay-aggregator --simulate --config configs/aggregator.example.yaml
```

## 相关文档

- [架构](architecture.md)
- [模块](modules.md)
- [平台契约](integration-contract.md)
- [计费状态机](billing-state-machine.md)
- [路由](routing.md)
- [安全](security.md)
- [可观测](observability.md)
- [阶段](phases.md)
