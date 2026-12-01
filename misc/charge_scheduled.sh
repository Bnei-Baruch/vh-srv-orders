#!/usr/bin/env sh
#
# Charge pay-at-course-end orders whose day has come, log all output, and mail a failed run.
# Run daily from cron. Logs are kept in /tmp for 6 months.
#
# Usage: charge_scheduled.sh [args...]
#
# All arguments are forwarded to `orders billing charge-scheduled`. A second run
# while one is going fails on the lock instead of charging the same orders twice.
#
# Required env: SENDGRID_API_KEY

set +e
set -x

BASE_DIR="/"
TIMESTAMP="$(date '+%Y%m%d%H%M%S')"
LOG_FILE="/tmp/charge_scheduled_$TIMESTAMP.log"

cleanup() {
  find /tmp -name "charge_scheduled_*.log" -type f -mtime +180 -exec rm -f {} \;
  rm -f "${PAYLOAD_FILE}"
}

cd ${BASE_DIR} &&
  flock -n /tmp/charge_scheduled.lock ./orders billing charge-scheduled "$@" >>"${LOG_FILE}" 2>&1

EXIT_CODE=$?

# Daily, so mail only a failed run; declines are in the log and the orders.
if [ "$EXIT_CODE" = "0" ]; then
  cleanup
  exit 0
fi
SUBJECT="ERROR: VH orders - scheduled charges (exit $EXIT_CODE)"

# Build JSON body in a file to avoid "Argument list too long" when log is large
PAYLOAD_FILE="/tmp/charge_scheduled_payload_$$.json"
{
  printf '{"personalizations":[{"to":[{"email":"edoshor@gmail.com"}]}],"from":{"email":"vh-srv-orders@kli.one"},"subject":"%s","content":[{"type":"text/html","value":"Hey,<br>Please see attached log file."}],"attachments":[{"content":"' "$SUBJECT"
  base64 -w 0 "${LOG_FILE}" 2>/dev/null || base64 < "${LOG_FILE}" | tr -d '\n'
  printf '","type":"text/plain","filename":"charge_scheduled.log"}]}\n'
} > "${PAYLOAD_FILE}"
trap 'rm -f "${PAYLOAD_FILE}"' EXIT

set +x # keep the API key out of the cron output
curl --request POST \
  --url https://api.sendgrid.com/v3/mail/send \
  --header "authorization: Bearer ${SENDGRID_API_KEY}" \
  --header 'Content-Type: application/json' \
  --data @"${PAYLOAD_FILE}"

cleanup
exit $EXIT_CODE
