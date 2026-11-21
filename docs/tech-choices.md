# 技术选型

状态：设计提案，除非另标。实现分支只引入两个第三方依赖：`gopkg.in/yaml.v3`（严格 YAML 解析）与 `github.com/jackc/pgx/v5`（Postgres 存储）；没有 Web 框架、Redis 客户端、Prometheus 客户端。真实平台/上游仍未接入。

## 已知事实

- 转录允许 Go 或 Python/FastAPI，配置可以是 YAML 或数据库，缓存提到 Redis，健康检查是主动探活加被动失败计数。
- Kamer 已经有用户平台和积分账。本服务若再内置一套用户和充值，就会变成第二个主系统。
- 用户提到开源参考：literouter、newapi-smart-router。本仓库没有阅读它们的代码。下面的方案不声称借鉴了具体实现。以后若要对照，应单独记录所读版本。

## 设计提案

### Go

转发路径希望控制超时、连接和内存拷贝。Go 的标准库足够支撑以后的 HTTP 与 Postgres 驱动，本阶段连这些驱动都不引入。

Python/FastAPI 能更快搭出接口，但选路、熔断、超时和流式背压会散落在框架默认行为里。本项目把这些规则当成明确合同，因此实现语言定为 Go。

骨架要求 Go 1.22。入口只使用标准库。

### 不重建 NewAPI

NewAPI、OneAPI 一类产品通常包含用户、令牌和站内计费。Kamer 这些能力已经存在。本仓库保持为调度层：统一下游协议、选择上游、用适配器调用现有积分系统。上游站继续当上游，不把它们的用户体系迁进来。

### Postgres

适合存放需要和业务状态一起提交的数据：request、attempt、settlement、outbox、对账项、配置版本。outbox 与状态变更同一事务，是崩溃后还能幂等结算的前提。

不在 Postgres 里建用户、密码、OAuth、充值或余额表。本地金额是结算状态，平台才是余额真相。

本阶段没有迁移文件。表的职责见 [billing-state-machine.md](billing-state-machine.md)。

### Redis 可选

可以放健康快照副本、价格快照副本和限流计数，用来躲开每请求都打到 Postgres。

Redis 丢数据时，计费仍以 Postgres outbox 和平台查询为准。缓存里没有余额。限流在 Redis 不可用时应收紧到进程内上限，而不是放行无限并发。这个退化是将来实现的要求，当前没有 Redis 客户端。

### YAML 与配置版本

[aggregator.example.yaml](../configs/aggregator.example.yaml) 固定配置形状，便于评审。当前进程不加载它。

将来加载后，通过校验的配置写入 Postgres，分配版本号、操作者和校验和。进行中的请求记下 `config_version`，中途不改用另一套价格。热更新是版本切换，不是改内存里正在被请求引用的结构。

第一期价格只来自这份配置的静态价，不拉取上游定价接口。

### 密钥

配置只写 secret ref。示例是 `secret://placeholder/...`，没有对应的解析器，也没有密钥材料。

将来的顺序：

1. 本地开发可以用环境变量间接引用。变量的值不进 Git。
2. 需要落盘的上游密钥使用信封加密。主密钥放在 KMS，或复用现有平台的密钥管理。
3. 轮换时写入新版本，等在途请求结束，再废止旧版本。
4. 解析出的密钥只存在于发往对应上游的请求内存中，不写日志。

DSN 同样用 secret ref，不把数据库口令写进仓库。

没有 `InsecureSkipVerify` 这类开关。TLS 要求见 [security.md](security.md)。

### 依赖

实现阶段引入了 Postgres 驱动（`pgx/v5`，用于 `internal/storage/postgres`）和 YAML 解析器（`yaml.v3`）；仍未引入 Web 框架、Redis 客户端或 Prometheus 客户端，指标端点由标准库手写。依赖方向保持 [modules.md](modules.md) 的约束。

## 待核实

- 现有平台是否已经提供可复用的 KMS 或密钥托管。
- 配置管理界面的权限模型，见 [open-questions.md](open-questions.md)。
- Postgres 与 Redis 的部署位置。这不改变「Redis 不是账本」的边界。

## 相关文档

- [架构](architecture.md)
- [模块](modules.md)
- [安全](security.md)
- [待确认](open-questions.md)
