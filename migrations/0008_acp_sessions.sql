-- 0008_acp_sessions.sql
--
-- Durable multi-tenant storage for the acp compression state. One row per
-- (org, user, session) triple; the key is supplied by the authenticated caller
-- and is opaque to this schema (see internal/acpstore).
--
-- user_id is the console user bound to the relay API key. It is text (not uuid)
-- because the store treats every id as an opaque caller-supplied string. The
-- empty string is reserved for legacy org-scoped state written before user
-- binding existed (or read via an rk- token whose introspect response has no
-- user_id); new sessions must use a non-empty user. The default '' exists only
-- so the column can be added to a populated legacy table without a backfill.
--
-- state is the JSON encoding of acp.CompressionState (kernel/src/types.ts
-- CompressionState). It is stored as jsonb, so the database validates it and
-- operators can inspect it, but no column is queried inside the payload.
--
-- expires_at is a per-row TTL, not a shared table policy. The store filters
-- expired rows on read and exposes an optional DeleteExpired maintenance call;
-- an index on expires_at keeps that cleanup proportional to expired rows.
--
-- This migration is additive and idempotent: it does not alter any existing
-- relay table and can be applied before the gateway imports the new store.

CREATE TABLE IF NOT EXISTS acp_sessions (
    org_id     text        NOT NULL,
    user_id    text        NOT NULL DEFAULT '',
    session_id text        NOT NULL,
    state      jsonb       NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (org_id, user_id, session_id)
);

CREATE INDEX IF NOT EXISTS acp_sessions_expires_at_idx
    ON acp_sessions (expires_at);

-- Upgrade path for a database that applied an earlier revision of this
-- migration, whose primary key was (org_id, session_id). Both statements are
-- idempotent and need no backfill: existing rows become user_id = '' (the
-- legacy bucket), and the old key is a strict subset of the new one so no row
-- can collide. A fresh table already has the right shape, so the guard below is
-- a no-op.
ALTER TABLE acp_sessions ADD COLUMN IF NOT EXISTS user_id text NOT NULL DEFAULT '';

DO $$
DECLARE
    primary_key_name    text;
    primary_key_columns text;
BEGIN
    SELECT c.conname,
           array_to_string(array_agg(a.attname ORDER BY k.ordinality), ',')
      INTO primary_key_name, primary_key_columns
      FROM pg_constraint c
      CROSS JOIN LATERAL unnest(c.conkey) WITH ORDINALITY AS k(attnum, ordinality)
      JOIN pg_attribute a
        ON a.attrelid = c.conrelid AND a.attnum = k.attnum
     WHERE c.conrelid = 'acp_sessions'::regclass
       AND c.contype = 'p'
     GROUP BY c.conname;

    IF primary_key_columns IS DISTINCT FROM 'org_id,user_id,session_id' THEN
        IF primary_key_name IS NOT NULL THEN
            EXECUTE format('ALTER TABLE acp_sessions DROP CONSTRAINT %I', primary_key_name);
        END IF;
        EXECUTE 'ALTER TABLE acp_sessions ADD PRIMARY KEY (org_id, user_id, session_id)';
    END IF;
END $$;
