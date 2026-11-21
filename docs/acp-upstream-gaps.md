# ACP 迁移缺口（对照上游 billion-context）

上游仓库：`billion-context`（kernel 0.0.198+）。
本文件只记录**尚未迁移**的部分，避免再把近似实现当成完整移植。

## 1. kernel 层：基本完整

`kernel/src/*.ts` 48 个模块里，`internal/acp` 已有对应 Go 实现
（含 prune / sync / render-refs / truncate-tools / refold / handoff / view-latch 等）。

仍缺：

| 上游 | 作用 | 现状 |
|---|---|---|
| `transform-channel.ts` | 出站 body 的 wire 变换通道 | 由 `relay_adapter.go` 近似承担 |
| `index.ts` | barrel 导出 | 不需要 |

## 2. proxy / server 层：尚未迁移（关键缺口）

这一层是我们用 `internal/gateway/acp.go` + `relay_adapter.go` 手写近似的地方，
正因如此才会出现「compress 用错执行体」「ref 账本跨轮漂移」这类问题。

| 上游 | 行数 | 作用 | 不迁移的后果 |
|---|---|---|---|
| `src/server/relay.ts` | 3066 | 请求编排：prepare → 渲染 → 上游 → 压缩循环 → 持久化 | 我们的 tool loop 是简化版，轮次/视图/持久化语义不同 |
| `src/fold-reconcile.ts` | 2562 | 客户端重发历史导致 fold id 漂移时的对齐修复（#1921） | **已接入**：复用 `internal/context/core/reconcile.go` 的移植，经 `internal/gateway/acp_reconcile.go` 适配 ACP 类型 |
| `src/loop/core.ts` + adapters | ~2700 | 模型调用 compress 后的多轮重请求与视图刷新 | **已接入云端需要的子集**：`refreshFolded`（`internal/gateway/acp.go`）、fold 轮次上限、失败签名去重、预留余量；宿主特性（absorb/rules/ccr/image/panel）不做 |
| `src/stream.ts` | 1896 | SSE 流式转发与折叠感知 | **核心路径已接入**：流内 compress tool_call 捕获→执行→重请求→只回放最终答案；流式 usage 进 cache ledger；tag-echo 过滤（prose-only，跨 chunk 安全）；未迁：degenerate 续写/宿主专用租户逻辑 |
| `src/session.ts` | 2211 | 服务端 canonical transcript / fold 位置 / 持久化 | **已接入 transcript 部分**：复用 `internal/context/core/transcript.go`，ACP state 以 `transcript` 字段持久化（窗口 512 行 / 512 KiB，受 acpstore 1 MiB state 上限约束） |
| `src/server/snapshot-render.ts` | 676 | 服务端权威视图渲染（#3756） | **已接入**：复用 `internal/context/core/snapshot.go`，`acp.snapshot` 开关（off/shadow/on） |
| `src/preflight.ts` | 3289 | 模型驱动的 preflight 压缩 | 我们的 preflight 是 legacy 引擎的，不是 ACP 原语 |
| `src/plugin-render.ts` | 149 | 摘要 carrier 的锚点渲染 | 摘要位置在特殊视图下可能漂移 |

## 3. 已修复的具体偏差

`fix(acp): execute kernel tools on the host's original messages`（1640b8b）

- 旧行为：compress/decompress/search 解码 `turn.body` —— 已被内核渲染 tag、
  插入摘要、emergency truncate 改写过的 body。
- 后果：重解码得到新的 content-addressed id，模型从 nudge 拿到的 range 端点
  失配 → 内核标记 DEAD → 本会话后续 compress 全部被拒 → 退化为确定性截断。
- 修复：内核工具在**未装饰的原始请求体**上执行（对齐上游
  `compressMessages: originalMessages`）。
- 回归：`TestACPCompressExecutesOnPreNudgeBody` 在旧路径上精确复现
  `m00005 ... no longer back any visible or folded message`，修复后通过。

## 3.1 缓存层对齐（本轮补齐）

| 上游行为 | 我们之前 | 现在 |
|---|---|---|
| proxy 默认 `renderTags="text-only"` | 默认 `all`（tool-call/result 也打 tag） | 默认 text-only，可覆盖 |
| nudge 未触发时**不广告压缩工具**（no-growth turn 不引入 fold surface） | 每轮都注入，模型会连续主动折叠 | 只在 `Nudge.ShouldInject` 时注入 |
| cache ledger：每请求 sample + fold event，miss 归因 new/repay/ttl，fold 在 warm 样本前持续 claim | 无账本，只能外部估算 | state 内置有界 ledger（64 条）+ `acp usage` 日志行 |

实测（12 轮，limit 22000）：稳定轮命中 94–99%，与上游 README 的
96–99% 一致；总命中 76.7% 是因为 12 轮内有 2 次 fold，compress repay 占
13.9%（上游 ≤2% 是长会话摊薄后的稳态）。

`acp_cache` 报告与逐 fold 经济账已接入：`internal/gateway/acp_cache_report.go`
用状态里的 sample/fold ledger 调 `BuildCacheReport` / `FormatCacheReport`，
模型可调用 `acp_cache` 工具取完整报告，每次有 fold 的请求后还会记录
`acp cache economics` 行（gross/repay/summary/net + PAID BACK 计数）。
价格档 `acp.price_profile`（w/r/q）缺省对齐上游 1/0.1/4。

实测（20 轮 tool corpus, 100k）：两次 fold 的累计
gross=796,851 / repay=34,748 / summary=1,077 / net=761,026，
两次均 PAID BACK；单次 fold 后第一轮会短暂 NOT PAID BACK（re-pay 未摊完）。

### 验证：两个 corpus 的 cache 归因

| corpus | prompt | 命中 | compress repay | 耗时 |
|---|---|---|---|---|
| 12 轮纯文本, 22k | 230,544 → 132,900 | 76.7% | 13.9% | 36.3s |
| 12 轮 tool output, 22k | 542,124 → 176,384 | 49.5% | 27.2% | 27.9s |
| 20 轮 tool output, 100k | 1,459,060 → 655,975 | 79.2% | **4.9%** | 35.3s |

上游“压缩成本 ≤2%”是长会话稳态：fold 越稀疏，单次 repay（≈fold 后的存活视图）
被摊得越薄。22k 窗口每 3 轮折一次时 repay 必然高；100k 窗口每 9 轮折一次时
repay 降到 4.9%，单次 fold 约 8k tokens。归因现在可以直接从 `acp usage` 日志读出。

tool-last body 的 nudge 注入修复见 `fix(acp): inject the nudge as a trailing
ephemeral user message`：旧实现只认 latest user，agent 回合最后一条是 tool
result 时 nudge 被静默丢弃（12 轮里 9 次），模型根本没机会 fold。

## 4. 另一处已修复的语义偏差：token 计数来源

`fix(acp): use upstream-measured input tokens`：旧实现把**客户端原始 body 的
估算**传给 kernel，估算偏大（12 轮场景 28k vs 实测 10k），导致 emergency
truncate 在没有模型 fold 的情况下提前触发——这违反“压缩由模型决定”。

现在 `CompressionState.lastInputTokens` 持久化上一轮 provider 实测输入，
adapter 优先用它作为 `tokenCount`（metadata `tokenCountSource=usage`），
只在没有样本时才回退估算。截断只在 provider 真实测量超限时保底。

## 5. 迁移顺序与状态

1. ~~`fold-reconcile.ts`~~：已完成（复用 `internal/context/core` 的 2088 行移植；
   `internal/gateway/acp_reconcile.go` 负责 ACP 类型适配；`acp.reconcile` 默认 repair）。
2. ~~`snapshot-render.ts` + transcript~~：已完成（`internal/gateway/acp_snapshot.go`；
   `acp.snapshot=off|shadow|on`，默认 off）。
3. ~~`loop/` 云端子集~~：已完成（refreshFolded + 轮次/预算 + 失败去重）。
   宿主特性不做：absorb / rules / ccr / image rescale / panel / continuity judge。
4. ~~`stream.ts` 核心路径~~：已完成（流内 fold、usage ledger、tag-echo）。
   未迁：degenerate 续写、宿主专属流式租户逻辑。
5. `preflight.ts`：最后做，依赖前四项。

### 流式验证（真实 DeepSeek）

6 轮流式请求：`stream:true` + `include_usage`，缓存 99%+，无 tag echo。
第 7 轮 nudge armed，模型在 SSE 流中返回 compress；relay 捕获→执行→重请求，
客户端只看到最终答案（8 个 chunk），prompt 17,151 → 6,609。
`acp usage` 账本把 re-pay 记在第 7/8 轮（6,609 / 6,609），第 9 轮恢复（28）。

## 5. 当前开关状态

- 生产：ACP `enabled=false` / shadow，legacy 压缩 shadow，memory 关闭。
- 本地 ACP active 已验证：真实模型 12 轮 fold 7 次，prompt 230,544 → 108,114。
- 在上述 2~3 迁移完成前，不建议生产打开 ACP active。
