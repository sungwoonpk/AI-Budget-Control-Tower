#!/usr/bin/env bash
# Checks the running compose stack the way a person would use it: asks for an email link, reads it from the mail
# catcher, signs in, and signs in again through single sign-on at Keycloak. Exits non-zero at the first thing wrong.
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

echo "4. single sign-on through Keycloak"
: >"$JAR"
start=$(curl -s -o /dev/null -w '%{redirect_url}' -c "$JAR" -b "$JAR" "$BASE/auth/oidc/start")
[ -n "$start" ] || fail "no redirect to the identity provider"
action=$(curl -fsSL -c "$JAR" -b "$JAR" "$start" | grep -o 'action="[^"]*"' | head -1 | sed 's/action="//;s/"$//;s/&amp;/\&/g')
[ -n "$action" ] || fail "no Keycloak login form"
callback=$(curl -s -o /dev/null -w '%{redirect_url}' -c "$JAR" -b "$JAR" -X POST "$action" \
  --data-urlencode "username=ibrahim.chen" --data-urlencode "password=demo" --data-urlencode "credentialId=")
code=$(curl -s -o /dev/null -w '%{http_code}' -c "$JAR" -b "$JAR" "$callback")
[ "$code" = 303 ] || fail "the callback answered $code"
body=$(curl -fsS -b "$JAR" "$BASE/api/v1/me")
echo "$body" | grep -q '"method":"oidc"' || fail "the session is not an SSO session"
echo "$body" | grep -q '"role":"manager"' || fail "ibrahim.chen should be a manager"

echo "all good"
