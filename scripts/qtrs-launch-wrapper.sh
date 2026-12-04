#!/bin/bash
# Controlled LaunchAgent wrapper for qtrs serve.
# Parses a whitelisted runtime env file only (KEY=VALUE lines). Does not source/eval.
# Secrets are exported only to the owned child process.
set -euo pipefail

BINARY="${QTRS_BINARY:-}"
WORKDIR="${QTRS_WORKDIR:-}"
ENV_FILE="${QTRS_ENV_FILE:-}"
CHECK_ONLY="${QTRS_WRAPPER_CHECK_ONLY:-0}"

log() {
  printf '%s %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" >&2
}

die() {
  log "error: $*"
  exit 1
}

is_allowed_key() {
  case "$1" in
    APP_ENV|LOG_LEVEL|DATABASE_URL|HTTP_ADDR|HTTP_READ_TIMEOUT|HTTP_WRITE_TIMEOUT|HTTP_IDLE_TIMEOUT|HTTP_SHUTDOWN_TIMEOUT|HTTP_MAX_BODY_BYTES|READY_CHECK_TIMEOUT|QTRS_CONFIG|QTRS_ASSETS_CONFIG|QTRS_MIGRATIONS_DIR|QTRS_AUTH_CREDENTIALS|QTRS_NOTIFICATION_OUTBOX_ENABLED|QTRS_NOTIFICATION_DISPATCH_ENABLED|QTRS_NOTIFICATION_DISPATCH_ALLOW_EVENT_KEY|QTRS_DISCORD_EXPECTED_CHANNEL_ID|DISCORD_WEBHOOK_URL|LIVE_TRADING_ENABLED|QTRS_SPOOL_DIR|QTRS_DELIVERY_BASE_URL|QTRS_DELIVERY_TOKEN)
      return 0
      ;;
    *)
      return 1
      ;;
  esac
}

[[ -n "$BINARY" ]] || die "QTRS_BINARY required"
[[ -x "$BINARY" ]] || die "QTRS_BINARY not executable"
[[ -n "$WORKDIR" ]] || die "QTRS_WORKDIR required"
[[ -d "$WORKDIR" ]] || die "QTRS_WORKDIR missing"
[[ -n "$ENV_FILE" ]] || die "QTRS_ENV_FILE required"
[[ -f "$ENV_FILE" ]] || die "QTRS_ENV_FILE missing"

# Require owner=uid and mode exactly 0600 (no group/other bits).
owner_uid="$(stat -f '%u' "$ENV_FILE" 2>/dev/null || stat -c '%u' "$ENV_FILE")"
mode_bits="$(stat -f '%Lp' "$ENV_FILE" 2>/dev/null || stat -c '%a' "$ENV_FILE")"
[[ "$owner_uid" == "$(id -u)" ]] || die "env file owner mismatch"
[[ "$mode_bits" == "600" ]] || die "env file mode must be 0600"

while IFS= read -r line || [[ -n "$line" ]]; do
  [[ -z "${line//[[:space:]]/}" ]] && continue
  [[ "$line" =~ ^[[:space:]]*# ]] && continue
  if [[ "$line" != *"="* ]]; then
    die "malformed env line (missing =)"
  fi
  key="${line%%=*}"
  val="${line#*=}"
  if [[ -z "$key" || "$key" =~ [[:space:]] ]]; then
    die "malformed env key"
  fi
  if ! is_allowed_key "$key"; then
    die "env key not whitelisted: ${key}"
  fi
  if [[ "$val" == *$'\n'* || "$val" == *'`'* || "$val" == *'$('* ]]; then
    die "env value rejected for key ${key}"
  fi
  # Quotes are literal characters; do not strip or evaluate.
  export "${key}=${val}"
done < "$ENV_FILE"

if [[ "${LIVE_TRADING_ENABLED:-false}" == "true" ]]; then
  die "refusing start while LIVE_TRADING_ENABLED=true"
fi

if [[ "$CHECK_ONLY" == "1" ]]; then
  log "wrapper env check ok"
  exit 0
fi

cd "$WORKDIR"
exec "$BINARY" serve
