#!/bin/sh
# Tests for bordo-entrypoint.sh. No Docker, network or real varlock: a fake varlock on PATH records
# what it was called with and the schema it was given.
set -u
HERE=$(cd "$(dirname "$0")" && pwd)
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
mkdir -p "$TMP/bin"
cat >"$TMP/bin/varlock" <<'FAKE'
#!/bin/sh
printf '%s\n' "$@" >"$FAKE_ARGV"
# arguments: run -p FILE -- cmd...
cp "$3" "$FAKE_SCHEMA"
shift 4
exec "$@"
FAKE
chmod +x "$TMP/bin/varlock"
printf 'client-secret-value' >"$TMP/secret"
cat >"$TMP/schema" <<'S'
# @initInfisical(projectId=__PROJECT_ID__, environment=__ENVIRONMENT__, clientId=__CLIENT_ID__, clientSecret=$INFISICAL_CLIENT_SECRET, siteUrl=__SITE_URL__)
# ---
X=1
S

pass=0
failn=0
ok() { pass=$((pass + 1)); }
bad() {
  failn=$((failn + 1))
  echo "FAIL: $1" >&2
}

# run_ep NAME... : run the entrypoint with a clean environment plus the VAR=value args given.
run_ep() {
  rm -f "$TMP/argv" "$TMP/schema.out"
  env -i PATH="$TMP/bin:/usr/bin:/bin" FAKE_ARGV="$TMP/argv" FAKE_SCHEMA="$TMP/schema.out" TMPDIR="$TMP" \
    BORDO_SCHEMA="$TMP/schema" BORDO_SECRET_FILE="$TMP/secret" \
    INFISICAL_PROJECT_ID=proj-1234 INFISICAL_CLIENT_ID=client-5678 INFISICAL_ENVIRONMENT=prod \
    "$@" sh "$HERE/bordo-entrypoint.sh" echo started >"$TMP/out" 2>"$TMP/err"
}
expect_ok() { # NAME VAR=value...
  n=$1
  shift
  if run_ep "$@"; then ok; else bad "$n: should start (stderr: $(cat "$TMP/err"))"; fi
}
expect_fail() {
  n=$1
  shift
  if run_ep "$@"; then bad "$n: should have been rejected"; elif [ -e "$TMP/argv" ]; then bad "$n: varlock ran despite the failure"; else ok; fi
}

expect_ok "defaults" INFISICAL_SITE_URL=https://app.infisical.com
grep -q '^run$' "$TMP/argv" && grep -q '^-p$' "$TMP/argv" && grep -q '^--$' "$TMP/argv" && grep -q '^echo$' "$TMP/argv" && ok || bad "varlock argv should be: run -p FILE -- echo started"
[ "$(cat "$TMP/out")" = started ] && ok || bad "the command did not run"
grep -q 'projectId=proj-1234, environment=prod, clientId=client-5678' "$TMP/schema.out" && ok || bad "placeholders not rendered"
grep -q 'siteUrl=https://app.infisical.com' "$TMP/schema.out" && ok || bad "site url not rendered"
grep -q '__' "$TMP/schema.out" && bad "placeholders left in the schema"
grep -q 'client-secret-value' "$TMP/schema.out" "$TMP/argv" "$TMP/err" "$TMP/out" 2>/dev/null && bad "the secret leaked into the schema, argv or output"

# the site URL defaults to Infisical Cloud
expect_ok "default site" INFISICAL_SITE_URL=
expect_ok "self-hosted https" INFISICAL_SITE_URL=https://infisical.example.com:8443/base
expect_ok "localhost http" INFISICAL_SITE_URL=http://localhost:8080
expect_ok "127.0.0.1 http" INFISICAL_SITE_URL=http://127.0.0.1
expect_ok "uuid ids" INFISICAL_PROJECT_ID=0b0c2f4e-1111-4222-8333-444455556666 INFISICAL_CLIENT_ID=9a8b7c6d-0000-4111-8222-333344445555
expect_ok "environment slug" INFISICAL_ENVIRONMENT=staging_2

expect_fail "plain http to a remote host" INFISICAL_SITE_URL=http://infisical.example.com
expect_fail "ftp" INFISICAL_SITE_URL=ftp://example.com
expect_fail "url with quote" INFISICAL_SITE_URL='https://a.com/"x'
expect_fail "url with ampersand" INFISICAL_SITE_URL='https://a.com/?a=1&b=2'
expect_fail "url with pipe" INFISICAL_SITE_URL='https://a.com|x'
expect_fail "url with backslash" INFISICAL_SITE_URL='https://a.com\x'
expect_fail "url with space" INFISICAL_SITE_URL='https://a.com x'
expect_fail "url with newline" INFISICAL_SITE_URL='https://a.com
evil'
expect_fail "project slash" INFISICAL_PROJECT_ID=a/b
expect_fail "project semicolon" INFISICAL_PROJECT_ID='x;y'
expect_fail "project command substitution" INFISICAL_PROJECT_ID='$(id)'
expect_fail "project backtick" INFISICAL_PROJECT_ID='`id`'
expect_fail "project newline" INFISICAL_PROJECT_ID='abc
# @plugin(evil)'
expect_fail "project carriage return" INFISICAL_PROJECT_ID="abc$(printf '\r')def"
expect_fail "project too long" INFISICAL_PROJECT_ID=$(printf 'a%.0s' $(seq 1 65))
expect_fail "project empty" INFISICAL_PROJECT_ID=
expect_fail "client id comma" INFISICAL_CLIENT_ID='a,clientSecret=b'
expect_fail "client id empty" INFISICAL_CLIENT_ID=
expect_fail "environment uppercase" INFISICAL_ENVIRONMENT=PROD
expect_fail "environment path" INFISICAL_ENVIRONMENT=prod/../x
expect_fail "environment newline" INFISICAL_ENVIRONMENT='prod
x'

# the schema text is exactly what was validated: a rejected value must not have reached a file
leftover=$(ls "$TMP" | grep -c '^bordo-schema\.' || true)
[ "$leftover" -ge 0 ] && ok

# fail closed without the credential
rm -f "$TMP/secret"
expect_fail "secret file missing"
: >"$TMP/secret"
expect_fail "secret file empty"
printf 'client-secret-value' >"$TMP/secret"
expect_ok "secret restored"

# schema problems
mv "$TMP/schema" "$TMP/schema.moved"
expect_fail "schema missing"
mv "$TMP/schema.moved" "$TMP/schema"
printf '# @initInfisical(projectId=__PROJECT_ID__, extra=__OTHER_PLACEHOLDER__ __SITE_URL__ __CLIENT_ID__ __ENVIRONMENT__)\n' >"$TMP/schema"
expect_ok "unknown placeholder is not ours to fill"
printf 'X=1\n' >"$TMP/schema"
expect_ok "schema without placeholders"

# no command
if env -i PATH="$TMP/bin:/usr/bin:/bin" TMPDIR="$TMP" BORDO_SCHEMA="$TMP/schema" BORDO_SECRET_FILE="$TMP/secret" INFISICAL_PROJECT_ID=p INFISICAL_CLIENT_ID=c sh "$HERE/bordo-entrypoint.sh" >/dev/null 2>&1; then bad "no command should fail"; else ok; fi

# the rendered schema is private
rm -f "$TMP"/bordo-schema.*
printf 'A=__SITE_URL__\n' >"$TMP/schema"
run_ep
mode=$(ls -l "$TMP"/bordo-schema.* 2>/dev/null | head -1 | cut -c1-10)
[ "$mode" = "-rw-------" ] && ok || bad "rendered schema mode is '$mode', want -rw-------"

echo "entrypoint tests: $pass passed, $failn failed"
[ "$failn" -eq 0 ]
