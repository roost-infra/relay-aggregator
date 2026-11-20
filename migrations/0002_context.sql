-- 0002_context.sql
--
-- Durable conversation state for context compression (plan §6.3).
--
-- The tables live in their own "context" schema so that retention/quotas and
-- future partitioning of conversation data do not mix with the billing facts
-- created by 0001_init.sql. Every statement is idempotent: the migration runner
-- applies each file once inside a transaction, but re-running a file against a
-- partially provisioned database must still be safe.
--
-- Deviations from the plan draft, deliberate:
--   * org_id is text, not uuid. The relay's tenant identifier is the platform
--     subject_ref, which is an opaque string ("subject-1" in tests); coercing it
--     to uuid would reject valid tenants.
--   * context_messages and context_compressions carry no foreign key to
--     context_sessions: messages may be appended before the first state save and
--     compression records are audit facts that must survive session expiry.
--     context_blocks keeps the cascade because blocks are derived state.
--   * context_messages is ordered by (created_at, ref); refs are monotonically
--     assigned by the core (m00001, m00002, ...), so this preserves turn order
--     without a separate sequence column.
--
-- Encrypted content (content_cipher) is an AES-256-GCM envelope written by the
-- store: version byte || 12-byte nonce || ciphertext+tag. Summaries stored in
-- context_blocks.summary and in state_json are plaintext by design.

CREATE SCHEMA IF NOT EXISTS context;

CREATE TABLE IF NOT EXISTS context.context_sessions (
    session_id     text        PRIMARY KEY,
    org_id         text        NOT NULL,
    api_key_hash   text        NOT NULL,
    model          text        NOT NULL,
    state_json     jsonb       NOT NULL,
    schema_version integer     NOT NULL,
    updated_at     timestamptz NOT NULL DEFAULT now(),
    expires_at     timestamptz NOT NULL
);

CREATE INDEX IF NOT EXISTS context_sessions_expires_at_idx
    ON context.context_sessions (expires_at);

CREATE INDEX IF NOT EXISTS context_sessions_tenant_idx
    ON context.context_sessions (org_id, api_key_hash, model);

CREATE TABLE IF NOT EXISTS context.context_blocks (
    session_id            text    NOT NULL
        REFERENCES context.context_sessions (session_id) ON DELETE CASCADE,
    block_id              text    NOT NULL,
    tier                  integer NOT NULL,
    summary               text    NOT NULL,
    effective_message_ids text[]  NOT NULL,
    direct_block_ids      text[]  NOT NULL DEFAULT '{}',
    active                boolean NOT NULL DEFAULT true,
    created_at            timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (session_id, block_id)
);

CREATE INDEX IF NOT EXISTS context_blocks_session_active_idx
    ON context.context_blocks (session_id, active);

CREATE TABLE IF NOT EXISTS context.context_messages (
    session_id     text        NOT NULL,
    ref            text        NOT NULL,
    raw_id         text        NOT NULL DEFAULT '',
    role           text        NOT NULL,
    content_type   text        NOT NULL,
    content_cipher bytea       NOT NULL,
    created_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (session_id, ref)
);

CREATE INDEX IF NOT EXISTS context_messages_session_order_idx
    ON context.context_messages (session_id, created_at, ref);

CREATE TABLE IF NOT EXISTS context.context_compressions (
    id                    bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    session_id            text        NOT NULL,
    request_id            text        NOT NULL UNIQUE,
    ranges                jsonb       NOT NULL,
    before_tokens         bigint      NOT NULL,
    after_tokens          bigint      NOT NULL,
    billable_tokens       bigint      NOT NULL,
    upstream_input_tokens bigint     NOT NULL,
    upstream_output_tokens bigint    NOT NULL,
    cache_read_tokens     bigint      NOT NULL,
    created_at            timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS context_compressions_session_idx
    ON context.context_compressions (session_id, created_at);
