# ACP (billion-context) Go 中转层复刻与灰度记录

> 状态：Go 复刻完成，生产已接入 ACP shadow；尚未 active。
> 日期：2026-11-21

## 1. 目标

用 Go 在 relay 层完整复刻 billion-context 的中转能力，而不是旁路、客户端插件或近似实现。

覆盖：

```text
acp-kernel
├── types / state / refs / prune / tokenize
├── config / ccr / boundaries / filter / protected
├── sync / block-ops / decompress / search
├── compress / recommend / viable / nudge
├── compress-tools / parse-compress-input
├── crush / absorb / report / cache-report
├── rebuild / handoff / packs / rules
├── preflight / external-summary
└── wire (Anthropic / OpenAI / Responses / Google / mirror / identity)
```

## 2. 代码位置

```text
internal/acp/          kernel + wire + preflight port
internal/acpstore/     multi-tenant session store
internal/gateway/acp.go relay integration
migrations/0008_acp_sessions.sql
```

Console 侧：

```text
migrations/0012_product_token_user.sql
introspect response: subject_ref + user_id
```

## 3. 验证

```bash
cd /Users/hjx/relay-aggregator
go test ./...
go vet ./...
go build ./...

cd /Users/hjx/Documents/deepseek/roost-console/apps/api
go test ./...
```

Postgres session 集成测试：

```bash
ROOST_TEST_DATABASE_URL=... go test ./internal/acpstore -run Integration -v
```

2026-11-21 已在 47.79 临时 Postgres 上通过。

## 4. Session 设计

```text
SessionKey = org_id + user_id + session_id
```

- `org_id` 来自认证后的 `SubjectRef`
- `user_id` 来自 relay introspect 的可选 `user_id`
- `session_id` 来自显式请求头 `X-Roost-Session`
- 空 session：直接透传，不按内容指纹反推
- 老 key 没有 user_id：显式走 legacy bucket（`user_id = ""`）

存储：

```text
acp_sessions(org_id, user_id, session_id, state jsonb, updated_at, expires_at)
```

TTL 默认 1h，按 `(org,user,session)` 隔离。

## 5. 生产状态

```text
relay binary:       含 ACP
acp.enabled:        true
acp.shadow:         true
acp.store:          postgres
session_header:     X-Roost-Session
ttl:                1h
```

Shadow 行为：

- 计算 ACP transform
- 不改写上游 body
- 不改预留金额
- 不持久化 state
- 日志 `acp_shadow`

生产 smoke：

```text
POST /v1/chat/completions
X-Roost-Session: acp-shadow-smoke-1
→ 200
acp_applied=true
tokens before 178 / after 189
diff 28 bytes
acp_sessions count = 0
```

## 6. Active 预演

在 47.79 用独立端口 8789 启动第二个 relay，未影响 8788：

```text
acp.shadow: false
```

结果：

```text
第一轮：200，acp_active=true，state saved
第二轮：200，加载同一 session state，state saved
```

测试 session 状态已清理。

## 7. 已知风险

1. 进程内 per-key lease 只保证单副本串行；多副本需要跨进程锁/CAS。
2. `acp_sessions.state` 未加密，且没有单行大小上限。
3. Shadow 不持久化 state，所以 shadow 的多轮对比是“每轮全新状态”，不是完整多轮。
4. Active 会渲染 ACP refs/tags，即使没有 fold 也可能改变 body，并轻微增加 input tokens。
5. 老 API key 没有 user_id，只能落到 legacy org bucket；要严格用户隔离需新 key。
6. `external-summary` 部分设置文件链、credential audit、registry snapshot 尚未移植。
7. 需要实测 p50/p95 压缩开销，再决定 active。

## 8. 启用 active 的顺序

```text
1. 观察 acp_shadow 日志至少一个真实流量周期
2. 确认 diff/token 变化合理
3. 做性能基线（有/无 session，p50/p95）
4. 确认多副本锁方案
5. 小流量/单 key 灰度 active
6. 观察错误、计费、上下文正确性
7. 全量 active
```

## 9. 回滚

配置：

```bash
cp /opt/roost-relay/configs/roost.yaml.bak-acp-shadow-<timestamp> \
   /opt/roost-relay/configs/roost.yaml
systemctl restart roost-relay
```

二进制：

```bash
cp /opt/roost-relay/relay-aggregator.bak-acp-<timestamp> \
   /opt/roost-relay/relay-aggregator
systemctl restart roost-relay
```

关闭 ACP 但保留二进制：

```yaml
acp:
  enabled: false
```

## 10. 文档

- ACP API / parity：`internal/acp/doc.go`
- session store：`internal/acpstore/doc.go`
- config：`internal/config/README.md`
- rollout：本文件
