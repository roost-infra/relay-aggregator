# 模块边界

状态：边界说明。实现分支已按这些边界完成 Phase 1 / Phase 2 的模拟实现；包列表增加了实现层包（`id`、`clock`、`pricing`、`storage/postgres`、`mock/*`），见 [实现说明](implementation.md)。

## 已知事实

转录中的模块是 Gateway、Router、Upstream Manager、Billing Adapter、Logger / Metrics。本仓库用并列的 Go 包表达，并补上 Usage 与 Config。Usage 负责 attempt 事实，避免 Billing 在记账时反过来驱动选路。

包必须并列。若把 Router 放进 Gateway 目录，选路会变成入口的私有细节，熔断和计费也无法单独验收。

## 依赖方向

```mermaid
flowchart TD
  cmd["cmd/relay-aggregator"]
  gw["gateway"]
  router["router"]
  up["upstream"]
  bill["billing"]
  usage["usage"]
  obs["observability"]
  cfg["config"]

  cmd --> gw
  cmd --> cfg
  gw --> router
  gw --> bill
  gw --> usage
  gw --> up
  gw --> obs
  gw --> cfg
  router --> up
  router --> cfg
  up --> cfg
  up --> obs
  bill --> usage
  bill --> cfg
  bill --> obs
  usage --> cfg
```

允许的方向就是上图。另外约定：

- `internal` 任何包都不导入 `cmd`。
- 除 `cmd` 外，不导入 `gateway`。
- `router` 不导入 `billing`。`billing` 不导入 `router`。
- `upstream` 不导入 `billing`、`router`、`gateway`。
- `usage` 不导入 `billing`。计费需要事实时，由 `billing` 读取 `usage`。
- `observability` 和 `config` 不导入其他内部包。

实现分支里 `cmd` 是唯一组合根，导入全部业务包；`internal` 包之间的导入方向仍遵守上面的约束。实现新增的 `internal/pricing`、`internal/id`、`internal/clock` 是向下依赖的叶子包，不反向依赖上层；`internal/discovery` 只被离线工具 `cmd/relay-discover` 使用，不进入转发路径。

## 包

| 包 | 职责 | 不负责 |
| --- | --- | --- |
| [cmd/relay-aggregator](../cmd/relay-aggregator/README.md) | 将来的组合根 | 当前不监听、不转发、不扣费 |
| [gateway](../internal/gateway/README.md) | 准入、调用各模块、组装响应 | 选路算法、平台协议细节、用户主数据 |
| [router](../internal/router/README.md) | 内存选路、平局规则、读取熔断快照 | 发 HTTP、扣费、执行探活 |
| [upstream](../internal/upstream/README.md) | 上游目录、价格与健康快照、将来的客户端 | 策略目标、结算 |
| [billing](../internal/billing/README.md) | 平台适配、预留/结算/释放、本地结算状态、outbox | 余额主账、选路 |
| [usage](../internal/usage/README.md) | request 与 attempt 事实，含未知成本 | 调用平台扣费 |
| [observability](../internal/observability/README.md) | 日志、指标、追踪的边界 | 业务决策 |
| [config](../internal/config/README.md) | 将来的加载与校验 | 当前进程不加载示例文件 |

## 提议接口（未编写）

下列签名只说明将来模块之间传递什么。不要把它们加入 `.go` 文件，除非同时写上 [phases.md](phases.md) 里的测试。

Gateway 接收已经限定体积的 HTTP 请求，生成 `request_id`，先问 Billing 做鉴权和预留，再问 Router 要一个候选，把发送阶段交回 Gateway 或 Upstream 客户端，最后让 Usage 落事实、让 Billing 提交 outbox。

Router 的输入是一份不可变快照：候选上游、价格、健康、熔断状态、策略名、deadline。输出是选中的 `upstream_id`，或一个原因码（无候选、无价格、全部熔断）。Router 不发起网络调用，这样决策时间才可能单独测量。

Upstream 对外提供快照读取，以及将来的 `Do(attempt)` 。`Do` 必须返回阶段：连接前失败、已发送未知、已有首字节、完成。Billing 不调用 `Do`。

Billing 对外提供 `Authorize`、`Reserve`、`EnqueueSettle`、`EnqueueRelease`。它保存 `subject_ref` 和结算状态。它不保存余额，也不根据本地记录总和拒绝下一笔请求。余额判断只来自平台的当次响应。

Usage 追加 attempt。成本字段允许为空，并带 `cost_status`。禁止用 0 填充未知成本。

## 设计提案与待核实

模块划分是设计提案。平台真实接口是待核实，所以 Billing 的方法只能先对着 [integration-contract.md](integration-contract.md) 的提案实现模拟，不能在契约确认前连接生产平台。

安全约束跨在 Gateway 和 Upstream 上，集中写在 [security.md](security.md)。指标名称写在 [observability.md](observability.md)。

## 相关文档

- [架构](architecture.md)
- [计费状态机](billing-state-machine.md)
- [路由](routing.md)
- [平台契约](integration-contract.md)
