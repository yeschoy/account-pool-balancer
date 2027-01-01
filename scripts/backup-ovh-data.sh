#!/usr/bin/env bash
set -euo pipefail

# Asynchronous (zero-downtime) full data/ backup for OVH services.
# Intended to run outside the deploy downtime window (manually or via cron/systemd timer).

SERVICE="all"
HOST="ovh-server"
KEEP=7

usage() {
  cat <<'EOF'
Usage: scripts/backup-ovh-data.sh [options]

Options:
  --service <name>   account-pool-balancer | tokenhub-balancer | all (default: all)
  --host <ssh-host>  SSH host alias (default: ovh-server)
  --keep <N>         Number of recent full-* backups to retain per service (default: 7; 0 = keep all)
  -h, --help         Show this help
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --service)
      [ $# -ge 2 ] || { echo "error: --service requires a value" >&2; exit 2; }
      SERVICE="$2"; shift 2 ;;
    --host)
      [ $# -ge 2 ] || { echo "error: --host requires a value" >&2; exit 2; }
      HOST="$2"; shift 2 ;;
    --keep)
      [ $# -ge 2 ] || { echo "error: --keep requires a value" >&2; exit 2; }
      KEEP="$2"; shift 2 ;;
    -h|--help)
      usage; exit 0 ;;
    *)
      echo "error: unknown argument: $1" >&2
      usage >&2
      exit 2 ;;
  esac
done

case "$SERVICE" in
  account-pool-balancer|tokenhub-balancer|all) ;;
  *)
    echo "error: unsupported --service '$SERVICE'" >&2
    exit 2 ;;
esac

case "$KEEP" in
  ''|*[!0-9]*)
    echo "error: --keep must be a non-negative integer" >&2
    exit 2 ;;
esac

echo "[backup] host=${HOST} service=${SERVICE} keep=${KEEP}"

ssh "$HOST" 'bash -s' -- "$SERVICE" "$KEEP" <<'REMOTE_EOF'
set -euo pipefail

SERVICE_ARG="$1"
KEEP="$2"

if [ "$SERVICE_ARG" = "all" ]; then
  SERVICES=(account-pool-balancer tokenhub-balancer)
else
  SERVICES=("$SERVICE_ARG")
fi

backup_one() {
  local svc="$1"
  local project_dir="/home/ubuntu/project/${svc}"
  local backup_base="/home/ubuntu/backups/${svc}"
  local ts
  ts="$(date -u +%Y%m%dT%H%M%SZ)"
  local dest="${backup_base}/full-${ts}"

  if [ ! -d "${project_dir}/data" ]; then
    echo "error: ${project_dir}/data does not exist" >&2
    return 1
  fi

  umask 077
  mkdir -p "$backup_base"
  chmod 700 "$backup_base"
  mkdir -p "$dest"
  chmod 700 "$dest"

  echo "=== Backing up ${svc} -> ${dest} ==="
  [ -f "${project_dir}/data/config.json" ] && cp -p "${project_dir}/data/config.json" "${dest}/config.json"
  [ -f "${project_dir}/.env" ] && cp -p "${project_dir}/.env" "${dest}/.env"
  [ -f "${project_dir}/docker-compose.yml" ] && cp -p "${project_dir}/docker-compose.yml" "${dest}/docker-compose.yml"
  [ -f "${project_dir}/deploy-image.override.yml" ] && cp -p "${project_dir}/deploy-image.override.yml" "${dest}/deploy-image.override.yml"

  # GNU tar exits 1 if a live append-only log grows during archiving; exit >= 2 is a fatal error.
  set +e
  tar --warning=no-file-changed -czf "${dest}/data.tgz" -C "$project_dir" data
  tar_rc=$?
  set -e
  if [ "$tar_rc" -gt 1 ]; then
    echo "error: tar failed for ${svc} with exit code ${tar_rc}" >&2
    return 1
  fi

  gzip -t "${dest}/data.tgz"
  local tgz_sha tgz_bytes cfg_sha
  tgz_sha="$(sha256sum "${dest}/data.tgz" | awk '{print $1}')"
  tgz_bytes="$(stat -c '%s' "${dest}/data.tgz")"
  printf '%s  data.tgz\n' "$tgz_sha" > "${dest}/data.tgz.sha256"
  chmod 600 "${dest}/data.tgz" "${dest}/data.tgz.sha256"

  cfg_sha="missing"
  if [ -f "${dest}/config.json" ]; then
    cfg_sha="$(sha256sum "${dest}/config.json" | awk '{print $1}')"
  fi

  cat > "${dest}/manifest.env" <<EOF
SERVICE=${svc}
TIMESTAMP=${ts}
BACKUP_TYPE=full-online
TAR_EXIT_CODE=${tar_rc}
DATA_TGZ_BYTES=${tgz_bytes}
DATA_TGZ_SHA256=${tgz_sha}
CONFIG_SHA256=${cfg_sha}
EOF
  chmod 600 "${dest}/manifest.env"

  echo "backup OK: ${svc} bytes=${tgz_bytes} sha256=${tgz_sha:0:16} config_sha=${cfg_sha:0:16} tar_rc=${tar_rc}"

  if [ "$KEEP" -gt 0 ]; then
    # Prune only full-* directories older than the newest KEEP entries.
    mapfile -t FULL_DIRS < <(find "$backup_base" -maxdepth 1 -mindepth 1 -type d -name 'full-*' -printf '%f\n' | sort -r)
    if [ "${#FULL_DIRS[@]}" -gt "$KEEP" ]; then
      for ((i=KEEP; i<${#FULL_DIRS[@]}; i++)); do
        old_dir="${backup_base}/${FULL_DIRS[$i]}"
        rm -rf "$old_dir"
        echo "pruned old full backup: ${old_dir}"
      done
    fi
  fi
}

for svc in "${SERVICES[@]}"; do
  backup_one "$svc"
done
REMOTE_EOF
