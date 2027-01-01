#!/usr/bin/env bash
set -euo pipefail

# One-command GHCR deploy for OVH production (account-pool-balancer & tokenhub-balancer).
#
# Automatically detects deployment mode for account-pool-balancer:
# - Blue/Green mode (when docker-compose.bluegreen.yml & apb-gateway are active):
#     zero-downtime handoff: pull -> SIGUSR1 active slot -> start standby slot ->
#     verify standby healthy (abort & SIGUSR2 active on failure) -> atomic gateway switch ->
#     verify new-api dual aliases -> graceful drain & stop old slot.
# - Single-container mode (tokenhub-balancer, or account-pool-balancer before gateway migration):
#     pull -> tag rollback -> stop + lightweight atomic backup -> switch override ->
#     verify host/Docker/new-api health.

SERVICE="account-pool-balancer"
HOST="ovh-server"
REGISTRY="ghcr.io/yeschoy/account-pool-balancer"
TAG=""
IMAGE=""
USE_HEAD=0
PUBLIC_URL=""
PUBLIC_URL_SET=0
SKIP_PUBLIC=0
FORCE=0
KEEP_STANDBY=0
STAGE_ONLY=0
DRY_RUN=0

usage() {
  cat <<'EOF'
Usage: scripts/deploy-ovh.sh [options]

Options:
  --service <name>   Target service: account-pool-balancer (default) | tokenhub-balancer
  --tag <tag>        GHCR tag to deploy (default: latest)
  --head             Deploy tag matching current git HEAD short SHA (7 chars)
  --image <ref>      Deploy an explicit full image ref (overrides --registry/--tag/--head)
  --registry <repo>  GHCR image repository (default: ghcr.io/yeschoy/account-pool-balancer)
  --host <ssh-host>  SSH host alias (default: ovh-server)
  --public-url <url> Public HTTPS healthz URL to check after deploy
  --skip-public      Skip public HTTPS healthz check
  --force            Deploy even if target image digest is already running
  --stage            (Blue/Green mode) Deploy new image to standby slot (ODB_STANDBY=1) WITHOUT switching traffic; switch manually later via Admin Web UI or gateway-ctl.sh promote
  --no-switch        Alias for --stage
  --keep-standby     (Blue/Green mode) Keep old slot running as warm standby after automatic switch
  --dry-run          Run pre-check only; do not pull image or switch traffic
  -h, --help         Show this help
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --service)
      [ $# -ge 2 ] || { echo "error: --service requires a value" >&2; exit 2; }
      SERVICE="$2"; shift 2 ;;
    --tag)
      [ $# -ge 2 ] || { echo "error: --tag requires a value" >&2; exit 2; }
      TAG="$2"; shift 2 ;;
    --head)
      USE_HEAD=1; shift ;;
    --image)
      [ $# -ge 2 ] || { echo "error: --image requires a value" >&2; exit 2; }
      IMAGE="$2"; shift 2 ;;
    --registry)
      [ $# -ge 2 ] || { echo "error: --registry requires a value" >&2; exit 2; }
      REGISTRY="$2"; shift 2 ;;
    --host)
      [ $# -ge 2 ] || { echo "error: --host requires a value" >&2; exit 2; }
      HOST="$2"; shift 2 ;;
    --public-url)
      [ $# -ge 2 ] || { echo "error: --public-url requires a value" >&2; exit 2; }
      PUBLIC_URL="$2"; PUBLIC_URL_SET=1; shift 2 ;;
    --skip-public)
      SKIP_PUBLIC=1; shift ;;
    --force)
      FORCE=1; shift ;;
    --stage|--no-switch)
      STAGE_ONLY=1; shift ;;
    --keep-standby)
      KEEP_STANDBY=1; shift ;;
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
    if [ "$PUBLIC_URL_SET" -eq 0 ]; then
      PUBLIC_URL="https://ods.yeschoy.io/healthz"
    fi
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

if [ "$SKIP_PUBLIC" -eq 1 ]; then
  PUBLIC_URL=""
fi

if [ -n "$IMAGE" ] && { [ -n "$TAG" ] || [ "$USE_HEAD" -eq 1 ]; }; then
  echo "error: --image cannot be combined with --tag or --head" >&2
  exit 2
fi
if [ -n "$TAG" ] && [ "$USE_HEAD" -eq 1 ]; then
  echo "error: --tag cannot be combined with --head" >&2
  exit 2
fi

if [ -z "$IMAGE" ]; then
  if [ "$USE_HEAD" -eq 1 ]; then
    TAG="$(git rev-parse --short=7 HEAD)"
  elif [ -z "$TAG" ]; then
    TAG="latest"
  fi
  IMAGE="${REGISTRY}:${TAG}"
fi

case "$IMAGE" in
  *[[:space:]]*|*\"*|*\'*)
    echo "error: invalid image ref: $IMAGE" >&2
    exit 2 ;;
esac

echo "[deploy] host=${HOST} service=${SERVICE} image=${IMAGE} stage=${STAGE_ONLY} dry_run=${DRY_RUN}"

ssh "$HOST" 'bash -s' -- \
  "$SERVICE" \
  "$PROJECT_DIR" \
  "$HOST_PORT" \
  "$REQUIRED_ALIASES" \
  "$INTERNAL_URLS" \
  "$IMAGE" \
  "$FORCE" \
  "$KEEP_STANDBY" \
  "$STAGE_ONLY" \
  "$DRY_RUN" <<'REMOTE_EOF'
set -euo pipefail

SERVICE="$1"
PROJECT_DIR="$2"
HOST_PORT="$3"
REQUIRED_ALIASES_CSV="$4"
INTERNAL_URLS_CSV="$5"
TARGET_IMAGE="$6"
FORCE="$7"
KEEP_STANDBY="$8"
STAGE_ONLY="$9"
DRY_RUN="${10}"

BACKUP_BASE="/home/ubuntu/backups/${SERVICE}"
COMPOSE_FILE="${PROJECT_DIR}/docker-compose.yml"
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
  if [ "$ai_aliases" = "MISSING_NETWORK" ]; then
    echo "error: container ${entry_container} is not attached to ai-internal network" >&2
    exit 1
  fi
  IFS=',' read -r -a REQ_ALIASES <<< "$REQUIRED_ALIASES_CSV"
  for alias_name in "${REQ_ALIASES[@]}"; do
    case " $ai_aliases " in
      *" $alias_name "*) ;;
      *)
        echo "error: missing ai-internal alias '${alias_name}' on ${entry_container} (actual: ${ai_aliases})" >&2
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

# Detect whether account-pool-balancer is running in Blue/Green gateway mode.
BG_MODE=0
if [ "$SERVICE" = "account-pool-balancer" ] && [ -f "$BG_COMPOSE_FILE" ]; then
  if docker exec "$SERVICE" curl -fsS --max-time 2 http://127.0.0.1:8799/_gateway/healthz 2>/dev/null | grep -q '"ok":true'; then
    BG_MODE=1
  fi
fi

if ! docker inspect new-api >/dev/null 2>&1 || [ "$(docker inspect -f '{{.State.Running}}' new-api)" != "true" ]; then
  echo "error: new-api container is not running" >&2
  exit 1
fi

DISK_AVAIL="$(df -h /home/ubuntu | awk 'NR==2 {print $4}')"

if [ "$BG_MODE" -eq 1 ]; then
  echo "=== [1/5] Pre-check (${SERVICE}, mode=bluegreen zero-downtime) ==="
  echo "disk_avail(/home/ubuntu): ${DISK_AVAIL}"

  GW_STATUS="$(docker exec "$SERVICE" curl -fsS --max-time 3 http://127.0.0.1:8799/_gateway/status)"
  ACTIVE_SLOT="$(printf '%s' "$GW_STATUS" | sed -n 's/.*"active_slot":"\([^"]*\)".*/\1/p')"
  if [ "$ACTIVE_SLOT" != "blue" ] && [ "$ACTIVE_SLOT" != "green" ]; then
    echo "error: could not parse active_slot from gateway status: ${GW_STATUS}" >&2
    exit 1
  fi
  if [ "$ACTIVE_SLOT" = "blue" ]; then
    TARGET_SLOT="green"
  else
    TARGET_SLOT="blue"
  fi
  ACTIVE_CTR="${SERVICE}-${ACTIVE_SLOT}"
  TARGET_CTR="${SERVICE}-${TARGET_SLOT}"

  CUR_IMAGE=""
  CUR_IMAGE_ID=""
  CUR_REV=""
  CUR_HEALTH="none"
  if docker inspect "$ACTIVE_CTR" >/dev/null 2>&1; then
    CUR_IMAGE="$(docker inspect -f '{{.Config.Image}}' "$ACTIVE_CTR")"
    CUR_IMAGE_ID="$(docker inspect -f '{{.Image}}' "$ACTIVE_CTR")"
    CUR_HEALTH="$(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' "$ACTIVE_CTR")"
    CUR_REV="$(docker inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$ACTIVE_CTR" 2>/dev/null || true)"
  fi
  echo "gateway: active_slot=${ACTIVE_SLOT} (${ACTIVE_CTR}) -> target_slot=${TARGET_SLOT} (${TARGET_CTR})"
  echo "current: image=${CUR_IMAGE:-none} id=${CUR_IMAGE_ID:0:19} rev=${CUR_REV:-none} health=${CUR_HEALTH}"

  if [ "$DRY_RUN" = "1" ]; then
    if [ "$STAGE_ONLY" = "1" ]; then
      echo "dry-run: blue/green stage pre-check passed; would pull ${TARGET_IMAGE} and start ${TARGET_CTR} in warm standby (ODB_STANDBY=1) WITHOUT switching traffic"
    else
      echo "dry-run: blue/green pre-check passed; would pull ${TARGET_IMAGE}, warm ${TARGET_CTR}, atomically switch gateway, then drain ${ACTIVE_CTR}"
    fi
    exit 0
  fi

  echo "=== [2/5] Pull target image (zero downtime) ==="
  T_PULL_START="$(now_ms)"
  docker pull "$TARGET_IMAGE"
  T_PULL_END="$(now_ms)"
  PULL_MS=$((T_PULL_END - T_PULL_START))

  NEW_IMAGE_ID="$(docker image inspect -f '{{.Id}}' "$TARGET_IMAGE")"
  NEW_REV="$(docker image inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$TARGET_IMAGE" 2>/dev/null || true)"
  echo "pulled: image=${TARGET_IMAGE} id=${NEW_IMAGE_ID:0:19} rev=${NEW_REV:-none} pull_time=$(fmt_sec "$PULL_MS")"

  if [ -n "$CUR_IMAGE_ID" ] && [ "$CUR_IMAGE_ID" = "$NEW_IMAGE_ID" ] && [ "$CUR_HEALTH" = "healthy" ] && [ "$FORCE" != "1" ]; then
    echo "already running target image digest (${NEW_IMAGE_ID:0:19}) on active slot ${ACTIVE_SLOT} and healthy; skipping switch (use --force to redeploy)."
    exit 0
  fi

  TS="$(date -u +%Y%m%dT%H%M%SZ)"
  SAFE_TAG="$(printf '%s' "${NEW_REV:-${TARGET_IMAGE##*:}}" | tr -c 'A-Za-z0-9._-' '_' | cut -c1-32)"
  ROLLBACK_IMAGE=""
  if [ -n "$CUR_IMAGE_ID" ]; then
    ROLLBACK_IMAGE="${SERVICE}:rollback-${TS}"
    docker tag "$CUR_IMAGE_ID" "$ROLLBACK_IMAGE"
    echo "tagged rollback image: ${ROLLBACK_IMAGE} -> ${CUR_IMAGE_ID:0:19}"
  fi

  TARGET_OVERRIDE="${PROJECT_DIR}/deploy-slot-${TARGET_SLOT}.override.yml"
  NEXT_OVERRIDE_FILE="${TARGET_OVERRIDE}.next"
  STANDBY_ENV_VAL="0"
  if [ "$STAGE_ONLY" = "1" ]; then
    STANDBY_ENV_VAL="1"
  fi
  cat > "$NEXT_OVERRIDE_FILE" <<YAML
services:
  ${TARGET_CTR}:
    image: ${TARGET_IMAGE}
    environment:
      ODB_STANDBY: "${STANDBY_ENV_VAL}"
YAML
  (cd "$PROJECT_DIR" && docker compose -f docker-compose.bluegreen.yml -f "$(basename "$NEXT_OVERRIDE_FILE")" config --quiet)

  # Lightweight pre-cutover backup (online, zero downtime).
  umask 077
  mkdir -p "$BACKUP_BASE"
  chmod 700 "$BACKUP_BASE"
  BACKUP_DIR="${BACKUP_BASE}/${TS}-${SAFE_TAG}"
  mkdir -p "$BACKUP_DIR"
  chmod 700 "$BACKUP_DIR"
  CONFIG_SHA256="missing"
  if [ -f "${PROJECT_DIR}/data/config.json" ]; then
    cp -p "${PROJECT_DIR}/data/config.json" "${BACKUP_DIR}/config.json"
    CONFIG_SHA256="$(sha256sum "${BACKUP_DIR}/config.json" | awk '{print $1}')"
  fi
  [ -f "${PROJECT_DIR}/.env" ] && cp -p "${PROJECT_DIR}/.env" "${BACKUP_DIR}/.env"
  cp -p "$BG_COMPOSE_FILE" "${BACKUP_DIR}/docker-compose.bluegreen.yml"
  [ -f "${PROJECT_DIR}/gateway-state/replay-rules.json" ] && cp -p "${PROJECT_DIR}/gateway-state/replay-rules.json" "${BACKUP_DIR}/replay-rules.json"

  if [ "$STAGE_ONLY" = "1" ]; then
    echo "=== [3/4] Start staged standby slot (${TARGET_CTR}, ODB_STANDBY=1, active untouched) ==="
  else
    echo "=== [3/5] Handoff prep (SIGUSR1) + start standby slot (${TARGET_CTR}) ==="
  fi
  T_WARM_START="$(now_ms)"
  SENT_USR1=0
  if [ "$STAGE_ONLY" != "1" ] && docker inspect "$ACTIVE_CTR" >/dev/null 2>&1 && [ "$(docker inspect -f '{{.State.Running}}' "$ACTIVE_CTR")" = "true" ]; then
    docker kill -s USR1 "$ACTIVE_CTR" >/dev/null 2>&1 || true
    SENT_USR1=1
    sleep 0.3
  fi

  abort_bg() {
    local reason="$1"
    echo "error: ${reason}; aborting cutover with ZERO live traffic impact" >&2
    if [ "$SENT_USR1" -eq 1 ]; then
      docker kill -s USR2 "$ACTIVE_CTR" >/dev/null 2>&1 || true
    fi
    (cd "$PROJECT_DIR" && docker compose -f docker-compose.bluegreen.yml stop "$TARGET_CTR" >/dev/null 2>&1 || true)
    exit 1
  }

  mv -f "$NEXT_OVERRIDE_FILE" "$TARGET_OVERRIDE"
  NEXT_OVERRIDE_FILE=""
  if ! (cd "$PROJECT_DIR" && docker compose -f docker-compose.bluegreen.yml -f "$(basename "$TARGET_OVERRIDE")" up -d --no-build --no-deps "$TARGET_CTR"); then
    abort_bg "failed to start ${TARGET_CTR}"
  fi

  SLOT_OK=0
  for _ in $(seq 1 90); do
    if docker exec "$TARGET_CTR" wget -qO- -T 2 http://127.0.0.1:8790/healthz 2>/dev/null | grep -q '"ok":true'; then
      SLOT_OK=1
      break
    fi
    if [ "$(docker inspect -f '{{.State.Running}}' "$TARGET_CTR" 2>/dev/null || echo false)" != "true" ]; then
      docker logs --tail 40 "$TARGET_CTR" >&2 || true
      abort_bg "${TARGET_CTR} exited during startup"
    fi
    sleep 0.5
  done
  if [ "$SLOT_OK" -ne 1 ]; then
    docker logs --tail 40 "$TARGET_CTR" >&2 || true
    abort_bg "${TARGET_CTR} failed /healthz within 45s"
  fi
  T_WARM_END="$(now_ms)"
  WARM_MS=$((T_WARM_END - T_WARM_START))

  if [ "$STAGE_ONLY" = "1" ]; then
    echo "=== [4/4] Verify staged standby container (${TARGET_CTR}) without switching traffic ==="
    HC_TEST="$(docker inspect -f '{{if .Config.Healthcheck}}{{len .Config.Healthcheck.Test}}{{else}}0{{end}}' "$TARGET_CTR")"
    [ "$HC_TEST" != "0" ] || { echo "error: ${TARGET_CTR} has no Config.Healthcheck" >&2; exit 1; }
    HEALTH_STATUS="starting"
    for _ in $(seq 1 60); do
      HEALTH_STATUS="$(docker inspect -f '{{.State.Health.Status}}' "$TARGET_CTR")"
      [ "$HEALTH_STATUS" = "healthy" ] && break
      [ "$HEALTH_STATUS" = "unhealthy" ] && { echo "error: ${TARGET_CTR} unhealthy" >&2; exit 1; }
      sleep 1
    done
    [ "$HEALTH_STATUS" = "healthy" ] || { echo "error: ${TARGET_CTR} health=${HEALTH_STATUS}" >&2; exit 1; }
    RUN_USER="$(docker inspect -f '{{.Config.User}}' "$TARGET_CTR")"
    RUN_INIT="$(docker inspect -f '{{.HostConfig.Init}}' "$TARGET_CTR")"
    RUN_RESTARTS="$(docker inspect -f '{{.RestartCount}}' "$TARGET_CTR")"
    RUN_IMAGE_ID="$(docker inspect -f '{{.Image}}' "$TARGET_CTR")"
    [ "$RUN_USER" = "1000:1000" ] || { echo "error: User=${RUN_USER}" >&2; exit 1; }
    [ "$RUN_INIT" = "true" ] || { echo "error: Init=${RUN_INIT}" >&2; exit 1; }
    [ "$RUN_RESTARTS" = "0" ] || { echo "error: RestartCount=${RUN_RESTARTS}" >&2; exit 1; }
    [ "$RUN_IMAGE_ID" = "$NEW_IMAGE_ID" ] || { echo "error: running image mismatch" >&2; exit 1; }

    echo ""
    echo "=== BLUE/GREEN STAGE SUCCESS (STANDBY READY, NO TRAFFIC SWITCHED) ==="
    echo "service:       ${SERVICE}"
    echo "active_slot:   ${ACTIVE_SLOT} (${ACTIVE_CTR}, untouched, 100% live traffic)"
    echo "staged_slot:   ${TARGET_SLOT} (${TARGET_CTR}, healthy warm standby)"
    echo "staged_image:  ${TARGET_IMAGE}"
    echo "staged_rev:    ${NEW_REV:-none}"
    echo "timings:       pull=$(fmt_sec "$PULL_MS") warm=$(fmt_sec "$WARM_MS") downtime=0.00s"
    echo "next_step:     Switch manually in Admin Web UI -> 蓝绿切流, or run: ./scripts/gateway-ctl.sh promote"
    echo "cleanup_later: After verifying new version, stop old standby with: ./scripts/gateway-ctl.sh stop-standby"
    exit 0
  fi

  echo "=== [4/5] Atomic gateway switch (${ACTIVE_SLOT} -> ${TARGET_SLOT}, 0ms downtime) ==="
  T_SW_START="$(now_ms)"
  SW_RESP="$(docker exec "$SERVICE" curl -fsS -X POST -H 'Content-Type: application/json' \
    -d "{\"slot\":\"${TARGET_SLOT}\"}" \
    http://127.0.0.1:8799/_gateway/switch)" || abort_bg "gateway switch rejected"
  T_SW_END="$(now_ms)"
  SWITCH_MS=$((T_SW_END - T_SW_START))
  echo "gateway_switch: ${SW_RESP} ($(fmt_sec "$SWITCH_MS"))"

  cat > "${BACKUP_DIR}/manifest.env" <<EOF
MODE=bluegreen
SERVICE=${SERVICE}
TIMESTAMP=${TS}
PREV_SLOT=${ACTIVE_SLOT}
TARGET_SLOT=${TARGET_SLOT}
PREV_IMAGE=${CUR_IMAGE}
PREV_IMAGE_ID=${CUR_IMAGE_ID}
ROLLBACK_IMAGE=${ROLLBACK_IMAGE}
TARGET_IMAGE=${TARGET_IMAGE}
TARGET_IMAGE_ID=${NEW_IMAGE_ID}
TARGET_REV=${NEW_REV}
CONFIG_SHA256=${CONFIG_SHA256}
BACKUP_TYPE=lightweight
EOF
  chmod 600 "${BACKUP_DIR}/manifest.env"

  if [ -n "$ROLLBACK_IMAGE" ]; then
    cat > "${BACKUP_BASE}/latest-rollback.env.tmp" <<EOF
MODE=bluegreen
SERVICE=${SERVICE}
TIMESTAMP=${TS}
ROLLBACK_IMAGE=${ROLLBACK_IMAGE}
ROLLBACK_SLOT=${ACTIVE_SLOT}
ACTIVE_SLOT=${TARGET_SLOT}
PREV_IMAGE=${CUR_IMAGE}
PREV_IMAGE_ID=${CUR_IMAGE_ID}
DEPLOYED_IMAGE=${TARGET_IMAGE}
DEPLOYED_IMAGE_ID=${NEW_IMAGE_ID}
BACKUP_DIR=${BACKUP_DIR}
EOF
    chmod 600 "${BACKUP_BASE}/latest-rollback.env.tmp"
    mv -f "${BACKUP_BASE}/latest-rollback.env.tmp" "${BACKUP_BASE}/latest-rollback.env"
  fi

  echo "=== [5/5] Verification + graceful drain of old slot (${ACTIVE_CTR}) ==="
  T_VERIFY_START="$(now_ms)"
  curl -fsS --max-time 5 "http://127.0.0.1:${HOST_PORT}/healthz" | grep -q '"ok":true' || { echo "error: host healthz failed" >&2; exit 1; }
  verify_aliases_and_new_api "$SERVICE"

  HC_TEST="$(docker inspect -f '{{if .Config.Healthcheck}}{{len .Config.Healthcheck.Test}}{{else}}0{{end}}' "$TARGET_CTR")"
  [ "$HC_TEST" != "0" ] || { echo "error: ${TARGET_CTR} has no Config.Healthcheck" >&2; exit 1; }
  HEALTH_STATUS="starting"
  for _ in $(seq 1 60); do
    HEALTH_STATUS="$(docker inspect -f '{{.State.Health.Status}}' "$TARGET_CTR")"
    [ "$HEALTH_STATUS" = "healthy" ] && break
    [ "$HEALTH_STATUS" = "unhealthy" ] && { echo "error: ${TARGET_CTR} unhealthy" >&2; exit 1; }
    sleep 1
  done
  [ "$HEALTH_STATUS" = "healthy" ] || { echo "error: ${TARGET_CTR} health=${HEALTH_STATUS}" >&2; exit 1; }

  RUN_USER="$(docker inspect -f '{{.Config.User}}' "$TARGET_CTR")"
  RUN_INIT="$(docker inspect -f '{{.HostConfig.Init}}' "$TARGET_CTR")"
  RUN_RESTARTS="$(docker inspect -f '{{.RestartCount}}' "$TARGET_CTR")"
  RUN_IMAGE_ID="$(docker inspect -f '{{.Image}}' "$TARGET_CTR")"
  [ "$RUN_USER" = "1000:1000" ] || { echo "error: User=${RUN_USER}" >&2; exit 1; }
  [ "$RUN_INIT" = "true" ] || { echo "error: Init=${RUN_INIT}" >&2; exit 1; }
  [ "$RUN_RESTARTS" = "0" ] || { echo "error: RestartCount=${RUN_RESTARTS}" >&2; exit 1; }
  [ "$RUN_IMAGE_ID" = "$NEW_IMAGE_ID" ] || { echo "error: running image mismatch" >&2; exit 1; }

  if [ "$CONFIG_SHA256" != "missing" ]; then
    LIVE_SHA256="$(sha256sum "${PROJECT_DIR}/data/config.json" | awk '{print $1}')"
    if [ "$LIVE_SHA256" = "$CONFIG_SHA256" ]; then
      echo "config.json sha256 verified unchanged: ${LIVE_SHA256:0:16}"
    else
      echo "warning: config.json sha256 changed after cutover (backup=${CONFIG_SHA256:0:16} live=${LIVE_SHA256:0:16})"
    fi
  fi

  if [ "$KEEP_STANDBY" = "1" ]; then
    echo "keep-standby enabled: leaving ${ACTIVE_CTR} running as warm standby"
  else
    echo "gracefully draining and stopping old slot ${ACTIVE_CTR}..."
    (cd "$PROJECT_DIR" && docker compose -f docker-compose.bluegreen.yml stop "$ACTIVE_CTR")
  fi

  T_VERIFY_END="$(now_ms)"
  VERIFY_MS=$((T_VERIFY_END - T_VERIFY_START))

  echo ""
  echo "=== BLUE/GREEN DEPLOY SUCCESS (ZERO DOWNTIME) ==="
  echo "service:       ${SERVICE}"
  echo "active_slot:   ${TARGET_SLOT} (${TARGET_CTR})"
  echo "previous_slot: ${ACTIVE_SLOT} ($([ "$KEEP_STANDBY" = "1" ] && echo "warm-standby" || echo "drained-stopped"))"
  echo "image:         ${TARGET_IMAGE}"
  echo "image_id:      ${NEW_IMAGE_ID:0:19}"
  echo "revision:      ${NEW_REV:-none}"
  echo "timings:       pull=$(fmt_sec "$PULL_MS") warm=$(fmt_sec "$WARM_MS") switch=$(fmt_sec "$SWITCH_MS") verify_and_drain=$(fmt_sec "$VERIFY_MS") downtime=0.00s"
  echo "backup_dir:    ${BACKUP_DIR}"
  if [ -n "$ROLLBACK_IMAGE" ]; then
    echo "rollback_img:  ${ROLLBACK_IMAGE}"
    echo "rollback_cmd:  scripts/rollback-ovh.sh --service ${SERVICE}"
  fi
  exit 0
fi

if [ "$STAGE_ONLY" = "1" ]; then
  echo "error: --stage is only supported when account-pool-balancer is running in Blue/Green gateway mode" >&2
  exit 1
fi

# ================= Single-container fallback mode =================
echo "=== [1/4] Pre-check (${SERVICE}, mode=single-container) ==="
if [ ! -f "$COMPOSE_FILE" ]; then
  echo "error: missing ${COMPOSE_FILE}" >&2
  exit 1
fi
echo "disk_avail(/home/ubuntu): ${DISK_AVAIL}"

CUR_EXISTS=0
CUR_IMAGE=""
CUR_IMAGE_ID=""
CUR_STATUS="absent"
CUR_HEALTH="none"
CUR_REV=""
if docker inspect "$SERVICE" >/dev/null 2>&1; then
  CUR_EXISTS=1
  CUR_IMAGE="$(docker inspect -f '{{.Config.Image}}' "$SERVICE")"
  CUR_IMAGE_ID="$(docker inspect -f '{{.Image}}' "$SERVICE")"
  CUR_STATUS="$(docker inspect -f '{{.State.Status}}' "$SERVICE")"
  CUR_HEALTH="$(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' "$SERVICE")"
  CUR_REV="$(docker inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$SERVICE" 2>/dev/null || true)"
  CUR_USER="$(docker inspect -f '{{.Config.User}}' "$SERVICE")"
  CUR_RESTARTS="$(docker inspect -f '{{.RestartCount}}' "$SERVICE")"
  echo "current: image=${CUR_IMAGE} id=${CUR_IMAGE_ID:0:19} rev=${CUR_REV:-none} status=${CUR_STATUS} health=${CUR_HEALTH} user=${CUR_USER} restarts=${CUR_RESTARTS}"
else
  echo "current: container ${SERVICE} does not exist yet"
fi

if [ "$DRY_RUN" = "1" ]; then
  echo "dry-run: pre-check passed; would pull ${TARGET_IMAGE} and update ${OVERRIDE_FILE}"
  exit 0
fi

echo "=== [2/4] Pull target image (zero downtime) ==="
T_PULL_START="$(now_ms)"
docker pull "$TARGET_IMAGE"
T_PULL_END="$(now_ms)"
PULL_MS=$((T_PULL_END - T_PULL_START))

NEW_IMAGE_ID="$(docker image inspect -f '{{.Id}}' "$TARGET_IMAGE")"
NEW_REV="$(docker image inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$TARGET_IMAGE" 2>/dev/null || true)"
NEW_USER="$(docker image inspect -f '{{.Config.User}}' "$TARGET_IMAGE" 2>/dev/null || true)"
echo "pulled: image=${TARGET_IMAGE} id=${NEW_IMAGE_ID:0:19} rev=${NEW_REV:-none} user=${NEW_USER:-default} pull_time=$(fmt_sec "$PULL_MS")"

if [ "$CUR_EXISTS" -eq 1 ] && [ "$CUR_IMAGE_ID" = "$NEW_IMAGE_ID" ] && [ "$CUR_STATUS" = "running" ] && [ "$CUR_HEALTH" = "healthy" ] && [ "$FORCE" != "1" ]; then
  echo "already running target image digest (${NEW_IMAGE_ID:0:19}) and healthy; skipping restart (use --force to recreate)."
  exit 0
fi

NEXT_OVERRIDE_FILE="${PROJECT_DIR}/deploy-image.override.yml.next"
cat > "$NEXT_OVERRIDE_FILE" <<YAML
services:
  ${SERVICE}:
    image: ${TARGET_IMAGE}
YAML
(cd "$PROJECT_DIR" && docker compose -f docker-compose.yml -f deploy-image.override.yml.next config --quiet)

TS="$(date -u +%Y%m%dT%H%M%SZ)"
SAFE_TAG="$(printf '%s' "${NEW_REV:-${TARGET_IMAGE##*:}}" | tr -c 'A-Za-z0-9._-' '_' | cut -c1-32)"
ROLLBACK_IMAGE=""
if [ -n "$CUR_IMAGE_ID" ]; then
  ROLLBACK_IMAGE="${SERVICE}:rollback-${TS}"
  docker tag "$CUR_IMAGE_ID" "$ROLLBACK_IMAGE"
  echo "tagged rollback image: ${ROLLBACK_IMAGE} -> ${CUR_IMAGE_ID:0:19}"
fi

echo "=== [3/4] Switch with lightweight atomic backup ==="
umask 077
mkdir -p "$BACKUP_BASE"
chmod 700 "$BACKUP_BASE"
BACKUP_DIR="${BACKUP_BASE}/${TS}-${SAFE_TAG}"
mkdir -p "$BACKUP_DIR"
chmod 700 "$BACKUP_DIR"

COMPOSE_ARGS=(-f docker-compose.yml)
if [ -f "$OVERRIDE_FILE" ]; then
  COMPOSE_ARGS+=(-f deploy-image.override.yml)
fi

T_DOWN_START="$(now_ms)"
if [ "$CUR_EXISTS" -eq 1 ]; then
  (cd "$PROJECT_DIR" && docker compose "${COMPOSE_ARGS[@]}" stop "$SERVICE")
fi

CONFIG_SHA256="missing"
if [ -f "${PROJECT_DIR}/data/config.json" ]; then
  cp -p "${PROJECT_DIR}/data/config.json" "${BACKUP_DIR}/config.json"
  CONFIG_SHA256="$(sha256sum "${BACKUP_DIR}/config.json" | awk '{print $1}')"
fi
[ -f "${PROJECT_DIR}/.env" ] && cp -p "${PROJECT_DIR}/.env" "${BACKUP_DIR}/.env"
cp -p "$COMPOSE_FILE" "${BACKUP_DIR}/docker-compose.yml"
[ -f "$OVERRIDE_FILE" ] && cp -p "$OVERRIDE_FILE" "${BACKUP_DIR}/deploy-image.override.yml"

cat > "${BACKUP_DIR}/manifest.env" <<EOF
MODE=single
SERVICE=${SERVICE}
TIMESTAMP=${TS}
PREV_IMAGE=${CUR_IMAGE}
PREV_IMAGE_ID=${CUR_IMAGE_ID}
ROLLBACK_IMAGE=${ROLLBACK_IMAGE}
TARGET_IMAGE=${TARGET_IMAGE}
TARGET_IMAGE_ID=${NEW_IMAGE_ID}
TARGET_REV=${NEW_REV}
CONFIG_SHA256=${CONFIG_SHA256}
BACKUP_TYPE=lightweight
EOF
chmod 600 "${BACKUP_DIR}/manifest.env"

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
  echo "error: host http://127.0.0.1:${HOST_PORT}/healthz did not return ok within 30s" >&2
  docker logs --tail 40 "$SERVICE" >&2 || true
  exit 1
fi
echo "host_healthz=ok downtime=$(fmt_sec "$DOWNTIME_MS") backup_dir=${BACKUP_DIR}"

if [ -n "$ROLLBACK_IMAGE" ]; then
  cat > "${BACKUP_BASE}/latest-rollback.env.tmp" <<EOF
MODE=single
SERVICE=${SERVICE}
TIMESTAMP=${TS}
ROLLBACK_IMAGE=${ROLLBACK_IMAGE}
PREV_IMAGE=${CUR_IMAGE}
PREV_IMAGE_ID=${CUR_IMAGE_ID}
DEPLOYED_IMAGE=${TARGET_IMAGE}
DEPLOYED_IMAGE_ID=${NEW_IMAGE_ID}
BACKUP_DIR=${BACKUP_DIR}
EOF
  chmod 600 "${BACKUP_BASE}/latest-rollback.env.tmp"
  mv -f "${BACKUP_BASE}/latest-rollback.env.tmp" "${BACKUP_BASE}/latest-rollback.env"
fi

echo "=== [4/4] Post-deploy verification ==="
T_VERIFY_START="$(now_ms)"

HC_TEST="$(docker inspect -f '{{if .Config.Healthcheck}}{{len .Config.Healthcheck.Test}}{{else}}0{{end}}' "$SERVICE")"
if [ "$HC_TEST" = "0" ]; then
  echo "error: container ${SERVICE} has no Config.Healthcheck configured" >&2
  exit 1
fi

HEALTH_STATUS="starting"
for _ in $(seq 1 90); do
  HEALTH_STATUS="$(docker inspect -f '{{.State.Health.Status}}' "$SERVICE")"
  if [ "$HEALTH_STATUS" = "healthy" ]; then
    break
  fi
  if [ "$HEALTH_STATUS" = "unhealthy" ]; then
    echo "error: container ${SERVICE} became unhealthy" >&2
    docker inspect -f '{{json .State.Health}}' "$SERVICE" >&2 || true
    exit 1
  fi
  sleep 1
done
T_HEALTHY="$(now_ms)"
HEALTHY_MS=$((T_HEALTHY - T_HOST_OK))

if [ "$HEALTH_STATUS" != "healthy" ]; then
  echo "error: container ${SERVICE} did not reach Docker healthy within 90s (status=${HEALTH_STATUS})" >&2
  exit 1
fi

RUN_STATE="$(docker inspect -f '{{.State.Running}}' "$SERVICE")"
RUN_RESTARTS="$(docker inspect -f '{{.RestartCount}}' "$SERVICE")"
RUN_OOM="$(docker inspect -f '{{.State.OOMKilled}}' "$SERVICE")"
RUN_USER="$(docker inspect -f '{{.Config.User}}' "$SERVICE")"
RUN_INIT="$(docker inspect -f '{{.HostConfig.Init}}' "$SERVICE")"
RUN_IMAGE_ID="$(docker inspect -f '{{.Image}}' "$SERVICE")"
RUN_MEM="$(docker inspect -f '{{.HostConfig.Memory}}' "$SERVICE")"
RUN_STARTED="$(docker inspect -f '{{.State.StartedAt}}' "$SERVICE")"

[ "$RUN_STATE" = "true" ] || { echo "error: container not running" >&2; exit 1; }
[ "$RUN_RESTARTS" = "0" ] || { echo "error: unexpected RestartCount=${RUN_RESTARTS}" >&2; exit 1; }
[ "$RUN_OOM" = "false" ] || { echo "error: OOMKilled=true" >&2; exit 1; }
[ "$RUN_USER" = "1000:1000" ] || { echo "error: expected User=1000:1000, got ${RUN_USER}" >&2; exit 1; }
[ "$RUN_INIT" = "true" ] || { echo "error: expected HostConfig.Init=true, got ${RUN_INIT}" >&2; exit 1; }
[ "$RUN_IMAGE_ID" = "$NEW_IMAGE_ID" ] || { echo "error: running image ID ${RUN_IMAGE_ID} != target ${NEW_IMAGE_ID}" >&2; exit 1; }

verify_aliases_and_new_api "$SERVICE"

if [ "$CONFIG_SHA256" != "missing" ]; then
  LIVE_SHA256="$(sha256sum "${PROJECT_DIR}/data/config.json" | awk '{print $1}')"
  if [ "$LIVE_SHA256" = "$CONFIG_SHA256" ]; then
    echo "config.json sha256 verified unchanged: ${LIVE_SHA256:0:16}"
  else
    echo "warning: config.json sha256 changed after startup (backup=${CONFIG_SHA256:0:16} live=${LIVE_SHA256:0:16})"
  fi
fi

BAD_LOG_COUNT="$(docker logs --since "$RUN_STARTED" "$SERVICE" 2>&1 | grep -Eic '(^|[^a-z])(panic:|fatal|corrupt)' || true)"
if [ "$BAD_LOG_COUNT" != "0" ]; then
  echo "warning: detected ${BAD_LOG_COUNT} panic/fatal/corrupt line(s) in startup logs; inspect with: docker logs --since ${RUN_STARTED} ${SERVICE}" >&2
fi

T_VERIFY_END="$(now_ms)"
VERIFY_MS=$((T_VERIFY_END - T_VERIFY_START))

echo ""
echo "=== DEPLOY SUCCESS ==="
echo "service:       ${SERVICE}"
echo "image:         ${TARGET_IMAGE}"
echo "image_id:      ${NEW_IMAGE_ID:0:19}"
echo "revision:      ${NEW_REV:-none}"
echo "container:     running=true health=healthy restarts=0 user=${RUN_USER} init=${RUN_INIT} mem=${RUN_MEM}"
echo "timings:       pull=$(fmt_sec "$PULL_MS") downtime=$(fmt_sec "$DOWNTIME_MS") healthy_wait=$(fmt_sec "$HEALTHY_MS") verify=$(fmt_sec "$VERIFY_MS")"
echo "backup_dir:    ${BACKUP_DIR}"
if [ -n "$ROLLBACK_IMAGE" ]; then
  echo "rollback_img:  ${ROLLBACK_IMAGE}"
  echo "rollback_cmd:  scripts/rollback-ovh.sh --service ${SERVICE}"
fi
REMOTE_EOF

if [ "$DRY_RUN" -eq 0 ] && [ -n "$PUBLIC_URL" ]; then
  echo "=== Public check (${PUBLIC_URL}) ==="
  CURL_OUT="$(curl -sS --max-time 10 -w $'\n%{http_code}' "$PUBLIC_URL" 2>/dev/null || true)"
  HTTP_CODE="${CURL_OUT##*$'\n'}"
  BODY="${CURL_OUT%$'\n'*}"
  if [ "$HTTP_CODE" = "200" ] && printf '%s' "$BODY" | grep -q '"ok":true'; then
    echo "public healthz OK (${HTTP_CODE}): ${PUBLIC_URL}"
  elif [ "$HTTP_CODE" = "403" ]; then
    echo "warning: public healthz returned HTTP 403 (possible WAF challenge on non-browser client); verify in browser: ${PUBLIC_URL}"
  else
    echo "warning: public healthz returned HTTP ${HTTP_CODE} for ${PUBLIC_URL}"
  fi
fi
