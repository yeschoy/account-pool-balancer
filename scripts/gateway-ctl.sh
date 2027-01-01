#!/usr/bin/env bash
set -euo pipefail

# Control CLI for the Rust apb-gateway container on OVH (loopback control API :8799).
# Keeps the control port unexposed to the host/public network; all commands run over SSH -> docker exec.

HOST="ovh-server"
CONTAINER="account-pool-balancer"
PROJECT_DIR="/home/ubuntu/project/account-pool-balancer"

usage() {
  cat <<'EOF'
Usage: scripts/gateway-ctl.sh [--host <ssh-host>] <command> [args]

Commands:
  status                    Show active/standby slot, revision, health, in-flight requests, failover counters
  switch <blue|green>       Atomically switch active slot (coordinated standby/active handoff, keeps old slot warm)
  promote                   Atomically switch live traffic to the current standby slot (keeps old slot warm)
  stop-standby              Wait for standby in-flight requests to drain, then stop the idle standby container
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
  promote)
    ssh "$HOST" 'bash -s' -- "$CONTAINER" <<'REMOTE_PROMOTE' | pretty
set -euo pipefail
CTR="$1"
ST="$(docker exec "$CTR" curl -fsS http://127.0.0.1:8799/_gateway/status)"
STANDBY="$(printf '%s' "$ST" | sed -n 's/.*"standby_slot":"\([^"]*\)".*/\1/p')"
if [ "$STANDBY" != "blue" ] && [ "$STANDBY" != "green" ]; then
  echo "error: could not detect standby_slot from gateway status" >&2
  exit 1
fi
echo "[gateway-ctl] promoting standby slot '${STANDBY}' (old slot stays warm for instant switchback)..." >&2
docker exec "$CTR" curl -fsS -X POST -H 'Content-Type: application/json' \
  -d "{\"slot\":\"${STANDBY}\"}" \
  http://127.0.0.1:8799/_gateway/switch
REMOTE_PROMOTE
    ;;
  stop-standby)
    ssh "$HOST" 'bash -s' -- "$CONTAINER" "$PROJECT_DIR" <<'REMOTE_STOP'
set -euo pipefail
CTR="$1"
PROJECT_DIR="$2"
ST="$(docker exec "$CTR" curl -fsS http://127.0.0.1:8799/_gateway/status)"
STANDBY="$(printf '%s' "$ST" | sed -n 's/.*"standby_slot":"\([^"]*\)".*/\1/p')"
if [ "$STANDBY" != "blue" ] && [ "$STANDBY" != "green" ]; then
  echo "error: could not detect standby_slot from gateway status" >&2
  exit 1
fi
STANDBY_CTR="${CTR}-${STANDBY}"
if ! docker inspect "$STANDBY_CTR" >/dev/null 2>&1 || [ "$(docker inspect -f '{{.State.Running}}' "$STANDBY_CTR")" != "true" ]; then
  echo "[gateway-ctl] standby container ${STANDBY_CTR} is already stopped."
  exit 0
fi
for _ in $(seq 1 30); do
  IN_FLIGHT="$(docker exec "$CTR" curl -fsS http://127.0.0.1:8799/_gateway/status | python3 -c "import json,sys; d=json.load(sys.stdin); print(d['${STANDBY}']['in_flight'])" 2>/dev/null || echo 0)"
  [ "$IN_FLIGHT" = "0" ] && break
  echo "[gateway-ctl] waiting for ${IN_FLIGHT} in-flight request(s) on ${STANDBY_CTR} to finish..."
  sleep 1
done
echo "[gateway-ctl] stopping warm standby container ${STANDBY_CTR}..."
(cd "$PROJECT_DIR" && docker compose -f docker-compose.bluegreen.yml stop "$STANDBY_CTR")
echo "[gateway-ctl] ${STANDBY_CTR} stopped cleanly."
REMOTE_STOP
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
