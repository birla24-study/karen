#!/bin/bash
# Bootstrap for wrapper-manager v2. One HTTP gateway owns all Apple accounts;
# Temari decrypts locally inside the Go bot. Re-run after changing the account
# list. Login is idempotent and supports an interactive 2FA prompt when needed.
set -euo pipefail

KAREN="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$KAREN"

if [[ -d .env ]]; then
  echo "ERROR: .env is a directory, not a file. Remove it with 'rm -rf .env' and create a valid .env." >&2
  exit 1
fi

if [[ ! -f .env ]]; then
  echo "ERROR: .env not found. Copy .env.example to .env and fill it in." >&2
  exit 1
fi

# Clean up stale file-as-directory collision if Docker ever created one
[[ -d bot/config.yaml ]] && rm -rf bot/config.yaml

# 1. Generate bot/config.yaml + docker-compose.override.yml from .env
./generate.sh

# Parse .env literally — do NOT `source` it (see note in generate.sh): a password
# containing $, backticks or \ would be expanded/mangled and break under `set -u`.
load_env() {
  local line key val
  while IFS= read -r line || [[ -n "$line" ]]; do
    line="${line%$'\r'}"
    line="${line#"${line%%[![:space:]]*}"}"
    [[ -z "$line" || "$line" == \#* || "$line" != *=* ]] && continue
    key="${line%%=*}"
    val="${line#*=}"
    key="${key%"${key##*[![:space:]]}"}"
    case "$val" in
      \"*\") val="${val#\"}"; val="${val%\"}" ;;
      \'*\') val="${val#\'}"; val="${val%\'}" ;;
    esac
    printf -v "$key" '%s' "$val"
    export "${key?}"
  done < .env
}
load_env

# Recount accounts (same logic as generate.sh) to drive the login loop.
N=0
while :; do
  next=$((N + 1)); id_var="APPLE_ID_${next}"
  [[ -n "${!id_var:-}" ]] && N=$next || break
done

# 2. Build the tiny stdlib-only HTTP login helper. The host needs no Python.
echo "Building login client image (karen-login:local) ..."
docker build -t karen-login:local ./login

# Compose must NOT auto-read our secrets .env for ${VAR} interpolation — a
# password containing $ triggers "variable is not set" warnings and needless
# parsing of secrets. Our compose files use literal values only.
DC=(docker compose --env-file /dev/null)

# 3. Build and boot the one multi-account manager. --remove-orphans removes the
# old karen-wm-N containers during the v3 migration but deliberately preserves
# their named volumes for rollback.
"${DC[@]}" build wrapper-manager
"${DC[@]}" up -d --remove-orphans wrapper-manager
./do-login.sh wait

# 4. Reconcile accounts removed from .env, then idempotently log in every current
# account. The local registry contains usernames only; credentials remain solely
# in .env. RELOGIN=1 logs current accounts out before signing them in again.
mkdir -p .logins
ACCOUNT_REGISTRY=".logins/v3-accounts.txt"
[[ -d "$ACCOUNT_REGISTRY" ]] && rm -rf "$ACCOUNT_REGISTRY"
if [[ -f "$ACCOUNT_REGISTRY" ]]; then
  while IFS= read -r old_id || [[ -n "$old_id" ]]; do
    [[ -z "$old_id" ]] && continue
    still_present=0
    for ((i = 1; i <= N; i++)); do
      id_var="APPLE_ID_${i}"
      [[ "${!id_var}" == "$old_id" ]] && still_present=1
    done
    if [[ "$still_present" -eq 0 ]]; then
      echo "=== Logging out removed account: $old_id ==="
      ./do-login.sh logout "$old_id"
    fi
  done < "$ACCOUNT_REGISTRY"
fi

REGISTRY_TMP="${ACCOUNT_REGISTRY}.tmp"
: > "$REGISTRY_TMP"
for ((i = 1; i <= N; i++)); do
  id_var="APPLE_ID_${i}"
  echo "=== Login Apple account $i/$N ==="
  ./do-login.sh login "$i"
  printf '%s\n' "${!id_var}" >> "$REGISTRY_TMP"
done
mv "$REGISTRY_TMP" "$ACCOUNT_REGISTRY"

# 4b. Mint the Apple Music media-user-token from the accounts above (music videos,
# the AAC Widevine fallback, lyrics, stations). Only when no token has been minted
# yet, or on RETOKEN=1 — never a reason to fail setup, since a hand-pasted
# MEDIA_USER_TOKEN in .env still works as the fallback.
if [[ "${RETOKEN:-0}" == "1" || ! -s bot/state/media-user-token ]]; then
  echo "Minting media-user-token (./do-token.sh) ..."
  ./do-token.sh || echo "WARN: could not mint a media-user-token; using MEDIA_USER_TOKEN from .env if set."
fi

# 5. Start the bot (or build-only when running locally without Telegram). Docker
# now sees only real image inputs: generated config and mutable runtime state are
# excluded by bot/.dockerignore. Its cache therefore makes this automatic — code
# changes rebuild, while account-only setup runs reuse the compiled layer.
if [[ -n "${TELEGRAM_BOT_TOKEN:-}" ]]; then
  echo "Starting bot (rebuilds automatically only when bot code changed) ..."
  "${DC[@]}" up -d --build --force-recreate bot
  echo "Setup complete. Tail logs with: docker compose logs -f bot"
else
  echo "Building bot image for local CLI use (TELEGRAM_BOT_TOKEN is empty) ..."
  "${DC[@]}" build bot
  echo "Setup complete. Download locally with: docker compose --env-file /dev/null run --rm bot <url>"
fi
