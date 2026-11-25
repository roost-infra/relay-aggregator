# Deploy workflow

`.github/workflows/deploy.yml` installs two artifacts on the production host:

1. the relay binary, through the host-side helper
   `/usr/local/bin/roost-deploy relay <uploaded-binary>`; and
2. the relay configuration, through the steps defined in the workflow itself.

Neither step is allowed to print secret material: the configuration is only ever
written to `$RUNNER_TEMP` (mode 0600), uploaded over SSH, installed on the host,
and deleted locally in an `always()` step.

## Host assumptions

The workflow is intentionally explicit about the host contract. Override the
paths with repository/environment variables when a host differs.

| Assumption | Default | Override |
| --- | --- | --- |
| Production configuration path | `/opt/roost-relay/configs/roost.yaml` | `vars.RELAY_CONFIG_PATH` |
| systemd unit | `roost-relay` (`systemctl restart`) | `vars.RELAY_SERVICE_NAME` |
| Health endpoint | `http://127.0.0.1:8788/healthz` (the shipped `server.listen`) | `vars.RELAY_HEALTH_URL` |
| Existing config | must already exist; the workflow refuses to create the first one | — |
| Sudo | `sudo -n` is passwordless for `test`, `cp`, `stat`, `install`, `systemctl restart` and the `roost-deploy` helper | — |
| Config file shape | a regular file; symlinks are replaced, not followed | — |
| Tools on the host | `bash`, `curl`, GNU `stat`-compatible `stat -c '%U %G %a'`, GNU `install` | — |
| Binary helper | `/usr/local/bin/roost-deploy relay <file>` already does binary backup, restart, health check and rollback | — |

The runner uses `bash`, `go`, `ssh`, `scp` and `printf`, all provided by
`ubuntu-latest`.

## Required secrets and variables

Secrets (production environment):

| Secret | Purpose |
| --- | --- |
| `DEPLOY_SSH_KEY` | SSH private key for the deploy user |
| `DEPLOY_KNOWN_HOSTS` | pinned host keys |
| `DEPLOY_HOST` | production host name |
| `DEPLOY_USER` | deploy user |
| `ROOST_RELAY_INTERNAL_SERVICE_TOKEN` | value substituted for `${ROOST_RELAY_INTERNAL_SERVICE_TOKEN}` in `configs/roost.yaml` |

The configuration secret is deliberately separate from the `secret://env/...`
references in the file: those are resolved by the relay process at runtime from
its own environment, while the internal service token is a plain configuration
field that has to be rendered before install. The relay service environment must
therefore already provide the referenced keys, at least `FYT_API_KEY` and
`DEEPSEEK_API_KEY`, plus the storage and platform secrets used by the process.

Optional repository/environment variables: `RELAY_CONFIG_PATH`,
`RELAY_SERVICE_NAME`, `RELAY_HEALTH_URL` (see the table above).

## What the config step does

1. `deploy/configcheck` renders the single `${ROOST_RELAY_INTERNAL_SERVICE_TOKEN}`
   placeholder from the environment and validates the rendered file with
   `internal/config` — the same strict parser the relay uses. Malformed YAML,
   unknown keys and invalid prices fail on the runner, before any host is
   touched.
2. The rendered file is uploaded to `/tmp/roost.yaml-<sha>` with mode 0600.
3. On the host, the current file is copied to
   `<config>.bak-<UTC timestamp>-<sha>` (preserving owner, group and mode).
   The new file is installed with the **same** owner/group/mode as the old file,
   so it does not silently change the service user's read access.
4. `systemctl restart <service>` runs, then `/healthz` is polled for up to 30
   seconds.
5. Any failure after the backup (install, restart, health) triggers a rollback:
   the backup is copied back, the service is restarted again, and the job fails.
   Backups are retained for manual recovery; they are not pruned automatically.
6. The uploaded `/tmp/roost.yaml-<sha>` is removed on success. The backup is
   kept.

The binary is installed first (with its own helper-managed rollback), then the
configuration. The two installs are **not** one atomic transaction: if the
config step fails, the config rolls back but the newly installed binary stays.
Check the deploy logs and rerun the workflow after fixing the config.

## Manual rollback

```sh
ls -1 /opt/roost-relay/configs/roost.yaml.bak-*
sudo install -m 600 -o root -g root \
  /opt/roost-relay/configs/roost.yaml.bak-<timestamp>-<sha> \
  /opt/roost-relay/configs/roost.yaml
sudo systemctl restart roost-relay
curl -fsS http://127.0.0.1:8788/healthz
```

Use the owner/group/mode of the current file instead of `root:root` when the
service runs as a dedicated user.

## Local validation

The tracked file keeps the placeholder, so it can be parsed without secrets:

```sh
go run ./deploy/configcheck -config configs/roost.yaml
```

To exercise the rendered path locally:

```sh
ROOST_RELAY_INTERNAL_SERVICE_TOKEN=local-test-value \
  go run ./deploy/configcheck \
    -config configs/roost.yaml \
    -render-env ROOST_RELAY_INTERNAL_SERVICE_TOKEN \
    -out /tmp/roost-rendered.yaml
rm -f /tmp/roost-rendered.yaml
```

`configcheck` validates structure and prices, not runtime reachability: the
restart/health/rollback sequence is still the check for secrets, the platform
and the database.

## Observability

Alert rules and the `usage_events` freshness exporter live in
[`deploy/alerts/`](alerts/README.md). They are documentation/configuration
artifacts only; the workflow does not apply them.
