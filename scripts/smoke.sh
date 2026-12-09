#!/usr/bin/env bash
# Checks the running compose stack the way a person would use it: asks for an email link, reads it from the mail
# catcher, signs in, signs in again through single sign-on at Keycloak, and sends telemetry to the receiver. Exits
# non-zero at the first thing wrong.
set -euo pipefail

BASE=${TOWER_URL:-http://localhost:8080}
MAIL=${MAILPIT_URL:-http://localhost:8025}
JAR=$(mktemp)
trap 'rm -f "$JAR"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

echo "1. the server is ready"
curl -fsS "$BASE/readyz" | grep -q ready || fail "readyz"

echo "2. an email link signs in"
curl -fsS -X POST "$BASE/auth/email" -H 'Content-Type: application/json' -d '{"email":"aisha.kim@kestrel.example"}' >/dev/null
link=""
for _ in $(seq 1 20); do
  id=$(curl -fsS "$MAIL/api/v1/messages" | python3 -c 'import json,sys; m=json.load(sys.stdin)["messages"]; print(m[0]["ID"] if m else "")')
  if [ -n "$id" ]; then
    link=$(curl -fsS "$MAIL/api/v1/message/$id" | python3 -c 'import json,re,sys; print(re.search(r"http\S+/auth/email/confirm\?token=\S+", json.load(sys.stdin)["Text"]).group(0))')
    break
  fi
  sleep 1
done
[ -n "$link" ] || fail "no email arrived"
page=$(curl -fsS -c "$JAR" -b "$JAR" "$link")
token=$(echo "$page" | grep -o 'name="token" value="[^"]*"' | cut -d'"' -f4)
confirm=$(echo "$page" | grep -o 'name="confirm" value="[^"]*"' | cut -d'"' -f4)
code=$(curl -s -o /dev/null -w '%{http_code}' -c "$JAR" -b "$JAR" -X POST "$BASE/auth/email/verify" \
  --data-urlencode "token=$token" --data-urlencode "confirm=$confirm")
[ "$code" = 303 ] || fail "verify answered $code"
curl -fsS -b "$JAR" "$BASE/api/v1/me" | grep -q '"email":"aisha.kim@kestrel.example"' || fail "me is not Aisha"

echo "3. a used link does not work twice"
page=$(curl -fsS -c "$JAR" -b "$JAR" "$link")
token=$(echo "$page" | grep -o 'name="token" value="[^"]*"' | cut -d'"' -f4)
confirm=$(echo "$page" | grep -o 'name="confirm" value="[^"]*"' | cut -d'"' -f4)
code=$(curl -s -o /dev/null -w '%{http_code}' -c "$JAR" -b "$JAR" -X POST "$BASE/auth/email/verify" \
  --data-urlencode "token=$token" --data-urlencode "confirm=$confirm")
[ "$code" = 400 ] || fail "a used link answered $code, want 400"

# Signs in through Keycloak as the given demo user; leaves the session in $JAR.
sso_login() {
  : >"$JAR"
  start=$(curl -s -o /dev/null -w '%{redirect_url}' -c "$JAR" -b "$JAR" "$BASE/auth/oidc/start")
  [ -n "$start" ] || fail "no redirect to the identity provider"
  action=$(curl -fsSL -c "$JAR" -b "$JAR" "$start" | grep -o 'action="[^"]*"' | head -1 | sed 's/action="//;s/"$//;s/&amp;/\&/g')
  [ -n "$action" ] || fail "no Keycloak login form"
  callback=$(curl -s -o /dev/null -w '%{redirect_url}' -c "$JAR" -b "$JAR" -X POST "$action" \
    --data-urlencode "username=$1" --data-urlencode "password=demo" --data-urlencode "credentialId=")
  code=$(curl -s -o /dev/null -w '%{http_code}' -c "$JAR" -b "$JAR" "$callback")
  [ "$code" = 303 ] || fail "the callback answered $code"
}

echo "4. single sign-on through Keycloak"
sso_login ibrahim.chen
body=$(curl -fsS -b "$JAR" "$BASE/api/v1/me")
echo "$body" | grep -q '"method":"oidc"' || fail "the session is not an SSO session"
echo "$body" | grep -q '"role":"manager"' || fail "ibrahim.chen should be a manager"

echo "5. a manager cannot see how telemetry is collected"
code=$(curl -s -o /dev/null -w '%{http_code}' -b "$JAR" "$BASE/api/v1/sources")
[ "$code" = 403 ] || fail "a manager got $code from /api/v1/sources, want 403"

echo "6. telemetry from an unknown person reaches the unmatched queue"
OTLP=${TOWER_OTLP_URL:-http://localhost:4318}
sso_login diego.weber
csrf=$(curl -fsS -b "$JAR" "$BASE/api/v1/me" | python3 -c 'import json,sys; print(json.load(sys.stdin)["csrf_token"])')
created=$(curl -fsS -b "$JAR" -X POST "$BASE/api/v1/sources" -H "X-CSRF-Token: $csrf" -H 'Content-Type: application/json' \
  -d '{"tool_id":"claude_code","name":"smoke test"}')
source_id=$(echo "$created" | python3 -c 'import json,sys; print(json.load(sys.stdin)["source"]["id"])')
source_token=$(echo "$created" | python3 -c 'import json,sys; print(json.load(sys.stdin)["token"])')
who="stranger-$(python3 -c 'import time; print(int(time.time()))')@example.test"
nanos=$(python3 -c 'import time; print(time.time_ns())')
export_body=$(cat <<JSON
{"resourceLogs":[{"scopeLogs":[{"logRecords":[{"timeUnixNano":"$nanos","body":{"stringValue":"claude_code.api_request"},"attributes":[
{"key":"user.email","value":{"stringValue":"$who"}},{"key":"session.id","value":{"stringValue":"smoke-$nanos"}},
{"key":"model","value":{"stringValue":"claude-haiku-5-5"}},{"key":"input_tokens","value":{"intValue":"100"}},
{"key":"output_tokens","value":{"intValue":"10"}}]}]}]}]}
JSON
)
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$OTLP/v1/logs" -H 'Content-Type: application/json' -d "$export_body")
[ "$code" = 401 ] || fail "the receiver answered $code without a token, want 401"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$OTLP/v1/logs" -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $source_token" -d "$export_body")
[ "$code" = 200 ] || fail "the receiver answered $code, want 200"
seen=""
for _ in $(seq 1 20); do
  if curl -fsS -b "$JAR" "$BASE/api/v1/identities/unmatched" | grep -q "email:$who"; then seen=yes; break; fi
  sleep 1
done
[ -n "$seen" ] || fail "$who never reached the unmatched queue"
curl -fsS -b "$JAR" "$BASE/api/v1/sources" | grep -q '"last_received_at":"' || fail "the source shows no delivery"
curl -fsS -o /dev/null -b "$JAR" -X POST "$BASE/api/v1/sources/$source_id/revoke" -H "X-CSRF-Token: $csrf" || fail "revoke"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$OTLP/v1/logs" -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $source_token" -d "$export_body")
[ "$code" = 401 ] || fail "a revoked token answered $code, want 401"

echo "all good"
