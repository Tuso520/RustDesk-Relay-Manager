#!/bin/sh
# Official hbbs launcher for the Relay Manager image.
# The official relay list is independent of the plugin and doubles as the trusted fallback
# list used by the hook for validating manager answers.
set -eu
RELAY="${RELAY_SERVERS:-${RELAY:-}}"
if [ -z "$RELAY" ]; then
  echo "hbbs-entrypoint: RELAY_SERVERS is required (comma separated official relay list)" >&2
  exit 1
fi
set -- -r "$RELAY"
if [ "${ENCRYPTED_ONLY:-0}" = "1" ]; then
  set -- "$@" -k _
fi
exec /usr/local/bin/hbbs "$@"
