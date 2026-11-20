# internal/context 接口契约（并行开发用）

本文件由 Lead 维护，用于让多个子任务在**不互相改文件**的前提下并行开发。实现方可增补内部函数，但跨包边界保持以下形状；如需变更，先在本文件记录并通知 Lead。

参考方案：`/Users/hjx/Documents/deepseek/roost-context-compression-plan.md`
参考实现：`/tmp/billion-context/kernel/src`（只读参考，勿复制受版权保护的表达）

## 目录所有权

| 目录 | Owner | 说明 |
|---|---|---|
| `internal/context/core/` | Agent-core | 纯函数压缩内核，无 IO、无网络 |
| `internal/context/wire/` | Agent-wire | 三协议请求/响应/SSE 适配 |
| `internal/context/session/` | Agent-session | 会话 key、锁、状态读写 |
| `internal/context/store/` | Agent-session | Redis/Postgres 实现、加密 |
| `internal/context/tokenize/` | Agent-session | tokenizer 与计数 |
| `internal/context/engine/` | Agent-engine | 组合 core+wire+session，工具循环 |
| `internal/gateway/`、`internal/config/`、`internal/billing/`、`cmd/` | Agent-engine | 仅 engine 集成时修改 |
| `internal/context/e2e/` | Lead | 验收与真实 e2e |

禁止跨目录写文件；需要对方能力时先定义本地 interface，由 engine 适配。

## core 包

```go
package core

type Protocol string
const (
    ProtocolAnthropic Protocol = "anthropic"
    ProtocolOpenAIChat Protocol = "openai-chat"
    ProtocolOpenAIResponses Protocol = "openai-responses"
)

type Message struct {
    Ref         string            // mNNNNN
    RawID       string
    Role        string            // user|assistant|system|tool
    ContentType string            // text|tool-call|tool-result|reasoning|image
    Text        string
    ToolName    string
    ToolCallID  string
    Pinned      bool              // 第一条 user
    Meta        map[string]string
}

type Block struct {
    BlockID             string
    RunID               string
    Tier                int
    Topic               string
    Summary             string
    DirectMessageIDs    []string
    EffectiveMessageIDs []string
    DirectBlockIDs      []string
    CreatedAt           int64
    SurvivedCount       int
    Generation          string // young|old
    Active              bool
}

type RefMap struct { /* raw <-> ref 双向，JSON 可序列化 */ }

type NudgeState struct {
    LastPerMessageNudgeTokens int64
    LastNudgeShownTokens      int64
    BaselineTokens            int64
    LastCompressionAt         int64
    LastCompressionTokens     int64
    Anchors                   map[string]string
    // v3 触发/经济学字段（全部 additive + omitempty，v2 状态无损升级）
    LastCompressionBaselineTokens int64 // fold 当轮的 meter，供 tool-loop 重折守卫
    LastCompressionSummaryTokens  int64 // sigma：最近一次 fold 的摘要 token
    LastCompressionTurn           int64 // fold 的 session turn epoch（cooldown 起点）
    TurnIndex                     int64 // 已准备轮次计数器（idle/cooldown 窗口）
    IdleRounds                    int   // 连续「已注入 nudge 但无 fold」轮数
    ConsecutiveDecisionFailures   int   // decision ladder 连续硬失败计数（阈值 3）
    SelfHealSuppressed            bool  // idle 锁存（nudgeSuppressed）
    SelfHealSince                 int64 // 锁存起始 unix 秒（#3004 cap）
    SelfHealReason                string
    LastCacheReadTokens           int64 // 上一轮结算的 cache_read（economics 测量）
    LastCacheReadAt               int64
}

type State struct {
    SessionID     string
    Blocks        []Block
    Refs          RefMap
    Nudge         NudgeState
    Stats         Stats
    NextBlockID   int
    NextRunID     int
    SchemaVersion int                 // 当前为 3；v1/v2 状态可无损 decode（新增字段取零值）
    Usage         *UsageMeter         // 跨轮 token meter（上游 input_tokens/cache_read）
    SystemAnchors map[string]SystemAnchor // 按 wire surface 的粘性 system 头
    CacheMarks    []string            // Anthropic 累积 cache_control ledger（稳定消息 key）
    LastComposition map[string]int64  // ProcessTurn 后视图快照（Status 用）
    LastRanges      []RangeStat
    Transcript    *Transcript         // 服务端 canonical transcript（snapshot render）
    Lineage       Lineage             // fold 对账 / 覆盖证据 / drift
    Compaction       *CompactionBoundary
    NativeCompaction *CompactionBoundary
    PreCompactionArchive map[string]ArchiveEntry
    DeadRefs      []string
}

type UsageMeter struct {
    InputTokens      int64   // 上一轮上游 input_tokens；0 = 尚未测量
    InputSource      string  // "usage" | "estimate"（仅观测；0 时按 estimate）
    LocalEstimate    int64   // 无 usage 上游的本地估价 fallback
    CacheReadTokens  int64   // 上一轮 cache_read（cache-aware gate 的唯一测量来源）
    CacheWriteTokens int64
}

const (
    UsageSourceUpstream = "usage"
    UsageSourceEstimate = "estimate"
)

// Schema v3 是 additive：v2（以及 v1）blob 的字段名/类型未变，DecodeState 直接
// json.Unmarshal 后 stamp 为 3；触发/经济学新增字段零值即旧行为。
// session.CurrentSchemaVersion 必须等于 core.SchemaVersion。

type Stats struct {
    TokensCompressed  int64
    CompressionCount  int64
    FailedCompressions int64
}

type Config struct {
    Enabled                bool
    MinInputTokens         int64
    MaxInputTokens         int64
    ContextWindow          int64
    GrowthFloorTokens      int64
    GrowthEffectiveFloor   float64
    FillFloorPct           float64
    PreserveRecentMessages int
    PreserveRecentTokens   int64
    MaxSummaryTokens       int64
    MaxCompressionRatio    float64
    MaxBlocks              int
    PromotionThreshold     int
    Tier2TriggerTokens     int64
    Tier3TriggerTokens     int64
    ProtectedTools         []string
    Timezone               string
}

type Range struct {
    StartRef string
    EndRef   string
    Summary  string
    Topic    string
}

type Nudge struct {
    ShouldInject      bool
    Reason            string
    CompressibleRanges []RangeStat
    ContextUsage      float64
}

type RangeStat struct {
    StartRef  string
    EndRef    string
    Tokens    int64
    Messages  int
    ToolRatio float64
}

type ProcessResult struct {
    Messages []Message        // 已 prune/渲染，可写回 wire
    State    State
    Nudge    *Nudge
    Dropped  []string          // debug: 被覆盖的消息 ref
}

// 纯函数，无 IO。
type Core interface {
    ProcessTurn(messages []Message, state State, cfg Config, tokenCount int64) ProcessResult
    ApplyCompression(ranges []Range, messages []Message, state State, cfg Config) (State, ApplyResult, error)
    ResolveBoundaries(startRef, endRef string, messages []Message, state State) (start, end int, err error)
    Decompress(blockID string, state State) (*Block, []string, error) // 返回块与被恢复的 message refs
    Search(query string, state State, messages []Message) []SearchHit
    Status(state State, tokenCount int64, cfg Config) StatusReport
    DecideNudge(state State, tokenCount int64, cfg Config, ranges []RangeStat) Nudge
}

type ApplyResult struct {
    BlocksCreated int
    TokensCompressed int64
    Errors []string
}

type SearchHit struct {
    BlockID string
    Ref     string
    Snippet string
    Score   float64
}

type StatusReport struct {
    TokenCount int64
    Composition map[string]int64
    ActiveBlocks []Block
    CompressibleRanges []RangeStat
}
```

实现要求：
- `ProcessTurn` 必须实现：assign-refs、sync-blocks、merge-blocks、prune（首条 user pin、tool 对安全）、filter、hide 压缩调用、nudge 决策、emergency truncate、render refs。
- 纯函数、可重入、不可 panic；所有错误返回而非 os.Exit。
- JSON 序列化友好（State/Block/RefMap 必须是可 JSON 的）。
- 不 import `internal/gateway`、`internal/upstream`、`internal/billing`。

## wire 包

```go
package wire

type Request struct {
    Protocol  core.Protocol
    Model     string
    MaxTokens int64
    Stream    bool
    Original  []byte
    Messages  []core.Message
    System    string
    Tools     []ToolDef
}

type ToolDef struct {
    Name        string
    Description string
    Schema      map[string]any
}

type Adapter interface {
    Protocol() core.Protocol
    ParseRequest(body []byte) (*Request, error)
    // 把压缩后的消息、系统提示、nudge、工具与 cache 断点注入回协议 body；保留客户端原有字段。
    RenderRequest(req *Request, messages []core.Message, opts RenderOptions) ([]byte, error)
    // 从上游非流式响应提取 usage 与压缩工具调用。
    ParseResponse(body []byte) (*Usage, []ToolCall, error)
    // 从上游 SSE 行提取 usage / 工具调用增量；不消费/改写字节。
    ParseStreamLine(line []byte, acc *StreamAcc) (*UsageDelta, []ToolCallDelta, error)
    // 构造 tool_result 消息（用于工具循环的下一轮请求）。
    RenderToolResult(call ToolCall, resultJSON []byte, messages []core.Message) ([]core.Message, error)
    // 构造 Anthropic/Responses 的原生工具结果事件（若需要回给客户端；压缩工具默认隐藏）。
}

// RenderOptions 是 RenderRequest 的渲染选项（所有协议共用；字段按协议生效）。
type RenderOptions struct {
    // SystemAppend: 稳定 system 追加文本（压缩 doctrine）；StableSystem 非空时忽略。
    SystemAppend string
    // Tools: upsert 工具面；保留客户端条目原有位置与未知字段（cache_control 等）。
    Tools []ToolDef
    // NudgeText: 末尾 ephemeral user turn；永不进入稳定前缀、永不带 cache 断点。
    NudgeText string
    // StableSystem: 锚定后的 system 原值（Anthropic）；按字节转发，不追加 SystemAppend。
    StableSystem *SystemOverride
    // SystemNotes: ephemeral 尾部 system drift/standing notes，位于 NudgeText 之前。
    SystemNotes []string
    // CacheMarks: 需要 cache_control 的稳定消息 key（core.MessageKey）；由
    // wire.ComputeAnthropicMessageMarks 计算，ephemeral 尾部不标记。
    CacheMarks map[string]bool
    // CacheSystem: 无客户端 system breakpoint 时给最后一个 system block 打点。
    CacheSystem bool
    // NudgePlacement: ephemeral 尾部（SystemNotes + NudgeText）的插入位置。
    // 零值 TailAppend 追加；Anthropic 用 TailBeforeTrailingSystemRun，插在
    // 末尾 role:"system" run 之前（billion-context insertBeforeTrailingSystemRun）。
    // 无尾部 system run 时字节与追加完全一致。Chat/Responses 保持追加。
    NudgePlacement TailPlacement
}

// TailPlacement 是 ephemeral 尾部的插入策略；TailAppend 为唯一零值。
type TailPlacement int

// InsertBeforeTrailingSystemRun / PlaceEphemeralTail / RenderedTailPosition
// 是 wire 提供的插入与渲染后校验 helper：后者只做结构扫描，不返回消息文本。

// SystemOverride 是 system slot 的精确 JSON 值（string / []any / nil）。
type SystemOverride struct { Value any }

```

`Usage` 字段：Input, Output, CacheRead, CacheWrite, RawInput（客户端原始 tokenizer 计数）。  
Tokenize 由 engine 注入，wire 不直接依赖具体 tokenizer。

### Anthropic cache_control（wire 是唯一权威）

```go
const (
    AnthropicMessageMarkCap        = 3   // 加上 system 断点 = Anthropic 4 个断点预算
    AnthropicCacheBreakpointBudget = 4
    AnthropicCacheMarkIDsKey       = "anthropicCacheMarkIds"
)

type AnthropicMessageMarks struct {
    Marks      map[string]bool // 本轮要打的稳定消息 key
    MessageIDs []string        // 累积 ledger，持久化给下一轮
}

func ComputeAnthropicMessageMarks(messages []core.Message, ephemeralTailCount int, previousMessageIDs []string) AnthropicMessageMarks
// ExtendAnthropicMessageMarks 同上，但把断点预算补满（新 mark 从最新稳定消息向前取）；
// 仅供「落 fold 的那一轮」使用：fold 重写了 anchor 之前的全部字节，那一轮必须为下一轮
// 重新播种 cache，而被覆盖后只剩一个落在可变尾消息上的断点时下一轮就无从命中。
func ExtendAnthropicMessageMarks(messages []core.Message, ephemeralTailCount int, previousMessageIDs []string, limit int) AnthropicMessageMarks
func ComputeAnthropicMessageMarksFromMetadata(messages []core.Message, ephemeralTailCount int, metadata map[string]any) AnthropicMessageMarks
func AnthropicCacheMarkIDs(metadata map[string]any) []string
func SetAnthropicCacheMarkIDs(metadata map[string]any, ids []string)
func AnthropicMessagesCarryCacheControl(messages []core.Message) bool
func AnthropicMessageCarriesCacheControl(msg core.Message) bool
```

规则：累积增量断点（已被 mark 的稳定消息保持 mark，只有被折叠覆盖才退役）；上限 3+system；
新 mark 落在最后一个 STABLE 消息，ephemeral 尾部不进入候选；客户端已有 cache_control
（messages/system/tools 任一，预算共享）时 relay 完全让位。engine 只保留
`internal/context/engine/cache.go` 的薄适配器，把 plan.MessageIDs 持久化到 `State.CacheMarks`；
不要在 engine 复制算法。

**fold 轮的 cache 重新播种（`engine/tools.go foldCacheMarks`）**：stable 轮的 plan 在
Prepare 里按 PRE-fold 视图计算，只适用于尚未落 fold 的几轮；`finalizeFoldRound` /
`finalizeCompressedLoop` 必须按 POST-fold 稳定视图（`p.WorkingMessages`，不含本轮
tool_use/tool_result 记录）重算并补满断点，再把 ledger 持久化。原因：fold 重写了
anchor 之前的全部字节，旧断点全部失效；若沿用一个落在客户端尾消息上的 mark，而
下一轮客户端替换了该消息（stateless 重发常见），下一轮没有任何断点位于共享前缀内，
`cache_read` 归 0。补满后至少有一个断点落在下一轮仍会发送的字节上。前缀诊断见
`internal/context/wire/prefix.go`（`PrefixDiagOf`/`ComparePrefixes`，只含 hash/计数/位置，
不含内容）；`CONTEXT_DEBUG_PREFIX=1` 把 `prefix_*` 事件提升到 info。

**输出预算门（`engine/outputBudgetBlocksFold`）**：compress 调用属于模型输出，客户端
`max_tokens` 小于 `MaxSummaryTokens + FoldOutputOverheadTokens` 时参数必然被截断
（日志特征 `compress_parse missing-content keys=[]`），因此该轮不注入压缩面、不发
directive：无 active fold 时直接 passthrough；有 active fold 时按纯复用轮渲染
（保留 fold、去掉工具面）。`MinFoldOutputTokens` 可覆盖（>0 显式下限，<0 关闭）。

## session / store 包

```go
package session

type Key struct {
    OrgID     string
    APIKeyHash string
    Model     string
    SessionID string          // 显式或 hash
}

type Store interface {
    Load(ctx context.Context, k Key) (core.State, bool, error)
    Save(ctx context.Context, k Key, st core.State, ttl time.Duration) error
    Lock(ctx context.Context, k Key, ttl time.Duration) (unlock func(), err error)
    LoadMessages(ctx context.Context, k Key) ([]core.Message, error)
    AppendMessages(ctx context.Context, k Key, msgs []core.Message) error
    SaveCompression(ctx context.Context, k Key, record CompressionRecord) error
}

type CompressionRecord struct {
    RequestID string
    Ranges []core.Range
    BeforeTokens int64
    AfterTokens int64
    BillableTokens int64
    UpstreamInputTokens int64
    UpstreamOutputTokens int64
    CacheReadTokens int64
}
```

- `session` 只依赖 `core`；`store` 提供 Redis/Postgres 实现与内存实现（测试用）。
- `CurrentSchemaVersion = core.SchemaVersion`（当前 3）。v1/v2 blob 可无损 decode：所有新增
  字段都是 additive，缺省为零值；EncodeState 永远 stamp 当前版本，DecodeState 拒绝 > 当前版本。
- 内存实现必须线程安全。
- Postgres schema 见方案文档 §6.3；migrations 放 `migrations/`，不得修改已有 migration。

## tokenize 包

```go
package tokenize
type Counter interface {
    Count(text string, model string) (int64, error)
    CountMessages(msgs []core.Message, model string) (int64, error)
}
```
- OpenAI 族用 tiktoken；Anthropic 优先可注入的 count_tokens 函数；失败回退 `len/4 + CJK`。
- 提供 `NewFallbackCounter()` 用于测试。

## engine 包（组合根）

```go
package engine
type Engine struct { /* core.Core, wire.Adapter, session.Store, tokenize.Counter, config */ }
type PrepareInput struct {
    Protocol core.Protocol
    APIKey   string
    Body     []byte
    RequestID string
    OrgID    string
}
type Prepared struct {
    Body []byte
    SessionKey session.Key
    // 用于结算：原始 token 数、压缩后消息、计划
    BillableInputTokens int64
    State core.State
    // 工具循环时由 relay 调用的回调
}
func (e *Engine) Prepare(ctx, in PrepareInput) (*Prepared, error) // fail-open: 返回原 body + nil error 表示跳过压缩
func (e *Engine) OnResponse(ctx, prepared *Prepared, usage wire.Usage) (*SettleInfo, error)
func (e *Engine) OnToolCalls(ctx, prepared *Prepared, calls []wire.ToolCall) (followupBody []byte, done bool, err error)
```

engine 负责：
- session key 解析（显式 header/metadata 优先，hash 兜底）
- 读取 state/messages，ProcessTurn，wire.RenderRequest
- 记录 billable/upstream 双口径
- 工具循环：compress/decompress/search/status；最多 2 轮；失败 fail-open
- 全局开关/灰度（按 key/org/model/token 阈值）

### 触发门（core）与 fold 复用

`core.DecideNudge` 是 billion-context `decideNudge` + `lane-decisions.nudgeOn` 的移植：

```
fill        = tokenCount / ContextWindow                       // < FillFloorPct 不 arm
growthFloor = max(MinGrowthFloorTokens, GrowthEffectiveFloor*GrowthFloorTokens)  // 默认 22500
baseline    = lastNudgeShownTokens || lastPerMessageNudgeTokens || BaselineTokens || tokenCount
growth      = tokenCount - baseline
arm         = fill >= FillFloorPct
           && pending > 0
           && !selfHealSuppressed (除非 decision fallback 击穿)
           && cooldownTurns == 0
           && (growth >= growthFloor || firstSight)            // firstSight 仅限从未 fold 的会话
```

无增长时 `ShouldInject=false` 且 `Nudge.Trigger` 带 `Armed/Reason/GrowthTokens/
BaselineTokens/GrowthFloorTokens/PendingTokens/IdleRounds/SelfHealSuppressed/
CooldownTurns/FirstSight/DecisionLadder`。`engine.Prepare` 在未 arm 且已有 active fold 时
进入 **fold 复用**：渲染持久化 summary，不注入压缩工具/doctrine/decision/nudge，保持稳定
前缀的 cache marks；`Result=fold_reuse`。压缩 tool-loop 在一次成功 fold 后立即收尾
（保留本轮 tool_use/tool_result，但撤掉整个压缩工具面），因此一轮最多一次 fold。

idle / cooldown / ladder 常量（`core/trigger.go`）：`DefaultIdleSuppressRounds=5`、
`DefaultIdleSuppressCapSeconds=600`、`DecisionFallbackThreshold=3`。成功 fold 会清零
idle 计数并解除 `SelfHealSuppressed`（证据优先），锁存超过 cap 后无条件解除（#3004）。

### cache-aware 压缩门（engine）

```go
type PriceProfile struct { Write, Read, Output float64 } // 默认 w=1, r=0.1, q=4

type CacheAwareConfig struct {
    Enabled              bool    // 默认 true
    CacheReadPriceRatio  float64 // r，默认 0.1
    CacheWritePriceRatio float64 // w，默认 1.0
    OutputPriceRatio     float64 // q，默认 4.0
    ExpectedTurns        float64 // 预检回本窗口，默认 1
    MinSavingTokens      int64   // 默认 0
    MinSavingRatio       float64 // 默认 0
    MaxCacheLossRatio    float64 // 默认 1.0：one_time_cost/expected_saving 达到 1 即跳过
}
```

`ContextCompressionConfig.CacheAware *CacheAwareConfig` 为 nil 时使用上面的默认值；
显式 `&CacheAwareConfig{Enabled:false}` 关闭。公式逐字移植
`kernel/src/cache-report.ts computeFoldEconomics`（#359，input token 为计价单位）：

```
S       = sum(nudge.CompressibleRanges[].Tokens)
sigma   = min(S, S*MaxCompressionRatio, len(ranges)*MaxSummaryTokens)   // 取最紧的界
prefix  = 首个可压缩 range 之前的 system + 客户端原始 tools + messages
T       = clamp(prevCacheRead - prefix, 0, prevCacheRead)               // 被失效的 cached 前缀
oneTime = (w-r)*T + q*sigma - r*S
saving  = (S-sigma)*r
breakeven = max(0, oneTime) / saving                                    // saving<=0 时未定义
skip    = S<=0 || S<=sigma
       || (S-sigma) < MinSavingTokens
       || (S-sigma) < S*MinSavingRatio
       || saving <= 0
       || oneTime >= saving*ExpectedTurns*MaxCacheLossRatio   // "cache_cost_exceeds_saving"
```

关键修正：失效前缀的代价是 `(w-r)*T`（已缓存 token 被按 input 价重付），不是
`T*CacheReadPriceRatio`；摘要输出成本 `q*sigma` 也计入。previous cache_read 从
`State.Nudge.LastCacheReadTokens` 读取（兼容 `State.Usage.CacheReadTokens`），按上一轮
InputTokens 截断；没有 usage 级测量时门不介入。跳过时若已有 active fold 则复用 fold
（`Result=fold_reuse`），否则 `Prepare` 返回 `(nil, ErrNotEligible)` 且不写 state。
决策经 Observer 暴露：`Result=cache_aware_allow|skip`、`CacheAwareReason`、
`CacheLossTokens（(w-r)*T）`、`SummaryCostTokens（q*sigma）`、`OneTimeCostUnits`、
`PerTurnSavingUnits`、`ExpectedSavingUnits`、`BreakevenTurns`、`CacheLossRatio`。

### nudge 触发梯度（billion-context decideNudge 默认值）

`core.DecideNudge` 现在按 billion-context 的梯度判定，默认值一致：

| 配置 | 默认 | 含义 |
| --- | --- | --- |
| `max_context_limit_pct` | `0.75` | 压力带（同时是 preflight 的 `target_pct`）：`usage >= 0.75` 绕过增长阈值与节奏 |
| `emergency_threshold_pct` | `0.95` | 硬墙：压力带内的 EMERGENCY 标签；preflight 同时放松最近保护区 |
| `min_context_limit_pct` | `0.45` | 首次触发带：新会话（baseline=0、未展示 nudge）需达到该 usage 才可折一次 |
| `min_pressure_benefit_tokens` | `0` | 压力带最小有效收益；0 = `max(5000, round(window*0.01))` |
| `growth_floor_tokens` / `growth_cap_tokens` / `growth_ratio` | `50000` / `50000` / `0.05` | 增长步长 `step = min(cap, max(floor, round(window*ratio)))`，<=1M 窗口恒为 50000 |
| `min_growth_floor_tokens` / `growth_effective_floor` | `20000` / `0.45` | 有效增长下限 `max(20000, 0.45*step)` = 22500 |
| `min_compress_range_chars` | `5000` | 最小可折叠区间，单位**字符**（不是 token） |
| `min_input_tokens` | `0` | 不设固定输入下限；资格由上面的梯度决定 |

判定顺序：

1. 无窗口 / 无区间 / 有效可压缩量为 0 → skip（`no_compressible_*` / `below_min_compress_range`）。
2. self-heal idle 锁存（decision fallback 可穿透）与显式 `cooldown_turns` 仍然优先。
3. 有效可压缩量 = 所有 `Chars >= min_compress_range_chars` 区间（`Chars` 未知的历史状态不过滤）。
4. 压力带：`usage >= max_context_limit_pct` 时只看有效可压缩量是否 `>= min_pressure_benefit_tokens`；
   满足即 arm（绕过增长下限与节奏），不足则 skip（`below_min_pressure_benefit`）。
5. 增长带：`growth >= 有效增长下限` **且** 有效可压缩量 `>= step` 才 arm；否则
   `no_growth_since_baseline` / `below_growth_step`。
6. 首次触发：`lastNudgeShownTokens==0 && baseline==0 && usage >= min_context_limit_pct &&
   有效可压缩量 >= step` 可直接 arm 一次；成功 fold 会清零基线，因此可再次触发
   （每次触发最多一次压缩）。显示过但被忽略的 nudge 不会被重复触发。
7. 一个 turn 只会压缩一次：preflight 在 gateway 中先于 decision 执行；preflight 成功应用后
   `ApplyPreflight` 会清空 `DecisionPrompt`，并把 `Trigger.Armed=false`、
   `Trigger.Reason=preflight_applied`、`Nudge.ShouldInject=false`，本轮不再注入 nudge。
   preflight fail-open 时不改这些字段，nudge/decision 路径照旧。

核心/SDK 变更：`core.Config` 新增上述字段；`RangeStat.Chars` 记录区间原始字符数；
`TriggerDecision` 新增 `GrowthStepTokens/EffectivePendingTokens/MinPressureBenefitTokens/
Pressure/Emergency`；`core.EffectiveGrowthFloorTokens` 现在基于自适应 step 计算。

### preflight（主动前置压缩，billion-context preflightCompress 移植）

reactive 压缩（nudge → 模型调用 compress）太小、太稀疏：实测 100k/50 轮 A/B 几乎没减少
token，反而因为缓存击穿多花约 30%。preflight 是主动通道：payload 超过窗口软目标时，
relay 自己在转发前按收益挑选多个可行区间，一轮一次摘要请求，循环到回到目标以内。

接口（engine 暴露，gateway 驱动；engine 不持有上游客户端）：

```go
type PreflightConfig struct {
    Enabled       bool          // 默认 false：不配置就完全保持现网行为
    TargetPct     float64       // 软触发/目标，默认 0.75
    WallPct       float64       // 硬墙，默认 0.95（>= TargetPct）
    BatchRanges   int           // 每轮一次摘要请求覆盖的区间数，默认 8
    MinGainTokens int64         // 每轮最小实际节省，低于它停止循环，默认 4096
    MaxRounds     int           // 每请求最大轮数，默认 4
    Timeout       time.Duration // 单次摘要调用超时，默认 60s
    SummaryProvider SummaryProviderConfig // 可选外部摘要 provider，默认 disabled
}

type SummaryProviderConfig struct {
    Enabled        bool          // 默认 false：摘要继续走主上游
    Protocol       string        // "openai"（默认）| "anthropic"
    BaseURL        string        // 默认 https://api.deepseek.com；anthropic 用 .../anthropic
    Model          string        // 默认 deepseek-flash
    APIKeyEnv      string        // 默认 DEEPSEEK_API_KEY；只存变量名，不存密钥
    Timeout        time.Duration // 默认 60s
    FallbackToMain bool          // 默认 false：失败即 fail-open 原样转发
    Price          SummaryProviderPrice
}

type SummaryProviderPrice struct { // major currency unit / 1M tokens，仅记账
    Currency                            string
    InputPerMillion, OutputPerMillion   float64
    CacheReadPerMillion                 float64
}

type PreflightPlan struct {
    Ranges               []PreflightRange // StartRef/EndRef/Tokens/CacheSafe/InvalidatedTokens/ExpectedSavedTokens
    PayloadTokens, TargetTokens, WallTokens int64
    Round, MaxRounds     int
    Hard, Relaxed        bool
    RequestBody          []byte           // 同会话 + 显式区间清单的非流式摘要请求
    SummaryMaxTokens     int64
    ExpectedSavingTokens int64
    CacheSafe, CacheBreaking int
    InvalidatedTokens    int64
}

func (e *Engine) PreflightConfig() PreflightConfig
func (e *Engine) PreflightPlan(p *Prepared) *PreflightPlan        // 未超目标/无可折叠区间 → nil
func (e *Engine) PreflightRequestBody(p *Prepared, plan *PreflightPlan) ([]byte, error)
func (e *Engine) ApplyPreflight(ctx, p *Prepared, plan *PreflightPlan, summaries []core.Range) (*PreflightOutcome, error)
func ParsePreflightSummaries(raw string, requested []PreflightRange) []core.Range
```

算法（逐条对应参考实现）：

1. **触发**：`payload = ContextTokens + wireOverhead`（system + tools 定义），
   `target = window*TargetPct`，`wall = window*WallPct`；只在 `payload > target` 时出计划。
   每轮结束重新评估，`payload <= target` 或本轮实际节省 `< MinGainTokens` 或轮数用尽即停。
2. **选区间**：只取 `core.ViableRanges`（≥200 token）、ref 可解析（`ResolveBoundaries`）、
   未被 `State.DeadRefs` 墓碑化的区间，并额外要求区间原始字符数
   `>= min_compress_range_chars`（默认 5000，`PreflightRange.Chars` 记录该值）；
   `Chars` 缺失的旧状态会按解析后的 span 重新计算。`core.buildCompressibleRanges` 已排除
   hard-protected / 最近保护区 / 已覆盖区间，因此 protected/recent 天然不入选。
   排序为 cache-safe 优先、区间 token 降序（largest-first）、再按 start 升序；
   一轮最多 `BatchRanges` 个。
3. **硬墙松绑**：`payload >= wall` 且保护区外无可折叠区间时，用
   `PreserveRecentMessages/Tokens=0` 重跑一次 `ProcessTurn` 取 relaxed 区间（参考 #330）；
   hard-protected tool pair 与已覆盖区间仍排除。
4. **一轮一次摘要请求**：`RequestBody` 是同一会话（每条消息带 `[ref=mNNNNN]`）+
   显式区间清单作为末尾 ephemeral user turn，`stream=false`、无 tools、关闭 thinking，
   `max_tokens = clamp(选中区间数 × MaxSummaryTokens, 1024, 32768)`。
   `payload >= wall` 时整段会话本身可能超窗，自动退化为"只发选中区间内容"，仍是一次调用。
5. **提交**：模型按契约只返回
   `{"summaries":[{"start_ref","end_ref","summary","topic"}]}`；解析容错（代码围栏、裸数组、
   前后散文），但身份严格：只接受与计划完全一致的 start/end，空摘要/未知区间/重复项丢弃。
   `ApplyPreflight` 用 **一次** `core.ApplyCompression` 原子提交整批；整批被拒时退化为
   逐区间 best-effort（参考的 per-range commit），全部失败才返回 `ErrEmptyPreflight`。
   fail-open：任何错误/空结果/请求失败都保留当前 body（通常原样）继续转发。
6. **重渲染**：`refreshWorking` 从 folded state 重建视图，然后用 Prepare 同一套选项重渲染
   ——稳定 system anchor、`foldCacheMarks` 扩展后的 cache_control 计划、doctrine/tools 面、
   不带 nudge/directive；摘要调用与 fold 交换永远不出现在客户端响应里。成功后清空
   `DecisionPrompt`（本轮已 fold，不再问模型），并写 `CompressionRecord`、fold seam、
   `PreflightRounds/PreflightRanges/PreflightSavedTokens` 审计字段。

缓存保护（本移植的额外要求）：

- `markEnd` = 视图中最后一个仍存在的 cache breakpoint 之后的位置。区间 start ≥ markEnd
  时 fold 不改写已缓存前缀（cache-safe），否则 `T = cachedRead - tokensBefore(start)`
  为该轮失效的 cached 前缀。
- 软带（`target <= payload < wall`）只接受 `savedTokens >= (w-r)*T` 的 cache-breaking 轮次
  （w/r 取 `CacheAware` 价格档）；不划算就整轮跳过，`Result=preflight_skip`,
  `Error=cache_cost_exceeds_saving`。cache-safe 轮次不做该限制。
- 硬带（`payload >= wall`）缓存让位于可用性：cache-breaking 区间照折，只记录
  `PreflightInvalidated`。system anchor 与 cache_control 位置在任何情况下保持字节稳定。

外部摘要 provider（可选，`summary_provider`）：

- **路由**：`Enabled=true` 时每轮摘要调用改发到 `base_url` + 协议原生路径
  （openai → `/chat/completions`，anthropic → `/v1/messages`），使用独立
  `model`（默认 `deepseek-flash`）与独立 auth（openai：`Authorization: Bearer`；
  anthropic：`x-api-key` + `anthropic-version`）。`base_url` 省略时按协议取默认值
  （openai → `https://api.deepseek.com`，anthropic → `https://api.deepseek.com/anthropic`）。
  主请求仍然
  走正常路由上游，两边互不影响。没有外部 provider 时行为与旧实现逐字节一致。
- **请求体**：engine 为外部 provider 重新渲染摘要 body（`PreflightRequestBody` 走 synthetic
  base request），协议可与客户端不同（例如客户端 Chat、provider Anthropic）。客户端
  model、metadata、cache key、tools、vendor 扩展不会发给外部 provider；摘要仍是
  **一次非流式调用**，并显式关闭 DeepSeek 的 thinking（两种线格式），避免 CoT 吃掉输出预算。
  `fallback_to_main=true` 时 engine 会同时预渲染主协议/客户端 model 的 fallback body，
  回退不会把外部 model 或外部线格式发给主上游。
- **密钥**：配置只写 `api_key_env`（环境变量名），gateway 在调用时解析。密钥不进入配置
  摘要、attempt 行、日志、错误文本或客户端响应；`summary` 包返回的失败错误都是
  content-free code。
- **fallback**：外部调用失败（传输/HTTP/无可用摘要）时，`fallback_to_main=false`（默认）
  即 fail-open，保留当前 body 原样转发；`true` 则用主上游/模型/auth 对同一轮再试一次。
  apply 阶段失败始终只停止本轮，不回退重发。
- **成本**：从外部响应 usage 解析 input/output/cache token，按 `price.*`（major currency
  unit / 1M tokens）换算成 relay minor unit（`billing.minor_unit_scale`）后记录。每次外部
  调用是独立 attempt（`UpstreamID=external-summary`），成本并入本次 preflight 的已知成本
  与最终 `UpstreamCostMinor`；未知 usage/价格则 cost=nil，`margin_incomplete`。这是纯记账，
  不产生用户扣费，也不影响 ledger/outbox。

Observer（全部 content-free）：`Result=preflight_plan|preflight_applied|preflight_skip`，
`PreflightRound/Ranges/PayloadTokens/TargetTokens/SavedTokens/CacheSafe/CacheBreaking/
Invalidated/SummaryTokens/EstimatedSaving/Result`。gateway 另记 `context preflight` 日志：
`PreflightCalls`、`PreflightProvider`（main|external|external+main）、
`PreflightCostMinor`（外部已知成本，nil=unknown）、成本状态与轮数。

## relay 集成点（Agent-engine 独占）

- `internal/gateway`: 在鉴权后、上游前调用 engine.Prepare；如果返回原 body 则走原路径。工具循环需要在 gateway/attempts 增加"多轮同请求"路径。
- `internal/gateway/preflight.go`: 路由确定后、主请求前执行 preflight 循环——`PreflightPlan` → 非流式摘要请求（默认同一上游/模型/auth headers；配置 `summary_provider.enabled` 时改发外部 base/model/key，`fallback_to_main=true` 时外部失败再回退主上游）→ `ParsePreflightSummaries` → `ApplyPreflight`；每轮失败即 fail-open 停止。摘要调用作为独立 attempt 落库，成本并入本次结算的 `UpstreamCostMinor`（未知则置 nil，margin 记为 incomplete），不产生任何工具计费。
- `internal/billing`: `SettlePlan` 增加 `BillableUsage *pricing.Usage` 与 `UpstreamUsage *pricing.Usage`（兼容旧字段），console settle 请求带双口径扩展字段（可先只记录日志）。
- `internal/config`: 新增 `context_compression` 段（enabled、min_input_tokens、models、billing_mode、shadow、
  canary_pct、redis_dsn_secret_ref、postgres_dsn_secret_ref，以及 nudge 触发梯度
  max_context_limit_pct/emergency_threshold_pct/min_context_limit_pct/
  min_pressure_benefit_tokens/growth_floor_tokens/growth_cap_tokens/growth_ratio/
  min_growth_floor_tokens/growth_effective_floor/min_compress_range_chars）。
- `cmd/relay-aggregator`: 初始化 store/tokenizer/engine；无配置时完全关闭。

## 验收（Lead 负责）

1. `go build ./...`、`go vet ./...`、`go test ./...`、`go test -race ./...` 全绿。
2. 三协议 e2e：mock 上游 + 真实 FYT；不压缩时字节透传不变。
3. 压缩闭环：长对话触发 nudge → 模型调用 compress → relay apply → 请求变短 → 上游 usage 变少 → 响应 usage 按 billable；decompress/search/status 可用。
4. 缓存：压缩前后前缀哈希不变（模拟）；FYT cache_read 不下降。
5. Fail-open：state 错误/模型拒绝/解析失败/超时 → 原请求放行。
6. 计费：billable vs upstream 双口径记录可查；console 结算金额 = billable 口径。
7. 灰度/开关：配置关闭时行为与现网完全一致。
