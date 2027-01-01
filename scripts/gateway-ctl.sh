#!/usr/bin/env bash
set -euo pipefail

# Control CLI for the Rust apb-gateway container on OVH (loopback control API :8799).
# Keeps the control port completely unexposed to the network; all commands run over SSH -> docker exec.

HOST="ovh-server"
CONTAINER="account-pool-balancer"

usage() {
  cat <<'EOF'
Usage: scripts/gateway-ctl.sh [--host <ssh-host>] <command> [args]

Commands:
  status                    Show active/standby slot, health, in-flight requests, failover counters
  switch <blue|green>       Atomically switch active slot after probing /healthz
  auto-failover <on|off>    Enable or disable automatic failover to standby slot
  rules                     Show sanitized live traffic replay rules and metrics
  reload                    Hot-reload /state/replay-rules.json without restarting gateway
  reset-stats               Reset traffic replay counters
  hash-key                  Compute SHA-256 of a Pool A client key locally from stdin (safe, not in history)
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --host)
      [ $# -ge 2 ] || { echo "error: --host requires a value" >&2; exit 2; }
      HOST="$2"; shift 2 ;;
    -h|--help)
      usage; exit 0 ;;
    *)
      break ;;
  esac
done

[ $# -ge 1 ] || { usage >&2; exit 2; }
CMD="$1"; shift

pretty() {
  if command -v python3 >/dev/null 2>&1; then
    python3 -m json.tool
  else
    cat
  fi
}

case "$CMD" in
  hash-key)
    printf 'Paste source client key (input hidden), then press Enter: ' >&2
    IFS= read -r -s KEY
    printf '\n' >&2
    [ -n "$KEY" ] || { echo "error: empty key" >&2; exit 2; }
    if command -v shasum >/dev/null 2>&1; then
      printf '%s' "$KEY" | shasum -a 256 | awk '{print $1}'
    else
      printf '%s' "$KEY" | sha256sum | awk '{print $1}'
    fi
    ;;
  status)
    ssh "$HOST" "docker exec ${CONTAINER} curl -fsS http://127.0.0.1:8799/_gateway/status" | pretty
    ;;
  switch)
    [ $# -eq 1 ] || { echo "usage: gateway-ctl.sh switch <blue|green>" >&2; exit 2; }
    SLOT="$1"
    case "$SLOT" in
      blue|green) ;;
      *) echo "error: slot must be 'blue' or 'green'" >&2; exit 2 ;;
    esac
    ssh "$HOST" "docker exec ${CONTAINER} curl -fsS -X POST -H 'Content-Type: application/json' -d '{\"slot\":\"${SLOT}\"}' http://127.0.0.1:8799/_gateway/switch" | pretty
    ;;
  auto-failover)
    [ $# -eq 1 ] || { echo "usage: gateway-ctl.sh auto-failover <on|off>" >&2; exit 2; }
    case "$1" in
      on|true|1) VAL="true" ;;
      off|false|0) VAL="false" ;;
      *) echo "error: expected on|off" >&2; exit 2 ;;
    esac
    ssh "$HOST" "docker exec ${CONTAINER} curl -fsS -X POST -H 'Content-Type: application/json' -d '{\"enabled\":${VAL}}' http://127.0.0.1:8799/_gateway/auto-failover" | pretty
    ;;
  rules)
    ssh "$HOST" "docker exec ${CONTAINER} curl -fsS http://127.0.0.1:8799/_gateway/replay/rules" | pretty
    ;;
  reload)
    ssh "$HOST" "docker exec ${CONTAINER} curl -fsS -X POST http://127.0.0.1:8799/_gateway/replay/reload" | pretty
    ;;
  reset-stats)
    ssh "$HOST" "docker exec ${CONTAINER} curl -fsS -X POST http://127.0.0.1:8799/_gateway/replay/reset-stats" | pretty
    ;;
  *)
    echo "error: unknown command '$CMD'" >&2
    usage >&2
    exit 2 ;;
esac
