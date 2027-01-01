#!/usr/bin/env bash
set -euo pipefail

# One-command rollback for OVH production (account-pool-balancer & tokenhub-balancer).
# Supports zero-downtime Blue/Green rollback when apb-gateway is active, and
# single-container rollback otherwise. Never overwrites live data/.

SERVICE="account-pool-balancer"
HOST="ovh-server"
IMAGE=""
DRY_RUN=0

usage() {
  cat <<'EOF'
Usage: scripts/rollback-ovh.sh [options]

Options:
  --service <name>   Target service: account-pool-balancer (default) | tokenhub-balancer
  --image <ref>      Explicit rollback image tag/ref (default: latest-rollback.env on OVH)
  --host <ssh-host>  SSH host alias (default: ovh-server)
  --dry-run          Print target rollback image without switching
  -h, --help         Show this help
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --service)
      [ $# -ge 2 ] || { echo "error: --service requires a value" >&2; exit 2; }
      SERVICE="$2"; shift 2 ;;
    --image)
      [ $# -ge 2 ] || { echo "error: --image requires a value" >&2; exit 2; }
      IMAGE="$2"; shift 2 ;;
    --host)
      [ $# -ge 2 ] || { echo "error: --host requires a value" >&2; exit 2; }
      HOST="$2"; shift 2 ;;
    --dry-run)
      DRY_RUN=1; shift ;;
    -h|--help)
      usage; exit 0 ;;
    *)
      echo "error: unknown argument: $1" >&2
      usage >&2
      exit 2 ;;
  esac
done

case "$SERVICE" in
  account-pool-balancer)
    PROJECT_DIR="/home/ubuntu/project/account-pool-balancer"
    HOST_PORT="8790"
    REQUIRED_ALIASES="account-pool-balancer,opendesign-balancer"
    INTERNAL_URLS="http://account-pool-balancer:8790/healthz,http://opendesign-balancer:8790/healthz"
    ;;
  tokenhub-balancer)
    PROJECT_DIR="/home/ubuntu/project/tokenhub-balancer"
    HOST_PORT="8792"
    REQUIRED_ALIASES="tokenhub-balancer"
    INTERNAL_URLS="http://tokenhub-balancer:8790/healthz"
    ;;
  *)
    echo "error: unsupported --service '$SERVICE' (expected account-pool-balancer or tokenhub-balancer)" >&2
    exit 2 ;;
esac

case "$IMAGE" in
  *[[:space:]]*|*\"*|*\'*)
    echo "error: invalid image ref: $IMAGE" >&2
    exit 2 ;;
esac

echo "[rollback] host=${HOST} service=${SERVICE} image=${IMAGE:-<latest-rollback>} dry_run=${DRY_RUN}"

ssh "$HOST" 'bash -s' -- \
  "$SERVICE" \
  "$PROJECT_DIR" \
  "$HOST_PORT" \
  "$REQUIRED_ALIASES" \
  "$INTERNAL_URLS" \
  "$IMAGE" \
  "$DRY_RUN" <<'REMOTE_EOF'
set -euo pipefail

SERVICE="$1"
PROJECT_DIR="$2"
HOST_PORT="$3"
REQUIRED_ALIASES_CSV="$4"
INTERNAL_URLS_CSV="$5"
TARGET_IMAGE="$6"
DRY_RUN="$7"

BACKUP_BASE="/home/ubuntu/backups/${SERVICE}"
LATEST_FILE="${BACKUP_BASE}/latest-rollback.env"
BG_COMPOSE_FILE="${PROJECT_DIR}/docker-compose.bluegreen.yml"
OVERRIDE_FILE="${PROJECT_DIR}/deploy-image.override.yml"
NEXT_OVERRIDE_FILE=""

cleanup() {
  if [ -n "$NEXT_OVERRIDE_FILE" ]; then
    rm -f "$NEXT_OVERRIDE_FILE"
  fi
}
trap cleanup EXIT

now_ms() {
  date +%s%3N
}

fmt_sec() {
  awk -v ms="$1" 'BEGIN { printf "%.2fs", ms / 1000.0 }'
}

probe_new_api_url() {
  local url="$1"
  docker exec new-api sh -c '
    u="$1"
    if command -v wget >/dev/null 2>&1; then
      wget -qO- -T 5 "$u"
      exit $?
    fi
    if command -v curl >/dev/null 2>&1; then
      curl -fsS --max-time 5 "$u"
      exit $?
    fi
    if command -v bash >/dev/null 2>&1; then
      bash -c "
        hp=\${1#http://}
        hostport=\${hp%%/*}
        path=/\${hp#*/}
        host=\${hostport%:*}
        port=\${hostport##*:}
        exec 3<>/dev/tcp/\$host/\$port
        printf \"GET %s HTTP/1.0\r\nHost: %s\r\n\r\n\" \"\$path\" \"\$host\" >&3
        cat <&3
      " _ "$u"
      exit $?
    fi
    echo "no http client in new-api container" >&2
    exit 1
  ' _ "$url"
}

verify_aliases_and_new_api() {
  local entry_container="$1"
  local ai_aliases
  ai_aliases="$(docker inspect -f '{{with index .NetworkSettings.Networks "ai-internal"}}{{range .Aliases}}{{.}} {{end}}{{else}}MISSING_NETWORK{{end}}' "$entry_container")"
  IFS=',' read -r -a REQ_ALIASES <<< "$REQUIRED_ALIASES_CSV"
  for alias_name in "${REQ_ALIASES[@]}"; do
    case " $ai_aliases " in
      *" $alias_name "*) ;;
      *)
        echo "error: missing ai-internal alias '${alias_name}' after rollback (actual: ${ai_aliases})" >&2
        exit 1 ;;
    esac
  done
  IFS=',' read -r -a INT_URLS <<< "$INTERNAL_URLS_CSV"
  for u in "${INT_URLS[@]}"; do
    local resp
    resp="$(probe_new_api_url "$u")"
    if ! printf '%s' "$resp" | grep -q '"ok":true'; then
      echo "error: new-api probe failed for ${u}: ${resp}" >&2
      exit 1
    fi
    echo "new-api probe OK: ${u}"
  done
}

if [ -z "$TARGET_IMAGE" ]; then
  if [ ! -f "$LATEST_FILE" ]; then
    echo "error: ${LATEST_FILE} not found; specify --image <rollback-tag> explicitly" >&2
    exit 1
  fi
  TARGET_IMAGE="$(awk -F= '$1=="ROLLBACK_IMAGE"{print $2; exit}' "$LATEST_FILE")"
  if [ -z "$TARGET_IMAGE" ]; then
    echo "error: ROLLBACK_IMAGE missing in ${LATEST_FILE}" >&2
    exit 1
  fi
fi

if ! docker image inspect "$TARGET_IMAGE" >/dev/null 2>&1; then
  echo "error: rollback image '${TARGET_IMAGE}' not found locally on OVH" >&2
  exit 1
fi

TARGET_IMAGE_ID="$(docker image inspect -f '{{.Id}}' "$TARGET_IMAGE")"
TARGET_REV="$(docker image inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$TARGET_IMAGE" 2>/dev/null || true)"
echo "rollback target: image=${TARGET_IMAGE} id=${TARGET_IMAGE_ID:0:19} rev=${TARGET_REV:-none}"

BG_MODE=0
if [ "$SERVICE" = "account-pool-balancer" ] && [ -f "$BG_COMPOSE_FILE" ]; then
  if docker exec "$SERVICE" curl -fsS --max-time 2 http://127.0.0.1:8799/_gateway/healthz 2>/dev/null | grep -q '"ok":true'; then
    BG_MODE=1
  fi
fi

if [ "$DRY_RUN" = "1" ]; then
  echo "dry-run: rollback image verified (mode=$([ "$BG_MODE" -eq 1 ] && echo bluegreen || echo single)); no changes made"
  exit 0
fi

if [ "$BG_MODE" -eq 1 ]; then
  GW_STATUS="$(docker exec "$SERVICE" curl -fsS --max-time 3 http://127.0.0.1:8799/_gateway/status)"
  ACTIVE_SLOT="$(printf '%s' "$GW_STATUS" | sed -n 's/.*"active_slot":"\([^"]*\)".*/\1/p')"
  if [ "$ACTIVE_SLOT" = "blue" ]; then
    TARGET_SLOT="green"
  else
    TARGET_SLOT="blue"
  fi
  ACTIVE_CTR="${SERVICE}-${ACTIVE_SLOT}"
  TARGET_CTR="${SERVICE}-${TARGET_SLOT}"

  TARGET_OVERRIDE="${PROJECT_DIR}/deploy-slot-${TARGET_SLOT}.override.yml"
  NEXT_OVERRIDE_FILE="${TARGET_OVERRIDE}.next"
  cat > "$NEXT_OVERRIDE_FILE" <<YAML
services:
  ${TARGET_CTR}:
    image: ${TARGET_IMAGE}
YAML
  (cd "$PROJECT_DIR" && docker compose -f docker-compose.bluegreen.yml -f "$(basename "$NEXT_OVERRIDE_FILE")" config --quiet)

  if docker inspect "$ACTIVE_CTR" >/dev/null 2>&1 && [ "$(docker inspect -f '{{.State.Running}}' "$ACTIVE_CTR")" = "true" ]; then
    docker kill -s USR1 "$ACTIVE_CTR" >/dev/null 2>&1 || true
    sleep 0.3
  fi

  mv -f "$NEXT_OVERRIDE_FILE" "$TARGET_OVERRIDE"
  NEXT_OVERRIDE_FILE=""
  (cd "$PROJECT_DIR" && docker compose -f docker-compose.bluegreen.yml -f "$(basename "$TARGET_OVERRIDE")" up -d --no-build --no-deps "$TARGET_CTR")

  SLOT_OK=0
  for _ in $(seq 1 90); do
    if docker exec "$TARGET_CTR" wget -qO- -T 2 http://127.0.0.1:8790/healthz 2>/dev/null | grep -q '"ok":true'; then
      SLOT_OK=1
      break
    fi
    sleep 0.5
  done
  [ "$SLOT_OK" -eq 1 ] || { docker kill -s USR2 "$ACTIVE_CTR" >/dev/null 2>&1 || true; echo "error: rollback slot ${TARGET_CTR} failed healthz" >&2; exit 1; }

  T_SW_START="$(now_ms)"
  docker exec "$SERVICE" curl -fsS -X POST -H 'Content-Type: application/json' \
    -d "{\"slot\":\"${TARGET_SLOT}\"}" \
    http://127.0.0.1:8799/_gateway/switch >/dev/null
  T_SW_END="$(now_ms)"
  SW_MS=$((T_SW_END - T_SW_START))

  curl -fsS --max-time 5 "http://127.0.0.1:${HOST_PORT}/healthz" | grep -q '"ok":true' || { echo "error: host healthz failed after rollback" >&2; exit 1; }
  verify_aliases_and_new_api "$SERVICE"
  (cd "$PROJECT_DIR" && docker compose -f docker-compose.bluegreen.yml stop "$ACTIVE_CTR")

  echo ""
  echo "=== BLUE/GREEN ROLLBACK SUCCESS (ZERO DOWNTIME) ==="
  echo "service:     ${SERVICE}"
  echo "active_slot: ${TARGET_SLOT} (${TARGET_CTR})"
  echo "image:       ${TARGET_IMAGE}"
  echo "image_id:    ${TARGET_IMAGE_ID:0:19}"
  echo "revision:    ${TARGET_REV:-none}"
  echo "switch:      $(fmt_sec "$SW_MS")"
  echo "note:        live data/ was NOT overwritten"
  exit 0
fi

# ================= Single-container rollback =================
NEXT_OVERRIDE_FILE="${PROJECT_DIR}/deploy-image.override.yml.next"
cat > "$NEXT_OVERRIDE_FILE" <<YAML
services:
  ${SERVICE}:
    image: ${TARGET_IMAGE}
YAML
(cd "$PROJECT_DIR" && docker compose -f docker-compose.yml -f deploy-image.override.yml.next config --quiet)

T_DOWN_START="$(now_ms)"
mv -f "$NEXT_OVERRIDE_FILE" "$OVERRIDE_FILE"
NEXT_OVERRIDE_FILE=""
(cd "$PROJECT_DIR" && docker compose -f docker-compose.yml -f deploy-image.override.yml up -d --no-build --no-deps "$SERVICE")

HOST_OK=0
for _ in $(seq 1 150); do
  BODY="$(curl -fsS --max-time 2 "http://127.0.0.1:${HOST_PORT}/healthz" 2>/dev/null || true)"
  if printf '%s' "$BODY" | grep -q '"ok":true'; then
    HOST_OK=1
    break
  fi
  sleep 0.2
done
T_HOST_OK="$(now_ms)"
DOWNTIME_MS=$((T_HOST_OK - T_DOWN_START))

if [ "$HOST_OK" -ne 1 ]; then
  echo "error: host healthz failed after rollback" >&2
  docker logs --tail 40 "$SERVICE" >&2 || true
  exit 1
fi

HC_TEST="$(docker inspect -f '{{if .Config.Healthcheck}}{{len .Config.Healthcheck.Test}}{{else}}0{{end}}' "$SERVICE")"
[ "$HC_TEST" != "0" ] || { echo "error: container ${SERVICE} has no Config.Healthcheck" >&2; exit 1; }

HEALTH_STATUS="starting"
for _ in $(seq 1 90); do
  HEALTH_STATUS="$(docker inspect -f '{{.State.Health.Status}}' "$SERVICE")"
  [ "$HEALTH_STATUS" = "healthy" ] && break
  [ "$HEALTH_STATUS" = "unhealthy" ] && { echo "error: container ${SERVICE} unhealthy after rollback" >&2; exit 1; }
  sleep 1
done
[ "$HEALTH_STATUS" = "healthy" ] || { echo "error: rollback container did not reach healthy (${HEALTH_STATUS})" >&2; exit 1; }

RUN_USER="$(docker inspect -f '{{.Config.User}}' "$SERVICE")"
RUN_INIT="$(docker inspect -f '{{.HostConfig.Init}}' "$SERVICE")"
RUN_IMAGE_ID="$(docker inspect -f '{{.Image}}' "$SERVICE")"
[ "$RUN_USER" = "1000:1000" ] || { echo "error: expected User=1000:1000, got ${RUN_USER}" >&2; exit 1; }
[ "$RUN_INIT" = "true" ] || { echo "error: expected HostConfig.Init=true, got ${RUN_INIT}" >&2; exit 1; }
[ "$RUN_IMAGE_ID" = "$TARGET_IMAGE_ID" ] || { echo "error: running image ID ${RUN_IMAGE_ID} != ${TARGET_IMAGE_ID}" >&2; exit 1; }

verify_aliases_and_new_api "$SERVICE"

echo ""
echo "=== ROLLBACK SUCCESS ==="
echo "service:    ${SERVICE}"
echo "image:      ${TARGET_IMAGE}"
echo "image_id:   ${TARGET_IMAGE_ID:0:19}"
echo "revision:   ${TARGET_REV:-none}"
echo "switch:     $(fmt_sec "$DOWNTIME_MS")"
echo "note:       live data/ was NOT overwritten"
REMOTE_EOF
