# internal

状态：Phase 1 / Phase 2 模拟实现完成。

各包并列，职责和允许的导入方向见 [模块文档](../docs/modules.md)。实现新增了向下依赖的叶子包，避免把金额算术、标识、时钟等塞进上层：

```text
config, observability, id, clock, pricing   叶子包
usage                                       request/attempt/settlement/outbox/对账事实 + Store
storage/postgres                            usage.Store 的 pgx 实现
upstream                                    目录/价格快照、健康/熔断、安全 HTTP 客户端
router                                      纯内存选路
billing                                     平台适配、预留/结算/释放、outbox、对账
gateway                                     HTTP 入口与请求管线
mock/platform, mock/upstream                模拟服务（测试与 --simulate）
```

依赖方向与不变量见 [实现说明](../docs/implementation.md)。`cmd/relay-aggregator` 是唯一组合根。
