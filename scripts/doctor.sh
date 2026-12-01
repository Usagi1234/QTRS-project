#!/usr/bin/env bash
# Host tooling checks for QTRS Phase 1. Does not print secrets or mutate data.
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"

fail=0
check() {
  local name="$1"
  shift
  if "$@"; then
    echo "PASS $name"
  else
    echo "FAIL $name"
    fail=1
  fi
}

check go_cli command -v go >/dev/null
check docker_cli command -v docker >/dev/null
check compose_cli docker compose version >/dev/null
check docker_daemon docker info >/dev/null

if [[ -f .env ]]; then
  set -a
  # shellcheck disable=SC1091
  source .env
  set +a
fi

export LIVE_TRADING_ENABLED="${LIVE_TRADING_ENABLED:-false}"
check qtrs_doctor go run ./cmd/qtrs doctor

exit "$fail"
