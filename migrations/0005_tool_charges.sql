-- 0005_tool_charges.sql
--
-- Phase 2 tool-call billing. A settlement amount already includes the tool
-- charges; the JSONB column is the immutable breakdown that the outbox replays
-- to the console settle endpoint (shared contract: tool_charges[]).
--
-- The column is NOT NULL with an empty-array default so every pre-Phase-2 row
-- keeps a valid, empty breakdown and the platform contract always receives an
-- array (never null). The same breakdown is stored on the outbox row because
-- the platform call is made by the outbox worker after the request is gone.

ALTER TABLE settlements
    ADD COLUMN IF NOT EXISTS tool_charges jsonb NOT NULL DEFAULT '[]'::jsonb;

ALTER TABLE outbox
    ADD COLUMN IF NOT EXISTS tool_charges jsonb NOT NULL DEFAULT '[]'::jsonb;
