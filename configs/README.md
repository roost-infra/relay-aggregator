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
