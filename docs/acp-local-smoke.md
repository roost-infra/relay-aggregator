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

## Relay process

Use `configs/fixtures/long-context.yaml` or `configs/aggregator.example.yaml`.
Both bind `127.0.0.1` and use `.example.invalid` hosts. Do not point them at
production.

```bash
export ROOST_TEST_DATABASE_URL='postgres://postgres:relay-local@127.0.0.1:54329/relay?sslmode=disable'
export ROOST_ACP_DSN='postgres://postgres:relay-local@127.0.0.1:54329/relay?sslmode=disable'
go run ./cmd/relay-aggregator -config configs/aggregator.example.yaml -simulate
```

`-simulate` keeps platform and upstream traffic on the local mock. ACP in the
example file stays disabled until `acp.enabled` is set. For an active local
experiment set `acp.enabled: true`, `acp.shadow: false`, `acp.store: memory`
first. Postgres store needs `acp.postgres_dsn_secret_ref: secret://env/ROOST_ACP_DSN`
and migration `0009` applied. The process only implements `secret://env/NAME`.
Listen address stays `127.0.0.1`.

Logs include request id, protocol, token counts, version, and error codes.
They do not include API keys, Authorization headers, prompts, tool arguments,
memory text, or full session state.
