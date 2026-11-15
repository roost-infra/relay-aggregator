# internal

状态：模块边界骨架。没有业务实现。

各包并列，职责和允许的导入方向见 [模块文档](../docs/modules.md)。Router 不放在 Gateway 下面，避免选路变成入口的私有代码。

当前除包注释外没有 Go 函数。`cmd/relay-aggregator` 也不导入这些包，所以空入口不会把它们跑起来。
