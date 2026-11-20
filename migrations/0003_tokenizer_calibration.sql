-- 0003_tokenizer_calibration.sql
--
-- Durable tokenizer calibration for the model-family tokenizer registry
-- (tokenizer-unification-plan.md §2.2/§5).
--
-- The table stores the EWMA calibration state of one (provider, model,
-- protocol) triple:
--   * samples    -- number of observations folded into factor
--   * factor     -- multiplicative correction applied to the local estimate
--   * updated_at -- last observation time (operators use it to spot stale
--                   calibrations; there is no implicit expiry)
--
-- Calibration is derived operational telemetry, not a billing fact. It lives in
-- the "context" schema next to the conversation state so retention and future
-- partitioning of conversation data stay together and never mix with the ledger
-- created by 0001_init.sql.
--
-- Every statement is idempotent. The migration runner applies each file once
-- inside a transaction, but re-running a file against a partially provisioned
-- database must still be safe. Never edit a released migration: append a new
-- one instead.

CREATE SCHEMA IF NOT EXISTS context;

CREATE TABLE IF NOT EXISTS context.context_calibrations (
    provider   text             NOT NULL,
    model      text             NOT NULL,
    protocol   text             NOT NULL,
    samples    bigint           NOT NULL DEFAULT 0,
    factor     double precision NOT NULL DEFAULT 1,
    updated_at timestamptz      NOT NULL DEFAULT now(),
    PRIMARY KEY (provider, model, protocol)
);

-- The primary key already serves point lookups. This index supports the
-- operator query "which calibrations are stale / most recently updated".
CREATE INDEX IF NOT EXISTS context_calibrations_updated_at_idx
    ON context.context_calibrations (updated_at);
