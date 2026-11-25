#!/bin/sh
# Write Prometheus textfile metrics for the freshness of the console's
# billing.usage_events table.
#
# Usage:
#   usage-events-freshness.sh [output.prom]
#
# Environment:
#   ROOST_USAGE_EVENTS_DSN   optional libpq connection string; when unset, psql
#                            uses PGHOST/PGDATABASE/PGUSER/~/.pgpass (preferred,
#                            because a DSN on the command line is visible in the
#                            process list).
#   PGSSLMODE                passed through to libpq, e.g. require or verify-full.
#
# The script atomically replaces the output file, so a failed query cannot leave
# stale ages behind. On failure it writes roost_usage_events_up 0 and exits 2;
# the Prometheus rule UsageEventsExporterDown pages on that condition.
#
# It never prints the connection string or row contents.
set -eu

OUT=${1:-/var/lib/node_exporter/textfile/roost_usage_events.prom}
OUT_DIR=$(dirname "$OUT")
TMP=$(mktemp "$OUT_DIR/.roost_usage_events.XXXXXX") || exit 1

cleanup() {
	rm -f "$TMP"
}
trap cleanup EXIT HUP INT TERM

# emit_up writes only the availability series. Dropping the age series on
# failure is intentional: an absent freshness metric is safer than a stale one.
emit_up() {
	cat >"$TMP" <<'EOF'
# HELP roost_usage_events_up 1 when the billing.usage_events freshness query succeeded.
# TYPE roost_usage_events_up gauge
roost_usage_events_up 0
EOF
	chmod 0644 "$TMP" 2>/dev/null || true
	mv "$TMP" "$OUT" || exit 1
	trap - EXIT HUP INT TERM
	exit 2
}

if ! command -v psql >/dev/null 2>&1; then
	echo "usage-events-freshness: psql is not installed" >&2
	emit_up
fi

query="SELECT
  COALESCE(EXTRACT(EPOCH FROM (now() - max(created_at))), 1e12),
  COALESCE(EXTRACT(EPOCH FROM max(created_at)), 0)
FROM billing.usage_events;"

if [ -n "${ROOST_USAGE_EVENTS_DSN:-}" ]; then
	if ! row=$(psql "$ROOST_USAGE_EVENTS_DSN" -X -q -A -t -v ON_ERROR_STOP=1 -c "$query" 2>/dev/null); then
		echo "usage-events-freshness: psql query failed" >&2
		emit_up
	fi
else
	if ! row=$(psql -X -q -A -t -v ON_ERROR_STOP=1 -c "$query" 2>/dev/null); then
		echo "usage-events-freshness: psql query failed" >&2
		emit_up
	fi
fi

# psql -A -t with a single-row aggregate returns "<age>|<timestamp>".
case "$row" in
*'|'*) ;;
*)
	echo "usage-events-freshness: unexpected query output" >&2
	emit_up
	;;
esac
age=${row%%|*}
timestamp=${row#*|}
case "$age" in
'' | *[!0-9.eE+-]*)
	echo "usage-events-freshness: unexpected age value" >&2
	emit_up
	;;
esac
case "$timestamp" in
'' | *[!0-9.eE+-]*)
	echo "usage-events-freshness: unexpected timestamp value" >&2
	emit_up
	;;
esac

cat >"$TMP" <<EOF
# HELP roost_usage_events_up 1 when the billing.usage_events freshness query succeeded.
# TYPE roost_usage_events_up gauge
roost_usage_events_up 1
# HELP roost_usage_events_age_seconds Seconds since the newest row in billing.usage_events (1e12 when the table is empty).
# TYPE roost_usage_events_age_seconds gauge
roost_usage_events_age_seconds $age
# HELP roost_usage_events_created_timestamp_seconds Unix timestamp of the newest row in billing.usage_events (0 when the table is empty).
# TYPE roost_usage_events_created_timestamp_seconds gauge
roost_usage_events_created_timestamp_seconds $timestamp
EOF

chmod 0644 "$TMP" 2>/dev/null || true
mv "$TMP" "$OUT"
trap - EXIT HUP INT TERM
