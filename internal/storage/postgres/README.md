# internal/storage/postgres

`usage.Store` / `usage.Tx` 的 PostgreSQL 实现，使用 `github.com/jackc/pgx/v5`（连接池为
`pgxpool`）。它把 [internal/usage](../../usage) 定义的本地事实（request、attempt、
settlement、outbox、对账项）持久化，并保证这些记录与请求状态在**同一个数据库事务**里提交。

本包只在实现分支的 MVP 范围内使用，不代表生产可用：真实平台、真实上游、真实结算都没有接入。

## 职责边界

- 只负责 `usage.Store` 契约的持久化实现。
- **不读取配置、不解析 secret**：DSN 由调用方（`cmd`）解析 secret 引用后传入。本包不打印 DSN。
- 不建用户、充值、余额表。平台是余额真相源，这里的金额只是结算状态。
- 不在请求路径上做选路、重试、平台调用；那些在 `internal/router` 与 `internal/billing`。

## 构造与迁移

```go
import (
    "context"

    "github.com/JingxuanC/relay-aggregator/internal/storage/postgres"
)

ctx := context.Background()

store, err := postgres.New(ctx, dsn) // dsn 由 cmd 解析 secret 后传入
if err != nil {
    // 无法解析 DSN / 无法连接
}
defer store.Close()

if err := store.Migrate(ctx); err != nil {
    // 迁移失败，服务不应继续启动
}
```

签名：

```go
func New(ctx context.Context, dsn string, opts ...Option) (*Store, error)
func (s *Store) Migrate(ctx context.Context) error
func (s *Store) Ping(ctx context.Context) error
func (s *Store) Close()
```

可选项：

- `WithClock(func() time.Time)`：覆盖 store 托管时间戳（`created_at`/`updated_at` 默认值、
  outbox 重试默认时间）使用的时钟，等价于 `usage.WithMemoryClock`，主要用于测试。
- `WithPoolConfig(func(*pgxpool.Config))`：建池前调整池参数，测试可用于注入运行时参数。

`New` 会 `Ping` 一次；连接不通返回错误，调用方决定是否降级/退出。

### migrations 在哪里

- 迁移 SQL 的**唯一**一份在仓库根目录 [migrations/0001_init.sql](../../../migrations/0001_init.sql)。
- 根目录 [migrations](../../../migrations) 同时是一个 Go 包（`package migrations`），用
  `//go:embed *.sql` 把 SQL 编进二进制。`internal/storage/postgres` 通过导入该包读取迁移，
  因此运行时不需要数据库目录里的 `.sql` 文件，也不会出现两份 SQL 漂移。
- 之所以不把 SQL 直接放进本包，是因为 Go 的 `//go:embed` 不能引用包目录之外的路径；
  又因为 `docs/` 与 `implementation-plan.md` 约定 schema 在仓库根 `migrations/`，所以用根目录的
  embed 包作为桥梁。

`Migrate` 的行为：

1. 在**一个事务**里先取 `pg_advisory_xact_lock`，避免两个实例同时迁移。
2. 建 `schema_migrations(version, applied_at)`（只在没有时建）。
3. 按文件名字典序读取 embed 的 `*.sql`，跳过已记录的 version，执行 SQL 并记录 version。
4. 任一步失败整体回滚。可以重复调用。

因此新增迁移应当是：在根 `migrations/` 追加一个编号更大的 `.sql` 文件，**不要**修改已发布
的迁移文件；迁移语句使用 `CREATE TABLE IF NOT EXISTS` / `ALTER TABLE ... ADD COLUMN IF NOT
EXISTS` 之类的幂等写法。

### 表

| 表 | 职责 |
| --- | --- |
| `requests` | 一次下游请求的本地状态；`request_id` 主键，非空 `(subject_ref, client_idempotency_key)` 唯一 |
| `attempts` | 一次上游尝试的事实；`request_id` 外键，`attempt_id` 唯一，未知成本 `upstream_cost_minor` 为 NULL |
| `settlements` | 下游结算记录；每个 request 最多一笔，`settlement_id`、`idempotency_key` 唯一 |
| `outbox` | 待发送平台操作；`idempotency_key` 主键，`(state, next_attempt_at)` 索引 |
| `reconciliations` | 需要人工/异步修复的对账项；`request_id`/`attempt_id` 可为 NULL（健康探活没有本地请求） |

金额一律 `bigint` minor 单位；**NULL 表示未知，`0` 表示已知的零**。请求状态转移不是数据库约束，
而是由 Go 侧 `usage.CanTransition` 校验（状态机只在 `internal/usage` 一处定义）。

## 与 `usage.MemoryStore` 的契约关系

`internal/usage/memory.go` 是行为参考实现，两个后端必须满足同一契约：

| 行为 | 两个实现 |
| --- | --- |
| `CreateRequest`：request id / 非空 client key 唯一，重复返回 `usage.ErrAlreadyExists` | 一致 |
| `UpdateRequest`：`SELECT ... FOR UPDATE`（PG）/ 全局锁（memory）→ 校验 `CanTransition`，非法转移返回 `usage.ErrInvalidTransition`，改 `request_id` 返回 `usage.ErrConflict` | 一致 |
| `Commit`：fn 返回错误时全部回滚；成功时所有写入可见 | 一致（PG 是真事务，memory 是暂存后一次性应用） |
| `PutSettlement`：每个 request 最多一笔；`settlement_id`、`idempotency_key` 唯一；冲突 `usage.ErrAlreadyExists` | 一致（PG 靠唯一约束） |
| `PutOutbox`：`idempotency_key` 唯一；空 state 默认 `pending`；`created_at` 空则取时钟 | 一致 |
| `AckOutbox` / `FailOutbox`：只作用于已存在的行，否则 `usage.ErrNotFound`；Fail 递增 attempts、记录 last_error、重排 next_attempt_at，terminal 转 `terminal_failed` | 一致 |
| `PendingOutbox`：只取 `state=pending` 且 `next_attempt_at <= now`，按 `created_at`、`idempotency_key` 升序，`limit` 截断 | 一致（PG 版本不加锁，worker 调用平台后按 key ack） |
| `Counts`：pending outbox 数 + 全部对账项数 | 一致 |
| 未知金额：nil ↔ NULL，`0` ↔ 已知零 | 一致 |

已知差异（有意为之，调用方不应依赖这些细节）：

- **时间**：PG 存 `timestamptz`（UTC、微秒精度），读出为 UTC；memory 原样保留调用方的时间与位置。
  比较时间请用 `time.Time.Equal`。写入前统一截断到微秒，因此写入再读出与写入值 `Equal`。
- **attempt_id 唯一**：memory 的 `AppendAttempt` 不检查 attempt id 重复；PG 的 `attempt_id` 是主键，
  重复会返回 `usage.ErrAlreadyExists`。attempt id 由 `internal/id` 生成，重复属于调用方 bug。
- **`PutOutbox` 零值 `next_attempt_at`**：PG 落库时替换为 store 时钟（列是 NOT NULL），语义上等价于
  「立即可重试」；memory 保留零值。
- **updated_at 单调**：`PutRequest` 在调用方未设置或设置的 `updated_at` 早于库中值时用 store 时钟覆盖；
  与 memory 的 `Commit` 应用阶段行为一致。
- **`GetRequest` 在事务内加行锁**：memory 用全局锁天然串行；PG 的 `usage.Tx.GetRequest` 是
  `SELECT ... FOR UPDATE`，避免并发 `Commit` 丢状态变更。
- **锁粒度**：memory 是整库互斥，PG 是行级/事务级；并发表现不同但两者都保证非法转移会被拒绝。

## 集成测试

本机开发环境没有 PostgreSQL 时，集成测试全部 `t.Skip("TEST_POSTGRES_DSN not set")`，`go test`
仍然通过；静态检查测试（迁移 SQL 结构与 embed 内容）始终运行。

有 PostgreSQL 时：

```bash
# 必须指向一个专用测试库：测试会 TRUNCATE 全部业务表
export TEST_POSTGRES_DSN='postgres://user:pass@127.0.0.1:5432/relay_aggregator_test?sslmode=disable'
go test -v ./internal/storage/...
```

注意：

- 测试在开始时执行 `TRUNCATE TABLE requests, attempts, settlements, outbox, reconciliations
  RESTART IDENTITY`，**不要**指向任何有价值数据的库。
- 测试串行执行（不使用 `t.Parallel`），共享同一 DSN。
- DSN 需要具备建表、建索引、`TRUNCATE`、`pg_advisory_xact_lock` 权限。
- schema 需要 PostgreSQL 10+（`GENERATED ALWAYS AS IDENTITY`）；建议 14+，但未在真实实例上验证
  （见下）。

覆盖的用例：

- 迁移：`Migrate` 幂等（`schema_migrations` 只有一行）。
- request CRUD：全字段往返、`request_id`/client key 唯一、`FindRequestByClientKey`（含空 key 不匹配）。
- `UpdateRequest`：合法转移、非法转移拒绝、mutate 错误透传、request id 变更拒绝、missing → `ErrNotFound`。
- NULL 金额往返：未知保持 nil，已知 `0` 保持非 nil `0`。
- attempts：插入顺序、未知成本 nil、`finished_at` 零值 ↔ NULL、外键缺失 → `ErrNotFound`、重复 attempt id。
- `Commit` 原子性：fn 返回错误时 request 状态/attempt/settlement/outbox/对账全部回滚；成功时全部可见。
- 唯一约束：settlement（每 request 一笔、settlement_id、idempotency_key）、outbox key；约束错误导致整个
  `Commit` 回滚。
- `PendingOutbox`：limit、排序、acked/未到期过滤、limit=0。
- `AckOutbox` / `FailOutbox`：非终态重排、终态停止、missing 行。
- 并发：两个 `Commit` 同时改同一 request 状态只有一个成功；两个并发 settlement 只有一个成功；
  同一 outbox key 并发插入只有一个成功。

## 未验证声明（重要）

当前开发机没有 psql/docker，PostgreSQL 集成测试**没有在真实实例上运行过**。已经验证的是：

- 代码可编译，`gofmt`、`go vet ./internal/storage/...` 通过；
- `go test ./internal/storage/...` 通过（Postgres 用例正确 skip）；
- 迁移 SQL 的结构由静态测试检查（五张表、金额 `bigint`、未知金额可空、唯一约束、无破坏性语句）。

仍未验证、需要在有 PostgreSQL 的环境上确认：

- 迁移 SQL 在真实 PostgreSQL 上的语法与执行结果；
- pgx 对可空 `bigint`/`timestamptz`/枚举字符串的 NULL 往返（代码按 pgx v5 的
  pointer-to-pointer 扫描路径编写，但未实跑）；
- 并发测试中行锁 + 唯一约束的实际行为（代码依赖 PostgreSQL READ COMMITTED 语义）；
- 迁移 advisory lock 在多实例同时启动时的行为。
- 表结构的长期演进（当前只有一个迁移文件）。

未在真实实例上跑通之前，只能声明「模拟/单元层通过」，不能声明生产可用。
