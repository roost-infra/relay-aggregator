# cmd/relay-aggregator

状态：可编译的空入口。未实现网关。

## 职责

将来这里是组合根：加载配置、接上 Gateway、Router、Billing、Usage、Observability，然后才监听。

当前 `main` 只向标准输出打印一行骨架说明并退出。它忽略命令行参数，不绑定地址，不存在健康检查端点。编译通过只说明入口能构建。

## 依赖方向

允许将来依赖 `internal/*`。任何 `internal` 包都不能反向依赖本目录。

当前源文件不导入 `internal`，避免空入口连上尚未实现的业务包。

## 相关文档

- [模块边界](../../docs/modules.md)
- [架构](../../docs/architecture.md)
- [根说明](../../README.md)
