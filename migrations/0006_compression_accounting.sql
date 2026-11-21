-- 0006_compression_accounting.sql
--
-- Optional compression accounting on the settle outbox row. The object is the
-- shared console contract (compression.applied, original/compressed input
-- tokens, saved/user-share tokens, user_share_minor and summary_cost_minor).
--
-- The column is nullable with no default: a request that was not compressed
-- stores NULL and the platform adapter omits the field, so the Phase 1/2 settle
-- wire shape is unchanged. Keeping the value on the outbox row (rather than
-- recomputing it from the request) means a crash/retry replays exactly the same
-- accounting and amount.

ALTER TABLE outbox
    ADD COLUMN IF NOT EXISTS compression jsonb;
