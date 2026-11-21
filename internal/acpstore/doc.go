// Package acpstore persists the acp compression state across turns.
//
// The package is the multi-tenant session-persistence seam for the relay-side
// acp port. It stores exactly one acp.CompressionState per
// (OrgID, UserID, SessionID) triple and never interprets any identifier.
// Authentication is the caller's job: the gateway derives OrgID from its
// authenticated tenant context, UserID from the console user bound to the relay
// API key, and SessionID from an explicit request header. The store does not
// read headers, body content, API keys or model names, and it never derives a
// session from a conversation fingerprint. That keeps two tenants, and two users
// (or two clients) inside one tenant, from sharing a row by accident.
//
// # Backends
//
// MemoryStore keeps an in-process map guarded by a mutex. It is intended for
// tests, single-replica shadow runs and local development. PostgresStore uses
// pgx/v5 and the additive schema in migrations/0008_acp_sessions.sql:
//
//	CREATE TABLE acp_sessions (
//	    org_id     text        NOT NULL,
//	    user_id    text        NOT NULL DEFAULT '',
//	    session_id text        NOT NULL,
//	    state      jsonb       NOT NULL,
//	    updated_at timestamptz NOT NULL DEFAULT now(),
//	    expires_at timestamptz NOT NULL,
//	    PRIMARY KEY (org_id, user_id, session_id)
//	);
//	CREATE INDEX ... ON acp_sessions (expires_at);
//
// user_id is an opaque text key, not a uuid. The empty string is the legacy
// org-scoped bucket for state written before user binding (or read through an
// rk- token whose introspect response has no user_id); new state must use a
// non-empty user. The migration upgrades a table created by the earlier
// (org, session) revision in place without a backfill.
//
// Save is an ON CONFLICT upsert on the composite key, so it is safe to retry.
// Load filters expired rows against a store clock and reports found=false; it
// does not delete them. PostgresStore.DeleteExpired is the optional bounded
// cleanup call (a host schedules it, the store does not start goroutines).
//
// # Copy and TTL semantics
//
// Both implementations serialize the state at Save time and decode a fresh
// value at Load time. A caller may mutate either side without changing stored
// data, and a state JSON round trip stays byte-stable. A non-positive TTL is
// replaced by DefaultTTL (one hour) rather than creating an immortal row.
//
// # Gateway integration plan
//
// The adapter itself lives in internal/acp (TransformRelayBody) and is pure.
// The intended production path is:
//
//  1. Authenticate the request. Derive orgID from the authenticated tenant and
//     userID from the identity bound to the API key (the platform introspect
//     response's user_id); never take either from the body. Resolve the session
//     id from the explicit header (acp.RelaySessionHeader /
//     acpstore.SessionHeader). A blank header must fail closed for stateful
//     compression rather than falling back to a content fingerprint.
//
//     key, err := acpstore.KeyFromHeader(orgID, userID, headerValue)
//     if err != nil { /* treat as a new unpersisted conversation */ }
//
//     A legacy rk- token has no user binding (empty user_id). For that case the
//     caller uses acpstore.KeyFromHeaderLegacy(orgID, headerValue), which
//     addresses the pre-user bucket; it must not write new state under it.
//
//  2. Load the previous state:
//
//     state, found, err := store.Load(ctx, key)
//     if err != nil {
//     /* fail open: forward the original body, log the store error */
//     }
//     if !found {
//     state = acp.CreateInitialState()
//     }
//
//  3. Decode the protocol from the already-parsed body and run the adapter:
//
//     protocol, ok := acp.DetectRelayProtocol(body)
//     if !ok { /* pass through: no codec handles this body */ }
//     result, err := acp.TransformRelayBody(ctx, protocol, body, state,
//     acp.RelayAdapterOptions{
//     Enabled:   featureFlag,
//     Config:    perModelConfig,
//     SessionID: key.SessionID,
//     })
//
//  4. In active mode, forward result.BodyJSON() only when result.Metadata.Applied
//     is true; otherwise keep the original bytes. The metadata is also the
//     observability payload: protocol, applied, nudge/reason, token estimates,
//     block counts and the optional preflight record.
//
//  5. Persist result.State after the upstream accepts the request (or
//     immediately before forwarding, if the relay prefers at-most-once state
//     advancement). A save failure must fail open: log it, keep the transformed
//     request, and accept that the next turn restarts from the older state.
//     TTL is the session's idle window; every accepted turn refreshes it.
//
//     _ = store.Save(ctx, key, *result.State, ttl)
//
// # Shadow mode
//
// The adapter has two separate switches, on purpose:
//
//   - RelayAdapterOptions.Enabled is the code-path flag. Its zero value is
//     false: TransformRelayBody then decodes for metadata and returns the
//     cloned body unchanged, so wiring the call cannot alter traffic.
//   - The gateway's own shadow flag decides whether result.Body is forwarded or
//     the original body is kept while result.Metadata is logged.
//
// A shadow deployment runs with Enabled=true, forwards the original body, and
// does not persist state: writing state under the production key would let the
// next real turn consume a state the client never saw. The gateway integration
// in internal/gateway/acp.go follows that rule (shadow turns are logged and
// never Saved) and is gated by the default-off acp.enabled configuration flag.
//
// # Concurrency and rollout
//
// The store interface itself is last-write-wins and deliberately has no session
// lock. The gateway serializes turns per SessionKey with an in-process per-key
// lease held from Load through the post-upstream Save, so two concurrent
// requests for one key cannot overwrite each other inside one process. A
// multi-replica active deployment still needs a cross-process lease (or a
// compare-and-swap token on this interface, which is not in this cut).
//
// Rollout order:
//
//  1. Apply migrations/0008_acp_sessions.sql (additive, idempotent) in a
//     migration window. It does not touch any relay table and does not need a
//     backfill.
//  2. Ship the code with acp.enabled=false (the default); no store is opened.
//  3. Shadow: enable acp with shadow=true, log acp_shadow metadata, keep
//     forwarding the original body, do not persist production state.
//  4. Active per org/user/session cohort: set shadow=false, forward
//     result.Body when Applied, persist result.State, and keep monitoring store
//     latency/errors, row growth, TTL cleanup and per-tenant payload size.
//
// # Risks and limits
//
//   - The state is not encrypted at rest. Unlike internal/context/store, which
//     encrypts transcript content, acp_sessions stores summaries and refs as
//     jsonb. Restrict database access and/or add a cipher before using this for
//     sensitive traffic.
//   - A CompressionState can become large (blocks, absorbed records, refs).
//     There is no per-row size cap; jsonb has a hard 1 GB limit but practical
//     TOAST/index costs arrive much earlier. Monitor row size and cap blocks in
//     config.
//   - Expired rows are hidden but remain until DeleteExpired runs. Run it on a
//     timer or after low-traffic windows.
//   - The memory store is per process and loses state on restart.
//   - Session ids are trusted after authentication. The byte caps and NUL
//     rejection are input hygiene, not an authorization mechanism.
//   - A legacy token has no user binding. Its state lives in the empty-user
//     bucket keyed by (org, "", session); do not silently write new sessions
//     there, and do not treat the empty user as a real identity.
//   - The adapter preserves protocol containers and unknown top-level fields,
//     but rebuilding a conversation can normalize wire details (for example a
//     folded tool-result block or a cache-control marker). The gateway
//     integration ships behind acp.enabled=false; shadow diffs must be reviewed
//     before an operator enables active mode.
package acpstore
