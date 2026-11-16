# relay-aggregator

Kamer 的 AI API 中转聚合层。范围是纯转发和智能路由。用户、API Key、充值和积分主账留在现有平台。

**实现状态：Phase 1 与 Phase 2 的模拟实现。** 转发管线、多上游路由、熔断、预留/结算/释放、outbox、日志/指标/安全约束已经落地，并由模拟平台与模拟上游的验收测试覆盖。**没有连接真实 Kamer 平台，也没有连接真实上游，不声称生产可用。** 真实接口、幂等语义和商业前提仍是 [待确认](docs/open-questions.md) 事项。

实现计划和设计取舍见 [实现计划](docs/implementation-plan.md) 与 [实现说明](docs/implementation.md)。设计文档（PRD、架构、契约、计费状态机、路由、安全、可观测、阶段）保持原样，状态以各文件标签为准。

## 已实现

- `POST /v1/chat/completions`（OpenAI 兼容），`stream=true` 明确拒绝。
- 平台适配：API Key introspect、余额预检、reserve / settle / release、按幂等键查询；结果未知时先查询再决定，不盲目转发。
- 本地状态机与 outbox：请求、attempt、结算、对账事实；outbox 与状态同事务提交，崩溃后按同一幂等键重放。
- 多上游目录与配置价格快照；cheapest / priority / latency-aware 三种策略；价格过期或无价时不路由。
- 被动熔断（closed/open/half-open）与可选主动探活（默认关闭）。
- 分阶段重试：只有连接前失败可以换上游；发送后、首字节后不换。
- 安全：上游 SSRF/DNS rebinding 防护、TLS 1.2+、不跟随重定向、头部白名单、请求体上限；日志字段白名单，正文与密钥不落日志；指标标签不含用户/请求标识。
- 进程内指标（Prometheus 文本格式）与结构化 JSON 日志。
- Postgres 存储实现与 migrations（`TEST_POSTGRES_DSN` 集成测试；未设置时默认跳过）。
- `--simulate` 演示模式：进程内模拟平台 + 模拟上游 + 内存存储，端到端可 curl。

## 快速开始（模拟模式）

```bash
go build ./...
go run ./cmd/relay-aggregator --simulate --config configs/aggregator.example.yaml
```

模拟模式启动后：

```bash
curl -sS http://127.0.0.1:8080/v1/chat/completions \
  -H 'Authorization: Bearer sk-simulated-key' \
  -H 'Content-Type: application/json' \
  -d '{"model":"placeholder-chat","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}'
```

模拟平台接受 `sk-simulated-key`（subject `subject-demo`，余额 1,000,000,000 CREDIT）。`--simulate` 只能用于本机演示和验收，不能指向真实平台或真实上游。

## 本地检查

```bash
go build ./...
go vet ./...
gofmt -l .
go test ./...
go test -race ./...
go test -bench=BenchmarkRouteDecision -benchmem -run='^$' ./internal/router
```

也可以使用 `make build`、`make test`、`make race`、`make bench`、`make run-sim`。

Postgres 集成测试默认跳过，只有设置 `TEST_POSTGRES_DSN` 才会执行：

```bash
TEST_POSTGRES_DSN='postgres://user:pass@127.0.0.1:5432/relay_test?sslmode=disable' \
  go test ./internal/storage/postgres/...
```

## 配置

配置形状固定为 [configs/aggregator.example.yaml](configs/aggregator.example.yaml)，解析是严格的：未知键、绕过 TLS 校验的键、真实密钥、非 https 上游都会在启动时被拒绝。主机以 `.example.invalid` 结尾，密钥只出现 `secret://placeholder/...`。`secret://env/NAME` 可由本地开发环境变量解析；生产应使用 KMS 或现有平台密钥托管（待核实）。

## 自动发现上游模型（可选工具）

已知站点的模型清单可以用 `relay-discover` 自动探测，并按运营方价格表生成可粘贴的 upstream 配置：

```bash
export RELAY_A_KEY='...'
export RELAY_B_KEY='...'

# 只探测模型清单、/api/pricing 元数据和延迟
go run ./cmd/relay-discover --seeds configs/seeds.example.yaml -v

# 生成配置片段（价格来自运营方价格表，不信任站点返回的 ratio）
go run ./cmd/relay-discover \
  --seeds configs/seeds.example.yaml \
  --prices configs/prices.example.yaml \
  --out /tmp/generated-upstreams.yaml
```

它做三件事：`GET {base_url}/v1/models` 发现模型；可选探测 `/api/pricing` 并报告 NewAPI/OneAPI 风格的原始 ratio（只作参考，不直接换算成钱）；可选 `--test-chat` 发一条很小的 chat completion 验证站点真实可用。生成的片段只包含「有价格」的模型，未定价模型会列在警告里，不会以 0 价格进入路由。

边界：它不能凭空发现全网新站点（需要种子列表）；不自动启用上游、不自动充值/预付；价格与合规仍需人工确认；生成的配置需要合并进 `configs/aggregator.yaml` 后重启，暂无运行期热加载。示例种子与价格表见 [configs/seeds.example.yaml](configs/seeds.example.yaml) 和 [configs/prices.example.yaml](configs/prices.example.yaml)。

## 接入真实上游（FYT 示例）

仓库里有 FYT 的联调示例 [configs/fyt.example.yaml](configs/fyt.example.yaml)：把 FYT 当作 OpenAI 兼容上游，价格来自 FYT《API 计费说明（用户版）》2026-11-13（USD→minor），配合 `--mock-platform` 用进程内模拟计费平台跑**真实上游转发**。

1. **注册与令牌（需要你本人完成）**：<https://fytapi.com/> 注册需要邮箱验证码和 Cloudflare Turnstile，自动化无法代做。登录后到控制台「令牌」页新建令牌，复制 `sk-...`；按需充值少量额度。
2. **放密钥（不要提交）**：

   ```bash
   cd /Users/hjx/relay-aggregator
   umask 077 && mkdir -p .secrets
   printf 'export FYT_API_KEY=%s\n' 'sk-...' > .secrets/fyt.env
   ```

   `.secrets/` 已在 `.gitignore` 中。
3. **先探测**（`--test-chat` 会发一条很小的请求，产生少量费用）：

   ```bash
   source .secrets/fyt.env
   go run ./cmd/relay-discover --seeds configs/seeds.fyt.example.yaml -v --test-chat
   ```
4. **本地联调：真实 FYT 上游 + 模拟计费平台**：

   ```bash
   source .secrets/fyt.env
   go run ./cmd/relay-aggregator --mock-platform --storage memory --config configs/fyt.example.yaml
   ```

   另一个终端：

   ```bash
   curl -sS http://127.0.0.1:8080/v1/chat/completions \
     -H 'Authorization: Bearer sk-mock-downstream-key' \
     -H 'Content-Type: application/json' \
     -d '{"model":"qwen3.8-flash","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}'
   ```
5. **核对 FYT 实际扣费**（同一个 key，前后对比 `total_usage`，单位是分）：

   ```bash
   curl -sS -H "Authorization: Bearer $FYT_API_KEY" https://api.fytapi.com/v1/dashboard/billing/usage
   ```

边界：FYT 只是上游，不是 Kamer 用户平台；`--mock-platform` 的下游余额/扣费是模拟的，不产生真实用户账单。FYT 的长文本档位、deepseek 高峰价、图片/视频模型尚未建模；示例只列 4 个单档文本模型，实际模型以 discovery 探测结果为准。

## 验收

[phases.md](docs/phases.md) 的 Phase 1 / Phase 2 验收矩阵映射到实际测试，见 [实现说明](docs/implementation.md)。当前结论是**模拟通过**，不是生产可用；真实平台接通前仍需满足 [上线门禁](docs/integration-contract.md)。

## 设计文档

1. [用户需求转录](docs/requirements/original-v0.1.md)
2. [PRD](docs/PRD.md)
3. [架构](docs/architecture.md)、[模块](docs/modules.md)、[平台契约](docs/integration-contract.md)、[计费状态机](docs/billing-state-machine.md)、[路由](docs/routing.md)
4. [技术选型](docs/tech-choices.md)、[安全](docs/security.md)、[可观测](docs/observability.md)、[阶段验收](docs/phases.md)
5. [实现计划](docs/implementation-plan.md)、[实现说明](docs/implementation.md)
6. [待确认](docs/open-questions.md)

## 明确不包含

真实平台/上游调用、真实扣费、真实支付、流式响应、embeddings、价格自动同步、管理后台、生产可用性声明。
