# ACP local smoke kit

This kit runs on a loopback-only process. It does not call a paid model API
and it does not read production configuration. The cloud agent that added
these fixes is not your machine: run the commands below on the box where you
want the service.

## What the automated smoke proves

`go test ./internal/gateway -run 'TestACPModelCompress|TestACPPartialStream|TestUserScope'`

- Active mode keeps tool-call JSON and signed thinking intact (unit coverage
  in `internal/acp`).
- A scripted upstream returns `compress`. The relay validates the summary,
  folds the covered range, and the next turn is reconstructed from that
  summary rather than the raw sentinel.
- A stream that opens and never sends `[DONE]` does not commit session state.
- Memory user scope does not return another user's stamped entries.

Ref tags on ordinary text change the provider cache prefix. Tool arguments
and signed thinking are not part of that tag. The first tagged turn will
miss a prefix cache that was built from the untagged client body; later
turns with the same tags can match each other.

Upstream check, not a parity claim for the sensitive fields: billion-context
`b10c1a0d4ee5b7662064670dfdad51951f9146c4` (`acp-kernel` 0.0.200) was executed
locally with `node --import tsx`. Its `processTurn` plus `coreToAnthropic` /
`coreToOpenai` also prefixes tool arguments and signed thinking, and Anthropic
`tool_use.input` becomes `{}`. This relay strips that prefix before provider
encoding. The committed golden fixtures were not regenerated from that
checkout.

## Loopback Postgres

```bash
# example only — pick a port that is free on your machine
docker run --rm -d --name relay-acp-pg \
  -p 127.0.0.1:54329:5432 \
  -e POSTGRES_PASSWORD=relay-local \
  -e POSTGRES_DB=relay \
  postgres:16
export ROOST_TEST_DATABASE_URL='postgres://postgres:relay-local@127.0.0.1:54329/relay?sslmode=disable'
go test ./internal/acpstore -count=1 -run TestPostgresStoreIntegration -v
```

The test applies `migrations/0008_acp_sessions.sql` and
`migrations/0009_acp_sessions_version.sql`. `0009` is the forward fix when
`0008` was already recorded in `schema_migrations`.

Use three databases so the packages do not truncate each other's rows:

```bash
# same server, separate databases. Do not print these URLs in logs.
export ROOST_TEST_DATABASE_URL='postgres://postgres:relay-local@127.0.0.1:54329/relay_acp?sslmode=disable'
export TEST_POSTGRES_DSN='postgres://postgres:relay-local@127.0.0.1:54329/relay_storage?sslmode=disable'
export CONTEXT_TEST_DATABASE_URL='postgres://postgres:relay-local@127.0.0.1:54329/relay_context?sslmode=disable'
bash scripts/acp-local-smoke.sh
```

`scripts/acp-local-smoke.sh` prints only `configured` or `unset` for those variables.

## Active Postgres on loopback

`--simulate` is not this check. It replaces the platform and upstreams with
in-process mocks and does not prove an active ACP session against Postgres.

The production client uses `NewStrictIPPolicy` and rejects `127.0.0.1`. A
local acceptance run can allow loopback upstream dials without opening private
or metadata ranges:

```bash
export RELAY_ALLOW_LOOPBACK_UPSTREAMS=1
export ROOST_ACP_DSN='postgres://postgres:relay-local@127.0.0.1:54329/relay_acp?sslmode=disable'
go run ./cmd/relay-aggregator \
  -config configs/aggregator.example.yaml \
  -allow-loopback-upstreams \
  -mock-platform
```

`-allow-loopback-upstreams` does nothing unless the environment variable is
`1` and `server.listen` is a loopback address. It uses
`upstream.NewLoopbackDevPolicy`: `127.0.0.1` and `::1` are dialable, and
RFC1918, link-local and metadata addresses stay rejected. The hostname
`localhost` is still denied; write the upstream as `https://127.0.0.1:...`.
Do not set this variable on a production host.

`configs/aggregator.example.yaml` keeps ACP disabled. Copy it, set
`acp.enabled: true`, `acp.shadow: false`, `acp.store: postgres` and
`acp.postgres_dsn_secret_ref: secret://env/ROOST_ACP_DSN`, and point one
upstream `base_url` at `https://127.0.0.1:<port>`. Apply migration `0009`
before the process starts. The process only resolves `secret://env/NAME`.

Memory records use marker version `v2`. The HMAC is
`ROOST_MEMORY_SCOPE_KEY` over the version, scope, canonical principal and the
exact escaped body. v1 signed only the scope and principal, so a store that
kept a v1 tag could replace the body. v1 is rejected, not read as a
compatible record. A returned value with a prefix, a broken marker, a second
marker, or a body that does not match the tag is dropped entirely.
Organization scope still returns text that has no marker; that text is legacy
and is not authenticated. New organization writes are signed with principal
`-`. Automatic retrieval sends the same namespace as the signature. It does
not read a principal out of the prompt. Without the key, signed memory fails
closed. The key is not a log field. Production SSRF stays
`NewStrictIPPolicy`.

Logs include request id, protocol, token counts, version, and error codes.
They do not include API keys, Authorization headers, prompts, tool arguments,
memory text, or full session state.
