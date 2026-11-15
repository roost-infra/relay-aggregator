# billing

状态：未实现。本目录只有包注释。

## 职责

将来作为现有积分平台的适配层：鉴权结果映射、reserve、settle、release、未知结果查询，以及与请求状态同事务的 outbox。

本地保存 `subject_ref`、`reservation_id`、`settlement_id` 和结算状态。这些行对不上用户余额。余额以平台当次响应为准。

## 不负责

用户表、密码、OAuth、充值单、积分主账、选路、转发。

若平台只有查余额和扣减，本包不能在 `allow_degraded_balance_deduct=false` 时进入转发。禁止用本地计数假装原子预留。

## 依赖方向

允许依赖 usage、config、observability。usage 不反向依赖本包。本包不依赖 router 和 gateway。

## 提议接口（未编写）

`Authorize`、`Reserve`、`EnqueueSettle`、`EnqueueRelease`。幂等键格式见 [billing-state-machine.md](../../docs/billing-state-machine.md)。

## 相关文档

- [平台契约](../../docs/integration-contract.md)
- [模块](../../docs/modules.md)
