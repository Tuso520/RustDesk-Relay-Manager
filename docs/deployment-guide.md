# 分步部署手册（主服务器 + 地区中继节点）

> 本手册面向真实生产场景，按操作顺序编写。**先用下面的决策表选方案，再按对应章节操作。**
>
> | 你的情况 | 方案 | 一句话操作 |
> |---|---|---|
> | 主服务器**已在跑官方 rustdesk-server（Docker）** | **场景 A（原地迁移）** | `bash bootstrap.sh` 选 1（或 `./manage.sh migrate`）——保留 ID/Key/数据，客户端无感，失败自动回滚 |
> | 官方 hbbs/hbbr 是裸进程（systemd/pm2/screen） | 场景 B | 停旧进程 → 手动搬密钥/数据库 → `./manage.sh install` |
> | 全新服务器，第一次安装 | 场景 C | `bash bootstrap.sh` 选 2（或 `./manage.sh install`） |
> | 想零构建、机器上没有 Go/Rust 工具链 | 方案 3（GHCR 预构建镜像） | `bash bootstrap.sh` 选 3，直接用 `ghcr.io` 镜像 |
> | 只想尽快试一下，不想改现有服务 | 先看 §6 验证清单 + `disable-hook` | 随时可回纯官方行为 |
>
> **最傻瓜式入口**（新机器一条命令，自动完成环境检测→代码获取→官方服务识别→方案引导→部署→后续指引）：
>
> ```bash
> curl -fsSL https://raw.githubusercontent.com/Tuso520/RustDesk-Relay-Manager/main/bootstrap.sh | bash
> ```
>
> 配套参考：[deployment.md](deployment.md)（运维参考）、[upgrade.md](upgrade.md)（升级/回滚）、[api-v1.md](api-v1.md)（API）。

---

## 0. 架构与端口总览

```
                    ┌─────────────────── 主服务器（管理面 + 会合面）───────────────────┐
                    │  rrm-hbbs（官方 hbbs + 最小 Hook）──HTTP 127.0.0.1:18080──▶ rrm-manager │
                    │     ▲ 21115/21116(tcp+udp)/21118          │ YAML 配置 / Web 管理台      │
                    └─────┼────────────────────────────────────┴───────────────────────────┘
                          │ PunchHole/RelayResponse 下发选定的中继
        ┌─────────────────┼──────────────────┐
        ▼                 ▼                  ▼
  ┌──────────┐      ┌──────────┐      ┌──────────┐        节点服务器 = 各地区只跑官方 hbbr
  │ sg-01    │      │ my-01    │      │ th-01    │        （无 manager、无数据库、无管理台）
  │ 新加坡   │      │ 马来西亚 │      │ 泰国     │
  │ :21117   │      │ :21117   │      │ :21117   │
  └──────────┘      └──────────┘      └──────────┘
```

**端口清单（防火墙放行）**

| 端口 | 协议 | 服务 | 位置 | 说明 |
|---|---|---|---|---|
| 21115 | TCP | hbbs NAT 类型探测 | 主服务器 | 客户端连接测试 |
| 21116 | TCP+UDP | hbbs ID 注册/会合/打洞 | 主服务器 | **核心端口，UDP 必须放行** |
| 21118 | TCP | hbbs WebSocket（Web 客户端） | 主服务器 | 可选 |
| 21117 | TCP | hbbr 中继 | 每台节点 | 客户端实际中继流量 |
| 21119 | TCP | hbbr WebSocket 中继 | 每台节点 | Web 客户端中继，可选 |
| 18080 | TCP | relay-manager 管理 API | 主服务器 | **只监听 127.0.0.1，绝不对公网开放** |

> 主服务器如果同时跑 hbbr（本地兜底节点），额外放行 21117/21119。

---

## 1. 节点服务器部署（每台地区服务器，先做）

每台节点只跑**官方未修改的 hbbr**，不装任何本项目管理组件。逐台执行：

```bash
# 1) 准备目录与 compose 文件（在主服务器仓库里取文件）
mkdir -p /opt/hbbr && cd /opt/hbbr
# 将仓库 deploy/docker-compose.hbbr.yml 上传到该目录（scp / git clone 均可）

# 2) 启动官方 hbbr（固定版本 tag）
docker compose -f docker-compose.hbbr.yml up -d

# 3) 验证
docker logs hbbr --tail 5          # 应看到 "Listening on tcp :21117"
ss -lntp | grep 21117              # 端口在听
```

要点：

- 数据落在 `./hbbr-data/`（即容器 `/root`），含 hbbr 自己的密钥。**节点密钥不参与客户端验证**，客户端 Key 只看主服务器 hbbs 的 `id_ed25519.pub`。
- 如需强制 Key 验证一致性：把主服务器 `id_ed25519.pub` 的内容放入节点 `./hbbr-data/id_ed25519.pub`，或在 compose 环境变量里设 `ENCRYPTED_ONLY=1`。
- 建议节点防火墙只放行 21117（需要 Web 客户端中继再加 21119），其余全部拒绝。
- **节点地址清单要固定**：给每台节点一个稳定域名或直接用 IP，后面所有配置（`RELAY_SERVERS`、调度节点 `address`）必须用**同一份地址**，Hook 白名单按字符串匹配。

---

## 2. 场景 A：主服务器已在跑官方 Docker —— 原地迁移

前置条件：官方容器（镜像 `rustdesk/rustdesk-server`，命令 hbbs）正在运行，数据目录含 `id_ed25519`。

```bash
# 1) 把仓库放到主服务器（例如 /opt/rrm）
git clone https://github.com/<you>/rustdesk-relay-manager.git /opt/rrm
cd /opt/rrm

# 2)（可选但推荐）先在低峰期做一次全量备份脚本试运行
./scripts/backup.sh --help

# 3) 一键迁移（交互式确认；也可加 --yes）
./manage.sh migrate
```

`migrate` 自动完成（**失败任何一步自动回滚到旧官方容器**）：

1. 自动发现正在运行的官方 hbbs 容器及其数据目录、`-r` 中继列表；
2. 迁移前全量备份（`backups/pre-migration-*.tar.gz`）；
3. 复制 `id_ed25519`（客户端 Key 不变）+ `db_v2.sqlite3` 到 `data/hbbs/`，并做**密钥哈希前后校验**；
4. 停止并改名旧容器（`<原名>-pre-migration-rrm`，**永不删除**，随时可回退）；
5. 构建/启动 rrm 栈（hbbs + manager），继承原中继列表到 `RELAY_SERVERS`；
6. 验证：密钥哈希一致 → hbbs :21116 可连 → manager /readyz 就绪。

迁移完成后必须手动做的两件事：

```bash
# a) 记录首次生成的管理员密码（只显示一次）
./manage.sh logs relay-manager | grep -m1 'generated initial admin password'
# 没记下/已消费：./manage.sh set-password 交互设置新密码（≥10 字符）
# 也可 ./manage.sh admin-password 查看取回指引

# b) 打开管理台（SSH 隧道，不要公网暴露 18080）
#    在你自己的电脑上执行（macOS / Linux / Windows PowerShell 通用），保持该终端不关：
ssh -N -L 18080:127.0.0.1:18080 user@master-server
#    浏览器访问 http://127.0.0.1:18080 ，账号 admin + 上一步的密码
#    本机 18080 被占用时换本地端口：
#    ssh -N -L 18081:127.0.0.1:18080 user@master-server  → 浏览器 http://127.0.0.1:18081
```

> 原理：manager 只监听**服务器回环** `127.0.0.1:18080`（`server.listen` 校验拒绝公网 IP），
> 公网完全摸不到。`-L` 把**你本机**的回环端口经 SSH 加密转发到服务器回环；`-N` 表示只转发、
> 不开远程 shell。关掉该终端隧道即断，管理台随即不可达——这就是"不公网暴露"的含义。

**回退路径（保留到验证完成后再清理旧容器）**：

```bash
./manage.sh stop
docker rename <旧容器>-pre-migration-rrm <旧容器>
docker start <旧容器>
```

> 官方 hbbs 为**裸进程**（场景 B）：先停旧进程 → 手工把 `id_ed25519*`、`db_v2.sqlite3*` 拷入 `data/hbbs/` → `./manage.sh install --yes`，其余验证相同。官方进程使用的旧中继参数记下来，安装时填入 `.env` 的 `RELAY_SERVERS`。

---

## 3. 场景 C：全新主服务器安装

```bash
git clone https://github.com/<you>/rustdesk-relay-manager.git /opt/rrm && cd /opt/rrm
./manage.sh install            # 生成 .env、构建镜像、启动、打印初始管理员密码
./manage.sh status             # hbbs :21116 / manager :18080 应为 running
```

安装时需要提供的输入（都会写进 `.env`，权限 600）：

| 变量 | 说明 | 示例 |
|---|---|---|
| `RELAY_SERVERS` | **全部**中继节点地址（逗号分隔），也是 Hook 白名单与官方回退清单 | `rust-sg.example.com,rust-my.example.com:21117,rust-th.example.com` |
| `RRM_HOOK_TOKEN` | hook↔manager 共享令牌（自动生成） | 自动 |
| `RRM_GEOIP_LICENSE_KEY` | MaxMind GeoLite2 下载凭据（可选） | 见 §5 |
| `ENCRYPTED_ONLY` | `1` = 强制 Key 验证（推荐生产开启） | `1` |

---

## 4. 组服务器配置（主 + 多节点协同）

### 4.1 节点注册进调度器

节点服务器部署完成后，把每台节点录入 manager。两种方式任选：

**方式一：Web 管理台**（SSH 隧道打开）→ 中继管理 → 新建节点，逐台填写
（地址=节点域名/IP:21117、国家、区域、权重、是否备用）。

**方式二：直接编辑 `config/config.yaml` 的 `nodes:` 段**（保存即热生效，无需重启）：

```yaml
nodes:
  - id: sg-01
    name: 新加坡
    address: rust-sg.example.com:21117   # 必须与 RELAY_SERVERS 中的写法等价（Hook 白名单匹配）
    country: SG
    region: AS
    weight: 100        # 0-100，越大越优先（占 10% 权重）
    priority: 10       # 平分时的次序，越小越优先
    enabled: true
  - id: my-01
    name: 马来西亚
    address: rust-my.example.com:21117
    country: MY
    region: AS
    weight: 100
    priority: 10
```

> **一致性铁律**：`RELAY_SERVERS`（.env）与 `nodes[].address` 必须指向同一批节点。Hook 只会把 manager 返回的地址校验到 `RELAY_SERVERS` 白名单里，两边不一致会被拒绝并回退官方调度（日志可见 `outside the trusted list`）。

### 4.2 区域代价矩阵（调度核心）

按你的用户分布配置"某国用户 → 某节点"的网络代价（0-100，越小越优）。Web 管理台 → 调度策略 → 矩阵编辑；或直接写 YAML：

```yaml
regional_cost:
  CN:                    # 中国大陆用户（主用户群）
    sg-01: 10            # → 新加坡 10（最优先）
    my-01: 35
    th-01: 30
  SG: { sg-01: 5, my-01: 25, th-01: 40 }
  MY: { sg-01: 30, my-01: 5, th-01: 30 }
  TH: { sg-01: 40, my-01: 30, th-01: 5 }
  "*": { sg-01: 50, my-01: 50, th-01: 50 }   # 其它国家兜底
scheduler:
  default_node: sg-01     # 双端位置未知时的默认节点
  weights: { geography: 70, health: 20, node_weight: 10 }
```

组合算法：`区域代价 = 0.6×较差端 + 0.4×平均端`（对双端保守）；综合代价 = 区域 70% + 健康 20% + 配置 10%。**改完保存即热生效（约 1 秒），无需重启。**

### 4.3 定向规则（可选）

```yaml
scheduler:
  rules:
    - name: cn-to-sg-force      # 中国大陆用户一律走新加坡
      source_country: CN
      target_country: "*"
      node_id: sg-01
      mode: force               # force=强制；prefer=只是把该节点区域代价降为 cost 值
```

### 4.4 GeoIP 数据库（必配，否则按默认策略调度）

```bash
# 方式 A：MaxMind GeoLite2（免费注册，精度高）
#   .env 中设置 RRM_GEOIP_LICENSE_KEY=xxx，然后 Web 管理台 → GeoIP 管理 → 立即更新
# 方式 B：DB-IP Lite 免费库（无需注册；config/config.yaml）
#   geoip:
#     auto_update: true
#     update_url: "https://download.db-ip.com/free/dbip-country-lite-${YYYY-MM}.mmdb.gz"
#   ${YYYY-MM} 自动替换为当前 UTC 月份；月初新库未发布(404)时自动回退最多前 3 个月。
#   合规：CC BY 4.0 须署名 "IP geolocation data by DB-IP.com (https://db-ip.com)"
#   （见 THIRD_PARTY_NOTICES.md）。精度低于 MaxMind，够调度用。
# 方式 C：自备兼容 MMDB
#   config/config.yaml → geoip.database 指向文件路径；或 geoip.update_url 指向可下载的 mmdb(.gz) 地址
```

验证：Web 管理台 → 调度测试 → 输入一个真实公网 IP → 位置识别应显示国家与 `mmdb` 来源。

---

## 5. 客户端配置（唯一需要的改动）

所有客户端**只改两项**，中继服务器留空（由调度器决定）：

| 字段 | 值 |
|---|---|
| ID 服务器 | 主服务器域名/IP（迁移场景保持原值不变） |
| Key | 主服务器 `id_ed25519.pub` 内容（迁移场景**密钥原样保留，无需改动任何客户端**） |
| 中继服务器 | **留空** —— hbbs 会把调度的中继随 PunchHole/RelayResponse 下发 |

> 迁移场景客户端完全无感：ID/Key 不变、端口不变，客户端不需要任何操作。

---

## 6. 部署验证清单（逐项打勾）

```bash
# 1) 服务状态
./manage.sh status                     # manager 与 hbbs 均 running
curl -s 127.0.0.1:18080/readyz         # {"status":"ready",...}

# 2) 节点健康（等 1-2 个探测周期）
#    Web 管理台 → 中继管理：所有节点应为「在线」，延迟为实测值

# 3) Hook 链路已生效（关键！）
./manage.sh logs hbbs | grep "rrm hook"
#    启动时应看到: rrm hook v1.0.0 enabled: endpoint=http://127.0.0.1:18080 timeout_ms=30 ...
./manage.sh logs manager | grep "relay selection"
#    真实客户端发起连接后应出现: {"source_country":"CN",...,"node_id":"sg-01","status":"ok"}

# 4) 端到端调度验证（不依赖真实客户端）
curl -s -X POST 127.0.0.1:18080/api/v1/relay/select \
  -H 'Content-Type: application/json' -H "X-RRM-Token: $(grep RRM_HOOK_TOKEN .env | cut -d= -f2)" \
  -d '{"source_ip":"<真实客户端IP>","target_ip":"<对端IP>","request_id":"verify-1"}'
#    期望: {"api_version":"1","status":"ok","node_id":"sg-01","relay":"rust-sg.example.com:21117",...}

# 5) 真实客户端连接测试
#    A 端登录后连接 B 端 ID → Web 管理台「运行日志」应实时出现该次调度记录，
#    「调度请求」计数增加，且两端实际走同一节点（由官方协议保证）。

# 6) 故障演练（可选，上线前建议做一次）
docker stop rrm-manager                # 杀掉管理面
#    客户端连接应仍然可用（Hook 30ms 超时回退官方轮转），日志出现
#    "circuit opened after repeated failures"
docker start rrm-manager               # 恢复，Hook 自动回到智能调度
```

---

## 7. 日常运维与升级

| 操作 | 命令 |
|---|---|
| 状态/日志 | `./manage.sh status` · `./manage.sh logs [manager\|hbbs]` |
| 备份/恢复 | `./manage.sh backup` · `./manage.sh restore <archive>`（恢复前自动安全备份） |
| 检查官方新版本 | `./manage.sh check-update` |
| 升级（带备份+测试+确认+健康检查+自动回滚） | `./manage.sh upgrade` |
| 手动回滚上一版本 | `./manage.sh rollback` |
| 改管理员密码 | `./manage.sh set-password` |
| 临时关闭智能调度（纯官方） | `./manage.sh disable-hook`（hbbs 环境变量置 0，重启 hbbs 生效） |

安全要点（详见 [deployment.md](deployment.md) §9）：18080 仅回环、SSH 隧道访问管理台、`.env` 与 `config/config.yaml` 权限 600、定时 `backup`、生产开启 `ENCRYPTED_ONLY=1`。

---

## 8. 常见问题

| 现象 | 原因与处理 |
|---|---|
| 日志大量 `outside the trusted list` | manager 返回的节点地址不在 `RELAY_SERVERS` 白名单 → 统一两边写法（域名 vs IP、端口显式与否），见 §4.1 铁律 |
| 所有节点 unknown | 健康探测失败：检查主服务器能否访问各节点 21117；检查 `health.deny_cidrs` 是否误禁 |
| 位置识别全 unknown | GeoIP 库缺失：完成 §4.4；主服务器无法下载时手动放置 MMDB 文件后点"重新加载" |
| 调度结果总不变 | 确认客户端未手填"中继服务器"（§5）；确认改动已保存（revision 变化）且 `enable-hook` |
| 迁移后客户端无法连接 | 立即按 §2 回退路径恢复官方容器；检查 21115/21116(tcp+udp)/21118 防火墙是否与旧部署一致 |
| 想临时回到纯官方行为 | `./manage.sh disable-hook`，无需动节点与客户端 |
