#!/bin/bash
# Usage: do-token.sh
# Mints an Apple Music media-user-token from the Apple IDs in .env and writes it to
# bot/state/media-user-token, which the bot re-reads on its own (no restart needed).
# Containerized like the login helper: the host needs only Docker, and credentials
# come from the read-only .env mount, never argv. Safe to re-run any time; an
# existing token is only replaced when a new one is obtained.
set -euo pipefail
KAREN="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
mkdir -p "$KAREN/bot/state"
docker build -q -t karen-token:local "$KAREN/token" >/dev/null

INTERACTIVE=0
if [ -t 0 ]; then
  INTERACTIVE=1
fi
CID="$(docker create -i -e "INTERACTIVE=$INTERACTIVE" karen-token:local)"
docker cp "$KAREN/.env" "$CID:/app/.env"
docker cp "$KAREN/.env" "$CID:/run/secrets/karen.env" 2>/dev/null || true
STATUS=0
docker start -a -i "$CID" || STATUS=$?
if [ "$STATUS" -eq 0 ]; then
  docker cp "$CID:/out/media-user-token" "$KAREN/bot/state/media-user-token" 2>/dev/null || true
fi
docker rm -f "$CID" >/dev/null 2>&1 || true
exit "$STATUS"
