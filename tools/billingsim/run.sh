#!/usr/bin/env bash
# Runs one orders command, built by build.sh, against a LOCAL copy of the
# orders DB with every external service replaced by fakeext. See README.md.
#
#   tools/billingsim/run.sh <binary> <db-name> <run-name> [fakeext flags] -- <orders args>
#
#   e.g. tools/billingsim/run.sh sim-out/orders-new after new -- billing start --month 12 --year 2026
#
# Writes sim-out/<run-name>.log (orders) and sim-out/<run-name>.calls.jsonl
# (every call the fake got). Environment, all optional:
#   SIM_PGPORT (55442) SIM_PGUSER (postgres) SIM_PGPASSWORD (pg)  -- host is always localhost
#   SIM_NATS_URL (nats://localhost:4222)  -- must be on this machine
#   SIM_FAKE_ADDR (127.0.0.1:18990)  -- must match the URL build.sh used
#   SIM_OUT (sim-out)
set -euo pipefail

if [ $# -lt 4 ]; then
  sed -n '2,15p' "$0" >&2
  exit 2
fi
binary=$1 db=$2 name=$3
shift 3
fake_flags=()
while [ $# -gt 0 ] && [ "$1" != "--" ]; do
  fake_flags+=("$1")
  shift
done
if [ $# -eq 0 ]; then
  echo "missing -- before the orders arguments" >&2
  exit 2
fi
shift

fake_addr=${SIM_FAKE_ADDR:-127.0.0.1:18990}
fake_url="http://$fake_addr"
nats_url=${SIM_NATS_URL:-nats://localhost:4222}
out=${SIM_OUT:-sim-out}

# --- guards: nothing below may reach anything but this machine -------------
if [ ! -x "$binary" ]; then
  echo "no executable at $binary: build it with build.sh" >&2
  exit 2
fi
binary="$(cd "$(dirname "$binary")" && pwd)/$(basename "$binary")"
if grep -a -q 'kbb1\.com' "$binary"; then
  echo "REFUSING: $binary names a kbb1.com host and would charge real cards; build it with build.sh" >&2
  exit 1
fi
nats_host=${nats_url#*://}
nats_host=${nats_host##*@}
nats_host=${nats_host%%[:/]*}
case "$nats_host" in
  localhost|127.0.0.1) ;;
  *) echo "REFUSING: NATS at $nats_host is not on this machine" >&2; exit 1 ;;
esac
case "$fake_addr" in
  127.0.0.1:*|localhost:*) ;;
  *) echo "REFUSING: SIM_FAKE_ADDR=$fake_addr is not loopback" >&2; exit 1 ;;
esac
if curl -s -o /dev/null --max-time 1 "$fake_url/v1/profiles"; then
  echo "something already listens on $fake_addr: stop it first" >&2
  exit 1
fi

# --- fake -------------------------------------------------------------------
repo=$(git rev-parse --show-toplevel)
mkdir -p "$out"
out=$(cd "$out" && pwd)
go build -o "$out/fakeext" "$repo/tools/billingsim/fakeext"
"$out/fakeext" -addr "$fake_addr" -log "$out/$name.calls.jsonl" ${fake_flags[@]+"${fake_flags[@]}"} >"$out/$name.fakeext.log" 2>&1 &
fake_pid=$!
trap 'kill "$fake_pid" 2>/dev/null || true' EXIT
for _ in $(seq 50); do
  curl -s -o /dev/null --max-time 1 "$fake_url/v1/profiles" && break
  sleep 0.1
done

# --- orders -----------------------------------------------------------------
# An empty working directory, so godotenv finds no .env to load, and env -i,
# so nothing from this shell (a production DB_* or NATS_URL) leaks in.
rundir="$out/$name.cwd"
rm -rf "$rundir"
mkdir -p "$rundir"
set +e
(
  cd "$rundir" &&
  env -i PATH="$PATH" HOME="$HOME" \
    APP_ENV=sim APP_MODE=sim SENTRY_DSN= \
    PGHOST=localhost PGPORT="${SIM_PGPORT:-55442}" PGUSER="${SIM_PGUSER:-postgres}" \
    PGPASSWORD="${SIM_PGPASSWORD:-pg}" PGDATABASE="$db" PGSSLMODE=disable \
    NATS_URL="$nats_url" \
    KEYCLOAK_SERVER_URL="$fake_url" KEYCLOAK_REALM=main KEYCLOAK_CLIENT_ID=sim KEYCLOAK_CLIENT_SECRET=sim \
    PROFILE_SERVICE_URL="$fake_url" ACCOUNTING_SERVICE_URL="$fake_url" QUICKBOOKS_COMPANY_ID=sim \
    PRIORITY_BASE_URL="$fake_url/priority/" PRIORITY_USERNAME=sim PRIORITY_PASSWORD=sim \
    EVENTS_SERVICE_URL="$fake_url" \
    "$binary" "$@"
) >"$out/$name.log" 2>&1
status=$?
set -e
rmdir "$rundir" 2>/dev/null || true
echo "$name: exit $status, log $out/$name.log, calls $out/$name.calls.jsonl"
exit $status
