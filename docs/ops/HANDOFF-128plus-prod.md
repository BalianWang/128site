# 128PLUS 生产交接文档（HANDOFF）

> **取证窗口**：2026-12-28 16:39–16:45 CST。本文所有结论均在 VPS（`ubuntu@43.155.232.99`，`ssh -i ~/.ssh/id_ed25519`）与本地 Mac 上现场执行命令取得；拿不到实证的写 `TODO(待核)`，未凭记忆补写。
> **本文进仓库**（`docs/ops/`）；财务/审计类报告仍在工作区外的 `backups/`，不入库。
> **维护约定**：任何一次发布后更新 §1 版本号、§6 备份清单、§14 未闭合事项。

---

## 1. 一页速览

| 项 | 值 |
|---|---|
| 站点 | https://128plus.com —— ChatGPT Plus/Pro 代充（数字商品 + 支付宝）。底座为 `dujiao-next`，仓库 `git@github.com:BalianWang/128site.git`（个人 fork，`main`） |
| 当前版本 | 镜像 **`dujiao-next:257afecf`**（id `ea5daba3973f`，103 MB）；源码提交 `257afecf`（实测 2026-12-28 16:39 CST） |
| 容器 | `dujiao-next-app-1` **healthy**、`restarts=0`、started `2026-12-28T08:26:12Z`；同栈 `dujiao-next-redis-1` healthy（实测 16:43 CST） |
| 域名解析 | `128plus.com` 与 `www.128plus.com` → `43.155.232.99`（`dig @223.5.5.5` / `@8.8.8.8` 一致）。⚠️ 本机 Mac 的 DNS 被代理接管（本地解析到 `198.18.0.x` 假 IP），核对解析必须用公共 DNS（实测 16:41 CST） |
| 后台入口 | `/dj-mgmt-96d3486b/`（`config.yml: web.admin_path`），实测 200（实测 16:43 CST） |
| 健康探针 | `/health` 200 15B、`/ready` 200 133B（实测 16:43 CST） |
| **负责人真空位** | 无值班表、无 oncall、无第二管理员账号；VPS 只有 `ubuntu` 单账号、GitHub 只有个人 fork、凭据只在一台机器上。**交接后第一件事：指定第二持有人并建立双人复核**（TODO(待核)：由 owner 决定人选） |

---

## 2. 机器与接入

**主机**（实测 16:39 CST）
```
Linux VM-0-9-ubuntu 6.8.0-124-generic #124-Ubuntu SMP PREEMPT_DYNAMIC x86_64
Ubuntu 24.04.4 LTS (noble) / 虚拟化 kvm（腾讯云：存在 qcloud stargate agent、hostname VM-0-9-ubuntu）
2 vCPU · AMD EPYC 9754 · 内存 3659 MB（available 2754 MB）· swap 1987 MB（用 67 MB）
/dev/vda2 59G，已用 30G，可用 28G（53%）
时区 Asia/Shanghai (+0800)，NTP active，时钟已同步
uptime: up 21 weeks, 5 days
出口 IP: 43.155.232.99（curl api.ipify.org）
```
- 机型/规格/计费方式需在云控制台确认 → `TODO(待核)`。

**接入方式**（实测 16:41 CST）
```
ssh -i ~/.ssh/id_ed25519 ubuntu@43.155.232.99      # 日常入口，22/tcp
```
| 项 | 现状 |
|---|---|
| 用户名 | `ubuntu`（`~/.ssh/authorized_keys` 1 条公钥，107 B） |
| 密码登录 | ⚠️ **仍然开启**：`/etc/ssh/sshd_config` 有 `PasswordAuthentication yes`、`PermitRootLogin yes`（实测）。密码登录未禁，root 可直接登 |
| sudo | `ubuntu` 为 **NOPASSWD: ALL**（`sudo -n -l` 实测） |
| 堡垒机 | 无 |
| 安全组 / 云防火墙 | 机器内 `ufw` = **inactive**（实测 16:42 CST），因此边界完全依赖云侧安全组 → `TODO(待核)`（需控制台确认是否有 22/80/443 白名单） |
| 后台管理员凭据 | `/opt/dujiao-next/ADMIN_CREDENTIALS.txt`，`600 ubuntu:ubuntu`，字段 `admin_path / username / password`。**只写位置，不在任何文档/聊天/仓库里出现明文** |
| 应用密钥 | 全在 `/opt/dujiao-next/config.yml`（`600 ubuntu:ubuntu`），见 §7 |

> 交接建议（未执行，需 owner 批准）：关 `PasswordAuthentication`、关 `PermitRootLogin`、确认安全组 22 白名单、为接手人各发一把独立密钥。

---

## 3. 网络与入口

**反代链路**（实测 16:40–16:43 CST）
```
Internet → :80/:443 → dupdup-caddy-1 (caddy:2.10-alpine, network dupdup_dupdup)
            → reverse_proxy 172.18.0.1:6682
              → 宿主 172.18.0.1:6682 / 127.0.0.1:6682
                → dujiao-next-app-1 :8080 (user 1000:1001)
```
- 直连 `/health`（6682）= 200，经 Caddy = 200（实测）。Caddy `reverse_proxy` 目标写作 `172.18.0.1:6682`，即宿主 bridge 网关——**这是 app 端口同时发布到 `172.18.0.1` 的原因**，别当成多余映射删掉。
- Caddyfile：`/opt/dupdup/releases/72ce6aeae7207e0c6e20cd916ca3a42ee92de77e/deploy/vps/Caddyfile`（只读挂载，全文 32 行）。128plus 段第 20–28 行：`request_body max_size 20MB` + `header -Server` + `reverse_proxy 172.18.0.1:6682`；第 30–32 行：`www.128plus.com { redir https://128plus.com{uri} permanent }` ← **www→主域 301 就配在这里**。
- ⚠️ Caddyfile 属于 DupDup 的 release 目录，128plus 只是同 Caddy 上的第二个站点；改它等于改 DupDup 的发布物，需与 DupDup 侧同步。
- TLS：Let's Encrypt（`issuer CN=YE1`，`subject CN=128plus.com`，notAfter **2027-03-22**），证书在 Caddy 卷 `dupdup_caddy_data` → `/data/caddy/certificates/acme-v02.api.letsencrypt.org-directory/{128plus.com,www.128plus.com}`；**续期由 Caddy 内建 ACME 自动完成**，无 cron（实测 16:41 CST）。
- 端口：宿主监听 22、80、443（Caddy）、6681（`dupdup-api-gateway-1`）、6682（app）、24224（fluent-bit）；Caddy admin 2019 未发布；Redis 6379 只在容器网络内。
- **8080 / 18080 当前无任何监听**（实测 16:40 CST，与历史"被 infra 占用"不同）。预检端口仍建议用 **16682**：`docker run --rm -p 127.0.0.1:16682:8080 …`，避免和将来复用的 8080 撞车。

---

## 4. 部署形态

`ls -la /opt/dujiao-next`（实测 16:40 CST）

| 路径 | 权限/大小 | 说明 |
|---|---|---|
| `docker-compose.yml` | 644，2057 B | 部署唯一事实源；另有 21 份 `docker-compose.yml.bak-<旧sha>` |
| `config.yml` | **600** ubuntu:ubuntu，2845 B | 应用配置（密钥全在此）；另有 5 份 `config.yml.bak-*` |
| `ADMIN_CREDENTIALS.txt` | **600** | 后台账号密码（见 §2） |
| `data/db/` | 750，51M | `dujiao.db` 2.4M + `-wal` 4.1M + `-shm` 32K + `backups/` |
| `data/logs/` | 750，12M | `app.log` 单文件 |
| `data/uploads/` | 750，空 | 目前无上传内容 |
| `data/redis/` | 27M | Redis AOF/RDB |
| `backups/` | 69M | 发布回执 `deploy-*.md`、`daily/` 每日库备份、镜像 tar.gz |
| `redis/redis.conf` | **600** | 含 `requirepass`，healthcheck 从该文件读密码 |
| `scripts/` | `backup-sqlite-daily.sh` 755、`verify-deploy-state.sh` 755、`gpt-recharge-open-sale.sh` **711** | 开售脚本故意不可读，防误用 |

**compose 关键字段**（`docker compose config` 实测）
```yaml
app:
  image: dujiao-next:257afecf   # tag = 源提交短 sha（8 位）
  pull_policy: never            # 镜像由本地 import，绝不拉远端
  restart: unless-stopped
  init: true / stop_grace_period: 20s
  user: "1000:1001"
  security_opt: [no-new-privileges:true] / cap_drop: [ALL]
  ports: ["127.0.0.1:6682:8080", "172.18.0.1:6682:8080"]
  volumes: [./config.yml:/app/config.yml:ro, ./data/db:/app/db,
            ./data/uploads:/app/uploads, ./data/logs:/app/logs]
  deploy.resources.limits: {cpus: "1.00", memory: 1G}
  healthcheck: wget -qO- http://127.0.0.1:8080/health   # 只做 liveness，别改成 /ready
  logging: json-file 10m × 3
redis: image redis:7-alpine, user 1000:1001, limits 0.25 CPU / 256M
networks: dujiao (bridge, 172.30.0.0/24)
```
- 容器内路径：`/app/dujiao-next`（二进制）、`/app/config.yml`（ro）、`/app/db`、`/app/logs`、`/app/tmp`、`/app/uploads`；前端已用 `-tags fullstack` 编进二进制，**没有 `/app/web` 目录**（实测镜像内 `ls /app`）。
- **为什么 `user: 1000:1001` 且 `/app/tmp` 是 0700**：SQLite 需要在 `TMPDIR` 写临时文件；2026-12-27 曾因 `/tmp` 按 umask 落成 0755 root:root 触发 `SQLITE_IOERR_GETTEMPPATH`(6410) → 下单 500。现在三条不变量为：`/tmp` = `drwxrwxrwt root:root`、`/app/tmp` = `drwx------ 1000:1001`、`TMPDIR=/app/tmp`（实测 16:44 CST：`TMPDIR=/app/tmp`，两处 `touch` 均成功）。
- 容器健康检查当前 `FailingStreak=0`，最近三次 exit 0（实测）。

---

## 5. 发布流程（可直接照抄）

约定：**镜像 tag = 源提交短 sha（8 位）**，回滚 = 换回旧 tag。全部步骤在 Mac 上执行（构建机是 Apple Silicon，产物必须 `GOOS=linux GOARCH=amd64`）。

```bash
# 0) 前置：干净工作树 + 门禁全绿
cd /Users/wsd/Data/128plus/128site && git status --porcelain && git log --oneline -1
go vet ./... && go test ./... -count=1
go test -race ./internal/modules/gptrecharge/... ./internal/modules/order/...
(cd frontend/user && pnpm test:unit && pnpm test:dom && pnpm build)
(cd frontend/admin && pnpm test && pnpm run build:fullstack)

# 1) 一键构建（脚本见 backups/build/build-*.sh，改 SHA 即可复用）
cp /Users/wsd/Data/128plus/backups/build/build-257afecf.sh /tmp/build.sh && bash /tmp/build.sh
#   内部：PATH 前置 /tmp/node24/bin:/tmp/pnpmbin（Node 必须是 24.21.0；系统默认 v22.23.2 不可用）
#   → user pnpm run build → admin pnpm run build:fullstack → 拷到 internal/web/dist/{user,admin}
#   → env -u DYLD_LIBRARY_PATH CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOTOOLCHAIN=go1.26.5 \
#       go build -tags "release,fullstack" -trimpath -ldflags "-s -w" -o backups/build/dujiao-next-linux-amd64 ./cmd/...
#   期望：dujiao-next-linux-amd64 ≈ 64,274,594 B；strings 命中 112800 ≥ 1 次；末行 PACKAGE_OK

# 2) 打 rootfs（三不变量由脚本强制）
cd /Users/wsd/Data/128plus/backups/build && python3 pack_rootfs.py   # → image-rootfs.tar.gz ≈ 26.9 MB
sha256sum image-rootfs.tar.gz   # 记下前 16 位，部署后比对

# 3) 传包
scp -i ~/.ssh/id_ed25519 image-rootfs.tar.gz ubuntu@43.155.232.99:/opt/dujiao-next/backups/
#   大包经 CDN 中转时偶发 reset：curl 一律带 --retry 5 --retry-all-errors

# 4) 导入镜像（WORKDIR/ENV/CMD 必须在 import 时给）
ssh -i ~/.ssh/id_ed25519 ubuntu@43.155.232.99 '
  cd /opt/dujiao-next && SHA=$(git -C /Users/wsd/Data/128plus/128site rev-parse --short=8 HEAD 2>/dev/null || echo MANUAL)
  docker import -c "WORKDIR /app" -c "ENV TMPDIR=/app/tmp" -c "CMD [\"/app/dujiao-next\"]" \
    backups/image-rootfs.tar.gz dujiao-next:$SHA
  docker image inspect dujiao-next:$SHA --format "id={{.Id}} size={{.Size}}"'   # id 短 12 位，如 ea5daba3973f

# 5) 备份 → 换 tag → 重建
ssh -i ~/.ssh/id_ed25519 ubuntu@43.155.232.99 '
  cd /opt/dujiao-next
  TS=$(date -u +%Y%m%dT%H%M%SZ); cp data/db/dujiao.db data/db/backups/dujiao.db.pre-$NEW.$TS.raw
  cp data/db/dujiao.db-wal data/db/backups/dujiao.db.pre-$NEW.$TS-wal.raw
  cp data/db/dujiao.db-shm data/db/backups/dujiao.db.pre-$NEW.$TS-shm.raw
  python3 -c "import sqlite3;s=sqlite3.connect(\"file:data/db/dujiao.db?mode=ro\",uri=True);d=sqlite3.connect(\"data/db/backups/dujiao.db.pre-$NEW.$TS.consistent\");s.backup(d);print(d.execute(\"pragma integrity_check\").fetchone()[0])"
  cp docker-compose.yml docker-compose.yml.bak-$(docker inspect -f "{{.Config.Image}}" dujiao-next-app-1 | cut -d: -f2)
  sed -i "s|image: dujiao-next:.*|image: dujiao-next:$NEW|" docker-compose.yml
  docker compose up -d --force-recreate app && sleep 20
  docker inspect -f "restarts={{.RestartCount}} health={{.State.Health.Status}}" dujiao-next-app-1
  docker logs --since 5m dujiao-next-app-1 2>&1 | grep -cE "level=(error|warn)"   # 期望 0'

# 6) 冒烟（最低限度）
for p in / /products /recharge /guest/orders /about /faq /dj-mgmt-96d3486b/ /health /ready; do
  curl -s -o /dev/null -w "$p %{http_code}\n" https://128plus.com$p; done
curl -s https://128plus.com/api/v1/gpt-recharge/plans    # 库存/可售必须与库内一致
```
- 期望：入口包 `assets/index-*.js` 与本地 `internal/web/dist/user/assets/index-*.js` **逐字节一致**（`sha256sum` 比对），否则说明 dist 没拷对。
- 部署后写 `backups/deploy-<sha>.md`（VPS 侧）与工作区 `backups/RELEASE-<sha>.md`（本地）。

---

## 6. 回滚与恢复

**回滚（一行）**
```bash
cd /opt/dujiao-next && cp docker-compose.yml.bak-a23ec592 docker-compose.yml && docker compose up -d --force-recreate app
```
- 旧镜像仍在本地（`dujiao-next:a23ec592` = `70fcdf8e591f`，实测），`pull_policy: never` 不会去拉远端，回滚秒级。
- 回滚后必须重跑 §5 第 6 步冒烟；镜像里嵌的前端是旧的，属预期。

**数据库恢复（WAL 模式，必须连 `-wal`/`-shm` 一起处理）**
```bash
cd /opt/dujiao-next
docker compose stop app                                    # 必须先停，否则写到旧 inode
cp data/db/dujiao.db data/db/dujiao.db.broken.$(date -u +%Y%m%dT%H%M%SZ)
# 只还原「一致性快照」：它已包含 WAL 内容，覆盖后必须删掉旧的 -wal/-shm
cp data/db/backups/dujiao.db.pre-257afecf.20261228T082451Z.consistent data/db/dujiao.db
rm -f data/db/dujiao.db-wal data/db/dujiao.db-shm
chown 1000:1001 data/db/dujiao.db
python3 -c "import sqlite3;print(sqlite3.connect('data/db/dujiao.db').execute('pragma integrity_check').fetchone()[0])"   # ok
docker compose up -d app
```
> **直接覆盖 `dujiao.db` 而不删 `-wal`/`-shm` = 拿旧库回放新 WAL，会得到"半新半旧"的库**；这是本项目最容易犯的错。`.raw` 系列（含 `-wal.raw`/`-shm.raw`）只有在按"同一时刻整套文件"还原时才可用。

**最近三份可用备份**（`ls -lh` 实测 16:40 CST）
```
/opt/dujiao-next/backups/daily/dujiao-20261228.db                          2.4M  2026-12-28 03:30（每日定时，最新）
/opt/dujiao-next/data/db/backups/dujiao.db.pre-257afecf.20261228T082451Z.consistent  2.4M  发布前一致性快照（推荐）
/opt/dujiao-next/data/db/backups/dujiao.db.pre-cdk5.20261228T063224Z.consistent      2.4M  更早发布前快照
（配套原始件：…pre-257afecf.20261228T082451Z.{raw,-wal.raw,-shm.raw}）
```

---

## 7. 配置项地图（`/opt/dujiao-next/config.yml`，600）

| 段 | 作用 | 敏感键（只给键名） |
|---|---|---|
| `app` | `secret_key`、`totp_issuer` | `app.secret_key` |
| `server` | `host 0.0.0.0`、`port 8080`、`mode release`、`trusted_proxies`（127.0.0.1/32、::1/128、**172.30.0.0/24**） | — |
| `log` | `dir ""`（= app 目录）、`filename app.log`、`max_size_mb 20`、`max_backups 3`、`max_age_days 14`、`compress true` | — |
| `database` | `driver sqlite`、`dsn`、`pool.max_open_conns 1 / max_idle_conns 1` | `database.dsn` |
| `jwt` / `user_jwt` | 后台 / 买家 token（`expire_hours 24`、`max_session_hours 168`、`remember_me_expire_hours 168`） | `jwt.secret`、`user_jwt.secret` |
| `bootstrap` | 初始管理员 | `bootstrap.default_admin_password`（22 位） |
| `redis` / `queue` | `host redis:6379`、`db 0 / db 1`、`prefix dj`、`concurrency 4`、`upstream_sync_interval 5m` | `redis.password`、`queue.password`（同值） |
| `email` | `smtp.resend.com:465`、`use_ssl true`、`from noreply@128plus.com`、`verify_code{expire 10m, interval 60s, max_attempts 5, length 6}` | `email.password` |
| `order` | `payment_expire_minutes 15`、`max_refund_days 30` | — |
| `web` | `admin_path /dj-mgmt-96d3486b` | — |
| `cors` | `allowed_origins` 两个主域、`allow_credentials`(bool) | — |
| `gpt_recharge` | `enabled true`、`product_id "3"`、`epay_channel_id 1`、`epay_version v1`、`merchant_base_url`、`merchant_contract_version`、`challenge_ttl_minutes 10`、`submit_allowed true` | `merchant_api_key`(57)、`aes_secret`、`contact_index_secret`、`recovery_code_secret`、`card_secret_key`、`card_secret_fingerprint_key`、`card_secret_key_version`(v1)、`csrf_secret` |

**改完什么时候生效**
- `config.yml` 只在进程启动时读取 → **任何改动都必须 `docker compose up -d --force-recreate app`**，`docker restart`/`docker logs` 都不能证明新配置已生效（改完用 `/api/v1/public/config` 或后台页面回读验证）。
- 业务开关**不在** config.yml，而在库里 `settings` 表，改完**热生效**（实测两行）：
```json
gpt_recharge_sale_switch   {"enabled": true, "operator": "admin:1", "reason": "真付联调 Plus ¥128", "updated_at":"2026-12-27T10:18:49Z"}
gpt_recharge_submit_breaker{"open": false, "recovered_at":"2026-12-27T10:18:43Z", "streak":{"40012":0,"40022":0,"throttle_42902":0,"upstream_5xx":0}}
```
即「能不能卖」= `config.enabled` × `sale_switch.enabled` × `breaker.open==false` × 卡池 `available>0` × 套餐 `saleable`，四层都真才可下单。
- `verify_code` 口径：10 分钟有效、60 秒发送间隔、5 次尝试、6 位。

**哪些改动会导致「升级即起不来」**（按事故成本排序）
1. 换 `card_secret_key` / `card_secret_fingerprint_key` 且不加 `key_version` 迁移 → 存量卡全部解不开（现在 6 张全是 `v1`）。
2. 换 `aes_secret` / `contact_index_secret` / `recovery_code_secret` → 存量订单的联系方式索引、找回码失效。
3. `database.pool.max_open_conns` > 1 → SQLite 写锁报错。
4. `server.trusted_proxies` 少了 `172.30.0.0/24` → 买家 IP 全变成容器网关，限流/风控/审计失真。
5. `log.dir` 改成不存在或不可写的目录 → 启动即失败（镜像内只有 `/app` 可写）。
6. `redis.host/port/password` 与 `redis/redis.conf` 不一致 → `depends_on: service_healthy` 卡住，容器永远起不来。
7. 改 `web.admin_path` 忘记同步 Caddy/书签 → 后台 404（不致命但会被当成"挂了"）。
8. `config.yml` 权限变成非 600 或属主非 ubuntu → 容器内 uid 1000 读不到，启动报配置错误。

---

## 8. 数据与资金面

**库**：`/opt/dujiao-next/data/db/dujiao.db`（容器内 `/app/db/dujiao.db`），**WAL** 模式、page_size 4096（实测 `PRAGMA journal_mode`）。共 **69 张表**，与资金相关的：

| 表 | 用途 | 当前行数（实测 16:41 CST） |
|---|---|---|
| `orders` | 订单主表 | 34（`canceled` 32 / `refunded` 2，**0 完成、0 收入**） |
| `payments` | 支付尝试（易支付） | 14 |
| `gpt_recharge_tasks` | 代充任务（状态机 + `frozen_reason`） | 5（全 `closed`） |
| `gpt_recharge_receipts` | 上游回执/实收证据 | **0** |
| `gpt_recharge_events` | 任务事件流（含 `recheck_flag_cleared`） | 见上，随任务产生 |
| `card_secrets` | 卡密（充值用途加密） | 7 行 / **6 行存活** |
| `card_secret_batches` | 卡批次（`batch_no`、`total_count`、`purpose`） | 3 |
| `authz_audit_logs` | 后台敏感操作审计（列名 **`detail_json`**） | 7 |
| `settings` | 业务开关/迁移标记 | 12 |
| `products` / `product_skus` | 商品与 SKU | 3 / 6 |

**卡密存储**：`card_secrets.secret` = 密文（现 6 张均为 **90 字节 / `key_version='v1'`**）+ `fingerprint` = HMAC 指纹（64 hex）+ `key_version`。加密 key 与指纹 key 是**两把独立密钥**（`card_secret_key` / `card_secret_fingerprint_key`），只有同时拿到两把才能"解密 + 校验"。**卡密明文绝不可落库、落日志、落仓库、落聊天**：抽查 `app.log` 卡密模式命中 0（实测）。
> 例外需待核：`card_secrets` 里有一行 `id=7`（冒烟临时卡，`2026-12-28 08:29:19Z` 已软删除，`deleted_at` 有值），`purpose=''`、`key_version=NULL`、`secret` 21 字节明文存的是探测串。看起来是「普通用途卡按设计明文、只有 `gpt_recharge` 用途才加密」→ `TODO(待核)`（读 `internal/modules/cardsecret` 确认后，建议由 owner 批准物理清理该软删除行）。

**库存与价目**（`/api/v1/gpt-recharge/plans` 实测 16:42 CST，与库内一致）
```
PRO50 3128.00 available=0 saleable=false
PRO20 1128.00 available=0 saleable=false
PRO5   658.00 available=0 saleable=false
PLUS   128.00 available=6 saleable=true
```
- `product_skus`：`PLUS 128`(id 3)、`PRO5 658`、`PRO20 1128`、`PRO50 3128`；卡池 6 张全部 `product_id=3 / sku_id=3 / purpose=gpt_recharge / status=available`，`reserved=0`。`manual_stock_total` 均为 0（库存由卡池而非手工数决定）。
- 历史订单全是失败/退款样本：**10 张 gpt 单全 `canceled`、0 receipt、0 fulfillment**，即生产主链路**从未真实跑通一次**。任何"已验收"的表述都不成立，口径只能是"工程闭环、未经生产实证"。

---

## 9. 上下游依赖

| 依赖 | 配置（掩码） | 关键口径 |
|---|---|---|
| **易支付（支付宝）** | 渠道 id=1 `支付宝（易支付）` active；`gateway_url https://zpayz.cn/`、`api_path /api.php`、`epay_version v1`、`sign_type MD5`、`merchant_id 2026…1468`、`merchant_key <masked len=32>`（存 `payment_channels.config_json`，**不在 config.yml**） | 异步通知 `POST/GET https://128plus.com/api/v1/payments/callback`（实测：带参 POST 返回纯文本 `fail`=验签失败，空参 404）；`return_url https://128plus.com/pay` **只用于跳回，不能作为支付成功依据**；**平台无退款 API → 只能人工原路退**，流程见 `docs/ops/gpt-recharge-manual-refund.md`。渠道 2 `微信（易支付）` 已建但 `is_active=0` |
| **上游 merchant（代充）** | `merchant_base_url https://admin-lm.zdhxylc.shop/api/v1`、`merchant_contract_version zdhxylc-merchant-v1`、`merchant_api_key <masked len=57>`、`aes_secret/contact_index_secret/recovery_code_secret <masked>` | 提交 `POST /third-party/orders/direct`、查单 `POST /third-party/orders/query`（代码实测）；**只接受 Free 账号**，在订账号在下单前就被拒（前端红点 + 服务端拒单）；**上游无"余额/卡库存"查询能力** → `TODO(待核)`（无公开文档） |
| **Resend 邮件** | `smtp.resend.com:465`、`use_ssl true`、`username resend`、`from noreply@128plus.com`、`email.password <masked len=38>`（唯一的 key 存放地） | 额度 100 封/天、3000 封/月 → `TODO(待核)`（需登录 Resend 控制台看当前用量）；验证码 10 分钟有效 |
| **ChatGPT 私有接口（账号探测）** | 代码内 `defaultBaseURL https://chatgpt.com`、超时 2s、UA 伪装 Chrome/131 | 探测路径 `GET /backend-api/me`、`/backend-api/accounts/check/v4-2023-04-27`、`/backend-api/subscriptions`；**探测失败即拒售**（宁可少卖，不卖错） |
| Redis | 容器网络内 `redis:6379`，`requirepass` 在 `redis/redis.conf`（600） | 队列 asynq（`db 1`）+ 限流/CSRF（`db 0`），`upstream_sync_interval 5m` |

---

## 10. 运维日常

```bash
# 只读排查（全部无需写库）
ssh -i ~/.ssh/id_ed25519 ubuntu@43.155.232.99
docker ps --filter name=dujiao-next --format "{{.Names}} {{.Status}} {{.Image}}"
docker inspect -f "restarts={{.RestartCount}} health={{.State.Health.Status}}" dujiao-next-app-1
docker logs --since 30m dujiao-next-app-1 2>&1 | grep -E "level=(error|warn)" | tail -20
tail -50 /opt/dujiao-next/data/logs/app.log
curl -s https://128plus.com/health; curl -s https://128plus.com/ready
curl -s https://128plus.com/api/v1/gpt-recharge/plans | python3 -m json.tool
curl -s https://128plus.com/api/v1/public/config | head -c 400
# 读库（宿主无 sqlite3 CLI，用 python3 只读打开，绝不写）
python3 -c "import sqlite3;c=sqlite3.connect('file:/opt/dujiao-next/data/db/dujiao.db?mode=ro',uri=True);print(c.execute('select status,count(*) from orders group by status').fetchall())"
```
- **备份策略（实测）**：`dujiao-next-backup.timer` 每天 **03:30** 触发 `scripts/backup-sqlite-daily.sh` → 用 SQLite 在线 backup API 写 `backups/daily/dujiao-YYYYMMDD.db` 并做 `integrity_check`，保留 **KEEP_DAYS=7** 份。当前只有 3 份（12-26/27/28），最后一次 `status=0/SUCCESS`。
- 发布前另有手动一致性快照（`data/db/backups/*.consistent`），**保留策略未定，靠人管**。
- **日志**：`data/logs/app.log` 当前 **12 MB**，单文件；轮转由应用内 logger 做（`max_size_mb 20`、`max_backups 3`、`max_age_days 14`、`compress true`），**系统层无 logrotate 配置**（实测）。容器 stdout 走 json-file 10MB×3。
- **已知缺失**（都未修，别以为有）：
  - 告警只写本地日志（`gpt_recharge_alert` 类事件），**无外呼**（无 TG/邮件/webhook）→ 出事靠人看日志。
  - **无反向对账**：不与支付宝/上游主动对账，只依赖回调 + 主动查单。
  - **无指标端点**（无 Prometheus /metrics）。
  - 超管无 2FA、无 IP 白名单；`max_session_hours 168`。
- **已脱敏字段**：卡密（只出掩码/密文）、session/JWT（只存指纹）、买家联系方式（加密 + 索引哈希）、上游自由文本（进事件/告警前脱敏）。

---

## 11. 坑与禁止事项（重要）

**坑**
1. `docker logs` / `docker restart` **不能证明 config.yml 已生效**——只有 `--force-recreate` 才行；验证要看 `/api/v1/public/config` 或后台回读。
2. 在 Mac 上跑 Go/Rust/Swift 构建必须先 `env -u DYLD_LIBRARY_PATH`，否则链接到本机库、产物异常。
3. Node 必须 **24.21.0**：系统默认 `v22.23.2`，构建脚本靠把 `/tmp/node24/bin` 前置到 PATH 解决；`/tmp` 被清空就要重新准备。
4. rootfs 三不变量：`/tmp` 1777、`/app/tmp` 0700(1000:1001)、`ENV TMPDIR=/app/tmp`；少一个就是 6410 下单 500 事故复活。
5. `/app/{db,logs,uploads,tmp}` 必须属 `1000:1001`，否则容器起不来（日志只报权限，不报根因）。
6. SQLite 备份必须带 `-wal`/`-shm`；只拷 `.db` 会丢最近事务，覆盖时又回放旧 WAL。
7. 大包经 CDN 中转，**VPS 侧拉包偶发 reset**：`curl --retry 5 --retry-all-errors`；sha256 必须比对，别信"下载成功"。
8. 宿主无 `sqlite3` CLI，只有 `python3` 标准库；用 `file:…?mode=ro` 只读打开，别在线上开写连接。
9. `authz_audit_logs` 的明细列叫 **`detail_json`**，写成 `detail` 的查询会静默报错/取空。
10. 后台"普通卡导出"会**排除** `purpose=gpt_recharge` 的充值卡（返回"卡密不存在"），别把它当成库存丢了。
11. `www` 与主域共用同一 Caddyfile，改它等于改 DupDup 的发布物。
12. `gpt-recharge-open-sale.sh` 权限是 711（可执行不可读），故意如此。

**禁止**
- ❌ 直接改库改状态（`update orders set status=…`）：会绕过状态机、事件流和审计，一律走后台/脚本。
- ❌ 用 `return_url` 判支付成功：必须异步通知验签 + 主动查单。
- ❌ 把卡密明文、session、商户 key、管理员密码写进仓库 / 日志 / 聊天 / 工单；报告只写掩码。
- ❌ 在 `config.yml` 里换 `card_secret_*` / `aes_secret` 等密钥而不做数据迁移。
- ❌ 把 healthcheck 改成 `/ready`（会把上游抖动变成容器反复重启）。
- ❌ 用 `docker compose down` 做"重启"（会带走 redis 与网络，`down` 后 app 起不来是历史事故点）。

---

## 12. 交接验收清单（做完这 7 步算接手完成）

1. **登机器**：`ssh -i ~/.ssh/id_ed25519 ubuntu@43.155.232.99`，`docker ps` 看到 `dujiao-next-app-1 ... (healthy) ... dujiao-next:257afecf`。
2. **拉一次有效配置**：`cd /opt/dujiao-next && docker compose config | head -40`，确认 `image:`、`user: 1000:1001`、两条 6682 端口、四个 volume 都在。
3. **跑一次只读冒烟**：§5 第 6 步的 7 个路径全 200 + `/plans` 里 PLUS `available=6 saleable=true` 其余 0。
4. **找到三份备份**：`ls -lh backups/daily/ data/db/backups/ | head`，能指着说出哪份是"发布前一致性快照"。
5. **复述回滚**：不看文档念出 `cp docker-compose.yml.bak-a23ec592 docker-compose.yml && docker compose up -d --force-recreate app`，并说明"为什么不能只 `restart`"。
6. **读 runbook**：§13 五份仓库内 runbook 全读一遍，能说出"人工退款不收部分退、只退实收"和"复核只登记不放行"。
7. **确认边界**：知道"没有告警外呼、没有反向对账、没有 /metrics"，以及"真付一笔是唯一硬缺口"。

---

## 13. Runbook 索引

| 文档 | 位置 | 什么时候看 |
|---|---|---|
| 熔断与放行 | `docs/ops/gpt-recharge-breaker-runbook.md` | 上游 4xx/5xx 爆量、`breaker.open=true` |
| 开售检查表 | `docs/ops/gpt-recharge-open-sale-checklist.md` | 开关 `sale_switch` 开/关前后 |
| 验收矩阵 | `docs/ops/gpt-recharge-acceptance-matrix.md` | 每次上线前核对能力覆盖 |
| 人工退款 | `docs/ops/gpt-recharge-manual-refund.md` | 已收款但履约失败（只退实收、原路退、双人签注、24h SLA） |
| 冻结单复核 | `docs/ops/gpt-recharge-manual-review.md` | `frozen_reason` 非空、`recheck_inconclusive` |
| 发布记录法 | `backups/deploy-<sha>.md`（VPS）+ 工作区 `backups/RELEASE-<sha>.md` | 每次发布当天写，含镜像 id、备份名、冒烟要点、回滚命令 |

---

## 14. 未闭合事项（如实）

1. **生产主链路零实证**：10 张 gpt 单全 `canceled`、0 receipt、0 fulfillment。**必须真人真付一笔（PLUS 128）并留五类凭证**：① 订单号 + 页面状态截图（创建→支付→履约→结果）② 支付宝交易流水号 ③ 上游回执（订单/卡状态原始 JSON 或后端截图）④ 卡密核销记录（卡 id + 库存 6→5 前后对照）⑤ 若走人工：`frozen_reason`/`authz_audit_logs` 对应行 + 退款凭证。补齐前不得对外称"已验收"。
2. **审计发现的 Important 未修**：I-05（告警仅本地日志，无外呼）、I-06（无反向对账）、I-08（上游幂等无契约佐证，仓库缺 merchant-api 文档）、I-10（普通单无兜底扫描、无 reserved 孤儿清扫）、I-11（无指标端点）、I-12（主流程生产零样本）。
3. **Minor 未修**：M-R2-1（`export_available` 出库后审计写失败→卡已消耗但缺审计行）、M-R2-2（单卡 `UpdateCardSecret` PUT 未审计）、M-R2-3（文档行号漂移，已在正文修正）；原始 M-01…M-16 全部归后续批次。
4. **安全面**：超管 2FA / IP 白名单未立项（`PermitRootLogin yes` + `PasswordAuthentication yes` + `ufw inactive` 三处缺口见 §2，属待 owner 决定的整改项）。
5. **运维归属**：无值班人、无第二管理员、无备份异地副本（全部备份在同一块 `/dev/vda2` 上）→ `TODO(待核)`。
6. **文本身份**：本仓库提交 author 沿用 `balian <balian.wang1997@gmail.com>`，owner 已知情接受，**不要另造身份**。
7. **口径纠偏**：上一版文档写"假 token 下单 503"，实测（2026-12-28 16:29 CST 与前次）为 **body `status_code=400`（`请求参数错误` / `会话信息无效`）**，503 属"停售/未开通"口径，当前 PLUS `saleable=true` 不触发。以 400 为准。