#!/usr/bin/env bash
# apply-host-tuning.sh — apply the APB 10亿 TPM host tuning baseline to a server.
# Idempotent; backs up every file it touches. Safe to re-run.
#
# Usage (on the target host, from the repo root):
#   sudo deploy/tuning/apply-host-tuning.sh [--with-gateway-mem] [nginx-conf ...]
#
#   --with-gateway-mem   also `docker update --memory 2g --memory-swap 2g`
#                        the running account-pool-balancer gateway container
#                        (no restart). The compose baseline already carries 2g,
#                        this only aligns a container created with the old 512m.
#   nginx-conf           extra conf.d files whose upstream `keepalive N;`
#                        should be raised to 4096 (default: newapi.conf pro.conf
#                        when present).
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TS="$(date +%Y%m%d-%H%M%S)"
BK_ROOT=/home/ubuntu/backups
[ -d /home/ubuntu ] || BK_ROOT="$HOME/backups"
BK="$BK_ROOT/tuning-$TS"
mkdir -p "$BK"
echo "backup dir: $BK"

WITH_GW=0
CONFS=()
for arg in "$@"; do
  case "$arg" in
    --with-gateway-mem) WITH_GW=1 ;;
    *) CONFS+=("$arg") ;;
  esac
done

# ---- 1. kernel sysctl -------------------------------------------------------
SYSCTL_BEFORE="$BK/sysctl.before.txt"
sysctl net.core.somaxconn net.core.netdev_max_backlog \
  net.ipv4.tcp_max_syn_backlog net.ipv4.ip_local_port_range \
  net.core.rmem_max net.core.wmem_max \
  net.ipv4.tcp_rmem net.ipv4.tcp_wmem \
  net.ipv4.tcp_slow_start_after_idle > "$SYSCTL_BEFORE" 2>&1 || true
install -m 0644 "$HERE/99-apb-tuning.conf" /etc/sysctl.d/99-apb-tuning.conf
sysctl -p /etc/sysctl.d/99-apb-tuning.conf

# ---- 2. nginx ---------------------------------------------------------------
NGINX_CONF=/etc/nginx/nginx.conf
if [ -f "$NGINX_CONF" ]; then
  cp "$NGINX_CONF" "$BK/"
  if grep -q '^worker_rlimit_nofile' "$NGINX_CONF"; then
    sed -i 's/^worker_rlimit_nofile .*/worker_rlimit_nofile 262144;/' "$NGINX_CONF"
  else
    sed -i 's/^\(worker_processes .*\)/\1\nworker_rlimit_nofile 262144;/' "$NGINX_CONF"
  fi
  sed -i 's/\(worker_connections\) [0-9]*;/\1 32768;/' "$NGINX_CONF"
  grep -q 'multi_accept' "$NGINX_CONF" || sed -i 's/^events {/events {\n    multi_accept on;/' "$NGINX_CONF"

  if [ ${#CONFS[@]} -eq 0 ]; then
    for c in /etc/nginx/conf.d/newapi.conf /etc/nginx/conf.d/pro.conf; do
      [ -f "$c" ] && CONFS+=("$c")
    done
  fi
  for c in "${CONFS[@]}"; do
    [ -f "$c" ] || { echo "skip missing $c"; continue; }
    cp "$c" "$BK/"
    sed -i -E 's/^([[:space:]]*)keepalive [0-9]+;/\1keepalive 4096;/' "$c"
  done

  nginx -t
  systemctl reload nginx
  echo "nginx reloaded (graceful; listen backlog picks up somaxconn on next full restart)"
else
  echo "no $NGINX_CONF — skip nginx tuning"
fi

# ---- 3. gateway container memory --------------------------------------------
if [ "$WITH_GW" = 1 ] && docker ps --format '{{.Names}}' | grep -qx account-pool-balancer; then
  docker update --memory 2g --memory-swap 2g account-pool-balancer
  echo "gateway memory raised to 2g live (compose baseline must also say 2g)"
fi

echo "done. verify with: sysctl -n net.core.somaxconn net.ipv4.tcp_wmem; grep 'open files' /proc/\$(pgrep -x nginx | head -1)/limits"
