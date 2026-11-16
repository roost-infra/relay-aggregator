# 分阶段与验收

阶段名称沿用 [用户需求转录](requirements/original-v0.1.md)。本文件只加验收和门禁，不改阶段目标。设计阶段没有实现；实现分支已完成 **Phase 1 与 Phase 2 的模拟验收**，Phase 3 未实现。结论措辞保持：模拟通过，不是生产可用。

## 已知事实

- Phase 1：单上游透传 + 鉴权扣费（验证链路）
- Phase 2：多上游 + 基础 cheapest 路由 + 健康检查
- Phase 3：价格自动同步 + 管理界面 + 更精细策略

实现分支已有 `/healthz` / `/readyz`（进程存活与就绪，不是上游健康检查），并完成了 Phase 1 / Phase 2 的模拟验收。没有接真实平台或真实上游，Phase 3 未实现。测试与验收映射见 [实现说明](implementation.md)。

## 设计提案

### 共同门禁

真实平台接口接通之前，结论最多是「模拟通过」。模拟通过不能称为生产可用。

上线真实扣费前还要满足 [integration-contract.md](integration-contract.md) 的上线门禁：书面契约或沙箱对准、幂等重放、并发预留、崩溃恢复、TTL 行为已记录、退化开关保持关闭、密钥不在 Git 中。

### Phase 1

目标保持转录原文：一条上游上的透传，加上鉴权和扣费，用来验证链路。

实现分支验收（模拟，测试见 [实现说明](implementation.md)）：

- 模拟平台和模拟上游，不访问真实网络服务。
- Key 无效、余额不足、平台超时三条都拒绝，且模拟上游收到 0 次请求。
- `stream=true` 被拒绝。
- 预留、结算、释放在模拟平台上按幂等键重放。
- 两个工作器并发 settle 同一 `request_id`，只产生一次扣减效果。
- outbox 提交后杀进程，重启只结算一次。
- 请求字节送出后的失败不会发出第二次上游请求。
- 用量缺失时结算状态为待对账，成本列为空。

### Phase 2

目标保持转录原文：多个上游、基础 cheapest、健康检查。

实现分支验收（模拟，测试见 [实现说明](implementation.md)）：

- 两个模拟上游，cheapest 选配置价更低的一个。
- 无价或快照过期的上游不被选中。
- 连接前失败才会换到第二个上游。
- 熔断为 open 的上游不被选中；half-open 不承接用户流量。
- 健康检查若没有发生真实调用，成本保持 `not_applicable`，不记 0。若探活可能收费，则成本为 `unknown` 并进入对账。

价格来源仍是配置。本阶段不启用定价接口抓取。

### Phase 3

目标保持转录原文：价格自动同步、管理界面、更细策略。

将来验收，本次未做：

- 同步失败时，未过期快照仍可使用；没有未过期快照则不路由。
- 管理操作的身份来自现有平台，本服务没有独立管理员口令。
- latency-aware 在系数不全时拒绝启用。
- 流式只有在 [routing.md](routing.md) 的后期设计被接受后才实现。Phase 3 不自动包含流式。

## 验收矩阵（实现分支）

「文档检查」表示可以在本分支阅读对应文件。「测试」是仓库里实际存在、可执行的测试。「实现状态」描述代码现状与边界。

| 验收项 | 文档 | 测试 | 实现状态 |
| --- | --- | --- | --- |
| 原始需求与澄清分离 | [PRD](PRD.md)、[转录](requirements/original-v0.1.md) | 无 | 文档保持原样；实现分支另加实现说明 |
| 模块边界与依赖方向 | [modules.md](modules.md) | 编译期依赖方向（import 图） | 已实现，新增叶子包已记录 |
| 平台契约为提案 | [integration-contract.md](integration-contract.md) | `internal/billing` 平台客户端 + `internal/mock/platform` 契约测试 | 已按提案形状实现，未接真实平台 |
| 预留 / 结算 / 释放状态机 | [billing-state-machine.md](billing-state-machine.md) | `internal/usage` 转移测试、`internal/billing` 测试 | 已实现（模拟） |
| 仅余额加扣减时的门禁 | [integration-contract.md](integration-contract.md) | 配置校验拒绝 `allow_degraded_balance_deduct=true` | 已实现；开关在示例中为 false |
| 幂等与 outbox | [billing-state-machine.md](billing-state-machine.md) | double-settle、两 worker、崩溃恢复测试 | 已实现（模拟） |
| 重试分阶段 | [routing.md](routing.md) | gateway e2e：连接前失败换上游、发送后不换 | 已实现（模拟） |
| `stream=true` 拒绝 | [routing.md](routing.md) | gateway e2e / handler 测试 | 已实现 |
| 按配置价选路 | [routing.md](routing.md) | `internal/router` 表驱动测试 + gateway e2e | 已实现（模拟） |
| 10ms 只覆盖内存决策 | [routing.md](routing.md) | `BenchmarkRouteDecision` + 10000 采样 p99 测试 | 已测量：本机 p99 约 24–36µs，不声称生产达标 |
| SSRF、头部隔离、日志脱敏 | [security.md](security.md) | `internal/upstream`、`internal/observability`、gateway 测试 | 已实现 |
| 空入口可编译 | [根 README](../README.md) | CI：build/vet/gofmt/test | 入口已是完整组合根，`--simulate` 可端到端运行 |
| 真实平台对接 | [open-questions.md](open-questions.md) | 无（沙箱对准未做） | 未对接；模拟通过 ≠ 生产可用 |
| 生产可用 | [integration-contract.md](integration-contract.md) 上线门禁 | 门禁未执行 | 不能称为生产可用 |

编译、vet、gofmt 与测试以实际执行的命令输出为准（`make build/test/race/fmt`、`.github/workflows/ci.yml`）。文档不代替命令输出。

## 待核实

阶段顺序本身沿用原文。是否把流式提前、是否允许在没有预留接口时进入 Phase 1，都要先回答 [open-questions.md](open-questions.md)。在回答前，退化开关保持关闭。

## 相关文档

- [PRD](PRD.md)
- [计费状态机](billing-state-machine.md)
- [路由](routing.md)
- [实现说明](implementation.md)
- [待确认](open-questions.md)
