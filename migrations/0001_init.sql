-- 0001_init.sql
--
-- Local request facts for relay-aggregator. These tables are *not* a user
-- balance ledger: the platform is the truth for credit. They exist so that a
-- downstream request, its upstream attempts, its settlement, the outbox and the
-- reconciliation backlog can be committed atomically and recovered after a
-- crash.
--
-- Rules enforced by the schema:
--   * money is bigint minor units; a nullable money column means "unknown"
--     (NULL), never "zero". Zero is a known amount and is written as 0.
--   * a non-empty (subject_ref, client_idempotency_key) pair is unique.
--   * one settlement per request; settlement_id and idempotency_key are unique.
--   * the outbox idempotency_key is the primary key (one row per operation).
--
-- Request state transitions are *not* a database CHECK constraint: the Go
-- store validates them with usage.CanTransition so the state machine lives in
-- one place. See docs/billing-state-machine.md.

CREATE TABLE IF NOT EXISTS requests (
    request_id               text        PRIMARY KEY,
    client_idempotency_key   text        NOT NULL DEFAULT '',
    subject_ref              text        NOT NULL DEFAULT '',
    model                    text        NOT NULL DEFAULT '',
    config_version           text        NOT NULL DEFAULT '',
    state                    text        NOT NULL,
    currency                 text        NOT NULL DEFAULT '',
    reservation_id           text        NOT NULL DEFAULT '',
    reserved_amount_minor    bigint,
    reserved_at              timestamptz,
    reservation_expires_at   timestamptz,
    downstream_revenue_minor bigint,
    upstream_cost_minor      bigint,
    margin_status            text        NOT NULL DEFAULT '',
    charge_status            text        NOT NULL DEFAULT '',
    error_code               text        NOT NULL DEFAULT '',
    created_at               timestamptz NOT NULL,
    updated_at               timestamptz NOT NULL,
    deadline                 timestamptz
);

-- A client idempotency key is only an index key when the client supplied one.
-- An empty key means "no client idempotency", so it must not collide.
CREATE UNIQUE INDEX IF NOT EXISTS requests_subject_client_key_uniq
    ON requests (subject_ref, client_idempotency_key)
    WHERE client_idempotency_key <> '';

CREATE TABLE IF NOT EXISTS attempts (
    -- seq preserves insertion order for ListAttempts without relying on
    -- timestamp ties.
    seq                 bigint      GENERATED ALWAYS AS IDENTITY,
    attempt_id          text        PRIMARY KEY,
    request_id          text        NOT NULL REFERENCES requests (request_id) ON DELETE CASCADE,
    upstream_id         text        NOT NULL DEFAULT '',
    model               text        NOT NULL DEFAULT '',
    phase               text        NOT NULL,
    http_status         integer     NOT NULL DEFAULT 0,
    input_tokens        bigint      NOT NULL DEFAULT 0,
    output_tokens       bigint      NOT NULL DEFAULT 0,
    cache_read_tokens   bigint      NOT NULL DEFAULT 0,
    cache_write_tokens  bigint      NOT NULL DEFAULT 0,
    upstream_cost_minor bigint,
    cost_status         text        NOT NULL,
    error_class         text        NOT NULL DEFAULT '',
    error_code          text        NOT NULL DEFAULT '',
    latency_ms          bigint      NOT NULL DEFAULT 0,
    started_at          timestamptz,
    finished_at         timestamptz
);

CREATE INDEX IF NOT EXISTS attempts_request_seq_idx ON attempts (request_id, seq);

CREATE TABLE IF NOT EXISTS settlements (
    settlement_id   text        PRIMARY KEY,
    request_id      text        NOT NULL UNIQUE,
    reservation_id  text        NOT NULL DEFAULT '',
    idempotency_key text        NOT NULL UNIQUE,
    amount_minor    bigint      NOT NULL,
    currency        text        NOT NULL DEFAULT '',
    status          text        NOT NULL,
    created_at      timestamptz NOT NULL
);

CREATE TABLE IF NOT EXISTS outbox (
    idempotency_key text        PRIMARY KEY,
    request_id      text        NOT NULL DEFAULT '',
    op              text        NOT NULL,
    reservation_id  text        NOT NULL DEFAULT '',
    settlement_id   text        NOT NULL DEFAULT '',
    amount_minor    bigint,
    currency        text        NOT NULL DEFAULT '',
    state           text        NOT NULL,
    attempts        integer     NOT NULL DEFAULT 0,
    last_error      text        NOT NULL DEFAULT '',
    next_attempt_at timestamptz NOT NULL,
    created_at      timestamptz NOT NULL,
    updated_at      timestamptz NOT NULL
);

CREATE INDEX IF NOT EXISTS outbox_pending_idx ON outbox (state, next_attempt_at);

-- Reconciliation items may describe a health probe or a platform operation
-- that has no local request (or attempt) reference yet, so both id columns are
-- nullable. NULL means "not tied to a request/attempt"; an empty string is
-- normalised to NULL on write and back to "" on read.
CREATE TABLE IF NOT EXISTS reconciliations (
    id         bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    request_id text,
    attempt_id text,
    kind       text        NOT NULL,
    detail     text        NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL
);
