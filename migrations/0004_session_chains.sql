-- 0004_session_chains.sql
--
-- Anonymous session affinity (billion-context src/prefix-affinity.ts and
-- docs/session-identity.md). A client that sends no session id replays its
-- whole conversation; the relay recognises that replay by matching progressive
-- content hashes against the chain recorded for a session.
--
-- Design notes:
--   * One row per chain LEVEL, so the lookup is an index probe on
--     (org_id, api_key_hash, hash) instead of a scan over tracked sessions.
--   * chain_depth is the session's FULL chain depth. Only a row whose depth
--     equals chain_depth is a replay anchor: a shorter shared prefix is a
--     branch and must mint a new session (the reference removed tail-window and
--     mid-chain adoption). depth is the level's position (1-based).
--   * Only the trailing levels are retained (the application caps them); the
--     deepest level's progressive hash still covers the whole prefix.
--   * org_id/api_key_hash scope the table to a tenant. The model is
--     deliberately absent: model rotation must not split a conversation.
--   * hashes are irreversible content digests, never prompt text. expires_at
--     bounds retention; the store deletes expired rows opportunistically.
--
-- The primary key is (org_id, api_key_hash, session_id, depth): session_id is
-- content-derived and could in principle repeat across tenants, so the tenant
-- and depth participate in uniqueness.

CREATE TABLE IF NOT EXISTS context.session_chains (
    org_id       text        NOT NULL,
    api_key_hash text        NOT NULL,
    session_id   text        NOT NULL,
    depth        integer     NOT NULL CHECK (depth >= 1),
    chain_depth  integer     NOT NULL CHECK (chain_depth >= depth),
    hash         text        NOT NULL,
    updated_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    PRIMARY KEY (org_id, api_key_hash, session_id, depth)
);

CREATE INDEX IF NOT EXISTS session_chains_lookup_idx
    ON context.session_chains (org_id, api_key_hash, hash);

CREATE INDEX IF NOT EXISTS session_chains_expires_at_idx
    ON context.session_chains (expires_at);
