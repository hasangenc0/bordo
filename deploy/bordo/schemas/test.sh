#!/bin/sh
# Validates every schema in this directory with the real Varlock and a STUB provider (no Infisical, no
# plugin, no network). Set VARLOCK to the varlock binary; the test is skipped (exit 0, loudly) only when
# VARLOCK=skip, so CI cannot pass by accident.
#   VARLOCK=/path/to/varlock sh deploy/bordo/schemas/test.sh
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
VARLOCK=${VARLOCK:-$(command -v varlock || true)}
if [ "$VARLOCK" = skip ]; then echo "schema tests SKIPPED (VARLOCK=skip)"; exit 0; fi
[ -n "$VARLOCK" ] && [ -x "$VARLOCK" ] || { echo "set VARLOCK to a varlock binary (1.25.0), or VARLOCK=skip" >&2; exit 2; }
exec python3 "$HERE/test_schemas.py" "$VARLOCK" "$HERE"
