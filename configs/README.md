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

`roost.yaml` tracks the two upstreams that exist in production:

- `fyt` (`https://api.fytapi.com/v1`): FYT reports prompt tokens and cached
  tokens separately, so it sets `input_includes_cache: false`.
- `deepseek` (`https://api.deepseek.com`): the official OpenAI-compatible API.
  It sets `input_includes_cache: true` because DeepSeek's `prompt_tokens`
  already includes cache-hit tokens. The public model `deepseek-v4.1-flash` is
  sent to the provider as `deepseek-flash` through `upstream_model`;
  `deepseek-v4-pro` is sent under its own name.

The deepseek prices are copied from the matching `fyt` model entries
(`deepseek-v4.1-flash`: 92000/368000/2000/0 minor per million;
`deepseek-v4-pro`: 197500/592400/6600/0) so both upstreams compare on the same
retail price. Neither entry defines the optional billing V2 `cost_*` split; the
upstream cost therefore defaults to retail, exactly as it does for `fyt`.

Fields that cannot be recovered from repository history were taken from the
documented production setup and are assumptions to re-check when reconciling
`roost.yaml` with `/opt/roost-relay/configs/roost.yaml`: deepseek `priority: 10`,
`weight: 100`, `timeout: 90s`, `max_in_flight: 32`, the same four `paths` as
`fyt`, and no active `health_check` (probing is off by default). Only
`secret://env/...` references are stored; keys live in the relay environment.

Validate changes locally with the relay's own parser before committing:

```sh
go run ./deploy/configcheck -config configs/roost.yaml
```
