#!/usr/bin/env sh
#
# Settle renewal charges held charge_pending, log all output, and mail a failed run.
# Run daily from cron. Logs are kept in /tmp for 6 months.
#
# Usage: reconcile_pending.sh [args...]
#
# All arguments are forwarded to `orders billing reconcile-pending`. It shares one
# lock with billing.sh, so it never settles a payment while a billing run is
# still charging.
#
# Required env: SENDGRID_API_KEY

set +e
set -x

BASE_DIR="/"
TIMESTAMP="$(date '+%Y%m%d%H%M%S')"
LOG_FILE="/tmp/reconcile_pending_$TIMESTAMP.log"

cleanup() {
  find /tmp -name "reconcile_pending_*.log" -type f -mtime +180 -exec rm -f {} \;
  rm -f "${PAYLOAD_FILE}"
}

cd ${BASE_DIR} &&
  flock /tmp/billing.lock ./orders billing reconcile-pending "$@" >>"${LOG_FILE}" 2>&1

EXIT_CODE=$?

# Daily, so mail only a failed run; held and stranded orders alert via Sentry.
if [ "$EXIT_CODE" = "0" ]; then
  cleanup
  exit 0
fi
SUBJECT="ERROR: VH orders - reconcile pending charges (exit $EXIT_CODE)"

# Build JSON body in a file to avoid "Argument list too long" when log is large
PAYLOAD_FILE="/tmp/reconcile_pending_payload_$$.json"
{
  printf '{"personalizations":[{"to":[{"email":"edoshor@gmail.com"}]}],"from":{"email":"vh-srv-orders@kli.one"},"subject":"%s","content":[{"type":"text/html","value":"Hey,<br>Please see attached log file."}],"attachments":[{"content":"' "$SUBJECT"
  base64 -w 0 "${LOG_FILE}" 2>/dev/null || base64 < "${LOG_FILE}" | tr -d '\n'
  printf '","type":"text/plain","filename":"reconcile_pending.log"}]}\n'
} > "${PAYLOAD_FILE}"

set +x # keep the API key out of the cron output
curl --request POST \
  --url https://api.sendgrid.com/v3/mail/send \
  --header "authorization: Bearer ${SENDGRID_API_KEY}" \
  --header 'Content-Type: application/json' \
  --data @"${PAYLOAD_FILE}"

cleanup
exit $EXIT_CODE
