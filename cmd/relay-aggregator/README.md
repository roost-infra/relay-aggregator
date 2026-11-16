# cmd/relay-aggregator

状态：已实现组合根。正常模式加载真实配置；`--simulate` 用进程内模拟平台/模拟上游和内存 Store 端到端演示。**未接真实平台/上游，不声称生产可用。**

## 职责

加载并校验 YAML 配置，构造 Upstream（catalog/health/client）、Router、Billing（platform client + service + outbox worker）、Usage Store、Observability，然后启动 HTTP 服务、可选 metrics 监听器、主动探活循环和 outbox 工作器。收到 SIGINT/SIGTERM 时优雅关闭。

## 主要参数

- `--config`：配置文件路径，默认 `configs/aggregator.example.yaml`。
- `--simulate`：启动进程内模拟平台、模拟上游、内存 Store 与放行回环的测试 IP 策略；只能用于本机演示与验收，不能指向真实平台/上游。会打印模拟 API Key。
- `--listen`：覆盖 `server.listen`。
- `--log-level`：`debug` / `info` / `warn` / `error`。

## 依赖方向

`cmd` 是唯一导入全部业务包的地方；任何 `internal` 包都不反向依赖本目录。

## 相关文档

- [模块边界](../../docs/modules.md)
- [架构](../../docs/architecture.md)
- [实现说明](../../docs/implementation.md)
- [根说明](../../README.md)
