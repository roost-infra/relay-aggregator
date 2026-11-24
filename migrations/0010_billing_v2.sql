-- 0010_billing_v2.sql
--
-- Billing V2 relay-side facts.
--
-- requests.price_version / settings_version: the console lease versions recorded
-- by reserve. Settle echoes price_version so a mismatch is rejected with 409
-- instead of silently repricing an in-flight request.
--
-- requests.reservation_generation: counts re-reservations after an expired
-- lease. The generation is part of the reserve idempotency key
-- (reserve:<request_id>:g<N>), so a re-reservation never collides with the
-- expired one and the console can treat it as a fresh run_ref.
--
-- outbox.settle_v2: the additive settle v2 payload (model, upstream_id,
-- started_at, price_version, token usage and the compression basis). It is
-- nullable: a legacy settle keeps NULL and the pre-V2 wire shape.

ALTER TABLE requests
    ADD COLUMN IF NOT EXISTS price_version text,
    ADD COLUMN IF NOT EXISTS settings_version text,
    ADD COLUMN IF NOT EXISTS reservation_generation integer NOT NULL DEFAULT 0;

ALTER TABLE outbox
    ADD COLUMN IF NOT EXISTS settle_v2 jsonb;
