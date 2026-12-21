#!/bin/sh
# Starts a Bordo service with its secrets resolved by Varlock from Infisical, or from the local
# encrypted store (SECRETS_BACKEND=local, the default for new installs; see "Local backend" below).
#
#   ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/bordo-entrypoint"]   CMD ["<the service>", ...]
#
# Inputs (all non-secret, set by Compose from bordo.conf):
#   INFISICAL_SITE_URL      https://app.infisical.com, a self-hosted https URL, or http://localhost
#   INFISICAL_PROJECT_ID, INFISICAL_ENVIRONMENT, INFISICAL_CLIENT_ID
#   BORDO_SCHEMA            schema template (default /etc/bordo/service.env.schema)
# The one secret, the machine identity's client secret, is read by the schema from
# /run/secrets/infisical_client_secret; this script only checks that the file exists and is not empty.
#
# The four values are copied into the schema text, so each must match a strict allow-list first: a
# value with a slash, quote, semicolon, $ or newline is rejected rather than escaped. Nothing secret
# is placed in argv, in the rendered file or in any message.
set -eu

fail() {
  echo "bordo-entrypoint: $*" >&2
  exit 1
}

# valid VALUE REGEX: no control characters or newlines (grep matches line by line, so a second line
# would otherwise slip through), then the allow-list.
valid() {
  case $1 in
    *'
'* | *"$(printf '\r')"*) return 1 ;;
  esac
  [ -n "$1" ] && printf '%s\n' "$1" | LC_ALL=C grep -Eq "$2"
}

# Local backend: no Infisical, no Varlock. bordo-secrets-env opens the encrypted store with the master
# key file (both mounted by Compose as file secrets), exports only the variables this service's schema
# lists, and execs the service. It fails closed: a missing store, key or required secret stops start-up.
#   BORDO_VAULT_FILE      default /run/secrets/bordo_vault
#   BORDO_VAULT_KEY_FILE  default /run/secrets/bordo_vault_key
# An install with Infisical settings but no SECRETS_BACKEND keeps using Infisical.
BACKEND=${SECRETS_BACKEND:-}
if [ -z "$BACKEND" ]; then
  if [ -n "${INFISICAL_PROJECT_ID:-}" ]; then BACKEND=infisical; else BACKEND=local; fi
fi
case $BACKEND in
  local)
    [ "$#" -gt 0 ] || fail "no command given"
    command -v bordo-secrets-env >/dev/null 2>&1 || fail "bordo-secrets-env is missing from this image; update the image"
    exec bordo-secrets-env \
      --schema "${BORDO_SCHEMA:-/etc/bordo/service.env.schema}" \
      --store "${BORDO_VAULT_FILE:-/run/secrets/bordo_vault}" \
      --key "${BORDO_VAULT_KEY_FILE:-/run/secrets/bordo_vault_key}" \
      -- "$@"
    ;;
  infisical) ;;
  *) fail "SECRETS_BACKEND must be local or infisical" ;;
esac

SITE_URL=${INFISICAL_SITE_URL:-https://app.infisical.com}
PROJECT_ID=${INFISICAL_PROJECT_ID:-}
ENVIRONMENT=${INFISICAL_ENVIRONMENT:-prod}
CLIENT_ID=${INFISICAL_CLIENT_ID:-}
SCHEMA=${BORDO_SCHEMA:-/etc/bordo/service.env.schema}
SECRET_FILE=${BORDO_SECRET_FILE:-/run/secrets/infisical_client_secret}

[ -n "$PROJECT_ID" ] || fail "INFISICAL_PROJECT_ID is not set; run 'bordo secrets init'"
[ -n "$CLIENT_ID" ] || fail "INFISICAL_CLIENT_ID is not set; run 'bordo secrets init'"

valid "$SITE_URL" '^(https://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?|http://(localhost|127\.0\.0\.1)(:[0-9]{1,5})?)$' ||
  fail "INFISICAL_SITE_URL must be an https URL (http is only allowed for localhost)"
valid "$PROJECT_ID" '^[A-Za-z0-9_-]{1,64}$' || fail "INFISICAL_PROJECT_ID has characters that are not allowed"
valid "$ENVIRONMENT" '^[a-z0-9][a-z0-9_-]{0,31}$' || fail "INFISICAL_ENVIRONMENT must be a slug such as prod"
valid "$CLIENT_ID" '^[A-Za-z0-9_-]{1,64}$' || fail "INFISICAL_CLIENT_ID has characters that are not allowed"

# Fail closed: without the credential every secret lookup would fail anyway, and a service must not
# start half-configured.
[ -r "$SECRET_FILE" ] || fail "the Infisical client secret file is missing ($SECRET_FILE); see docs/guides/secrets.md"
[ -s "$SECRET_FILE" ] || fail "the Infisical client secret file is empty ($SECRET_FILE)"
[ -r "$SCHEMA" ] || fail "schema not found: $SCHEMA"

umask 077
rendered=$(mktemp "${TMPDIR:-/tmp}/bordo-schema.XXXXXX") || fail "cannot create a temporary file"
sed \
  -e "s|__PROJECT_ID__|$PROJECT_ID|g" \
  -e "s|__ENVIRONMENT__|$ENVIRONMENT|g" \
  -e "s|__CLIENT_ID__|$CLIENT_ID|g" \
  -e "s|__SITE_URL__|$SITE_URL|g" \
  "$SCHEMA" >"$rendered"
if grep -Eq '__(PROJECT_ID|ENVIRONMENT|CLIENT_ID|SITE_URL)__' "$rendered"; then
  fail "the schema still has unfilled placeholders"
fi

[ "$#" -gt 0 ] || fail "no command given"
exec varlock run -p "$rendered" -- "$@"
