# 宿主机调优基线（10亿 TPM）

新服务器迁移时必须套用本目录的调优基线；数值是 2027-01-02 在 OVH 生产机上
验证过的线上值（记录见 `docs/ovh-deployment.md`「10亿 TPM 容量调优」）。

## 适用前提

- 目标：≈4,750 RPM（79 RPS）、峰值 400–1,000+ 并发 SSE 长流、单请求体最大
  ~12 MiB、10 Gbps 网卡。流量远低于此时不强制，但套用无害。
- 链路：客户端 → Nginx（宿主机）→ new-api → Rust `apb-gateway` → Go APB 槽位。

## 一键套用

```bash
sudo deploy/tuning/apply-host-tuning.sh --with-gateway-mem
```

脚本幂等，所有被改文件先备份到 `~/backups/tuning-<ts>/`（含 sysctl 改前值）。

## 基线内容

1. **内核**（`99-apb-tuning.conf` → `/etc/sysctl.d/`，即时生效）：
   `somaxconn`/`tcp_max_syn_backlog` 16384、`netdev_max_backlog` 8192、
   `ip_local_port_range` 10240-65535、`rmem_max`/`wmem_max` 16 MiB、
   `tcp_wmem` max 16 MiB（默认 4 MiB 是 SSE 长流的真实瓶颈）、
   `tcp_slow_start_after_idle 0`（keepalive 空闲后不再慢启动）。
2. **Nginx**：`worker_rlimit_nofile 262144`、`worker_connections 32768`、
   `multi_accept on`；`newapi_backend`/`proapi_backend` upstream
   `keepalive 4096`。`nginx -t` 通过后 graceful reload，零断连。
3. **网关内存**：`apb-gateway` 容器 `mem_limit/memswap 2g`（compose 基线
   已入库；`--with-gateway-mem` 只对旧 512m 容器做 `docker update`，不重启）。

## 验收（迁移后必做）

```bash
sysctl -n net.core.somaxconn net.core.netdev_max_backlog net.ipv4.tcp_wmem
grep 'Max open files' /proc/$(pgrep -x nginx | head -1)/limits   # 期望 262144
docker inspect account-pool-balancer --format '{{.HostConfig.Memory}}'  # 期望 2147483648
# 双别名入口（从 new-api 容器内）：
wget -qO- http://account-pool-balancer:8790/healthz
wget -qO- http://opendesign-balancer:8790/healthz
```

## 已知边界

- `somaxconn`/SYN backlog 只影响 **apply 之后新建** 的 listen socket；
  Nginx reload 继承旧 socket，需一次完整 restart 才吃到新 backlog。
   backlog 4096 在目标流量下不是瓶颈，不值得为它制造停机。
- 本基线只管宿主机/入口；Go APB 进程内锁与缓冲契约见
  `.trellis/spec/backend/mistral-capacity.md`，容器内存/GOMEMLIMIT 见
  `docker-compose.bluegreen.yml` 与 `.env`（`ODB_MEMORY_LIMIT=12g`）。
