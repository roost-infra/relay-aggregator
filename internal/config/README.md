# config

状态：未实现。本目录只有包注释。进程不加载配置。

## 职责

将来解析 YAML，校验计价模式、秘密引用、TTL 和策略系数，拒绝跳过 TLS 校验的未知开关，并把通过校验的结果交给存储层写成配置版本。

示例形状见 [aggregator.example.yaml](../../configs/aggregator.example.yaml)。示例中的主机和 secret ref 都是占位。

## 不负责

连接上游、连接平台、持有已解析的密钥材料超过当次发送。

## 依赖方向

不依赖其他内部包。需要配置视图的包依赖本包，而不是互相传递原始 map。

## 提议接口（未编写）

`Load(path) (Config, error)` 与 `Validate(Config) error`。当前不存在，因此不存在「加载示例就启动转发」的路径。

## 相关文档

- [技术选型](../../docs/tech-choices.md)
- [安全](../../docs/security.md)
- [模块](../../docs/modules.md)
