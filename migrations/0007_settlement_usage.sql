-- 0007_settlement_usage.sql
--
-- Optional per-settlement usage stats on the settle outbox row. The object is
-- the shared console contract (usage.model, requests, input/output tokens,
-- cache read/write tokens and the known upstream_cost_minor) that feeds the
-- daily usage dashboard.
--
-- The column is nullable with no default: a caller that does not report usage
-- stores NULL and the platform adapter omits the field, so the pre-usage-stats
-- settle wire shape is unchanged. Keeping the value on the outbox row (rather
-- than recomputing it from the request) means a crash/retry replays exactly the
-- same usage facts and amount.

ALTER TABLE outbox
    ADD COLUMN IF NOT EXISTS usage jsonb;
