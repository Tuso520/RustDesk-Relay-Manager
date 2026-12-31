# 安装部署手册

## 1. 部署规划

| 角色 | 建议域名 | 部署内容 |
|---|---|---|
| 统一 ID 服务器 | `rust.mq1.cn` | `rrm-hbbs`（官方 hbbs 1.1.16 + Hook） + `rrm-manager` |
| 新加坡中继 | `rust-sg.mq1.cn` | 仅官方 hbbr（`deploy/docker-compose.hbbr.yml`） |
| 马来西亚中继 | `rust-my.mq1.cn` | 仅官方 hbbr |
| 泰国 / 越南 / 美国 / 阿曼 … | `rust-th/vn/us/om.mq1.cn` | 仅官方 hbbr，新增后只需在节点配置中登记 |

主服务器端口（host 网络，容器不映射）：

| 端口 | 协议 | 用途 |
|---|---|---|
| 21115 | TCP | hbbs NAT 类型测试（官方） |
| 21116 | TCP + UDP | hbbs ID/注册/打洞协商（官方） |
| 21118 | TCP | hbbs WebSocket（官方） |
| 21117 / 21119 | TCP | hbbr 中继 / WebSocket 中继（在各中继服务器） |
| 18080 | TCP | Relay Manager API + 管理页面（**仅 127.0.0.1**，绝不暴露公网） |

## 2. 前置要求

- Linux x86_64/arm64 主机，Docker Engine 24+ 与 Docker Compose v2；Python 3（脚本工具）；git、curl。
- 构建 hbbs 镜像需要能访问 GitHub 与 crates.io（`Dockerfile.hbbs` 内拉取官方固定 tag）。
- 建议 2C4G 起；磁盘预留 ≥2GB（hbbs 镜像构建缓存 + 日志 + GeoIP 库约 7–70MB）。
- 保留原有域名解析、防火墙规则（21115–21119 与 21116/udp）与 TLS 反代（如有）。

## 3. 全新安装

```bash
cd /opt/rustdesk-relay-manager        # 项目目录（仓库根）
# 可选：指定要构建的官方版本（默认取 compatibility.json 中最新的 verified 版本）
./manage.sh install
```

`install` 的幂等步骤：

1. `scripts/build.sh`：拉取官方 `1.1.16` 源码到 `upstream/`（gitignore）→ `overlay/inject.py apply` → `overlay/verify.py audit` → Rust hook 单元测试 → 编译 `build/hbbs` → 写 `build/versions.json`；同时构建 `build/relay-manager`。
2. 生成 `.env`（600）：随机 `RRM_HOOK_TOKEN`、随机初始 `RRM_ADMIN_PASSWORD`、`RELAY_SERVERS`、镜像 tag、`RRM_API_PORT=18080`、`RRM_UID/RRM_GID`。
3. 生成 `config/config.yaml`（600）：由 `config/config.example.yaml` 改写容器路径（`/var/lib/rrm/GeoLite2-Country.mmdb`、`/var/lib/rrm/logs/relay-manager.log`）并做 `-check-config` 校验。
4. 构建镜像 `rrm-manager:1.0.0` 与 `rrm-hbbs:1.1.16-hook1.0.0`。
5. `docker compose up -d`（host 网络、非 root 65532、manager 只读根文件系统、`cap_drop: ALL`）。
6. 等待 `127.0.0.1:18080/readyz` 就绪：**在终端打印一次初始管理员密码**（`admin`），并立即从 `.env` 删除明文 `RRM_ADMIN_PASSWORD`（密码哈希已写入 `config/config.yaml`）。请立即保存该密码。
7. 打印 `./manage.sh status` 摘要。

> 常用覆盖：`RELAY_SERVERS="rust-sg.mq1.cn:21117,rust-my.mq1.cn:21117" ./manage.sh install`、`./manage.sh install --version 1.1.16 --no-build`（镜像已构建时）。
> 忘记初始密码：`./manage.sh admin-password` 查看提示；或 `./manage.sh set-password` 直接重置。

部署后访问管理后台：本机 `http://127.0.0.1:18080/`；远程运维请使用 SSH 隧道（`ssh -L 18080:127.0.0.1:18080 user@rust.mq1.cn`）或置于已有受保护内网，不要把 18080 直接映射到公网（`listen` 校验也会拒绝公网监听地址）。

## 4. 从现有官方 Docker 部署迁移

适用：已有官方 `rustdesk/rustdesk-server` 容器（非 Pro），数据目录含 `id_ed25519`、`id_ed25519.pub`、`db_v2.sqlite3`。

```bash
./manage.sh migrate            # 交互确认；非交互加 --yes
```

行为（每一步有日志，失败自动恢复）：

1. 自动发现官方 hbbs 容器（排除 `rustdesk/rustdesk-server-pro`、`rrm-*`）、镜像、数据目录与 `-r`/`RELAY` 中继列表并展示。
2. `scripts/backup.sh --label pre-migration` 备份当前数据。
3. 将 `id_ed25519`、`id_ed25519.pub`、`db_v2.sqlite3*` 复制到 `data/hbbs/`（**不重新生成密钥**，记录私钥 sha256 以便校验）。
4. `docker stop <旧容器>` 后 `docker rename <旧容器> <旧容器>-pre-migration-rrm`（**不删除**）；旧数据目录保持原样。
5. 以旧容器中继列表作为 `RELAY_SERVERS` 执行 `install_main`。
6. 校验私钥哈希未变、21116 端口可连、manager ready；任一失败 → 停止 RRM 栈、把旧容器改回原名并 `docker start`。
7. 迁移成功后旧容器保持停止状态，可随时人工回退（命令见输出）。

注意事项：

- 旧官方 compose 文件与 hbbr 容器不受影响；若旧 compose 项目仍会自动拉起旧 hbbs，请先 `docker update --restart=no <旧容器>` 或停用旧 compose 项目再迁移。
- 客户端继续使用原 ID 服务器域名与 Key；客户端设置中的“中继服务器”留空（由服务端调度）。若个别客户端手工填了中继地址，官方优先级（客户端手工配置优先）会继续生效。
- 迁移后 `RELAY_SERVERS` 必须是**管理员授权的全部中继**：既是 Hook 的可信白名单，也是外挂不可用时的官方降级清单。增删中继时同时更新 `.env` 的 `RELAY_SERVERS` 与 `config/config.yaml` 的 `nodes`（然后 `./manage.sh restart hbbs`）。

## 5. 中继节点（其他地区服务器）

每台仅需 Docker 与官方镜像（无需 manager、无需数据库、无需后台）：

```bash
scp deploy/docker-compose.hbbr.yml root@rust-sg.mq1.cn:/opt/hbbr/
ssh root@rust-sg.mq1.cn 'cd /opt/hbbr && docker compose -f docker-compose.hbbr.yml up -d'
```

- 镜像固定 `rustdesk/rustdesk-server:1.1.16`（不使用 `latest`）；端口 21117/21119；数据在 `./hbbr-data`（官方镜像 `/root`）。
- 如需中继侧密钥校验：设置 `ENCRYPTED_ONLY=1`（官方镜像会启用密钥校验，与 hbbs 的 `-k _` 对应）并把 hbbs 的 `id_ed25519.pub` 放到 `./hbbr-data/id_ed25519.pub`。与 hbbs 的 `ENCRYPTED_ONLY` 保持一致。
- 新节点上线后：在 Web「中继管理」新增节点（地址 `rust-xx.mq1.cn:21117`、国家/地区、权重），在「调度策略」补充 `regional_cost` 行；把地址追加到 `.env` 的 `RELAY_SERVERS` 后 `./manage.sh restart hbbs`。
- 中继健康检测：manager 每 5s 对节点 TCP 21117 建连探测（DNS + TCP 建连耗时）；这只代表管理端到中继端口的可达性。

## 6. 环境变量（`.env`，600）

| 变量 | 说明 |
|---|---|
| `RRM_MANAGER_IMAGE` / `RRM_HBBS_IMAGE` | 镜像 tag（固定版本，不用 latest）；`RRM_HBBS_IMAGE_PREVIOUS` 由 upgrade/rollback 维护 |
| `RRM_API_PORT` | manager 监听端口（默认 18080；`config.yaml` 的 `server.listen` 需一致） |
| `RELAY_SERVERS` | 官方中继列表（逗号分隔），同时是 Hook 信任白名单与官方降级清单 |
| `RRM_HOOK_ENABLED` | 1=智能调度；0=纯官方行为（由 `manage.sh enable-hook/disable-hook` 维护） |
| `RRM_HOOK_TOKEN` | hbbs Hook 与 manager 的共享令牌（自动生成；`X-RRM-Token`） |
| `RRM_HOOK_TIMEOUT_MS` 等 | Hook 超时/熔断/并发参数（默认 30/50/3/5000/64；配置 `hook.*` 为文档化契约） |
| `RRM_ADMIN_PASSWORD` | **仅首次无密码哈希时生效**的引导变量；install 在成功后自动删除 |
| `RRM_GEOIP_LICENSE_KEY` | MaxMind 下载许可密钥（只通过环境变量传递，不写入配置/日志/仓库） |
| `RRM_UID` / `RRM_GID` | 容器运行 UID/GID（root 安装为 65532，普通用户安装为当前用户） |
| `ENCRYPTED_ONLY` | 1 时 hbbs 以 `-k _` 启动（与官方 `-k` 加密强制一致，默认 0） |
| `TZ` | 时区（仅影响容器 syslog 时间显示，日志本身为 UTC） |

## 7. GeoIP 数据库

- 默认路径 `/var/lib/rrm/GeoLite2-Country.mmdb`（本地开发为 `./data/GeoLite2-Country.mmdb`）。
- 方式 A（自动更新）：在 `.env` 设置 `RRM_GEOIP_LICENSE_KEY=<MaxMind license key>`（遵守 MaxMind GeoLite2 EULA，凭据不入库），manager 每 24h 自动下载校验替换；也可在 Web「GeoIP 管理」点击“手动更新”。
- 方式 B（手工放置）：使用任意兼容 MMDB（如 DB-IP Lite Country），**原子替换**文件（`mv new.mmdb GeoLite2-Country.mmdb`，不要原地截断覆盖，否则已 mmap 的旧文件会被破坏），3 秒内自动热加载。
- 更新校验链：大小上限 256MB → MMDB 结构 + 元数据 + 试查询 → SHA256 与现有库比对 → 备份 `.bak` → 原子 rename → 重新加载；任一步失败保留旧库。
- 数据库缺失/损坏：`/api/v1/status` 的 `geoip.available=false` 并给出 `last_error`，调度自动使用默认策略（见 `docs/api-v1.md` 评分说明），不影响可用性。

## 8. 日常运维速查

```bash
./manage.sh status            # 容器状态 + API/hbbs 健康 + 版本清单
./manage.sh logs relay-manager --tail 200
./manage.sh logs hbbs -f
./manage.sh restart           # 重启 rrm 栈（hbbs + manager）
./manage.sh enable-hook       # 开启智能调度（重创建 hbbs 容器，manager 不动）
./manage.sh disable-hook      # 关闭 Hook：完全官方原生调度（0 次 manager 请求）
./manage.sh backup            # backups/rrm-backup-<ts>.tar.gz + .sha256 (600)
./manage.sh restore backups/rrm-backup-<ts>.tar.gz   # 先做 safety 备份，停栈替换，重启
./manage.sh set-password      # 修改 Web 管理员密码
./manage.sh check-update      # 检查官方新版本（0 已覆盖 / 2 需适配）
./manage.sh build             # 重编二进制 + 镜像（--no-images 仅二进制）
./manage.sh test              # 全套自动化测试（--perf 含性能）
./manage.sh upgrade           # 官方升级全流程（先备份，候选构建+测试，确认后切换，失败自动回滚）
./manage.sh rollback          # 回到上一 hbbs 镜像
./manage.sh uninstall         # 移除 RRM 容器/镜像，数据默认保留（--purge-data 需二次确认）
```

### 备份内容与恢复保护

- 备份包含：`config/`、`data/`（hbbs 密钥与 SQLite、manager 日志/GeoIP/版本清单）、`.env`、`build/versions.json`；权限 600，并生成 `.sha256`。备份含私钥，请妥善保管，禁止上传公共位置。
- `restore` 会：校验 sha256 与归档成员白名单（拒绝绝对路径/`..`）→ 对当前状态做 `backups/restore-pre-*` 安全副本 → 仅停止 rrm compose 项目 → 恢复 → 启动并检查。
- hbbs 的 SQLite 写入频率很低（仅 RegisterPk 变更）；要求严格一致时可在备份前 `./manage.sh stop`。

### 卸载

- 默认：`docker compose down` + 删除 RRM 镜像，**保留** `data/`、`config/config.yaml`、`backups/`；旧官方容器与其他中继不受影响。
- 恢复官方：停止 RRM 栈后重新启动原有官方 compose 即可（迁移时旧容器仍保留，可 `docker rename` 回原名并 `docker start`）。
- `--purge-data`：需终端输入 `DELETE`（或 `RRM_CONFIRM_PURGE=YES-DELETE-DATA` 非交互），先自动备份，再删除 `data/` 与 `config/config.yaml`。

## 9. 安全清单（部署时逐项确认）

- [ ] 18080 只监听 `127.0.0.1`，未在防火墙/安全组放行公网。
- [ ] `.env`、`config/config.yaml`、`backups/*` 权限 600 且属主正确。
- [ ] hbbs 私钥未离开 `data/hbbs`（manager 容器未挂载该目录）。
- [ ] 已保存初始管理员密码并登录后按需修改；Web 通过 SSH 隧道/内网访问。
- [ ] `RELAY_SERVERS` 与节点配置一致，且只包含授权中继。
- [ ] GeoIP license key 仅存在于环境变量/受保护 .env。
- [ ] 主机日志轮转（manager 自身有 100MB 上限；docker json-file 建议限制，compose 已为 hbbr 配置）。
- [ ] 已完成一次 `./manage.sh backup` 并验证 `restore` 流程（可在测试机演练）。
