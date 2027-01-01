#!/usr/bin/env bash
set -euo pipefail

BASE_URL="${1:-http://localhost:8080}"
echo "==> SnipScale Verification & Rate-Limit Demo against ${BASE_URL}"

echo ""
echo "1. Health & Readiness"
curl -sS "${BASE_URL}/healthz"; echo ""
curl -sS "${BASE_URL}/readyz"; echo ""

echo ""
echo "2. Create a Feistel+Base62 short link"
CREATED=$(curl -sS -X POST "${BASE_URL}/api/v1/links" \
  -H "Content-Type: application/json" \
  -d '{"url":"https://go.dev/doc/","expires_in":"24h"}')
echo "${CREATED}"
CODE=$(echo "${CREATED}" | sed -n 's/.*"short_code":"\([^"]*\)".*/\1/p')

echo ""
echo "3. Check Redis Cache HIT on redirect"
curl -sS -D - -o /dev/null "${BASE_URL}/${CODE}" | grep -iE "^(HTTP/|location:|x-cache:|x-ratelimit-)"

echo ""
echo "4. Trigger Sliding-Window Rate Limiter (15 rapid requests against 10 req / 15s burst_probe)"
ALLOWED=0
BLOCKED=0
for i in $(seq 1 15); do
  STATUS=$(curl -sS -o /dev/null -w "%{http_code}" -X POST "${BASE_URL}/api/v1/ratelimit/probe" -H "X-Demo-Client: cli-demo")
  printf "  req #%02d -> HTTP %s\n" "${i}" "${STATUS}"
  if [ "${STATUS}" = "200" ]; then ALLOWED=$((ALLOWED + 1)); fi
  if [ "${STATUS}" = "429" ]; then BLOCKED=$((BLOCKED + 1)); fi
done
echo "Summary: ${ALLOWED} allowed (200), ${BLOCKED} throttled (429)"
curl -sS -X POST "${BASE_URL}/api/v1/ratelimit/reset" -H "X-Demo-Client: cli-demo" >/dev/null
echo ""
echo "5. Done. Inspect live metrics at ${BASE_URL}/metrics"
