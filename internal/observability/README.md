# observability

状态：未实现。本目录只有包注释。没有指标端点。

## 职责

将来提供日志、指标和追踪的写入接口，并强制执行基数和脱敏约束。指标名称见 [observability.md](../../docs/observability.md)。

## 不负责

选路、扣费、决定 fail closed。那些决定在 gateway 和 billing。本包只接收已经分类好的字段。

## 依赖方向

不依赖其他内部包，避免观测反过来引用业务实现。

## 提议接口（未编写）

`Log(fields)` 与 `Add(metric, labels)`。调用方传入禁止字段时，实现应丢弃该字段并计数，而不是落盘。该行为尚未编写。

## 相关文档

- [安全](../../docs/security.md)
- [模块](../../docs/modules.md)
