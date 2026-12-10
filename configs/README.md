# Production relay config

`roost.yaml` is the production rate card, routing, compression, storage and
upstream configuration. It contains only `secret://` references for credentials;
`internal_service_token` is a deployment-injected placeholder because the relay's
config loader does not resolve `secret://` for that field.

Render it before installing:

```sh
ROOST_RELAY_INTERNAL_SERVICE_TOKEN='...' \
  envsubst '${ROOST_RELAY_INTERNAL_SERVICE_TOKEN}' \
  < configs/roost.yaml > /opt/roost-relay/configs/roost.yaml
systemctl restart roost-relay
```

Never commit the rendered file. The placeholder is intentionally invalid until
rendered; a raw copy must not be used in production.

`.github/workflows/deploy.yml` performs this render, validation, install and
rollback sequence automatically; see [../deploy/README.md](../deploy/README.md)
for the host assumptions. The manual `envsubst` flow above remains the fallback.

## Production upstreams

`roost.yaml` tracks a single production upstream, `fyt`
(`https://api.fytapi.com/v1`), at `priority: 1`. It covers all 17 public models,
polls `GET /v1/models` every 30s as its health check (`health_check`), and sets
`input_includes_cache: true`.

The deepseek public models are served by `fyt` and are forwarded under their own
names (`deepseek-v4-pro`, `deepseek-v4.1-flash`); no `upstream_model` remap is
involved.

A second upstream, `deepseek` (`https://api.deepseek.com`), was dropped because
it had stopped carrying traffic usefully: over the 24 hours to 2026-12-10 it
completed 0 of 108 attempts. Its failures were HTTP 400 on requests at or above
roughly 192k input tokens (the provider rejected the context) and, earlier in the
window, HTTP 402 while the account had no balance; the relay only finished those
requests after failing over to `fyt`. Its model entries duplicated `fyt`'s
coverage at identical retail prices, so dropping it changed neither model
coverage nor the rate card price.

The trade-off is that `fyt` is now the only upstream: if it fails, requests fail,
and `routing.max_attempts: 2` has no distinct upstream left to retry against.
Restore the removed block from git history (`git log -p -- configs/roost.yaml`)
if a failover is wanted again, and give it a higher `priority` number so `fyt`
stays primary.

Validate changes locally with the relay's own parser before committing:

```sh
go run ./deploy/configcheck -config configs/roost.yaml
```
