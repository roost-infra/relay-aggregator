# upstream

状态：未实现。本目录只有包注释。

## 职责

将来保管上游目录、价格快照和健康快照，并提供按 attempt 发送的客户端。客户端返回的阶段必须能区分连接前失败、已发送未知和已有首字节。

发送时新建头部映射。`Authorization` 只来自该上游的 secret ref。校验 base URL，防止私网和 DNS rebinding。规则见 [security.md](../../docs/security.md)。

## 不负责

策略目标、向平台结算、保存对话正文。

## 依赖方向

允许依赖 config 和 observability。不依赖 gateway、router、billing。

## 提议接口（未编写）

`Snapshot(configVersion) Snapshot` 与 `Do(ctx, attempt) Result`。两个函数都不存在于源码中。

## 相关文档

- [模块](../../docs/modules.md)
- [路由](../../docs/routing.md)
- [技术选型](../../docs/tech-choices.md)
